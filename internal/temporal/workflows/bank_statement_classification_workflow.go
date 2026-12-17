package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityClassifyBankStatement             = "ClassifyBankStatement"
	ActivityMarkBankStatementSuggestionFailed = "MarkBankStatementSuggestionFailed"

	// bankStatementClassificationBudget bounds the suggestions for one file, every retry included. A slow or
	// unavailable AI provider then leaves the lines to a person instead of keeping the import busy.
	bankStatementClassificationBudget = 5 * time.Minute
)

// BankStatementClassificationWorkflow suggests a customer and a split for the new lines of an imported statement.
// When the suggestions fail or outlast their budget, the lines still unclassified are marked suggestion_failed, so
// they wait in Needs review for a person and the import reads as done.
func BankStatementClassificationWorkflow(ctx workflow.Context, input models.BankStatementClassificationWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	classifyCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: bankStatementClassificationBudget,
		HeartbeatTimeout:       time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Minute,
			MaximumAttempts:    3,
		},
	})
	err := workflow.ExecuteActivity(classifyCtx, ActivityClassifyBankStatement, input).Get(classifyCtx, nil)
	if err == nil {
		return nil
	}
	workflow.GetLogger(ctx).Warn("bank statement suggestions failed; marking the remaining lines suggestion_failed",
		"file_sha256", input.FileSHA256, "error", err)

	failedCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    5,
		},
	})
	return workflow.ExecuteActivity(failedCtx, ActivityMarkBankStatementSuggestionFailed, input).Get(failedCtx, nil)
}
