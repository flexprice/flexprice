package admin

import (
	"context"
	stderrors "errors"

	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/api/serviceerror"
)

const (
	arrBackfillStatusStarted = "started"
	arrBackfillStatusSkipped = "skipped"
	arrBackfillAllWorkflowID = "arr-backfill-all"
)

// ARRService exposes operator ARR backfill triggers and generic Temporal workflow inspection.
type ARRService interface {
	StartBackfill(ctx context.Context, req admindto.StartARRBackfillRequest) (*admindto.StartARRBackfillResponse, error)
	GetWorkflowStatus(ctx context.Context, workflowID, runID string) (*admindto.WorkflowRun, error)
}

type arrService struct {
	service.ServiceParams
	arr  service.ARRService
	runs backfillRuns
}

// NewARRService constructs the admin ARR service.
func NewARRService(
	params service.ServiceParams,
	arr service.ARRService,
	client temporalclient.TemporalClient,
) ARRService {
	return &arrService{
		ServiceParams: params,
		arr:           arr,
		runs:          &temporalBackfillRuns{temporalReplayRuns{client: client}},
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
		recordARRBackfillResult(resp, req.TenantID, req.EnvironmentID, wfID, started)
		return resp, nil
	}

	_, err := s.runs.start(ctx, arrBackfillAllWorkflowID, types.TemporalARRBackfillWorkflow, nil)
	if _, ok := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); err != nil && !ok {
		return nil, ierr.WithError(err).WithHint("Could not start the ARR backfill for all environments").Mark(ierr.ErrInternal)
	}
	return &admindto.StartARRBackfillResponse{WorkflowID: arrBackfillAllWorkflowID}, nil
}

func recordARRBackfillResult(resp *admindto.StartARRBackfillResponse, tenantID, envID, wfID string, started bool) {
	status := arrBackfillStatusSkipped
	if started {
		status = arrBackfillStatusStarted
		resp.Started++
	} else {
		resp.Skipped++
	}
	resp.Items = append(resp.Items, admindto.ARRBackfillEnvironmentResult{
		TenantID:      tenantID,
		EnvironmentID: envID,
		WorkflowID:    wfID,
		Status:        status,
	})
}

// GetWorkflowStatus reports a background admin job's run; an empty runID reads the latest run.
func (s *arrService) GetWorkflowStatus(ctx context.Context, workflowID, runID string) (*admindto.WorkflowRun, error) {
	state, err := s.runs.describe(ctx, workflowID, runID)
	if _, ok := stderrors.AsType[*serviceerror.NotFound](err); ok {
		return nil, ierr.WithError(err).WithHint("No run found with this workflow ID").Mark(ierr.ErrNotFound)
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not read the workflow").Mark(ierr.ErrInternal)
	}

	return &admindto.WorkflowRun{
		WorkflowID: workflowID, RunID: state.runID, Status: runStatus(state),
		Attempt: state.attempt, LastError: state.lastFailure, StartedAt: state.startedAt, ClosedAt: state.closedAt,
	}, nil
}
