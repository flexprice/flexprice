package suggestion

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// SuggestionService suggests one kind of answer from a typed request, with AI, rules or both.
type SuggestionService[Req any] interface {
	Type() SuggestionType
	Suggest(ctx context.Context, req Req) (*Suggestion, error)
	IsConfigured() bool
}

type SuggestionType string

const (
	SuggestionTypeCustomer SuggestionType = "customer"
	SuggestionTypeInvoice  SuggestionType = "invoice"
)

func (t SuggestionType) Validate() error {
	if !lo.Contains([]SuggestionType{SuggestionTypeCustomer, SuggestionTypeInvoice}, t) {
		return ierr.NewErrorf("invalid suggestion type %q", t).
			WithHint("Suggestion type is customer or invoice").
			Mark(ierr.ErrValidation)
	}
	return nil
}

type SuggestionSource string

const (
	SuggestionSourceAI    SuggestionSource = "ai"
	SuggestionSourceRules SuggestionSource = "rules"
)

func (s SuggestionSource) Validate() error {
	if !lo.Contains([]SuggestionSource{SuggestionSourceAI, SuggestionSourceRules}, s) {
		return ierr.NewErrorf("invalid suggestion source %q", s).
			WithHint("Suggestion source is ai or rules").
			Mark(ierr.ErrValidation)
	}
	return nil
}

type Suggestion struct {
	Type     SuggestionType      `json:"type"`
	Customer *CustomerSuggestion `json:"customer,omitempty"`
	Invoice  *InvoiceSuggestion  `json:"invoice,omitempty"`
}

// SuggestionEvidence is how a suggestion was made and how sure it is. Signals are what it matched on.
type SuggestionEvidence struct {
	Source     SuggestionSource `json:"source"`
	Model      string           `json:"model,omitempty"`
	Steps      int              `json:"steps,omitempty"`
	Confidence int              `json:"confidence"`
	Signals    []string         `json:"signals,omitempty"`
	Reason     string           `json:"reason,omitempty"`
}

// CustomerSuggestion is the customer picked, empty when none is certain, and every candidate considered.
type CustomerSuggestion struct {
	CustomerID string               `json:"customer_id,omitempty"`
	Evidence   *SuggestionEvidence  `json:"evidence"`
	Candidates []*CustomerCandidate `json:"candidates,omitempty"`
}

type CustomerCandidate struct {
	CustomerID string              `json:"customer_id"`
	Name       string              `json:"name"`
	Email      string              `json:"email,omitempty"`
	Evidence   *SuggestionEvidence `json:"evidence"`
}

// InvoiceSuggestion is how a payment splits across invoices; WrittenOffAmount is the part left unapplied.
type InvoiceSuggestion struct {
	Invoices         []*InvoiceCandidate `json:"invoices"`
	WrittenOffAmount decimal.Decimal     `json:"written_off_amount" swaggertype:"string"`
	Evidence         *SuggestionEvidence `json:"evidence"`
}

type InvoiceCandidate struct {
	InvoiceID     string              `json:"invoice_id"`
	InvoiceNumber string              `json:"invoice_number"`
	Amount        decimal.Decimal     `json:"amount" swaggertype:"string"`
	Evidence      *SuggestionEvidence `json:"evidence"`
}
