package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// ARRComputeInput is the input to the ARRCompute Temporal workflow.
type ARRComputeInput struct {
	TenantID       string                `json:"tenant_id"`
	EnvironmentID  string                `json:"environment_id"`
	Scope          types.ARRComputeScope `json:"scope"`
	ScopeID        string                `json:"scope_id,omitempty"`
	ARRCalcVersion int                   `json:"arr_calc_version"`
	Cursor         string                `json:"cursor,omitempty"`
	ProcessedCount int                   `json:"processed_count,omitempty"`
	FailedIDs      []string              `json:"failed_ids,omitempty"`
}

// Validate checks required fields on ARRComputeInput.
func (i *ARRComputeInput) Validate() error {
	if i.TenantID == "" {
		return ierr.NewError("tenant_id is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}
	if i.EnvironmentID == "" {
		return ierr.NewError("environment_id is required").
			WithHint("Environment ID is required").
			Mark(ierr.ErrValidation)
	}
	if err := i.Scope.Validate(); err != nil {
		return err
	}
	if i.Scope.RequiresScopeID() && i.ScopeID == "" {
		return ierr.NewError("scope_id is required").
			WithHint("Scope ID is required for customer, plan, and addon scopes").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ARRComputeResult is returned when ARRCompute finishes all pages.
type ARRComputeResult struct {
	ProcessedCount int      `json:"processed_count"`
	FailedIDs      []string `json:"failed_ids,omitempty"`
}

// ListARRSubscriptionsInput is the input to the ListARRSubscriptions activity.
type ListARRSubscriptionsInput struct {
	TenantID      string                `json:"tenant_id"`
	EnvironmentID string                `json:"environment_id"`
	Scope         types.ARRComputeScope `json:"scope"`
	ScopeID       string                `json:"scope_id,omitempty"`
	Cursor        string                `json:"cursor,omitempty"`
	Limit         int                   `json:"limit"`
}

// ListARRSubscriptionsResult holds one keyset-paginated page of subscription IDs.
type ListARRSubscriptionsResult struct {
	SubscriptionIDs []string `json:"subscription_ids"`
	NextCursor      string   `json:"next_cursor,omitempty"`
	HasMore         bool     `json:"has_more"`
}

// ComputeARRBatchInput is the input to the ComputeARRBatch activity.
type ComputeARRBatchInput struct {
	TenantID        string   `json:"tenant_id"`
	EnvironmentID   string   `json:"environment_id"`
	SubscriptionIDs []string `json:"subscription_ids"`
}

// ComputeARRBatchResult reports how many subscriptions were processed and which IDs failed.
type ComputeARRBatchResult struct {
	ProcessedCount int      `json:"processed_count"`
	FailedIDs      []string `json:"failed_ids,omitempty"`
}
