package dto

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Customer Entitlement and Usage DTOs
//
// These DTOs are used for the customer entitlement and usage APIs. They define the
// request and response structures for retrieving aggregated feature entitlements
// and usage summaries for a customer across all their subscriptions.
//
// These APIs are implemented in the BillingService:
// - GetCustomerEntitlements: Returns aggregated entitlements for a customer across all subscriptions
// - GetCustomerUsageSummary: Returns usage summaries for a customer's metered features
//
// The entitlement aggregation logic handles various feature types (metered, boolean, static)
// and provides a unified view of a customer's entitlements.

// GetCustomerEntitlementsRequest represents the request for getting customer entitlements
type GetCustomerEntitlementsRequest struct {
	FeatureIDs      []string `json:"feature_ids,omitempty" form:"feature_ids"`
	SubscriptionIDs []string `json:"subscription_ids,omitempty" form:"subscription_ids"`
	// RefreshGrants evaluates entitlement grants before returning their usage, so the read is slower.
	RefreshGrants bool `json:"refresh_grants,omitempty" form:"refresh_grants"`
}

func (r *GetCustomerEntitlementsRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// CustomerEntitlementsResponse represents the response for customer entitlements
type CustomerEntitlementsResponse struct {
	CustomerID    string                  `json:"customer_id"`
	Subscriptions []*SubscriptionResponse `json:"subscriptions"`
	Features      []*AggregatedFeature    `json:"features"`
}

// AggregatedFeature represents a feature with its aggregated entitlements
type AggregatedFeature struct {
	Feature     *FeatureResponse       `json:"feature"`
	Entitlement *AggregatedEntitlement `json:"entitlement"`
	Sources     []*EntitlementSource   `json:"sources"`
}

// GrantState is the runtime half of a grant-backed entitlement: what the customer
// can spend right now, and what led up to it.
type GrantState struct {
	Allowances []*GrantAllowanceState `json:"allowances"`
}

// GrantAllowanceState is one span of a grant-backed entitlement: what the customer
// was given over [ValidFrom, ValidTo) and what they spent against it.
type GrantAllowanceState struct {
	GrantID        string                        `json:"grant_id"`
	EntitlementID  string                        `json:"entitlement_id"`
	Measure        types.EntitlementGrantMeasure `json:"measure"`
	Unlimited      bool                          `json:"unlimited"`
	Quota          decimal.Decimal               `json:"quota" swaggertype:"string"`
	Usage          decimal.Decimal               `json:"usage" swaggertype:"string"`
	Remaining      *decimal.Decimal              `json:"remaining,omitempty" swaggertype:"string"`
	ValidFrom      time.Time                     `json:"valid_from"`
	ValidTo        time.Time                     `json:"valid_to"`
	Status         types.EntitlementGrantStatus  `json:"status"`
	IsActive       bool                          `json:"is_active"`
	LastComputedAt *time.Time                    `json:"last_computed_at,omitempty"`
	QuotaCrossedAt *time.Time                    `json:"quota_crossed_at,omitempty"`
}

// AggregatedEntitlement contains the final calculated entitlement values.
//
// For parallel aggregation, Buckets carries the per-entitlement view — each
// entry is an independent budget. UsageLimit still reports the sum for legacy display.
type AggregatedEntitlement struct {
	IsEnabled        bool                              `json:"is_enabled"`
	UsageLimit       *int64                            `json:"usage_limit,omitempty"`
	IsSoftLimit      bool                              `json:"is_soft_limit"`
	UsageResetPeriod types.EntitlementUsageResetPeriod `json:"usage_reset_period,omitempty"`
	StaticValues     []string                          `json:"static_values,omitempty"`
	ConfigValues     []map[string]any                  `json:"config_values,omitempty"`
	AggregationMode  types.EntitlementAggregationMode  `json:"aggregation_mode,omitempty"`
	Buckets          []*AggregatedEntitlementBucket    `json:"buckets,omitempty"`
	GrantConfig
	GrantState *GrantState `json:"grant_state,omitempty"`
}

type GrantConfig struct {
	GrantMeasure       types.EntitlementGrantMeasure      `json:"grant_measure,omitempty"`
	GrantQuota         *decimal.Decimal                   `json:"grant_quota,omitempty" swaggertype:"string"`
	GrantDurationValue *int                               `json:"grant_duration_value,omitempty"`
	GrantDurationUnit  types.EntitlementGrantDurationUnit `json:"grant_duration_unit,omitempty"`
	GrantUnlimited     bool                               `json:"grant_unlimited,omitempty"`
}

// AggregatedEntitlementBucket is one independent budget within a parallel feature.
type AggregatedEntitlementBucket struct {
	EntitlementID  string `json:"entitlement_id"`
	SourceEntityID string `json:"source_entity_id"`
	UsageLimit     *int64 `json:"usage_limit,omitempty"`
	GrantConfig
}

// EntitlementSourceType defines the type of entitlement source
type EntitlementSourceEntityType string

const (
	EntitlementSourceEntityTypePlan         EntitlementSourceEntityType = "plan"
	EntitlementSourceEntityTypeAddon        EntitlementSourceEntityType = "addon"
	EntitlementSourceEntityTypeSubscription EntitlementSourceEntityType = "subscription"
)

func (e EntitlementSourceEntityType) Validate() error {

	allowedValues := []string{
		string(EntitlementSourceEntityTypePlan),
		string(EntitlementSourceEntityTypeAddon),
		string(EntitlementSourceEntityTypeSubscription),
	}

	if !lo.Contains(allowedValues, string(e)) {
		return ierr.NewError("invalid entitlement source entity type").
			WithHint("Please provide a valid entitlement source entity type").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// EntitlementSource tracks which subscription provided the entitlement
type EntitlementSource struct {
	SubscriptionID   string                      `json:"subscription_id"`
	EntityID         string                      `json:"entity_id"`
	EntityType       EntitlementSourceEntityType `json:"entity_type"`
	Quantity         int64                       `json:"quantity"`
	EntityName       string                      `json:"entity_name"`
	EntitlementID    string                      `json:"entitlement_id"`
	IsEnabled        bool                        `json:"is_enabled"`
	UsageLimit       *int64                      `json:"usage_limit,omitempty"`
	StaticValue      string                      `json:"static_value,omitempty"`
	UsageResetPeriod types.BillingPeriod         `json:"usage_reset_period,omitempty"`
	ConfigValue      map[string]interface{}      `json:"config_value,omitempty"`
}

// GetCustomerUsageSummaryRequest represents the request for getting customer usage summary
type GetCustomerUsageSummaryRequest struct {
	CustomerID        string   `json:"customer_id,omitempty" form:"customer_id"`
	CustomerLookupKey string   `json:"customer_lookup_key,omitempty" form:"customer_lookup_key"`
	FeatureIDs        []string `json:"feature_ids,omitempty" form:"feature_ids"`
	FeatureLookupKeys []string `json:"feature_lookup_keys,omitempty" form:"feature_lookup_keys"`
	SubscriptionIDs   []string `json:"subscription_ids,omitempty" form:"subscription_ids"`
	// RefreshGrants evaluates entitlement grants before returning their usage, so the read is slower.
	RefreshGrants bool `json:"refresh_grants,omitempty" form:"refresh_grants"`
}

func (r *GetCustomerUsageSummaryRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// BillingPeriodInfo represents information about a billing period
type BillingPeriodInfo struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Period    string    `json:"period"` // e.g., "monthly", "yearly"
}

// CustomerUsageSummaryResponse represents the response for customer usage summary
type CustomerUsageSummaryResponse struct {
	CustomerID string                    `json:"customer_id"`
	Features   []*FeatureUsageSummary    `json:"features"`
	Period     *BillingPeriodInfo        `json:"period"`
	Pagination *types.PaginationResponse `json:"pagination,omitempty"`
}

// FeatureUsageSummary represents usage for a single feature
type FeatureUsageSummary struct {
	Feature      *FeatureResponse `json:"feature"`
	TotalLimit   *int64           `json:"total_limit"`
	IsUnlimited  bool             `json:"is_unlimited"`
	CurrentUsage decimal.Decimal  `json:"current_usage" swaggertype:"string"`
	UsagePercent decimal.Decimal  `json:"usage_percent" swaggertype:"string"`
	IsEnabled    bool             `json:"is_enabled"`
	IsSoftLimit  bool             `json:"is_soft_limit"`
	// Deprecated for grant-based features: use grant_state allowances' valid_to. Still the next reset time for legacy metered features.
	NextUsageResetAt *time.Time           `json:"next_usage_reset_at"`
	Sources          []*EntitlementSource `json:"sources"`
	GrantState       *GrantState          `json:"grant_state,omitempty"`

	GrantConfig

	// Buckets is one entry per independent budget on a parallel feature. The scalar
	// figures above cannot describe several budgets at once — a sum is not spendable
	// from any one of them — so a client showing a parallel feature reads these instead.
	// Empty for additive features, where the scalars are the whole truth.
	Buckets []*AggregatedEntitlementBucket `json:"buckets,omitempty"`
}
