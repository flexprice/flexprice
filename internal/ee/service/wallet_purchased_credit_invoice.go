package service

import (
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// validatePurchasedCreditInvoice checks that paidInvoice is the invoice the server issued for
// the pending credit purchase tx, so paying some other invoice cannot grant its credits.
func validatePurchasedCreditInvoice(paidInvoice *invoice.Invoice, tx *wallet.Transaction) error {
	metadata := paidInvoice.Metadata
	creditsAmount, creditsErr := decimal.NewFromString(metadata[types.InvoiceMetadataKeyCreditsAmount])
	expectedAmount := types.RoundToCurrencyPrecision(tx.Amount, tx.Currency)
	invoicedAmount := types.RoundToCurrencyPrecision(paidInvoice.Subtotal, paidInvoice.Currency)

	matches := metadata[types.InvoiceMetadataKeyWalletTransactionID] == tx.ID &&
		metadata[types.InvoiceMetadataKeyWalletID] == tx.WalletID &&
		paidInvoice.CustomerID == tx.CustomerID &&
		types.IsMatchingCurrency(paidInvoice.Currency, tx.Currency) &&
		creditsErr == nil && creditsAmount.Equal(tx.CreditAmount) &&
		invoicedAmount.Equal(expectedAmount)
	if matches {
		return nil
	}

	return ierr.NewError("invoice does not pay for this credit purchase").
		WithHint("Purchased credits can only be granted by the invoice issued for the purchase").
		WithReportableDetails(map[string]any{
			"invoice_id":            paidInvoice.ID,
			"wallet_transaction_id": tx.ID,
		}).
		Mark(ierr.ErrValidation)
}
