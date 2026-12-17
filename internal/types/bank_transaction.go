package types

import (
	"time"

	"github.com/samber/lo"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// BankTransactionSource is how a bank line reached flexprice. statement_upload covers uploaded statements and lines
// typed in the upload; bank feeds (plaid) and gateway payouts (stripe, razorpay) would be later values.
type BankTransactionSource string

const BankTransactionSourceStatementUpload BankTransactionSource = "statement_upload"

func (s BankTransactionSource) Validate() error {
	if s == "" {
		return ierr.NewError("bank transaction source is required").WithHint("source is statement_upload").Mark(ierr.ErrValidation)
	}
	return validateEnum("source", s, []BankTransactionSource{BankTransactionSourceStatementUpload})
}

// BankTransactionStatus is where a bank statement line stands: waiting for a person (pending), placed into payments
// on invoices (confirmed) or set aside (ignored).
type BankTransactionStatus string

const (
	BankTransactionStatusPending   BankTransactionStatus = "pending"
	BankTransactionStatusConfirmed BankTransactionStatus = "confirmed"
	BankTransactionStatusIgnored   BankTransactionStatus = "ignored"
)

func (s BankTransactionStatus) Validate() error {
	allowed := []BankTransactionStatus{BankTransactionStatusPending, BankTransactionStatusConfirmed, BankTransactionStatusIgnored}
	if !lo.Contains(allowed, s) {
		return ierr.NewErrorf("unknown reconciliation status %q", s).
			WithHint("reconciliation_status is one of pending, confirmed, ignored").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BankTransactionFilter lists bank transactions: the transactions grid's query (GET /transactions, expand=summary
// adds the summary) and the services' reads, which also use the fields hidden from the query.
type BankTransactionFilter struct {
	*QueryFilter
	View                 PaymentView           `form:"view" json:"view,omitempty" validate:"omitempty,oneof=all needs_review matched excluded"`
	ReconciliationStatus BankTransactionStatus `form:"reconciliation_status" json:"reconciliation_status,omitempty" validate:"omitempty,oneof=pending confirmed ignored"`
	CustomerID           string                `form:"customer_id" json:"customer_id,omitempty" validate:"omitempty,max=50"`
	Currency             string                `form:"currency" json:"currency,omitempty" validate:"omitempty,max=10"`
	Q                    string                `form:"q" json:"q,omitempty" validate:"omitempty,max=200"`
	ReceivedFrom         *time.Time            `form:"received_from" json:"received_from,omitempty"`
	ReceivedTo           *time.Time            `form:"received_to" json:"received_to,omitempty"`
	FileSHA256           []string              `form:"file_sha256" json:"file_sha256,omitempty" validate:"omitempty,dive,max=64"`
	Classifications      []MatchClassification `form:"classification" json:"classification,omitempty"`

	IDs                    []string                `form:"-" json:"-"`
	ReconciliationStatuses []BankTransactionStatus `form:"-" json:"-"`
	IdempotencyKeys        []string                `form:"-" json:"-"`
	Unclassified           bool                    `form:"-" json:"-"`
	// CustomerOrUnresolved keeps lines whose customer is this one, or that have none yet.
	CustomerOrUnresolved string `form:"-" json:"-"`
}

func NewNoLimitBankTransactionFilter() *BankTransactionFilter {
	return &BankTransactionFilter{QueryFilter: NewNoLimitQueryFilter()}
}

// WithoutCurrency is the filter with its currency dropped, for listing the currencies the other filters leave.
func (f *BankTransactionFilter) WithoutCurrency() *BankTransactionFilter {
	copied := *f
	copied.Currency = ""
	return &copied
}
