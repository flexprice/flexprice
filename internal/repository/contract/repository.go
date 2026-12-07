package contract

import (
	"context"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
)

// Repository persists contracts and their associations.
type Repository interface {
	Create(ctx context.Context, c *domainContract.Contract) error
	CreateWithAssociation(ctx context.Context, c *domainContract.Contract, a *domainContract.Association) error
	GetByID(ctx context.Context, id string) (*domainContract.Contract, error)
	GetBySubscriptionID(ctx context.Context, subscriptionID string) (*domainContract.Contract, error)
	ListAssociations(ctx context.Context, contractID string) ([]*domainContract.Association, error)
	// Update writes every field except the review, which only UpdateReview writes.
	Update(ctx context.Context, c *domainContract.Contract) error
	// UpdateReview stores the contract's review and name if the stored version is still version, and returns the new version.
	UpdateReview(ctx context.Context, c *domainContract.Contract, version int) (int, error)
	MarkExtractionFailed(ctx context.Context, id, reason string) error
	List(ctx context.Context, filter *Filter) ([]*domainContract.Contract, error)
	Count(ctx context.Context, filter *Filter) (int, error)
}
