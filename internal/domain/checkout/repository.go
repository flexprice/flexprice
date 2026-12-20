package checkout

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the persistence interface for CheckoutSession.
type Repository interface {
	// Create inserts a new session. Returns ierr.ErrAlreadyExists if the active
	// idempotency key index fires (same key still in initiated|pending state).
	Create(ctx context.Context, session *CheckoutSession) error

	// Get retrieves a checkout session by ID.
	Get(ctx context.Context, id string) (*CheckoutSession, error)

	// GetForUpdate locks a session for a provider-result merge inside a transaction.
	// Archived failures still own late captures and can require refunds.
	// Returns ierr.ErrNotFound if the session does not exist in the caller's scope.
	GetForUpdate(ctx context.Context, id string) (*CheckoutSession, error)

	// UpdateProviderResult saves payment progress on a locked session without changing its lifecycle.
	// Returns ierr.ErrNotFound if the session is missing or already completed.
	UpdateProviderResult(ctx context.Context, id string, result *types.CheckoutProviderResult) error

	// Update writes all mutable fields in a single SQL UPDATE. No transaction.
	Update(ctx context.Context, session *CheckoutSession) error

	// List returns checkout sessions matching the provided filter.
	List(ctx context.Context, filter *types.CheckoutSessionFilter) ([]*CheckoutSession, error)

	// Count returns the number of sessions matching the filter.
	Count(ctx context.Context, filter *types.CheckoutSessionFilter) (int, error)

	// GetByIdempotencyKey returns the active (initiated|pending) session for the key.
	// tenant_id and environment_id are extracted from ctx.
	// Returns ierr.ErrNotFound if no active session exists.
	GetByIdempotencyKey(ctx context.Context, key string) (*CheckoutSession, error)

	// GetByCheckoutInvoiceID returns the active (initiated|pending) session gating the
	// invoice, or nil when none is.
	GetByCheckoutInvoiceID(ctx context.Context, invoiceID string) (*CheckoutSession, error)

	// GetSessionByPaymentID returns the session owning the payment in any checkout status
	GetSessionByPaymentID(ctx context.Context, paymentID string) (*CheckoutSession, error)

	// Delete soft-deletes a checkout session by setting status to archived.
	Delete(ctx context.Context, id string) error

	// MarkCompleted atomically transitions the session from pending/initiated to completed.
	// Returns (true, nil) if this call claimed the transition.
	// Returns (false, nil) if the session was already in a terminal state — idempotent no-op.
	// Never returns an error for the already-terminal case.
	MarkCompleted(ctx context.Context, sessionID string, completedAt time.Time, providerResult *types.CheckoutProviderResult) (bool, error)

	// MarkTerminal atomically transitions the session from pending/initiated to expired or failed.
	// Returns (true, nil) if this call claimed the transition.
	// Returns (false, nil) if the session was already in a terminal state — idempotent no-op.
	// cancelled records that a cancel ended the session, setting cancelled_at.
	MarkTerminal(ctx context.Context, sessionID string, status types.CheckoutStatus, failureReason *string, cancelled bool) (bool, error)

	// ListExpiredCheckoutSessions is the cross-tenant expiry worker's scan for overdue active
	// sessions and unresolved captures on closed sessions. Each follow-up uses the owner's scope.
	ListExpiredCheckoutSessions(ctx context.Context, effectiveDate time.Time, limit, offset int) ([]*CheckoutSession, error)
}
