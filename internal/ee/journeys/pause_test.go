package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A seasonal customer pays $868 a month up front ($31 a day in February, $28 in March) and, from March, spends at
// least $100 a month on tokens. It pauses when it is quiet, and one day does not come back.
func TestPause_AcrossRenewalsWithAMinimum(t *testing.T) {
	journey(t, "2026-02-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		sub := w.subscribe(acme.ID, w.plan("Team", monthlyFee("868"), perUnit(tokens, "0.10")), dto.CreateSubscriptionRequest{
			CollectionMethod: lo.ToPtr(types.CollectionMethodSendInvoice),
			PaymentBehavior:  lo.ToPtr(types.PaymentBehaviorDefaultIncomplete),
			Commitments:      []dto.CreateCommitmentRequest{monthlyMinimum("100", "2026-03-01")},
		})
		w.pay(w.onlyInvoice(sub.ID, "2026-02-01"), "868")

		// Six days off before using anything, credited back. Tokens used while paused are not billed.
		w.advanceTo("2026-02-05")
		w.pause(sub.ID, &dto.PauseSubscriptionRequest{ProrationBehavior: types.ProrationBehaviorCreateProrations})
		w.advanceTo("2026-02-10")
		w.use(acme, tokens, "1000")
		w.advanceTo("2026-02-11")
		w.resume(sub.ID)
		w.use(acme, tokens, "120")

		// Two more days off, not credited, that would have cancelled the subscription after three.
		w.advanceTo("2026-02-20")
		w.pause(sub.ID, &dto.PauseSubscriptionRequest{PauseGracePeriodDays: lo.ToPtr(3)})
		w.advanceTo("2026-02-22")
		w.resume(sub.ID)
		w.use(acme, tokens, "80")

		w.advanceTo("2026-03-02")
		february := w.closingInvoice(sub.ID, "2026-02-01")
		w.requireInvoice(february, invoiced{
			Subtotal: "888", // 200 tokens at $0.10 and March's $868
			Due:      "888",
			Payment:  types.PaymentStatusPending,
		})
		w.requireMoney("186", w.balance(acme.ID).Balance, "6 paused days at $31")

		w.use(acme, tokens, "300")
		w.advanceTo("2026-03-10")
		w.pause(sub.ID, &dto.PauseSubscriptionRequest{ProrationBehavior: types.ProrationBehaviorCreateProrations})
		w.pay(february, "888")
		w.Require().Equal(types.SubscriptionStatusPaused, w.subscription(sub.ID).SubscriptionStatus, "paying does not resume")
		w.advanceTo("2026-03-15")
		w.resume(sub.ID)
		w.Require().Equal(types.SubscriptionStatusActive, w.subscription(sub.ID).SubscriptionStatus)
		w.use(acme, tokens, "200")

		w.advanceTo("2026-04-02")
		w.requireInvoice(w.closingInvoice(sub.ID, "2026-03-01"), invoiced{
			Subtotal: "968", // 500 tokens at $0.10, $50 to reach the minimum, and April's $868
			Credits:  "50",  // credits pay for usage only
			Due:      "918",
			Payment:  types.PaymentStatusPending,
		})
		w.requireMoney("276", w.balance(acme.ID).Balance, "$186 less $50 used, plus 5 paused days at $28")

		// Still paused when the month ends, so the subscription ends too. April's minimum is owed, May's fee is not.
		w.advanceTo("2026-04-11")
		w.pause(sub.ID, &dto.PauseSubscriptionRequest{ProrationBehavior: types.ProrationBehaviorCreateProrations})
		w.advanceTo("2026-05-02")
		w.Require().Equal(types.SubscriptionStatusCancelled, w.subscription(sub.ID).SubscriptionStatus)
		w.requireInvoice(w.closingInvoice(sub.ID, "2026-04-01"), invoiced{Subtotal: "100", Due: "100", Payment: types.PaymentStatusPending})
		w.requireMoney("854.67", w.balance(acme.ID).Balance, "$276 plus 20 of April's 30 days of $868")
		w.Require().Len(w.invoices(sub.ID), 4, "the opening invoice and one for each month")
	})
}

// monthlyMinimum commits the customer to spend at least the amount on usage every month from the day on.
func monthlyMinimum(amount, from string) dto.CreateCommitmentRequest {
	return dto.CreateCommitmentRequest{
		Name:        "Monthly minimum",
		Scope:       dto.CommitmentScopeInput{EntityType: types.CommitmentScopeSubscription},
		Type:        types.COMMITMENT_TYPE_AMOUNT,
		Value:       dec(amount),
		Measurement: types.CommitmentMeasurementBillingPeriod,
		Binding:     lo.ToPtr(true),
		StartDate:   date(from),
	}
}

func (w *world) pause(subscriptionID string, req *dto.PauseSubscriptionRequest) {
	_, err := service.NewSubscriptionService(w.params).PauseSubscription(w.ctx, subscriptionID, req)
	w.Require().NoError(err)
}

func (w *world) resume(subscriptionID string) {
	_, err := service.NewSubscriptionService(w.params).ResumeSubscription(w.ctx, subscriptionID, &dto.ResumeSubscriptionRequest{})
	w.Require().NoError(err)
}

// closingInvoice returns the one invoice raised at the end of the period that started on the day. An invoice skipped at
// $0 counts too: it is still the period's invoice.
func (w *world) closingInvoice(subscriptionID, periodStart string) *invoice.Invoice {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionCycle
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusSkipped, types.InvoiceStatusFinalized}
	stored, err := w.params.InvoiceRepo.List(w.ctx, filter)
	w.Require().NoError(err)

	matching := lo.Filter(stored, func(inv *invoice.Invoice, _ int) bool { return inv.PeriodStart.Equal(date(periodStart)) })
	w.Require().Len(matching, 1, "invoices closing the period from %s", periodStart)
	return matching[0]
}
