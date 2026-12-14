package customer

import (
	"time"

	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
)

// CustomerRequest is the customer details to match and the caller's read-only view of its customers.
type CustomerRequest struct {
	LegalName      string            `json:"legal_name"`
	BillingEmail   string            `json:"billing_email"`
	BillingAddress string            `json:"billing_address"`
	PrimaryContact string            `json:"primary_contact"`
	Directory      CustomerDirectory `json:"-"`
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

type matchResult struct {
	BestCustomerID string            `json:"best_customer_id,omitempty"`
	Candidates     []*matchCandidate `json:"candidates"`
	Model          string            `json:"model"`
	Steps          int               `json:"steps"`
	ToolCalls      int               `json:"tool_calls"`
	Usage          *openrouter.Usage `json:"usage,omitempty"`
	// records are the customers the tools returned, by id.
	records map[string]*CustomerRecord
}

type submission struct {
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
