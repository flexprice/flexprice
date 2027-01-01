package dto

import (
	"github.com/flexprice/flexprice/internal/domain/planversion"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// PublishPlanVersionRequest publishes a plan's unpublished price changes to an audience.
type PublishPlanVersionRequest struct {
	Audience types.PlanVersionAudience `json:"audience" validate:"required"`
}

// Validate checks the request shape.
func (r *PublishPlanVersionRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	return r.Audience.Validate()
}

// PublishPlanVersionResponse is the version being published and the publish job applying it.
type PublishPlanVersionResponse struct {
	*planversion.PlanVersion
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
}

// PlanVersionResponse is one version of a plan, the prices it added and ended, and how many
// subscriptions are on it.
type PlanVersionResponse struct {
	*planversion.PlanVersion
	AddedPrices       []*PriceResponse `json:"added_prices"`
	EndedPrices       []*PriceResponse `json:"ended_prices"`
	SubscriptionCount int64            `json:"subscription_count"`
}

// ListPlanVersionsResponse lists a plan's versions, newest first.
type ListPlanVersionsResponse = types.ListResponse[*PlanVersionResponse] // @name ListPlanVersionsResponse

// PlanVersionStatusResponse reports the version new subscriptions are created on, the plan's latest
// published version, whether the plan has price changes not published yet, and how many
// subscriptions the latest version's publish has not reached. LatestVersion is 0 before the first
// publish.
type PlanVersionStatusResponse struct {
	Version                  int   `json:"version"`
	LatestVersion            int   `json:"latest_version"`
	HasUnpublishedChanges    bool  `json:"has_unpublished_changes"`
	SubscriptionsBehindCount int64 `json:"subscriptions_behind_count"`
}
