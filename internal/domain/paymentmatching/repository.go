package paymentmatching

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// CustomerAliasRepository persists customer aliases.
type CustomerAliasRepository interface {
	// Create saves the alias; the latest wins: one for the same kind and value and another customer is turned off,
	// one for the same customer is kept as it is.
	Create(ctx context.Context, a *CustomerAlias) error
	// Find returns the customer each (kind, value) maps to; missing pairs are absent.
	Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (map[string]string, error)
	Get(ctx context.Context, id string) (*CustomerAlias, error)
	// List returns active aliases, newest first, optionally for one customer.
	List(ctx context.Context, customerID string, limit, offset int) ([]*CustomerAlias, int, error)
	// Delete deactivates one alias.
	Delete(ctx context.Context, id string) error
	// DeactivateLearned deactivates the aliases a bank transaction taught for a customer.
	DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) error
}

// TransactionRepository answers the transactions surface's list and header queries in SQL.
type TransactionRepository interface {
	List(ctx context.Context, filter *types.TransactionFilter) (*TransactionPage, error)
	Summary(ctx context.Context, filter *types.TransactionFilter) (*TransactionSummary, error)
	// ImportProgress counts how far the classification of one statement file's lines got.
	ImportProgress(ctx context.Context, fileSHA256 string) (*ImportProgress, error)
	// ListImports lists the statement files bank lines came from, newest first, with the total count.
	ListImports(ctx context.Context, filter *types.QueryFilter) ([]*StatementFile, int, error)
}
