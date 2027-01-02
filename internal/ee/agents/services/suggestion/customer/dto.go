package customer

import (
	"time"

	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// CustomerRequest is a batch of customer details to match. Payee is the name bank payments are made to, the
// tenant's own, which a narration may carry and which is never read as a customer.
type CustomerRequest struct {
	Subject types.SuggestionSubject `json:"subject"`
	Items   []*CustomerQuery        `json:"items"`
	Payee   string                  `json:"payee,omitempty"`
}

// CustomerQuery is one item to match. Email, Address and Contact come from contracts; Narration and Amount from
// bank payments.
type CustomerQuery struct {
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
	Signals    []string `json:"signals"`
	Reason     string   `json:"reason"`
}

// itemMatch is the agent's answer for one item: its candidates, best first.
type itemMatch struct {
	Candidates []*matchCandidate `json:"candidates"`
}

// promptItem is an item as the agent sees it, keyed by its index in the chunk.
type promptItem struct {
	Item int `json:"item"`
	*CustomerQuery
}

// matchResult is one agent run over a chunk of items, keyed by index in the chunk. An item with no entry in
// Matches got no pick.
type matchResult struct {
	Matches   map[int]*itemMatch `json:"matches"`
	Model     string             `json:"model"`
	Steps     int                `json:"steps"`
	ToolCalls int                `json:"tool_calls"`
	Usage     *chat.Usage        `json:"usage,omitempty"`
	// records are the customers the tools returned, by id.
	records map[string]*CustomerRecord
}

type submission struct {
	Results []*itemSubmission `json:"results"`
}

type itemSubmission struct {
	Item           int               `json:"item"`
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
