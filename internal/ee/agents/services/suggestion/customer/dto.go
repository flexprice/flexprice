package customer

import (
	"time"

	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// CustomerRequest is a batch of customer details to match and the caller's read-only view of its customers.
type CustomerRequest struct {
	Subject   types.SuggestionSubject `json:"subject"`
	Items     []*CustomerQuery        `json:"items"`
	Directory CustomerDirectory       `json:"-"`
}

// CustomerQuery is one item to match. Ref is the caller's key; its suggestion carries it back.
// Email, Address and Contact come from contracts; Narration and Amount from bank payments.
type CustomerQuery struct {
	Ref       string          `json:"ref"`
	Name      string          `json:"name,omitempty"`
	Email     string          `json:"email,omitempty"`
	Address   string          `json:"address,omitempty"`
	Contact   string          `json:"contact,omitempty"`
	Narration string          `json:"narration,omitempty"`
	Amount    decimal.Decimal `json:"amount,omitzero"`
}

type CustomerRecord struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Email      string    `json:"email,omitempty"`
	ExternalID string    `json:"external_id,omitempty"`
	Contact    string    `json:"contact,omitempty"`
	City       string    `json:"city,omitempty"`
	Country    string    `json:"country,omitempty"`
	Currency   string    `json:"currency,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type matchCandidate struct {
	CustomerID string   `json:"customer_id"`
	Confidence int      `json:"confidence"`
	Evidence   []string `json:"evidence"`
	Reason     string   `json:"reason"`
}

type refMatch struct {
	BestCustomerID string            `json:"best_customer_id,omitempty"`
	Candidates     []*matchCandidate `json:"candidates"`
}

// matchResult is one agent run over a chunk of items. A ref with no entry in Matches got no pick.
type matchResult struct {
	Matches   map[string]*refMatch `json:"matches"`
	Model     string               `json:"model"`
	Steps     int                  `json:"steps"`
	ToolCalls int                  `json:"tool_calls"`
	Usage     *openrouter.Usage    `json:"usage,omitempty"`
	// records are the customers the tools returned, by id.
	records map[string]*CustomerRecord
}

type submission struct {
	Results []*refSubmission `json:"results"`
}

type refSubmission struct {
	Ref            string            `json:"ref"`
	BestCustomerID *string           `json:"best_customer_id"`
	Candidates     []*matchCandidate `json:"candidates"`
}

type nameSearchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type emailSearchArgs struct {
	EmailOrDomain string `json:"email_or_domain"`
}

type getCustomerArgs struct {
	CustomerID string `json:"customer_id"`
}
