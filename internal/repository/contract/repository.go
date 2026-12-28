package contract

import (
	"context"

	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/shopspring/decimal"
)

// Repository persists contracts and their associations.
type Repository interface {
	Create(ctx context.Context, c *domainContract.Contract) error
	// CreateAssociation links an entity, such as a subscription, to an existing contract.
	CreateAssociation(ctx context.Context, a *domainContract.Association) error
	GetByID(ctx context.Context, id string) (*domainContract.Contract, error)
	GetBySubscriptionID(ctx context.Context, subscriptionID string) (*domainContract.Contract, error)
	// ListPriceIDs returns the prices on published line items of every subscription that belongs to a contract.
	ListPriceIDs(ctx context.Context) ([]string, error)
	ListAssociations(ctx context.Context, contractID string) ([]*domainContract.Association, error)
	// Update writes every field except the review; it writes the name only until a review is saved.
	Update(ctx context.Context, c *domainContract.Contract) error
	// UpdateReview stores the contract's review and name.
	UpdateReview(ctx context.Context, c *domainContract.Contract) error
	MarkExtractionFailed(ctx context.Context, id, reason string) error
	List(ctx context.Context, filter *Filter) ([]*domainContract.Contract, error)
	Count(ctx context.Context, filter *Filter) (int, error)
	// CountByProduct returns, per product id in filter.ProductIDs, the contracts of the filter with a
	// performance obligation on that product. A contract counts once per product.
	CountByProduct(ctx context.Context, filter *Filter) (map[string]int, error)
	// ProductValuesByContract returns, per contract id, how much of the contract's value is allocated to each of its
	// products, by product id.
	ProductValuesByContract(ctx context.Context, contractIDs []string) (map[string]map[string]decimal.Decimal, error)
}
