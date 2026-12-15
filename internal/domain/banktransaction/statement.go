package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// DetectedBankAccount is the bank account a statement belongs to. Only the last four digits of an account number are
// shown; the whole number stays in Number, which is never serialized.
type DetectedBankAccount struct {
	Label               string                  `json:"label"`
	AccountNumberMasked string                  `json:"account_number_masked,omitempty"`
	BankName            string                  `json:"bank_name,omitempty"`
	Source              types.BankAccountSource `json:"source"`
	Number              string                  `json:"-"`
}

// DetectedCurrency is the currency of a statement's amounts and where it came from.
type DetectedCurrency struct {
	Value  string               `json:"value,omitempty"`
	Source types.CurrencySource `json:"source"`
}

// StatementSheet is one sheet of an uploaded file as raw cell text.
type StatementSheet struct {
	Name    string     `json:"name,omitempty"`
	Records [][]string `json:"records"`
}

// StatementRow is one read statement row.
type StatementRow struct {
	Index     int                      `json:"index"`
	Status    types.StatementRowStatus `json:"status"`
	ValueDate *time.Time               `json:"value_date,omitempty"`
	Amount    string                   `json:"amount,omitempty"`
	Currency  string                   `json:"currency,omitempty"`
	Narration string                   `json:"narration,omitempty"`
	Reference string                   `json:"reference,omitempty"`
	Payer     string                   `json:"payer,omitempty"`
	// PayerAccount is the payer's account number, when the statement has a payer account column.
	PayerAccount string `json:"payer_account,omitempty"`
	// PayerGuessed is set when the payer was read out of the narration, not a payer column.
	PayerGuessed  bool   `json:"payer_guessed,omitempty"`
	Balance       string `json:"balance,omitempty"`
	TransactionID string `json:"transaction_id,omitempty"`
	// ExternalID fingerprints the row, so the same transaction in two files reads the same.
	ExternalID string `json:"external_id,omitempty"`
	Error      string `json:"error,omitempty"`
}

// RawRow is one row of a sheet as text, with its zero-based position in the sheet (blank rows counted).
type RawRow struct {
	Index int
	Cells []string
}
