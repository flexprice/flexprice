package service

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	domainWorkflowDefinition "github.com/flexprice/flexprice/internal/domain/workflowdefinition"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	workflowdef "github.com/flexprice/flexprice/internal/workflowdef"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
)

const (
	workflowRunMemoKey          = "workflow_run_id"
	workflowRunExecutionTimeout = 24 * time.Hour
	workflowRunStartWindow      = 2 * time.Second
	workflowRunStartInterval    = 250 * time.Millisecond
	workflowRunStartFailedHint  = "The run could not be started. Send the same request again."
	workflowRunClosedMessage    = "The run stopped before it finished. Run the workflow again."
)

// WorkflowRunService triggers workflow runs, reads them and owns every change to a run's status.
type WorkflowRunService interface {
	// CreateRun triggers a run; replayed reports an earlier run returned for the same idempotency key.
	CreateRun(ctx context.Context, req dto.CreateWorkflowRunRequest) (resp *dto.WorkflowRunResponse, replayed bool, err error)
	GetRun(ctx context.Context, id string) (*dto.WorkflowRunResponse, error)
	ListRuns(ctx context.Context, filter *types.WorkflowRunFilter) (*dto.ListWorkflowRunsResponse, error)
	// MarkStarted moves a queued run to running; final reports a run that already finished.
	MarkStarted(ctx context.Context, runID, temporalRunID string) (final bool, err error)
	// RecordStepDecision stores a step's decision; moved is false, with a final error, when the run is already final.
	RecordStepDecision(ctx context.Context, runID, stepID string, d types.WorkflowStepDecision) (moved bool, err error)
	FinishRun(ctx context.Context, runID string, output types.WorkflowRunOutput, runErr *types.WorkflowRunError) error
	EnsureCustomer(ctx context.Context, runID, stepID string, in workflowdef.EnsureCustomerInput) (*workflowdef.EnsureCustomerOutput, error)
	// GetRunForDelivery reads a run and its workflow without the workflows gate, so webhooks still go out after a switch-off.
	GetRunForDelivery(ctx context.Context, id string) (*domainWorkflowDefinition.Run, *domainWorkflowDefinition.WorkflowDefinition, error)
}

type workflowRunService struct {
	ServiceParams
	catalog *workflowdef.Catalog
}

func NewWorkflowRunService(params ServiceParams) WorkflowRunService {
	return &workflowRunService{
		ServiceParams: params,
		catalog:       workflowdef.NewCatalog(),
	}
}

func (s *workflowRunService) CreateRun(ctx context.Context, req dto.CreateWorkflowRunRequest) (*dto.WorkflowRunResponse, bool, error) {
	ctx = types.WithForceWriter(ctx)

	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, false, err
	}

	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	f, err := s.resolveWorkflowDefinition(ctx, req)
	if err != nil {
		return nil, false, err
	}

	hash, err := workflowdef.RequestHash(f.ID, req.Input)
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
		return nil, false, workflowDefinitionNotFound(req)
	}

	version, def, err := s.loadVersion(ctx, f.CurrentVersionID)
	if err != nil {
		return nil, false, err
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), s.catalog.Entities(def), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	if err := def.CheckRunInput(req.Input); err != nil {
		return nil, false, err
	}

	concurrency := def.ConcurrencyValue(req.Input)
	run := req.ToRun(ctx, f.ID, version.ID, hash, lo.EmptyableToPtr(concurrency))
	run.TemporalWorkflowID = workflowdef.WorkflowID(f.ID, run.ID, concurrency)

	raced, err := s.insertRun(ctx, run, req.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if raced != nil {
		return s.replay(ctx, f, raced, hash)
	}

	s.failClosedRuns(ctx, run)

	return s.start(ctx, f, run, version.Version, def)
}

// insertRun inserts the run, or returns the row another request with the same key inserted first.
// When that row is already gone (refused for concurrency), the insert is tried once more.
func (s *workflowRunService) insertRun(ctx context.Context, run *domainWorkflowDefinition.Run, key string) (*domainWorkflowDefinition.Run, error) {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		err = s.WorkflowRunRepo.Create(ctx, run)
		if err == nil || !ierr.IsAlreadyExists(err) {
			return nil, err
		}

		raced, findErr := s.findByIdempotencyKey(ctx, run.WorkflowDefinitionID, key)
		if findErr != nil {
			return nil, findErr
		}
		if raced != nil {
			return raced, nil
		}
	}
	return nil, err
}

func (s *workflowRunService) resolveWorkflowDefinition(ctx context.Context, req dto.CreateWorkflowRunRequest) (*domainWorkflowDefinition.WorkflowDefinition, error) {
	if req.WorkflowDefinitionID != "" {
		return s.WorkflowDefinitionRepo.Get(ctx, req.WorkflowDefinitionID)
	}
	return s.WorkflowDefinitionRepo.GetByLookupKey(ctx, req.WorkflowDefinitionLookupKey)
}

func workflowDefinitionNotFound(req dto.CreateWorkflowRunRequest) error {
	name := lo.CoalesceOrEmpty(req.WorkflowDefinitionLookupKey, req.WorkflowDefinitionID)
	return ierr.NewErrorf("workflow %s is archived", name).
		WithHintf("Workflow definition %s was not found.", name).
		Mark(ierr.ErrNotFound)
}

func (s *workflowRunService) findByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*domainWorkflowDefinition.Run, error) {
	run, err := s.WorkflowRunRepo.GetByIdempotencyKey(ctx, workflowDefinitionID, key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	return run, err
}

// replay returns the run an idempotency key already created, or starts it if its start never went through.
func (s *workflowRunService) replay(ctx context.Context, f *domainWorkflowDefinition.WorkflowDefinition, run *domainWorkflowDefinition.Run, hash string) (*dto.WorkflowRunResponse, bool, error) {
	if run.RequestHash != hash {
		return nil, false, ierr.NewError("idempotency key reused with a different request").
			WithHint("This idempotency_key was already used with a different request.").
			WithReportableDetails(map[string]any{
				"reason":          types.WorkflowRunConflictReasonIdempotencyKeyReused,
				"workflow_run_id": run.ID,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	version, def, err := s.loadVersion(ctx, run.WorkflowDefinitionVersionID)
	if err != nil {
		return nil, false, err
	}

	if run.RunStatus != types.WorkflowRunStatusQueued || run.TemporalRunID != nil {
		return dto.ToWorkflowRunResponse(run, f.LookupKey, version.Version), true, nil
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), s.catalog.Entities(def), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	return s.start(ctx, f, run, version.Version, def)
}

func (s *workflowRunService) loadVersion(ctx context.Context, versionID string) (*domainWorkflowDefinition.Version, *workflowdef.Definition, error) {
	version, err := s.WorkflowVersionRepo.Get(ctx, versionID)
	if err != nil {
		return nil, nil, err
	}

	def, err := workflowdef.ParseDefinition(version.Definition)
	if err != nil {
		return nil, nil, err
	}

	return version, def, nil
}

// start starts the run's workflow. While another run holds the concurrency value, the queued row is removed and the caller gets a 409.
func (s *workflowRunService) start(ctx context.Context, f *domainWorkflowDefinition.WorkflowDefinition, run *domainWorkflowDefinition.Run, version int, def *workflowdef.Definition) (*dto.WorkflowRunResponse, bool, error) {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return nil, false, ierr.NewError("temporal service not initialized").
			WithHint(workflowRunStartFailedHint).
			Mark(ierr.ErrInternal)
	}

	options := models.StartWorkflowOptions{
		ID:                                       run.TemporalWorkflowID,
		TaskQueue:                                types.TemporalTaskQueueWorkflowRuns.String(),
		WorkflowExecutionTimeout:                 workflowRunExecutionTimeout,
		Memo:                                     map[string]interface{}{workflowRunMemoKey: run.ID},
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}
	input, err := s.workflowInput(ctx, run, def)
	if err != nil {
		return nil, false, err
	}
	deadline := clock.Now().Add(workflowRunStartWindow)

	for {
		started, err := temporal.StartWorkflow(ctx, options, types.TemporalWorkflowRunWorkflow, input)
		if err == nil {
			return s.recordStart(ctx, f, run, version, started.GetRunID()), false, nil
		}

		if _, ok := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); !ok {
			s.Logger.Error(ctx, "failed to start workflow run workflow", "error", err, "workflow_run_id", run.ID)
			return nil, false, ierr.WithError(err).
				WithHint(workflowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}

		holderID, holderRunID, err := s.describeHolder(ctx, temporal, run.TemporalWorkflowID)
		if err != nil {
			s.Logger.Error(ctx, "failed to describe open workflow run workflow", "error", err, "workflow_run_id", run.ID)
			return nil, false, ierr.WithError(err).
				WithHint(workflowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}

		if holderID == run.ID {
			return s.recordStart(ctx, f, run, version, holderRunID), false, nil
		}

		holder, err := s.WorkflowRunRepo.Get(ctx, holderID)
		if err != nil {
			s.Logger.Error(ctx, "failed to load the workflow run holding the concurrency value", "error", err, "workflow_run_id", run.ID, "holder_id", holderID)
			return nil, false, ierr.WithError(err).
				WithHint(workflowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}
		if !holder.RunStatus.IsFinal() {
			return nil, false, s.refuseConcurrent(ctx, f, run, holderID)
		}

		// The holder is final and its workflow is closing; try again shortly.
		if clock.Now().After(deadline) {
			return nil, false, ierr.NewErrorf("workflow run %s still closing", holderID).
				WithHint(workflowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		}
		select {
		case <-ctx.Done():
			return nil, false, ierr.WithError(ctx.Err()).
				WithHint(workflowRunStartFailedHint).
				Mark(ierr.ErrInternal)
		case <-time.After(workflowRunStartInterval):
		}
	}
}

func (s *workflowRunService) workflowInput(ctx context.Context, run *domainWorkflowDefinition.Run, def *workflowdef.Definition) (models.WorkflowRunWorkflowInput, error) {
	actions := make(map[string]models.WorkflowActionOptions)
	for _, step := range def.ActionSteps() {
		a, err := s.catalog.Lookup(step.Action)
		if err != nil {
			return models.WorkflowRunWorkflowInput{}, err
		}
		actions[step.ID] = models.WorkflowActionOptions{
			ActivityName: a.ActivityName,
			StartToClose: a.StartToClose,
			Retry:        a.Retry,
		}
	}

	return models.WorkflowRunWorkflowInput{
		TenantID:             types.GetTenantID(ctx),
		EnvironmentID:        types.GetEnvironmentID(ctx),
		UserID:               types.GetUserID(ctx),
		WorkflowDefinitionID: run.WorkflowDefinitionID,
		WorkflowRunID:        run.ID,
		Steps:                def.Steps,
		Input:                run.Input,
		Actions:              actions,
	}, nil
}

// recordStart stores the Temporal run id after a start; the run already started, so a failure is only logged.
func (s *workflowRunService) recordStart(ctx context.Context, f *domainWorkflowDefinition.WorkflowDefinition, run *domainWorkflowDefinition.Run, version int, temporalRunID string) *dto.WorkflowRunResponse {
	if err := s.WorkflowRunRepo.SetTemporalRunID(ctx, run.ID, temporalRunID); err != nil {
		s.Logger.Error(ctx, "failed to record workflow run start", "error", err, "workflow_run_id", run.ID)
	}
	run.TemporalRunID = lo.ToPtr(temporalRunID)
	return dto.ToWorkflowRunResponse(run, f.LookupKey, version)
}

func (s *workflowRunService) refuseConcurrent(ctx context.Context, f *domainWorkflowDefinition.WorkflowDefinition, run *domainWorkflowDefinition.Run, holderID string) error {
	if _, err := s.WorkflowRunRepo.DeleteQueued(ctx, run.ID); err != nil {
		return err
	}

	return ierr.NewErrorf("workflow run %s holds the concurrency value", holderID).
		WithHintf("A run of %s is already in progress for %s.", f.LookupKey, lo.FromPtr(run.ConcurrencyValue)).
		WithReportableDetails(map[string]any{
			"reason":          types.WorkflowRunConflictReasonRunInProgress,
			"workflow_run_id": holderID,
		}).
		Mark(ierr.ErrAlreadyExists)
}

func describeWorkflow(ctx context.Context, temporal temporalservice.TemporalService, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	resp, err := temporal.DescribeWorkflowExecution(ctx, workflowID, runID)
	if err != nil {
		return nil, err
	}

	desc, ok := resp.(*workflowservice.DescribeWorkflowExecutionResponse)
	if !ok {
		return nil, ierr.NewErrorf("unexpected description of workflow %s", workflowID).
			Mark(ierr.ErrSystem)
	}
	return desc, nil
}

// describeHolder reads the run id from the memo of the open workflow with this ID.
func (s *workflowRunService) describeHolder(ctx context.Context, temporal temporalservice.TemporalService, workflowID string) (string, string, error) {
	resp, err := describeWorkflow(ctx, temporal, workflowID, "")
	if err != nil {
		return "", "", err
	}

	info := resp.GetWorkflowExecutionInfo()
	payload, ok := info.GetMemo().GetFields()[workflowRunMemoKey]
	if !ok {
		return "", "", ierr.NewErrorf("workflow %s has no %s memo", workflowID, workflowRunMemoKey).
			Mark(ierr.ErrSystem)
	}

	var runID string
	if err := converter.GetDefaultDataConverter().FromPayload(payload, &runID); err != nil {
		return "", "", err
	}

	return runID, info.GetExecution().GetRunId(), nil
}

// failClosedRuns marks failed the open runs of the same concurrency value whose workflow already closed.
func (s *workflowRunService) failClosedRuns(ctx context.Context, run *domainWorkflowDefinition.Run) {
	if run.ConcurrencyValue == nil {
		return
	}

	open, err := s.WorkflowRunRepo.ListOpen(ctx, run.WorkflowDefinitionID, *run.ConcurrencyValue)
	if err != nil {
		s.Logger.Error(ctx, "failed to list open workflow runs", "error", err, "workflow_definition_id", run.WorkflowDefinitionID)
		return
	}

	for _, other := range open {
		if other.ID == run.ID || !s.workflowClosed(ctx, other) {
			continue
		}
		if _, err := s.markFailedWorkflowClosed(ctx, other); err != nil {
			s.Logger.Error(ctx, "failed to fail a closed workflow run", "error", err, "workflow_run_id", other.ID)
		}
	}
}

// workflowClosed reports whether a started run's workflow is no longer running; unknown is not closed.
func (s *workflowRunService) workflowClosed(ctx context.Context, run *domainWorkflowDefinition.Run) bool {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil || run.TemporalRunID == nil {
		return false
	}

	resp, err := describeWorkflow(ctx, temporal, run.TemporalWorkflowID, *run.TemporalRunID)
	if err != nil {
		var notFound *serviceerror.NotFound
		if stderrors.As(err, &notFound) {
			return true
		}
		s.Logger.Error(ctx, "failed to describe workflow run workflow", "error", err, "workflow_run_id", run.ID)
		return false
	}

	return resp.GetWorkflowExecutionInfo().GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
}

func (s *workflowRunService) markFailedWorkflowClosed(ctx context.Context, run *domainWorkflowDefinition.Run) (*domainWorkflowDefinition.Run, error) {
	failure := types.WorkflowRunError{Code: string(workflowdef.ErrorCodeInternalError), Message: workflowRunClosedMessage}
	if _, err := s.WorkflowRunRepo.MarkFailed(ctx, run.ID, run.Output, failure, clock.Now()); err != nil {
		return run, err
	}

	updated, err := s.WorkflowRunRepo.Get(ctx, run.ID)
	if err != nil {
		return run, err
	}

	if updated.RunStatus == types.WorkflowRunStatusFailed {
		return updated, s.publishRunEvent(ctx, updated)
	}
	return updated, nil
}

func (s *workflowRunService) GetRun(ctx context.Context, id string) (*dto.WorkflowRunResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	run, err := s.WorkflowRunRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if !run.RunStatus.IsFinal() && s.workflowClosed(ctx, run) {
		updated, err := s.markFailedWorkflowClosed(ctx, run)
		if err != nil {
			s.Logger.Error(ctx, "failed to fail a closed workflow run", "error", err, "workflow_run_id", run.ID)
		}
		run = updated
	}

	f, err := s.WorkflowDefinitionRepo.Get(ctx, run.WorkflowDefinitionID)
	if err != nil {
		return nil, err
	}

	version, err := s.WorkflowVersionRepo.Get(ctx, run.WorkflowDefinitionVersionID)
	if err != nil {
		return nil, err
	}

	return dto.ToWorkflowRunResponse(run, f.LookupKey, version.Version), nil
}

func (s *workflowRunService) ListRuns(ctx context.Context, filter *types.WorkflowRunFilter) (*dto.ListWorkflowRunsResponse, error) {
	if err := requireWorkflowsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if filter == nil {
		filter = types.NewWorkflowRunFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, err
	}

	runs, err := s.WorkflowRunRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	total, err := s.WorkflowRunRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	workflowDefinitionIDs := make([]string, 0, len(runs))
	versionIDs := make([]string, 0, len(runs))
	for _, run := range runs {
		workflowDefinitionIDs = append(workflowDefinitionIDs, run.WorkflowDefinitionID)
		versionIDs = append(versionIDs, run.WorkflowDefinitionVersionID)
	}
	definitions, err := s.WorkflowDefinitionRepo.ListByIDs(ctx, lo.Uniq(workflowDefinitionIDs))
	if err != nil {
		return nil, err
	}
	lookupKeys := make(map[string]string, len(definitions))
	for _, f := range definitions {
		lookupKeys[f.ID] = f.LookupKey
	}

	versionNumbers, err := s.WorkflowVersionRepo.ListNumbersByIDs(ctx, lo.Uniq(versionIDs))
	if err != nil {
		return nil, err
	}

	items := make([]*dto.WorkflowRunResponse, 0, len(runs))
	for _, run := range runs {
		items = append(items, dto.ToWorkflowRunResponse(run, lookupKeys[run.WorkflowDefinitionID], versionNumbers[run.WorkflowDefinitionVersionID]))
	}

	return &dto.ListWorkflowRunsResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *workflowRunService) MarkStarted(ctx context.Context, runID, temporalRunID string) (bool, error) {
	moved, err := s.WorkflowRunRepo.MarkStarted(ctx, runID, temporalRunID, clock.Now())
	if err != nil {
		return false, err
	}
	if moved {
		return false, nil
	}

	run, err := s.WorkflowRunRepo.Get(ctx, runID)
	if err != nil {
		return false, err
	}

	s.Logger.Info(ctx, "workflow run not queued, start not recorded", "workflow_run_id", runID, "status", run.RunStatus)
	return run.RunStatus.IsFinal(), nil
}

func (s *workflowRunService) RecordStepDecision(ctx context.Context, runID, stepID string, d types.WorkflowStepDecision) (bool, error) {
	moved, err := s.WorkflowRunRepo.RecordStepDecision(ctx, runID, stepID, d)
	if err != nil {
		return false, err
	}
	if !moved {
		s.Logger.Info(ctx, "workflow run already final, step stopped", "workflow_run_id", runID, "step_id", stepID)
		return false, &workflowdef.StepError{Code: workflowdef.ErrorCodeInternalError, Message: workflowRunClosedMessage}
	}
	return true, nil
}

func (s *workflowRunService) FinishRun(ctx context.Context, runID string, output types.WorkflowRunOutput, runErr *types.WorkflowRunError) error {
	status := types.WorkflowRunStatusCompleted
	var err error
	if runErr == nil {
		_, err = s.WorkflowRunRepo.MarkCompleted(ctx, runID, output, clock.Now())
	} else {
		status = types.WorkflowRunStatusFailed
		_, err = s.WorkflowRunRepo.MarkFailed(ctx, runID, output, *runErr, clock.Now())
	}
	if err != nil {
		return err
	}

	// A retried finish finds the run already final and publishes again with the same event id.
	run, err := s.WorkflowRunRepo.Get(ctx, runID)
	if err != nil {
		return err
	}

	if run.RunStatus != status {
		s.Logger.Info(ctx, "workflow run already final with another status", "workflow_run_id", runID, "status", run.RunStatus)
		return nil
	}

	return s.publishRunEvent(ctx, run)
}

// publishRunEvent sends workflow_run.completed or workflow_run.failed; the id is fixed per run and status, so a repeat is deduplicated.
func (s *workflowRunService) publishRunEvent(ctx context.Context, run *domainWorkflowDefinition.Run) error {
	eventName := types.WebhookEventWorkflowRunCompleted
	if run.RunStatus == types.WorkflowRunStatusFailed {
		eventName = types.WebhookEventWorkflowRunFailed
	}

	payload, err := json.Marshal(webhookDto.InternalWorkflowRunEvent{
		WorkflowRunID: run.ID,
		TenantID:      run.TenantID,
	})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to build the workflow run webhook").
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
		EntityType:    types.SystemEntityTypeWorkflowRun,
		EntityID:      run.ID,
	})
}

func (s *workflowRunService) GetRunForDelivery(ctx context.Context, id string) (*domainWorkflowDefinition.Run, *domainWorkflowDefinition.WorkflowDefinition, error) {
	run, err := s.WorkflowRunRepo.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	f, err := s.WorkflowDefinitionRepo.Get(ctx, run.WorkflowDefinitionID)
	if err != nil {
		return nil, nil, err
	}

	return run, f, nil
}
