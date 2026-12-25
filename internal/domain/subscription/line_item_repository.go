package subscription

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// LineItemRepository defines the interface for subscription line item operations
type LineItemRepository interface {
	// Create creates a new subscription line item
	Create(ctx context.Context, lineItem *SubscriptionLineItem) error

	// CreateBulk creates multiple subscription line items in bulk
	CreateBulk(ctx context.Context, lineItems []*SubscriptionLineItem) error

	// Get retrieves a subscription line item by ID
	Get(ctx context.Context, id string) (*SubscriptionLineItem, error)

	// GetForUpdate retrieves a subscription line item by ID and row-locks it for the
	// duration of the surrounding transaction.
	GetForUpdate(ctx context.Context, id string) (*SubscriptionLineItem, error)

	// Update updates an existing subscription line item
	Update(ctx context.Context, lineItem *SubscriptionLineItem) error

	// BulkTerminate terminates all subscription line items for a subscription up to a given date
	BulkTerminate(ctx context.Context, subscriptionID string, effectiveDate time.Time) (int, error)

	// ArchivePlanCopies archives the rows plan price sync keeps for a Latest subscription. Charges
	// closed by a plan change stay. Matching no rows is not an error.
	ArchivePlanCopies(ctx context.Context, subscriptionID string) error

	// Delete deletes a subscription line item by ID
	Delete(ctx context.Context, id string) error

	// ListBySubscription retrieves all line items for a subscription
	ListBySubscription(ctx context.Context, sub *Subscription) ([]*SubscriptionLineItem, error)

	// ListLineage returns the versions linked to the line item through its predecessor and
	// successor pointers, ordered by start date. Deleted versions are left out unless it is the requested item.
	ListLineage(ctx context.Context, id string) ([]*SubscriptionLineItem, error)

	// List retrieves subscription line items based on filter
	List(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*SubscriptionLineItem, error)

	// ListWithCount returns the requested page and the total across both pricing modes.
	ListWithCount(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*SubscriptionLineItem, int, error)

	// Count counts subscription line items matching the filter (same predicates as List).
	Count(ctx context.Context, filter *types.SubscriptionLineItemFilter) (int, error)

	// GetDistinctCustomerIDsWithCommitmentTrueUp returns distinct customer IDs from published
	// line items where commitment_true_up_enabled is true.
	GetDistinctCustomerIDsWithCommitmentTrueUp(ctx context.Context) ([]string, error)

	// SubscriptionIDsWithWindowedCommitment returns the subscriptions holding a
	// published windowed-commitment line item. Only a WINDOWED commitment
	// accrues without usage — its true-up fills empty windows as the bucketed
	// curve's clamp advances — so this is deliberately narrower than the
	// true-up probe above, and its predicate is a plain boolean so the scan
	// does not evaluate jsonb per row.
	SubscriptionIDsWithWindowedCommitment(ctx context.Context) ([]string, error)
}
