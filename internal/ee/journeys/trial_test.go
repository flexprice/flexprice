package journeys

import (
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A company in a place with 10% sales tax tries the product for two weeks, asks for one more week, then pays for its
// first month. Nothing it uses during the trial is ever charged.
func TestTrial_ExtendedThenPaid(t *testing.T) {
	journey(t, "2026-01-05", func(w *world) {
		w.taxEveryInvoice(types.TaxRateEntityTypeTenant, types.GetTenantID(w.ctx), "10")
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		sub := w.subscribe(acme.ID, w.plan("Team", monthlyFee("100"), perUnit(tokens, "0.10")), dto.CreateSubscriptionRequest{
			CollectionMethod:           lo.ToPtr(types.CollectionMethodSendInvoice),
			PaymentBehavior:            lo.ToPtr(types.PaymentBehaviorDefaultIncomplete),
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{TrialPeriodDays: lo.ToPtr(14)},
		})
		opening := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionTrialStart)
		w.requireInvoice(opening, invoiced{Subtotal: "0", Due: "0", Payment: types.PaymentStatusPending})
		w.requireMoney("0", opening.TotalTax, "tax on a free trial")

		w.advanceTo("2026-01-15")
		w.use(acme, tokens, "500")
		w.moveTrialEnd(sub.ID, "2026-01-26")

		w.advanceTo("2026-01-21")
		trialing := w.subscription(sub.ID)
		w.Require().Equal(types.SubscriptionStatusTrialing, trialing.SubscriptionStatus, "two days past the first end date")
		w.Require().Equal(date("2026-01-26"), lo.FromPtr(trialing.TrialEnd))
		w.Require().Len(w.invoices(sub.ID), 1, "nothing to pay while the trial runs")

		w.advanceTo("2026-01-27")
		w.Require().Equal(types.SubscriptionStatusIncomplete, w.subscription(sub.ID).SubscriptionStatus, "waiting for the first payment")
		first := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionTrialEnd)
		w.requireInvoice(first, invoiced{Subtotal: "100", Due: "110", Payment: types.PaymentStatusPending})
		w.requireMoney("10", first.TotalTax, "10% of $100; the trial's 500 tokens are free")

		w.pay(first, "110")
		w.requireInvoice(w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionTrialEnd), invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})
		paid := w.subscription(sub.ID)
		w.Require().Equal(types.SubscriptionStatusActive, paid.SubscriptionStatus)
		w.Require().Equal(date("2026-01-26"), paid.CurrentPeriodStart)
		w.Require().Equal(date("2026-02-26"), paid.CurrentPeriodEnd, "a whole month from the extended end date")
		w.Require().Equal([]types.WebhookEventName{
			types.WebhookEventSubscriptionCreated,
			types.WebhookEventSubscriptionUpdated,
			types.WebhookEventSubscriptionUpdated,
			types.WebhookEventSubscriptionActivated,
		}, w.subscriptionEvents(), "created, extended, trial over, paid")

		w.use(acme, tokens, "200")
		w.advanceTo("2026-02-27")
		renewal := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionCycle)
		w.requireInvoice(renewal, invoiced{Subtotal: "120", Due: "132", Payment: types.PaymentStatusPending})
		w.requireMoney("12", renewal.TotalTax, "10% of the next month's $100 and 200 tokens at $0.10")
		w.Require().Equal(date("2026-03-26"), w.subscription(sub.ID).CurrentPeriodEnd, "renews on the 26th from now on")
		w.Require().Len(w.invoices(sub.ID), 3)
	})
}

func (w *world) moveTrialEnd(subscriptionID, day string) {
	_, err := service.NewSubscriptionModificationService(w.params).Execute(w.ctx, subscriptionID, dto.ExecuteSubscriptionModifyRequest{
		Type: dto.SubscriptionModifyTypeTrialEnd,
		TrialEndParams: &dto.SubModifyTrialEndRequest{
			Action:      dto.TrialEndActionScheduledDate,
			NewTrialEnd: lo.ToPtr(date(day)),
		},
	})
	w.Require().NoError(err)
}

// subscriptionEvents names the subscription webhooks sent so far.
func (w *world) subscriptionEvents() []types.WebhookEventName {
	var names []types.WebhookEventName
	for _, event := range w.GetPublishedWebhooks() {
		if strings.HasPrefix(string(event.EventName), "subscription.") {
			names = append(names, event.EventName)
		}
	}
	return names
}
