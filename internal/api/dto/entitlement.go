package dto

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/entitlement"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/shopspring/decimal"
)

// CreateEntitlementRequest represents the request to create a new entitlement
type CreateEntitlementRequest struct {
	PlanID string `json:"plan_id,omitempty"`
	// Required, except on a subscription entitlement grant (entity_type SUBSCRIPTION with grant config), which has no feature.
	FeatureID   string            `json:"feature_id"`
	FeatureType types.FeatureType `json:"feature_type"`
	IsEnabled   bool              `json:"is_enabled"`
	// Deprecated: use grant_quota; a metered usage_limit is converted to a grant on create.
	UsageLimit          *int64                            `json:"usage_limit"`
	UsageResetPeriod    types.EntitlementUsageResetPeriod `json:"usage_reset_period"`
	IsSoftLimit         bool                              `json:"is_soft_limit"`
	StaticValue         string                            `json:"static_value"`
	EntityType          types.EntitlementEntityType       `json:"entity_type"`
	EntityID            string                            `json:"entity_id"`
	ParentEntitlementID *string                           `json:"parent_entitlement_id,omitempty"`
	StartDate           *time.Time                        `json:"start_date,omitempty"`
	EndDate             *time.Time                        `json:"end_date,omitempty"`
	ConfigValue         map[string]interface{}            `json:"config_value,omitempty"`

	// Grant config — optional. All-or-nothing; see entitlement.validateGrantConfig.
	GrantMeasure       types.EntitlementGrantMeasure `json:"grant_measure,omitempty"`
	GrantDurationValue *int                          `json:"grant_duration_value,omitempty"`
	// GrantDurationUnit is how often the quota resets. month resets on the subscription's monthly billing
	// dates whatever its billing period; subscription_period resets once per billing period. Both take no
	// grant_duration_value and no grant_allocation_behavior.
	GrantDurationUnit       types.EntitlementGrantDurationUnit       `json:"grant_duration_unit,omitempty"`
	GrantAllocationBehavior types.EntitlementGrantAllocationBehavior `json:"grant_allocation_behavior,omitempty"`
	GrantQuota              *decimal.Decimal                         `json:"grant_quota,omitempty" swaggertype:"string"`
	AggregationMode         types.EntitlementAggregationMode         `json:"aggregation_mode,omitempty"`
	GrantUnlimited          bool                                     `json:"grant_unlimited,omitempty"`
}

// IsSubscriptionEntitlementGrant reports a subscription entitlement grant: a grant config on a subscription with no feature.
func (r *CreateEntitlementRequest) IsSubscriptionEntitlementGrant() bool {
	return r.EntityType == types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION && r.EntityID != "" && r.FeatureID == "" && r.hasGrantConfig()
}

func (r *CreateEntitlementRequest) hasGrantConfig() bool {
	return r.GrantQuota != nil || r.GrantDurationValue != nil || r.GrantMeasure != "" || r.GrantDurationUnit != ""
}

func (r *CreateEntitlementRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	hasGrantConfig := r.hasGrantConfig()
	if hasGrantConfig && r.GrantQuota == nil && !r.GrantUnlimited {
		return ierr.NewError("grant_quota is required unless the allowance is unlimited").
			WithHint("Set grant_quota, or send grant_unlimited: true for an allowance with no ceiling").
			Mark(ierr.ErrValidation)
	}
	if r.GrantUnlimited && r.GrantQuota != nil {
		return ierr.NewError("grant_quota cannot be set on an unlimited allowance").
			WithHint("Remove grant_quota, or drop grant_unlimited").
			Mark(ierr.ErrValidation)
	}

	if r.IsSubscriptionEntitlementGrant() {
		return nil
	}

	if r.FeatureID == "" {
		return ierr.NewError("feature_id is required").
			WithHint("Feature ID is required").
			Mark(ierr.ErrValidation)
	}

	if err := r.FeatureType.Validate(); err != nil {
		return err
	}

	// Validate based on feature type
	switch r.FeatureType {
	case types.FeatureTypeMetered:
		if r.UsageResetPeriod != "" {
			if err := r.UsageResetPeriod.Validate(); err != nil {
				return err
			}
		}
	case types.FeatureTypeStatic:
		if r.StaticValue == "" {
			return ierr.NewError("static_value is required for static features").
				WithHint("Static value is required for static features").
				Mark(ierr.ErrValidation)
		}
	case types.FeatureTypeConfig:
		if err := validateConfigValue(r.ConfigValue); err != nil {
			return err
		}
	}

	if r.FeatureType != types.FeatureTypeConfig && len(r.ConfigValue) > 0 {
		return ierr.NewError("config_value is only supported for config features").
			WithHint("Remove config_value or change the feature type to config").
			Mark(ierr.ErrValidation)
	}

	// either you pass planId or entityType and entityId
	if r.PlanID == "" && (r.EntityType == "" || r.EntityID == "") {
		return ierr.NewError("either plan_id or entity_type and entity_id is required").
			WithHint("Please provide plan_id or entity_type and entity_id").
			WithReportableDetails(map[string]interface{}{
				"plan_id":     r.PlanID,
				"entity_type": r.EntityType,
				"entity_id":   r.EntityID,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

func (r *CreateEntitlementRequest) ToEntitlement(ctx context.Context) *entitlement.Entitlement {
	// Static, metered, and config features are enabled by default
	if r.FeatureType == types.FeatureTypeStatic || r.FeatureType == types.FeatureTypeMetered || r.FeatureType == types.FeatureTypeConfig {
		r.IsEnabled = true
	}
	var grantScope types.EntitlementGrantScopeEntityType
	if r.IsSubscriptionEntitlementGrant() {
		r.IsEnabled = true
		grantScope = types.EntitlementGrantScopeSubscription
	}

	// TODO: This is a temporary fix to maintain backward compatibility
	// We need to remove this once we have a proper entitlement entity type
	if r.PlanID != "" {
		r.EntityType = types.ENTITLEMENT_ENTITY_TYPE_PLAN
		r.EntityID = r.PlanID
	}

	ent := &entitlement.Entitlement{
		ID:                      types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITLEMENT),
		EntityType:              r.EntityType,
		EntityID:                r.EntityID,
		FeatureID:               r.FeatureID,
		FeatureType:             r.FeatureType,
		IsEnabled:               r.IsEnabled,
		UsageLimit:              r.UsageLimit,
		UsageResetPeriod:        r.UsageResetPeriod,
		IsSoftLimit:             r.IsSoftLimit,
		StaticValue:             r.StaticValue,
		ConfigValue:             r.ConfigValue,
		ParentEntitlementID:     r.ParentEntitlementID,
		StartDate:               r.StartDate,
		EndDate:                 r.EndDate,
		GrantMeasure:            r.GrantMeasure,
		GrantDurationValue:      r.GrantDurationValue,
		GrantDurationUnit:       r.GrantDurationUnit,
		GrantAllocationBehavior: r.GrantAllocationBehavior,
		GrantQuota:              r.GrantQuota,
		AggregationMode:         r.AggregationMode,
		GrantScope:              grantScope,
		EnvironmentID:           types.GetEnvironmentID(ctx),
		BaseModel:               types.GetDefaultBaseModel(ctx),
	}
	return ent
}

// UpdateEntitlementRequest represents the request to update an existing entitlement
type UpdateEntitlementRequest struct {
	IsEnabled *bool `json:"is_enabled"`
	// Deprecated: use grant_quota.
	UsageLimit       *int64                            `json:"usage_limit"`
	UsageResetPeriod types.EntitlementUsageResetPeriod `json:"usage_reset_period"`
	IsSoftLimit      *bool                             `json:"is_soft_limit"`
	StaticValue      string                            `json:"static_value"`
	ConfigValue      map[string]interface{}            `json:"config_value,omitempty"`

	// Deprecated: use grant_unlimited to remove a ceiling. This flag only remains
	// for the "back to a legacy usage_limit" case, which metered entitlements are
	// moving off entirely.
	ClearGrantConfig   *bool                          `json:"clear_grant_config,omitempty" swaggerignore:"true"`
	GrantMeasure       *types.EntitlementGrantMeasure `json:"grant_measure,omitempty"`
	GrantDurationValue *int                           `json:"grant_duration_value,omitempty"`
	// GrantDurationUnit is how often the quota resets. month resets on the subscription's monthly billing
	// dates whatever its billing period; subscription_period resets once per billing period. Both take no
	// grant_duration_value and no grant_allocation_behavior.
	GrantDurationUnit       *types.EntitlementGrantDurationUnit       `json:"grant_duration_unit,omitempty"`
	GrantAllocationBehavior *types.EntitlementGrantAllocationBehavior `json:"grant_allocation_behavior,omitempty"`
	GrantQuota              *decimal.Decimal                          `json:"grant_quota,omitempty" swaggertype:"string"`
	AggregationMode         *types.EntitlementAggregationMode         `json:"aggregation_mode,omitempty"`
	GrantUnlimited          *bool                                     `json:"grant_unlimited,omitempty"`
}

// OnlySetsGrantQuota reports whether grant_quota is the only field the request sets; a field added
// later counts as set too.
func (r *UpdateEntitlementRequest) OnlySetsGrantQuota() bool {
	return reflect.DeepEqual(*r, UpdateEntitlementRequest{GrantQuota: r.GrantQuota})
}

// Validate validates the update entitlement request
func (r *UpdateEntitlementRequest) Validate() error {
	return validateConfigValue(r.ConfigValue)
}

// validateConfigValue checks that all keys in a config_value map are non-empty, non-whitespace strings.
func validateConfigValue(configValue map[string]interface{}) error {
	for k := range configValue {
		if strings.TrimSpace(k) == "" {
			return ierr.NewError("config_value keys must not be empty or whitespace").
				WithHint("All keys in config_value must be non-empty, non-whitespace strings").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// EntitlementResponse represents the response for an entitlement
type EntitlementResponse struct {
	*entitlement.Entitlement
	Feature *FeatureResponse `json:"feature,omitempty"`
	Plan    *PlanResponse    `json:"plan,omitempty"`
	Addon   *AddonResponse   `json:"addon,omitempty"`

	// TODO: Remove this once we have a proper entitlement entity type
	PlanID string `json:"plan_id,omitempty"`
}

// ListEntitlementsResponse represents a paginated list of entitlements
type ListEntitlementsResponse = types.ListResponse[*EntitlementResponse] // @name ListEntitlementsResponse

func ToEntitlements(resp *ListEntitlementsResponse) []*entitlement.Entitlement {
	if resp == nil {
		return nil
	}

	entitlements := make([]*entitlement.Entitlement, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item == nil || item.Entitlement == nil {
			continue
		}
		entitlements = append(entitlements, item.Entitlement)
	}
	return entitlements
}

// CreateBulkEntitlementRequest represents the request to create multiple entitlements in bulk
type CreateBulkEntitlementRequest struct {
	Items []CreateEntitlementRequest `json:"items" validate:"required,min=1,max=100"`
}

// CreateBulkEntitlementResponse represents the response for bulk entitlement creation
type CreateBulkEntitlementResponse struct {
	Items []*EntitlementResponse `json:"items"`
}

// Validate validates the bulk entitlement creation request
func (r *CreateBulkEntitlementRequest) Validate() error {
	if len(r.Items) == 0 {
		return ierr.NewError("at least one entitlement is required").
			WithHint("Please provide at least one entitlement to create").
			Mark(ierr.ErrValidation)
	}

	if len(r.Items) > 100 {
		return ierr.NewError("too many entitlements in bulk request").
			WithHint("Maximum 100 entitlements allowed per bulk request").
			Mark(ierr.ErrValidation)
	}

	// Validate each individual entitlement
	for i, entitlement := range r.Items {
		if err := entitlement.Validate(); err != nil {
			return ierr.WithError(err).
				WithHint(fmt.Sprintf("Entitlement at index %d is invalid", i)).
				WithReportableDetails(map[string]interface{}{
					"index": i,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// EntitlementToResponse converts an entitlement to a response
func EntitlementToResponse(e *entitlement.Entitlement) *EntitlementResponse {
	if e == nil {
		return nil
	}

	resp := &EntitlementResponse{
		Entitlement: e,
	}

	// TODO: !REMOVE after migration
	// Only set PlanID when entity_type is PLAN
	if e.EntityType == types.ENTITLEMENT_ENTITY_TYPE_PLAN {
		resp.PlanID = e.EntityID
	}

	return resp
}

// EntitlementsToResponse converts a slice of entitlements to responses
func EntitlementsToResponse(entitlements []*entitlement.Entitlement) []*EntitlementResponse {
	responses := make([]*EntitlementResponse, len(entitlements))
	for i, e := range entitlements {
		responses[i] = EntitlementToResponse(e)

		// TODO: !REMOVE after migration
		if responses[i].EntityType == types.ENTITLEMENT_ENTITY_TYPE_PLAN {
			responses[i].PlanID = responses[i].EntityID
		}
	}
	return responses
}

type ReissueEntitlementGrantsRequest struct {
	SubscriptionID string
	FeatureID      string
	Delta          decimal.Decimal
	Unlimited      bool
	At             time.Time
	Source         string
}
