package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivitySuggestReply        = "SuggestReply"
	ActivityRecordReplyFallback = "RecordReplyFallback"
)

// ReplyTriageWorkflow has Ferry read one customer reply. When every attempt fails, the reply gets a rules suggestion
// (unsure, confidence 0), so it still reaches a person.
func ReplyTriageWorkflow(ctx workflow.Context, input models.ReplyTriageWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	suggestCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumAttempts:    4,
		},
	})
	err := workflow.ExecuteActivity(suggestCtx, ActivitySuggestReply, input).Get(suggestCtx, nil)
	if err == nil {
		return nil
	}
	workflow.GetLogger(ctx).Error("reply triage failed; recording the fallback suggestion", "email_log_id", input.EmailLogID, "error", err)

	fallbackCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    10,
		},
	})
	return workflow.ExecuteActivity(fallbackCtx, ActivityRecordReplyFallback, input).Get(fallbackCtx, nil)
}
