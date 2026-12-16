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

	bankStatementClassificationBudget = 5 * time.Minute
)

// BankStatementClassificationWorkflow suggests a customer and a split for the new lines of an imported statement.
// The lines stay pending and unclassified when it fails; a person can still confirm them.
func BankStatementClassificationWorkflow(ctx workflow.Context, input models.BankStatementClassificationWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Minute,
			MaximumAttempts:    3,
		},
	})
	return workflow.ExecuteActivity(ctx, ActivityClassifyBankStatement, input).Get(ctx, nil)
}
