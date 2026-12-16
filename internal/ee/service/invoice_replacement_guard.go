package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// rejectFundedInvoiceReplacement stops a void-and-replace on an invoice that has been paid
// or credited: the void would return that value to the customer's wallet while the
// replacement asks for it again. Paid invoices are corrected with a credit note.
func rejectFundedInvoiceReplacement(inv *invoice.Invoice) error {
	// Finalize marks a zero-total invoice SUCCEEDED without collecting anything.
	collected := inv.PaymentStatus.RecordsCollectedMoney() && !inv.Total.IsZero()
	if !inv.AmountPaid.IsPositive() && !collected {
		return nil
	}
	return ierr.NewError("invoice has payments recorded and cannot be replaced").
		WithHintf("invoice %s has payments recorded against it; issue a credit note instead", inv.ID).
		WithReportableDetails(map[string]any{
			"invoice_id":     inv.ID,
			"payment_status": inv.PaymentStatus,
			"amount_paid":    inv.AmountPaid,
		}).
		Mark(ierr.ErrInvalidOperation)
}

// voidForRecalculation voids the invoice a recalculation replaces, refusing one that has
// been paid under the same lock the void takes.
func (s *invoiceService) voidForRecalculation(ctx context.Context, id string) (*invoice.Invoice, error) {
	var voided *invoice.Invoice
	err := s.DB.WithTx(ctx, func(tx context.Context) error {
		locked, err := s.InvoiceRepo.GetForUpdate(tx, id)
		if err != nil {
			return err
		}
		if err := rejectFundedInvoiceReplacement(locked); err != nil {
			return err
		}

		voided, err = s.VoidInvoice(tx, id, dto.InvoiceVoidRequest{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return voided, nil
}
