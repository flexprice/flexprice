package journeys

import (
	"slices"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/billingterm"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer pays for the launch and for March together, then agrees in late March that the deal ended on the 1st.
// Support voids that invoice. Only the launch is owed again.
func TestInstalments_DealEndedEarlyAndInvoiceVoided(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		sub := w.subscribe(acme.ID, w.plan("Pay as you go", perUnit(tokens, "0.10")), dto.CreateSubscriptionRequest{})
		deal := w.launchDeal(sub.ID, tokens)

		w.advanceTo("2026-01-10")
		w.use(acme, tokens, "3500")
		w.advanceTo("2026-02-02")
		january := w.onlyInvoice(sub.ID, "2026-01-01")
		w.requireInvoice(january, invoiced{
			Subtotal: "550", // January and February's instalments, and the $50 used beyond the committed $300
			Due:      "550",
			Payment:  types.PaymentStatusPending,
		})
		w.pay(january, "550")

		// The launch is confirmed after February's draft is computed and before it is issued.
		w.advanceTo("2026-02-10")
		w.use(acme, tokens, "1000")
		w.advanceTo("2026-03-01")
		w.renewalRun()
		w.runStarted(w.today().Add(90 * time.Minute))
		w.requireMoney("250", w.onlyInvoice(sub.ID, "2026-02-01").Subtotal, "February's draft before the launch")
		w.confirmLaunch(deal, "2026-02-27")
		w.advanceTo("2026-03-02")
		february := w.onlyInvoice(sub.ID, "2026-02-01")
		w.requireInvoice(february, invoiced{Subtotal: "450", Due: "450", Payment: types.PaymentStatusPending})
		w.pay(february, "450")

		w.advanceTo("2026-03-10")
		w.use(acme, tokens, "100")
		w.advanceTo("2026-03-20")
		ended, err := service.NewCommitmentService(w.params).Terminate(w.ctx, deal.ID, dto.TerminateCommitmentRequest{
			EffectiveAt: lo.ToPtr(date("2026-03-01")),
		})
		w.Require().NoError(err)
		w.Require().Nil(ended.TerminationInvoiceID, "everything owed is already invoiced")
		w.void(february)
		w.Require().Equal([]string{
			"Instalment 1 of 4 invoiced",
			"Instalment 2 of 4 invoiced",
			"Launch scheduled",
			"Instalment 3 of 4 cancelled", // due on the day the deal ended
			"Instalment 4 of 4 cancelled",
		}, w.instalments(deal.ID))
		w.requireMoney("450", w.balance(acme.ID).Balance, "the voided payment comes back as credits")

		w.advanceTo("2026-04-02")
		w.requireInvoice(w.onlyInvoice(sub.ID, "2026-03-01"), invoiced{
			Subtotal: "210", // the launch, and March's usage at the list price
			Credits:  "10",  // credits pay for usage only
			Due:      "200",
			Payment:  types.PaymentStatusPending,
		})

		w.advanceTo("2026-04-10")
		w.cancelNow(sub.ID)
		w.advanceTo("2026-05-02")
		w.Require().Len(w.invoices(sub.ID), 3, "cancelling bills nothing more")
	})
}

// A customer cancels mid-month, after the launch is confirmed and before it is invoiced. It is settled at once, and
// again when support voids the settlement by mistake.
func TestInstalments_SettledWhenSubscriptionCancelled(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		sub := w.subscribe(acme.ID, w.plan("Pay as you go", perUnit(tokens, "0.10")), dto.CreateSubscriptionRequest{})
		deal := w.launchDeal(sub.ID, tokens)
		w.advanceTo("2026-02-02")
		w.pay(w.onlyInvoice(sub.ID, "2026-01-01"), "500")

		w.advanceTo("2026-02-10")
		w.confirmLaunch(deal, "2026-02-10")
		w.advanceTo("2026-02-20")
		w.cancelNow(sub.ID)
		settlements := w.settlements(sub.ID)
		w.Require().Len(settlements, 1)
		w.requireInvoice(settlements[0], invoiced{Subtotal: "200", Due: "200", Payment: types.PaymentStatusPending})

		w.void(settlements[0])
		w.advanceTo("2026-04-02")
		settlements = w.settlements(sub.ID)
		w.Require().Len(settlements, 1, "settled again, once")
		w.requireInvoice(settlements[0], invoiced{Subtotal: "200", Due: "200", Payment: types.PaymentStatusPending})
		w.pay(settlements[0], "200")
		w.Require().Equal([]string{
			"Instalment 1 of 4 invoiced",
			"Instalment 2 of 4 invoiced",
			"Launch cancelled", // the settlement bills it instead
			"Settlement invoiced",
			"Instalment 3 of 4 cancelled",
			"Instalment 4 of 4 cancelled",
		}, w.instalments(deal.ID))
	})
}

// launchDeal commits the customer to $300 of usage in each of four months. The $1,200 is billed as $200 when the
// launch is confirmed and the rest at the start of each month.
func (w *world) launchDeal(subscriptionID string, feature *dto.FeatureResponse) *dto.CommitmentResponse {
	created, err := service.NewCommitmentService(w.params).Create(w.ctx, dto.CreateCommitmentRequest{
		SubscriptionID:   subscriptionID,
		Name:             "Launch deal",
		Scope:            dto.CommitmentScopeInput{EntityType: types.CommitmentScopeMeter, EntityID: feature.MeterID},
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		Value:            dec("300"),
		Measurement:      types.CommitmentMeasurementBillingPeriod,
		Binding:          lo.ToPtr(true),
		StartDate:        date("2026-01-01"),
		EndDate:          lo.ToPtr(date("2026-05-01")),
		CollectionMethod: lo.ToPtr(types.CommitmentCollectionBillingTerms),
		BillingTerms: []dto.BillingTermInput{{
			Kind:           types.BillingTermKindRecurring,
			ValueType:      types.BillingTermValueRemainder,
			InvoiceCadence: lo.ToPtr(types.InvoiceCadenceAdvance),
		}, {
			Kind:         types.BillingTermKindOnce,
			ValueType:    types.BillingTermValueFixed,
			Value:        lo.ToPtr(dec("200")),
			BillTrigger:  lo.ToPtr(types.InstalmentBillTriggerManual),
			InvoiceLabel: lo.ToPtr("Launch"),
		}},
	})
	w.Require().NoError(err)
	return created
}

func (w *world) confirmLaunch(deal *dto.CommitmentResponse, day string) {
	launch := slices.IndexFunc(deal.Instalments, func(i *billingterm.Instalment) bool { return i.InvoiceLabel == "Launch" })
	w.Require().GreaterOrEqual(launch, 0)
	_, err := service.NewCommitmentService(w.params).TriggerInstalment(w.ctx, deal.ID, deal.Instalments[launch].ID,
		dto.TriggerInstalmentRequest{BillOn: lo.ToPtr(date(day))})
	w.Require().NoError(err)
}

// instalments lists the commitment's instalments in billing order, each with its status.
func (w *world) instalments(commitmentID string) []string {
	listed, err := service.NewCommitmentService(w.params).ListInstalments(w.ctx, commitmentID, nil)
	w.Require().NoError(err)
	return lo.Map(listed.Items, func(i *billingterm.Instalment, _ int) string {
		return i.InvoiceLabel + " " + string(i.InstalmentStatus)
	})
}

// settlements are the invoices, voided ones aside, for instalments billed apart from the subscription's own invoices.
func (w *world) settlements(subscriptionID string) []*invoice.Invoice {
	apart := []string{string(types.InvoiceBillingReasonCommitmentTermination), string(types.InvoiceBillingReasonBillingTerms)}
	return lo.Filter(w.invoices(subscriptionID), func(inv *invoice.Invoice, _ int) bool {
		return slices.Contains(apart, inv.BillingReason) && inv.InvoiceStatus != types.InvoiceStatusVoided
	})
}

func (w *world) cancelNow(subscriptionID string) {
	w.cancel(subscriptionID, dto.CancelSubscriptionRequest{
		CancellationType:               types.CancellationTypeImmediate,
		CancelImmediatelyInvoicePolicy: types.CancelImmediatelyInvoicePolicyGenerateInvoice,
	})
}
