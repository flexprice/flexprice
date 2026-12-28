package journeys

import (
	"cmp"
	"slices"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// From the middle of April a pay-as-you-go customer commits to 400 tokens a month at $0.08, and pays $0.25 beyond them.
// The list price rises a few days later. The dashboard, the preview and the invoice must all show the same amount.
func TestCommitment_DashboardMatchesTheBill(t *testing.T) {
	journey(t, "2026-04-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		sub := w.subscribe(acme.ID, w.plan("Pay as you go", perUnit(tokens, "0.10")), dto.CreateSubscriptionRequest{})

		w.advanceTo("2026-04-06")
		w.use(acme, tokens, "100")

		w.advanceTo("2026-04-16")
		w.commitUnits(sub.ID, tokens, "400", "0.08", "0.25")
		w.advanceTo("2026-04-18")
		w.use(acme, tokens, "150")
		w.requireMoney("26", w.nextInvoice(sub.ID).AmountDue, "100 at $0.10 and half a month's commitment, 200 at $0.08")
		w.requireMoney("26", w.usage(acme, "2026-04-01", "2026-04-19").TotalCost, "dashboard for the month to date")

		w.advanceTo("2026-04-21")
		_, err := service.NewSubscriptionService(w.params).UpdateSubscriptionLineItem(w.ctx, sub.LineItems[0].ID,
			dto.UpdateSubscriptionLineItemRequest{Amount: lo.ToPtr(dec("0.12"))})
		w.Require().NoError(err)
		w.advanceTo("2026-04-25")
		w.use(acme, tokens, "130")

		// April's 200 committed units go to the 150 used before the price change, then 50 of the 130 used after it.
		april := []string{"overage 20", "plain 10", "utilized 12", "utilized 4"}
		preview := w.nextInvoice(sub.ID)
		w.Require().Equal(april, chargesByKind(preview), "April preview")
		w.requireMoney("46", preview.AmountDue, "April preview")
		w.requireMoney("46", w.usage(acme, "2026-04-01", "2026-05-01").TotalCost, "April dashboard")
		w.requireMoney("10", w.usage(acme, "2026-04-01", "2026-04-16").TotalCost, "dashboard before the commitment")
		w.requireMoney("36", w.usage(acme, "2026-04-16", "2026-05-01").TotalCost, "dashboard since the commitment")

		w.advanceTo("2026-05-02")
		billed := w.onlyInvoice(sub.ID, "2026-04-01")
		w.Require().Equal(april, chargesByKind(dto.NewInvoiceResponse(billed)), "April invoice")
		w.requireInvoice(billed, invoiced{Subtotal: "46", Due: "46", Payment: types.PaymentStatusPending})
		w.requireMoney("46", w.usage(acme, "2026-04-01", "2026-05-01").TotalCost, "April dashboard once billed")

		// May uses 100 of the 400, so the unused 300 are billed too.
		w.advanceTo("2026-05-10")
		w.use(acme, tokens, "100")
		w.requireMoney("32", w.nextInvoice(sub.ID).AmountDue, "May preview")
		w.advanceTo("2026-06-02")
		billed = w.onlyInvoice(sub.ID, "2026-05-01")
		w.Require().Equal([]string{"true_up 24", "utilized 8"}, chargesByKind(dto.NewInvoiceResponse(billed)), "May invoice")
		w.requireInvoice(billed, invoiced{Subtotal: "32", Due: "32", Payment: types.PaymentStatusPending})
		w.requireMoney("32", w.usage(acme, "2026-05-01", "2026-06-01").TotalCost, "May dashboard once billed")
	})
}

// commitUnits makes the customer pay for at least units of the feature a month from now on, at the committed price, and
// the overage price for any beyond them.
func (w *world) commitUnits(subscriptionID string, feature *dto.FeatureResponse, units, committed, overage string) {
	_, err := service.NewCommitmentService(w.params).Create(w.ctx, dto.CreateCommitmentRequest{
		SubscriptionID: subscriptionID,
		Name:           "Committed " + feature.Name,
		Scope:          dto.CommitmentScopeInput{EntityType: types.CommitmentScopeMeter, EntityID: feature.MeterID},
		Type:           types.COMMITMENT_TYPE_QUANTITY,
		Value:          dec(units),
		Measurement:    types.CommitmentMeasurementBillingPeriod,
		Binding:        lo.ToPtr(true),
		CommittedPrice: &dto.CommitmentPriceInput{Amount: lo.ToPtr(dec(committed))},
		OveragePrice:   &dto.CommitmentPriceInput{Amount: lo.ToPtr(dec(overage))},
		StartDate:      clock.Now(),
	})
	w.Require().NoError(err)
}

// chargesByKind lists the invoice's lines, sorted, as how the commitment treated the usage and what that costs.
func chargesByKind(inv *dto.InvoiceResponse) []string {
	charges := make([]string, 0, len(inv.LineItems))
	for _, line := range inv.LineItems {
		kind := cmp.Or(line.Metadata[types.MetadataKeyCommitmentLineKind], "plain")
		charges = append(charges, kind+" "+line.Amount.String())
	}
	slices.Sort(charges)
	return charges
}
