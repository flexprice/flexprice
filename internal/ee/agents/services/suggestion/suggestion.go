package suggestion

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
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
)

func (t SuggestionType) Validate() error {
	if !lo.Contains([]SuggestionType{SuggestionTypeCustomer}, t) {
		return ierr.NewErrorf("invalid suggestion type %q", t).
			WithHint("Suggestion type is customer").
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
