package customer

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Ref identifies a customer without loading the row.
type Ref struct {
	ID         string
	ExternalID string
}

// Repository defines the interface for customer data access
type Repository interface {
	Create(ctx context.Context, customer *Customer) error
	Get(ctx context.Context, id string) (*Customer, error)
	List(ctx context.Context, filter *types.CustomerFilter) ([]*Customer, error)
	Count(ctx context.Context, filter *types.CustomerFilter) (int, error)
	ListAll(ctx context.Context, filter *types.CustomerFilter) ([]*Customer, error)
	// ListByFilterPage pages matches by id.
	ListByFilterPage(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*Customer, error)
	// ListMetadataPageByFilter pages ID and metadata only.
	ListMetadataPageByFilter(ctx context.Context, filter *types.CustomerFilter, afterID string, limit int) ([]*Customer, error)
	// ListRefsByFilter returns id and external id of matches; errors when more than max (no cap when max <= 0).
	ListRefsByFilter(ctx context.Context, filter *types.CustomerFilter, max int) ([]Ref, error)
	Update(ctx context.Context, customer *Customer) error
	// UpdateBillingEntity writes only billing_entity_id and metadata.
	UpdateBillingEntity(ctx context.Context, customer *Customer) error
	Delete(ctx context.Context, customer *Customer) error
	// Reaches non-readable statuses
	UpdateStatus(ctx context.Context, customerID string, status types.Status) error
	GetByLookupKey(ctx context.Context, lookupKey string) (*Customer, error)
	// AssignDefaultBillingEntities sets up to limit (all when limit <= 0) of the environment's customers
	// without an entity to its default entity, bypassing the activity log.
	AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error)
	// GetUsageRollupEligible reads whether the customer's wallet balance can be served from the usage rollup;
	// nil means it has not been evaluated since it was last cleared.
	GetUsageRollupEligible(ctx context.Context, id string) (*bool, error)
	// SetUsageRollupEligible saves the customer's evaluated flag. It and ClearUsageRollupEligible bypass the
	// activity log: the flag is internal bookkeeping.
	SetUsageRollupEligible(ctx context.Context, id string, eligible bool) error
	// ClearUsageRollupEligible sets the customers' flag to not evaluated.
	ClearUsageRollupEligible(ctx context.Context, ids []string) error
}

// AliasRepository persists customer aliases.
type AliasRepository interface {
	// Create saves the alias; the latest wins: one for the same kind and value and another customer is turned off,
	// one for the same customer is kept and takes this alias's source, so undoing the older confirmation keeps it.
	Create(ctx context.Context, a *Alias) error
	// Find returns the customer each (kind, value) maps to; missing pairs are absent.
	Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (map[string]string, error)
	Get(ctx context.Context, id string) (*Alias, error)
	// List returns active aliases, newest first, optionally for one customer.
	List(ctx context.Context, customerID string, limit, offset int) ([]*Alias, int, error)
	// Delete deactivates one alias.
	Delete(ctx context.Context, id string) error
	// DeactivateLearned deactivates the aliases a bank transaction taught for a customer.
	DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) error
}
