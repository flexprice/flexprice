package service

import (
	"context"
	stderrors "errors"
	"fmt"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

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

	if existingID, skip, err := s.checkExistingBackfill(ctx, envID, version, force); err != nil {
		return existingID, false, err
	} else if skip {
		return existingID, false, nil
	}

	temporalSvc := arrTemporalService()
	if temporalSvc == nil {
		return "", false, ierr.NewError("temporal service not initialized").
			WithHint("Temporal service must be initialized before starting ARR backfill").
			Mark(ierr.ErrInternal)
	}

	reusePolicy := enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	if force {
		reusePolicy = enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
	}

	opts := models.StartWorkflowOptions{
		ID:                                       workflowID,
		TaskQueue:                                types.TemporalARRComputeWorkflow.TaskQueueName(),
		WorkflowIDReusePolicy:                    reusePolicy,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}

	input := models.ARRComputeInput{
		TenantID:       tenantID,
		EnvironmentID:  envID,
		Scope:          types.ARRComputeScopeEnvironment,
		ARRCalcVersion: version,
	}

	_, err = temporalSvc.StartWorkflow(ctx, opts, types.TemporalARRComputeWorkflow, input)
	if err != nil {
		_, isAlreadyStarted := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err)
		if isAlreadyStarted || ierr.IsAlreadyExists(err) {
			if force {
				return workflowID, false, ierr.WithError(err).
					WithHint("Wait for the active ARR backfill to finish before forcing a new run").
					WithReportableDetails(map[string]interface{}{"workflow_id": workflowID}).
					Mark(ierr.ErrAlreadyExists)
			}
			return workflowID, false, nil
		}
		return "", false, err
	}

	return workflowID, true, nil
}

func (s *arrService) checkExistingBackfill(ctx context.Context, envID string, version int, force bool) (string, bool, error) {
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
		if exec == nil || !isEnvironmentScope(exec.Metadata) {
			continue
		}
		if execVersion, ok := utils.MapInt(exec.Metadata, "arr_calc_version"); !ok || execVersion != version {
			continue
		}
		if exec.WorkflowStatus == types.WorkflowExecutionStatusRunning {
			if force {
				return exec.WorkflowID, false, ierr.NewError("ARR backfill is already running").
					WithHint("Wait for the active ARR backfill to finish before forcing a new run").
					WithReportableDetails(map[string]interface{}{"workflow_id": exec.WorkflowID}).
					Mark(ierr.ErrAlreadyExists)
			}
			return exec.WorkflowID, true, nil
		}
		if !force && exec.WorkflowStatus == types.WorkflowExecutionStatusCompleted {
			return exec.WorkflowID, true, nil
		}
	}

	return "", false, nil
}

func isEnvironmentScope(meta map[string]interface{}) bool {
	v, ok := meta["scope"]
	if !ok || v == nil {
		return false
	}
	switch sc := v.(type) {
	case string:
		return sc == types.ARRComputeScopeEnvironment.String()
	case types.ARRComputeScope:
		return sc == types.ARRComputeScopeEnvironment
	default:
		return false
	}
}
