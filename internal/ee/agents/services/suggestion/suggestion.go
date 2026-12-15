package suggestion

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/suggestion"

	"github.com/flexprice/flexprice/internal/types"
)

// SuggestionService suggests one kind of answer for each item of a typed request, with AI, rules or both.
// It returns exactly one suggestion per item, in item order.
//
// Flow of every suggestion (customer, invoice, bank line, contract): docs/design/2026-12-15-suggestion-layer.md.
type SuggestionService[Req any] interface {
	Type() types.SuggestionType
	Suggest(ctx context.Context, req Req) ([]*suggestion.Suggestion, error)
	IsConfigured() bool
}
