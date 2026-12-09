package service

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"
)

const (
	flowRunMemoKey          = "flow_run_id"
	flowRunExecutionTimeout = 24 * time.Hour
	flowRunStartWindow      = 2 * time.Second
	flowRunStartInterval    = 250 * time.Millisecond
	flowRunStartFailedHint  = "The run could not be started. Send the same request again."
	flowRunClosedMessage    = "The run stopped before it finished. Run the flow again."
)

// FlowRunService triggers flow runs, reads them and owns every change to a run's status.
type FlowRunService interface {
	// CreateRun triggers a run; replayed reports an earlier run returned for the same idempotency key.
	CreateRun(ctx context.Context, req dto.CreateFlowRunRequest) (resp *dto.FlowRunResponse, replayed bool, err error)
	GetRun(ctx context.Context, id string) (*dto.FlowRunResponse, error)
	ListRuns(ctx context.Context, filter *types.FlowRunFilter) (*dto.ListFlowRunsResponse, error)
	// MarkStarted moves a queued run to running; final reports a run that already finished.
	MarkStarted(ctx context.Context, runID, temporalRunID string) (final bool, err error)
	// RecordStepDecision stores a step's decision; moved is false, with a final error, when the run is already final.
	RecordStepDecision(ctx context.Context, runID, stepID string, d types.FlowStepDecision) (moved bool, err error)
	FinishRun(ctx context.Context, runID string, output types.FlowRunOutput, runErr *types.FlowRunError) error
	EnsureCustomer(ctx context.Context, runID, stepID string, in flowdef.EnsureCustomerInput) (*flowdef.EnsureCustomerOutput, error)
	EnsureSubscription(ctx context.Context, runID, stepID string, in flowdef.EnsureSubscriptionInput) (*flowdef.EnsureSubscriptionOutput, error)
	// GetRunForDelivery reads a run and its flow without the flows gate, so webhooks still go out after a switch-off.
	GetRunForDelivery(ctx context.Context, id string) (*domainFlow.Run, *domainFlow.Flow, error)
}

type flowRunService struct {
	ServiceParams
	catalog *flowdef.Catalog
}

func NewFlowRunService(params ServiceParams) FlowRunService {
	return &flowRunService{
		ServiceParams: params,
		catalog:       flowdef.NewCatalog(),
	}
}

func (s *flowRunService) CreateRun(ctx context.Context, req dto.CreateFlowRunRequest) (*dto.FlowRunResponse, bool, error) {
	ctx = types.WithForceWriter(ctx)

	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, false, err
	}

	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	f, err := s.resolveFlow(ctx, req)
	if err != nil {
		return nil, false, err
	}

	hash, err := flowdef.RequestHash(f.ID, req.Input)
	if err != nil {
		return nil, false, err
	}

	existing, err := s.findByIdempotencyKey(ctx, f.ID, req.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return s.replay(ctx, f, existing, hash)
	}

	if f.Status != types.StatusPublished {
		return nil, false, flowNotFound(req)
	}

	version, def, err := s.loadVersion(ctx, f.CurrentVersionID)
	if err != nil {
		return nil, false, err
	}

	if err := s.RBAC.RequireFlowEntities(types.GetRoles(ctx), s.catalog.Entities(def), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	if err := def.CheckRunInput(req.Input); err != nil {
		return nil, false, err
	}

	concurrency := def.ConcurrencyValue(req.Input)
	run := req.ToRun(ctx, f.ID, version.ID, hash, lo.EmptyableToPtr(concurrency))
	run.TemporalWorkflowID = flowdef.WorkflowID(f.ID, run.ID, concurrency)

	raced, err := s.insertRun(ctx, run, req.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if raced != nil {
		return s.replay(ctx, f, raced, hash)
	}

	s.failClosedRuns(ctx, run)

	return s.start(ctx, f, run, def)
}

// insertRun inserts the run, or returns the row another request with the same key inserted first.
// When that row is already gone (refused for concurrency), the insert is tried once more.
func (s *flowRunService) insertRun(ctx context.Context, run *domainFlow.Run, key string) (*domainFlow.Run, error) {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		err = s.FlowRunRepo.Create(ctx, run)
		if err == nil || !ierr.IsAlreadyExists(err) {
			return nil, err
		}

		raced, findErr := s.findByIdempotencyKey(ctx, run.FlowID, key)
		if findErr != nil {
			return nil, findErr
		}
		if raced != nil {
			return raced, nil
		}
	}
	return nil, err
}

func (s *flowRunService) resolveFlow(ctx context.Context, req dto.CreateFlowRunRequest) (*domainFlow.Flow, error) {
	if req.FlowID != "" {
		return s.FlowRepo.Get(ctx, req.FlowID)
	}
	return s.FlowRepo.GetByLookupKey(ctx, req.FlowLookupKey)
}

func flowNotFound(req dto.CreateFlowRunRequest) error {
	name := lo.CoalesceOrEmpty(req.FlowLookupKey, req.FlowID)
	return ierr.NewErrorf("flow %s is archived", name).
		WithHintf("Flow %s was not found.", name).
		Mark(ierr.ErrNotFound)
}

func (s *flowRunService) findByIdempotencyKey(ctx context.Context, flowID, key string) (*domainFlow.Run, error) {
	run, err := s.FlowRunRepo.GetByIdempotencyKey(ctx, flowID, key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	return run, err
}

// replay returns the run an idempotency key already created, or starts it if its start never went through.
func (s *flowRunService) replay(ctx context.Context, f *domainFlow.Flow, run *domainFlow.Run, hash string) (*dto.FlowRunResponse, bool, error) {
	if run.RequestHash != hash {
		return nil, false, ierr.NewError("idempotency key reused with a different request").
			WithHint("This idempotency_key was already used with a different request.").
			WithReportableDetails(map[string]any{
				"reason":      types.FlowRunConflictReasonIdempotencyKeyReused,
				"flow_run_id": run.ID,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	if run.RunStatus != types.FlowRunStatusQueued || run.TemporalRunID != nil {
		return dto.ToFlowRunResponse(run, f.LookupKey), true, nil
	}

	_, def, err := s.loadVersion(ctx, run.FlowVersionID)
	if err != nil {
		return nil, false, err
	}

	if err := s.RBAC.RequireFlowEntities(types.GetRoles(ctx), s.catalog.Entities(def), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	return s.start(ctx, f, run, def)
}

func (s *flowRunService) loadVersion(ctx context.Context, versionID string) (*domainFlow.Version, *flowdef.Definition, error) {
	version, err := s.FlowVersionRepo.Get(ctx, versionID)
	if err != nil {
		return nil, nil, err
	}

	def, err := flowdef.ParseDefinition(version.Definition)
	if err != nil {
		return nil, nil, err
	}

	return version, def, nil
}

// start starts the run's workflow. While another run holds the concurrency value, the queued row is removed and the caller gets a 409.
func (s *flowRunService) start(ctx context.Context, f *domainFlow.Flow, run *domainFlow.Run, def *flowdef.Definition) (*dto.FlowRunResponse, bool, error) {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return nil, false, ierr.NewError("temporal service not initialized").
			WithHint(flowRunStartFailedHint).
			Mark(ierr.ErrInternal)
	}

	options := models.StartWorkflowOptions{
		ID:                                       run.TemporalWorkflowID,
		TaskQueue:                                types.TemporalTaskQueueFlows.String(),
		WorkflowExecutionTimeout:                 flowRunExecutionTimeout,
		Memo:                                     map[string]interface{}{flowRunMemoKey: run.ID},
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}
	input, err := s.workflowInput(ctx, run, def)
	if err != nil {
		return nil, false, err
	}
	deadline := clock.Now().Add(flowRunStartWindow)

	for {
		started, err := temporal.StartWorkflow(ctx, options, types.TemporalFlowRunWorkflow, input)
		if err == nil {
			return s.recordStart(ctx, f, run, started.GetRunID()), false, nil
		}

		if _, ok := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); !ok {
			s.Logger.Error(ctx, "failed to start flow run workflow", "error", err, "flow_run_id", run.ID)
			return nil, false, ierr.WithError(err).
				WithHint(flowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}

		holderID, holderRunID, err := s.describeHolder(ctx, temporal, run.TemporalWorkflowID)
		if err != nil {
			s.Logger.Error(ctx, "failed to describe open flow run workflow", "error", err, "flow_run_id", run.ID)
			return nil, false, ierr.WithError(err).
				WithHint(flowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}

		if holderID == run.ID {
			return s.recordStart(ctx, f, run, holderRunID), false, nil
		}

		holder, err := s.FlowRunRepo.Get(ctx, holderID)
		if err != nil {
			s.Logger.Error(ctx, "failed to load the flow run holding the concurrency value", "error", err, "flow_run_id", run.ID, "holder_id", holderID)
			return nil, false, ierr.WithError(err).
				WithHint(flowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}
		if !holder.RunStatus.IsFinal() {
			return nil, false, s.refuseConcurrent(ctx, f, run, holderID)
		}

		// The holder is final and its workflow is closing; try again shortly.
		if clock.Now().After(deadline) {
			return nil, false, ierr.NewErrorf("flow run %s still closing", holderID).
				WithHint(flowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}
		select {
		case <-ctx.Done():
			return nil, false, ierr.WithError(ctx.Err()).
				WithHint(flowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		case <-time.After(flowRunStartInterval):
		}
	}
}

func (s *flowRunService) workflowInput(ctx context.Context, run *domainFlow.Run, def *flowdef.Definition) (models.FlowRunWorkflowInput, error) {
	actions := make(map[string]models.FlowActionOptions)
	for _, step := range def.ActionSteps() {
		a, err := s.catalog.Lookup(step.Action)
		if err != nil {
			return models.FlowRunWorkflowInput{}, err
		}
		actions[step.ID] = models.FlowActionOptions{
			ActivityName: a.ActivityName,
			StartToClose: a.StartToClose,
			Retry:        a.Retry,
		}
	}

	return models.FlowRunWorkflowInput{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		FlowID:        run.FlowID,
		FlowRunID:     run.ID,
		Steps:         def.Steps,
		Input:         run.Input,
		Actions:       actions,
	}, nil
}

// recordStart stores the Temporal run id after a start; the run already started, so a failure is only logged.
func (s *flowRunService) recordStart(ctx context.Context, f *domainFlow.Flow, run *domainFlow.Run, temporalRunID string) *dto.FlowRunResponse {
	if err := s.FlowRunRepo.SetTemporalRunID(ctx, run.ID, temporalRunID); err != nil {
		s.Logger.Error(ctx, "failed to record flow run start", "error", err, "flow_run_id", run.ID)
	}
	run.TemporalRunID = lo.ToPtr(temporalRunID)
	return dto.ToFlowRunResponse(run, f.LookupKey)
}

func (s *flowRunService) refuseConcurrent(ctx context.Context, f *domainFlow.Flow, run *domainFlow.Run, holderID string) error {
	if _, err := s.FlowRunRepo.DeleteQueued(ctx, run.ID); err != nil {
		return err
	}

	return ierr.NewErrorf("flow run %s holds the concurrency value", holderID).
		WithHintf("A run of %s is already in progress for %s.", f.LookupKey, lo.FromPtr(run.ConcurrencyValue)).
		WithReportableDetails(map[string]any{
			"reason":      types.FlowRunConflictReasonRunInProgress,
			"flow_run_id": holderID,
		}).
		Mark(ierr.ErrAlreadyExists)
}

// describeHolder reads the run id from the memo of the open workflow with this ID.
func (s *flowRunService) describeHolder(ctx context.Context, temporal temporalservice.TemporalService, workflowID string) (string, string, error) {
	resp, err := temporal.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		return "", "", err
	}

	info := resp.GetWorkflowExecutionInfo()
	payload, ok := info.GetMemo().GetFields()[flowRunMemoKey]
	if !ok {
		return "", "", ierr.NewErrorf("workflow %s has no %s memo", workflowID, flowRunMemoKey).
			Mark(ierr.ErrSystem)
	}

	var runID string
	if err := converter.GetDefaultDataConverter().FromPayload(payload, &runID); err != nil {
		return "", "", err
	}

	return runID, info.GetExecution().GetRunId(), nil
}

// failClosedRuns marks failed the open runs of the same concurrency value whose workflow already closed.
func (s *flowRunService) failClosedRuns(ctx context.Context, run *domainFlow.Run) {
	if run.ConcurrencyValue == nil {
		return
	}

	open, err := s.FlowRunRepo.ListOpen(ctx, run.FlowID, *run.ConcurrencyValue)
	if err != nil {
		s.Logger.Error(ctx, "failed to list open flow runs", "error", err, "flow_id", run.FlowID)
		return
	}

	for _, other := range open {
		if other.ID == run.ID || !s.workflowClosed(ctx, other) {
			continue
		}
		if _, err := s.markFailedWorkflowClosed(ctx, other); err != nil {
			s.Logger.Error(ctx, "failed to fail a closed flow run", "error", err, "flow_run_id", other.ID)
		}
	}
}

// workflowClosed reports whether a started run's workflow is no longer running; unknown is not closed.
func (s *flowRunService) workflowClosed(ctx context.Context, run *domainFlow.Run) bool {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil || run.TemporalRunID == nil {
		return false
	}

	resp, err := temporal.DescribeWorkflowExecution(ctx, run.TemporalWorkflowID, *run.TemporalRunID)
	if err != nil {
		var notFound *serviceerror.NotFound
		if stderrors.As(err, &notFound) {
			return true
		}
		s.Logger.Error(ctx, "failed to describe flow run workflow", "error", err, "flow_run_id", run.ID)
		return false
	}

	return resp.GetWorkflowExecutionInfo().GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
}

func (s *flowRunService) markFailedWorkflowClosed(ctx context.Context, run *domainFlow.Run) (*domainFlow.Run, error) {
	failure := types.FlowRunError{Code: string(flowdef.ErrorCodeInternalError), Message: flowRunClosedMessage}
	if _, err := s.FlowRunRepo.MarkFailed(ctx, run.ID, run.Output, failure, clock.Now()); err != nil {
		return run, err
	}

	updated, err := s.FlowRunRepo.Get(ctx, run.ID)
	if err != nil {
		return run, err
	}

	if updated.RunStatus == types.FlowRunStatusFailed {
		return updated, s.publishRunEvent(ctx, updated)
	}
	return updated, nil
}

func (s *flowRunService) GetRun(ctx context.Context, id string) (*dto.FlowRunResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	run, err := s.FlowRunRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if !run.RunStatus.IsFinal() && s.workflowClosed(ctx, run) {
		updated, err := s.markFailedWorkflowClosed(ctx, run)
		if err != nil {
			s.Logger.Error(ctx, "failed to fail a closed flow run", "error", err, "flow_run_id", run.ID)
		}
		run = updated
	}

	f, err := s.FlowRepo.Get(ctx, run.FlowID)
	if err != nil {
		return nil, err
	}

	return dto.ToFlowRunResponse(run, f.LookupKey), nil
}

func (s *flowRunService) ListRuns(ctx context.Context, filter *types.FlowRunFilter) (*dto.ListFlowRunsResponse, error) {
	if err := requireFlowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewFlowRunFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	runs, err := s.FlowRunRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.FlowRunRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	flowIDs := make([]string, 0, len(runs))
	for _, run := range runs {
		flowIDs = append(flowIDs, run.FlowID)
	}
	flows, err := s.FlowRepo.ListByIDs(ctx, lo.Uniq(flowIDs))
	if err != nil {
		return nil, err
	}
	lookupKeys := make(map[string]string, len(flows))
	for _, f := range flows {
		lookupKeys[f.ID] = f.LookupKey
	}

	items := make([]*dto.FlowRunResponse, 0, len(runs))
	for _, run := range runs {
		items = append(items, dto.ToFlowRunResponse(run, lookupKeys[run.FlowID]))
	}

	return &dto.ListFlowRunsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *flowRunService) MarkStarted(ctx context.Context, runID, temporalRunID string) (bool, error) {
	moved, err := s.FlowRunRepo.MarkStarted(ctx, runID, temporalRunID, clock.Now())
	if err != nil {
		return false, err
	}
	if moved {
		return false, nil
	}

	run, err := s.FlowRunRepo.Get(ctx, runID)
	if err != nil {
		return false, err
	}

	s.Logger.Info(ctx, "flow run not queued, start not recorded", "flow_run_id", runID, "status", run.RunStatus)
	return run.RunStatus.IsFinal(), nil
}

func (s *flowRunService) RecordStepDecision(ctx context.Context, runID, stepID string, d types.FlowStepDecision) (bool, error) {
	moved, err := s.FlowRunRepo.RecordStepDecision(ctx, runID, stepID, d)
	if err != nil {
		return false, err
	}
	if !moved {
		s.Logger.Info(ctx, "flow run already final, step stopped", "flow_run_id", runID, "step_id", stepID)
		return false, &flowdef.StepError{Code: flowdef.ErrorCodeInternalError, Message: flowRunClosedMessage}
	}
	return true, nil
}

func (s *flowRunService) FinishRun(ctx context.Context, runID string, output types.FlowRunOutput, runErr *types.FlowRunError) error {
	status := types.FlowRunStatusCompleted
	var err error
	if runErr == nil {
		_, err = s.FlowRunRepo.MarkCompleted(ctx, runID, output, clock.Now())
	} else {
		status = types.FlowRunStatusFailed
		_, err = s.FlowRunRepo.MarkFailed(ctx, runID, output, *runErr, clock.Now())
	}
	if err != nil {
		return err
	}

	// A retried finish finds the run already final and publishes again with the same event id.
	run, err := s.FlowRunRepo.Get(ctx, runID)
	if err != nil {
		return err
	}

	if run.RunStatus != status {
		s.Logger.Info(ctx, "flow run already final with another status", "flow_run_id", runID, "status", run.RunStatus)
		return nil
	}

	return s.publishRunEvent(ctx, run)
}

// publishRunEvent sends flow_run.completed or flow_run.failed; the id is fixed per run and status, so a repeat is deduplicated.
func (s *flowRunService) publishRunEvent(ctx context.Context, run *domainFlow.Run) error {
	eventName := types.WebhookEventFlowRunCompleted
	if run.RunStatus == types.FlowRunStatusFailed {
		eventName = types.WebhookEventFlowRunFailed
	}

	payload, err := json.Marshal(webhookDto.InternalFlowRunEvent{
		FlowRunID: run.ID,
		TenantID:  run.TenantID,
	})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to build the flow run webhook").
			Mark(ierr.ErrSystem)
	}

	return s.WebhookPublisher.PublishWebhook(ctx, &types.WebhookEvent{
		ID:            run.ID + "_" + string(run.RunStatus),
		EventName:     eventName,
		TenantID:      run.TenantID,
		EnvironmentID: run.EnvironmentID,
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       payload,
		EntityType:    types.SystemEntityTypeFlowRun,
		EntityID:      run.ID,
	})
}

func (s *flowRunService) GetRunForDelivery(ctx context.Context, id string) (*domainFlow.Run, *domainFlow.Flow, error) {
	run, err := s.FlowRunRepo.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	f, err := s.FlowRepo.Get(ctx, run.FlowID)
	if err != nil {
		return nil, nil, err
	}

	return run, f, nil
}
