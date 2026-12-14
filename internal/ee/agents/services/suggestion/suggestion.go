package suggestion

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// SuggestionService suggests one kind of answer for each item of a typed request, with AI, rules or both.
// Each suggestion carries its item's ref.
type SuggestionService[Req any] interface {
	Type() types.SuggestionType
	Suggest(ctx context.Context, req Req) ([]*Suggestion, error)
	IsConfigured() bool
}

type Suggestion struct {
	Ref      string               `json:"ref"`
	Type     types.SuggestionType `json:"type"`
	Customer *CustomerSuggestion  `json:"customer,omitempty"`
}

// SuggestionEvidence is how a suggestion was made and how sure it is. Signals are what it matched on.
type SuggestionEvidence struct {
	Source     types.SuggestionSource `json:"source"`
	Model      string                 `json:"model,omitempty"`
	Steps      int                    `json:"steps,omitempty"`
	Confidence int                    `json:"confidence"`
	Signals    []string               `json:"signals,omitempty"`
	Reason     string                 `json:"reason,omitempty"`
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
