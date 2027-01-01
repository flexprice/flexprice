package dto

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

type CreatePlanRequest struct {
	Name         string         `json:"name" validate:"required"`
	LookupKey    string         `json:"lookup_key"`
	Description  string         `json:"description"`
	DisplayOrder *int           `json:"display_order,omitempty"`
	Metadata     types.Metadata `json:"metadata,omitempty"`
}

type GetPricesByPlanRequest struct {
	PlanID         string                `json:"plan_id" validate:"required"`
	AllowExpired   bool                  `json:"allow_expired,omitempty"`
	BillingPeriods []types.BillingPeriod `json:"billing_periods,omitempty"`
}

func (r *GetPricesByPlanRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *CreatePlanRequest) Validate() error {
	err := validator.ValidateRequest(r)
	if err != nil {
		return err
	}

	return nil
}

func (r *CreatePlanRequest) ToPlan(ctx context.Context) *plan.Plan {
	plan := &plan.Plan{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		LookupKey:     r.LookupKey,
		Name:          r.Name,
		Description:   r.Description,
		EnvironmentID: types.GetEnvironmentID(ctx),
		Metadata:      r.Metadata,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	if r.DisplayOrder != nil {
		plan.DisplayOrder = r.DisplayOrder
	}

	return plan
}

type CreatePlanResponse struct {
	*plan.Plan
}

type PlanResponse struct {
	*plan.Plan
	// TODO: Add inline addons
	Prices       []*PriceResponse       `json:"prices,omitempty"`
	Entitlements []*EntitlementResponse `json:"entitlements,omitempty"`
	CreditGrants []*CreditGrantResponse `json:"credit_grants,omitempty"`
	// PriceSyncStatus reports how many subscriptions are still behind this
	// plan's current price sequence. Only populated on the list/search
	// endpoint (GetPlans) when `expand=price_sync_status` is requested,
	// since computing it is extra per-plan work most callers don't need.
	PriceSyncStatus *PlanPriceSyncStatusResponse `json:"price_sync_status,omitempty"`
	// VersionStatus reports the plan's version, its latest published version, whether it has
	// unpublished price changes, and how many subscriptions the latest version's publish has not
	// reached yet. Populated by GetPlans when `expand=version_status` is requested.
	VersionStatus *PlanVersionStatusResponse `json:"version_status,omitempty"`
}

type UpdatePlanRequest struct {
	Name         *string        `json:"name,omitempty"`
	LookupKey    *string        `json:"lookup_key,omitempty"`
	Description  *string        `json:"description,omitempty"`
	DisplayOrder *int           `json:"display_order,omitempty"`
	Metadata     types.Metadata `json:"metadata,omitempty"`
}

// ListPlansResponse represents the response for listing plans with prices, entitlements, and credit grants
type ListPlansResponse = types.ListResponse[*PlanResponse] // @name ListPlansResponse

type SyncPlanPricesResponse struct {
	PlanID  string                `json:"plan_id"`
	Message string                `json:"message"`
	Summary SyncPlanPricesSummary `json:"summary"`
}

type SyncPlanPricesSummary struct {
	LineItemsFoundForCreation int `json:"line_items_found_for_creation"`
	LineItemsCreated          int `json:"line_items_created"`
	LineItemsTerminated       int `json:"line_items_terminated"`
}

// PlanPriceSyncStatusResponse reports how many of a plan's subscriptions are
// still behind the plan's current price sequence (i.e. not yet reconciled by
// a sync run). UnsyncedSubscriptionCount == 0 means every eligible
// subscription is caught up and a sync run would be a no-op.
type PlanPriceSyncStatusResponse struct {
	CurrentSequence           int64 `json:"current_sequence"`
	UnsyncedSubscriptionCount int64 `json:"unsynced_subscription_count"`
	Synced                    bool  `json:"synced"`
}

// ClonePlanRequest represents the request to clone a plan
type ClonePlanRequest struct {
	// Name is required and must be different from the source plan's name
	Name string `json:"name"`
	// LookupKey is required and must be unique across published plans
	LookupKey string `json:"lookup_key"`
	// Description overrides the source plan's description when provided
	Description *string `json:"description,omitempty"`
	// DisplayOrder overrides the source plan's display order when provided
	DisplayOrder *int `json:"display_order,omitempty"`
	// Metadata overrides the source plan's metadata when provided
	Metadata types.Metadata `json:"metadata,omitempty"`
}

func (r *ClonePlanRequest) Validate() error {
	if r.Name == "" {
		return errors.NewError("name is required for cloned plan").
			WithHint("Please provide a unique name for the cloned plan").
			Mark(errors.ErrValidation)
	}
	if r.LookupKey == "" {
		return errors.NewError("lookup_key is required for cloned plan").
			WithHint("Please provide a unique lookup_key for the cloned plan").
			Mark(errors.ErrValidation)
	}
	return nil
}
