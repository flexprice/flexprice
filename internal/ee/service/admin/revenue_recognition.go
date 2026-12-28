package admin

import (
	"context"
	stderrors "errors"

	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	tmodels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/api/serviceerror"
)

// RevenueRecognitionService rebuilds an environment's revenue recognition from history and runs recognition on demand.
type RevenueRecognitionService interface {
	// StartBackfill starts the environment's backfill; one runs at a time, and only while revenue recognition is on.
	// With no tenant it starts one for every enabled environment and returns no run ID.
	StartBackfill(ctx context.Context, req admindto.StartRevenueRecognitionBackfillRequest) (*admindto.WorkflowRun, error)
	// StartRun starts a recognition run, limited to a tenant or environment when given; one runs at a time per scope.
	StartRun(ctx context.Context, req admindto.StartRevenueRecognitionRunRequest) (*admindto.WorkflowRun, error)
}

// backfillRuns is the slice of Temporal the revenue recognition jobs need; like the DLQ replay it uses the raw client.
type backfillRuns interface {
	start(ctx context.Context, workflowID string, workflow types.TemporalWorkflowType, input any) (runID string, err error)
	describe(ctx context.Context, workflowID, runID string) (*replayRunState, error)
}

type revenueRecognitionService struct {
	service.ServiceParams
	settings service.SettingsService
	runs     backfillRuns
}

func NewRevenueRecognitionService(params service.ServiceParams, settings service.SettingsService, client temporalclient.TemporalClient) RevenueRecognitionService {
	return &revenueRecognitionService{ServiceParams: params, settings: settings, runs: &temporalBackfillRuns{temporalReplayRuns{client: client}}}
}

func (s *revenueRecognitionService) StartBackfill(ctx context.Context, req admindto.StartRevenueRecognitionBackfillRequest) (*admindto.WorkflowRun, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.TenantID == "" {
		targets, err := s.settings.ListEnabledEnvironments(ctx, types.FeatureFlagRevRec)
		if err != nil {
			return nil, err
		}
		for _, target := range targets {
			in := tmodels.RevenueRecognitionBackfillInput{TenantID: target.TenantID, EnvironmentID: target.EnvironmentID}
			envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, target.TenantID), target.EnvironmentID)
			_, err := s.startRun(envCtx, in.WorkflowID(), types.TemporalRevenueRecognitionBackfillWorkflow, in)
			if err != nil && !ierr.IsAlreadyExists(err) {
				return nil, err
			}
		}
		return &admindto.WorkflowRun{Status: admindto.ReplayStatusQueued}, nil
	}

	ctx, err := environmentContext(ctx, s.ServiceParams, req.TenantID, req.EnvironmentID)
	if err != nil {
		return nil, err
	}

	enabled, err := s.settings.IsFeatureEnabled(ctx, types.FeatureFlagRevRec)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, ierr.NewError("revenue recognition is disabled for this environment").
			WithHint("Enable revenue recognition before running a backfill").
			Mark(ierr.ErrValidation)
	}

	in := tmodels.RevenueRecognitionBackfillInput{TenantID: req.TenantID, EnvironmentID: req.EnvironmentID}
	return s.startRun(ctx, in.WorkflowID(), types.TemporalRevenueRecognitionBackfillWorkflow, in)
}

func (s *revenueRecognitionService) StartRun(ctx context.Context, req admindto.StartRevenueRecognitionRunRequest) (*admindto.WorkflowRun, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	scope := "all"
	switch {
	case req.EnvironmentID != "":
		if _, err := environmentContext(ctx, s.ServiceParams, req.TenantID, req.EnvironmentID); err != nil {
			return nil, err
		}
		scope = req.EnvironmentID
	case req.TenantID != "":
		if _, err := s.TenantRepo.GetByID(ctx, req.TenantID); err != nil {
			return nil, err
		}
		scope = req.TenantID
	}

	return s.startRun(ctx, "revenue-recognition-run-"+scope, types.TemporalRevenueRecognitionWorkflow,
		tmodels.RevenueRecognitionInput{TenantID: req.TenantID, EnvironmentID: req.EnvironmentID})
}

// startRun starts workflow under workflowID; while a run is open there, another is refused.
func (s *revenueRecognitionService) startRun(ctx context.Context, workflowID string, workflow types.TemporalWorkflowType, input any) (*admindto.WorkflowRun, error) {
	runID, err := s.runs.start(ctx, workflowID, workflow, input)
	if _, ok := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); ok {
		return nil, ierr.WithError(err).WithHint("This job is already running; wait for it to finish").
			WithReportableDetails(map[string]interface{}{"workflow_id": workflowID}).Mark(ierr.ErrAlreadyExists)
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHintf("Could not start %s", workflow).Mark(ierr.ErrInternal)
	}

	s.Logger.Info(ctx, "revenue recognition job started", "workflow", workflow, "workflow_id", workflowID, "run_id", runID)
	return &admindto.WorkflowRun{WorkflowID: workflowID, RunID: runID, Status: admindto.ReplayStatusQueued}, nil
}

// environmentContext is ctx scoped to the environment, once the tenant exists and owns it.
func environmentContext(ctx context.Context, s service.ServiceParams, tenantID, environmentID string) (context.Context, error) {
	if _, err := s.TenantRepo.GetByID(ctx, tenantID); err != nil {
		return nil, err
	}

	ctx = types.SetTenantID(ctx, tenantID)
	env, err := s.EnvironmentRepo.Get(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	if env.TenantID != tenantID {
		return nil, ierr.NewError("environment not found").
			WithHint("The environment does not belong to this tenant").
			Mark(ierr.ErrNotFound)
	}

	return types.SetEnvironmentID(ctx, environmentID), nil
}

type temporalBackfillRuns struct{ temporalReplayRuns }

func (r *temporalBackfillRuns) start(ctx context.Context, workflowID string, workflow types.TemporalWorkflowType, input any) (string, error) {
	run, err := r.client.StartWorkflow(ctx, tmodels.StartWorkflowOptions{
		ID:                                       workflowID,
		TaskQueue:                                workflow.TaskQueueName(),
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, workflow.String(), input)
	if err != nil {
		return "", err
	}

	return run.GetRunID(), nil
}
