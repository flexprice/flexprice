package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
)

type SuggestionType string

const (
	SuggestionTypeCustomer SuggestionType = "customer"
	SuggestionTypeInvoice  SuggestionType = "invoice"
)

func (t SuggestionType) Validate() error {
	if t == "" {
		return ierr.NewError("suggestion type is required").WithHint("Suggestion type is customer or invoice").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_type", t, []SuggestionType{SuggestionTypeCustomer, SuggestionTypeInvoice})
}

type SuggestionSource string

const (
	SuggestionSourceAI    SuggestionSource = "ai"
	SuggestionSourceRules SuggestionSource = "rules"
)

func (s SuggestionSource) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion source is required").WithHint("Suggestion source is ai or rules").Mark(ierr.ErrValidation)
	}
	return validateEnum("suggestion_source", s, []SuggestionSource{SuggestionSourceAI, SuggestionSourceRules})
}

// SuggestionSubject is where the details to match come from.
type SuggestionSubject string

const (
	SuggestionSubjectContract    SuggestionSubject = "contract"
	SuggestionSubjectBankPayment SuggestionSubject = "bank_payment"
)

func (s SuggestionSubject) Validate() error {
	if s == "" {
		return ierr.NewError("suggestion subject is required").WithHint("Subject is contract or bank_payment").Mark(ierr.ErrValidation)
	}
	return validateEnum("subject", s, []SuggestionSubject{SuggestionSubjectContract, SuggestionSubjectBankPayment})
}

type Suggestion struct {
	Type     SuggestionType      `json:"type"`
	Customer *CustomerSuggestion `json:"customer,omitempty"`
	Invoice  *InvoiceSuggestion  `json:"invoice,omitempty"`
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
	Source     SuggestionSource `json:"source"`
	Model      string           `json:"model,omitempty"`
	Steps      int              `json:"steps,omitempty"`
	Confidence int              `json:"confidence"`
	Signals    []string         `json:"signals,omitempty"`
	Reason     string           `json:"reason,omitempty"`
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

// ShownCandidates keeps the candidates sure enough to show a person, confidence at least min. Candidates are stored
// from a lower floor; responses filter with this, so storage keeps them all.
func ShownCandidates[T any](candidates []T, min int, confidence func(T) int) []T {
	shown := []T{}
	for _, c := range candidates {
		if confidence(c) >= min {
			shown = append(shown, c)
		}
	}
	return shown
}

// Suggestions holds at most one suggestion per type, the latest.
type Suggestions []*Suggestion

// Upsert puts s in place of the suggestion of its type, or adds it; the others stay.
func (ss Suggestions) Upsert(s *Suggestion) Suggestions {
	if s == nil {
		return ss
	}
	for i, existing := range ss {
		if existing != nil && existing.Type == s.Type {
			ss[i] = s
			return ss
		}
	}
	return append(ss, s)
}
