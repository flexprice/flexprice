package cron

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// ARRReplayActivities triggers daily replay runs for ARR-enabled environments.
type ARRReplayActivities struct {
	arrService service.ARRService
	logger     *logger.Logger
}

// NewARRReplayActivities constructs ARRReplayActivities.
func NewARRReplayActivities(arrService service.ARRService, logger *logger.Logger) *ARRReplayActivities {
	return &ARRReplayActivities{
		arrService: arrService,
		logger:     logger,
	}
}

// TriggerARRReplayActivity discovers ARR-enabled environments and starts a replay-scoped ARRCompute
// for each one, logging per-environment errors without aborting remaining environments.
func (a *ARRReplayActivities) TriggerARRReplayActivity(ctx context.Context, windowEnd time.Time) error {
	targets, err := a.arrService.ListEnabledEnvironments(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, target := range targets {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, target.TenantID), target.EnvironmentID)
		if _, _, err := a.arrService.StartReplay(envCtx, windowEnd); err != nil {
			a.logger.Error(envCtx, "failed to start ARR replay for environment", "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
