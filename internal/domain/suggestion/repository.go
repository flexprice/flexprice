package suggestion

import "context"

// Repository stores suggestions kept for review. Every method reads and writes the tenant and environment in ctx.
type Repository interface {
	// Create stores s unless its source message already has a suggestion of its type, and reports whether it did.
	Create(ctx context.Context, s *StoredSuggestion) (bool, error)
	Get(ctx context.Context, id string) (*StoredSuggestion, error)
	// GetForUpdate reads a suggestion and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*StoredSuggestion, error)
	// Review saves the decision on s, which must still be pending: ErrVersionConflict when it no longer is.
	Review(ctx context.Context, s *StoredSuggestion) error
	// SupersedeOlderPending marks superseded every pending reply triage of the invoice whose message was written before
	// the message of another reply triage of the invoice that is not an auto-reply.
	SupersedeOlderPending(ctx context.Context, invoiceID string) error
	// ListBySourceMessages returns the suggestions read from the given messages.
	ListBySourceMessages(ctx context.Context, emailLogIDs []string) ([]*StoredSuggestion, error)
	// ReplyTriageStates returns the reply triage state of each given invoice that has one.
	ReplyTriageStates(ctx context.Context, invoiceIDs []string) (map[string]*ReplyTriageState, error)
}
