package selfbilling

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"time"

	domainsb "github.com/flexprice/flexprice/internal/domain/selfbilling"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	maxBulkEvents = 100

	eventNameEventsIngested = "events_ingested"
	eventNameInvoiceValue   = "invoice_value"

	// usageSettleDelay lets an hour's late commits and replica lag land before it is sent; a sent hour is never corrected.
	usageSettleDelay = 15 * time.Minute

	// eventHourFormat keys an event to its UTC hour, so a re-sent hour reuses the same event ID.
	eventHourFormat = "2006010215"

	usdCurrency = "usd"
)

// pushUsage re-sends the settled hours [to-lookback, to), to = floor(now-settle delay); deterministic IDs keep a re-sent hour from counting twice.
func (s *selfBillingService) pushUsage(ctx context.Context, now time.Time) error {
	to := now.UTC().Add(-usageSettleDelay).Truncate(time.Hour)
	from := to.Add(-s.Config.Billing.UsageLookback())
	region := s.Config.Billing.Region

	counts, err := s.SelfBillingClickHouseRepo.CountEventsByTenantHour(ctx, from, to)
	if err != nil {
		return err
	}

	invoices, err := s.SelfBillingPostgresRepo.SumInvoicesByTenantHour(ctx, from, to)
	if err != nil {
		return err
	}

	envIDs := make([]string, 0, len(counts)+len(invoices))
	for _, c := range counts {
		envIDs = append(envIDs, c.EnvironmentID)
	}
	for _, inv := range invoices {
		envIDs = append(envIDs, inv.EnvironmentID)
	}

	// environment_type lets Flexprice Cloud meters bill production usage only; an unknown environment counts as production.
	envTypes, err := s.SelfBillingPostgresRepo.ListEnvironmentTypes(ctx, lo.Uniq(envIDs))
	if err != nil {
		return err
	}

	billingCurrency := s.Config.Billing.BillingCurrency()

	// Flexprice Cloud's FX rates are read only when a row needs converting, so a USD-only push never depends on them.
	usdRates := map[string]decimal.Decimal{usdCurrency: decimal.NewFromInt(1)}
	needsRates := lo.SomeBy(invoices, func(inv *domainsb.TenantHourInvoices) bool {
		if s.Config.Billing.IsBillingTenant(inv.TenantID) {
			return false
		}
		return !types.IsMatchingCurrency(inv.Currency, usdCurrency) || !types.IsMatchingCurrency(inv.Currency, billingCurrency)
	})
	if needsRates {
		cloudRates, err := s.client.USDRates(ctx)
		if err != nil {
			return err
		}
		maps.Copy(usdRates, cloudRates)
	}

	events := make([]usageEvent, 0, len(counts)+len(invoices))
	for _, c := range counts {
		if s.Config.Billing.IsBillingTenant(c.TenantID) {
			continue
		}

		hour := c.Hour.UTC()
		events = append(events, usageEvent{
			id:        strings.Join([]string{"evt", region, c.TenantID, c.EnvironmentID, hour.Format(eventHourFormat)}, ":"),
			name:      eventNameEventsIngested,
			extID:     s.extID(c.TenantID),
			timestamp: hour,
			properties: map[string]string{
				"count":            strconv.FormatUint(c.Count, 10),
				"environment_id":   c.EnvironmentID,
				"environment_type": lo.CoalesceOrEmpty(envTypes[c.EnvironmentID], types.EnvironmentProduction).String(),
				"region":           region,
			},
		})
	}

	// amount is the total in the billing currency, so a price on it matches the plan; usd_amount is the same total in USD.
	// The other amounts stay in the invoice currency.
	var missingRates []string
	for _, inv := range invoices {
		if s.Config.Billing.IsBillingTenant(inv.TenantID) {
			continue
		}

		hour := inv.Hour.UTC()
		currency := strings.ToUpper(inv.Currency)
		properties := map[string]string{
			"amount":                        "0",
			"total":                         inv.Total.String(),
			"subtotal":                      inv.Subtotal.String(),
			"total_discount":                inv.TotalDiscount.String(),
			"total_prepaid_credits_applied": inv.TotalPrepaidCreditsApplied.String(),
			"total_tax":                     inv.TotalTax.String(),
			"amount_due":                    inv.AmountDue.String(),
			"amount_paid":                   inv.AmountPaid.String(),
			"invoice_count":                 strconv.FormatUint(inv.InvoiceCount, 10),
			"currency":                      currency,
			"environment_id":                inv.EnvironmentID,
			"environment_type":              lo.CoalesceOrEmpty(envTypes[inv.EnvironmentID], types.EnvironmentProduction).String(),
			"region":                        region,
		}

		// Not rounded: the meter sums sub-cent hourly values exactly and the Flexprice Cloud invoice rounds once.
		usdRate, hasUSDRate := usdRates[strings.ToLower(inv.Currency)]
		if hasUSDRate {
			properties["usd_amount"] = inv.Total.Mul(usdRate).String()
			properties["usd_rate"] = usdRate.String()
		} else {
			missingRates = append(missingRates, currency)
		}

		// A row without a rate still goes out with amount 0, so Flexprice Cloud keeps its invoice amounts.
		billingRate, hasBillingRate := usdRates[billingCurrency]
		switch {
		case types.IsMatchingCurrency(inv.Currency, billingCurrency):
			properties["amount"] = inv.Total.String()
		case !hasBillingRate || !billingRate.IsPositive():
			missingRates = append(missingRates, strings.ToUpper(billingCurrency))
		case hasUSDRate:
			properties["amount"] = inv.Total.Mul(usdRate).Div(billingRate).String()
		}

		events = append(events, usageEvent{
			id:         strings.Join([]string{"inv", region, inv.TenantID, inv.EnvironmentID, currency, hour.Format(eventHourFormat)}, ":"),
			name:       eventNameInvoiceValue,
			extID:      s.extID(inv.TenantID),
			timestamp:  hour,
			properties: properties,
		})
	}

	if len(missingRates) > 0 {
		s.Logger.Error(ctx, "self-billing invoice value not fully converted for currencies without a USD rate",
			"error", "no fx rate to usd on flexprice cloud",
			"currencies", lo.Uniq(missingRates),
		)
	}

	for _, chunk := range lo.Chunk(events, maxBulkEvents) {
		if err := s.client.IngestBulk(ctx, chunk); err != nil {
			return err
		}
	}

	s.Logger.Info(ctx, "self-billing usage pushed",
		"event_counts", len(counts),
		"invoice_sums", len(invoices),
		"events", len(events),
		"from", from,
		"to", to,
	)
	return nil
}
