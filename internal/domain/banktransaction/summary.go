package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Summary is the transactions header and tab counts; amounts are per currency, never summed across.
type Summary struct {
	Counts            map[types.PaymentView]int  `json:"counts"`
	NeedsReviewAmount map[string]decimal.Decimal `json:"needs_review_amount"`
	UnmatchedCash     map[string]decimal.Decimal `json:"unmatched_cash"`
	// MatchedInRange is what confirmed lines applied to invoices; their unapplied amounts are left out.
	MatchedInRange map[string]decimal.Decimal `json:"matched_in_range"`
	// AvailableCurrencies are the currencies under every filter but currency, sorted.
	AvailableCurrencies []string `json:"available_currencies"`
	// AutoMatch says, per currency, how the customer payments among the bank lines were matched.
	AutoMatch map[string]*AutoMatch `json:"auto_match"`
}

// AutoMatch splits one currency's customer payments into confirmed and pending; CustomerPayments is their total.
type AutoMatch struct {
	Confirmed        MatchTally `json:"confirmed"`
	Pending          MatchTally `json:"pending"`
	CustomerPayments MatchTally `json:"customer_payments"`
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

// ImportProgress is how far one statement file's lines got through classification. Classified counts the lines
// classification reached and those a person already decided.
type ImportProgress struct {
	FileSHA256      string
	FileName        string
	CreatedAt       time.Time
	Total           int
	Classified      int
	Classifications map[types.MatchClassification]int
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
