package journeys

import (
	"slices"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Acme pays the plan's listed prices and Globex negotiated $0.08 a token. Halfway through June the plan gets dearer, and
// the change is synced to its subscriptions two days later.
func TestPlanPriceSync_BillsEachPriceForItsOwnDays(t *testing.T) {
	journey(t, "2026-06-01", func(w *world) {
		acme, globex := w.customer("Acme"), w.customer("Globex")
		tokens := w.meteredFeature("tokens")
		team := w.plan("Team", monthlyFee("50"), perUnit(tokens, "0.10"))
		tokenPrice := w.planPrice(team, types.PRICE_TYPE_USAGE)
		listed := w.subscribe(acme.ID, team, dto.CreateSubscriptionRequest{})
		special := w.subscribe(globex.ID, team, dto.CreateSubscriptionRequest{
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems: negotiated(tokenPrice, "0.08"),
			},
		})

		w.advanceTo("2026-06-10")
		w.use(acme, tokens, "100")
		w.use(globex, tokens, "100")

		w.advanceTo("2026-06-16")
		w.reprice(w.planPrice(team, types.PRICE_TYPE_FIXED), "60")
		w.reprice(tokenPrice, "0.15")
		w.use(acme, tokens, "50")
		w.advanceTo("2026-06-18")
		w.syncPlan(team)

		// Acme's 200 tokens since the 16th cost $0.15. A sync leaves the fee of running subscriptions alone.
		w.use(acme, tokens, "150")
		w.use(globex, tokens, "200")
		acmeJune, globexJune := []string{"1 for $50", "100 for $10", "200 for $30"}, []string{"1 for $50", "300 for $24"}
		w.Require().Equal(acmeJune, w.upcoming(listed.ID), "Acme's preview")
		w.Require().Equal(globexJune, w.upcoming(special.ID), "Globex keeps the negotiated price")
		w.Require().Equal([]string{"100 for $10", "200 for $30"}, w.dashboard(acme, "2026-06-01", "2026-07-01"), "usage at each price")
		w.syncPlan(team)
		w.Require().Equal(acmeJune, w.upcoming(listed.ID), "a second sync changes nothing")

		w.advanceTo("2026-07-02")
		june := w.renewals(listed.ID, 1)[0]
		w.Require().Equal(acmeJune, chargedLines(june), "Acme's June")
		w.requireInvoice(june, invoiced{Subtotal: "90", Due: "90", Payment: types.PaymentStatusPending})
		june = w.renewals(special.ID, 1)[0]
		w.Require().Equal(globexJune, chargedLines(june), "Globex's June")
		w.requireInvoice(june, invoiced{Subtotal: "74", Due: "74", Payment: types.PaymentStatusPending})

		w.use(acme, tokens, "100")
		w.advanceTo("2026-08-02")
		july := w.renewals(listed.ID, 2)[1]
		w.Require().Equal([]string{"1 for $50", "100 for $15"}, chargedLines(july), "Acme's July has only the new price")

		initech := w.subscribe(w.customer("Initech").ID, team, dto.CreateSubscriptionRequest{})
		w.Require().Equal([]string{"1 for $60"}, chargedLines(w.invoices(initech.ID)[0]), "new customers pay the new fee")
	})
}

// upcoming lists what the subscription's next invoice will charge.
func (w *world) upcoming(subscriptionID string) []string {
	preview := w.nextInvoice(subscriptionID)
	lines := make([]string, 0, len(preview.LineItems))
	for _, line := range preview.LineItems {
		lines = append(lines, chargeText(line.Quantity, line.Amount))
	}
	slices.Sort(lines)
	return lines
}

// chargedLines lists what the invoice charges.
func chargedLines(inv *invoice.Invoice) []string {
	lines := make([]string, 0, len(inv.LineItems))
	for _, line := range inv.LineItems {
		lines = append(lines, chargeText(line.Quantity, line.Amount))
	}
	slices.Sort(lines)
	return lines
}

// dashboard lists the customer's usage and cost at each price for [from, to).
func (w *world) dashboard(customer *customer.Customer, from, to string) []string {
	usage := w.usage(customer, from, to)
	lines := make([]string, 0, len(usage.Items))
	for _, item := range usage.Items {
		lines = append(lines, chargeText(item.TotalUsage, item.TotalCost))
	}
	slices.Sort(lines)
	return lines
}

func chargeText(quantity, amount decimal.Decimal) string {
	return quantity.String() + " for $" + amount.String()
}

// renewals returns the subscription's renewal invoices, oldest first, of which there must be count.
func (w *world) renewals(subscriptionID string, count int) []*invoice.Invoice {
	w.T().Helper()
	raised := lo.Filter(w.invoices(subscriptionID), func(inv *invoice.Invoice, _ int) bool {
		return inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle)
	})
	w.Require().Len(raised, count)
	return raised
}

// reprice changes the price's amount from now on.
func (w *world) reprice(priceID, amount string) {
	_, err := service.NewPriceService(w.params).UpdatePrice(w.ctx, priceID, dto.UpdatePriceRequest{Amount: lo.ToPtr(dec(amount))})
	w.Require().NoError(err)
}

// syncPlan brings the plan's subscriptions up to its current prices, as the sync endpoint does.
func (w *world) syncPlan(planID string) {
	_, err := temporalservice.GetGlobalTemporalService().ExecuteWorkflow(w.ctx, types.TemporalPriceSyncV2Workflow, planID)
	w.Require().NoError(err)
	w.runStarted(clock.Now())
}
