package suggestion

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// SuggestionService suggests one kind of answer for each item of a typed request, with AI, rules or both.
// It returns exactly one suggestion per item, in item order.
type SuggestionService[Req any] interface {
	Type() types.SuggestionType
	Suggest(ctx context.Context, req Req) ([]*Suggestion, error)
	IsConfigured() bool
}

type Suggestion struct {
	Type     types.SuggestionType `json:"type"`
	Customer *CustomerSuggestion  `json:"customer,omitempty"`
	Invoice  *InvoiceSuggestion   `json:"invoice,omitempty"`
}

// GetCustomer returns the customer suggestion, or nil; nil-safe.
func (s *Suggestion) GetCustomer() *CustomerSuggestion {
	if s == nil {
		return nil
	}
	return s.Customer
}

// GetInvoice returns the invoice suggestion, or nil; nil-safe.
func (s *Suggestion) GetInvoice() *InvoiceSuggestion {
	if s == nil {
		return nil
	}
	return s.Invoice
}

// SuggestionEvidence is how a suggestion was made and how sure it is. Signals are what it matched on; Model and
// Steps describe the AI run that made it.
type SuggestionEvidence struct {
	Source     types.SuggestionSource `json:"source"`
	Model      string                 `json:"model,omitempty"`
	Steps      int                    `json:"steps,omitempty"`
	Confidence int                    `json:"confidence"`
	Signals    []string               `json:"signals,omitempty"`
	Reason     string                 `json:"reason,omitempty"`
}

// CustomerSuggestion is every customer considered for an item; GetBestCustomerID is the one picked.
type CustomerSuggestion struct {
	Candidates []*CustomerCandidate `json:"candidates"`
}

// GetBestCustomerID returns the candidate with the highest confidence, the first of those sharing it, or "" when
// there is none.
func (c *CustomerSuggestion) GetBestCustomerID() string {
	if c == nil {
		return ""
	}
	best, top := "", -1
	for _, cand := range c.Candidates {
		if cand != nil && cand.Evidence != nil && cand.Evidence.Confidence > top {
			best, top = cand.CustomerID, cand.Evidence.Confidence
		}
	}
	return best
}

type CustomerCandidate struct {
	CustomerID string              `json:"customer_id"`
	Name       string              `json:"name"`
	Email      string              `json:"email,omitempty"`
	Evidence   *SuggestionEvidence `json:"evidence"`
}

// InvoiceSuggestion is how a payment splits over open invoices, empty when none is certain. UnappliedAmount is
// what is left on the payment after them.
type InvoiceSuggestion struct {
	Invoices        []*InvoiceCandidate `json:"invoices"`
	UnappliedAmount decimal.Decimal     `json:"unapplied_amount" swaggertype:"string"`
	Evidence        *SuggestionEvidence `json:"evidence"`
}

type InvoiceCandidate struct {
	InvoiceID     string          `json:"invoice_id"`
	InvoiceNumber string          `json:"invoice_number,omitempty"`
	Amount        decimal.Decimal `json:"amount" swaggertype:"string"`
}
