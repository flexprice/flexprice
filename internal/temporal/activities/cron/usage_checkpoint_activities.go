package cron

import (
	"context"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// UsageCheckpointActivities lists the environments with usage rollup and checkpoints one at a time.
type UsageCheckpointActivities struct {
	checkpointService service.UsageCheckpointService
	config            *config.Configuration
	logger            *logger.Logger
}

func NewUsageCheckpointActivities(checkpointService service.UsageCheckpointService, cfg *config.Configuration, log *logger.Logger) *UsageCheckpointActivities {
	return &UsageCheckpointActivities{checkpointService: checkpointService, config: cfg, logger: log}
}

// ListUsageCheckpointEnvironmentsActivity returns every environment of the tenants with usage rollup on.
func (a *UsageCheckpointActivities) ListUsageCheckpointEnvironmentsActivity(ctx context.Context) ([]cronModels.UsageCheckpointEnvironment, error) {
	environments, err := a.checkpointService.ActiveEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]cronModels.UsageCheckpointEnvironment, 0, len(environments))
	for _, e := range environments {
		result = append(result, cronModels.UsageCheckpointEnvironment{TenantID: e.TenantID, EnvironmentID: e.EnvironmentID})
	}
	return result, nil
}

// CheckpointEnvironmentUsageActivity brings one environment's daily totals up to the cutoff of input.ScheduledTime.
func (a *UsageCheckpointActivities) CheckpointEnvironmentUsageActivity(ctx context.Context, input cronModels.UsageCheckpointEnvironmentInput) error {
	ctx = context.WithValue(ctx, types.CtxTenantID, input.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, input.EnvironmentID)
	cutoff := a.config.UsageRollup.Cutoff(input.ScheduledTime)
	result, err := a.checkpointService.UpdateCustomerCheckpointsWithOptions(ctx, cutoff, service.UsageCheckpointOptions{
		ExternalCustomerIDs: input.ExternalCustomerIDs,
		UncheckpointedLimit: input.UncheckpointedLimit,
	})
	if err != nil {
		a.logger.Error(ctx, "usage checkpoint: environment failed", "error", err,
			"tenant_id", input.TenantID, "environment_id", input.EnvironmentID)
		return err
	}
	a.logger.Info(ctx, "usage checkpoint: environment done",
		"tenant_id", input.TenantID, "environment_id", input.EnvironmentID,
		"cutoff", cutoff, "customers", result.Customers, "outcomes", result.Outcomes)
	return nil
}
