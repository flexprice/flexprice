package cron

import (
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityMarkOverdueInvoices = "MarkOverdueInvoicesActivity"
)

// InvoiceOverdueDetectorWorkflow marks invoices that went past due unpaid and publishes invoice.overdue once for
// each; Dunning runs start from that event.
func InvoiceOverdueDetectorWorkflow(ctx workflow.Context, _ cronModels.InvoiceOverdueDetectorWorkflowInput) error {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	if err := workflow.ExecuteActivity(ctx, ActivityMarkOverdueInvoices).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("InvoiceOverdueDetectorWorkflow activity failed", "error", err)
		return err
	}
	return nil
}
