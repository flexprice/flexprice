package banktransaction

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// DetectedBankAccount is the bank account a statement belongs to. Only the last four digits of an account number are
// shown; the whole number stays in Number, which is never serialized.
type DetectedBankAccount struct {
	Label               string                  `json:"label"`
	AccountNumberMasked string                  `json:"account_number_masked,omitempty"`
	Source              types.BankAccountSource `json:"source"`
	Number              string                  `json:"-"`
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
	// IdempotencyKey identifies the row's transaction, so the same transaction in two files gets the same key.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// ExistingBankTransactionID is the line an already imported row was imported as.
	ExistingBankTransactionID string `json:"existing_bank_transaction_id,omitempty"`
	Error                     string `json:"error,omitempty"`
}

// RawRow is one row of a sheet as text, with its zero-based position in the sheet (blank rows counted).
type RawRow struct {
	Index int
	Cells []string
}

// StatementImportRequest is one statement file to preview or import. Mapping's columns replace the detected ones and
// detection fills the rest; DateOrder replaces the detected order when set; Currency fills rows that state no
// currency when the title block names none.
type StatementImportRequest struct {
	FileName  string
	Data      []byte
	Mapping   types.StatementMapping
	DateOrder types.StatementDateOrder
	Currency  string
}

func (r *StatementImportRequest) Validate() error {
	_, knownCurrency := types.CURRENCY_CONFIG[strings.ToLower(r.Currency)]
	switch {
	case len(r.Data) == 0 || len(r.Data) > types.MaxBankStatementBytes:
		return ierr.NewError("statement file is empty or too large").
			WithHintf("Upload a statement file up to %d MB", types.MaxBankStatementBytes>>20).
			Mark(ierr.ErrValidation)
	case r.FileName == "" || len(r.FileName) > 255:
		return ierr.NewError("file name is required").WithHint("Give a file name up to 255 characters").Mark(ierr.ErrValidation)
	case r.DateOrder != "" && r.DateOrder.Validate() != nil:
		return r.DateOrder.Validate()
	case r.Currency != "" && !knownCurrency:
		return ierr.NewErrorf("unknown currency %q", r.Currency).WithHint("Give a known currency code").Mark(ierr.ErrValidation)
	}
	return nil
}

// StatementImport is what reading a statement file found, and after an import the lines it wrote.
type StatementImport struct {
	FileName   string `json:"file_name"`
	FileSHA256 string `json:"file_sha256"`
	// Headers are the cells of the header row, the values a mapping can name.
	Headers   []string                 `json:"headers"`
	Mapping   types.StatementMapping   `json:"mapping"`
	DateOrder types.StatementDateOrder `json:"date_order"`
	Account   DetectedBankAccount      `json:"account"`
	// DetectedCurrency is the currency the title block names ("Currency: INR"); rows with none of their own take it.
	DetectedCurrency string                           `json:"detected_currency,omitempty"`
	Rows             []StatementRow                   `json:"rows"`
	Counts           map[types.StatementRowStatus]int `json:"counts"`
	LineIDs          []string                         `json:"line_ids,omitempty"`
}
