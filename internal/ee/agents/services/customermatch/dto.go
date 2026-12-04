package customermatch

import (
	"time"

	"github.com/flexprice/flexprice/internal/ee/agents/providers/openrouter"
)

type MatchRequest struct {
	LegalName      string `json:"legal_name"`
	BillingEmail   string `json:"billing_email"`
	BillingAddress string `json:"billing_address"`
	PrimaryContact string `json:"primary_contact"`
	// Narration is a bank payment's narration, sent when matching the payer of a payment.
	Narration string `json:"narration,omitempty"`
	// Memo and Amount are the payment's statement reference and amount; payments only.
	Memo     string `json:"memo,omitempty"`
	Amount   string `json:"amount,omitempty"`
	Currency string `json:"currency,omitempty"`
	// KnownCustomerID is set when the payment records its customer: the model only reads the narration and memo.
	KnownCustomerID string `json:"known_customer_id,omitempty"`
	// Subject says what the details come from; empty means a contract.
	Subject MatchSubject `json:"-"`
}

// MatchSubject is what the customer details were read from.
type MatchSubject string

const (
	MatchSubjectContract MatchSubject = ""
	// MatchSubjectPayment is the payer of a received payment, such as a bank statement credit.
	MatchSubjectPayment MatchSubject = "payment"
)

// PaymentExtraction is what the model read from a payment's narration and memo.
type PaymentExtraction struct {
	PayerName         *string          `json:"payer_name"`
	InvoiceReferences []string         `json:"invoice_references"`
	RemittanceLines   []RemittanceLine `json:"remittance_lines"`
}

// RemittanceLine is one invoice and the amount the payer said it pays.
type RemittanceLine struct {
	InvoiceNumber string `json:"invoice_number"`
	Amount        string `json:"amount"`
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

type Candidate struct {
	CustomerID string   `json:"customer_id"`
	Confidence int      `json:"confidence"`
	Evidence   []string `json:"evidence"`
	Reason     string   `json:"reason"`
}

type MatchResult struct {
	BestCustomerID string            `json:"best_customer_id,omitempty"`
	Candidates     []Candidate       `json:"candidates"`
	Model          string            `json:"model"`
	Steps          int               `json:"steps"`
	ToolCalls      int               `json:"tool_calls"`
	Usage          *openrouter.Usage `json:"usage,omitempty"`
	// Extracted is answered for payments only.
	Extracted *PaymentExtraction `json:"extracted,omitempty"`
}

type submission struct {
	BestCustomerID *string            `json:"best_customer_id"`
	Candidates     []Candidate        `json:"candidates"`
	Extracted      *PaymentExtraction `json:"extracted"`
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
