package types

import (
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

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

// BankTransactionSplit says where a bank transaction's money goes: amounts to invoices, and the rest unapplied, which
// stays on the line. Together they add up to the transaction's amount.
type BankTransactionSplit struct {
	Lines           []BankTransactionSplitLine `json:"lines"`
	UnappliedAmount decimal.Decimal            `json:"unapplied_amount" swaggertype:"string"`
	// CustomerName is the confirmed customer's name when the line was confirmed.
	CustomerName string `json:"customer_name,omitempty"`
}

// BankTransactionSplitLine is an amount to one invoice.
type BankTransactionSplitLine struct {
	InvoiceID string          `json:"invoice_id" validate:"required"`
	Amount    decimal.Decimal `json:"amount" swaggertype:"string"`
	// InvoiceNumber is the invoice's number, set when the line is confirmed; a request's value is ignored.
	InvoiceNumber string `json:"invoice_number,omitempty"`
}

// Total is what the split places: the invoice lines and the unapplied amount.
func (s BankTransactionSplit) Total() decimal.Decimal {
	total := s.UnappliedAmount
	for _, line := range s.Lines {
		total = total.Add(line.Amount)
	}
	return total
}

// Validate checks the split's shape: every amount at least zero and in currency's precision, each invoice once, and the
// whole adding up to amount. Whether the invoices can take the money is checked against them.
func (s BankTransactionSplit) Validate(amount decimal.Decimal, currency string) error {
	seen := map[string]bool{}
	for _, line := range s.Lines {
		switch {
		case !line.Amount.Equal(RoundToCurrencyPrecision(line.Amount, currency)):
			return ierr.NewErrorf("split amount %s for invoice %s has more decimals than %s allows", line.Amount, line.InvoiceID, strings.ToUpper(currency)).
				WithHintf("Round each amount to %d decimal places", GetCurrencyPrecision(currency)).
				Mark(ierr.ErrValidation)
		case line.InvoiceID == "":
			return ierr.NewError("split line has no invoice").WithHint("Every split line names an invoice").Mark(ierr.ErrValidation)
		case seen[line.InvoiceID]:
			return ierr.NewErrorf("invoice %s appears twice in the split", line.InvoiceID).WithHint("Name each invoice once").Mark(ierr.ErrValidation)
		case !line.Amount.IsPositive():
			return ierr.NewErrorf("split amount for invoice %s must be positive", line.InvoiceID).WithHint("Give each invoice a positive amount").Mark(ierr.ErrValidation)
		}
		seen[line.InvoiceID] = true
	}
	if s.UnappliedAmount.IsNegative() {
		return ierr.NewError("the unapplied amount cannot be negative").WithHint("Use zero for none").Mark(ierr.ErrValidation)
	}
	if !s.UnappliedAmount.Equal(RoundToCurrencyPrecision(s.UnappliedAmount, currency)) {
		return ierr.NewErrorf("unapplied amount %s has more decimals than %s allows", s.UnappliedAmount, strings.ToUpper(currency)).
			WithHintf("Round each amount to %d decimal places", GetCurrencyPrecision(currency)).
			Mark(ierr.ErrValidation)
	}
	if !s.Total().Equal(amount) {
		return ierr.NewErrorf("the split adds up to %s, the transaction is %s", s.Total(), amount).
			WithHint("Invoice amounts and the unapplied amount must add up to the transaction amount").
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
	// ProcessingFiles are statement files still being classified; their unclassified lines stay out of needs review.
	ProcessingFiles []string `form:"-" json:"-"`
	// SearchCustomerIDs and SearchInvoiceIDs are the customers and invoices named like Q.
	SearchCustomerIDs []string `form:"-" json:"-"`
	SearchInvoiceIDs  []string `form:"-" json:"-"`
}

func NewNoLimitBankTransactionFilter() *BankTransactionFilter {
	return &BankTransactionFilter{QueryFilter: NewNoLimitQueryFilter()}
}

// SplitLists splits comma-separated classification and file_sha256 values, so both query encodings filter the same.
func (f *BankTransactionFilter) SplitLists() {
	values := make([]string, 0, len(f.Classifications))
	for _, c := range f.Classifications {
		values = append(values, string(c))
	}

	var classifications []MatchClassification
	for _, value := range splitComma(values) {
		classifications = append(classifications, MatchClassification(value))
	}
	f.Classifications = classifications
	f.FileSHA256 = splitComma(f.FileSHA256)
}

func splitComma(values []string) []string {
	var split []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				split = append(split, part)
			}
		}
	}
	return split
}

// WithoutCurrency is the filter with its currency dropped, for listing the currencies the other filters leave.
func (f *BankTransactionFilter) WithoutCurrency() *BankTransactionFilter {
	copied := *f
	copied.Currency = ""
	return &copied
}
