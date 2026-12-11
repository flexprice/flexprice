package paymentmatching

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// CustomerAlias maps a normalized detail (payer account or name) to the customer it belongs to, with where
// it was learned. Status deleted turns it off.
type CustomerAlias struct {
	ID              string                     `json:"id"`
	CustomerID      string                     `json:"customer_id"`
	Kind            types.CustomerAliasKind    `json:"kind"`
	ValueNormalized string                     `json:"value_normalized" activity:"drop"`
	SourceType      *types.CustomerAliasSource `json:"source_type,omitempty"`
	SourceID        *string                    `json:"source_id,omitempty"`
	EnvironmentID   string                     `json:"environment_id"`

	types.BaseModel
}

func CustomerAliasFromEnt(a *ent.CustomerAlias) *CustomerAlias {
	if a == nil {
		return nil
	}
	return &CustomerAlias{
		ID:              a.ID,
		CustomerID:      a.CustomerID,
		Kind:            a.Kind,
		ValueNormalized: a.ValueNormalized,
		SourceType:      a.SourceType,
		SourceID:        a.SourceID,
		EnvironmentID:   a.EnvironmentID,
		BaseModel:       baseModel(a.TenantID, a.Status, a.CreatedAt, a.UpdatedAt, a.CreatedBy, a.UpdatedBy),
	}
}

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

// StatementFile is one imported statement file, from the bank lines it wrote: its first name and import time, the
// lines in total and still pending, and their currencies.
type StatementFile struct {
	ContentSHA256   string
	FileName        string
	FirstImportedAt time.Time
	Lines           int
	Pending         int
	Currencies      []string
}

func baseModel(tenantID, status string, createdAt, updatedAt time.Time, createdBy, updatedBy string) types.BaseModel {
	return types.BaseModel{
		TenantID:  tenantID,
		Status:    types.Status(status),
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
		CreatedBy: createdBy,
		UpdatedBy: updatedBy,
	}
}

// TransactionPage is one page of the transactions surface: bank transactions and gateway payments, newest money
// first, and the total that match.
type TransactionPage struct {
	Items []TransactionRef
	Total int
}

// TransactionRef names one row of the transactions surface: a bank transaction or a payment no bank line wrote.
type TransactionRef struct {
	Kind types.TransactionKind
	ID   string
}

// TransactionSummary is the transactions header and tab counts; amounts are per currency, never summed across.
type TransactionSummary struct {
	Counts            map[types.PaymentView]int  `json:"counts"`
	NeedsReviewAmount map[string]decimal.Decimal `json:"needs_review_amount"`
	UnmatchedCash     map[string]decimal.Decimal `json:"unmatched_cash"`
	MatchedInRange    map[string]decimal.Decimal `json:"matched_in_range"`
	// AvailableCurrencies are the currencies under every filter but currency, sorted.
	AvailableCurrencies []string `json:"available_currencies"`
	// AutoMatch says, per currency, how the customer payments among the bank lines were matched.
	AutoMatch map[string]*AutoMatch `json:"auto_match"`
}

// AutoMatch splits one currency's customer payments by how they were matched; CustomerPayments is their total.
type AutoMatch struct {
	AutoApplied       MatchTally `json:"auto_applied"`
	ConfirmedByPerson MatchTally `json:"confirmed_by_person"`
	Pending           MatchTally `json:"pending"`
	CustomerPayments  MatchTally `json:"customer_payments"`
}

// MatchTally is a number of bank lines and their total amount.
type MatchTally struct {
	Count  int             `json:"count"`
	Amount decimal.Decimal `json:"amount" swaggertype:"string"`
}

// Add counts one more line of amount.
func (t *MatchTally) Add(amount decimal.Decimal) {
	t.Count++
	t.Amount = t.Amount.Add(amount)
}

// ImportProgress is how far one statement file's lines got through classification. Identified lines have their
// customer stage stored; Matched lines are classified. Lines a person already decided count as done.
type ImportProgress struct {
	FileSHA256      string
	FileName        string
	CreatedAt       time.Time
	Total           int
	Decided         int
	Identified      int
	Matched         int
	Classifications map[types.MatchClassification]int
	AIStatuses      map[types.AIStatus]int
	// AIRetryable counts the classified pending lines with no person's choice whose AI status is retryable.
	AIRetryable int
}
