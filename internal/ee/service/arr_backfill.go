package service

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/domain/workflowexecution"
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
	if err := requireTenantAndEnvironment(ctx); err != nil {
		return "", false, err
	}
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	enabled, err := s.settingsService.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return "", false, err
	}
	if !enabled {
		return "", false, ierr.NewError("ARR is disabled for this environment").
			WithHint("Enable ARR before running a backfill").
			Mark(ierr.ErrValidation)
	}

	version, err := s.CalcVersion(ctx)
	if err != nil {
		return "", false, err
	}
	workflowID := fmt.Sprintf("arr-backfill-%s-v%d", envID, version)

	if !force {
		existingID, running, completed, err := s.checkExistingBackfill(ctx, envID, version)
		if err != nil {
			return existingID, false, err
		}
		if running || completed {
			return existingID, false, nil
		}
	}

	reusePolicy := enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY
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
	if err := requireTenantAndEnvironment(ctx); err != nil {
		return "", false, err
	}
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	enabled, err := s.settingsService.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return "", false, err
	}
	if !enabled || s.WorkflowExecutionRepo == nil {
		return "", false, nil
	}

	hasBackfill, backfillStart, _, latestReplayEnd, err := s.latestCompletedARRRuns(ctx, envID)
	if err != nil || !hasBackfill {
		return "", false, err
	}

	windowStart := latestReplayEnd
	if windowStart.IsZero() {
		windowStart = backfillStart
	}
	if windowStart.IsZero() || !windowEnd.After(windowStart) {
		return "", false, nil
	}

	version, err := s.CalcVersion(ctx)
	if err != nil {
		return "", false, err
	}

	end := windowEnd.UTC()
	start := windowStart.UTC()
	workflowID := fmt.Sprintf("arr-replay-%s-%s", envID, end.Format("20060102T150405Z"))

	alreadyStarted, err := s.startARRComputeWorkflow(ctx, workflowID, enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, models.ARRComputeInput{
		TenantID:       tenantID,
		EnvironmentID:  envID,
		Scope:          types.ARRComputeScopeReplay,
		ARRCalcVersion: version,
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
	configs, err := s.SettingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyARRConfig)
	if err != nil {
		return nil, err
	}

	if !globalEnabled {
		var out []types.TenantEnvironment
		for _, tc := range configs {
			if tc == nil || tc.EnvironmentID == "" {
				continue
			}
			cfg, err := utils.ToStruct[types.ARRConfig](tc.Config)
			if err != nil {
				s.Logger.Error(ctx, "failed to decode arr_config while listing enabled environments",
					"tenant_id", tc.TenantID,
					"environment_id", tc.EnvironmentID,
					"error", err,
				)
				continue
			}
			if cfg.Enabled == nil || !*cfg.Enabled {
				continue
			}
			out = append(out, types.TenantEnvironment{
				TenantID:      tc.TenantID,
				EnvironmentID: tc.EnvironmentID,
			})
		}
		return out, nil
	}

	disabled := make(map[types.TenantEnvironment]bool)
	for _, tc := range configs {
		if tc == nil || tc.EnvironmentID == "" {
			continue
		}
		cfg, err := utils.ToStruct[types.ARRConfig](tc.Config)
		if err != nil {
			s.Logger.Error(ctx, "failed to decode arr_config override while listing enabled environments",
				"tenant_id", tc.TenantID,
				"environment_id", tc.EnvironmentID,
				"error", err,
			)
			continue
		}
		if cfg.Enabled != nil && !*cfg.Enabled {
			disabled[types.TenantEnvironment{TenantID: tc.TenantID, EnvironmentID: tc.EnvironmentID}] = true
		}
	}

	tenantIDs, err := s.TenantRepo.ListIDs(ctx)
	if err != nil {
		return nil, err
	}

	var out []types.TenantEnvironment
	for _, tenantID := range tenantIDs {
		envs, err := s.listTenantARREnvironments(ctx, disabled, tenantID)
		if err != nil {
			return nil, err
		}
		out = append(out, envs...)
	}
	return out, nil
}

func (s *arrService) listTenantARREnvironments(ctx context.Context, disabled map[types.TenantEnvironment]bool, tenantID string) ([]types.TenantEnvironment, error) {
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
			target := types.TenantEnvironment{TenantID: tenantID, EnvironmentID: env.ID}
			if disabled[target] {
				continue
			}
			out = append(out, target)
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

func newARREnvWorkflowFilter(envID string, completedOnly bool) *types.WorkflowExecutionFilter {
	filter := types.NewDefaultWorkflowExecutionFilter()
	filter.WorkflowType = types.TemporalARRComputeWorkflow.String()
	filter.Entity = "environment"
	filter.EntityID = envID
	filter.Limit = lo.ToPtr(arrEnvironmentPageSize)
	if completedOnly {
		filter.WorkflowStatus = string(types.WorkflowExecutionStatusCompleted)
	}
	return filter
}

// latestCompletedARRRuns scans completed environment-scoped ARRCompute rows (newest first)
// and stops once both the latest backfill and latest replay have been seen.
func (s *arrService) latestCompletedARRRuns(ctx context.Context, envID string) (hasBackfill bool, backfillStart, backfillEnd, replayEnd time.Time, err error) {
	if s.WorkflowExecutionRepo == nil {
		return false, time.Time{}, time.Time{}, time.Time{}, nil
	}

	filter := newARREnvWorkflowFilter(envID, true)
	for offset := 0; ; offset += arrEnvironmentPageSize {
		filter.Offset = lo.ToPtr(offset)
		execs, listErr := s.WorkflowExecutionRepo.List(ctx, filter)
		if listErr != nil {
			return false, time.Time{}, time.Time{}, time.Time{}, listErr
		}
		for _, exec := range execs {
			if exec == nil || exec.WorkflowStatus != types.WorkflowExecutionStatusCompleted {
				continue
			}
			if hasARRScope(exec.Metadata, types.ARRComputeScopeReplay) {
				if replayEnd.IsZero() {
					replayEnd = parseARRTime(exec.Metadata, "window_end")
				}
				continue
			}
			if !hasARRScope(exec.Metadata, types.ARRComputeScopeEnvironment) || hasBackfill {
				continue
			}
			hasBackfill = true
			backfillStart, backfillEnd = arrBackfillTimes(exec)
		}
		if (hasBackfill && !replayEnd.IsZero()) || len(execs) < arrEnvironmentPageSize {
			break
		}
	}
	return hasBackfill, backfillStart, backfillEnd, replayEnd, nil
}

// arrBackfillTimes returns the original start and end of a completed environment backfill:
// metadata["backfill_started_at"] survives ContinueAsNew chains, and EndTime wins over StartTime.
func arrBackfillTimes(exec *workflowexecution.WorkflowExecution) (time.Time, time.Time) {
	start := exec.StartTime
	if orig := parseARRTime(exec.Metadata, "backfill_started_at"); !orig.IsZero() {
		start = orig
	}
	end := exec.StartTime
	if exec.EndTime != nil && !exec.EndTime.IsZero() {
		end = *exec.EndTime
	}
	return start, end
}

// checkExistingBackfill reports whether any environment backfill for envID is currently Running
// (regardless of version) or whether a backfill at version has already Completed.
func (s *arrService) checkExistingBackfill(ctx context.Context, envID string, version int) (workflowID string, running, completed bool, err error) {
	if s.WorkflowExecutionRepo == nil {
		return "", false, false, nil
	}

	filter := newARREnvWorkflowFilter(envID, false)
	for offset := 0; ; offset += arrEnvironmentPageSize {
		filter.Offset = lo.ToPtr(offset)
		execs, listErr := s.WorkflowExecutionRepo.List(ctx, filter)
		if listErr != nil {
			return "", false, false, listErr
		}
		for _, exec := range execs {
			if exec == nil || !hasARRScope(exec.Metadata, types.ARRComputeScopeEnvironment) {
				continue
			}
			if exec.WorkflowStatus == types.WorkflowExecutionStatusRunning {
				return exec.WorkflowID, true, false, nil
			}
			if !completed && exec.WorkflowStatus == types.WorkflowExecutionStatusCompleted {
				if execVersion, ok := utils.MapInt(exec.Metadata, "arr_calc_version"); ok && execVersion == version {
					workflowID = exec.WorkflowID
					completed = true
				}
			}
		}
		if len(execs) < arrEnvironmentPageSize {
			break
		}
	}

	return workflowID, false, completed, nil
}

func parseARRTime(meta map[string]interface{}, key string) time.Time {
	switch t := meta[key].(type) {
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
