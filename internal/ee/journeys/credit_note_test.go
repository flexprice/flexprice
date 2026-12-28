package journeys

import (
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// A customer pays a $100 invoice with the $40 in their wallet and $60 by bank transfer. Support refunds parts of it
// with credit notes and then voids it, and the customer gets their $100 back and no more.
func TestCreditNote_RefundsEndAtWhatWasPaid(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		w.wallet(acme.ID, types.WalletTypePostPaid, "40", "1")
		inv := w.billedNow(acme.ID, w.plan("Team", monthlyFee("100")))
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "60", Payment: types.PaymentStatusPending})
		w.pay(inv, "60")
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})

		// Support sends the first refund twice.
		refund := w.creditNote(inv, "30", "", true)
		repeated := w.creditNote(inv, "30", "", true)
		w.Require().Equal(refund.ID, repeated.ID, "one credit note for the repeated request")
		w.requireMoney("30", w.prepaidBalance(acme.ID), "refunded once")

		// Two drafts of $50 each fit in the $70 left, but together they do not.
		notes := service.NewCreditNoteService(w.params)
		fits, tooMuch := w.creditNote(inv, "50", "draft-1", false), w.creditNote(inv, "50", "draft-2", false)
		w.Require().NoError(notes.FinalizeCreditNote(w.ctx, fits.ID, nil))
		err := notes.FinalizeCreditNote(w.ctx, tooMuch.ID, nil)
		w.Require().True(ierr.IsValidation(err), "only $20 is left to refund, got %v", err)
		w.requireMoney("80", w.prepaidBalance(acme.ID), "after both credit notes")
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusPartiallyRefunded})

		w.void(inv)
		w.requireMoney("100", w.prepaidBalance(acme.ID), "the void returns the $20 not refunded yet")
		w.Require().Equal(types.PaymentStatusRefunded, w.invoice(&inv.ID).PaymentStatus)
	})
}

// A customer has not paid their $100 invoice. Support waives it with a credit note, then takes the note back.
func TestCreditNote_WaivedInvoiceIsOwedAgain(t *testing.T) {
	journey(t, "2026-01-01", func(w *world) {
		acme := w.customer("Acme")
		inv := w.billedNow(acme.ID, w.plan("Team", monthlyFee("100")))

		discount := w.creditNote(inv, "25", "", true)
		w.Require().Equal(types.CreditNoteTypeAdjustment, discount.CreditNoteType)
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "75", Payment: types.PaymentStatusPending})

		waiver := w.creditNote(inv, "75", "", true)
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})

		w.Require().NoError(service.NewCreditNoteService(w.params).VoidCreditNote(w.ctx, waiver.ID))
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "75", Payment: types.PaymentStatusPending})

		w.pay(inv, "75")
		w.requireInvoiceNow(inv, invoiced{Subtotal: "100", Due: "0", Payment: types.PaymentStatusSucceeded})
	})
}

// creditNote credits the amount against the invoice's only line, as a draft unless it is to be issued at once.
func (w *world) creditNote(inv *invoice.Invoice, amount, idempotencyKey string, issue bool) *dto.CreditNoteResponse {
	lines := w.invoice(&inv.ID).LineItems
	w.Require().Len(lines, 1)
	created, err := service.NewCreditNoteService(w.params).CreateCreditNote(w.ctx, &dto.CreateCreditNoteRequest{
		InvoiceID:         inv.ID,
		Reason:            types.CreditNoteReasonService,
		LineItems:         []dto.CreateCreditNoteLineItemRequest{{InvoiceLineItemID: lines[0].ID, Amount: dec(amount)}},
		IdempotencyKey:    lo.EmptyableToPtr(idempotencyKey),
		ProcessCreditNote: issue,
	})
	w.Require().NoError(err)
	return created
}

// prepaidBalance is what the customer can spend from their prepaid wallet, where refunds go.
func (w *world) prepaidBalance(customerID string) decimal.Decimal {
	owned, err := service.NewWalletService(w.params).GetWalletsByCustomerID(w.ctx, customerID)
	w.Require().NoError(err)
	prepaid := lo.Filter(owned, func(wallet *dto.WalletResponse, _ int) bool { return wallet.WalletType == types.WalletTypePrePaid })
	w.Require().Len(prepaid, 1)
	return prepaid[0].Balance
}
