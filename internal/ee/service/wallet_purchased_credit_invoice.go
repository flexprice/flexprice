package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// checkPurchasedCreditInvoice rejects a paid invoice that is not the one the server issued for
// the pending credit purchase tx, so paying any other invoice cannot grant its credits.
// The issued invoice shares the purchase's idempotency key, which only one invoice that is
// not voided can hold; voiding it fails the purchase, so a copy or replacement never pays it.
func (s *walletService) checkPurchasedCreditInvoice(ctx context.Context, tx *wallet.Transaction, paidInvoiceID string) error {
	if tx.IdempotencyKey == "" {
		return errNotPurchaseInvoice(paidInvoiceID, tx.ID)
	}

	issued, err := s.InvoiceRepo.GetByIdempotencyKey(ctx, tx.IdempotencyKey)
	if ierr.IsNotFound(err) {
		return errNotPurchaseInvoice(paidInvoiceID, tx.ID)
	}
	if err != nil {
		return err
	}

	if issued.ID != paidInvoiceID || issued.Metadata[types.InvoiceMetadataKeyWalletTransactionID] != tx.ID {
		return errNotPurchaseInvoice(paidInvoiceID, tx.ID)
	}
	return nil
}

func errNotPurchaseInvoice(invoiceID, walletTransactionID string) error {
	return ierr.NewError("invoice does not pay for this credit purchase").
		WithHint("Purchased credits can only be granted by the invoice issued for the purchase").
		WithReportableDetails(map[string]any{
			"invoice_id":            invoiceID,
			"wallet_transaction_id": walletTransactionID,
		}).
		Mark(ierr.ErrValidation)
}
