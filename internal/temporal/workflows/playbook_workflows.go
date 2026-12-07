package workflows

import (
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/temporal/models"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Workflow names; they must match the function names.
const (
	WorkflowPlaybookRun    = "PlaybookRunWorkflow"
	WorkflowPlaybookTarget = "PlaybookTargetWorkflow"
)

// playbookPageSize is how many candidates one selection activity reads. Each page's targets are processed
// before the next page, and the run continues as new between pages so its history stays bounded.
const playbookPageSize = 200

func playbookActivityCtx(ctx workflow.Context, attempts int32) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    attempts,
		},
	})
}

// PlaybookRunWorkflow is one logical evaluation of a Playbook: it pins the published revision, selects
// matching records page by page, runs each record's path, and records the run's outcome.
func PlaybookRunWorkflow(ctx workflow.Context, in models.PlaybookRunWorkflowInput) error {
	if err := in.Validate(); err != nil {
		return err
	}
	actx := playbookActivityCtx(ctx, 5)
	info := workflow.GetInfo(ctx)
	if in.OccurrenceKey == "" {
		// A schedule-started run is identified by its workflow ID, which is stable for that fire time.
		in.OccurrenceKey = info.WorkflowExecution.ID
	}

	var bound models.PlaybookBindRunResult
	if err := workflow.ExecuteActivity(actx, models.ActivityPlaybookBindRun, models.PlaybookBindRunInput{
		PlaybookScope: in.PlaybookScope, AutomationID: in.AutomationID, TriggerType: in.TriggerType,
		OccurrenceKey: in.OccurrenceKey, WorkflowID: info.WorkflowExecution.ID, TargetID: in.TargetID,
		RerunOf: in.RerunOf, RepeatEffects: in.RepeatEffects, Now: workflow.Now(ctx),
	}).Get(ctx, &bound); err != nil {
		return err
	}
	if bound.Skip || bound.Finished {
		workflow.GetLogger(ctx).Info("playbook run skipped", "automation_id", in.AutomationID, "reason", bound.SkipReason)
		return nil
	}
	in.RunID = bound.RunID

	finish := func(errMsg string, cancelled bool) error {
		// Use a disconnected context so the run is closed even when the workflow is being cancelled.
		dctx, _ := workflow.NewDisconnectedContext(actx)
		return workflow.ExecuteActivity(dctx, models.ActivityPlaybookFinishRun, models.PlaybookFinishRunInput{
			PlaybookScope: in.PlaybookScope, RunID: in.RunID, Evaluated: in.Evaluated, Matched: in.Matched,
			Error: errMsg, Cancelled: cancelled,
		}).Get(dctx, nil)
	}

	var page models.PlaybookSelectPageResult
	if err := workflow.ExecuteActivity(actx, models.ActivityPlaybookSelectPage, models.PlaybookSelectPageInput{
		PlaybookScope: in.PlaybookScope, RunID: in.RunID, Offset: in.Offset, Limit: playbookPageSize,
	}).Get(ctx, &page); err != nil {
		if temporal.IsCanceledError(err) {
			return finish("", true)
		}
		_ = finish("Selecting records failed: "+err.Error(), false)
		return err
	}
	in.Evaluated += page.Evaluated
	in.Matched += len(page.Matched)
	// Best effort: the counts so far are shown while the records are processed; the finish writes them again.
	_ = workflow.ExecuteActivity(actx, models.ActivityPlaybookReportProgress, models.PlaybookFinishRunInput{
		PlaybookScope: in.PlaybookScope, RunID: in.RunID, Evaluated: in.Evaluated, Matched: in.Matched,
	}).Get(ctx, nil)

	if err := runTargets(ctx, in, bound, page.Matched); err != nil {
		if temporal.IsCanceledError(err) || errors.Is(ctx.Err(), workflow.ErrCanceled) {
			return finish("", true)
		}
		_ = finish(err.Error(), false)
		return err
	}

	if !page.Done {
		in.Offset += page.Scanned
		return workflow.NewContinueAsNewError(ctx, PlaybookRunWorkflow, in)
	}
	return finish("", false)
}

// runTargets starts one target workflow per record, at most MaxConcurrency at a time, and waits for them.
// A record already in a resource-participation path is left in it.
func runTargets(ctx workflow.Context, in models.PlaybookRunWorkflowInput, bound models.PlaybookBindRunResult, targets []string) error {
	limit := bound.Settings.MaxConcurrency
	if limit <= 0 {
		limit = 10
	}
	reuse := enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
	if bound.Settings.Participation == automation.ParticipationResource && bound.Settings.Reentry != automation.ReentryAfterCompletion {
		reuse = enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
	}
	for start := 0; start < len(targets); start += limit {
		end := min(start+limit, len(targets))
		futures := make([]workflow.ChildWorkflowFuture, 0, end-start)
		for _, target := range targets[start:end] {
			cctx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
				WorkflowID:            models.PlaybookTargetWorkflowID(bound.Settings.Participation, in.AutomationID, in.RunID, target),
				WorkflowIDReusePolicy: reuse,
				ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_REQUEST_CANCEL,
			})
			futures = append(futures, workflow.ExecuteChildWorkflow(cctx, PlaybookTargetWorkflow, models.PlaybookTargetWorkflowInput{
				PlaybookScope: in.PlaybookScope, AutomationID: in.AutomationID, RunID: in.RunID,
				RevisionID: bound.RevisionID, Resource: bound.Resource, TargetID: target, Steps: bound.Steps,
				Settings: bound.Settings, RepeatEffects: in.RepeatEffects, EvaluatedAt: bound.EvaluatedAt,
			}))
		}
		for _, f := range futures {
			if err := f.Get(ctx, nil); err != nil {
				var started *temporal.ChildWorkflowExecutionAlreadyStartedError
				if errors.As(err, &started) {
					// Already participating from an earlier run: that path continues on its own.
					continue
				}
				if temporal.IsCanceledError(err) {
					return err
				}
				// One record's failure is recorded on its steps; it does not stop other records.
				workflow.GetLogger(ctx).Error("playbook target failed", "error", err)
			}
		}
	}
	return nil
}

// pathResult is how a step left a record's path.
type pathResult int

const (
	pathContinue pathResult = iota
	pathExit
	pathFailed
)

// targetRun interprets the step tree for one record.
type targetRun struct {
	in      models.PlaybookTargetWorkflowInput
	outputs map[string]map[string]any
	router  *decisionRouter
}

// decisionRouter delivers decision signals to the step waiting for them, so parallel steps can each wait.
type decisionRouter struct {
	waiting map[string]workflow.Channel
	pending map[string]string
}

func newDecisionRouter(ctx workflow.Context) *decisionRouter {
	r := &decisionRouter{waiting: map[string]workflow.Channel{}, pending: map[string]string{}}
	ch := workflow.GetSignalChannel(ctx, models.PlaybookDecisionSignal)
	workflow.Go(ctx, func(gctx workflow.Context) {
		for {
			var d models.PlaybookDecision
			if !ch.Receive(gctx, &d) {
				return
			}
			if w, ok := r.waiting[d.ResultID]; ok {
				w.SendAsync(d.Decision)
			} else {
				r.pending[d.ResultID] = d.Decision
			}
		}
	})
	return r
}

// wait blocks until a decision for resultID arrives or deadline passes; it returns the decision, or "" on timeout.
func (r *decisionRouter) wait(ctx workflow.Context, resultID string, deadline time.Time) (string, error) {
	if d, ok := r.pending[resultID]; ok {
		delete(r.pending, resultID)
		return d, nil
	}
	ch := workflow.NewBufferedChannel(ctx, 1)
	r.waiting[resultID] = ch
	defer delete(r.waiting, resultID)
	timerCtx, cancelTimer := workflow.WithCancel(ctx)
	defer cancelTimer()
	timer := workflow.NewTimer(timerCtx, max(deadline.Sub(workflow.Now(ctx)), time.Second))
	decision := ""
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, &decision) })
	sel.AddFuture(timer, func(workflow.Future) {})
	sel.Select(ctx)
	return decision, ctx.Err()
}

// PlaybookTargetWorkflow runs one record through the pinned step tree. Waits are timers; reviews and approvals
// wait for a decision signal or their deadline. Every step's outcome is recorded by an activity.
func PlaybookTargetWorkflow(ctx workflow.Context, in models.PlaybookTargetWorkflowInput) error {
	t := &targetRun{in: in, outputs: map[string]map[string]any{}, router: newDecisionRouter(ctx)}
	if in.Steps == nil {
		return nil
	}
	_, err := t.step(ctx, in.Steps)
	if err != nil && (temporal.IsCanceledError(err) || errors.Is(ctx.Err(), workflow.ErrCanceled)) {
		t.cancelOpen(ctx, in.Steps)
		return nil
	}
	return err
}

func (t *targetRun) input(st *automation.Step) models.PlaybookStepInput {
	return models.PlaybookStepInput{
		PlaybookScope: t.in.PlaybookScope, AutomationID: t.in.AutomationID, RunID: t.in.RunID,
		RevisionID: t.in.RevisionID, Resource: t.in.Resource, TargetID: t.in.TargetID, Step: st,
		Outputs: t.outputs, RepeatEffects: t.in.RepeatEffects, EvaluatedAt: t.in.EvaluatedAt,
	}
}

func (t *targetRun) record(ctx workflow.Context, st *automation.Step, state, reason, errMsg string) {
	in := t.input(st)
	in.State, in.Reason, in.Error = state, reason, errMsg
	_ = workflow.ExecuteActivity(playbookActivityCtx(ctx, 10), models.ActivityPlaybookRecordStep, in).Get(ctx, nil)
}

// cancelOpen marks every step still open on this record cancelled.
func (t *targetRun) cancelOpen(ctx workflow.Context, root *automation.Step) {
	dctx, _ := workflow.NewDisconnectedContext(ctx)
	root.Walk(func(st *automation.Step) {
		if st.Type == automation.StepGroup {
			return
		}
		in := t.input(st)
		in.State, in.Reason = automation.ResultCancelled, "playbook_stopped"
		_ = workflow.ExecuteActivity(playbookActivityCtx(dctx, 3), models.ActivityPlaybookRecordStep, in).Get(dctx, nil)
	})
}

func (t *targetRun) failed(ctx workflow.Context, st *automation.Step, err error) (pathResult, error) {
	if temporal.IsCanceledError(err) || errors.Is(ctx.Err(), workflow.ErrCanceled) {
		return pathFailed, err
	}
	t.record(ctx, st, automation.ResultFailed, "", err.Error())
	return pathFailed, nil
}

func (t *targetRun) step(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	switch st.Type {
	case automation.StepGroup:
		return t.group(ctx, st)
	case automation.StepAction:
		return t.action(ctx, st)
	case automation.StepWait:
		return t.wait(ctx, st)
	case automation.StepApproval:
		return t.approval(ctx, st)
	case automation.StepBranch:
		return t.branch(ctx, st)
	case automation.StepExit:
		return t.exit(ctx, st)
	}
	return pathContinue, nil
}

func (t *targetRun) group(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	if st.When != nil {
		var out models.PlaybookStepOutcome
		if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookCheckStep, t.input(st)).Get(ctx, &out); err != nil {
			return t.failed(ctx, st, err)
		}
		if !out.Found {
			return pathExit, nil
		}
		if !out.Eligible {
			return pathContinue, nil
		}
	}
	failFast := t.in.Settings.FailurePolicy == automation.FailureFailFast
	if st.Mode == automation.ModeSequential {
		for i, child := range st.Steps {
			res, err := t.step(ctx, child)
			if err != nil {
				return res, err
			}
			if res != pathContinue {
				// Later steps on this path never run; say why.
				reason := pick(res == pathExit, automation.ReasonExited, automation.ReasonUpstreamFailed)
				for _, rest := range st.Steps[i+1:] {
					t.skipTree(ctx, rest, reason)
				}
				return res, nil
			}
		}
		return pathContinue, nil
	}

	// Parallel: every child starts from the same record and checks its own condition.
	gctx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	results := make([]pathResult, len(st.Steps))
	errs := make([]error, len(st.Steps))
	wg := workflow.NewWaitGroup(ctx)
	for i, child := range st.Steps {
		wg.Add(1)
		workflow.Go(gctx, func(cctx workflow.Context) {
			defer wg.Done()
			results[i], errs[i] = t.step(cctx, child)
			if failFast && results[i] == pathFailed {
				cancel()
			}
		})
	}
	wg.Wait(ctx)
	res := pathContinue
	for i := range st.Steps {
		if errs[i] != nil && !(failFast && temporal.IsCanceledError(errs[i])) {
			return pathFailed, errs[i]
		}
		if results[i] == pathFailed {
			res = pathFailed
		}
	}
	if res == pathFailed && !failFast {
		// With isolation, a failed sibling does not stop the path of the others.
		return pathContinue, nil
	}
	return res, nil
}

func pick(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// skipTree records every step under st as skipped.
func (t *targetRun) skipTree(ctx workflow.Context, st *automation.Step, reason string) {
	st.Walk(func(s *automation.Step) {
		if s.Type != automation.StepGroup {
			t.record(ctx, s, automation.ResultSkipped, reason, "")
		}
	})
}

func (t *targetRun) action(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	attempts := int32(3)
	if st.Retry != nil && st.Retry.MaxAttempts > 0 {
		attempts = int32(st.Retry.MaxAttempts)
	}
	var out models.PlaybookStepOutcome
	if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, attempts), models.ActivityPlaybookExecuteAction, t.input(st)).Get(ctx, &out); err != nil {
		return t.failed(ctx, st, err)
	}
	if out.State == automation.ResultWaiting {
		decision, err := t.router.wait(ctx, out.ResultID, *out.Deadline)
		if err != nil {
			return pathFailed, err
		}
		din := models.PlaybookDecisionInput{PlaybookStepInput: t.input(st), ResultID: out.ResultID, Decision: decision, TimedOut: decision == ""}
		if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, attempts), models.ActivityPlaybookCompleteReview, din).Get(ctx, &out); err != nil {
			return t.failed(ctx, st, err)
		}
	}
	return t.after(st, out)
}

func (t *targetRun) after(st *automation.Step, out models.PlaybookStepOutcome) (pathResult, error) {
	switch {
	case !out.Found:
		return pathExit, nil
	case out.State == automation.ResultFailed:
		return pathFailed, nil
	case out.State == automation.ResultSucceeded && out.Output != nil:
		t.outputs[st.ID] = out.Output
	}
	return pathContinue, nil
}

func (t *targetRun) wait(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	var out models.PlaybookStepOutcome
	if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookResolveWait, t.input(st)).Get(ctx, &out); err != nil {
		return t.failed(ctx, st, err)
	}
	if !out.Found {
		return pathExit, nil
	}
	if out.State != automation.ResultWaiting || out.Until == nil {
		return pathContinue, nil
	}
	if d := out.Until.Sub(workflow.Now(ctx)); d > 0 {
		if err := workflow.Sleep(ctx, d); err != nil {
			return pathFailed, err
		}
	}
	t.record(ctx, st, automation.ResultSucceeded, "", "")
	return pathContinue, nil
}

func (t *targetRun) approval(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	var out models.PlaybookStepOutcome
	if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookOpenApproval, t.input(st)).Get(ctx, &out); err != nil {
		return t.failed(ctx, st, err)
	}
	if !out.Found {
		return pathExit, nil
	}
	if out.State == automation.ResultSkipped {
		return pathContinue, nil
	}
	decision := out.Decision
	if out.State == automation.ResultWaiting {
		d, err := t.router.wait(ctx, out.ResultID, *out.Deadline)
		if err != nil {
			return pathFailed, err
		}
		din := models.PlaybookDecisionInput{PlaybookStepInput: t.input(st), ResultID: out.ResultID, Decision: d, TimedOut: d == ""}
		if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookCloseApproval, din).Get(ctx, &out); err != nil {
			return t.failed(ctx, st, err)
		}
		decision = out.Decision
	}
	switch decision {
	case automation.DecisionApproved:
		return pathContinue, nil
	case automation.DecisionTimedOut:
		if st.OnTimeout == automation.OnTimeoutContinue {
			return pathContinue, nil
		}
	}
	return pathExit, nil
}

func (t *targetRun) branch(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	var out models.PlaybookStepOutcome
	if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookChooseBranch, t.input(st)).Get(ctx, &out); err != nil {
		return t.failed(ctx, st, err)
	}
	if !out.Found {
		return pathExit, nil
	}
	var chosen []*automation.Step
	for i, c := range st.Cases {
		if i == out.CaseIndex {
			chosen = c.Steps
		} else {
			for _, s := range c.Steps {
				t.skipTree(ctx, s, "branch_not_taken")
			}
		}
	}
	if out.CaseIndex == -1 {
		chosen = st.Default
	} else {
		for _, s := range st.Default {
			t.skipTree(ctx, s, "branch_not_taken")
		}
	}
	return t.group(ctx, &automation.Step{ID: st.ID, Type: automation.StepGroup, Mode: automation.ModeSequential, Steps: chosen})
}

func (t *targetRun) exit(ctx workflow.Context, st *automation.Step) (pathResult, error) {
	var out models.PlaybookStepOutcome
	if err := workflow.ExecuteActivity(playbookActivityCtx(ctx, 5), models.ActivityPlaybookCheckStep, t.input(st)).Get(ctx, &out); err != nil {
		return t.failed(ctx, st, err)
	}
	if !out.Found {
		return pathExit, nil
	}
	if !out.Eligible {
		return pathContinue, nil
	}
	t.record(ctx, st, automation.ResultSucceeded, pick(st.Reason != "", st.Reason, automation.ReasonExited), "")
	return pathExit, nil
}
