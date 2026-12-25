package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const ActivityMoveProduct = "MoveProduct"

// ProductMoveWorkflow carries the items' new product to their prices, past invoices and revenue, then recomputes ARR.
func ProductMoveWorkflow(ctx workflow.Context, in models.ProductMoveWorkflowInput) error {
	if err := in.Validate(); err != nil {
		return err
	}

	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Hour * 6,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute * 5,
			MaximumAttempts:    3,
		},
	})
	return workflow.ExecuteActivity(ctx, ActivityMoveProduct, in).Get(ctx, nil)
}
