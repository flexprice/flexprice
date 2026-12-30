package dunning

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

var overdueAt = time.Date(2026, time.December, 1, 0, 15, 0, 0, time.UTC)

func at(month time.Month, day, hour int) time.Time {
	year := 2026
	if month == time.January {
		year = 2027
	}
	return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
}

// highValue is the ERD dry-run Playbook: friendly (ask) +3, firm (auto) +7, final (ask) +10, pause services +20.
func highValue(t *testing.T) playbook.Config {
	t.Helper()
	cfg, err := playbook.ParseConfig(json.RawMessage(`{
	 "steps": [
	  {"step_id": "s1", "name": "Friendly reminder", "wait_days": 3, "action": "send_email", "tone": "friendly", "approval_mode": "ask"},
	  {"step_id": "s2", "name": "Firm reminder", "wait_days": 7, "action": "send_email", "tone": "firm", "approval_mode": "auto"},
	  {"step_id": "s3", "name": "Final notice", "wait_days": 10, "action": "send_email", "tone": "final", "approval_mode": "ask"},
	  {"step_id": "s4", "name": "Pause services", "wait_days": 20, "action": "pause_services", "approval_mode": "ask"}
	 ],
	 "promise_config": {"grace_days": 1, "max_promises": 2},
	 "sending": {"business_days_only": false, "window": {"start": "09:00", "end": "17:00", "timezone": "UTC"}, "one_touch_per_day": true}
	}`))
	require.NoError(t, err)
	return cfg
}

// fakeActivities records what the run asked for, with the workflow clock at each call.
type fakeActivities struct {
	env   *testsuite.TestWorkflowEnvironment
	mu    sync.Mutex
	calls []string
	steps []models.DunningStepInput
	paid  bool
	last  models.DunningProjectionInput
}

func (f *fakeActivities) log(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, f.env.Now().UTC().Format("Jan 2 15:04")+" "+name)
}

func (f *fakeActivities) register() {
	f.env.RegisterActivityWithOptions(func(_ context.Context, _ models.DunningScope) (models.DunningInvoice, error) {
		return models.DunningInvoice{Owed: !f.paid}, nil
	}, activity.RegisterOptions{Name: models.ActivityDunningLoadInvoice})
	f.env.RegisterActivityWithOptions(func(_ context.Context, in models.DunningStepInput) (models.DunningStepResult, error) {
		f.log("stage " + in.Step.StepID + missedSuffix(in))
		f.steps = append(f.steps, in)
		return models.DunningStepResult{ReminderID: "rem_" + in.Step.StepID}, nil
	}, activity.RegisterOptions{Name: models.ActivityDunningStageDraft})
	f.env.RegisterActivityWithOptions(func(_ context.Context, in models.DunningStepInput) (models.DunningStepResult, error) {
		f.log("send " + in.Step.StepID + missedSuffix(in))
		f.steps = append(f.steps, in)
		return models.DunningStepResult{ReminderID: "rem_" + in.Step.StepID}, nil
	}, activity.RegisterOptions{Name: models.ActivityDunningQueueSend})
	f.env.RegisterActivityWithOptions(func(_ context.Context, _ models.DunningPromiseInput) error {
		f.log("promise missed")
		return nil
	}, activity.RegisterOptions{Name: models.ActivityDunningMarkPromiseMissed})
	f.env.RegisterActivityWithOptions(func(_ context.Context, in models.DunningStepInput) error {
		f.log("pause services " + in.Step.StepID)
		return nil
	}, activity.RegisterOptions{Name: models.ActivityDunningPauseServices})
	f.env.RegisterActivityWithOptions(func(_ context.Context, in models.DunningProjectionInput) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.last = in
		return nil
	}, activity.RegisterOptions{Name: models.ActivityDunningProject})
}

func missedSuffix(in models.DunningStepInput) string {
	if in.PromiseMissed {
		return " (promise missed)"
	}
	return ""
}

func newEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *fakeActivities) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(overdueAt)
	env.RegisterWorkflow(DunningWorkflow)
	f := &fakeActivities{env: env}
	f.register()
	return env, f
}

func input(cfg playbook.Config) models.DunningWorkflowInput {
	return models.DunningWorkflowInput{
		DunningScope: models.DunningScope{
			TenantID:      "tenant_1",
			EnvironmentID: "env_1",
			InvoiceID:     "inv_1",
			WorkflowRunID: "wfr_1",
		},
		PlaybookID:        "wfd_high",
		PlaybookVersionID: "wfdv_high_1",
		Config:            cfg,
		OverdueAt:         overdueAt,
	}
}

// after schedules fn at a wall time of the run.
func after(env *testsuite.TestWorkflowEnvironment, when time.Time, fn func()) {
	env.RegisterDelayedCallback(fn, when.Sub(overdueAt))
}

func update(t *testing.T, env *testsuite.TestWorkflowEnvironment, name string, arg any, wantReject bool) {
	t.Helper()
	env.UpdateWorkflow(name, name+"-"+env.Now().String(), &testsuite.TestUpdateCallback{
		OnAccept: func() {
			if wantReject {
				t.Errorf("%s was accepted, want rejected", name)
			}
		},
		OnReject: func(err error) {
			if !wantReject {
				t.Errorf("%s rejected: %v", name, err)
			}
		},
		OnComplete: func(any, error) {},
	}, arg)
}

func approve(t *testing.T, env *testsuite.TestWorkflowEnvironment, stepID string) {
	update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
		ReminderID: "rem_" + stepID,
		StepID:     stepID,
		Action:     models.StepDecisionApprove,
	}, false)
}

// The ERD dry run, Case A, as a live run: ask steps are staged and approved from the Reminders page, the auto step is
// queued, the Dec 15 promise holds the final notice to Dec 28 where it goes with the missed wording, and pause
// services is staged on Jan 17.
func TestDunningWorkflow_DryRunCaseA(t *testing.T) {
	env, f := newEnv(t)
	after(env, at(time.December, 4, 10), func() { approve(t, env, "s1") })
	after(env, at(time.December, 15, 10), func() {
		update(t, env, models.DunningUpdateRecordPromise, models.RecordPromiseUpdate{PromiseInput: playbook.PromiseInput{
			PromisedDate: at(time.December, 27, 0),
			Source:       "operator",
		}}, false)
	})
	after(env, at(time.December, 21, 12), func() {
		v, err := env.QueryWorkflow(models.DunningQueryState)
		require.NoError(t, err)
		var view models.DunningStateView
		require.NoError(t, v.Get(&view))
		assert.Equal(t, playbook.ActionHoldEnd, view.Next.Kind, "the final notice is inside the hold")
		assert.Equal(t, 1, view.PromisesUsed)
		assert.Equal(t, at(time.December, 28, 0), *view.ActiveHoldUntil)
	})
	after(env, at(time.December, 28, 10), func() { approve(t, env, "s3") })
	after(env, at(time.January, 17, 11), func() {
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			StepID: "s4",
			Action: models.StepDecisionApprove,
		}, false)
	})

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{
		"Dec 4 09:00 stage s1",
		"Dec 11 10:00 send s2",
		"Dec 28 00:00 promise missed",
		"Dec 28 09:00 stage s3 (promise missed)",
		"Jan 17 11:00 pause services s4",
	}, f.calls)
	assert.True(t, f.last.Final)
	assert.Equal(t, playbook.OutcomeCompleted, f.last.State.Outcome)
	assert.Equal(t, playbook.PromiseMissed, f.last.State.Promises[0].Status)
	require.NotNil(t, f.steps[2].PromisedDate)
	assert.Equal(t, at(time.December, 27, 0), *f.steps[2].PromisedDate)
}

func TestDunningWorkflow_PromiseDuringTheInvoiceReadHoldsTheDueStep(t *testing.T) {
	env, f := newEnv(t)
	// Every invoice read takes an hour, so the firm reminder due Dec 11 12:00 waits for a read that ends at 13:00.
	env.OnActivity(models.ActivityDunningLoadInvoice, mock.Anything, mock.Anything).
		Return(func(context.Context, models.DunningScope) (models.DunningInvoice, error) {
			return models.DunningInvoice{Owed: !f.paid}, nil
		}).
		After(time.Hour)
	after(env, at(time.December, 4, 12), func() { approve(t, env, "s1") })
	after(env, time.Date(2026, time.December, 11, 12, 30, 0, 0, time.UTC), func() {
		update(t, env, models.DunningUpdateRecordPromise, models.RecordPromiseUpdate{PromiseInput: playbook.PromiseInput{
			PromisedDate: at(time.December, 20, 0),
			Source:       "operator",
		}}, false)
	})
	after(env, at(time.December, 15, 10), func() {
		f.paid = true
		env.SignalWorkflow(models.DunningSignalPaymentReceived, models.PaymentReceivedSignal{PaymentID: "pay_1"})
	})

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{"Dec 4 10:00 stage s1"}, f.calls, "the promise made during the read holds the firm reminder")
	assert.Equal(t, playbook.OutcomePaid, f.last.State.Outcome)
}

func TestDunningWorkflow_PaymentEndsTheRun(t *testing.T) {
	env, f := newEnv(t)
	after(env, at(time.December, 2, 10), func() {
		f.paid = true
		env.SignalWorkflow(models.DunningSignalPaymentReceived, models.PaymentReceivedSignal{PaymentID: "pay_1"})
	})

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.NoError(t, env.GetWorkflowError())
	assert.Empty(t, f.calls, "nothing is sent once the invoice is paid")
	assert.Equal(t, playbook.OutcomePaid, f.last.State.Outcome)
	assert.True(t, f.last.Final)
}

func TestDunningWorkflow_VoidEndsTheRun(t *testing.T) {
	env, f := newEnv(t)
	after(env, at(time.December, 2, 10), func() { env.SignalWorkflow(models.DunningSignalInvoiceVoided, models.InvoiceVoidedSignal{}) })

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, playbook.OutcomeVoided, f.last.State.Outcome)
}

func TestDunningWorkflow_RejectsDecisionsForOtherSteps(t *testing.T) {
	env, f := newEnv(t)
	after(env, at(time.December, 2, 10), func() {
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			ReminderID: "rem_s1",
			Action:     models.StepDecisionApprove,
		}, true)
	})
	after(env, at(time.December, 4, 10), func() {
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			ReminderID: "rem_other",
			Action:     models.StepDecisionApprove,
		}, true)
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			ReminderID: "rem_s1",
			Action:     "maybe",
		}, true)
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			ReminderID: "rem_s1",
			StepID:     "s0",
			Action:     models.StepDecisionHold,
		}, true)
		update(t, env, models.DunningUpdateStepDecision, models.StepDecisionUpdate{
			ReminderID: "rem_s1",
			Action:     models.StepDecisionSkip,
		}, false)
	})
	after(env, at(time.December, 5, 10), func() { f.paid = true; env.SignalWorkflow(models.DunningSignalPaymentReceived, nil) })

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{"Dec 4 09:00 stage s1"}, f.calls, "the early approval was rejected and the skip moved the run on")
}

func TestDunningWorkflow_DisputePausesUntilReleased(t *testing.T) {
	env, f := newEnv(t)
	after(env, at(time.December, 2, 10), func() {
		update(t, env, models.DunningUpdateReplyDecision, models.ReplyDecisionUpdate{
			SuggestionID: "sug_1",
			Intent:       models.ReplyIntentDispute,
		}, false)
	})
	after(env, at(time.December, 20, 10), func() { env.SignalWorkflow(models.DunningSignalCaseReleased, models.CaseReleasedSignal{}) })
	after(env, at(time.December, 20, 11), func() { approve(t, env, "s1") })
	after(env, at(time.December, 21, 10), func() { f.paid = true; env.SignalWorkflow(models.DunningSignalPaymentReceived, nil) })

	env.ExecuteWorkflow(DunningWorkflow, input(highValue(t)))

	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{"Dec 20 10:00 stage s1"}, f.calls, "the Dec 4 reminder waited for the dispute to be released")
}

func TestDunningWorkflow_ResumesFromContinuedState(t *testing.T) {
	env, f := newEnv(t)
	in := input(highValue(t))
	st := playbook.NewState(overdueAt, "")
	st.NextStep = 3
	sent := at(time.December, 28, 9)
	st.LastSendAt, st.LastTouchAt = &sent, &sent
	in.State = st
	in.Steps = []models.DunningStepRecord{{
		StepID: "s3",
		Status: models.DunningStepApproved,
		At:     sent,
	}}
	after(env, at(time.January, 18, 10), func() { f.paid = true; env.SignalWorkflow(models.DunningSignalPaymentReceived, nil) })

	env.ExecuteWorkflow(DunningWorkflow, in)

	require.NoError(t, env.GetWorkflowError())
	assert.Empty(t, f.calls)
	assert.Equal(t, playbook.OutcomePaid, f.last.State.Outcome)
	require.Len(t, f.last.Steps, 2, "the continued run keeps its step history")
	assert.Equal(t, models.DunningStepRecord{
		StepID: "s4",
		Status: models.DunningStepStaged,
		At:     at(time.January, 17, 9),
	}, f.last.Steps[1])
}
