package types

import (
	"strings"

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

// BankTransactionStatus is where a bank statement line stands: waiting for a person (PENDING), placed into payments
// on invoices (CONFIRMED), set aside (IGNORED) or the same money as another line (DUPLICATE).
type BankTransactionStatus string

const (
	BankTransactionStatusPending   BankTransactionStatus = "PENDING"
	BankTransactionStatusConfirmed BankTransactionStatus = "CONFIRMED"
	BankTransactionStatusIgnored   BankTransactionStatus = "IGNORED"
	BankTransactionStatusDuplicate BankTransactionStatus = "DUPLICATE"
)

func (s BankTransactionStatus) Validate() error {
	allowed := []BankTransactionStatus{BankTransactionStatusPending, BankTransactionStatusConfirmed, BankTransactionStatusIgnored, BankTransactionStatusDuplicate}
	if !lo.Contains(allowed, s) {
		return ierr.NewErrorf("unknown reconciliation status %q", s).
			WithHint("reconciliation_status is one of PENDING, CONFIRMED, IGNORED, DUPLICATE").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BankTransactionSplit says where a bank transaction's money goes: amounts to invoices, and the rest written off, which
// stays on the line not applied. Together they add up to the transaction's amount.
type BankTransactionSplit struct {
	Lines            []BankTransactionSplitLine `json:"lines"`
	WrittenOffAmount decimal.Decimal            `json:"written_off_amount" swaggertype:"string"`
}

// BankTransactionSplitLine is an amount to one invoice.
type BankTransactionSplitLine struct {
	InvoiceID string          `json:"invoice_id" validate:"required"`
	Amount    decimal.Decimal `json:"amount" swaggertype:"string"`
}

// Total is what the split places: the invoice lines and the write-off.
func (s BankTransactionSplit) Total() decimal.Decimal {
	total := s.WrittenOffAmount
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
	if s.WrittenOffAmount.IsNegative() {
		return ierr.NewError("the write-off amount cannot be negative").WithHint("Use zero for none").Mark(ierr.ErrValidation)
	}
	if !s.WrittenOffAmount.Equal(RoundToCurrencyPrecision(s.WrittenOffAmount, currency)) {
		return ierr.NewErrorf("write-off amount %s has more decimals than %s allows", s.WrittenOffAmount, strings.ToUpper(currency)).
			WithHintf("Round each amount to %d decimal places", GetCurrencyPrecision(currency)).
			Mark(ierr.ErrValidation)
	}
	if !s.Total().Equal(amount) {
		return ierr.NewErrorf("the split adds up to %s, the transaction is %s", s.Total(), amount).
			WithHint("Invoice amounts and the amount written off (left not applied) must add up to the transaction amount").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BankTransactionFilter lists bank transactions; the internal fields narrow service reads.
type BankTransactionFilter struct {
	*QueryFilter
	IDs                    []string                `form:"-" json:"-"`
	ReconciliationStatuses []BankTransactionStatus `form:"-" json:"-"`
	FileSHA256             *string                 `form:"-" json:"-"`
	Fingerprints           []string                `form:"-" json:"-"`
	TransactionKeys        []string                `form:"-" json:"-"`
	Currency               string                  `form:"-" json:"-"`
	Unclassified           bool                    `form:"-" json:"-"`
	// CustomerOrUnresolved keeps lines whose customer (chosen or suggested) is this one, or that have none yet.
	CustomerOrUnresolved string `form:"-" json:"-"`
}

func NewNoLimitBankTransactionFilter() *BankTransactionFilter {
	return &BankTransactionFilter{QueryFilter: NewNoLimitQueryFilter()}
}
