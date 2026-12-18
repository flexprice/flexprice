package admin

import (
	"context"
	stderrors "errors"
	"strings"

	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/queries"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"go.temporal.io/api/serviceerror"
)

const (
	arrBackfillStatusStarted = "started"
	arrBackfillStatusSkipped = "skipped"
	arrBackfillStatusError   = "error"
)

// ARRService exposes operator ARR backfill triggers and generic Temporal workflow inspection.
type ARRService interface {
	StartBackfill(ctx context.Context, req admindto.StartARRBackfillRequest) (*admindto.StartARRBackfillResponse, error)
	GetWorkflowStatus(ctx context.Context, workflowID, runID string) (*admindto.WorkflowStatusResponse, error)
}

type arrService struct {
	service.ServiceParams
	arr     service.ARRService
	querier *queries.WorkflowQuerier
}

// NewARRService constructs the admin ARR service.
func NewARRService(
	params service.ServiceParams,
	arr service.ARRService,
	querier *queries.WorkflowQuerier,
) ARRService {
	return &arrService{
		ServiceParams: params,
		arr:           arr,
		querier:       querier,
	}
}

func (s *arrService) StartBackfill(ctx context.Context, req admindto.StartARRBackfillRequest) (*admindto.StartARRBackfillResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if req.TenantID != "" {
		envCtx, err := environmentContext(ctx, s.ServiceParams, req.TenantID, req.EnvironmentID)
		if err != nil {
			return nil, err
		}

		wfID, started, err := s.arr.StartBackfill(envCtx, req.Force)
		if err != nil {
			return nil, err
		}

		resp := &admindto.StartARRBackfillResponse{Items: make([]admindto.ARRBackfillEnvironmentResult, 0, 1)}
		status := arrBackfillStatusSkipped
		if started {
			status = arrBackfillStatusStarted
			resp.Started = 1
		} else {
			resp.Skipped = 1
		}
		resp.Items = append(resp.Items, admindto.ARRBackfillEnvironmentResult{
			TenantID:      req.TenantID,
			EnvironmentID: req.EnvironmentID,
			WorkflowID:    wfID,
			Status:        status,
		})
		return resp, nil
	}

	targets, err := s.listARREnabledEnvironments(ctx)
	if err != nil {
		return nil, err
	}

	resp := &admindto.StartARRBackfillResponse{Items: make([]admindto.ARRBackfillEnvironmentResult, 0, len(targets))}
	for _, target := range targets {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, target.TenantID), target.EnvironmentID)
		wfID, started, berr := s.arr.StartBackfill(envCtx, false)
		if berr != nil {
			resp.Failed++
			resp.Items = append(resp.Items, admindto.ARRBackfillEnvironmentResult{
				TenantID:      target.TenantID,
				EnvironmentID: target.EnvironmentID,
				WorkflowID:    wfID,
				Status:        arrBackfillStatusError,
				Error:         "failed to start backfill",
			})
			s.Logger.Error(envCtx, "admin ARR backfill failed for environment", "error", berr)
			continue
		}
		if started {
			resp.Started++
			resp.Items = append(resp.Items, admindto.ARRBackfillEnvironmentResult{
				TenantID:      target.TenantID,
				EnvironmentID: target.EnvironmentID,
				WorkflowID:    wfID,
				Status:        arrBackfillStatusStarted,
			})
		} else {
			resp.Skipped++
			resp.Items = append(resp.Items, admindto.ARRBackfillEnvironmentResult{
				TenantID:      target.TenantID,
				EnvironmentID: target.EnvironmentID,
				WorkflowID:    wfID,
				Status:        arrBackfillStatusSkipped,
			})
		}
	}

	return resp, nil
}

func (s *arrService) listARREnabledEnvironments(ctx context.Context) ([]types.TenantEnvironment, error) {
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

	settingsSvc := service.NewSettingsService(s.ServiceParams)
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

func (s *arrService) listTenantARREnvironments(ctx context.Context, settingsSvc service.SettingsService, tenantID string) ([]types.TenantEnvironment, error) {
	tenantCtx := types.SetTenantID(ctx, tenantID)
	var out []types.TenantEnvironment
	for offset := 0; ; offset += environmentPageSize {
		envs, err := s.EnvironmentRepo.List(tenantCtx, types.Filter{Limit: environmentPageSize, Offset: offset})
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
		if len(envs) < environmentPageSize {
			break
		}
	}
	return out, nil
}

func (s *arrService) GetWorkflowStatus(ctx context.Context, workflowID, runID string) (*admindto.WorkflowStatusResponse, error) {
	workflowID = strings.TrimSpace(workflowID)
	if workflowID == "" {
		return nil, ierr.NewError("workflow_id is required").
			WithHint("Provide a workflow ID").
			Mark(ierr.ErrValidation)
	}
	if s.querier == nil {
		return nil, ierr.NewError("temporal workflow querier not configured").
			WithHint("Temporal is not configured on this server").
			Mark(ierr.ErrInternal)
	}

	info, err := s.querier.DescribeWorkflow(ctx, workflowID, strings.TrimSpace(runID))
	if err != nil {
		if _, ok := stderrors.AsType[*serviceerror.NotFound](err); ok {
			return nil, ierr.WithError(err).
				WithHint("No workflow found with this ID").
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Could not describe workflow execution").
			Mark(ierr.ErrInternal)
	}

	return &admindto.WorkflowStatusResponse{
		WorkflowID:   info.WorkflowID,
		RunID:        info.RunID,
		WorkflowType: info.WorkflowType,
		Status:       info.Status,
		StartTime:    info.StartTime,
		CloseTime:    info.CloseTime,
		DurationMs:   info.DurationMs,
		TaskQueue:    info.TaskQueue,
		HistorySize:  info.HistorySize,
	}, nil
}
