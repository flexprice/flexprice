package admin

import (
	"context"
	stderrors "errors"
	"strings"

	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/queries"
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
	GetWorkflowStatus(ctx context.Context, workflowID, runID string) (*admindto.WorkflowStatusResponse, error)
}

type arrService struct {
	service.ServiceParams
	arr     service.ARRService
	querier *queries.WorkflowQuerier
	runs    backfillRuns
}

// NewARRService constructs the admin ARR service.
func NewARRService(
	params service.ServiceParams,
	arr service.ARRService,
	querier *queries.WorkflowQuerier,
	client temporalclient.TemporalClient,
) ARRService {
	return &arrService{
		ServiceParams: params,
		arr:           arr,
		querier:       querier,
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
