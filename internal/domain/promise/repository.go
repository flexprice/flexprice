package promise

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores promises to pay. Every method but ListExpiredActive reads and writes the tenant and environment
// in ctx.
type Repository interface {
	CreateMany(ctx context.Context, promises []*Promise) error
	Get(ctx context.Context, id string) (*Promise, error)
	// GetForUpdate reads a promise and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*Promise, error)
	// ListByInvoice returns the invoice's promises, newest first.
	ListByInvoice(ctx context.Context, invoiceID string) ([]*Promise, error)
	// ListOpenByInvoices returns the open promises of the given invoices, newest first.
	ListOpenByInvoices(ctx context.Context, invoiceIDs []string) ([]*Promise, error)
	// ResolveForInvoice moves the invoice's promises in one of from to state for reason and returns them; none
	// matching is not an error.
	ResolveForInvoice(ctx context.Context, invoiceID string, from []types.PromiseState, state types.PromiseState, reason types.PromiseResolvedReason) ([]*Promise, error)
	// Update saves the state, date, grace and resolution of p while it is still in previous: ErrVersionConflict when
	// it no longer is.
	Update(ctx context.Context, p *Promise, previous types.PromiseState) error
	// HoldsReminders reports whether the invoice has a promise that holds its reminders at now (Promise.HoldsReminders).
	HoldsReminders(ctx context.Context, invoiceID string, now time.Time) (bool, error)
	// ListExpiredActive lists, across tenants, up to limit active promises whose grace ended before now. Only ID,
	// TenantID, EnvironmentID and InvoiceID are set.
	ListExpiredActive(ctx context.Context, now time.Time, limit int) ([]*Promise, error)
}
