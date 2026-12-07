package workflows

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// stepLog records what the target workflow asked the activities to do, in order.
type stepLog struct {
	mu       sync.Mutex
	executed []string
	recorded []string
}

func (l *stepLog) add(list *[]string, s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	*list = append(*list, s)
}

type PlaybookWorkflowSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env *testsuite.TestWorkflowEnvironment
	log *stepLog
}

func TestPlaybookWorkflows(t *testing.T) { suite.Run(t, new(PlaybookWorkflowSuite)) }

func noop[I any, O any](ctx context.Context, in I) (*O, error) { return nil, nil }

func (s *PlaybookWorkflowSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
	s.log = &stepLog{}
	reg := func(fn any, name string) { s.env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name}) }
	reg(noop[models.PlaybookBindRunInput, models.PlaybookBindRunResult], models.ActivityPlaybookBindRun)
	reg(noop[models.PlaybookSelectPageInput, models.PlaybookSelectPageResult], models.ActivityPlaybookSelectPage)
	reg(func(context.Context, models.PlaybookFinishRunInput) error { return nil }, models.ActivityPlaybookFinishRun)
	reg(func(context.Context, models.PlaybookFinishRunInput) error { return nil }, models.ActivityPlaybookReportProgress)
	for _, name := range []string{models.ActivityPlaybookCheckStep, models.ActivityPlaybookRecordStep, models.ActivityPlaybookExecuteAction,
		models.ActivityPlaybookOpenApproval, models.ActivityPlaybookResolveWait, models.ActivityPlaybookChooseBranch} {
		reg(noop[models.PlaybookStepInput, models.PlaybookStepOutcome], name)
	}
	reg(noop[models.PlaybookDecisionInput, models.PlaybookStepOutcome], models.ActivityPlaybookCompleteReview)
	reg(noop[models.PlaybookDecisionInput, models.PlaybookStepOutcome], models.ActivityPlaybookCloseApproval)
	s.env.RegisterWorkflow(PlaybookTargetWorkflow)
	s.env.RegisterWorkflow(PlaybookRunWorkflow)

	// RecordStep: log state/reason per step.
	s.env.OnActivity(models.ActivityPlaybookRecordStep, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
			s.log.add(&s.log.recorded, in.Step.ID+":"+in.State+":"+in.Reason)
			return &models.PlaybookStepOutcome{State: in.State, Found: true}, nil
		}).Maybe()
}

func steps(t require.TestingT, src string) *automation.Step {
	var st automation.Step
	require.NoError(t, json.Unmarshal([]byte(src), &st))
	return &st
}

func (s *PlaybookWorkflowSuite) target(root *automation.Step, settings automation.Settings) {
	s.env.ExecuteWorkflow(PlaybookTargetWorkflow, models.PlaybookTargetWorkflowInput{
		PlaybookScope: models.PlaybookScope{TenantID: "t", EnvironmentID: "e"},
		AutomationID:  "pbk_1", RunID: "pbrun_1", RevisionID: "pbrev_1", Resource: "invoice", TargetID: "inv_1",
		Steps: root, Settings: settings.WithDefaults(),
	})
	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
}

// actions answers ExecuteAction with the outcome configured per step, and logs the call.
func (s *PlaybookWorkflowSuite) actions(outcomes map[string]models.PlaybookStepOutcome) {
	s.env.OnActivity(models.ActivityPlaybookExecuteAction, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
			s.log.add(&s.log.executed, in.Step.ID)
			out := outcomes[in.Step.ID]
			if out.State == "" {
				out.State = automation.ResultSucceeded
			}
			out.Found, out.ResultID = true, "res_"+in.Step.ID
			return &out, nil
		})
}

// Example A: day 1, 7 and 14 are independent; each checks its own condition and none waits for another.
func (s *PlaybookWorkflowSuite) TestParallelStepsAreIndependent() {
	s.actions(map[string]models.PlaybookStepOutcome{
		"day_1":  {State: automation.ResultSkipped, Reason: automation.ReasonConditionNotMet},
		"day_7":  {State: automation.ResultSucceeded},
		"day_14": {State: automation.ResultSkipped, Reason: automation.ReasonConditionNotMet},
	})
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "parallel", "steps": [
		{"id": "day_1", "type": "action", "action": "send_invoice_reminder"},
		{"id": "day_7", "type": "action", "action": "send_invoice_reminder"},
		{"id": "day_14", "type": "action", "action": "send_invoice_reminder"}]}`), automation.Settings{})
	s.ElementsMatch([]string{"day_1", "day_7", "day_14"}, s.log.executed)
	s.Empty(s.log.recorded)
}

// With isolation, a failed parallel step does not stop its siblings.
func (s *PlaybookWorkflowSuite) TestParallelFailureIsIsolated() {
	s.actions(map[string]models.PlaybookStepOutcome{"a": {State: automation.ResultFailed, Error: "boom"}})
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "parallel", "steps": [
		{"id": "a", "type": "action", "action": "x"}, {"id": "b", "type": "action", "action": "x"}]}`), automation.Settings{})
	s.ElementsMatch([]string{"a", "b"}, s.log.executed)
}

// In order: a failed step stops the path, and the steps after it are recorded as skipped with the reason.
func (s *PlaybookWorkflowSuite) TestSequentialStopsAtFailure() {
	s.actions(map[string]models.PlaybookStepOutcome{"wallet": {State: automation.ResultFailed, Error: "no currency"}})
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "sequential", "steps": [
		{"id": "wallet", "type": "action", "action": "create_wallet"},
		{"id": "subscription", "type": "action", "action": "create_subscription"},
		{"id": "welcome", "type": "action", "action": "send_email"}]}`), automation.Settings{})
	s.Equal([]string{"wallet"}, s.log.executed)
	s.Equal([]string{"subscription:skipped:upstream_failed", "welcome:skipped:upstream_failed"}, s.log.recorded)
}

// Outputs of an earlier step reach later steps on the same path.
func (s *PlaybookWorkflowSuite) TestOutputsFlowToLaterSteps() {
	var seen map[string]map[string]any
	s.env.OnActivity(models.ActivityPlaybookExecuteAction, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookStepInput) (*models.PlaybookStepOutcome, error) {
			if in.Step.ID == "tag" {
				seen = in.Outputs
			}
			return &models.PlaybookStepOutcome{State: automation.ResultSucceeded, Found: true, Output: map[string]any{"wallet_id": "w_1"}}, nil
		})
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "sequential", "steps": [
		{"id": "wallet", "type": "action", "action": "create_wallet"},
		{"id": "tag", "type": "action", "action": "update_metadata"}]}`), automation.Settings{})
	s.Equal("w_1", seen["wallet"]["wallet_id"])
}

// A reviewed action waits for the decision signal, then completes with that decision.
func (s *PlaybookWorkflowSuite) TestReviewWaitsForDecision() {
	deadline := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	s.env.SetStartTime(deadline.Add(-7 * 24 * time.Hour))
	s.actions(map[string]models.PlaybookStepOutcome{"final": {State: automation.ResultWaiting, Deadline: &deadline}})
	var got models.PlaybookDecisionInput
	s.env.OnActivity(models.ActivityPlaybookCompleteReview, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
			got = in
			return &models.PlaybookStepOutcome{State: automation.ResultSucceeded, Found: true}, nil
		})
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(models.PlaybookDecisionSignal, models.PlaybookDecision{ResultID: "res_final", Decision: automation.DecisionApproved})
	}, time.Hour)
	s.target(steps(s.T(), `{"id": "final", "type": "action", "action": "send_invoice_reminder"}`), automation.Settings{})
	s.Equal("res_final", got.ResultID)
	s.Equal(automation.DecisionApproved, got.Decision)
	s.False(got.TimedOut)
}

// Without a decision, the review times out at its deadline; a timeout is never an approval.
func (s *PlaybookWorkflowSuite) TestReviewTimesOut() {
	deadline := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	s.env.SetStartTime(deadline.Add(-24 * time.Hour))
	s.actions(map[string]models.PlaybookStepOutcome{"final": {State: automation.ResultWaiting, Deadline: &deadline}})
	var got models.PlaybookDecisionInput
	s.env.OnActivity(models.ActivityPlaybookCompleteReview, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
			got = in
			return &models.PlaybookStepOutcome{State: automation.ResultSkipped, Reason: automation.ReasonTimedOut, Found: true}, nil
		})
	s.target(steps(s.T(), `{"id": "final", "type": "action", "action": "send_invoice_reminder"}`), automation.Settings{})
	s.True(got.TimedOut)
	s.Empty(got.Decision)
}

// A rejected approval exits the path: the renewal step after it never runs.
func (s *PlaybookWorkflowSuite) TestRejectedApprovalExits() {
	deadline := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	s.env.SetStartTime(deadline.Add(-48 * time.Hour))
	s.env.OnActivity(models.ActivityPlaybookOpenApproval, mock.Anything, mock.Anything).Return(
		&models.PlaybookStepOutcome{ResultID: "res_approval", State: automation.ResultWaiting, Found: true, Deadline: &deadline}, nil)
	s.env.OnActivity(models.ActivityPlaybookCloseApproval, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookDecisionInput) (*models.PlaybookStepOutcome, error) {
			return &models.PlaybookStepOutcome{State: automation.ResultSucceeded, Found: true, Decision: in.Decision}, nil
		})
	s.actions(nil)
	s.env.RegisterDelayedCallback(func() {
		s.env.SignalWorkflow(models.PlaybookDecisionSignal, models.PlaybookDecision{ResultID: "res_approval", Decision: automation.DecisionRejected})
	}, time.Minute)
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "sequential", "steps": [
		{"id": "approval", "type": "approval", "title": "Renew?", "timeout": "P2D"},
		{"id": "mark", "type": "action", "action": "update_metadata"}]}`), automation.Settings{})
	s.Empty(s.log.executed)
	s.Equal([]string{"mark:skipped:exited"}, s.log.recorded)
}

// A wait sleeps until its time, then the path continues with fresh checks.
func (s *PlaybookWorkflowSuite) TestWaitThenContinue() {
	start := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	s.env.SetStartTime(start)
	until := start.Add(72 * time.Hour)
	s.env.OnActivity(models.ActivityPlaybookResolveWait, mock.Anything, mock.Anything).Return(
		&models.PlaybookStepOutcome{ResultID: "res_wait", State: automation.ResultWaiting, Found: true, Until: &until}, nil)
	s.actions(nil)
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "sequential", "steps": [
		{"id": "wait_3d", "type": "wait", "duration": "P3D"},
		{"id": "firm", "type": "action", "action": "send_invoice_reminder"}]}`), automation.Settings{})
	s.False(s.env.Now().Before(until), "the path finished at %s, before the wait ended at %s", s.env.Now(), until)
	s.Equal([]string{"wait_3d:succeeded:"}, s.log.recorded)
	s.Equal([]string{"firm"}, s.log.executed)
}

// A branch runs only the chosen case; the other cases are recorded as not taken.
func (s *PlaybookWorkflowSuite) TestBranchRunsChosenCase() {
	s.env.OnActivity(models.ActivityPlaybookChooseBranch, mock.Anything, mock.Anything).Return(
		&models.PlaybookStepOutcome{ResultID: "res_branch", State: automation.ResultSucceeded, Found: true, CaseIndex: 1}, nil)
	s.actions(nil)
	s.target(steps(s.T(), `{"id": "by_segment", "type": "branch",
		"cases": [{"when": {"field": "x", "op": "exists"}, "steps": [{"id": "gentle", "type": "action", "action": "a"}]},
		          {"when": {"field": "x", "op": "exists"}, "steps": [{"id": "escalate", "type": "action", "action": "a"}]}],
		"default": [{"id": "firm", "type": "action", "action": "a"}]}`), automation.Settings{})
	s.Equal([]string{"escalate"}, s.log.executed)
	s.ElementsMatch([]string{"gentle:skipped:branch_not_taken", "firm:skipped:branch_not_taken"}, s.log.recorded)
}

// An exit whose condition holds ends this record's path with its reason.
func (s *PlaybookWorkflowSuite) TestExitEndsPath() {
	s.env.OnActivity(models.ActivityPlaybookCheckStep, mock.Anything, mock.Anything).Return(
		&models.PlaybookStepOutcome{Found: true, Eligible: true}, nil)
	s.actions(nil)
	s.target(steps(s.T(), `{"id": "root", "type": "group", "mode": "sequential", "steps": [
		{"id": "stop_if_paid", "type": "exit", "reason": "settled", "when": {"field": "x", "op": "exists"}},
		{"id": "firm", "type": "action", "action": "a"}]}`), automation.Settings{})
	s.Empty(s.log.executed)
	s.Equal([]string{"stop_if_paid:succeeded:settled", "firm:skipped:exited"}, s.log.recorded)
}

// The run pins its revision, starts one path per matching record, and closes with the counts.
func (s *PlaybookWorkflowSuite) TestRunStartsOnePathPerMatch() {
	root := steps(s.T(), `{"id": "a", "type": "action", "action": "x"}`)
	s.env.OnActivity(models.ActivityPlaybookBindRun, mock.Anything, mock.Anything).Return(&models.PlaybookBindRunResult{
		RunID: "pbrun_1", RevisionID: "pbrev_1", Resource: "invoice", Steps: root, Settings: automation.Settings{}.WithDefaults(),
	}, nil)
	s.env.OnActivity(models.ActivityPlaybookSelectPage, mock.Anything, mock.Anything).Return(&models.PlaybookSelectPageResult{
		Matched: []string{"inv_1", "inv_2"}, Evaluated: 5, Scanned: 5, Done: true,
	}, nil)
	var finished models.PlaybookFinishRunInput
	s.env.OnActivity(models.ActivityPlaybookFinishRun, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in models.PlaybookFinishRunInput) error { finished = in; return nil })
	var mu sync.Mutex
	targets := []string{}
	s.env.OnWorkflow(PlaybookTargetWorkflow, mock.Anything, mock.Anything).Return(
		func(_ workflow.Context, in models.PlaybookTargetWorkflowInput) error {
			mu.Lock()
			targets = append(targets, in.TargetID)
			mu.Unlock()
			return nil
		})
	s.env.ExecuteWorkflow(PlaybookRunWorkflow, models.PlaybookRunWorkflowInput{
		PlaybookScope: models.PlaybookScope{TenantID: "t", EnvironmentID: "e"}, AutomationID: "pbk_1", TriggerType: automation.RunTriggerManual,
		OccurrenceKey: "manual-1",
	})
	s.NoError(s.env.GetWorkflowError())
	s.ElementsMatch([]string{"inv_1", "inv_2"}, targets)
	s.Equal(5, finished.Evaluated)
	s.Equal(2, finished.Matched)
	s.Empty(finished.Error)
}

// A paused or archived Playbook's scheduled fire records nothing and starts nothing.
func (s *PlaybookWorkflowSuite) TestRunSkipsWhenNotRunnable() {
	s.env.OnActivity(models.ActivityPlaybookBindRun, mock.Anything, mock.Anything).Return(
		&models.PlaybookBindRunResult{Skip: true, SkipReason: "The Playbook is paused."}, nil)
	s.env.ExecuteWorkflow(PlaybookRunWorkflow, models.PlaybookRunWorkflowInput{
		PlaybookScope: models.PlaybookScope{TenantID: "t", EnvironmentID: "e"}, AutomationID: "pbk_1", TriggerType: automation.RunTriggerSchedule,
	})
	s.NoError(s.env.GetWorkflowError())
	s.env.AssertNotCalled(s.T(), "PlaybookSelectPage", mock.Anything, mock.Anything)
}

// More candidates than a page: the run continues as new from the next offset with its running counts.
func (s *PlaybookWorkflowSuite) TestRunContinuesAsNewBetweenPages() {
	s.env.OnActivity(models.ActivityPlaybookBindRun, mock.Anything, mock.Anything).Return(&models.PlaybookBindRunResult{
		RunID: "pbrun_1", Resource: "invoice", Steps: steps(s.T(), `{"id": "a", "type": "exit"}`), Settings: automation.Settings{}.WithDefaults(),
	}, nil)
	s.env.OnActivity(models.ActivityPlaybookSelectPage, mock.Anything, mock.Anything).Return(&models.PlaybookSelectPageResult{
		Matched: []string{}, Evaluated: 200, Scanned: 200, Done: false,
	}, nil)
	s.env.ExecuteWorkflow(PlaybookRunWorkflow, models.PlaybookRunWorkflowInput{
		PlaybookScope: models.PlaybookScope{TenantID: "t", EnvironmentID: "e"}, AutomationID: "pbk_1", TriggerType: automation.RunTriggerManual, OccurrenceKey: "m",
	})
	err := s.env.GetWorkflowError()
	require.Error(s.T(), err)
	assert.Contains(s.T(), err.Error(), "continue as new")
}
