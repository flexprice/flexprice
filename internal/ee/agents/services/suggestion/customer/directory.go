package customer

import "context"

// CustomerDirectory is the agent's read-only view of the tenant's customers.
// Implementations scope every lookup to the tenant and environment in ctx.
type CustomerDirectory interface {
	SearchByName(ctx context.Context, query string, limit int) ([]*CustomerRecord, error)
	SearchByEmail(ctx context.Context, emailOrDomain string, limit int) ([]*CustomerRecord, error)
	Get(ctx context.Context, id string) (*CustomerRecord, error)
	// Resolve returns, for each name that matches exactly one customer, that customer, keyed by the name given.
	Resolve(ctx context.Context, names []string) (map[string]*CustomerRecord, error)
}
