package journeys

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func dec(amount string) decimal.Decimal { return decimal.RequireFromString(amount) }

// requireMoney compares amounts by value; decimals that print the same can differ in memory.
func (w *world) requireMoney(want string, got decimal.Decimal, what string, args ...any) {
	w.T().Helper()
	w.Require().Truef(got.Equal(dec(want)), "want %s, got %s: "+what, append([]any{want, got}, args...)...)
}

func (w *world) customer(name string) *customer.Customer {
	created, err := service.NewCustomerService(w.params).CreateCustomer(w.ctx, dto.CreateCustomerRequest{
		ExternalID: strings.ToLower(name),
		Name:       name,
	})
	w.Require().NoError(err)
	return created.Customer
}

// meteredFeature creates a feature that sums the "quantity" property of its events.
func (w *world) meteredFeature(eventName string) *dto.FeatureResponse {
	feature, err := service.NewFeatureService(w.params).CreateFeature(w.ctx, dto.CreateFeatureRequest{
		Name: eventName,
		Type: types.FeatureTypeMetered,
		Meter: &dto.CreateMeterRequest{
			Name:        eventName,
			EventName:   eventName,
			Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "quantity"},
			ResetUsage:  types.ResetUsageBillingPeriod,
		},
	})
	w.Require().NoError(err)
	return feature
}

// monthlyFee is a flat fee billed in advance.
func monthlyFee(amount string) dto.CreatePriceRequest {
	return dto.CreatePriceRequest{
		Amount:             lo.ToPtr(dec(amount)),
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
	}
}

// perUnit charges amount for each unit of the feature used, billed at the end of the month.
func perUnit(feature *dto.FeatureResponse, amount string) dto.CreatePriceRequest {
	return dto.CreatePriceRequest{
		Amount:             lo.ToPtr(dec(amount)),
		Type:               types.PRICE_TYPE_USAGE,
		MeterID:            feature.MeterID,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
	}
}

// plan creates a USD plan with the prices.
func (w *world) plan(name string, prices ...dto.CreatePriceRequest) string {
	plan, err := service.NewPlanService(w.params).CreatePlan(w.ctx, dto.CreatePlanRequest{Name: name})
	w.Require().NoError(err)
	for _, price := range prices {
		price.Currency = "usd"
		price.EntityType, price.EntityID = types.PRICE_ENTITY_TYPE_PLAN, plan.ID
		price.PriceUnitType = types.PRICE_UNIT_TYPE_FIAT
		_, err := service.NewPriceService(w.params).CreatePrice(w.ctx, price)
		w.Require().NoError(err)
	}
	return plan.ID
}

// subscribe starts a monthly USD subscription now; req carries whatever else the journey is about.
func (w *world) subscribe(customerID, planID string, req dto.CreateSubscriptionRequest) *dto.SubscriptionResponse {
	req.CustomerID, req.PlanID = customerID, planID
	req.Currency = cmp.Or(req.Currency, "usd")
	req.BillingPeriod = cmp.Or(req.BillingPeriod, types.BILLING_PERIOD_MONTHLY)
	req.BillingPeriodCount = cmp.Or(req.BillingPeriodCount, 1)
	req.BillingCycle = cmp.Or(req.BillingCycle, types.BillingCycleAnniversary)
	created, err := service.NewSubscriptionService(w.params).CreateSubscription(w.ctx, req)
	w.Require().NoError(err)
	return created
}

// monthlyCredits grants credits every month that expire with the billing period.
func monthlyCredits(amount string) dto.CreateCreditGrantRequest {
	return dto.CreateCreditGrantRequest{
		Name:           "Monthly credits",
		Scope:          types.CreditGrantScopeSubscription,
		Credits:        dec(amount),
		Cadence:        types.CreditGrantCadenceRecurring,
		Period:         lo.ToPtr(types.CREDIT_GRANT_PERIOD_MONTHLY),
		PeriodCount:    lo.ToPtr(1),
		ExpirationType: types.CreditGrantExpiryTypeBillingCycle,
	}
}

// use records usage of the feature at this moment, as the event consumer stores it.
func (w *world) use(customer *customer.Customer, feature *dto.FeatureResponse, quantity string) {
	id := types.GenerateUUIDWithPrefix("event")
	now := time.Now().UTC()
	w.Require().NoError(w.params.MeterUsageRepo.BulkInsertMeterUsage(w.ctx, []*events.MeterUsage{{
		Event: events.Event{
			ID:                 id,
			TenantID:           types.GetTenantID(w.ctx),
			EnvironmentID:      types.GetEnvironmentID(w.ctx),
			EventName:          feature.Name,
			CustomerID:         customer.ID,
			ExternalCustomerID: customer.ExternalID,
			Timestamp:          now,
			IngestedAt:         now,
		},
		MeterID:    feature.MeterID,
		QtyTotal:   dec(quantity),
		UniqueHash: id,
	}}))
}

// invoices returns the subscription's invoices by period, oldest first.
func (w *world) invoices(subscriptionID string) []*invoice.Invoice {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	stored, err := w.params.InvoiceRepo.List(w.ctx, filter)
	w.Require().NoError(err)
	slices.SortFunc(stored, func(a, b *invoice.Invoice) int { return a.PeriodStart.Compare(*b.PeriodStart) })
	return stored
}

// onlyInvoice returns the one invoice for the period starting on the day.
func (w *world) onlyInvoice(subscriptionID, periodStart string) *invoice.Invoice {
	var matching []*invoice.Invoice
	for _, inv := range w.invoices(subscriptionID) {
		if inv.PeriodStart.Equal(date(periodStart)) {
			matching = append(matching, inv)
		}
	}
	w.Require().Len(matching, 1, "invoices for the period from %s", periodStart)
	return matching[0]
}

type invoiced struct {
	Subtotal string
	Credits  string
	Due      string
	Payment  types.PaymentStatus
}

// requireInvoice checks the document the customer received, so the invoice must be finalized.
func (w *world) requireInvoice(got *invoice.Invoice, want invoiced) {
	w.T().Helper()
	w.Require().Equal(types.InvoiceStatusFinalized, got.InvoiceStatus)
	w.requireMoney(want.Subtotal, got.Subtotal, "subtotal")
	w.requireMoney(cmp.Or(want.Credits, "0"), got.TotalPrepaidCreditsApplied, "credits applied")
	w.requireMoney(want.Due, got.AmountRemaining, "amount remaining")
	w.Require().Equal(want.Payment, got.PaymentStatus)
}

// pay records an offline payment, such as a bank transfer, against the invoice.
func (w *world) pay(inv *invoice.Invoice, amount string) {
	_, err := service.NewPaymentService(w.params).CreatePayment(w.ctx, &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: types.PaymentMethodTypeOffline,
		Amount:            dec(amount),
		Currency:          inv.Currency,
		ProcessPayment:    true,
	})
	w.Require().NoError(err)
}

// expiredCredits totals the credits the customer lost to expiry.
func (w *world) expiredCredits(customerID string) decimal.Decimal {
	filter := types.NewWalletTransactionFilter()
	filter.WalletID = lo.ToPtr(w.balance(customerID).ID)
	filter.TransactionReason = lo.ToPtr(types.TransactionReasonCreditExpired)
	expired, err := w.params.WalletRepo.ListAllWalletTransactions(w.ctx, filter)
	w.Require().NoError(err)

	total := decimal.Zero
	for _, tx := range expired {
		total = total.Add(tx.CreditAmount)
	}
	return total
}

// balance reads the customer's only wallet as the API returns it.
func (w *world) balance(customerID string) *dto.WalletBalanceResponse {
	wallets := service.NewWalletService(w.params)
	owned, err := wallets.GetWalletsByCustomerID(w.ctx, customerID)
	w.Require().NoError(err)
	w.Require().Len(owned, 1)
	balance, err := wallets.GetWalletBalanceV2(w.ctx, owned[0].ID)
	w.Require().NoError(err)
	return balance
}
