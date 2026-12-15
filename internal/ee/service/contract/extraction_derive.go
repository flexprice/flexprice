package contract

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	contractagent "github.com/flexprice/flexprice/internal/ee/agents/services/extraction/contract"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const dateLayout = "2006-01-02"

// maxTermMonths is the longest contract term dates are derived for; longer terms are left for review.
const maxTermMonths = 120

func (c *contractIngestService) derive(r *extraction.Result) *extraction.Derived {
	d := &extraction.Derived{InvoiceSchedules: []extraction.InvoiceSchedule{}}

	start, startOK := c.parseDate(r.Term.EffectiveDate.Value)
	months, monthsOK := c.parseInt(r.Term.TermMonths.Value)
	if !startOK || !monthsOK || months <= 0 || months > maxTermMonths {
		return d
	}
	// The term ends where billing's own month arithmetic puts it; the contract states the day before.
	termEnd := types.AddMonthsClamped(start, months)
	end := termEnd.AddDate(0, 0, -1)
	d.EndDate = c.derivedTerm(end.Format(dateLayout), c.minConfidence(r.Term.EffectiveDate, r.Term.TermMonths))

	if days, ok := c.parseInt(r.Term.NoticeDays.Value); ok && days > 0 {
		d.NoticeDeadline = c.derivedTerm(end.AddDate(0, 0, -days).Format(dateLayout), c.minConfidence(r.Term.EffectiveDate, r.Term.TermMonths, r.Term.NoticeDays))
	}

	for i, ch := range r.Charges {
		if ch.Removed {
			continue
		}
		if s, ok := c.invoiceSchedule(i, ch, start, termEnd, months, r.Billing.Currency.Value); ok {
			d.InvoiceSchedules = append(d.InvoiceSchedules, s)
		}
	}
	return d
}

// invoiceSchedule lists a recurring fixed charge's invoice dates from the billing periods a subscription over the
// term bills (period starts, or ends in arrears), its amount per invoice and its total over the term.
func (c *contractIngestService) invoiceSchedule(index int, ch extraction.Charge, start, termEnd time.Time, termMonths int, currency string) (extraction.InvoiceSchedule, bool) {
	if ch.Kind != contractagent.ChargeKindRecurringFixed {
		return extraction.InvoiceSchedule{}, false
	}
	// Invoiced as often as it is priced unless the contract says otherwise.
	period := types.BillingPeriod(lo.CoalesceOrEmpty(ch.BillingPeriod.Value, ch.AmountPeriod.Value))
	every := types.MonthsPerPeriod(period)
	if every == 0 {
		return extraction.InvoiceSchedule{}, false
	}
	quotedOver := every
	if ch.AmountPeriod.Value != "" {
		quotedOver = types.MonthsPerPeriod(types.BillingPeriod(ch.AmountPeriod.Value))
	}
	amount, err := decimal.NewFromString(ch.Amount.Value)
	if quotedOver == 0 || err != nil || !amount.IsPositive() {
		return extraction.InvoiceSchedule{}, false
	}

	periods, err := types.CalculateBillingPeriods(&types.CalculateBillingPeriodsParams{
		InitialPeriodStart: start,
		EndDate:            &termEnd,
		Anchor:             start,
		PeriodCount:        1,
		BillingPeriod:      period,
	})
	if err != nil {
		return extraction.InvoiceSchedule{}, false
	}
	arrears := ch.BillingTiming.Value == contractagent.BillingTimingArrears
	dates := make([]string, 0, len(periods))
	for _, p := range periods {
		dates = append(dates, lo.Ternary(arrears, p.End, p.Start).Format(dateLayout))
	}

	perInvoice := amount.Mul(decimal.NewFromInt(int64(every))).Div(decimal.NewFromInt(int64(quotedOver)))
	return extraction.InvoiceSchedule{
		ChargeIndex:      index,
		ChargeName:       ch.Name.Value,
		AmountPerInvoice: types.RoundToCurrencyPrecision(perInvoice, currency).StringFixed(types.GetCurrencyPrecision(currency)),
		TotalAmount:      types.RoundToCurrencyPrecision(amount.Mul(decimal.NewFromInt(int64(termMonths))).Div(decimal.NewFromInt(int64(quotedOver))), currency).String(),
		Dates:            dates,
	}, true
}

func (c *contractIngestService) derivedTerm(value string, confidence int) extraction.Term {
	return extraction.Term{Value: value, Confidence: confidence, Options: []string{}, Derived: true}
}

func (c *contractIngestService) minConfidence(terms ...extraction.Term) int {
	lowest := maxConfidence
	for _, t := range terms {
		lowest = min(lowest, t.Confidence)
	}
	return lowest
}

func (c *contractIngestService) parseDate(v string) (time.Time, bool) {
	t, err := time.Parse(dateLayout, strings.TrimSpace(v))
	return t, err == nil
}

func (c *contractIngestService) parseInt(v string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	return n, err == nil
}

// documentTypeLabel names a document type in a contract's name.
var documentTypeLabel = map[string]string{
	contractagent.DocumentTypeOrderForm:       "Order Form",
	contractagent.DocumentTypeMSA:             "MSA",
	contractagent.DocumentTypePurchaseOrder:   "Purchase Order",
	contractagent.DocumentTypeStatementOfWork: "Statement of Work",
	contractagent.DocumentTypeAmendment:       "Amendment",
	contractagent.DocumentTypeRenewal:         "Renewal",
}

// tradingNamePattern splits a legal name at "d/b/a", "dba", "doing business as" or "t/a".
var tradingNamePattern = regexp.MustCompile(`(?i)\s+(?:d/?b/?a|doing business as|t/a)\.?\s+`)

// legalSuffixPattern is a company form at the end of a name: ", Inc.", " LLC", " Pvt Ltd".
var legalSuffixPattern = regexp.MustCompile(`(?i)[,\s]+(?:inc|incorporated|llc|l\.l\.c|ltd|limited|pvt\.?\s*ltd|private limited|corp|corporation|co|gmbh|plc|pte\.?\s*ltd|s\.?a|b\.?v)\.?$`)

// suggestedContractName is "Customer · Contract type · Start month", from what was read and corrected.
// e.g. "Harbor Labs Ltd. D/B/A Beacon.AI", a new order form effective 2026-06-10 → "Beacon.AI · Order Form · Jun 2026".
// Empty when no customer was read: a name without one says nothing.
func suggestedContractName(r *extraction.Result) string {
	name := tradingName(r.Customer.LegalName.Value)
	if name == "" {
		return ""
	}
	parts := []string{name, contractKind(r)}
	if start, err := time.Parse(dateLayout, strings.TrimSpace(r.Term.EffectiveDate.Value)); err == nil {
		parts = append(parts, start.Format("Jan 2006"))
	}
	return strings.Join(parts, " · ")
}

// tradingName is the name a company trades under: what follows "d/b/a", else the legal name without its company form.
func tradingName(legal string) string {
	name := strings.TrimSpace(legal)
	if split := tradingNamePattern.Split(name, 2); len(split) == 2 {
		return strings.TrimSpace(split[1])
	}
	return strings.TrimSpace(legalSuffixPattern.ReplaceAllString(name, ""))
}

// contractKind is "Amendment" or "Renewal" for those contracts, else the main document's type ("Order Form" first).
func contractKind(r *extraction.Result) string {
	switch r.ContractType.Value {
	case contractagent.ContractTypeAmendment:
		return documentTypeLabel[contractagent.DocumentTypeAmendment]
	case contractagent.ContractTypeRenewal:
		return documentTypeLabel[contractagent.DocumentTypeRenewal]
	}
	for _, doc := range r.Documents {
		if doc.Type == contractagent.DocumentTypeOrderForm {
			return documentTypeLabel[doc.Type]
		}
	}
	for _, doc := range r.Documents {
		if label, ok := documentTypeLabel[doc.Type]; ok {
			return label
		}
	}
	return "Contract"
}
