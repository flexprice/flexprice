package journeys

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/subscription"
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
		Contact:    lo.ToPtr("+919000000000"),
	})
	w.Require().NoError(err)
	return created.Customer
}

// meteredFeature creates a feature that sums the "quantity" property of its events, from zero in every period.
func (w *world) meteredFeature(eventName string) *dto.FeatureResponse {
	return w.sumFeature(eventName, types.ResetUsageBillingPeriod)
}

// storedFeature creates a feature whose usage adds up for as long as the subscription runs, such as gigabytes kept.
func (w *world) storedFeature(eventName string) *dto.FeatureResponse {
	return w.sumFeature(eventName, types.ResetUsageNever)
}

func (w *world) sumFeature(eventName string, reset types.ResetUsage) *dto.FeatureResponse {
	feature, err := service.NewFeatureService(w.params).CreateFeature(w.ctx, dto.CreateFeatureRequest{
		Name: eventName,
		Type: types.FeatureTypeMetered,
		Meter: &dto.CreateMeterRequest{
			Name:        eventName,
			EventName:   eventName,
			Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "quantity"},
			ResetUsage:  reset,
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
	w.addPrices(types.PRICE_ENTITY_TYPE_PLAN, plan.ID, prices)
	return plan.ID
}

// addon creates a USD add-on with the prices.
func (w *world) addon(name string, prices ...dto.CreatePriceRequest) string {
	addon, err := service.NewAddonService(w.params).CreateAddon(w.ctx, dto.CreateAddonRequest{Name: name, LookupKey: name})
	w.Require().NoError(err)
	w.addPrices(types.PRICE_ENTITY_TYPE_ADDON, addon.ID, prices)
	return addon.ID
}

func (w *world) addPrices(to types.PriceEntityType, id string, prices []dto.CreatePriceRequest) {
	for _, price := range prices {
		price.Currency = "usd"
		price.EntityType, price.EntityID = to, id
		price.PriceUnitType = types.PRICE_UNIT_TYPE_FIAT
		_, err := service.NewPriceService(w.params).CreatePrice(w.ctx, price)
		w.Require().NoError(err)
	}
}

// planPrice returns the ID of the plan's only price of the type.
func (w *world) planPrice(planID string, priceType types.PriceType) string {
	prices, err := service.NewPriceService(w.params).GetPricesByPlanID(w.ctx, dto.GetPricesByPlanRequest{PlanID: planID})
	w.Require().NoError(err)
	matching := lo.Filter(prices.Items, func(p *dto.PriceResponse, _ int) bool { return p.Type == priceType })
	w.Require().Len(matching, 1)
	return matching[0].ID
}

// negotiated replaces the amount of a listed price for one subscription.
func negotiated(priceID, amount string) []dto.OverrideLineItemRequest {
	return []dto.OverrideLineItemRequest{{PriceID: priceID, Amount: lo.ToPtr(dec(amount))}}
}

// include puts units of the feature in the plan or add-on every billing period.
func (w *world) include(in types.EntitlementEntityType, id string, feature *dto.FeatureResponse, units string) {
	_, err := service.NewEntitlementService(w.params).CreateEntitlement(w.ctx, dto.CreateEntitlementRequest{
		EntityType:        in,
		EntityID:          id,
		FeatureID:         feature.ID,
		FeatureType:       types.FeatureTypeMetered,
		IsEnabled:         true,
		GrantMeasure:      types.EntitlementGrantMeasureQuantity,
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		GrantQuota:        lo.ToPtr(dec(units)),
	})
	w.Require().NoError(err)
}

// percentCoupon creates a coupon for a share of every invoice.
func (w *world) percentCoupon(code, percent string) {
	_, err := service.NewCouponService(w.params).CreateCoupon(w.ctx, dto.CreateCouponRequest{
		Name:          code,
		CouponCode:    &code,
		Type:          types.CouponTypePercentage,
		PercentageOff: lo.ToPtr(dec(percent)),
		Cadence:       types.CouponCadenceForever,
	})
	w.Require().NoError(err)
}

// taxRate creates a tax that is added on top of prices, for whoever it is then applied to.
func (w *world) taxRate(code, percent string) *dto.TaxRateResponse {
	rate, err := service.NewTaxService(w.params).CreateTaxRate(w.ctx, dto.CreateTaxRateRequest{
		Name:            code,
		Code:            code,
		TaxRateType:     types.TaxRateTypePercentage,
		PercentageValue: lo.ToPtr(dec(percent)),
	})
	w.Require().NoError(err)
	return rate
}

// taxEveryInvoice applies a tax to all invoices of a customer or, for the tenant, of everyone.
func (w *world) taxEveryInvoice(of types.TaxRateEntityType, id, percent string) {
	_, err := service.NewTaxService(w.params).CreateTaxAssociation(w.ctx, &dto.CreateTaxAssociationRequest{
		TaxRateCode: w.taxRate("GST", percent).Code,
		EntityType:  of,
		EntityID:    id,
		AutoApply:   true,
	})
	w.Require().NoError(err)
}

// wallet gives the customer a USD wallet holding the credits, each worth rate dollars.
func (w *world) wallet(customerID string, walletType types.WalletType, credits, rate string) {
	_, err := service.NewWalletService(w.params).CreateWallet(w.ctx, &dto.CreateWalletRequest{
		CustomerID:           customerID,
		Currency:             "usd",
		WalletType:           walletType,
		ConversionRate:       dec(rate),
		InitialCreditsToLoad: dec(credits),
	})
	w.Require().NoError(err)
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

// subscription reads the subscription as the API returns it.
func (w *world) subscription(id string) *subscription.Subscription {
	found, err := service.NewSubscriptionService(w.params).GetSubscription(w.ctx, id)
	w.Require().NoError(err)
	return found.Subscription
}

// attach adds the add-on to the subscription now, for its share of the period, and returns the ID to remove it by.
func (w *world) attach(subscriptionID, addonID string) string {
	added, err := service.NewSubscriptionService(w.params).AddAddonToSubscription(w.ctx, &dto.AddAddonRequest{
		SubscriptionID: subscriptionID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:           addonID,
			ProrationBehavior: types.ProrationBehaviorCreateProrations,
		},
	})
	w.Require().NoError(err)
	return added.ID
}

// cancel returns the amount credited for fees paid past the end.
func (w *world) cancel(subscriptionID string, req dto.CancelSubscriptionRequest) decimal.Decimal {
	cancelled, err := service.NewSubscriptionService(w.params).CancelSubscription(w.ctx, subscriptionID, &req)
	w.Require().NoError(err)
	return cancelled.TotalCreditAmount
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

// usage reads the customer's usage page for [from, to).
func (w *world) usage(customer *customer.Customer, from, to string) *dto.GetUsageAnalyticsResponse {
	usage, err := service.NewMeterUsageService(w.params).GetDetailedUsageAnalytics(w.ctx, &dto.GetUsageAnalyticsRequest{
		ExternalCustomerID: customer.ExternalID,
		StartTime:          date(from),
		EndTime:            date(to),
	})
	w.Require().NoError(err)
	return usage
}

// nextInvoice previews what the subscription's current period will bill.
func (w *world) nextInvoice(subscriptionID string) *dto.InvoiceResponse {
	preview, err := service.NewInvoiceService(w.params).GetPreviewInvoice(w.ctx, dto.GetPreviewInvoiceRequest{SubscriptionID: subscriptionID})
	w.Require().NoError(err)
	return preview
}

// invoice reads the invoice as the API returns it.
func (w *world) invoice(id *string) *dto.InvoiceResponse {
	found, err := service.NewInvoiceService(w.params).GetInvoice(w.ctx, lo.FromPtr(id))
	w.Require().NoError(err)
	return found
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
	w.T().Helper()
	return w.oneInvoice(subscriptionID, "for the period from "+periodStart, func(inv *invoice.Invoice) bool {
		return inv.PeriodStart.Equal(date(periodStart))
	})
}

// invoiceDated returns the one invoice dated on the day.
func (w *world) invoiceDated(subscriptionID, day string) *invoice.Invoice {
	w.T().Helper()
	return w.oneInvoice(subscriptionID, "dated "+day, func(inv *invoice.Invoice) bool {
		return inv.IssueDate.Equal(date(day))
	})
}

// invoiceFor returns the one invoice raised for the reason.
func (w *world) invoiceFor(subscriptionID string, reason types.InvoiceBillingReason) *invoice.Invoice {
	w.T().Helper()
	return w.oneInvoice(subscriptionID, "raised for "+string(reason), func(inv *invoice.Invoice) bool {
		return inv.BillingReason == string(reason)
	})
}

func (w *world) oneInvoice(subscriptionID, what string, matches func(*invoice.Invoice) bool) *invoice.Invoice {
	w.T().Helper()
	matching := lo.Filter(w.invoices(subscriptionID), func(inv *invoice.Invoice, _ int) bool { return matches(inv) })
	w.Require().Len(matching, 1, "invoices %s", what)
	return matching[0]
}

// billedNow starts a subscription and returns the invoice its customer gets for it at once.
func (w *world) billedNow(customerID, planID string) *invoice.Invoice {
	sub := w.subscribe(customerID, planID, dto.CreateSubscriptionRequest{})
	return w.onlyInvoice(sub.ID, w.today().Format(time.DateOnly))
}

// billedLines lists the invoice's lines as "name start to end: amount", in alphabetical order.
func billedLines(inv *invoice.Invoice) []string {
	lines := make([]string, 0, len(inv.LineItems))
	for _, item := range inv.LineItems {
		lines = append(lines, fmt.Sprintf("%s %s to %s: %s",
			lo.FromPtr(item.DisplayName),
			item.PeriodStart.Format(time.DateOnly),
			item.PeriodEnd.Format(time.DateOnly),
			item.Amount,
		))
	}
	slices.Sort(lines)
	return lines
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

// requireInvoiceNow checks the invoice as it is now rather than when it was read.
func (w *world) requireInvoiceNow(inv *invoice.Invoice, want invoiced) {
	w.T().Helper()
	w.requireInvoice(&w.invoice(&inv.ID).Invoice, want)
}

func (w *world) void(inv *invoice.Invoice) {
	_, err := service.NewInvoiceService(w.params).VoidInvoice(w.ctx, inv.ID, dto.InvoiceVoidRequest{})
	w.Require().NoError(err)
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
