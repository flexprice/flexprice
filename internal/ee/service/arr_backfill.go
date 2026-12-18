package service

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

const arrEnvironmentPageSize = 50

var arrTemporalService = temporalservice.GetGlobalTemporalService

// StartBackfill starts an environment-scoped ARRCompute backfill at the effective CalcVersion.
// Without force, it skips Completed/Running rows and uses REJECT_DUPLICATE (AlreadyStarted is a no-op).
// With force, it re-runs Completed environments via ALLOW_DUPLICATE and refuses Running ones.
func (s *arrService) StartBackfill(ctx context.Context, force bool) (string, bool, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	if tenantID == "" || envID == "" {
		return "", false, ierr.NewError("tenant_id and environment_id are required").
			WithHint("Tenant and environment context are required to start ARR backfill").
			Mark(ierr.ErrValidation)
	}

	enabled, err := NewSettingsService(s.ServiceParams).IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return "", false, err
	}
	if !enabled {
		return "", false, ierr.NewError("ARR is disabled for this environment").
			WithHint("Enable ARR before running a backfill").
			Mark(ierr.ErrValidation)
	}

	version := s.CalcVersion(ctx)
	workflowID := fmt.Sprintf("arr-backfill-%s-v%d", envID, version)

	if !force {
		if existingID, skip, err := s.checkExistingBackfill(ctx, envID, version); err != nil {
			return existingID, false, err
		} else if skip {
			return existingID, false, nil
		}
	}

	reusePolicy := enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	if force {
		reusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
	}

	alreadyStarted, err := s.startARRComputeWorkflow(ctx, workflowID, reusePolicy, models.ARRComputeInput{
		TenantID:       tenantID,
		EnvironmentID:  envID,
		Scope:          types.ARRComputeScopeEnvironment,
		ARRCalcVersion: version,
	})
	if err != nil {
		return "", false, err
	}
	if alreadyStarted {
		if force {
			return workflowID, false, ierr.NewError("ARR backfill is already running").
				WithHint("Wait for the active ARR backfill to finish before forcing a new run").
				WithReportableDetails(map[string]interface{}{"workflow_id": workflowID}).
				Mark(ierr.ErrAlreadyExists)
		}
		return workflowID, false, nil
	}

	return workflowID, true, nil
}

// StartReplay starts a replay-scoped ARRCompute covering [windowStart, windowEnd) for the ctx environment.
// windowStart is the latest completed replay's metadata["window_end"], falling back to the latest completed
// environment backfill's StartTime. Returns ("", false, nil) if no backfill has completed yet or if windowEnd
// is not strictly after windowStart. AlreadyStarted is treated as a no-op.
func (s *arrService) StartReplay(ctx context.Context, windowEnd time.Time) (string, bool, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	if tenantID == "" || envID == "" {
		return "", false, ierr.NewError("tenant_id and environment_id are required").
			WithHint("Tenant and environment context are required to start ARR replay").
			Mark(ierr.ErrValidation)
	}
	enabled, err := NewSettingsService(s.ServiceParams).IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return "", false, err
	}
	if !enabled || s.WorkflowExecutionRepo == nil {
		return "", false, nil
	}

	filter := types.NewDefaultWorkflowExecutionFilter()
	filter.WorkflowType = types.TemporalARRComputeWorkflow.String()
	filter.WorkflowStatus = string(types.WorkflowExecutionStatusCompleted)
	filter.Entity = "environment"
	filter.EntityID = envID
	filter.Limit = lo.ToPtr(arrEnvironmentPageSize)

	var (
		latestReplayEnd time.Time
		latestBackfill  time.Time
	)
	for offset := 0; latestReplayEnd.IsZero(); offset += arrEnvironmentPageSize {
		filter.Offset = lo.ToPtr(offset)
		execs, err := s.WorkflowExecutionRepo.List(ctx, filter)
		if err != nil {
			return "", false, err
		}
		for _, exec := range execs {
			if exec == nil || exec.WorkflowStatus != types.WorkflowExecutionStatusCompleted {
				continue
			}
			if hasARRScope(exec.Metadata, types.ARRComputeScopeReplay) {
				if end := parseARRWindowEnd(exec.Metadata); !end.IsZero() && end.After(latestReplayEnd) {
					latestReplayEnd = end
					break
				}
				continue
			}
			if hasARRScope(exec.Metadata, types.ARRComputeScopeEnvironment) && exec.StartTime.After(latestBackfill) {
				latestBackfill = exec.StartTime
			}
		}
		if len(execs) < arrEnvironmentPageSize {
			break
		}
	}

	windowStart := latestReplayEnd
	if windowStart.IsZero() {
		windowStart = latestBackfill
	}
	if windowStart.IsZero() || !windowEnd.After(windowStart) {
		return "", false, nil
	}

	end := windowEnd.UTC()
	start := windowStart.UTC()
	workflowID := fmt.Sprintf("arr-replay-%s-%s", envID, end.Format("20060102T150405Z"))

	alreadyStarted, err := s.startARRComputeWorkflow(ctx, workflowID, enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, models.ARRComputeInput{
		TenantID:       tenantID,
		EnvironmentID:  envID,
		Scope:          types.ARRComputeScopeReplay,
		ARRCalcVersion: s.CalcVersion(ctx),
		WindowStart:    &start,
		WindowEnd:      &end,
	})
	if err != nil {
		return "", false, err
	}
	return workflowID, !alreadyStarted, nil
}

// ListEnabledEnvironments returns every (tenant_id, environment_id) with the ARR feature flag enabled.
// Shared by admin backfill and the daily ARR replay cron job.
func (s *arrService) ListEnabledEnvironments(ctx context.Context) ([]types.TenantEnvironment, error) {
	globalEnabled := s.Config != nil && s.Config.FeatureConfigs.IsEnabled(types.FeatureFlagARR)
	if !globalEnabled {
		configs, err := s.SettingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyARRConfig)
		if err != nil {
			return nil, err
		}
		var out []types.TenantEnvironment
		for _, tc := range configs {
			if tc == nil || tc.EnvironmentID == "" {
				continue
			}
			cfg, err := utils.ToStruct[types.ARRConfig](tc.Config)
			if err != nil || cfg.Enabled == nil || !*cfg.Enabled {
				continue
			}
			out = append(out, types.TenantEnvironment{
				TenantID:      tc.TenantID,
				EnvironmentID: tc.EnvironmentID,
			})
		}
		return out, nil
	}

	tenantIDs, err := s.TenantRepo.ListIDs(ctx)
	if err != nil {
		return nil, err
	}

	settingsSvc := NewSettingsService(s.ServiceParams)
	var out []types.TenantEnvironment
	for _, tenantID := range tenantIDs {
		envs, err := s.listTenantARREnvironments(ctx, settingsSvc, tenantID)
		if err != nil {
			return nil, err
		}
		out = append(out, envs...)
	}
	return out, nil
}

func (s *arrService) listTenantARREnvironments(ctx context.Context, settingsSvc SettingsService, tenantID string) ([]types.TenantEnvironment, error) {
	tenantCtx := types.SetTenantID(ctx, tenantID)
	var out []types.TenantEnvironment
	for offset := 0; ; offset += arrEnvironmentPageSize {
		envs, err := s.EnvironmentRepo.List(tenantCtx, types.Filter{Limit: arrEnvironmentPageSize, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, env := range envs {
			if env == nil {
				continue
			}
			envCtx := types.SetEnvironmentID(tenantCtx, env.ID)
			enabled, err := settingsSvc.IsFeatureEnabled(envCtx, types.FeatureFlagARR)
			if err != nil {
				return nil, err
			}
			if !enabled {
				continue
			}
			out = append(out, types.TenantEnvironment{
				TenantID:      tenantID,
				EnvironmentID: env.ID,
			})
		}
		if len(envs) < arrEnvironmentPageSize {
			break
		}
	}
	return out, nil
}

func (s *arrService) startARRComputeWorkflow(
	ctx context.Context,
	workflowID string,
	reusePolicy enumspb.WorkflowIdReusePolicy,
	input models.ARRComputeInput,
) (bool, error) {
	temporalSvc := arrTemporalService()
	if temporalSvc == nil {
		return false, ierr.NewError("temporal service not initialized").
			WithHint("Temporal service must be initialized before starting ARR compute").
			Mark(ierr.ErrInternal)
	}

	opts := models.StartWorkflowOptions{
		ID:                                       workflowID,
		TaskQueue:                                types.TemporalARRComputeWorkflow.TaskQueueName(),
		WorkflowIDReusePolicy:                    reusePolicy,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}

	if _, err := temporalSvc.StartWorkflow(ctx, opts, types.TemporalARRComputeWorkflow, input); err != nil {
		_, isAlreadyStarted := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err)
		if isAlreadyStarted || ierr.IsAlreadyExists(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

func (s *arrService) checkExistingBackfill(ctx context.Context, envID string, version int) (string, bool, error) {
	if s.WorkflowExecutionRepo == nil {
		return "", false, nil
	}

	filter := types.NewNoLimitWorkflowExecutionFilter()
	filter.WorkflowType = types.TemporalARRComputeWorkflow.String()
	filter.Entity = "environment"
	filter.EntityID = envID

	execs, err := s.WorkflowExecutionRepo.ListAll(ctx, filter)
	if err != nil {
		return "", false, err
	}

	for _, exec := range execs {
		if exec == nil || !hasARRScope(exec.Metadata, types.ARRComputeScopeEnvironment) {
			continue
		}
		if execVersion, ok := utils.MapInt(exec.Metadata, "arr_calc_version"); !ok || execVersion != version {
			continue
		}
		if exec.WorkflowStatus == types.WorkflowExecutionStatusRunning || exec.WorkflowStatus == types.WorkflowExecutionStatusCompleted {
			return exec.WorkflowID, true, nil
		}
	}

	return "", false, nil
}

func parseARRWindowEnd(meta map[string]interface{}) time.Time {
	switch t := meta["window_end"].(type) {
	case time.Time:
		return t
	case *time.Time:
		if t != nil {
			return *t
		}
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, t)
		if err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func hasARRScope(meta map[string]interface{}, want types.ARRComputeScope) bool {
	v, ok := meta["scope"]
	if !ok || v == nil {
		return false
	}
	switch sc := v.(type) {
	case string:
		return sc == want.String()
	case types.ARRComputeScope:
		return sc == want
	default:
		return false
	}
}
