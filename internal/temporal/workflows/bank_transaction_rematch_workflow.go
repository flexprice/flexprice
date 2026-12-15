package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/samber/lo"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityRematchBankTransactions = "RematchBankTransactions"

	// bankTransactionRematchGather gathers a burst of invoice changes (a billing run finalizing many invoices) into
	// one rematch.
	bankTransactionRematchGather = 2 * time.Second
	// bankTransactionRematchRunsPerHistory bounds a run's history; past it the workflow continues as new.
	bankTransactionRematchRunsPerHistory = 100
)

// BankTransactionRematchWorkflow is an environment's rematch after invoice changes: it gathers the invoices signalled
// for bankTransactionRematchGather, rematches their customers' pending bank lines in one activity, and repeats while
// more arrive. It ends once a gather brings none.
func BankTransactionRematchWorkflow(ctx workflow.Context, input models.BankTransactionRematchWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	logger := workflow.GetLogger(ctx)
	pending := append([]string{}, input.InvoiceIDs...)
	signals := workflow.GetSignalChannel(ctx, models.BankTransactionRematchSignal)
	receive := func() {
		var invoiceID string
		for signals.ReceiveAsync(&invoiceID) {
			pending = append(pending, invoiceID)
		}
	}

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
	for runs := 0; ; runs++ {
		if err := workflow.Sleep(ctx, bankTransactionRematchGather); err != nil {
			return err
		}
		receive()
		if len(pending) == 0 {
			return nil
		}

		batch := models.BankTransactionRematchWorkflowInput{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, InvoiceIDs: lo.Uniq(pending)}
		pending = nil
		// Best effort: a failed rematch is logged, and later changes still run.
		if err := workflow.ExecuteActivity(activityCtx, ActivityRematchBankTransactions, batch).Get(ctx, nil); err != nil {
			logger.Error("Rematching bank transactions failed", "invoices", len(batch.InvoiceIDs), "error", err)
		}

		if runs+1 >= bankTransactionRematchRunsPerHistory || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			receive()
			next := models.BankTransactionRematchWorkflowInput{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, InvoiceIDs: lo.Uniq(pending)}
			return workflow.NewContinueAsNewError(ctx, BankTransactionRematchWorkflow, next)
		}
	}
}
