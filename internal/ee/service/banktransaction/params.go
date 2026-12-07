package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service"
)

// Params is what the bank-transaction services run on: the service params, the background reclassifier and the AI
// payer matcher.
type Params struct {
	service.ServiceParams
	PaymentReclassifier *PaymentReclassifier
	PaymentPayerMatcher *PaymentPayerMatcher
}

// NewParams builds the bank-transaction params from the service params.
func NewParams(params service.ServiceParams, reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher) Params {
	return Params{ServiceParams: params, PaymentReclassifier: reclassifier, PaymentPayerMatcher: matcher}
}

// reclassifyListener matches a customer's pending bank lines again when the service layer reports its invoices changed.
type reclassifyListener struct {
	reclassifier *PaymentReclassifier
	matcher      *PaymentPayerMatcher
}

// NewBankTransactionReclassifier is the service layer's hook into the background reclassifier.
func NewBankTransactionReclassifier(reclassifier *PaymentReclassifier, matcher *PaymentPayerMatcher) service.BankTransactionReclassifier {
	return &reclassifyListener{reclassifier: reclassifier, matcher: matcher}
}

func (l *reclassifyListener) Reclassify(ctx context.Context, params service.ServiceParams, customerID string) {
	l.reclassifier.Enqueue(ctx, NewParams(params, l.reclassifier, l.matcher), customerID)
}
