package arrfact

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/analytics"
	domainARRFact "github.com/flexprice/flexprice/internal/domain/arrfact"
)

// Repository persists ARR fact segments.
type Repository interface {
	ListBySubscription(ctx context.Context, subscriptionID string) ([]*domainARRFact.ARRFact, error)
	ApplyDiff(ctx context.Context, upserts []*domainARRFact.ARRFact, deleteIDs []string) error
	QueryWaterfall(ctx context.Context, q *analytics.ARRWaterfallQuery) (*analytics.ARRWaterfallResult, error)
}
