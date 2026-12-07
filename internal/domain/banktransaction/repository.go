package banktransaction

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository persists bank transactions.
type Repository interface {
	// CreateBulk inserts many lines; a fingerprint already present fails the batch with ErrAlreadyExists.
	CreateBulk(ctx context.Context, lines []*BankTransaction) error
	Get(ctx context.Context, id string) (*BankTransaction, error)
	// GetForUpdate row-locks the line. Must be called inside a transaction.
	GetForUpdate(ctx context.Context, id string) (*BankTransaction, error)
	List(ctx context.Context, filter *types.BankTransactionFilter) ([]*BankTransaction, error)
	// Update writes the line's state and the person's fields: status, ignore, duplicate, customer, split, confirm and
	// reopen. It never writes the suggestion.
	Update(ctx context.Context, line *BankTransaction) error
	// SaveSuggestion writes only the matching fields: classification, suggested customer and split, and evidence. It
	// changes nothing on a line that is no longer PENDING.
	SaveSuggestion(ctx context.Context, line *BankTransaction) error
	// ResetSuggestion clears the suggestion of a PENDING line, keeping the evidence given, only while it is still the
	// one classified under version and no person chose a customer or split; it reports whether it cleared.
	ResetSuggestion(ctx context.Context, line *BankTransaction, version string) (bool, error)
}
