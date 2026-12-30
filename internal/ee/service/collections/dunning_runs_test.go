package collections

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"
	"golang.org/x/time/rate"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
)

// fakeDunningTemporal records what the Dunning service asks of Temporal.
type fakeDunningTemporal struct {
	temporalservice.TemporalService
	started   map[string]models.DunningWorkflowInput
	options   []models.StartWorkflowOptions
	signals   []string
	decisions []models.StepDecisionUpdate
	promises  []models.RecordPromiseUpdate
	updateErr error
	view      models.DunningStateView
}

func (f *fakeDunningTemporal) QueryWorkflow(_ context.Context, workflowID, _, _ string, _ ...interface{}) (interface{}, error) {
	if _, ok := f.started[workflowID]; !ok {
		return nil, serviceerror.NewNotFound("workflow not found")
	}
	// The real client decodes the result into plain JSON values.
	raw, err := json.Marshal(f.view)
	if err != nil {
		return nil, err
	}
	var plain interface{}
	if err := json.Unmarshal(raw, &plain); err != nil {
		return nil, err
	}
	return plain, nil
}

func (f *fakeDunningTemporal) StartWorkflow(_ context.Context, o models.StartWorkflowOptions, _ types.TemporalWorkflowType, args ...interface{}) (models.WorkflowRun, error) {
	f.options = append(f.options, o)
	if _, ok := f.started[o.ID]; ok {
		return nil, serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")
	}
	f.started[o.ID] = args[0].(models.DunningWorkflowInput)
	return nil, nil
}

func (f *fakeDunningTemporal) SignalWorkflow(_ context.Context, workflowID, _, name string, _ interface{}) error {
	if _, ok := f.started[workflowID]; !ok {
		return serviceerror.NewNotFound("workflow not found")
	}
	f.signals = append(f.signals, name+" "+workflowID)
	return nil
}

func (f *fakeDunningTemporal) UpdateWorkflow(_ context.Context, workflowID, name string, arg, out interface{}) error {
	if _, ok := f.started[workflowID]; !ok {
		return serviceerror.NewNotFound("workflow not found")
	}
	if f.updateErr != nil {
		return f.updateErr
	}
	switch name {
	case models.DunningUpdateStepDecision:
		f.decisions = append(f.decisions, arg.(models.StepDecisionUpdate))
	case models.DunningUpdateRecordPromise:
		f.promises = append(f.promises, arg.(models.RecordPromiseUpdate))
		*(out.(*models.RecordPromiseResult)) = models.RecordPromiseResult{
			Decision: playbook.PromiseDecisionAccepted,
			State:    f.view,
		}
	}
	return nil
}

func withFakeDunningTemporal(t *testing.T) *fakeDunningTemporal {
	t.Helper()
	fake := &fakeDunningTemporal{started: map[string]models.DunningWorkflowInput{}}
	orig := dunningTemporal
	dunningTemporal = func() temporalservice.TemporalService { return fake }
	t.Cleanup(func() { dunningTemporal = orig })
	return fake
}

// markOverdue sets the invoice's overdue_at, as the overdue detector does.
func (f *playbookFixture) markOverdue(ctx context.Context, t *testing.T, id string) time.Time {
	t.Helper()
	inv, err := f.invoices.Get(ctx, id)
	require.NoError(t, err)
	at := clock.Now().Add(-time.Hour)
	inv.OverdueAt = &at
	require.NoError(t, f.invoices.Update(ctx, inv))
	return at
}

func (f *playbookFixture) runCount(ctx context.Context, t *testing.T) int {
	t.Helper()
	n, err := f.runs.Count(ctx, types.NewWorkflowRunFilter())
	require.NoError(t, err)
	return n
}

func TestDunningRuns_StartRunMatchesTheFirstPlaybookOnce(t *testing.T) {
	f, ctx := dunningFixture(t)
	fake := withFakeDunningTemporal(t)
	f.customer(t, ctx, "cust_kl", "Kolkata Co", "ap@kl.test")
	cust, err := f.customers.Get(ctx, "cust_kl")
	require.NoError(t, err)
	cust.Timezone = "Asia/Kolkata"
	require.NoError(t, f.customers.Update(ctx, cust))
	f.overdue(t, ctx, "big", "cust_kl", 11000, 3)
	f.overdue(t, ctx, "small", "cust_1", 50, 3)
	overdueAt := f.markOverdue(ctx, t, "big")
	f.markOverdue(ctx, t, "small")
	high, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "High value",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)

	svc := f.dunning()
	require.NoError(t, svc.StartRun(ctx, "big"))
	require.NoError(t, svc.StartRun(ctx, "big"), "a redelivered invoice.overdue starts nothing new")
	require.NoError(t, svc.StartRun(ctx, "small"))

	bigID := models.DunningWorkflowID("env_a", "big")
	in := fake.started[bigID]
	assert.Equal(t, high.ID, in.PlaybookID)
	assert.Equal(t, high.VersionID, in.PlaybookVersionID)
	assert.Equal(t, "Asia/Kolkata", in.CustomerTimezone)
	assert.True(t, overdueAt.Equal(in.OverdueAt))
	assert.Equal(t, types.TemporalTaskQueueWorkflows.String(), fake.options[0].TaskQueue)
	assert.True(t, fake.options[0].WorkflowExecutionErrorWhenAlreadyStarted)

	small := fake.started[models.DunningWorkflowID("env_a", "small")]
	catchAll, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, lo.LastOrEmpty(catchAll.Items).ID, small.PlaybookID, "an invoice no Playbook matches gets the catch-all")

	run, err := f.runs.Get(ctx, in.WorkflowRunID)
	require.NoError(t, err)
	assert.Equal(t, types.WorkflowRunStatusRunning, run.RunStatus)
	assert.Equal(t, bigID, run.TemporalWorkflowID)
	assert.Nil(t, run.TemporalRunID, "the run's Temporal run changes on continue-as-new, so none is pinned")
	assert.Equal(t, "dunning:big", run.IdempotencyKey)
	assert.Equal(t, 2, f.runCount(ctx, t), "one row per invoice")
}

func TestDunningRuns_StartRunSkips(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, f *playbookFixture, ctx context.Context)
	}{
		{"collections off", func(t *testing.T, f *playbookFixture, ctx context.Context) {
			f.markOverdue(ctx, t, "a1")
			f.setCollections(t, ctx, false)
		}},
		{"not marked overdue", func(t *testing.T, f *playbookFixture, ctx context.Context) {}},
		{"paid", func(t *testing.T, f *playbookFixture, ctx context.Context) {
			f.markOverdue(ctx, t, "a1")
			f.pay(t, ctx, "a1")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, ctx := dunningFixture(t)
			fake := withFakeDunningTemporal(t)
			tt.setup(t, f, ctx)

			require.NoError(t, f.dunning().StartRun(ctx, "a1"))
			assert.Empty(t, fake.started)
			assert.Zero(t, f.runCount(ctx, t))
		})
	}
}

func TestDunningRuns_EventsReachTheRun(t *testing.T) {
	f, ctx := dunningFixture(t)
	fake := withFakeDunningTemporal(t)
	svc := f.dunning().(*dunningService)
	f.markOverdue(ctx, t, "a1")
	f.overdue(t, ctx, "a2", "cust_1", 500, 3)

	for _, ev := range []struct{ name, invoiceID string }{
		{types.WebhookEventInvoiceOverdue, "a1"},
		{types.WebhookEventInvoiceUpdatePayment, "a1"},
		{types.WebhookEventInvoiceUpdateVoided, "a1"},
		{types.WebhookEventInvoiceUpdatePayment, "a2"},
		{types.WebhookEventInvoiceUpdateFinalized, "a1"},
	} {
		require.NoError(t, svc.processDunningEvent(context.Background(), invoiceEventMessage(t, ev.name, ev.invoiceID), rate.NewLimiter(rate.Inf, 1)), ev.name)
	}

	id := models.DunningWorkflowID("env_a", "a1")
	assert.Contains(t, fake.started, id)
	assert.Equal(t, []string{"PaymentReceived " + id, "InvoiceVoided " + id}, fake.signals, "an invoice without a run is skipped")
}

func TestDunningRuns_RemindersDecisionsReachTheRun(t *testing.T) {
	f, ctx := dunningFixture(t)
	fake := withFakeDunningTemporal(t)
	fake.started[models.DunningWorkflowID("env_a", "a1")] = models.DunningWorkflowInput{}
	svc := f.dunning()

	_, err := svc.StageStep(ctx, dunningStep("s1", types.ReminderToneFriendly))
	require.NoError(t, err)
	reminderID := f.reminder(ctx, t).ID
	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusHeld, "Waiting on the account owner"))
	require.NoError(t, err)
	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)

	assert.Equal(t, []models.StepDecisionUpdate{
		{
			ReminderID: reminderID,
			StepID:     "s1",
			Action:     models.StepDecisionHold,
		},
		{
			ReminderID: reminderID,
			StepID:     "s1",
			Action:     models.StepDecisionApprove,
		},
	}, fake.decisions)

	// A run that rejects the decision does not undo the Reminders change.
	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusPending, ""))
	require.NoError(t, err)
	fake.updateErr = temporal.NewNonRetryableApplicationError("no step is waiting for a decision", models.DunningInvalidUpdateErrorType, nil)
	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusSkipped, "Customer called"))
	require.NoError(t, err)
	assert.Len(t, fake.decisions, 2, "reopening is not a run decision")

	_, err = svc.DecideStep(ctx, "a1", models.StepDecisionUpdate{
		ReminderID: reminderID,
		Action:     models.StepDecisionSkip,
	})
	requireKind(t, err, ierr.ErrValidation)
	_, err = svc.DecideStep(ctx, "nope", models.StepDecisionUpdate{
		ReminderID: reminderID,
		Action:     models.StepDecisionSkip,
	})
	requireKind(t, err, ierr.ErrNotFound)
}

func TestDunningRuns_PlainRemindersDoNotTouchRuns(t *testing.T) {
	f, ctx := dunningFixture(t)
	fake := withFakeDunningTemporal(t)
	fake.started[models.DunningWorkflowID("env_a", "a1")] = models.DunningWorkflowInput{}

	_, err := f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	assert.Empty(t, fake.decisions)
}

func invoiceEventMessage(t *testing.T, name, invoiceID string) *message.Message {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"invoice_id": invoiceID,
		"tenant_id":  "tenant_a",
	})
	require.NoError(t, err)
	raw, err := json.Marshal(types.WebhookEvent{
		EventName:     name,
		TenantID:      "tenant_a",
		EnvironmentID: "env_a",
		Payload:       payload,
	})
	require.NoError(t, err)
	return message.NewMessage("m-"+invoiceID, raw)
}

func TestDunningRuns_InvoiceDunningAndPromises(t *testing.T) {
	f, ctx := dunningFixture(t)
	fake := withFakeDunningTemporal(t)
	svc := f.dunning()
	hold := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	fake.view = models.DunningStateView{
		InvoiceID:         "a1",
		PlaybookID:        "wfd_1",
		PlaybookVersionID: "wfdv_1",
		ActiveHoldUntil:   &hold,
		PromisesUsed:      1,
		MaxPromises:       2,
		Next: playbook.Action{
			Kind: playbook.ActionHoldEnd,
			At:   &hold,
		},
		State: playbook.State{Promises: []playbook.Promise{{
			PromisedDate: hold.AddDate(0, 0, -1),
			Status:       playbook.PromiseActive,
			HoldEnd:      &hold,
		}}},
	}

	_, err := svc.GetInvoiceDunning(ctx, "a1")
	requireKind(t, err, ierr.ErrNotFound)
	fake.started[models.DunningWorkflowID("env_a", "a1")] = models.DunningWorkflowInput{}

	got, err := svc.GetInvoiceDunning(ctx, "a1")
	require.NoError(t, err)
	assert.Equal(t, "wfd_1", got.PlaybookID)
	assert.Equal(t, playbook.ActionHoldEnd, got.Next.Kind)
	assert.True(t, hold.Equal(*got.ActiveHoldUntil))
	assert.Equal(t, 1, got.PromisesUsed)
	assert.Len(t, got.Promises, 1)
	assert.Equal(t, []playbook.PauseReason{}, got.Pauses)

	promised := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	res, err := svc.RecordPromise(ctx, "a1", &dto.RecordPromiseRequest{
		PromisedDate: promised,
		Approved:     true,
	})
	require.NoError(t, err)
	assert.Equal(t, playbook.PromiseDecisionAccepted, res.Decision)
	assert.Equal(t, []models.RecordPromiseUpdate{{PromiseInput: playbook.PromiseInput{
		PromisedDate: promised,
		Source:       "operator",
		Approved:     true,
	}}}, fake.promises)

	_, err = svc.RecordPromise(ctx, "a1", &dto.RecordPromiseRequest{})
	requireKind(t, err, ierr.ErrValidation)
	_, err = svc.RecordPromise(ctx, "missing", &dto.RecordPromiseRequest{PromisedDate: promised})
	requireKind(t, err, ierr.ErrNotFound)
	f.setCollections(t, ctx, false)
	_, err = svc.GetInvoiceDunning(ctx, "a1")
	requireKind(t, err, ierr.ErrPermissionDenied)
}
