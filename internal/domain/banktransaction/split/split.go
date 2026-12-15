// Package split is where a bank transaction's money goes. It is a leaf package, so the ent schema can store it without
// importing the bank transaction domain.
package split

import (
	"strings"

	"github.com/shopspring/decimal"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// Split says where a bank transaction's money goes: amounts to invoices, and the rest unapplied, which
// stays on the line. Together they add up to the transaction's amount.
type Split struct {
	Lines           []Line          `json:"lines"`
	UnappliedAmount decimal.Decimal `json:"unapplied_amount" swaggertype:"string"`
	// CustomerName is the confirmed customer's name when the line was confirmed.
	CustomerName string `json:"customer_name,omitempty"`
}

// Line is an amount to one invoice.
type Line struct {
	InvoiceID string          `json:"invoice_id" validate:"required"`
	Amount    decimal.Decimal `json:"amount" swaggertype:"string"`
	// InvoiceNumber is the invoice's number, set when the line is confirmed; a request's value is ignored.
	InvoiceNumber string `json:"invoice_number,omitempty"`
}

// Total is what the split places: the invoice lines and the unapplied amount.
func (s Split) Total() decimal.Decimal {
	total := s.UnappliedAmount
	for _, line := range s.Lines {
		total = total.Add(line.Amount)
	}
	return total
}

// Validate checks the split's shape: every amount at least zero and in currency's precision, each invoice once, and the
// whole adding up to amount. Whether the invoices can take the money is checked against them.
func (s Split) Validate(amount decimal.Decimal, currency string) error {
	seen := map[string]bool{}
	for _, line := range s.Lines {
		switch {
		case !line.Amount.Equal(types.RoundToCurrencyPrecision(line.Amount, currency)):
			return ierr.NewErrorf("split amount %s for invoice %s has more decimals than %s allows", line.Amount, line.InvoiceID, strings.ToUpper(currency)).
				WithHintf("Round each amount to %d decimal places", types.GetCurrencyPrecision(currency)).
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
	if !s.UnappliedAmount.Equal(types.RoundToCurrencyPrecision(s.UnappliedAmount, currency)) {
		return ierr.NewErrorf("unapplied amount %s has more decimals than %s allows", s.UnappliedAmount, strings.ToUpper(currency)).
			WithHintf("Round each amount to %d decimal places", types.GetCurrencyPrecision(currency)).
			Mark(ierr.ErrValidation)
	}
	if !s.Total().Equal(amount) {
		return ierr.NewErrorf("the split adds up to %s, the transaction is %s", s.Total(), amount).
			WithHint("Invoice amounts and the unapplied amount must add up to the transaction amount").
			Mark(ierr.ErrValidation)
	}
	return nil
}
