package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer in an 18% tax region subscribes to a $100 plan with 10% off on the hosted payment page. Their first card
// is declined and the second works. Later they buy another plan with the card on file.
func TestCheckout_DeclinedThenPaid(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		gateway := w.connectGateway()
		acme := w.customer("Acme")
		w.taxEveryInvoice(types.TaxRateEntityTypeCustomer, acme.ID, "18")
		w.percentCoupon("PARTNER10", "10")
		sub := w.subscribe(acme.ID, w.plan("Team", monthlyFee("100")), checkout("PARTNER10"))
		checkoutInvoice, linkID := sub.CheckoutSession.CheckoutInvoiceID, w.checkoutLink(sub)

		// $100 less 10% is $90, plus $16.20 of tax.
		w.requireMoney("106.20", w.invoice(checkoutInvoice).AmountDue, "draft invoice")
		w.requireMoney("106.20", w.payment(sub.CheckoutSession.CheckoutPaymentID).Amount, "payment")
		w.Require().Equal(10620.0, gateway.objects[linkID]["amount"], "the link asks for the same in cents")

		gateway.notify(gateway.attempt(linkID, "failed"))
		w.Require().Equal(types.SubscriptionStatusDraft, w.subscription(sub.ID).SubscriptionStatus, "after the decline")
		w.requireMoney("106.20", w.invoice(checkoutInvoice).AmountRemaining, "still owed after the decline")

		captured := gateway.attempt(linkID, "captured")
		for _, delivery := range []string{"first webhook", "repeated webhook"} {
			gateway.notify(captured)
			w.Require().Equal(types.SubscriptionStatusActive, w.subscription(sub.ID).SubscriptionStatus, delivery)
			paid := w.onlyInvoice(sub.ID, "2026-01-01")
			w.requireInvoice(paid, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})
			w.requireMoney("10", paid.TotalDiscount, "discount after the %s", delivery)
			w.requireMoney("16.20", paid.TotalTax, "tax after the %s", delivery)
			w.requireMoney("106.20", paid.AmountPaid, "amount paid after the %s", delivery)
			gateway.requireHeld(10620, "after the "+delivery)
		}

		// The provider confirms this charge before it answers the request that made it.
		gateway.saveCard("Acme")
		gateway.beforeChargeReply = gateway.notify
		savedCard := checkout()
		savedCard.Checkout.PaymentProviderConfig = &types.CheckoutPaymentProviderConfig{
			CollectionMethod: types.CollectionMethodChargeAutomatically,
		}
		storage := w.subscribe(acme.ID, w.plan("Storage", monthlyFee("50")), savedCard)
		w.Require().Equal(types.CheckoutStatusCompleted, storage.CheckoutSession.CheckoutStatus)
		w.Require().Equal(types.SubscriptionStatusActive, w.subscription(storage.ID).SubscriptionStatus)
		w.requireInvoice(w.onlyInvoice(storage.ID, "2026-01-01"), invoiced{Subtotal: "50", Due: "0", Payment: types.PaymentStatusSucceeded})
		gateway.requireHeld(10620+5900, "after the second plan")
	})
}

// A parent company opens the payment page for itself and a subsidiary, and leaves it. The next day they start again.
func TestCheckout_AbandonedThenStartedAgain(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		gateway := w.connectGateway()
		acme, subsidiary := w.customer("Acme"), w.customer("Subsidiary")
		w.taxEveryInvoice(types.TaxRateEntityTypeCustomer, acme.ID, "18")
		w.percentCoupon("PARTNER10", "10")
		plan := w.plan("Team", monthlyFee("100"))

		forBoth := checkout("PARTNER10")
		forBoth.Inheritance = &dto.SubscriptionInheritanceConfig{GroupedInvoicingChildrenToCreate: []dto.GroupedInvoicingChildRequest{
			{ExternalCustomerID: subsidiary.ExternalID, PlanID: plan},
		}}
		abandoned := w.subscribe(acme.ID, plan, forBoth)
		linkID := w.checkoutLink(abandoned)
		w.Require().Equal("created", gateway.linkStatus(linkID))
		// Two $100 plans less 10% are $180, plus $32.40 of tax.
		w.requireMoney("212.40", w.invoice(abandoned.CheckoutSession.CheckoutInvoiceID).AmountDue, "one invoice for both")
		w.Require().Len(w.subscriptions(acme.ID), 1)
		w.Require().Len(w.subscriptions(subsidiary.ID), 1)

		w.advanceTo("2026-01-02")
		w.Require().Equal("expired", gateway.linkStatus(linkID))
		w.Require().Empty(w.subscriptions(acme.ID))
		w.Require().Empty(w.subscriptions(subsidiary.ID))
		w.Require().Equal(types.StatusDeleted, w.invoice(abandoned.CheckoutSession.CheckoutInvoiceID).Status)

		again := w.subscribe(acme.ID, plan, forBoth)
		w.requireMoney("212.40", w.invoice(again.CheckoutSession.CheckoutInvoiceID).AmountDue, "the same on the second attempt")
		gateway.notify(gateway.attempt(w.checkoutLink(again), "captured"))
		w.Require().Equal(types.SubscriptionStatusActive, w.subscriptions(acme.ID)[0].SubscriptionStatus)
		w.Require().Equal(types.SubscriptionStatusActive, w.subscriptions(subsidiary.ID)[0].SubscriptionStatus)
		gateway.requireHeld(21240, "for the second attempt")
	})
}

// checkout asks for a hosted payment page that starts the subscription once it is paid.
func checkout(couponCodes ...string) dto.CreateSubscriptionRequest {
	req := dto.CreateSubscriptionRequest{Checkout: &dto.CheckoutParams{
		PaymentParams: dto.PaymentParams{PaymentProvider: types.CheckoutPaymentProviderRazorpay},
	}}
	for _, code := range couponCodes {
		req.SubscriptionCoupons = append(req.SubscriptionCoupons, dto.SubscriptionCouponInput{CouponCode: code})
	}
	return req
}

func (w *world) checkoutLink(sub *dto.SubscriptionResponse) string {
	return lo.FromPtr(w.payment(sub.CheckoutSession.CheckoutPaymentID).GatewayTrackingID)
}

// subscriptions lists what the customer has, drafts included.
func (w *world) subscriptions(customerID string) []*dto.SubscriptionResponse {
	filter := types.NewNoLimitSubscriptionFilter()
	filter.CustomerID = customerID
	filter.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusDraft, types.SubscriptionStatusActive}
	found, err := service.NewSubscriptionService(w.params).ListSubscriptions(w.ctx, filter)
	w.Require().NoError(err)
	return found.Items
}
