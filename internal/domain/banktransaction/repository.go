package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository persists bank transactions.
type Repository interface {
	// CreateBulk inserts new lines as read from a statement, in one transaction; an idempotency key already present saves none and returns ErrAlreadyExists.
	CreateBulk(ctx context.Context, lines []*BankTransaction) error
	Get(ctx context.Context, id string) (*BankTransaction, error)
	// GetForUpdate row-locks the line. Must be called inside a transaction.
	GetForUpdate(ctx context.Context, id string) (*BankTransaction, error)
	// List returns the lines under the filter and view, sorted and paged by its query filter; received_at sorts by
	// value date.
	List(ctx context.Context, filter *types.BankTransactionFilter) ([]*BankTransaction, error)
	// Count counts the lines List returns, ignoring the page.
	Count(ctx context.Context, filter *types.BankTransactionFilter) (int, error)
	// Update writes the line's state, classification, suggestions and the person's fields: status, ignore, customer, split,
	// confirm and reopen.
	Update(ctx context.Context, line *BankTransaction) error

	// Summary counts every tab under the filter (whatever its view) and sums amounts per currency.
	Summary(ctx context.Context, filter *types.BankTransactionFilter) (*Summary, error)
	// ImportProgress counts how far the classification of one statement file's lines got.
	ImportProgress(ctx context.Context, fileSHA256 string) (*ImportProgress, error)
	// ListImports lists the statement files lines came from, newest first, with the total count.
	ListImports(ctx context.Context, filter *types.QueryFilter) ([]*StatementFile, int, error)
}
