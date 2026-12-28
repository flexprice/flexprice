package activities

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

type ProductActivities struct {
	productService service.ProductService
	arrService     service.ARRService
	logger         *logger.Logger
}

func NewProductActivities(productService service.ProductService, arrService service.ARRService, logger *logger.Logger) *ProductActivities {
	return &ProductActivities{productService: productService, arrService: arrService, logger: logger}
}

func (a *ProductActivities) MoveProduct(ctx context.Context, input models.ProductMoveWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}

	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)
	ctx = types.SetUserID(ctx, input.UserID)

	defer heartbeat.Start(ctx, 10*time.Second)()

	if err := a.productService.MoveProduct(ctx, input); err != nil {
		a.logger.Error(ctx, "MoveProduct activity failed",
			"error", err,
			"product_id", input.ProductID,
			"features", len(input.FeatureIDs),
			"prices", len(input.PriceIDs),
			"commitments", len(input.CommitmentIDs),
		)
		return err
	}

	// The run's ID makes a retry start the ARR recompute only once.
	if err := a.arrService.StartProductCompute(ctx, input.ProductID, activity.GetInfo(ctx).WorkflowExecution.RunID); err != nil {
		a.logger.Error(ctx, "failed to start ARR compute for product", "error", err, "product_id", input.ProductID)
		return err
	}
	return nil
}
