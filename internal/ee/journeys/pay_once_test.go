package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// A customer is billed $100 three times. They have a payment link for the first invoice but pay it by saved card, the
// second is voided while its link is out, and the request to charge the third is sent twice.
func TestPayOnce_LinkSavedCardAndWebhook(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		gateway := w.connectGateway()
		acme := w.customer("Acme")
		plan := w.plan("Team", monthlyFee("100"))

		first := w.billedNow(acme.ID, plan)
		link := w.startPayment(first, types.PaymentMethodTypePaymentLink, "")
		linkID := lo.FromPtr(link.GatewayTrackingID)
		w.Require().Equal(types.PaymentStatusPending, link.PaymentStatus)
		w.Require().Equal(10000.0, gateway.objects[linkID]["amount"], "the link asks for $100 in cents")
		w.requireInvoiceNow(first, invoiced{Subtotal: "100", Due: "100", Payment: types.PaymentStatusPending})

		// The bank reports the first charge as failed, so the customer's card is charged again.
		gateway.saveCard("Acme")
		declined := gateway.chargeFor(w.startPayment(first, types.PaymentMethodTypeCard, ""))
		declined["status"] = "failed"
		gateway.notify(declined)
		w.requireInvoiceNow(first, invoiced{Subtotal: "100", Due: "100", Payment: types.PaymentStatusPending})

		charged := gateway.chargeFor(w.startPayment(first, types.PaymentMethodTypeCard, ""))
		gateway.notify(charged)
		w.Require().Equal("cancelled", gateway.linkStatus(linkID), "the link is of no use once the card paid")
		w.Require().Equal(types.PaymentStatusVoided, w.payment(&link.ID).PaymentStatus)

		// The webhook comes again, and then the bank captures the charge it had reported as failed.
		gateway.notify(charged)
		declined["status"] = "captured"
		gateway.notify(declined)
		w.requireInvoiceNow(first, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})
		w.requireMoney("100", w.invoice(&first.ID).AmountPaid, "paid once")
		gateway.requireHeld(10000, "after refunding the late capture")

		second := w.billedNow(acme.ID, plan)
		unusedLink := w.startPayment(second, types.PaymentMethodTypePaymentLink, "")
		w.void(second)
		w.Require().Equal("cancelled", gateway.linkStatus(lo.FromPtr(unusedLink.GatewayTrackingID)), "a voided invoice cannot be paid")
		w.Require().Equal(types.PaymentStatusVoided, w.payment(&unusedLink.ID).PaymentStatus)

		third := w.billedNow(acme.ID, plan)
		charge := w.startPayment(third, types.PaymentMethodTypeCard, "charge-third-invoice")
		repeated := w.startPayment(third, types.PaymentMethodTypeCard, "charge-third-invoice")
		w.Require().Equal(charge.ID, repeated.ID, "one payment for the repeated request")
		gateway.notify(gateway.chargeFor(charge))
		w.requireInvoiceNow(third, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})
		gateway.requireHeld(20000, "for the two paid invoices")
	})
}

// startPayment asks the gateway for everything due on the invoice, by a payment link or by the card on file.
func (w *world) startPayment(inv *invoice.Invoice, method types.PaymentMethodType, idempotencyKey string) *dto.PaymentResponse {
	started, err := service.NewPaymentService(w.params).CreatePayment(w.ctx, &dto.CreatePaymentRequest{
		IdempotencyKey:    idempotencyKey,
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: method,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeRazorpay),
		Currency:          inv.Currency,
		ProcessPayment:    true,
	})
	w.Require().NoError(err)
	return started
}

// chargeFor returns the provider's own payment for one we started.
func (g *gateway) chargeFor(started *dto.PaymentResponse) providerObject {
	var charges []providerObject
	for _, object := range g.objects {
		notes, _ := object["notes"].(map[string]any)
		if object["method"] == "card" && notes["flexprice_payment_id"] == started.ID {
			charges = append(charges, object)
		}
	}
	g.w.Require().Len(charges, 1, "charges for payment %s", started.ID)
	return charges[0]
}
