package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// A customer in India buys a $100 plan on the hosted payment page and is billed in rupees with 18% tax. The exchange
// rate moves before they pay. The invoice is voided after that, and the refund pays for part of the usage they are billed
// for a month later.
func TestBillingCurrency_CheckoutRateChangeVoid(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		gateway := w.connectGateway()
		rate := w.rupeesPerDollar("83")
		acme := w.customer("Acme")
		w.billInRupees(acme.ID)
		w.taxEveryInvoice(types.TaxRateEntityTypeCustomer, acme.ID, "18")

		sub := w.subscribe(acme.ID, w.plan("Team", monthlyFee("100")), dto.CreateSubscriptionRequest{Checkout: &dto.CheckoutParams{
			PaymentParams: dto.PaymentParams{PaymentProvider: types.CheckoutPaymentProviderRazorpay},
		}})
		payment := w.payment(sub.CheckoutSession.CheckoutPaymentID)
		link := gateway.objects[lo.FromPtr(payment.GatewayTrackingID)]

		// $100 is ₹8,300, plus ₹1,494 of tax.
		w.requireRupees(sub.CheckoutSession.CheckoutInvoiceID, "8300", "1494", "9794")
		w.requireMoney("9794", payment.Amount, "payment")
		w.Require().Equal("inr", payment.Currency)
		w.Require().Equal(979400.0, link["amount"], "the link asks for the same in paise")
		w.Require().Equal("INR", link["currency"])

		w.changeRate(rate, "90")
		gateway.notify(gateway.attempt(link.id(), "captured"))
		paid := w.onlyInvoice(sub.ID, "2026-01-01")
		w.requireInvoice(paid, invoiced{Subtotal: "8300", Due: "0", Payment: types.PaymentStatusSucceeded})
		w.requireRupees(&paid.ID, "8300", "1494", "9794")
		gateway.requireHeld(979400, "after the payment")

		// ₹9,794 comes back at the 83 it was charged at, in the currency the plans are priced in.
		w.void(paid)
		refunded := w.balance(acme.ID)
		w.Require().Equal("usd", refunded.Currency)
		w.requireMoney("118", lo.FromPtr(refunded.RealTimeBalance), "refund")

		// They use $150 of calls, ₹13,500 at today's rate. The refund covers $118 of it, ₹10,620, and tax is on all of it.
		calls := w.meteredFeature("calls")
		usage := w.subscribe(acme.ID, w.plan("Calls", perUnit(calls, "1")), dto.CreateSubscriptionRequest{})
		w.use(acme, calls, "150")
		w.advanceTo("2026-02-02")
		w.requireInvoice(w.onlyInvoice(usage.ID, "2026-01-01"), invoiced{
			Subtotal: "13500", Credits: "10620", Due: "5310", Payment: types.PaymentStatusPending,
		})
		w.requireMoney("0", lo.FromPtr(w.balance(acme.ID).RealTimeBalance), "after the refund is spent")
	})
}

// The same customer is billed once for work priced in dollars before anyone has set an exchange rate, so the invoice stays
// a draft. By the time the rate is set and the invoice goes out, its tax rate has been retired.
func TestBillingCurrency_OneOffKeepsItsTax(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		w.billInRupees(acme.ID)
		gst := w.taxRate("GST", "18")

		var lines []dto.CreateInvoiceLineItemRequest
		for _, amount := range []string{"33.33", "33.33", "33.34"} {
			lines = append(lines, dto.CreateInvoiceLineItemRequest{
				DisplayName: lo.ToPtr("Onboarding"), Amount: dec(amount), Quantity: dec("1"),
			})
		}
		invoices := service.NewInvoiceService(w.params)
		_, err := invoices.CreateOneOffInvoice(w.ctx, dto.CreateInvoiceRequest{
			CustomerID: acme.ID, Currency: "usd", InvoiceType: types.InvoiceTypeOneOff,
			Subtotal: dec("100"), Total: dec("100"), AmountDue: dec("100"), LineItems: lines, TaxRates: []string{gst.ID},
		})
		w.Require().True(ierr.IsInvalidOperation(err), "no exchange rate to bill at, got %v", err)
		draft := w.onlyDraft(acme.ID)
		w.Require().Equal("usd", draft.Currency)
		w.requireMoney("118", draft.AmountDue, "draft in dollars")

		w.Require().NoError(service.NewTaxService(w.params).DeleteTaxRate(w.ctx, gst.ID))
		w.rupeesPerDollar("83.335")
		w.Require().NoError(invoices.FinalizeInvoice(w.ctx, draft.ID, dto.FinalizeInvoiceRequest{}))
		// $100 is ₹8,333.50, plus ₹1,500.03 of tax. Rounded one by one the lines would come to ₹8,333.51.
		w.requireRupees(&draft.ID, "8333.5", "1500.03", "9833.53")
		billed := decimal.Zero
		for _, line := range w.invoice(&draft.ID).LineItems {
			w.Require().True(line.Amount.IsPositive())
			billed = billed.Add(line.Amount)
		}
		w.requireMoney("8333.5", billed, "sum of the lines")
	})
}

// rupeesPerDollar sets the exchange rate for every customer.
func (w *world) rupeesPerDollar(rate string) *dto.FXRateResponse {
	created, err := service.NewFXRateService(w.params).CreateFXRate(w.ctx, dto.CreateFXRateRequest{
		Scope: types.FXRateScopeTenant, FromCurrency: "usd", ToCurrency: "inr", Rate: lo.ToPtr(dec(rate)),
	})
	w.Require().NoError(err)
	return created
}

func (w *world) changeRate(rate *dto.FXRateResponse, to string) {
	_, err := service.NewFXRateService(w.params).UpdateFXRate(w.ctx, rate.ID, dto.UpdateFXRateRequest{Rate: lo.ToPtr(dec(to))})
	w.Require().NoError(err)
}

func (w *world) billInRupees(customerID string) {
	_, err := service.NewCustomerService(w.params).UpdateCustomer(w.ctx, customerID, dto.UpdateCustomerRequest{BillingCurrency: lo.ToPtr("inr")})
	w.Require().NoError(err)
}

// onlyDraft returns the one invoice still waiting to be issued to the customer.
func (w *world) onlyDraft(customerID string) *dto.InvoiceResponse {
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
	drafts, err := service.NewInvoiceService(w.params).ListInvoices(w.ctx, filter)
	w.Require().NoError(err)
	w.Require().Len(drafts.Items, 1)
	return drafts.Items[0]
}

// requireRupees checks the invoice's amounts and that its tax record says the same.
func (w *world) requireRupees(invoiceID *string, subtotal, tax, total string) {
	w.T().Helper()
	inv := w.invoice(invoiceID)
	w.Require().Equal("inr", inv.Currency)
	w.requireMoney(subtotal, inv.Subtotal, "subtotal")
	w.requireMoney(tax, inv.TotalTax, "tax")
	w.requireMoney(total, inv.AmountDue, "amount due")

	filter := types.NewNoLimitTaxAppliedFilter()
	filter.EntityType, filter.EntityID = types.TaxRateEntityTypeInvoice, inv.ID
	applied, err := service.NewTaxService(w.params).ListTaxApplied(w.ctx, filter)
	w.Require().NoError(err)
	w.Require().Len(applied.Items, 1)
	w.Require().Equal("inr", applied.Items[0].Currency)
	w.requireMoney(tax, applied.Items[0].TaxAmount, "tax record")
}
