package journeys

import (
	"slices"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer negotiated a $20 fee, gets $5 off every month and pays 20% tax. Halfway through June they move to a
// bigger plan with cheaper tokens.
func TestPlanChange_QuoteMatchesTheBill(t *testing.T) {
	journey(t, "2026-06-01", func(w *world) {
		acme := w.customer("Acme")
		tokens := w.meteredFeature("tokens")
		starter := w.plan("Starter", monthlyFee("30"), perUnit(tokens, "0.10"))
		pro := w.plan("Pro", monthlyFee("100"), perUnit(tokens, "0.05"))
		w.taxRate("VAT", "20")
		w.monthlyDiscount("5")

		sub := w.subscribe(acme.ID, starter, dto.CreateSubscriptionRequest{
			SubscriptionCreationConfig: dto.SubscriptionCreationConfig{
				OverrideLineItems:   negotiated(w.planPrice(starter, types.PRICE_TYPE_FIXED), "20"),
				SubscriptionCoupons: []dto.SubscriptionCouponInput{{CouponCode: "MONTHLY"}},
				TaxRateOverrides:    []*dto.TaxRateOverride{{TaxRateCode: "VAT", Currency: "usd", AutoApply: true}},
			},
		})
		w.Require().Equal(
			bill{Lines: []string{"20"}, Discount: "5", Tax: "3", Total: "18"},
			w.billFor(sub.ID, types.InvoiceBillingReasonSubscriptionCreate),
			"June's negotiated fee less the discount",
		)

		w.advanceTo("2026-06-10")
		w.use(acme, tokens, "100")

		// 15 of June's 30 days are left: half of Pro's $100, less half of the $20 fee. June already had its $5 off.
		w.advanceTo("2026-06-16")
		subscriptions := service.NewSubscriptionService(w.params)
		toPro := dto.SubscriptionChangeV2Request{TargetPlanID: pro, ProrationBehavior: types.ProrationBehaviorCreateProrations}
		upgrade := bill{Lines: []string{"-10", "50"}, Discount: "0", Tax: "8", Total: "48"}
		quote, err := subscriptions.PreviewPlanChange(w.ctx, sub.ID, toPro)
		w.Require().NoError(err)
		w.Require().Len(quote.ChangedResources.Invoices, 1)
		w.Require().Equal(upgrade, billOf(quote.ChangedResources.Invoices[0].Invoice), "upgrade quote")
		w.Require().Len(w.invoices(sub.ID), 1, "a quote bills nothing")

		_, err = subscriptions.ExecutePlanChange(w.ctx, sub.ID, toPro, clock.Now())
		w.Require().NoError(err)
		w.Require().Equal(upgrade, w.billFor(sub.ID, types.InvoiceBillingReasonSubscriptionUpdate), "upgrade invoice")

		// 100 tokens at Starter's $0.10, 200 at Pro's $0.05 and July's Pro fee, less $5.
		w.advanceTo("2026-06-20")
		w.use(acme, tokens, "200")
		renewal := bill{Lines: []string{"10", "10", "100"}, Discount: "5", Tax: "23", Total: "138"}
		w.Require().Equal(renewal, billOf(w.nextInvoice(sub.ID)), "next invoice preview")

		w.advanceTo("2026-07-02")
		w.Require().Equal(renewal, w.billFor(sub.ID, types.InvoiceBillingReasonSubscriptionCycle), "July renewal")
		w.Require().Len(w.invoices(sub.ID), 3)
	})
}

// bill is what a quote and its invoice must agree on: the line amounts, in order of their text, and the totals.
type bill struct {
	Lines    []string
	Discount string
	Tax      string
	Total    string
}

func billOf(inv *dto.InvoiceResponse) bill {
	lines := make([]string, 0, len(inv.LineItems))
	for _, line := range inv.LineItems {
		lines = append(lines, line.Amount.String())
	}
	slices.Sort(lines)
	return bill{Lines: lines, Discount: inv.TotalDiscount.String(), Tax: inv.TotalTax.String(), Total: inv.AmountDue.String()}
}

// billFor reads the subscription's one invoice raised for the reason, which must be finalized.
func (w *world) billFor(subscriptionID string, reason types.InvoiceBillingReason) bill {
	w.T().Helper()
	raised := w.invoiceFor(subscriptionID, reason)
	w.Require().Equal(types.InvoiceStatusFinalized, raised.InvoiceStatus)
	return billOf(dto.NewInvoiceResponse(raised))
}

// monthlyDiscount creates a coupon for an amount off every invoice of a period.
func (w *world) monthlyDiscount(amount string) {
	_, err := service.NewCouponService(w.params).CreateCoupon(w.ctx, dto.CreateCouponRequest{
		Name:       "Monthly discount",
		CouponCode: lo.ToPtr("MONTHLY"),
		Type:       types.CouponTypeFixed,
		AmountOff:  lo.ToPtr(dec(amount)),
		Currency:   lo.ToPtr("usd"),
		Cadence:    types.CouponCadenceForever,
	})
	w.Require().NoError(err)
}
