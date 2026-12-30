package invoice

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for invoice persistence operations
type Repository interface {
	// Core invoice operations
	Create(ctx context.Context, inv *Invoice) error
	Get(ctx context.Context, id string) (*Invoice, error)
	GetWithoutLineItems(ctx context.Context, id string) (*Invoice, error)
	// GetForUpdate retrieves an invoice with a row-level lock (SELECT FOR UPDATE).
	// Must be called within a transaction so the lock is held until commit/rollback.
	GetForUpdate(ctx context.Context, id string) (*Invoice, error)
	// LockForUpdate takes the row lock of every invoice, in ID order. Must be called within a transaction.
	LockForUpdate(ctx context.Context, ids []string) error
	Update(ctx context.Context, inv *Invoice) error
	Delete(ctx context.Context, id string) error
	List(ctx context.Context, filter *types.InvoiceFilter) ([]*Invoice, error)
	// ListEnvironmentsWithNewlyOverdueInvoices returns, across all tenants, every environment holding a finalized,
	// unpaid invoice that fell due in [dueAfter, now) and is not yet marked overdue (overdue detector only).
	ListEnvironmentsWithNewlyOverdueInvoices(ctx context.Context, dueAfter, now time.Time) ([]types.TenantEnvironment, error)
	// MarkOverdue sets overdue_at to now on up to limit of the environment's newly overdue invoices and returns
	// them. An invoice is returned by exactly one call, so its invoice.overdue event is published once.
	MarkOverdue(ctx context.Context, dueAfter, now time.Time, limit int) ([]*Invoice, error)
	// ListFinalizationCandidates pages computed drafts across all tenants by id (scheduled jobs only).
	ListFinalizationCandidates(ctx context.Context, afterID string, limit int) ([]*Invoice, error)
	Count(ctx context.Context, filter *types.InvoiceFilter) (int, error)
	// AssignDefaultBillingEntities sets up to limit (all when limit <= 0) of the environment's invoices
	// without an entity to its default entity, bypassing the activity log.
	AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error)

	// Edge-specific operations
	// TODO: AddLineItems and RemoveLineItems are candidates for future removal
	// once all callers migrate to LineItemRepository.
	AddLineItems(ctx context.Context, invoiceID string, items []*InvoiceLineItem) error
	RemoveLineItems(ctx context.Context, invoiceID string, itemIDs []string) error

	// Bulk operations with edges
	CreateWithLineItems(ctx context.Context, inv *Invoice) error

	// Idempotency operations
	GetByIdempotencyKey(ctx context.Context, key string) (*Invoice, error)

	// Period validation
	ExistsForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (bool, error)
	// GetForPeriod returns the non-voided invoice for the given subscription period and billing reason, or ErrNotFound if none exists.
	// If billingReason is empty, it matches any billing reason (backward compat).
	GetForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (*Invoice, error)

	// UpdateDraftInvoicePeriod sets a draft invoice's period end, issue date, billing reason and idempotency key, for a
	// period that ends early. Returns ErrNotFound if the invoice is not a draft.
	UpdateDraftInvoicePeriod(ctx context.Context, id string, periodEnd, issueDate time.Time, billingReason string, idempotencyKey string) error

	// GetNextInvoiceNumber generates and returns the next invoice number for a tenant
	// Format: INV-YYYYMM-XXXXX
	// The prefix is recorded on the period's counter row and printed in the number.
	GetNextInvoiceNumber(ctx context.Context, invoiceConfig *types.InvoiceConfig, prefix string) (string, error)

	// GetNextBillingSequence returns the next billing sequence number for a subscription
	GetNextBillingSequence(ctx context.Context, subscriptionID string) (int, error)

	// GetInvoicesForExport pages invoices; nil customerIDs means all.
	GetInvoicesForExport(ctx context.Context, tenantID, envID string, startTime, endTime time.Time, limit, offset int, customerIDs []string) ([]*Invoice, error)

	// Dashboard methods
	GetRevenueTrend(ctx context.Context, windowCount int) ([]types.RevenueTrendWindow, error)
	GetInvoicePaymentStatus(ctx context.Context) (*types.InvoicePaymentStatus, error)

	// ListPendingInvoicesByProvider returns finalized+unpaid invoices already synced to
	// an active connection of the given provider.
	ListPendingInvoicesByProvider(ctx context.Context, provider types.SecretProvider) ([]PendingProviderInvoice, error)
}
