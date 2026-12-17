package arrfact

import (
	"context"

	domainARRFact "github.com/flexprice/flexprice/internal/domain/arrfact"
)

// Repository persists ARR fact segments.
type Repository interface {
	ListBySubscription(ctx context.Context, subscriptionID string) ([]*domainARRFact.ARRFact, error)
	ApplyDiff(ctx context.Context, upserts []*domainARRFact.ARRFact, deleteIDs []string) error
}
