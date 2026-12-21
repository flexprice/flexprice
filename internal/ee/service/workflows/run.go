package workflows

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/engine"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
)

const (
	workflowRunExecutionTimeout = 24 * time.Hour
	workflowRunStartFailedHint  = "The run could not be started. Send the same request again."
	workflowRunClosedMessage    = "The run stopped before it finished. Run the workflow again."
)

// RunService triggers workflow runs, reads them and owns every change to a run's status.
type RunService interface {
	// CreateRun triggers a run; replayed reports an earlier run returned for the same idempotency key.
	CreateRun(ctx context.Context, req dto.CreateWorkflowRunRequest) (resp *dto.WorkflowRunResponse, replayed bool, err error)
	GetRun(ctx context.Context, id string) (*dto.WorkflowRunResponse, error)
	ListRuns(ctx context.Context, filter *types.WorkflowRunFilter) (*dto.ListWorkflowRunsResponse, error)
	// MarkStarted moves a queued run to running; final reports a run that already finished.
	MarkStarted(ctx context.Context, runID, temporalRunID string) (final bool, err error)
	FinishRun(ctx context.Context, runID string, output types.WorkflowRunOutput, runErr *types.WorkflowRunError) error
	CheckRunNotFinal(ctx context.Context, runID, stepID string) error
	// GetRunForDelivery reads a run and its workflow without the workflows gate, so webhooks still go out after a switch-off.
	GetRunForDelivery(ctx context.Context, id string) (*workflow.WorkflowRun, *workflow.WorkflowDefinition, error)
}

type runService struct {
	service.ServiceParams
	catalog *actions.Catalog
}

func NewRunService(params service.ServiceParams) RunService {
	return &runService{
		ServiceParams: params,
		catalog:       actions.NewCatalog(),
	}
}

func (s *runService) CreateRun(ctx context.Context, req dto.CreateWorkflowRunRequest) (*dto.WorkflowRunResponse, bool, error) {
	ctx = types.WithForceWriter(ctx)

	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, false, err
	}

	if err := req.Validate(); err != nil {
		return nil, false, err
	}

	var f *workflow.WorkflowDefinition
	var err error
	if req.WorkflowDefinitionID != "" {
		f, err = s.WorkflowDefinitionRepo.Get(ctx, req.WorkflowDefinitionID)
	} else {
		f, err = s.WorkflowDefinitionRepo.GetByLookupKey(ctx, req.WorkflowDefinitionLookupKey)
	}
	if err != nil {
		return nil, false, err
	}

	hash, err := engine.RequestHash(f.ID, req.Input)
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
		name := lo.CoalesceOrEmpty(req.WorkflowDefinitionLookupKey, req.WorkflowDefinitionID)
		return nil, false, ierr.NewErrorf("workflow %s is archived", name).
			WithHintf("Workflow definition %s was not found.", name).
			Mark(ierr.ErrNotFound)
	}

	version, def, err := s.loadVersion(ctx, f.CurrentVersionID)
	if err != nil {
		return nil, false, err
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), def.Entities(s.catalog), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	if err := def.CheckRunInput(req.Input); err != nil {
		return nil, false, err
	}

	run := req.ToRun(ctx, f.ID, version.ID, hash)
	run.TemporalWorkflowID = "wf_workflow_run_" + run.ID

	raced, err := s.insertRun(ctx, run, req.IdempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if raced != nil {
		return s.replay(ctx, f, raced, hash)
	}

	return s.start(ctx, f, run, version.Version, def)
}

// insertRun inserts the run, or returns the row another request with the same key inserted first.
func (s *runService) insertRun(ctx context.Context, run *workflow.WorkflowRun, key string) (*workflow.WorkflowRun, error) {
	err := s.WorkflowRunRepo.Create(ctx, run)
	if err == nil || !ierr.IsAlreadyExists(err) {
		return nil, err
	}

	raced, findErr := s.findByIdempotencyKey(ctx, run.WorkflowDefinitionID, key)
	if findErr != nil {
		return nil, findErr
	}
	if raced == nil {
		return nil, err
	}
	return raced, nil
}

func (s *runService) findByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*workflow.WorkflowRun, error) {
	run, err := s.WorkflowRunRepo.GetByIdempotencyKey(ctx, workflowDefinitionID, key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	return run, err
}

// replay returns the run an idempotency key already created, or starts it if its start never went through.
func (s *runService) replay(ctx context.Context, f *workflow.WorkflowDefinition, run *workflow.WorkflowRun, hash string) (*dto.WorkflowRunResponse, bool, error) {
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
		if !run.RunStatus.IsFinal() && s.workflowClosed(ctx, run) {
			run, err = s.markFailedWorkflowClosed(ctx, run)
			if err != nil {
				return nil, false, err
			}
		}
		return dto.ToWorkflowRunResponse(run, f.LookupKey, version.Version), true, nil
	}

	if err := s.RBAC.RequireWorkflowDefinitionEntities(types.GetRoles(ctx), def.Entities(s.catalog), "run", f.LookupKey); err != nil {
		return nil, false, err
	}

	resp, _, err := s.start(ctx, f, run, version.Version, def)
	if err != nil {
		return nil, false, err
	}
	return resp, true, nil
}

func (s *runService) loadVersion(ctx context.Context, versionID string) (*workflow.WorkflowDefinitionVersion, *engine.Definition, error) {
	version, err := s.WorkflowVersionRepo.Get(ctx, versionID)
	if err != nil {
		return nil, nil, err
	}

	def, err := engine.ParseDefinition(version.Definition)
	if err != nil {
		return nil, nil, err
	}

	return version, def, nil
}

// start starts the run's workflow; a start that already went through, from a same-key retry, is recorded as is.
func (s *runService) start(ctx context.Context, f *workflow.WorkflowDefinition, run *workflow.WorkflowRun, version int, def *engine.Definition) (*dto.WorkflowRunResponse, bool, error) {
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
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}
	input, err := s.workflowInput(ctx, run, def)
	if err != nil {
		return nil, false, err
	}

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

	resp, err := describeWorkflow(ctx, temporal, run.TemporalWorkflowID, "")
	if err != nil {
		s.Logger.Error(ctx, "failed to describe started workflow run workflow", "error", err, "workflow_run_id", run.ID)
		return nil, false, ierr.WithError(err).
			WithHint(workflowRunStartFailedHint).
			Mark(ierr.ErrInternal)
	}
	return s.recordStart(ctx, f, run, version, resp.GetWorkflowExecutionInfo().GetExecution().GetRunId()), false, nil
}

func (s *runService) workflowInput(ctx context.Context, run *workflow.WorkflowRun, def *engine.Definition) (runner.WorkflowRunWorkflowInput, error) {
	actions := make(map[string]runner.WorkflowActionOptions)
	for _, step := range def.Steps {
		a, err := s.catalog.Lookup(step.Action)
		if err != nil {
			return runner.WorkflowRunWorkflowInput{}, err
		}
		actions[step.ID] = runner.WorkflowActionOptions{
			ActivityName: a.ActivityName,
			StartToClose: a.StartToClose,
			Retry:        a.Retry,
		}
	}

	return runner.WorkflowRunWorkflowInput{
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
func (s *runService) recordStart(ctx context.Context, f *workflow.WorkflowDefinition, run *workflow.WorkflowRun, version int, temporalRunID string) *dto.WorkflowRunResponse {
	if err := s.WorkflowRunRepo.SetTemporalRunID(ctx, run.ID, temporalRunID); err != nil {
		s.Logger.Error(ctx, "failed to record workflow run start", "error", err, "workflow_run_id", run.ID)
	}
	run.TemporalRunID = lo.ToPtr(temporalRunID)
	return dto.ToWorkflowRunResponse(run, f.LookupKey, version)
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

// workflowClosed reports whether a started run's workflow is no longer running; unknown is not closed.
func (s *runService) workflowClosed(ctx context.Context, run *workflow.WorkflowRun) bool {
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

func (s *runService) markFailedWorkflowClosed(ctx context.Context, run *workflow.WorkflowRun) (*workflow.WorkflowRun, error) {
	failure := types.WorkflowRunError{Message: workflowRunClosedMessage}
	moved, err := s.WorkflowRunRepo.MarkFailed(ctx, run.ID, run.Output, failure, clock.Now())
	if err != nil {
		return run, err
	}

	// Published from the committed update, so a failed read below can't lose the webhook.
	if moved {
		failed := *run
		failed.RunStatus = types.WorkflowRunStatusFailed
		if err := s.publishRunEvent(ctx, &failed); err != nil {
			s.Logger.Error(ctx, "failed to publish closed workflow run event", "error", err, "workflow_run_id", run.ID)
		}
	}

	return s.WorkflowRunRepo.Get(ctx, run.ID)
}

func (s *runService) GetRun(ctx context.Context, id string) (*dto.WorkflowRunResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
		return nil, err
	}

	// A lagging replica could show a finished run as running and send it to the closed-workflow check.
	ctx = types.WithForceWriter(ctx)

	run, err := s.WorkflowRunRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if !run.RunStatus.IsFinal() && s.workflowClosed(ctx, run) {
		updated, err := s.markFailedWorkflowClosed(ctx, run)
		if err != nil {
			return nil, err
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

func (s *runService) ListRuns(ctx context.Context, filter *types.WorkflowRunFilter) (*dto.ListWorkflowRunsResponse, error) {
	if err := requireWorkflowsEnabled(s.ServiceParams); err != nil {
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

func (s *runService) MarkStarted(ctx context.Context, runID, temporalRunID string) (bool, error) {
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

// CheckRunNotFinal reports a final run before an action writes.
func (s *runService) CheckRunNotFinal(ctx context.Context, runID, stepID string) error {
	run, err := s.WorkflowRunRepo.Get(ctx, runID)
	if err != nil {
		return err
	}
	if !run.RunStatus.IsFinal() {
		return nil
	}

	s.Logger.Info(ctx, "workflow run already final, step stopped", "workflow_run_id", runID, "step_id", stepID)
	return &actions.StepError{Message: workflowRunClosedMessage}
}

func (s *runService) FinishRun(ctx context.Context, runID string, output types.WorkflowRunOutput, runErr *types.WorkflowRunError) error {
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
func (s *runService) publishRunEvent(ctx context.Context, run *workflow.WorkflowRun) error {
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

func (s *runService) GetRunForDelivery(ctx context.Context, id string) (*workflow.WorkflowRun, *workflow.WorkflowDefinition, error) {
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
