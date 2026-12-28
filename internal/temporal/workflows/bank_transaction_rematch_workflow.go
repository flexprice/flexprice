package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityRematchBankTransactions = "RematchBankTransactions"

	// bankTransactionRematchMaxPasses bounds follow-up passes when invoices keep changing mid-run.
	bankTransactionRematchMaxPasses = 3
	// bankTransactionRematchFollowUpDelay pauses before a catch-up pass so concurrent invoice writes finish.
	bankTransactionRematchFollowUpDelay = 2 * time.Second
)

// BankTransactionRematchWorkflow rematches an environment's pending classified bank lines against current open
// invoices. If an invoice changes while a pass runs, it runs a bounded follow-up pass.
func BankTransactionRematchWorkflow(ctx workflow.Context, input models.BankTransactionRematchWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	logger := workflow.GetLogger(ctx)
	activityCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	})

	for pass := 0; pass < bankTransactionRematchMaxPasses; pass++ {
		var moreWork bool
		if err := workflow.ExecuteActivity(activityCtx, ActivityRematchBankTransactions, input).Get(ctx, &moreWork); err != nil {
			logger.Error("Rematching bank transactions failed", "pass", pass+1, "error", err)
			return nil
		}
		if !moreWork || pass+1 >= bankTransactionRematchMaxPasses {
			return nil
		}
		if err := workflow.Sleep(ctx, bankTransactionRematchFollowUpDelay); err != nil {
			return err
		}
	}
	return nil
}
