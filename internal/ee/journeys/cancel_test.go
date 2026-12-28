package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Three customers buy the same plan and add-ons, one of which starts next month, with $20 of credits a month. They
// leave in the three ways the API offers: at once, at the end of the month, and on a date in the next one.
func TestCancel_AtOnceAtPeriodEndAndOnDate(t *testing.T) {
	journey(t, "2026-07-01", func(w *world) {
		tokens := w.meteredFeature("tokens")
		plan := w.plan("Pro", monthlyFee("310"), perUnit(tokens, "0.10"))
		addons := []dto.AddAddonToSubscriptionRequest{
			{AddonID: w.addon("Support", monthlyFee("31"))},
			{AddonID: w.addon("Single sign-on", monthlyFee("62")), StartDate: lo.ToPtr(date("2026-08-01"))},
		}
		signUp := func(name string) (*customer.Customer, string) {
			joined := w.customer(name)
			sub := w.subscribe(joined.ID, plan, dto.CreateSubscriptionRequest{
				BillingCycle:      types.BillingCycleCalendar,
				ProrationBehavior: types.ProrationBehaviorCreateProrations,
				SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
					Addons:       addons,
					CreditGrants: []dto.CreateCreditGrantRequest{monthlyCredits("20")},
				},
			})
			w.requireInvoice(w.onlyInvoice(sub.ID, "2026-07-01"), invoiced{Subtotal: "341", Due: "341", Payment: types.PaymentStatusPending})
			return joined, sub.ID
		}
		hasty, hastySub := signUp("Hasty")
		tidy, tidySub := signUp("Tidy")
		planner, plannerSub := signUp("Planner")

		w.advanceTo("2026-07-06")
		for _, using := range []*customer.Customer{hasty, tidy, planner} {
			w.use(using, tokens, "500")
		}

		// Leaving on July 11 returns the fees for the days after it. Usage so far is billed, less the credits.
		w.advanceTo("2026-07-11")
		refund := w.cancel(hastySub, dto.CancelSubscriptionRequest{
			CancellationType:               types.CancellationTypeImmediate,
			ProrationBehavior:              types.ProrationBehaviorCreateProrations,
			CancelImmediatelyInvoicePolicy: types.CancelImmediatelyInvoicePolicyGenerateInvoice,
		})
		w.requireMoney("231", refund, "21 of 31 days: 210 of the plan's fee and 21 of support's")
		w.requireMoney("231", w.balance(hasty.ID).Balance, "the refund is credited; the monthly credits are used")
		w.requireInvoice(w.invoiceDated(hastySub, "2026-07-11"), invoiced{
			Subtotal: "50", Credits: "20", Due: "30", Payment: types.PaymentStatusPending,
		})
		w.Require().Equal(date("2026-07-11"), w.requireEnded(hastySub, "2026-07-11").CurrentPeriodEnd, "its period ends with it")

		// The other two only announce it: nothing ends yet.
		w.cancel(tidySub, dto.CancelSubscriptionRequest{CancellationType: types.CancellationTypeEndOfPeriod})
		w.cancel(plannerSub, dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeScheduledDate,
			CancelAt:         lo.ToPtr(date("2026-08-11")),
		})
		w.advanceTo("2026-07-20")
		w.requireRunning(tidySub)
		w.requireRunning(plannerSub)
		w.requireMoney("20", w.balance(tidy.ID).Balance, "July's credits are still there")
		w.use(tidy, tokens, "300")
		w.use(planner, tokens, "300")

		w.advanceTo("2026-08-02")
		final := w.invoiceDated(tidySub, "2026-08-01")
		w.Require().Equal(types.InvoiceStatusFinalized, final.InvoiceStatus)
		w.requireMoney("80", final.Subtotal, "all of July's usage and no August fee")
		w.requireEnded(tidySub, "2026-08-01")

		// August is billed for the 10 days that are left: 100 for the plan, 10 for support, 20 for single sign-on.
		renewal := w.invoiceDated(plannerSub, "2026-08-01")
		w.requireInvoice(renewal, invoiced{Subtotal: "210", Credits: "20", Due: "190", Payment: types.PaymentStatusPending})
		w.use(planner, tokens, "700")

		w.advanceTo("2026-08-12")
		w.Require().Equal(date("2026-08-11"), w.requireEnded(plannerSub, "2026-08-11").CurrentPeriodEnd, "its period ends with it")
		last := w.invoiceDated(plannerSub, "2026-08-11")
		w.Require().Equal(types.InvoiceStatusFinalized, last.InvoiceStatus)
		w.requireMoney("70", last.Subtotal, "usage until the last day; the fees were billed on August 1")

		w.advanceTo("2026-10-02")
		w.Require().Len(w.invoices(hastySub), 2)
		w.Require().Len(w.invoices(tidySub), 2)
		w.Require().Len(w.invoices(plannerSub), 3)
	})
}

func (w *world) requireRunning(subscriptionID string) {
	w.T().Helper()
	subscriptions := service.NewSubscriptionService(w.params)
	sub, err := subscriptions.GetSubscription(w.ctx, subscriptionID)
	w.Require().NoError(err)
	w.Require().Equal(types.SubscriptionStatusActive, sub.SubscriptionStatus)
	addons, err := subscriptions.GetActiveAddonAssociations(w.ctx, subscriptionID)
	w.Require().NoError(err)
	w.Require().NotEmpty(addons.Items, "add-ons run until the subscription ends")
}

func (w *world) requireEnded(subscriptionID, day string) *dto.SubscriptionResponse {
	w.T().Helper()
	subscriptions := service.NewSubscriptionService(w.params)
	sub, err := subscriptions.GetSubscription(w.ctx, subscriptionID)
	w.Require().NoError(err)
	w.Require().Equal(types.SubscriptionStatusCancelled, sub.SubscriptionStatus)
	w.Require().Equal(date(day), lo.FromPtr(sub.CancelledAt), "cancelled on")
	addons, err := subscriptions.GetActiveAddonAssociations(w.ctx, subscriptionID)
	w.Require().NoError(err)
	w.Require().Empty(addons.Items, "add-ons end with the subscription")
	return sub
}
