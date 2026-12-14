package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Import is one statement upload being previewed or committed. It is not stored: the file is sent again for each
// preview and for the commit, and its bank transactions record which file they came from.
type Import struct {
	FileName      string
	ContentSHA256 string
	ImportStatus  types.PaymentImportStatus
	// BankAccountLabel is the account in use: the person's choice when they made one, else the one detected.
	BankAccountLabel *string
	// BankAccountChosen is set when the person chose the account; detection never overrides it.
	BankAccountChosen bool
	// AccountKey identifies the account the lines are deduplicated under; empty until an account is known.
	AccountKey string
	// KnownAccounts are the environment's remembered bank accounts, for choosing one.
	KnownAccounts   []types.KnownBankAccount
	Currency        *string
	Headers         []string
	RawRows         [][]string
	Mapping         types.StatementMapping
	Summary         map[string]int
	Rows            []types.StatementRow
	DateOrder       *types.StatementDateOrder
	DateOrderSource *types.StatementDateOrderSource
	// SuggestedDateOrder is the order the file proves (a day above 12) when it differs from the chosen one.
	SuggestedDateOrder *types.StatementDateOrder
	// DateOrderWarning is set when the other date order reads credits the chosen one cannot.
	DateOrderWarning *types.DateOrderWarning
	// DetectedBankAccount and DetectedCurrency are what the statement itself said.
	DetectedBankAccount *types.DetectedBankAccount
	DetectedCurrency    *types.DetectedCurrency
	// Sheets is the file as raw cell text; Sheet and HeaderRowIndex say where its table is.
	Sheets         []types.StatementSheet
	Sheet          *string
	HeaderRowIndex *int
	// TopRows are the sheet's first non-blank rows, from its first row, for choosing the header row.
	TopRows []RawRow
	// NewLines is how many rows importing would write as bank transactions (the NEW rows).
	NewLines int
	// AlreadyImportedFile is an earlier import of this same file, by content hash, in the environment.
	AlreadyImportedFile *ImportedFile
}

// RawRow is one row of a sheet as text, with its zero-based position in the sheet (blank rows counted).
type RawRow struct {
	Index int
	Cells []string
}

// ImportedFile is a statement file whose content was imported before: when, how many bank transactions it wrote, and
// the name it had.
type ImportedFile struct {
	FirstImportedAt time.Time `json:"first_imported_at"`
	Lines           int       `json:"lines"`
	FileName        string    `json:"file_name"`
}
