package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer pays a quarterly platform fee, with seats and tokens priced by the month. They sign up on January 31, so
// calendar billing gives them a short first period, and they buy a monthly support add-on before it ends.
func TestMultiCadence_ShortFirstPeriodThenFullQuarter(t *testing.T) {
	journey(t, "2026-01-31", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		quarterlyCredits := monthlyCredits("90")
		quarterlyCredits.Period = lo.ToPtr(types.CREDIT_GRANT_PERIOD_QUARTER)

		plan := w.plan("Scale", quarterlyFee("900"), monthlyFee("310"), perUnit(tokens, "0.10"))
		sub := w.subscribe(acme.ID, plan, dto.CreateSubscriptionRequest{
			BillingPeriod:              types.BILLING_PERIOD_QUARTER,
			BillingCycle:               types.BillingCycleCalendar,
			ProrationBehavior:          types.ProrationBehaviorCreateProrations,
			IncludePriceIDs:            w.everyPriceOf(plan),
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{CreditGrants: []dto.CreateCreditGrantRequest{quarterlyCredits}},
		})
		w.Require().Equal(date("2026-04-01"), sub.CurrentPeriodEnd, "the first period ends with the calendar quarter")

		opening := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionCreate)
		w.requireInvoice(opening, invoiced{Subtotal: "1230", Due: "1230", Payment: types.PaymentStatusPending})
		w.Require().Equal([]string{
			"Scale 2026-01-31 to 2026-02-01: 10",  // 310 x 1 of 31 days
			"Scale 2026-01-31 to 2026-04-01: 600", // 900 x 60 of 90 days
			"Scale 2026-02-01 to 2026-03-01: 310",
			"Scale 2026-03-01 to 2026-04-01: 310",
		}, billedLines(opening))
		w.requireMoney("60", w.balance(acme.ID).Balance, "credits are prorated like the fee: 90 x 60 of 90 days")

		w.advanceTo("2026-02-11")
		w.use(acme, tokens, "100")
		w.attach(sub.ID, w.addon("Support", monthlyFee("56")))
		support := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionUpdate)
		w.requireInvoice(support, invoiced{Subtotal: "92", Due: "92", Payment: types.PaymentStatusPending}) // 56 x 18 of 28 days, then 56 for March

		w.advanceTo("2026-03-11")
		w.use(acme, tokens, "200")

		w.advanceTo("2026-04-01")
		w.renewalRun()
		secondQuarter := []string{
			"Scale 2026-04-01 to 2026-05-01: 310",
			"Scale 2026-04-01 to 2026-07-01: 900",
			"Scale 2026-05-01 to 2026-06-01: 310",
			"Scale 2026-06-01 to 2026-07-01: 310",
			"Support 2026-04-01 to 2026-05-01: 56",
			"Support 2026-05-01 to 2026-06-01: 56",
			"Support 2026-06-01 to 2026-07-01: 56",
			"tokens 2026-02-01 to 2026-03-01: 10",
			"tokens 2026-03-01 to 2026-04-01: 20",
		}
		for range 2 {
			w.recalculate(w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionCycle))
			draft := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionCycle)
			w.Require().Equal(secondQuarter, billedLines(draft), "recalculating a draft does not change it")
		}

		w.advanceTo("2026-04-02")
		renewal := w.invoiceFor(sub.ID, types.InvoiceBillingReasonSubscriptionCycle)
		w.requireInvoice(renewal, invoiced{Subtotal: "2028", Credits: "30", Due: "1998", Payment: types.PaymentStatusPending})
		w.Require().Equal(secondQuarter, billedLines(renewal))

		w.advanceTo("2026-05-10")
		w.use(acme, tokens, "400")
		w.advanceTo("2026-07-02")
		july := w.onlyInvoice(sub.ID, "2026-04-01")
		w.requireInvoice(july, invoiced{Subtotal: "2038", Credits: "40", Due: "1998", Payment: types.PaymentStatusPending}) // 900 + 3 x 310 + 3 x 56, and 40 of usage
	})
}

func quarterlyFee(amount string) dto.CreatePriceRequest {
	fee := monthlyFee(amount)
	fee.BillingPeriod = types.BILLING_PERIOD_QUARTER
	return fee
}

// everyPriceOf selects all the plan's prices, whatever period they are billed for.
func (w *world) everyPriceOf(planID string) *[]string {
	prices, err := service.NewPriceService(w.params).GetPricesByPlanID(w.ctx, dto.GetPricesByPlanRequest{PlanID: planID})
	w.Require().NoError(err)
	ids := lo.Map(prices.Items, func(price *dto.PriceResponse, _ int) string { return price.ID })
	return &ids
}

func (w *world) recalculate(draft *invoice.Invoice) {
	_, err := service.NewInvoiceService(w.params).RecalculateInvoiceV2(w.ctx, draft.ID, false)
	w.Require().NoError(err)
}
