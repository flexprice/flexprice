package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

// playbookFixture reuses the collections fixture (tenant, email setup, invoices, customers) and adds Playbooks.
type playbookFixture struct {
	*reminderFixture
	repo   *testutil.InMemoryAutomationStore
	svc    AutomationService
	engine AutomationEngine
	ctx    context.Context
}

func newPlaybookFixture(t *testing.T) *playbookFixture {
	t.Helper()
	ctx := types.SetUserID(reminderCtxFor("tenant_pb", "env_pb"), "user_pb")
	f := &playbookFixture{reminderFixture: newReminderFixture(t, ctx), repo: testutil.NewInMemoryAutomationStore(), ctx: ctx}
	f.rebuild()
	f.setReview(t, false)
	return f
}

func (f *playbookFixture) rebuild() {
	p := f.params(f.reminders)
	p.AutomationRepo = f.repo
	f.svc = NewAutomationService(p, nil)
	f.engine = NewAutomationEngine(p)
}

func (f *playbookFixture) setReview(t *testing.T, require_ bool) {
	t.Helper()
	_ = f.settings.DeleteByKey(f.ctx, types.SettingKeyPlaybooksConfig)
	require.NoError(t, f.settings.Create(f.ctx, &settings.Setting{
		ID: types.GenerateUUIDWithPrefix("setting"), Key: types.SettingKeyPlaybooksConfig, Value: map[string]interface{}{"require_review": require_},
		EnvironmentID: types.GetEnvironmentID(f.ctx), BaseModel: types.GetDefaultBaseModel(f.ctx),
	}))
}

func definition(t *testing.T, src string) *automation.Definition {
	t.Helper()
	var d automation.Definition
	require.NoError(t, json.Unmarshal([]byte(src), &d))
	return &d
}

const dailyReminders = `{
  "trigger": {"type": "schedule", "schedule": {"frequency": "daily", "local_time": "09:00", "timezone": "UTC"}},
  "target": {"resource": "invoice", "filter": {"field": "invoice.amount_remaining", "op": "gt", "value": {"amount": "1000", "currency": "USD"}}},
  "steps": {"id": "root", "type": "group", "mode": "parallel", "steps": [
    {"id": "day_1", "type": "action", "action": "send_invoice_reminder", "when": {"field": "invoice.days_overdue", "op": "eq", "value": 1},
     "inputs": {"subject": "A reminder about {{invoice.number}}", "body": "Hello {{invoice.customer.name}}"}},
    {"id": "day_7", "type": "action", "action": "send_invoice_reminder", "when": {"field": "invoice.days_overdue", "op": "eq", "value": 7},
     "inputs": {"subject": "{{invoice.number}} is a week overdue", "body": "Please pay {{invoice.amount_remaining}}."}}]}}`

func (f *playbookFixture) published(t *testing.T, src string) *dto.AutomationResponse {
	t.Helper()
	created, err := f.svc.Create(f.ctx, &dto.CreateAutomationRequest{Name: "High-value reminders", Definition: definition(t, src)})
	require.NoError(t, err)
	out, err := f.svc.Publish(f.ctx, created.ID, &dto.VersionedRequest{ExpectedVersion: created.Version})
	require.NoError(t, err)
	return out
}

func TestPlaybookDraftAndPublish(t *testing.T) {
	f := newPlaybookFixture(t)
	created, err := f.svc.Create(f.ctx, &dto.CreateAutomationRequest{Name: "Reminders", Definition: definition(t, `{"target": {"resource": "invoice"}}`)})
	require.NoError(t, err, "a draft may be incomplete")
	require.Equal(t, automation.StateDraft, created.State)
	require.NotEmpty(t, created.Issues, "publishing problems are listed up front")

	_, err = f.svc.Publish(f.ctx, created.ID, &dto.VersionedRequest{ExpectedVersion: created.Version})
	requireKind(t, err, ierr.ErrValidation)

	saved, err := f.svc.SaveDraft(f.ctx, created.ID, &dto.SaveDraftRequest{ExpectedVersion: created.Version, Name: "Reminders", Definition: definition(t, dailyReminders)})
	require.NoError(t, err)
	require.Empty(t, saved.Issues)
	_, err = f.svc.SaveDraft(f.ctx, created.ID, &dto.SaveDraftRequest{ExpectedVersion: created.Version, Name: "Stale", Definition: definition(t, dailyReminders)})
	requireKind(t, err, ierr.ErrVersionConflict)

	live, err := f.svc.Publish(f.ctx, created.ID, &dto.VersionedRequest{ExpectedVersion: saved.Version})
	require.NoError(t, err)
	require.Equal(t, automation.StateActive, live.State)
	require.Nil(t, live.Draft)
	require.Equal(t, automation.RevisionPublished, live.Published.State)
	first := live.Published.ID

	// Editing after publication makes a separate draft; the published version does not change.
	edit := definition(t, dailyReminders)
	edit.Steps.Steps = edit.Steps.Steps[:1]
	edited, err := f.svc.SaveDraft(f.ctx, created.ID, &dto.SaveDraftRequest{ExpectedVersion: live.Version, Name: "Reminders v2", Definition: edit})
	require.NoError(t, err)
	require.Equal(t, first, edited.Published.ID)
	require.Len(t, edited.Published.Definition.Steps.Steps, 2)
	require.Equal(t, 2, edited.Draft.RevisionNumber)
	require.Equal(t, "Reminders", edited.Name, "the list keeps the published name until the draft is published")

	// The resource of a Playbook is fixed.
	other := definition(t, `{"target": {"resource": "customer"}}`)
	_, err = f.svc.SaveDraft(f.ctx, created.ID, &dto.SaveDraftRequest{ExpectedVersion: edited.Version, Name: "x", Definition: other})
	requireKind(t, err, ierr.ErrValidation)

	again, err := f.svc.Publish(f.ctx, created.ID, &dto.VersionedRequest{ExpectedVersion: edited.Version})
	require.NoError(t, err)
	require.Equal(t, "Reminders v2", again.Name)
	old, err := f.repo.GetRevision(f.ctx, first)
	require.NoError(t, err)
	require.Equal(t, automation.RevisionSuperseded, old.State)

	// Restoring an earlier version creates a draft for review; it does not publish.
	restored, err := f.svc.RestoreRevision(f.ctx, created.ID, first, &dto.VersionedRequest{ExpectedVersion: again.Version})
	require.NoError(t, err)
	require.Equal(t, again.Published.ID, restored.Published.ID)
	require.Len(t, restored.Draft.Definition.Steps.Steps, 2)
	discarded, err := f.svc.DiscardDraft(f.ctx, created.ID, &dto.VersionedRequest{ExpectedVersion: restored.Version})
	require.NoError(t, err)
	require.Nil(t, discarded.Draft)
}

func TestPlaybookLifecycle(t *testing.T) {
	f := newPlaybookFixture(t)
	live := f.published(t, dailyReminders)
	_, err := f.svc.Resume(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: live.Version})
	requireKind(t, err, ierr.ErrInvalidOperation)
	paused, err := f.svc.Pause(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: live.Version})
	require.NoError(t, err)
	require.Equal(t, automation.StatePaused, paused.State)

	// A paused Playbook's scheduled fire does nothing; a deliberate manual run still may.
	bound, err := f.engine.BindRun(f.ctx, models.PlaybookBindRunInput{AutomationID: live.ID, TriggerType: automation.RunTriggerSchedule, OccurrenceKey: "s1", Now: clock.Now()})
	require.NoError(t, err)
	require.True(t, bound.Skip)

	resumed, err := f.svc.Resume(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: paused.Version})
	require.NoError(t, err)
	archived, err := f.svc.Archive(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: resumed.Version})
	require.NoError(t, err)
	require.Equal(t, automation.StateArchived, archived.State)
	_, err = f.svc.SaveDraft(f.ctx, live.ID, &dto.SaveDraftRequest{ExpectedVersion: archived.Version, Name: "x", Definition: definition(t, dailyReminders)})
	requireKind(t, err, ierr.ErrInvalidOperation)
}

func (f *playbookFixture) bind(t *testing.T, id, occurrence string) *models.PlaybookBindRunResult {
	t.Helper()
	b, err := f.engine.BindRun(f.ctx, models.PlaybookBindRunInput{AutomationID: id, TriggerType: automation.RunTriggerSchedule, OccurrenceKey: occurrence, Now: clock.Now()})
	require.NoError(t, err)
	require.False(t, b.Skip, b.SkipReason)
	return b
}

func (f *playbookFixture) step(b *models.PlaybookBindRunResult, automationID, target, stepID string) models.PlaybookStepInput {
	return models.PlaybookStepInput{
		AutomationID: automationID, RunID: b.RunID, RevisionID: b.RevisionID, Resource: b.Resource, TargetID: target,
		Step: b.Steps.Find(stepID), EvaluatedAt: b.EvaluatedAt,
	}
}

// PRD monitoring example in miniature: evaluated vs matched, and day checks independent per invoice.
func TestPlaybookSelectionAndIndependentSteps(t *testing.T) {
	f := newPlaybookFixture(t)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day1", "cus_a", 5000, 1)
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	f.overdue(t, f.ctx, "inv_small", "cus_a", 500, 7) // below the filter
	live := f.published(t, dailyReminders)

	b := f.bind(t, live.ID, "s1")
	page, err := f.engine.SelectPage(f.ctx, models.PlaybookSelectPageInput{RunID: b.RunID, Limit: 200})
	require.NoError(t, err)
	require.True(t, page.Done)
	require.Equal(t, 3, page.Evaluated)
	require.ElementsMatch(t, []string{"inv_day1", "inv_day7"}, page.Matched)

	// Day 7 acts on the 7-day invoice without any day-1 reminder having been sent for it.
	out, err := f.engine.ExecuteAction(f.ctx, f.step(b, live.ID, "inv_day7", "day_1"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultSkipped, out.State)
	require.Equal(t, automation.ReasonConditionNotMet, out.Reason)
	out, err = f.engine.ExecuteAction(f.ctx, f.step(b, live.ID, "inv_day7", "day_7"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultSucceeded, out.State)
	emails := f.emails(t, f.ctx, "inv_day7")
	require.Len(t, emails, 1)
	require.Equal(t, types.EmailDeliveryStatusQueued, emails[0].DeliveryStatus)
	require.Equal(t, "INV-inv_day7 is a week overdue", emails[0].Subject)

	// A retry of the same step returns the recorded result and queues nothing more.
	again, err := f.engine.ExecuteAction(f.ctx, f.step(b, live.ID, "inv_day7", "day_7"))
	require.NoError(t, err)
	require.Equal(t, out.ResultID, again.ResultID)
	require.Len(t, f.emails(t, f.ctx, "inv_day7"), 1)

	// A second evaluation the same day sees the effect already done; it never sends twice.
	b2 := f.bind(t, live.ID, "s2")
	dup, err := f.engine.ExecuteAction(f.ctx, f.step(b2, live.ID, "inv_day7", "day_7"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultSkipped, dup.State)
	require.Equal(t, automation.ReasonAlreadyDone, dup.Reason)
	require.Len(t, f.emails(t, f.ctx, "inv_day7"), 1)

	require.NoError(t, f.engine.FinishRun(f.ctx, models.PlaybookFinishRunInput{RunID: b.RunID, Evaluated: 3, Matched: 2}))
	run, err := f.svc.GetRun(f.ctx, b.RunID)
	require.NoError(t, err)
	require.Equal(t, automation.ExecCompleted, run.ExecutionStatus)
	require.Equal(t, automation.OutcomeCompleted, run.BusinessOutcome)
	require.Equal(t, 3, run.EvaluatedCount)
	require.Equal(t, 2, run.MatchedCount)
	require.Equal(t, "day_1", run.Steps[0].StepID, "steps are listed in configured order")
}

// A settled invoice is re-checked before the effect and skipped; nothing is sent. With review required it is
// skipped before anyone is asked to review it.
func TestPlaybookRechecksBeforeEffect(t *testing.T) {
	for _, review := range []bool{false, true} {
		t.Run(fmt.Sprintf("review=%v", review), func(t *testing.T) { rechecksBeforeEffect(t, review) })
	}
}

func rechecksBeforeEffect(t *testing.T, review bool) {
	f := newPlaybookFixture(t)
	f.setReview(t, review)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	live := f.published(t, dailyReminders)
	b := f.bind(t, live.ID, "s1")
	f.pay(t, f.ctx, "inv_day7")

	out, err := f.engine.ExecuteAction(f.ctx, f.step(b, live.ID, "inv_day7", "day_7"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultSkipped, out.State)
	require.Equal(t, "settled", out.Reason)
	require.Empty(t, f.emails(t, f.ctx, "inv_day7"))
}

// Company control requires review: the reminder waits; the first decision wins; approval sends once.
func TestPlaybookReviewAndDecision(t *testing.T) {
	f := newPlaybookFixture(t)
	f.setReview(t, true)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	live := f.published(t, dailyReminders)
	b := f.bind(t, live.ID, "s1")
	in := f.step(b, live.ID, "inv_day7", "day_7")

	out, err := f.engine.ExecuteAction(f.ctx, in)
	require.NoError(t, err)
	require.Equal(t, automation.ResultWaiting, out.State)
	require.NotNil(t, out.Deadline)
	require.Empty(t, f.emails(t, f.ctx, "inv_day7"), "nothing is sent before approval")

	waiting, err := f.svc.ListResults(f.ctx, automation.ResultFilter{States: []string{automation.ResultWaiting}})
	require.NoError(t, err)
	require.Equal(t, 1, waiting.Total)
	require.Equal(t, "INV-inv_day7 is a week overdue", lo.FromPtr(waiting.Items[0].Title))

	_, err = f.svc.Decide(f.ctx, out.ResultID, &dto.DecideRequest{Decision: automation.DecisionApproved})
	require.NoError(t, err)
	_, err = f.svc.Decide(f.ctx, out.ResultID, &dto.DecideRequest{Decision: automation.DecisionRejected})
	requireKind(t, err, ierr.ErrVersionConflict)
	inbox, err := f.svc.ListResults(f.ctx, automation.ResultFilter{States: []string{automation.ResultWaiting}, AwaitingDecision: true})
	require.NoError(t, err)
	require.Zero(t, inbox.Total, "a decided review leaves the inbox before its workflow picks it up")

	done, err := f.engine.CompleteReview(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: in, ResultID: out.ResultID})
	require.NoError(t, err)
	require.Equal(t, automation.ResultSucceeded, done.State)
	require.Equal(t, automation.ReasonApproved, done.Reason, "a sent reminder no longer reads as waiting for review")
	require.Len(t, f.emails(t, f.ctx, "inv_day7"), 1)
	waiting, err = f.svc.ListResults(f.ctx, automation.ResultFilter{States: []string{automation.ResultWaiting}, AwaitingDecision: true})
	require.NoError(t, err)
	require.Zero(t, waiting.Total)

	// A timeout arriving after the decision changes nothing.
	late, err := f.engine.CompleteReview(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: in, ResultID: out.ResultID, TimedOut: true})
	require.NoError(t, err)
	require.Equal(t, automation.ResultSucceeded, late.State)
	require.Len(t, f.emails(t, f.ctx, "inv_day7"), 1)
}

func TestPlaybookReviewRejectedOrTimedOutSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision string
		reason   string
	}{{"rejected", automation.DecisionRejected, automation.ReasonRejected}, {"timed out", "", automation.ReasonTimedOut}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybookFixture(t)
			f.setReview(t, true)
			f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
			f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
			live := f.published(t, dailyReminders)
			b := f.bind(t, live.ID, "s1")
			in := f.step(b, live.ID, "inv_day7", "day_7")
			out, err := f.engine.ExecuteAction(f.ctx, in)
			require.NoError(t, err)
			if tc.decision != "" {
				_, err = f.svc.Decide(f.ctx, out.ResultID, &dto.DecideRequest{Decision: tc.decision})
				require.NoError(t, err)
			}
			done, err := f.engine.CompleteReview(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: in, ResultID: out.ResultID, TimedOut: tc.decision == ""})
			require.NoError(t, err)
			require.Equal(t, automation.ResultSkipped, done.State)
			require.Equal(t, tc.reason, done.Reason)
			require.Empty(t, f.emails(t, f.ctx, "inv_day7"))
		})
	}
}

// A run keeps the revision it was bound to, even after a newer one is published.
func TestPlaybookRunKeepsItsRevision(t *testing.T) {
	f := newPlaybookFixture(t)
	live := f.published(t, dailyReminders)
	b := f.bind(t, live.ID, "s1")
	edit := definition(t, dailyReminders)
	edit.Steps.Steps = edit.Steps.Steps[:1]
	d, err := f.svc.SaveDraft(f.ctx, live.ID, &dto.SaveDraftRequest{ExpectedVersion: live.Version, Name: "v2", Definition: edit})
	require.NoError(t, err)
	_, err = f.svc.Publish(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: d.Version})
	require.NoError(t, err)
	recovered := f.bind(t, live.ID, "s1")
	require.Equal(t, b.RunID, recovered.RunID)
	require.Equal(t, b.RevisionID, recovered.RevisionID)
	require.Len(t, recovered.Steps.Steps, 2)
	fresh := f.bind(t, live.ID, "s2")
	require.NotEqual(t, b.RevisionID, fresh.RevisionID)
	require.Len(t, fresh.Steps.Steps, 1)
}

// Preview evaluates without effects: counts, step decisions and a sample, and nothing is recorded or sent.
func TestPlaybookPreviewHasNoEffects(t *testing.T) {
	f := newPlaybookFixture(t)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day1", "cus_a", 5000, 1)
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	f.overdue(t, f.ctx, "inv_small", "cus_a", 500, 7)
	created, err := f.svc.Create(f.ctx, &dto.CreateAutomationRequest{Name: "Preview", Definition: definition(t, dailyReminders)})
	require.NoError(t, err)
	p, err := f.svc.Preview(f.ctx, created.ID, &dto.PreviewAutomationRequest{})
	require.NoError(t, err)
	require.Equal(t, 3, p.Evaluated)
	require.Equal(t, 2, p.Matched)
	require.Equal(t, map[string]int{"day_1": 1, "day_7": 1}, p.StepMatches)
	require.Len(t, p.NonMatches, 1)
	_, total, err := f.repo.ListResults(f.ctx, automation.ResultFilter{})
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, f.emails(t, f.ctx, "inv_day7"))
}

// Branch, wait and approval steps record their own results.
func TestPlaybookBranchWaitApproval(t *testing.T) {
	f := newPlaybookFixture(t)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	live := f.published(t, `{
	  "trigger": {"type": "manual"},
	  "target": {"resource": "invoice"},
	  "steps": {"id": "root", "type": "group", "mode": "sequential", "steps": [
	    {"id": "wait_3d", "type": "wait", "duration": "P3D"},
	    {"id": "approve", "type": "approval", "title": "Escalate {{invoice.number}}?", "timeout": "P2D"},
	    {"id": "by_amount", "type": "branch", "cases": [
	      {"when": {"field": "invoice.amount_remaining", "op": "gt", "value": {"amount": "10000", "currency": "USD"}},
	       "steps": [{"id": "big", "type": "exit", "reason": "big"}]},
	      {"when": {"field": "invoice.amount_remaining", "op": "gt", "value": {"amount": "1000", "currency": "USD"}},
	       "steps": [{"id": "mid", "type": "action", "action": "notify_team", "inputs": {"to": "ar@flex.test", "subject": "s", "body": "b"}}]}]}]}}`)
	b := f.bind(t, live.ID, "m1")

	w, err := f.engine.ResolveWait(f.ctx, f.step(b, live.ID, "inv_day7", "wait_3d"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultWaiting, w.State)
	require.WithinDuration(t, clock.Now().Add(72*time.Hour), *w.Until, time.Minute)
	w2, err := f.engine.ResolveWait(f.ctx, f.step(b, live.ID, "inv_day7", "wait_3d"))
	require.NoError(t, err)
	require.Equal(t, w.Until.UTC(), w2.Until.UTC(), "a retried wait keeps its end time")

	a, err := f.engine.OpenApproval(f.ctx, f.step(b, live.ID, "inv_day7", "approve"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultWaiting, a.State)
	stored, err := f.repo.GetResult(f.ctx, a.ResultID)
	require.NoError(t, err)
	require.Equal(t, "Escalate INV-inv_day7?", lo.FromPtr(stored.Title))
	_, err = f.svc.Decide(f.ctx, a.ResultID, &dto.DecideRequest{Decision: automation.DecisionApproved})
	require.NoError(t, err)
	closed, err := f.engine.CloseApproval(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: f.step(b, live.ID, "inv_day7", "approve"), ResultID: a.ResultID})
	require.NoError(t, err)
	require.Equal(t, automation.DecisionApproved, closed.Decision)

	br, err := f.engine.ChooseBranch(f.ctx, f.step(b, live.ID, "inv_day7", "by_amount"))
	require.NoError(t, err)
	require.Equal(t, 1, br.CaseIndex, "7,000 is not above 10,000 but is above 1,000")
}

// An event starts a run for that one record, once per event.
func TestPlaybookEventTriggerTargetsOneRecord(t *testing.T) {
	f := newPlaybookFixture(t)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	f.overdue(t, f.ctx, "inv_other", "cus_a", 7000, 7)
	live := f.published(t, `{"trigger": {"type": "event", "event": "invoice.payment.overdue"}, "target": {"resource": "invoice"},
	  "steps": {"id": "n", "type": "action", "action": "notify_team", "inputs": {"to": "ar@flex.test", "subject": "Overdue {{invoice.number}}", "body": "Look"}}}`)
	require.Equal(t, "invoice.payment.overdue", lo.FromPtr(live.TriggerEvent))
	b, err := f.engine.BindRun(f.ctx, models.PlaybookBindRunInput{AutomationID: live.ID, TriggerType: automation.RunTriggerEvent, OccurrenceKey: "event-evt_1", TargetID: "inv_day7", Now: clock.Now()})
	require.NoError(t, err)
	page, err := f.engine.SelectPage(f.ctx, models.PlaybookSelectPageInput{RunID: b.RunID, Limit: 200})
	require.NoError(t, err)
	require.Equal(t, []string{"inv_day7"}, page.Matched)
	require.Equal(t, 1, page.Evaluated)
	out, err := f.engine.ExecuteAction(f.ctx, f.step(b, live.ID, "inv_day7", "n"))
	require.NoError(t, err)
	require.Equal(t, automation.ResultSucceeded, out.State)
	logs := f.emails(t, f.ctx, "inv_day7")
	require.Len(t, logs, 1)
	require.Equal(t, types.EmailTemplatePlaybookMessage, logs[0].TemplateKey)
	require.Equal(t, []string{"ar@flex.test"}, logs[0].ToAddresses)
}

func TestPlaybookCatalog(t *testing.T) {
	f := newPlaybookFixture(t)
	cat, err := f.svc.Catalog(f.ctx)
	require.NoError(t, err)
	require.Len(t, cat.Resources, 3)
	names := lo.Map(cat.Actions, func(a dto.CatalogAction, _ int) string { return a.Name })
	require.ElementsMatch(t, []string{"create_subscription", "create_wallet", "notify_team", "send_email", "send_invoice_reminder", "update_metadata"}, names)
	for _, a := range cat.Actions {
		require.True(t, a.Available, a.Name)
	}
	f.withEmail(t, f.ctx, emailSetup{provider: false, enabled: true, replyTo: "billing@flex.test"})
	f.rebuild()
	cat, err = f.svc.Catalog(f.ctx)
	require.NoError(t, err)
	reminder, _ := lo.Find(cat.Actions, func(a dto.CatalogAction) bool { return a.Name == ActionSendInvoiceReminder })
	require.False(t, reminder.Available)
	require.NotEmpty(t, reminder.UnavailableReason)
}

// A rejected review does not count as sent: a later run asks again. An approval given after the day changed
// still sends the reminder it approved, because the step's day condition is not checked again.
func TestPlaybookReviewAfterRejectionAndAcrossDays(t *testing.T) {
	f := newPlaybookFixture(t)
	f.setReview(t, true)
	f.customer(t, f.ctx, "cus_a", "Acme", "ap@acme.test")
	f.overdue(t, f.ctx, "inv_day7", "cus_a", 7000, 7)
	live := f.published(t, dailyReminders)

	in := f.step(f.bind(t, live.ID, "s1"), live.ID, "inv_day7", "day_7")
	out, err := f.engine.ExecuteAction(f.ctx, in)
	require.NoError(t, err)
	_, err = f.svc.Decide(f.ctx, out.ResultID, &dto.DecideRequest{Decision: automation.DecisionRejected})
	require.NoError(t, err)
	done, err := f.engine.CompleteReview(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: in, ResultID: out.ResultID})
	require.NoError(t, err)
	require.Equal(t, automation.ReasonRejected, done.Reason)

	in = f.step(f.bind(t, live.ID, "s2"), live.ID, "inv_day7", "day_7")
	out, err = f.engine.ExecuteAction(f.ctx, in)
	require.NoError(t, err)
	require.Equal(t, automation.ResultWaiting, out.State, "the rejected reminder does not block a new review")

	// The approver decides the next day: the invoice is now 8 days overdue.
	inv, err := f.invoices.Get(f.ctx, "inv_day7")
	require.NoError(t, err)
	inv.DueDate = lo.ToPtr(inv.DueDate.Add(-day))
	require.NoError(t, f.invoices.Update(f.ctx, inv))
	_, err = f.svc.Decide(f.ctx, out.ResultID, &dto.DecideRequest{Decision: automation.DecisionApproved})
	require.NoError(t, err)
	done, err = f.engine.CompleteReview(f.ctx, models.PlaybookDecisionInput{PlaybookStepInput: in, ResultID: out.ResultID})
	require.NoError(t, err)
	require.Equal(t, automation.ResultSucceeded, done.State)
	require.Len(t, f.emails(t, f.ctx, "inv_day7"), 1)
}

// A run that was started keeps going when the Playbook is paused before its next page.
func TestPlaybookRunContinuesAfterPause(t *testing.T) {
	f := newPlaybookFixture(t)
	live := f.published(t, dailyReminders)
	b := f.bind(t, live.ID, "s1")
	_, err := f.svc.Pause(f.ctx, live.ID, &dto.VersionedRequest{ExpectedVersion: live.Version})
	require.NoError(t, err)
	again, err := f.engine.BindRun(f.ctx, models.PlaybookBindRunInput{RunID: b.RunID, AutomationID: live.ID, TriggerType: automation.RunTriggerSchedule})
	require.NoError(t, err)
	require.False(t, again.Skip)
	require.Equal(t, b.RunID, again.RunID)
	require.Equal(t, b.RevisionID, again.RevisionID)
}
