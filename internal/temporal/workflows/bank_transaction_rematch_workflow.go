package workflows

import (
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowBankTransactionRematch  = "BankTransactionRematchWorkflow"
	ActivityRematchBankTransactions = "RematchBankTransactions"

	// bankTransactionRematchGather gathers a burst of invoice changes (a billing run finalizing many invoices) into
	// one rematch.
	bankTransactionRematchGather = 2 * time.Second
	// bankTransactionRematchRunsPerHistory bounds a run's history; past it the workflow continues as new.
	bankTransactionRematchRunsPerHistory = 100
)

// BankTransactionRematchWorkflow is an environment's rematch after invoice changes: it gathers the customers signalled
// for bankTransactionRematchGather, matches their pending bank lines again in one activity, and repeats while more
// arrive. It ends once a gather brings none.
func BankTransactionRematchWorkflow(ctx workflow.Context, input models.BankTransactionRematchWorkflowInput) error {
	logger := workflow.GetLogger(ctx)
	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	pending := map[string]bool{}
	for _, id := range input.CustomerIDs {
		pending[id] = true
	}
	signals := workflow.GetSignalChannel(ctx, models.BankTransactionRematchSignal)
	receive := func() {
		var customerID string
		for signals.ReceiveAsync(&customerID) {
			pending[customerID] = true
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

		batch := models.BankTransactionRematchWorkflowInput{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, CustomerIDs: sortedKeys(pending)}
		pending = map[string]bool{}
		// Best effort, as a lost rematch is: a failed batch is logged and the next changes still run.
		if err := workflow.ExecuteActivity(activityCtx, ActivityRematchBankTransactions, batch).Get(ctx, nil); err != nil {
			logger.Error("Rematching bank transactions failed", "customers", len(batch.CustomerIDs), "error", err)
		}

		if runs+1 >= bankTransactionRematchRunsPerHistory || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			receive()
			next := models.BankTransactionRematchWorkflowInput{TenantID: input.TenantID, EnvironmentID: input.EnvironmentID, CustomerIDs: sortedKeys(pending)}
			return workflow.NewContinueAsNewError(ctx, BankTransactionRematchWorkflow, next)
		}
	}
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
