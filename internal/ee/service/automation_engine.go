package service

import (
	"context"
	"strings"

	"fmt"
	cerrors "github.com/cockroachdb/errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// AutomationEngine is the work Playbook workflows hand to activities: binding a run to its revision,
// selecting records, and doing each step for one record. Every method is safe to retry.
type AutomationEngine interface {
	BindRun(ctx context.Context, in models.PlaybookBindRunInput) (*models.PlaybookBindRunResult, error)
	SelectPage(ctx context.Context, in models.PlaybookSelectPageInput) (*models.PlaybookSelectPageResult, error)
	FinishRun(ctx context.Context, in models.PlaybookFinishRunInput) error

	CheckStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
	RecordStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
	ExecuteAction(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
	CompleteReview(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error)
	OpenApproval(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
	CloseApproval(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error)
	ResolveWait(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
	ChooseBranch(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error)
}

// DefaultReviewTimeout is how long a reviewed action waits for a decision when the step sets no timeout.
const DefaultReviewTimeout = 7 * 24 * time.Hour

type automationEngine struct {
	ServiceParams
	resources map[string]resourceAdapter
	actions   map[string]actionExecutor
}

// NewAutomationEngine builds the engine over the registered resources and actions.
func NewAutomationEngine(params ServiceParams) AutomationEngine {
	return &automationEngine{ServiceParams: params, resources: automationAdapters(params), actions: automationActions(params)}
}

func (s *automationEngine) adapter(resource string) (resourceAdapter, error) {
	a, ok := s.resources[resource]
	if !ok {
		return nil, ierr.NewErrorf("unsupported resource %q", resource).Mark(ierr.ErrValidation)
	}
	return a, nil
}

// ── runs ─────────────────────────────────────────────────────────────────────

func (s *automationEngine) BindRun(ctx context.Context, in models.PlaybookBindRunInput) (*models.PlaybookBindRunResult, error) {
	if in.RunID != "" {
		// An existing run continues with its pinned revision, even if the Playbook was paused or archived since.
		run, err := s.AutomationRepo.GetRun(ctx, in.RunID)
		if err != nil {
			return nil, err
		}
		return s.bound(ctx, run)
	}
	a, err := s.AutomationRepo.Get(ctx, in.AutomationID)
	if err != nil {
		return nil, err
	}
	skip := func(reason string) (*models.PlaybookBindRunResult, error) {
		return &models.PlaybookBindRunResult{Skip: true, SkipReason: reason}, nil
	}
	switch {
	case a.State == automation.StateArchived:
		return skip("The Playbook is archived.")
	case a.PublishedRevisionID == nil:
		return skip("The Playbook has no published version.")
	case a.State != automation.StateActive && in.TriggerType != automation.RunTriggerManual && in.TriggerType != automation.RunTriggerRerun:
		return skip("The Playbook is paused.")
	}

	run := &automation.Run{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_RUN),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		AutomationID:    a.ID,
		RevisionID:      *a.PublishedRevisionID,
		TriggerType:     in.TriggerType,
		OccurrenceKey:   in.OccurrenceKey,
		WorkflowID:      in.WorkflowID,
		RerunOf:         lo.EmptyableToPtr(in.RerunOf),
		RepeatEffects:   in.RepeatEffects,
		TargetID:        lo.EmptyableToPtr(in.TargetID),
		EvaluatedAt:     in.Now,
		ExecutionStatus: automation.ExecRunning,
		BusinessOutcome: automation.OutcomeRunning,
		StartedAt:       in.Now,
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	run, _, err = s.AutomationRepo.CreateRun(ctx, run)
	if err != nil {
		return nil, err
	}
	return s.bound(ctx, run)
}

// bound is a run with the revision it was first bound to, even if a newer one was published since.
func (s *automationEngine) bound(ctx context.Context, run *automation.Run) (*models.PlaybookBindRunResult, error) {
	rev, err := s.AutomationRepo.GetRevision(ctx, run.RevisionID)
	if err != nil {
		return nil, err
	}
	return &models.PlaybookBindRunResult{
		RunID:       run.ID,
		RevisionID:  rev.ID,
		Resource:    rev.Definition.Target.Resource,
		Steps:       rev.Definition.Steps,
		Settings:    rev.Definition.Settings.WithDefaults(),
		EvaluatedAt: run.EvaluatedAt,
		Finished:    run.ExecutionStatus != automation.ExecRunning,
	}, nil
}

func (s *automationEngine) SelectPage(ctx context.Context, in models.PlaybookSelectPageInput) (*models.PlaybookSelectPageResult, error) {
	run, err := s.AutomationRepo.GetRun(ctx, in.RunID)
	if err != nil {
		return nil, err
	}
	rev, err := s.AutomationRepo.GetRevision(ctx, run.RevisionID)
	if err != nil {
		return nil, err
	}
	ad, err := s.adapter(rev.Definition.Target.Resource)
	if err != nil {
		return nil, err
	}
	out := &models.PlaybookSelectPageResult{Matched: []string{}}
	if err := s.selectInto(ctx, in, run, rev, ad, out); err != nil {
		return nil, err
	}
	if run.ExecutionStatus == automation.ExecRunning {
		// Totals so far, so a run in progress shows them; absolute values keep a retried page from counting twice.
		run.EvaluatedCount, run.MatchedCount = in.Evaluated+out.Evaluated, in.Matched+len(out.Matched)
		if err := s.AutomationRepo.UpdateRun(ctx, run); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *automationEngine) selectInto(ctx context.Context, in models.PlaybookSelectPageInput, run *automation.Run, rev *automation.Revision, ad resourceAdapter, out *models.PlaybookSelectPageResult) error {
	if run.TargetID != nil {
		facts, found, err := ad.Load(ctx, *run.TargetID, run.EvaluatedAt)
		if err != nil {
			return err
		}
		out.Done, out.Scanned = true, 1
		if !found {
			return nil
		}
		out.Evaluated = 1
		ok, err := automation.Evaluate(rev.Definition.Target.Filter, facts)
		if err != nil {
			return ierr.WithError(err).WithHint("The Playbook's filter could not be evaluated").Mark(ierr.ErrValidation)
		}
		if ok {
			out.Matched = append(out.Matched, *run.TargetID)
		}
		return nil
	}
	page, err := ad.Page(ctx, in.Offset, in.Limit, run.EvaluatedAt)
	if err != nil {
		return err
	}
	out.Scanned = len(page)
	out.Done = len(page) < in.Limit
	for _, rec := range page {
		// Records created after the evaluation time belong to the next occurrence.
		if rec.CreatedAt.After(run.EvaluatedAt) {
			continue
		}
		out.Evaluated++
		ok, err := automation.Evaluate(rev.Definition.Target.Filter, rec.Facts)
		if err != nil {
			return ierr.WithError(err).WithHint("The Playbook's filter could not be evaluated").Mark(ierr.ErrValidation)
		}
		if ok {
			out.Matched = append(out.Matched, rec.ID)
		}
	}
	return nil
}

func (s *automationEngine) FinishRun(ctx context.Context, in models.PlaybookFinishRunInput) error {
	run, err := s.AutomationRepo.GetRun(ctx, in.RunID)
	if err != nil {
		return err
	}
	if run.ExecutionStatus != automation.ExecRunning {
		return nil
	}
	now := clock.Now()
	run.EvaluatedCount, run.MatchedCount, run.EndedAt = in.Evaluated, in.Matched, &now
	switch {
	case in.Cancelled:
		run.ExecutionStatus, run.BusinessOutcome = automation.ExecCancelled, automation.OutcomeFailed
		run.Error = lo.ToPtr("The run was cancelled.")
	case in.Error != "":
		run.ExecutionStatus, run.BusinessOutcome = automation.ExecFailed, automation.OutcomeFailed
		run.Error = lo.ToPtr(in.Error)
	default:
		run.ExecutionStatus = automation.ExecCompleted
		counts, err := s.AutomationRepo.CountResults(ctx, run.ID)
		if err != nil {
			return err
		}
		run.BusinessOutcome = businessOutcome(in.Matched, counts)
	}
	return s.AutomationRepo.UpdateRun(ctx, run)
}

// businessOutcome classifies a finished run: nothing matched, everything that acted succeeded, some failed,
// or nothing succeeded and something failed.
func businessOutcome(matched int, counts []automation.StepCount) string {
	if matched == 0 {
		return automation.OutcomeNoMatches
	}
	failed, succeeded := 0, 0
	for _, c := range counts {
		switch c.State {
		case automation.ResultFailed:
			failed += c.Count
		case automation.ResultSucceeded:
			succeeded += c.Count
		}
	}
	switch {
	case failed > 0 && succeeded > 0:
		return automation.OutcomePartialFailure
	case failed > 0:
		return automation.OutcomeFailed
	}
	return automation.OutcomeCompleted
}

// ── steps ────────────────────────────────────────────────────────────────────

func (s *automationEngine) newResult(ctx context.Context, in models.PlaybookStepInput, state string) *automation.StepResult {
	now := clock.Now()
	r := &automation.StepResult{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_STEP_RESULT),
		EnvironmentID: types.GetEnvironmentID(ctx),
		AutomationID:  in.AutomationID,
		RunID:         in.RunID,
		RevisionID:    in.RevisionID,
		StepID:        in.Step.ID,
		StepType:      in.Step.Type,
		TargetType:    in.Resource,
		TargetID:      in.TargetID,
		State:         state,
		StartedAt:     &now,
		ResultRef:     map[string]interface{}{},
		Output:        map[string]interface{}{},
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	if in.Step.Action != "" {
		r.Action = lo.ToPtr(in.Step.Action)
	}
	return r
}

func outcomeOf(r *automation.StepResult) *models.PlaybookStepOutcome {
	return &models.PlaybookStepOutcome{
		ResultID: r.ID, State: r.State, Reason: lo.FromPtr(r.Reason), Found: true, Eligible: true,
		Output: r.Output, Deadline: r.Deadline, Decision: lo.FromPtr(r.Decision),
	}
}

// finish moves a result to a final state, keeping the first final state if it already has one.
func (s *automationEngine) finish(ctx context.Context, r *automation.StepResult, state, reason, errMsg string) (*models.PlaybookStepOutcome, error) {
	if r.IsFinal() {
		return outcomeOf(r), nil
	}
	now := clock.Now()
	r.State, r.EndedAt = state, &now
	if reason != "" {
		r.Reason = lo.ToPtr(reason)
	}
	if errMsg != "" {
		r.Error = lo.ToPtr(errMsg)
	}
	if err := s.AutomationRepo.UpdateResult(ctx, r); err != nil {
		return nil, err
	}
	return outcomeOf(r), nil
}

// upsert records a result for the step and record, or returns the one already recorded.
func (s *automationEngine) upsert(ctx context.Context, in models.PlaybookStepInput, state string) (*automation.StepResult, error) {
	r, _, err := s.AutomationRepo.UpsertResult(ctx, s.newResult(ctx, in, state))
	return r, err
}

// gate reloads the record now and checks cond. It records why the step is skipped.
func (s *automationEngine) gate(ctx context.Context, in models.PlaybookStepInput, r *automation.StepResult, cond *automation.Expr) (automation.Facts, *models.PlaybookStepOutcome, error) {
	ad, err := s.adapter(in.Resource)
	if err != nil {
		return nil, nil, err
	}
	f, found, err := ad.Load(ctx, in.TargetID, clock.Now())
	if err != nil {
		return nil, nil, err
	}
	if !found {
		out, err := s.skip(ctx, in, r, automation.ReasonRecordNotFound)
		if out != nil {
			out.Found = false
		}
		return nil, out, err
	}
	ok, err := automation.Evaluate(cond, f)
	if err != nil {
		return nil, nil, ierr.WithError(err).WithHint("A step condition could not be evaluated").Mark(ierr.ErrValidation)
	}
	if !ok {
		out, err := s.skip(ctx, in, r, automation.ReasonConditionNotMet)
		if out != nil {
			out.Eligible = false
		}
		return nil, out, err
	}
	return f, nil, nil
}

func (s *automationEngine) skip(ctx context.Context, in models.PlaybookStepInput, r *automation.StepResult, reason string) (*models.PlaybookStepOutcome, error) {
	if r == nil {
		var err error
		if r, err = s.upsert(ctx, in, automation.ResultSkipped); err != nil {
			return nil, err
		}
	}
	out, err := s.finish(ctx, r, automation.ResultSkipped, reason, "")
	if err != nil {
		return nil, err
	}
	out.Eligible = false
	return out, nil
}

func (s *automationEngine) CheckStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	_, out, err := s.gate(ctx, in, nil, in.Step.When)
	if err != nil || out != nil {
		return out, err
	}
	return &models.PlaybookStepOutcome{Found: true, Eligible: true, CaseIndex: -2}, nil
}

func (s *automationEngine) RecordStep(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.upsert(ctx, in, in.State)
	if err != nil {
		return nil, err
	}
	switch in.State {
	case automation.ResultSucceeded, automation.ResultFailed, automation.ResultSkipped, automation.ResultCancelled:
		return s.finish(ctx, r, in.State, in.Reason, in.Error)
	}
	return outcomeOf(r), nil
}

// effectKey names the logical effect of an action on a record, independent of revision, run and attempt.
func effectKey(in models.PlaybookStepInput, spec automation.ActionSpec) string {
	key := fmt.Sprintf("%s:%s:%s", in.AutomationID, in.Step.ID, in.TargetID)
	if spec.Repeating {
		key += ":" + in.EvaluatedAt.UTC().Format("2006-01-02")
	}
	if in.RepeatEffects {
		key += ":rerun:" + in.RunID
	}
	return key
}

func (s *automationEngine) needsReview(ctx context.Context, spec automation.ActionSpec, policy string) (bool, error) {
	if !spec.SupportsReview {
		return false, nil
	}
	if policy == automation.ReviewRequire {
		return true, nil
	}
	// inherit and automatic_if_allowed both follow the company control; the control can only add review.
	return companyRequiresReview(ctx, s.ServiceParams)
}

// companyRequiresReview reads the company control that makes every customer message wait for a person.
func companyRequiresReview(ctx context.Context, p ServiceParams) (bool, error) {
	cfg, err := GetSetting[types.PlaybooksConfig](NewSettingsService(p).(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	return cfg.RequireReview, err
}

func (s *automationEngine) ExecuteAction(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	exec, ok := s.actions[in.Step.Action]
	if !ok {
		return nil, ierr.NewErrorf("unknown action %q", in.Step.Action).Mark(ierr.ErrValidation)
	}
	spec := exec.Spec()
	r, err := s.upsert(ctx, in, automation.ResultRunning)
	if err != nil {
		return nil, err
	}
	if r.IsFinal() || r.State == automation.ResultWaiting {
		return outcomeOf(r), nil
	}
	r.Attempts++
	facts, out, err := s.gate(ctx, in, r, in.Step.When)
	if err != nil || out != nil {
		return out, err
	}
	if pc, ok := exec.(prechecker); ok {
		if reason := pc.Precheck(facts); reason != "" {
			return s.finish(ctx, r, automation.ResultSkipped, reason, "")
		}
	}
	key := effectKey(in, spec)
	if done, err := s.alreadyDone(ctx, r, key); err != nil || done != nil {
		return done, err
	}
	review, err := s.needsReview(ctx, spec, in.Step.Review)
	if err != nil {
		return nil, err
	}
	if review {
		return s.openReview(ctx, in, r, key, facts)
	}
	return s.perform(ctx, in, r, exec, key, facts, lo.FromPtr(r.StartedAt))
}

// alreadyDone claims key for r; when another result already holds it, r is skipped as already done.
func (s *automationEngine) alreadyDone(ctx context.Context, r *automation.StepResult, key string) (*models.PlaybookStepOutcome, error) {
	if lo.FromPtr(r.EffectKey) == key {
		return nil, nil
	}
	err := s.AutomationRepo.ClaimEffect(ctx, r.ID, key)
	if err == nil {
		r.EffectKey = lo.ToPtr(key)
		return nil, nil
	}
	if !ierr.IsAlreadyExists(err) {
		return nil, err
	}
	prior, ferr := s.AutomationRepo.FindEffect(ctx, key)
	if ferr != nil {
		return nil, ferr
	}
	r.Output = prior.Output
	r.ResultRef = lo.Assign(map[string]interface{}{"done_by_result_id": prior.ID}, prior.ResultRef)
	return s.finish(ctx, r, automation.ResultSkipped, automation.ReasonAlreadyDone, "")
}

func (s *automationEngine) openReview(ctx context.Context, in models.PlaybookStepInput, r *automation.StepResult, key string, facts automation.Facts) (*models.PlaybookStepOutcome, error) {
	timeout := DefaultReviewTimeout
	if in.Step.Timeout != "" {
		if d, err := automation.ParseDuration(in.Step.Timeout); err == nil {
			timeout = d
		}
	}
	deadline := clock.Now().Add(timeout)
	title := automation.Render(automation.InputString(in.Step.Inputs, "subject"), facts, in.Outputs)
	r.State, r.Reason, r.Deadline, r.Title = automation.ResultWaiting, lo.ToPtr(automation.ReasonAwaitingReview), &deadline, lo.ToPtr(title)
	r.Output = map[string]interface{}{
		"preview_subject": title,
		"preview_body":    automation.Render(automation.InputString(in.Step.Inputs, "body"), facts, in.Outputs),
	}
	if err := s.AutomationRepo.UpdateResult(ctx, r); err != nil {
		return nil, err
	}
	return outcomeOf(r), nil
}

// perform runs the action's effect through its owning service and records what happened.
func (s *automationEngine) perform(ctx context.Context, in models.PlaybookStepInput, r *automation.StepResult, exec actionExecutor, key string, facts automation.Facts, approvedAt time.Time) (*models.PlaybookStepOutcome, error) {
	eff, err := exec.Execute(ctx, actionRun{
		Step: in.Step, Resource: in.Resource, TargetID: in.TargetID, Facts: facts, Outputs: in.Outputs,
		ResultID: r.ID, EffectKey: key, ApprovedAt: approvedAt,
	})
	if err != nil {
		if permanent(err) {
			return s.finish(ctx, r, automation.ResultFailed, "", errorText(err))
		}
		r.Error = lo.ToPtr(errorText(err))
		if uerr := s.AutomationRepo.UpdateResult(ctx, r); uerr != nil {
			s.Logger.Error(ctx, "failed to record a playbook step attempt", "error", uerr, "result_id", r.ID)
		}
		return nil, err
	}
	if eff.SkipReason != "" {
		return s.finish(ctx, r, automation.ResultSkipped, eff.SkipReason, "")
	}
	r.Outcome, r.ResultRef, r.Output, r.Error = lo.ToPtr(eff.Outcome), eff.Ref, eff.Output, nil
	return s.finish(ctx, r, automation.ResultSucceeded, "", "")
}

// permanent errors will not succeed on retry: invalid input, a missing record, or an operation the
// owning service refuses.
func permanent(err error) bool {
	return ierr.IsValidation(err) || ierr.IsNotFound(err) || ierr.IsInvalidOperation(err) ||
		ierr.IsAlreadyExists(err) || ierr.IsPermissionDenied(err) || ierr.IsVersionConflict(err)
}

func errorText(err error) string {
	if hint := strings.TrimSpace(cerrors.FlattenHints(err)); hint != "" {
		return hint
	}
	return err.Error()
}

func (s *automationEngine) decide(ctx context.Context, in models.PlaybookDecisionInput) (*automation.StepResult, error) {
	if in.TimedOut {
		r, err := s.AutomationRepo.DecideApproval(ctx, in.ResultID, automation.DecisionTimedOut, nil, nil, clock.Now())
		if err == nil || ierr.IsVersionConflict(err) {
			// A conflict means a person decided first; their decision stands.
			return r, nil
		}
		return nil, err
	}
	return s.AutomationRepo.GetResult(ctx, in.ResultID)
}

func (s *automationEngine) CompleteReview(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.decide(ctx, in)
	if err != nil {
		return nil, err
	}
	if r.IsFinal() {
		return outcomeOf(r), nil
	}
	switch lo.FromPtr(r.Decision) {
	case automation.DecisionApproved:
	case automation.DecisionRejected:
		return s.finish(ctx, r, automation.ResultSkipped, automation.ReasonRejected, "")
	case automation.DecisionTimedOut:
		return s.finish(ctx, r, automation.ResultSkipped, automation.ReasonTimedOut, "")
	default:
		return outcomeOf(r), nil
	}
	exec, ok := s.actions[in.Step.Action]
	if !ok {
		return nil, ierr.NewErrorf("unknown action %q", in.Step.Action).Mark(ierr.ErrValidation)
	}
	r.State = automation.ResultRunning
	r.Reason = lo.ToPtr(automation.ReasonApproved)
	r.Attempts++
	// The record may have changed while the review waited; reload it before acting. The step's condition is not
	// checked again (a day-1 reminder approved the next day is still the day-1 reminder); the action re-checks
	// that its effect still applies, for example that the invoice is still owed.
	facts, out, err := s.gate(ctx, in.PlaybookStepInput, r, nil)
	if err != nil || out != nil {
		return out, err
	}
	return s.perform(ctx, in.PlaybookStepInput, r, exec, lo.FromPtr(r.EffectKey), facts, lo.FromPtr(r.DecidedAt))
}

func (s *automationEngine) OpenApproval(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.upsert(ctx, in, automation.ResultWaiting)
	if err != nil {
		return nil, err
	}
	if r.IsFinal() || r.Deadline != nil {
		return outcomeOf(r), nil
	}
	facts, out, err := s.gate(ctx, in, r, in.Step.When)
	if err != nil || out != nil {
		return out, err
	}
	d, err := automation.ParseDuration(in.Step.Timeout)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The approval timeout is invalid").Mark(ierr.ErrValidation)
	}
	deadline := clock.Now().Add(d)
	r.State, r.Deadline = automation.ResultWaiting, &deadline
	r.Title = lo.ToPtr(automation.Render(in.Step.Title, facts, in.Outputs))
	if err := s.AutomationRepo.UpdateResult(ctx, r); err != nil {
		return nil, err
	}
	return outcomeOf(r), nil
}

func (s *automationEngine) CloseApproval(ctx context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.decide(ctx, in)
	if err != nil {
		return nil, err
	}
	decision := lo.FromPtr(r.Decision)
	if decision == "" {
		return outcomeOf(r), nil
	}
	r.Outcome = lo.ToPtr(decision)
	if r.IsFinal() {
		return outcomeOf(r), nil
	}
	out, err := s.finish(ctx, r, automation.ResultSucceeded, decision, "")
	if err != nil {
		return nil, err
	}
	out.Decision = decision
	return out, nil
}

func (s *automationEngine) ResolveWait(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.upsert(ctx, in, automation.ResultWaiting)
	if err != nil {
		return nil, err
	}
	if r.IsFinal() {
		return outcomeOf(r), nil
	}
	if raw, ok := r.Output["until"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			out := outcomeOf(r)
			out.Until = &t
			return out, nil
		}
	}
	var until time.Time
	switch {
	case in.Step.Duration != "":
		d, err := automation.ParseDuration(in.Step.Duration)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("The wait duration is invalid").Mark(ierr.ErrValidation)
		}
		until = lo.FromPtr(r.StartedAt).Add(d)
	case in.Step.Until != nil:
		facts, out, err := s.gate(ctx, in, r, nil)
		if err != nil || out != nil {
			return out, err
		}
		t, ok := facts[in.Step.Until.Field].(time.Time)
		if !ok {
			return s.skip(ctx, in, r, automation.ReasonConditionNotMet)
		}
		if in.Step.Until.Offset != "" {
			d, err := automation.ParseDuration(in.Step.Until.Offset)
			if err != nil {
				return nil, ierr.WithError(err).WithHint("The wait offset is invalid").Mark(ierr.ErrValidation)
			}
			t = t.Add(d)
		}
		until = t
	default:
		return s.skip(ctx, in, r, automation.ReasonConditionNotMet)
	}
	r.State = automation.ResultWaiting
	r.Output = map[string]interface{}{"until": until.UTC().Format(time.RFC3339Nano)}
	if err := s.AutomationRepo.UpdateResult(ctx, r); err != nil {
		return nil, err
	}
	out := outcomeOf(r)
	out.Until = &until
	return out, nil
}

func (s *automationEngine) ChooseBranch(ctx context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
	r, err := s.upsert(ctx, in, automation.ResultRunning)
	if err != nil {
		return nil, err
	}
	if r.IsFinal() {
		out := outcomeOf(r)
		out.CaseIndex = caseIndexOf(r)
		return out, nil
	}
	facts, out, err := s.gate(ctx, in, r, in.Step.When)
	if err != nil || out != nil {
		if out != nil {
			out.CaseIndex = -2
		}
		return out, err
	}
	idx := -2
	for i, c := range in.Step.Cases {
		ok, err := automation.Evaluate(c.When, facts)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("A branch condition could not be evaluated").Mark(ierr.ErrValidation)
		}
		if ok {
			idx = i
			break
		}
	}
	if idx == -2 && len(in.Step.Default) > 0 {
		idx = -1
	}
	r.Output = map[string]interface{}{"case": idx}
	reason := "case_" + fmt.Sprint(idx)
	switch idx {
	case -1:
		reason = "default"
	case -2:
		reason = "no_case_matched"
	}
	out, err = s.finish(ctx, r, automation.ResultSucceeded, reason, "")
	if err != nil {
		return nil, err
	}
	out.CaseIndex = idx
	return out, nil
}

func caseIndexOf(r *automation.StepResult) int {
	switch v := r.Output["case"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return -2
}
