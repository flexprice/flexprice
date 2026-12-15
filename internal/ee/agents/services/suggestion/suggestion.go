package suggestion

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// SuggestionService suggests one kind of answer for each item of a typed request, with AI, rules or both.
// It returns exactly one suggestion per item, in item order.
type SuggestionService[Req any] interface {
	Type() types.SuggestionType
	Suggest(ctx context.Context, req Req) ([]*types.Suggestion, error)
	IsConfigured() bool
}
