package cache

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// BaseCache provides common caching operations
type BaseCache interface {
	IsEnabled() bool

	// Get retrieves a value from the cache
	// Returns the value and a boolean indicating whether the key was found
	Get(ctx context.Context, key string) (interface{}, bool)

	// Set adds a value to the cache with the specified expiration
	// If expiration is 0, the item never expires (but may be evicted)
	Set(ctx context.Context, key string, value interface{}, expiration time.Duration)

	// Delete removes a key from the cache
	Delete(ctx context.Context, key string)

	// DeleteByPrefix removes all keys with the given prefix
	DeleteByPrefix(ctx context.Context, prefix string)

	// Flush removes all items from the cache
	Flush(ctx context.Context)

	// ForceCacheGet retrieves a value from the cache without checking if the cache is enabled
	ForceCacheGet(ctx context.Context, key string) (interface{}, bool)

	// ForceCacheSet adds a value to the cache without checking if the cache is enabled
	ForceCacheSet(ctx context.Context, key string, value interface{}, expiration time.Duration)

	// ForceCacheDelete removes a value from the cache without checking if the cache is enabled
	ForceCacheDelete(ctx context.Context, key string)
}

// InMemoryCache defines the interface for caching operations
type InMemoryCache interface {
	BaseCache
	IsInMemory() bool
}

type RedisCache interface {
	BaseCache
	IsRedisCache() bool

	ForceCacheGetWithTTL(ctx context.Context, key string) (interface{}, time.Duration, bool)

	// ForceCacheGetWithError reads a value without checking if the cache is enabled. Unlike
	// ForceCacheGet it returns a Redis failure as an error instead of reporting a miss.
	ForceCacheGetWithError(ctx context.Context, key string) (_ interface{}, found bool, _ error)

	// GetBulk retrieves many keys in one round trip, returning the values
	// found (keyed by the original key) and the keys not found — callers
	// fetch those from the DB and Set them back. A disabled cache reports
	// every key missing.
	GetBulk(ctx context.Context, keys []string) (found map[string]interface{}, missing []string)

	// DeleteBulk removes the keys in one round trip.
	DeleteBulk(ctx context.Context, keys []string)

	// The bulk writes below send all their commands in one round trip and ignore the cache-enabled config.

	// HSetIncrementBulk adds each value to its hash field. Not idempotent: a retried pipeline can apply it twice.
	HSetIncrementBulk(ctx context.Context, items []HashIncrement) error
	// SetMaxBulk raises each member's sorted-set score to the given score when it is higher.
	SetMaxBulk(ctx context.Context, items []MaxScore) error
	// GetHashBulk returns every field of each hash, in key order, in one round trip; a missing key returns an empty map.
	GetHashBulk(ctx context.Context, keys []string) ([]map[string]string, error)
	// GetMaxBulk returns the maxima SetMaxBulk kept under each key, member to score, in key order, in one round trip.
	GetMaxBulk(ctx context.Context, keys []string) ([]map[string]float64, error)
	// Incr increments counter, sets ttl.
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)

	// TrySetNX sets key only if absent; reports whether it was set.
	TrySetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error)
}

// HashIncrement adds Value to Field of the hash at Key and sets the key's TTL.
type HashIncrement struct {
	Key   string
	Field string
	Value float64
	TTL   time.Duration
}

// MaxScore raises Member's score in the sorted set at Key to Score when higher and sets the key's TTL.
type MaxScore struct {
	Key    string
	Member string
	Score  float64
	TTL    time.Duration
}

// Predefined cache key prefixes for different entity types
const (
	PrefixSecret                     = "secret:v1:"
	PrefixCustomer                   = "customer:v1:"
	PrefixUser                       = "user:v1:"
	PrefixTenant                     = "tenant:v2:"
	PrefixPlan                       = "plan:v1:"
	PrefixSubscription               = "subscription:v1:"
	PrefixPrice                      = "price:v1:"
	PrefixMeter                      = "meter:v1:"
	PrefixEvent                      = "event:v1:"
	PrefixWallet                     = "wallet:v1:"
	PrefixInvoice                    = "invoice:v1:"
	PrefixFeature                    = "feature:v1:"
	PrefixEntitlement                = "entitlement:v1:"
	PrefixPayment                    = "payment:v1:"
	PrefixPaymentMethod              = "payment_method:v1:"
	PrefixCreditGrantApplication     = "creditgrantapplication:v1:"
	PrefixCreditNote                 = "creditnote:v1:"
	PrefixTaxRate                    = "taxrate:v1:"
	PrefixTaxAssociation             = "taxassociation:v1:"
	PrefixTaxApplied                 = "taxapplied:v1:"
	PrefixCoupon                     = "coupon:v1:"
	PrefixCouponAssociation          = "couponassociation:v1:"
	PrefixCouponApplication          = "couponapplication:v1:"
	PrefixAddon                      = "addon:v1:"
	PrefixAddonAssociation           = "addonassociation:v1:"
	PrefixEntityIntegrationMapping   = "entity_integration_mapping:v1:"
	PrefixConnection                 = "connection:v1:"
	PrefixSettings                   = "settings:v1:"
	PrefixEnvironment                = "environment:v1:"
	PrefixEnvironmentType            = "environment_type:v1:" // environment type only, for telemetry labels
	PrefixCreditGrant                = "creditgrant:v1:"
	PrefixGroup                      = "group:v1:"
	PrefixSubscriptionLineItem       = "subscription_line_item:v1:"
	PrefixInvoiceLineItem            = "invoice_line_item:v1:"
	PrefixWalletAlertThrottle        = "wallet_alert_throttle:v1:"
	PrefixUsageAlertSchedule         = "usage_alert_schedule:v1:"
	PrefixSettingsByKey              = "settings_by_key:v1:"
	PrefixCostsheet                  = "costsheet:v1:"
	PrefixBillerTaxIDs               = "biller_tax_ids:v1:"
	PrefixPriceUnit                  = "price_unit:v1:"
	PrefixWalletRealTimeBalance      = "wallet_realtime_balance:v1:"
	PrefixWorkflowExecution          = "workflow_execution:v1:"
	PrefixRazorpayWebhookRefundLock  = "razorpay:webhook-refund:"
	PrefixChargebeeWebhookRefundLock = "chargebee:webhook-refund:"
	PrefixStripeWebhookRefundLock    = "stripe:webhook-refund:"
	PrefixTabsInvoiceSyncLock        = "tabs:invoice_sync:"
	// PrefixStripeCustomerSyncLock guards first-time Stripe customer creation for a
	// FlexPrice customer (used with customerID) so concurrent callers cannot each
	// create their own Stripe customer.
	PrefixStripeCustomerSyncLock = "stripe:customer_sync:"
	// PrefixCreditGrantApplyLock serializes credit grant application per customer.
	PrefixCreditGrantApplyLock = "credit_grant:apply:"
	// PrefixCheckoutPollLock debounces gateway reconciliation on the checkout read
	// (used with the payment ID). Acquired and never released — TTL expiry is the window.
	PrefixCheckoutPollLock       = "checkout:poll:"
	PrefixPublishedConnections   = "published_connections:"
	PrefixMeterFeature           = "meter:feature:v1:"
	PrefixReportResult           = "report_result:v1:"
	PrefixUsageSnapshot          = "usage_snapshot:v1:"
	PrefixUsageRollupEligibility = "usage_rollup_eligibility:v1:"
	// Kept apart from PrefixEvent dedup keys.
	PrefixRejectedWebhook = "rejected_webhook:v1:"
	// PrefixConnectionIssuedValues holds the JSON of types.ConnectionIssuedValues for a connection
	// not yet created (used with the provider type), until it is created or the values expire.
	PrefixConnectionIssuedValues = "connection_issued_values:v1:"
	// Usage rollup: a customer's hourly SUM/COUNT hash and MAX sorted set.
	PrefixUsageRollupQty = "usage_rollup_qty:v1:"
	PrefixUsageRollupMax = "usage_rollup_max:v1:"
)

// GenerateKey creates a cache key from a prefix and a set of parameters
// It joins all parameters with a colon and appends them to the prefix
func GenerateKey(ctx context.Context, prefix string, params ...any) string {
	parts := make([]string, 0, len(params)+3)

	if ctx != nil {
		tenantId := types.GetTenantID(ctx)
		environmentId := types.GetEnvironmentID(ctx)
		if tenantId != "" {
			parts = append(parts, tenantId)
			if environmentId != "" {
				parts = append(parts, environmentId)
			}
		}
	}

	parts = append(parts, prefix)

	for _, param := range params {
		parts = append(parts, fmt.Sprintf("%v", param))
	}

	return strings.Join(parts, ":")
}
