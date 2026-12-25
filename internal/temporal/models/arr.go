package models

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// ARRReplayBulkTarget identifies a plan or addon whose subscriptions need recomputation during replay.
type ARRReplayBulkTarget struct {
	Scope   types.ARRComputeScope `json:"scope"`
	ScopeID string                `json:"scope_id"`
}

// ARRComputeInput is the input to the ARRCompute Temporal workflow.
type ARRComputeInput struct {
	TenantID          string                `json:"tenant_id"`
	EnvironmentID     string                `json:"environment_id"`
	Scope             types.ARRComputeScope `json:"scope"`
	ScopeID           string                `json:"scope_id,omitempty"`
	ARRCalcVersion    int                   `json:"arr_calc_version"`
	BackfillStartedAt *time.Time            `json:"backfill_started_at,omitempty"`
	WindowStart       *time.Time            `json:"window_start,omitempty"`
	WindowEnd         *time.Time            `json:"window_end,omitempty"`
	Cursor            string                `json:"cursor,omitempty"`
	ReplayEventsDone  bool                  `json:"replay_events_done,omitempty"`
	ReplayBulkTargets []ARRReplayBulkTarget `json:"replay_bulk_targets,omitempty"`
	ProcessedCount    int                   `json:"processed_count,omitempty"`
	FailedCount       int                   `json:"failed_count,omitempty"`
	FailedIDs         []string              `json:"failed_ids,omitempty"`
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
			WithHint("Scope ID is required for customer, plan, addon, price, and product scopes").
			Mark(ierr.ErrValidation)
	}
	if i.Scope == types.ARRComputeScopeReplay {
		if i.WindowStart == nil || i.WindowStart.IsZero() {
			return ierr.NewError("window_start is required for replay scope").
				WithHint("Window start timestamp is required for ARR replay").
				Mark(ierr.ErrValidation)
		}
		if i.WindowEnd == nil || i.WindowEnd.IsZero() {
			return ierr.NewError("window_end is required for replay scope").
				WithHint("Window end timestamp is required for ARR replay").
				Mark(ierr.ErrValidation)
		}
		if !i.WindowEnd.After(*i.WindowStart) {
			return ierr.NewError("window_end must be after window_start").
				WithHint("Window end must be strictly after window start for ARR replay").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// ARRComputeResult is returned when ARRCompute finishes all pages.
type ARRComputeResult struct {
	ProcessedCount int      `json:"processed_count"`
	FailedCount    int      `json:"failed_count,omitempty"`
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

// ResolveARRReplayTargetsInput is the input to the ResolveARRReplayTargets activity.
type ResolveARRReplayTargetsInput struct {
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id"`
	WindowStart   time.Time `json:"window_start"`
	WindowEnd     time.Time `json:"window_end"`
	AfterID       string    `json:"after_id,omitempty"`
	Limit         int       `json:"limit"`
}

// ResolveARRReplayTargetsResult holds one page of resolved direct subscriptions and bulk plan/addon targets.
type ResolveARRReplayTargetsResult struct {
	SubscriptionIDs []string              `json:"subscription_ids,omitempty"`
	BulkTargets     []ARRReplayBulkTarget `json:"bulk_targets,omitempty"`
	NextCursor      string                `json:"next_cursor,omitempty"`
	HasMore         bool                  `json:"has_more"`
}
