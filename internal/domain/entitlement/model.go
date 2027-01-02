package entitlement

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Entitlement represents the benefits a customer gets from a subscription plan
type Entitlement struct {
	ID                  string                            `json:"id"`
	EntityType          types.EntitlementEntityType       `json:"entity_type"`
	EntityID            string                            `json:"entity_id"`
	FeatureID           string                            `json:"feature_id"`
	FeatureType         types.FeatureType                 `json:"feature_type"`
	IsEnabled           bool                              `json:"is_enabled"`
	UsageLimit          *int64                            `json:"usage_limit"`
	UsageResetPeriod    types.EntitlementUsageResetPeriod `json:"usage_reset_period"`
	IsSoftLimit         bool                              `json:"is_soft_limit"`
	StaticValue         string                            `json:"static_value"`
	EnvironmentID       string                            `json:"environment_id"`
	DisplayOrder        int                               `json:"display_order"`
	ConfigValue         map[string]interface{}            `json:"config_value,omitempty"`
	ParentEntitlementID *string                           `json:"parent_entitlement_id,omitempty"`
	StartDate           *time.Time                        `json:"start_date,omitempty"`
	EndDate             *time.Time                        `json:"end_date,omitempty"`

	// Grant config; all-or-nothing set (see validateGrantConfig). Presence of a
	// grant config turns the entitlement into a time-boxed bucket source.
	GrantMeasure            types.EntitlementGrantMeasure            `json:"grant_measure,omitempty"`
	GrantDurationValue      *int                                     `json:"grant_duration_value,omitempty"`
	GrantDurationUnit       types.EntitlementGrantDurationUnit       `json:"grant_duration_unit,omitempty"`
	GrantAllocationBehavior types.EntitlementGrantAllocationBehavior `json:"grant_allocation_behavior,omitempty"`
	GrantQuota              *decimal.Decimal                         `json:"grant_quota,omitempty" swaggertype:"string"`
	AggregationMode         types.EntitlementAggregationMode         `json:"aggregation_mode,omitempty"`
	GrantScope              types.EntitlementGrantScopeEntityType    `json:"grant_scope,omitempty"`

	types.BaseModel
}

// IsSubscriptionScoped reports whether the entitlement is a subscription entitlement grant: a dollar
// entitlement grant over every usage line on the subscription, with no feature.
func (e *Entitlement) IsSubscriptionScoped() bool {
	return e != nil && e.EffectiveGrantScope() == types.EntitlementGrantScopeSubscription
}

// EffectiveGrantScope is the entitlement's grant scope; an unset scope means a feature grant.
func (e *Entitlement) EffectiveGrantScope() types.EntitlementGrantScopeEntityType {
	if e == nil || e.GrantScope == "" {
		return types.EntitlementGrantScopeFeature
	}
	return e.GrantScope
}

func (e *Entitlement) GetEntityType() types.EntitlementEntityType {
	if e == nil {
		return ""
	}
	return e.EntityType
}

func (e *Entitlement) GetEntityID() string {
	if e == nil {
		return ""
	}
	return e.EntityID
}

// HasGrantConfig reports whether this entitlement carries a grant config and
// therefore rolls into entitlement_grants.
func (e *Entitlement) HasGrantConfig() bool {
	if e == nil {
		return false
	}
	return e.GrantQuota != nil || e.GrantDurationValue != nil || e.GrantMeasure != "" || e.GrantDurationUnit != ""
}

func (e *Entitlement) IsUnlimitedGrant() bool {
	return e != nil && e.HasGrantConfig() && e.GrantQuota == nil
}

// IsLiveAt reports whether start_date <= at < end_date; a missing date is unbounded.
func (e *Entitlement) IsLiveAt(at time.Time) bool {
	return (e.StartDate == nil || !e.StartDate.After(at)) &&
		(e.EndDate == nil || e.EndDate.After(at))
}

func (e *Entitlement) IsSubscriptionOverride() bool {
	return e != nil &&
		e.EntityType == types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION &&
		lo.FromPtr(e.ParentEntitlementID) != ""
}

// GrantConfigEquals reports whether two entitlements describe the same allowance —
// the same amount, measured the same way, over the same window, stacking the same way.
// Everything else about an entitlement can differ.
func (e *Entitlement) GrantConfigEquals(other *Entitlement) bool {
	if e == nil || other == nil {
		return e == other
	}
	return e.GrantMeasure == other.GrantMeasure &&
		e.GrantDurationUnit == other.GrantDurationUnit &&
		e.GrantAllocationBehavior == other.GrantAllocationBehavior &&
		e.AggregationMode == other.AggregationMode &&
		lo.FromPtr(e.GrantDurationValue) == lo.FromPtr(other.GrantDurationValue) &&
		QuotaEquals(e.GrantQuota, other.GrantQuota)
}

// QuotaEquals compares two optional quotas. Nil is unlimited, so it equals only nil.
func QuotaEquals(a, b *decimal.Decimal) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (e *Entitlement) ApplyGrantDefaults() {
	if !e.HasGrantConfig() || e.GrantAllocationBehavior != "" {
		return
	}
	if e.GrantDurationUnit.FollowsBillingAnchor() {
		return
	}
	e.GrantAllocationBehavior = types.EntitlementGrantAllocationBehaviorFirstUsage
}

// SameGrantDuration reports whether two quotas are configured with the same duration.
func (e *Entitlement) SameGrantDuration(other *Entitlement) bool {
	return e.GrantDurationUnit == other.GrantDurationUnit &&
		lo.FromPtr(e.GrantDurationValue) == lo.FromPtr(other.GrantDurationValue)
}

// GrantResetText is how often the quota resets, worded for an error message, such as "monthly" or "every 5 days".
func (e *Entitlement) GrantResetText() string {
	switch e.GrantDurationUnit {
	case types.EntitlementGrantDurationUnitMonth:
		return "monthly"
	case types.EntitlementGrantDurationUnitSubscriptionPeriod:
		return "every billing period"
	}
	if value := lo.FromPtr(e.GrantDurationValue); value > 1 {
		return fmt.Sprintf("every %d %ss", value, e.GrantDurationUnit)
	}
	return fmt.Sprintf("every %s", e.GrantDurationUnit)
}

func (e *Entitlement) GrantDuration() (time.Duration, error) {
	if e == nil {
		return 0, ierr.NewError("grant_duration_value is required for grant-based entitlements").
			Mark(ierr.ErrValidation)
	}
	if e.GrantDurationUnit.FollowsBillingAnchor() {
		// No fixed duration: the window comes from the billing dates, so callers
		// branch on GrantDurationUnit and never use this value.
		return 0, nil
	}
	if e.GrantDurationValue == nil {
		return 0, ierr.NewError("grant_duration_value is required for grant-based entitlements").
			Mark(ierr.ErrValidation)
	}
	return types.EntitlementGrantDurationOf(*e.GrantDurationValue, e.GrantDurationUnit)
}

// EntitlementCloneOverrides holds optional overrides for CopyWith. Nil fields mean "keep existing value".
type EntitlementCloneOverrides struct {
	ID            *string
	EntityType    *types.EntitlementEntityType
	EntityID      *string
	FeatureID     *string // nil = keep existing; non-nil = remap (e.g. cross-env clone)
	EnvironmentID *string // nil = derive from ctx; non-nil = use explicit value
	BaseModel     *types.BaseModel
}

// CopyWith returns a shallow copy of the entitlement with optional overrides applied.
// Pointer fields on the original (UsageLimit, ParentEntitlementID, StartDate, EndDate) are shallow-copied.
// If BaseModel is not in overrides, uses types.GetDefaultBaseModel(ctx).
func (e *Entitlement) CopyWith(ctx context.Context, overrides *EntitlementCloneOverrides) *Entitlement {
	if e == nil {
		return nil
	}
	out := lo.FromPtr(e)
	if overrides == nil {
		return lo.ToPtr(out)
	}
	if overrides.ID != nil {
		out.ID = lo.FromPtr(overrides.ID)
	}
	if overrides.EntityType != nil {
		out.EntityType = lo.FromPtr(overrides.EntityType)
	}
	if overrides.EntityID != nil {
		out.EntityID = lo.FromPtr(overrides.EntityID)
	}
	if overrides.FeatureID != nil {
		out.FeatureID = lo.FromPtr(overrides.FeatureID)
	}
	if overrides.BaseModel != nil {
		out.BaseModel = lo.FromPtr(overrides.BaseModel)
	} else {
		out.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	// EnvironmentID is NOT part of BaseModel — set explicitly or fall back to context
	if overrides.EnvironmentID != nil {
		out.EnvironmentID = lo.FromPtr(overrides.EnvironmentID)
	} else {
		out.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	return lo.ToPtr(out)
}

// Validate performs validation on the entitlement
func (e *Entitlement) Validate() error {
	if e.EntityType == "" {
		return ierr.NewError("entity_type is required").
			WithHint("Please provide a valid entity type").
			Mark(ierr.ErrValidation)
	}
	if err := e.EntityType.Validate(); err != nil {
		return ierr.WithError(err).
			WithHint("Invalid entity type").
			Mark(ierr.ErrValidation)
	}
	if e.IsSubscriptionScoped() {
		return e.validateSubscriptionScope()
	}
	if e.GrantScope != "" && e.GrantScope != types.EntitlementGrantScopeFeature {
		return ierr.NewError("grant_scope must be feature or subscription").
			WithReportableDetails(map[string]interface{}{"grant_scope": e.GrantScope}).
			Mark(ierr.ErrValidation)
	}
	if e.FeatureID == "" {
		return ierr.NewError("feature_id is required").
			WithHint("Please provide a valid feature ID").
			Mark(ierr.ErrValidation)
	}
	if e.FeatureType == "" {
		return ierr.NewError("feature_type is required").
			WithHint("Please specify the feature type").
			Mark(ierr.ErrValidation)
	}

	// Validate based on feature type
	switch e.FeatureType {
	case types.FeatureTypeMetered:
		if e.UsageResetPeriod != "" {
			if err := e.UsageResetPeriod.Validate(); err != nil {
				return ierr.WithError(err).
					WithHint("Invalid usage reset period").
					WithReportableDetails(map[string]interface{}{
						"usage_reset_period": e.UsageResetPeriod,
					}).
					Mark(ierr.ErrValidation)
			}
		}
	case types.FeatureTypeStatic:
		if e.StaticValue == "" {
			return ierr.NewError("static_value is required for static features").
				WithHint("Please provide a static value for this feature").
				WithReportableDetails(map[string]interface{}{
					"feature_type": e.FeatureType,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	if err := e.validateGrantConfig(); err != nil {
		return err
	}

	return nil
}

// validateSubscriptionScope checks a subscription entitlement grant: owned by a subscription, no
// feature, measured in money, with a quota.
func (e *Entitlement) validateSubscriptionScope() error {
	if e.EntityType != types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION {
		return ierr.NewError("a subscription entitlement grant must belong to a subscription").
			WithHint("Set entity_type to SUBSCRIPTION and entity_id to the subscription ID").
			WithReportableDetails(map[string]interface{}{"entity_type": e.EntityType}).
			Mark(ierr.ErrValidation)
	}
	if e.FeatureID != "" || e.FeatureType != "" {
		return ierr.NewError("a subscription entitlement grant has no feature").
			WithHint("Leave feature_id and feature_type empty; the grant covers every usage line on the subscription").
			WithReportableDetails(map[string]interface{}{"feature_id": e.FeatureID}).
			Mark(ierr.ErrValidation)
	}
	if !e.HasGrantConfig() || e.GrantMeasure != types.EntitlementGrantMeasureAmount {
		return ierr.NewError("a subscription entitlement grant must be measured in amount").
			WithReportableDetails(map[string]interface{}{"grant_measure": e.GrantMeasure}).
			Mark(ierr.ErrValidation)
	}
	if e.GrantQuota == nil {
		return ierr.NewError("a subscription entitlement grant requires grant_quota").
			WithHint("Unlimited subscription entitlement grants are not supported").
			Mark(ierr.ErrValidation)
	}
	return e.validateGrantConfig()
}

// validateGrantConfig enforces coherence on the grant fields: either none are
// set (legacy entitlement) or the full measure/duration/quota set is present on
// a metered feature. Meter-shape and pricing-shape checks live in the service layer.
func (e *Entitlement) validateGrantConfig() error {
	if err := e.AggregationMode.Validate(); err != nil {
		return err
	}

	if !e.HasGrantConfig() {
		if e.AggregationMode == types.EntitlementAggregationModeParallel {
			return ierr.NewError("aggregation_mode=parallel requires a grant config").
				WithHint("Parallel buckets only exist for grant-based entitlements; legacy entitlements always aggregate additively").
				Mark(ierr.ErrValidation)
		}
		return nil
	}

	if !e.IsSubscriptionScoped() && e.FeatureType != types.FeatureTypeMetered {
		return ierr.NewError("grant config requires a metered feature").
			WithReportableDetails(map[string]interface{}{"feature_type": e.FeatureType}).
			Mark(ierr.ErrValidation)
	}

	if err := e.GrantMeasure.Validate(); err != nil {
		return err
	}
	if e.GrantMeasure == "" {
		return ierr.NewError("grant_measure is required for grant-based entitlements").
			Mark(ierr.ErrValidation)
	}

	if err := e.GrantDurationUnit.Validate(); err != nil {
		return err
	}

	if err := e.GrantAllocationBehavior.Validate(); err != nil {
		return err
	}

	// month and subscription_period: no duration_value, no allocation_behavior.
	if e.GrantDurationUnit.FollowsBillingAnchor() {
		if e.GrantDurationValue != nil {
			return ierr.NewErrorf("grant_duration_value must not be set for %s grants", e.GrantDurationUnit).
				WithHintf("%s grants derive their window from the subscription's billing dates; omit grant_duration_value", e.GrantDurationUnit).
				WithReportableDetails(map[string]interface{}{
					"grant_duration_value": e.GrantDurationValue,
					"grant_duration_unit":  e.GrantDurationUnit,
				}).
				Mark(ierr.ErrValidation)
		}
		if e.GrantAllocationBehavior != "" {
			return ierr.NewErrorf("grant_allocation_behavior must not be set for %s grants", e.GrantDurationUnit).
				WithHintf("%s grants always align with the subscription's billing dates; omit grant_allocation_behavior", e.GrantDurationUnit).
				WithReportableDetails(map[string]interface{}{
					"grant_allocation_behavior": e.GrantAllocationBehavior,
					"grant_duration_unit":       e.GrantDurationUnit,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	dur, err := e.GrantDuration()
	if err != nil {
		return err
	}
	if !e.GrantDurationUnit.FollowsBillingAnchor() {
		if dur < types.EntitlementGrantMinDuration {
			return ierr.NewError("grant_duration must be at least 1 hour").
				WithReportableDetails(map[string]interface{}{
					"grant_duration_value": e.GrantDurationValue,
					"grant_duration_unit":  e.GrantDurationUnit,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	if e.GrantQuota == nil {
		if e.GrantDurationUnit != types.EntitlementGrantDurationUnitSubscriptionPeriod {
			return ierr.NewError("unlimited allowances require grant_duration_unit=subscription_period").
				WithHint("Leave grant_quota unset only for a cycle-length allowance; a recurring window needs a finite quota").
				WithReportableDetails(map[string]interface{}{
					"grant_duration_unit": e.GrantDurationUnit,
				}).
				Mark(ierr.ErrValidation)
		}
	} else if !e.GrantQuota.IsPositive() {
		return ierr.NewError("grant_quota must be positive for grant-based entitlements").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// FromEnt converts ent.Entitlement to domain Entitlement
func FromEnt(e *ent.Entitlement) *Entitlement {
	if e == nil {
		return nil
	}

	return &Entitlement{
		ID:                      e.ID,
		EntityType:              types.EntitlementEntityType(e.EntityType),
		EntityID:                e.EntityID,
		FeatureID:               lo.FromPtr(e.FeatureID),
		FeatureType:             lo.FromPtr(e.FeatureType),
		IsEnabled:               e.IsEnabled,
		UsageLimit:              e.UsageLimit,
		UsageResetPeriod:        types.EntitlementUsageResetPeriod(e.UsageResetPeriod),
		IsSoftLimit:             e.IsSoftLimit,
		StaticValue:             e.StaticValue,
		EnvironmentID:           e.EnvironmentID,
		DisplayOrder:            e.DisplayOrder,
		ConfigValue:             e.ConfigValue,
		ParentEntitlementID:     e.ParentEntitlementID,
		StartDate:               e.StartDate,
		EndDate:                 e.EndDate,
		GrantMeasure:            e.GrantMeasure,
		GrantDurationValue:      e.GrantDurationValue,
		GrantDurationUnit:       e.GrantDurationUnit,
		GrantAllocationBehavior: e.GrantAllocationBehavior,
		GrantQuota:              e.GrantQuota,
		AggregationMode:         e.AggregationMode,
		GrantScope:              e.GrantScope,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// FromEntList converts []*ent.Entitlement to []*Entitlement
func FromEntList(list []*ent.Entitlement) []*Entitlement {
	result := make([]*Entitlement, len(list))
	for i, e := range list {
		result[i] = FromEnt(e)
	}
	return result
}
