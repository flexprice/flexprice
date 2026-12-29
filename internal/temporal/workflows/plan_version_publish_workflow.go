// internal/temporal/workflows/plan_version_publish_workflow.go
package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	planActivities "github.com/flexprice/flexprice/internal/temporal/activities/plan"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowPlanVersionPublish = "PlanVersionPublishWorkflow"
	ActivityPublishPlanVersion = "PublishPlanVersion"
)

// PlanVersionPublishWorkflow applies the plan's latest version to the subscriptions its audience
// covers that it has not reached yet.
func PlanVersionPublishWorkflow(ctx workflow.Context, in models.PriceSyncWorkflowInput) (*dto.SyncPlanPricesResponse, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	activityInput := planActivities.SyncPlanPricesInput{
		PlanID:        in.PlanID,
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
	}

	ao := workflow.ActivityOptions{
		// The activity heartbeats, so a dead worker is noticed after HeartbeatTimeout.
		StartToCloseTimeout: time.Hour * 6,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute * 5,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)
	var out dto.SyncPlanPricesResponse
	if err := workflow.ExecuteActivity(ctx, ActivityPublishPlanVersion, activityInput).Get(ctx, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
