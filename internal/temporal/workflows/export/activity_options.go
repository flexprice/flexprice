package export

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/activities/export"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

func lightweightOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 2},
	}
}

func terminalOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    1 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    5,
		},
	}
}

func snapshotOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts:    5,
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2,
		},
	}
}

func deliveryOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	}
}

func emailOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: export.EmailSendAttempts},
	}
}

// maxActivityTime is the worst case of an activity including retries.
func maxActivityTime(opts workflow.ActivityOptions) time.Duration {
	policy := opts.RetryPolicy
	total := opts.StartToCloseTimeout * time.Duration(policy.MaximumAttempts)

	initial := policy.InitialInterval
	if initial == 0 {
		initial = time.Second
	}
	coefficient := policy.BackoffCoefficient
	if coefficient == 0 {
		coefficient = 2
	}
	ceiling := policy.MaximumInterval
	if ceiling == 0 {
		ceiling = 100 * initial
	}

	interval := initial
	for retry := int32(1); retry < policy.MaximumAttempts; retry++ {
		total += min(interval, ceiling)
		interval = time.Duration(float64(interval) * coefficient)
	}
	return total
}

// terminalBudget is the worst-case time after the export activity.
func terminalBudget() time.Duration {
	return maxActivityTime(snapshotOptions()) +
		maxActivityTime(terminalOptions()) +
		maxActivityTime(emailOptions()) +
		maxActivityTime(deliveryOptions())
}

// preExportBudget covers details, task creation and status.
func preExportBudget() time.Duration {
	return 3 * maxActivityTime(lightweightOptions())
}

// maxMultiDestinationTimeout leaves room for lag and the terminal steps.
func maxMultiDestinationTimeout() time.Duration {
	return types.ExportWorkflowTimeout - IngestionLag - preExportBudget() - terminalBudget()
}
