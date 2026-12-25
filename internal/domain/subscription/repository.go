package subscription

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

type Repository interface {
	Create(ctx context.Context, subscription *Subscription) error
	Get(ctx context.Context, id string) (*Subscription, error)
	// GetTimezone reads the timezone without accessing the shared subscription cache.
	GetTimezone(ctx context.Context, id string) (string, error)

	GetForUpdate(ctx context.Context, id string) (*Subscription, error)
	Update(ctx context.Context, subscription *Subscription) error
	// Activate saves the subscription as active and dates its first activation.
	Activate(ctx context.Context, subscription *Subscription) error
	// UpdatePlan moves the subscription to planID from startedAt.
	UpdatePlan(ctx context.Context, id, planID string, startedAt time.Time) error
	Delete(ctx context.Context, id string) error
	List(ctx context.Context, filter *types.SubscriptionFilter) ([]*Subscription, error)
	Count(ctx context.Context, filter *types.SubscriptionFilter) (int, error)
	ListAll(ctx context.Context, filter *types.SubscriptionFilter) ([]*Subscription, error)
	GetSubscriptionsForBillingPeriodUpdate(ctx context.Context, filter *types.SubscriptionFilter) ([]*Subscription, error)
	CreateWithLineItems(ctx context.Context, subscription *Subscription, items []*SubscriptionLineItem) error
	GetWithLineItems(ctx context.Context, id string) (*Subscription, []*SubscriptionLineItem, error)
	ListByCustomerID(ctx context.Context, customerID string) ([]*Subscription, error)

	// Pause-related methods
	CreatePause(ctx context.Context, pause *SubscriptionPause) error
	GetPause(ctx context.Context, id string) (*SubscriptionPause, error)
	UpdatePause(ctx context.Context, pause *SubscriptionPause) error
	ListPauses(ctx context.Context, subscriptionID string) ([]*SubscriptionPause, error)
	GetWithPauses(ctx context.Context, id string) (*Subscription, []*SubscriptionPause, error)

	// Renewal due alert methods
	ListSubscriptionsDueForRenewal(ctx context.Context, referenceTime time.Time) ([]*Subscription, error)

	// Dashboard methods
	GetRecentSubscriptionsByPlan(ctx context.Context) ([]types.SubscriptionPlanCount, error)

	// GetSubscriptionsWithAutoInvoiceThreshold returns active, published subscriptions (paginated)
	// where auto_invoice_threshold is set on the subscription (non-nil and > 0).
	GetSubscriptionsWithAutoInvoiceThreshold(ctx context.Context, limit, offset int) ([]*Subscription, error)

	// ListEnvironmentsWithGatedActiveSubscriptions returns, across all tenants, every environment
	// holding an active subscription whose payment behavior gates it on invoice payment.
	ListEnvironmentsWithGatedActiveSubscriptions(ctx context.Context) ([]types.TenantEnvironment, error)

	// ListEnvironmentsForAutoCancellation returns, across all tenants, every environment where
	// auto-cancellation is enabled by the environment setting or a customer or subscription override.
	ListEnvironmentsForAutoCancellation(ctx context.Context) ([]types.TenantEnvironment, error)

	// MarkOverdueGatedSubscriptionsIncomplete moves active payment-gated subscriptions with an unpaid
	// renewal invoice due within their grace period before asOf to incomplete and returns their IDs.
	// graceDays is the environment value; subscription and customer overrides take precedence.
	MarkOverdueGatedSubscriptionsIncomplete(ctx context.Context, asOf time.Time, graceDays int) ([]string, error)

	// ListIDsForARRScope returns keyset-paginated subscription IDs (id > cursor, ordered by id ASC)
	// within the ctx tenant and environment matching the given ARR compute scope.
	ListIDsForARRScope(ctx context.Context, scope types.ARRComputeScope, scopeID, cursor string, limit int) ([]string, error)
}
