package collections

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

func dunningStep(stepID string, tone types.ReminderTone) models.DunningStepInput {
	return models.DunningStepInput{
		DunningScope: models.DunningScope{
			TenantID:      "tenant_a",
			EnvironmentID: "env_a",
			InvoiceID:     "a1",
			WorkflowRunID: "wfr_1",
		},
		PlaybookVersionID: "wfdv_1",
		Step: playbook.Step{
			StepID: stepID,
			Name:   stepID,
			Action: types.PlaybookStepActionSendEmail,
			Tone:   tone,
		},
	}
}

func (f *playbookFixture) dunning() DunningService {
	return NewDunningService(f.params())
}

func (f *playbookFixture) reminder(ctx context.Context, t *testing.T) *collectionsdomain.InvoiceReminder {
	t.Helper()
	all := f.reminders.All(ctx)
	require.Len(t, all, 1, "an invoice has one reminder")
	return all[0]
}

func emailKeys(logs []*emaillog.EmailLog) []string {
	return lo.Map(logs, func(e *emaillog.EmailLog, _ int) string { return lo.FromPtr(e.IdempotencyKey) })
}

func dunningFixture(t *testing.T) (*playbookFixture, context.Context) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(ctx, t)
	f.customer(t, ctx, "cust_1", "Acme", "ap@acme.test")
	f.customer(t, ctx, "cust_noemail", "No Mail", "")
	f.overdue(t, ctx, "a1", "cust_1", 11000, 5)
	return f, ctx
}

func TestDunning_QueueStepSendsOnceWithThePlaybookKey(t *testing.T) {
	f, ctx := dunningFixture(t)
	svc := f.dunning()

	first, err := svc.QueueStep(ctx, dunningStep("s2", types.ReminderToneFirm))
	require.NoError(t, err)
	again, err := svc.QueueStep(ctx, dunningStep("s2", types.ReminderToneFirm))
	require.NoError(t, err)

	assert.Equal(t, first, again, "a retried activity finds its own step")
	assert.False(t, first.Staged)
	rem := f.reminder(ctx, t)
	assert.Equal(t, types.ReminderStatusApproved, rem.ReminderStatus)
	assert.Equal(t, types.ReminderToneFirm, rem.Tone)
	assert.Equal(t, "pb:wfdv_1:a1:s2", rem.Metadata[reminderMetaIdempotencyKey])
	assert.Equal(t, "s2", rem.Metadata[reminderMetaPlaybookStepID])
	assert.False(t, rem.Edited())
	assert.Equal(t, []string{"pb:wfdv_1:a1:s2"}, emailKeys(f.emails(t, ctx, "a1")))
	assert.Equal(t, 1, f.dispatch(ctx, t).Sent)

	view, err := f.reminderFixture.svc.Get(ctx, "a1")
	require.NoError(t, err)
	assert.Equal(t, types.EmailDeliveryStatusSent, view.Email.Status, "the Reminders page finds the step's email by its key")
}

func TestDunning_StageStepAfterASentStepAndApproveFromTheRemindersPage(t *testing.T) {
	f, ctx := dunningFixture(t)
	svc := f.dunning()
	_, err := svc.QueueStep(ctx, dunningStep("s1", types.ReminderToneFriendly))
	require.NoError(t, err)
	require.Equal(t, 1, f.dispatch(ctx, t).Sent)

	in := dunningStep("s3", types.ReminderToneFinal)
	in.PromiseMissed, in.PromisedDate = true, lo.ToPtr(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC))
	staged, err := svc.StageStep(ctx, in)
	require.NoError(t, err)
	assert.True(t, staged.Staged)

	rem := f.reminder(ctx, t)
	assert.Equal(t, types.ReminderStatusPending, rem.ReminderStatus)
	assert.Equal(t, types.ReminderToneFinal, rem.Tone)
	assert.Contains(t, rem.Body, "Hi Acme,\n\nYou let us know payment would arrive by Dec 27, and we have not received it yet.")
	assert.Len(t, f.emails(t, ctx, "a1"), 1, "staging sends nothing and does not touch the sent email")

	approved, err := f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	assert.Equal(t, types.ReminderToneFinal, approved.Tone, "approving keeps the step's text")
	assert.ElementsMatch(t, []string{"pb:wfdv_1:a1:s1", "pb:wfdv_1:a1:s3"}, emailKeys(f.emails(t, ctx, "a1")))
	assert.Equal(t, "s3", f.reminder(ctx, t).Metadata[reminderMetaPlaybookStepID], "approval keeps the Playbook metadata")

	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusPending, ""))
	require.NoError(t, err)
	_, err = f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	keys := emailKeys(f.emails(t, ctx, "a1"))
	assert.Len(t, keys, 3, "a reopened step approved again gets a new email")
}

func TestDunning_AutoStepWithoutARecipientIsStaged(t *testing.T) {
	f, ctx := dunningFixture(t)
	f.overdue(t, ctx, "a2", "cust_noemail", 500, 5)
	in := dunningStep("s2", types.ReminderToneFirm)
	in.InvoiceID = "a2"

	res, err := f.dunning().QueueStep(ctx, in)
	require.NoError(t, err)

	assert.True(t, res.Staged)
	rem := lo.Filter(f.reminders.All(ctx), func(r *collectionsdomain.InvoiceReminder, _ int) bool { return r.InvoiceID == "a2" })[0]
	assert.Equal(t, types.ReminderStatusPending, rem.ReminderStatus)
	assert.Contains(t, rem.StatusReason, "could not send this step on its own")
	assert.Empty(t, f.emails(t, ctx, "a2"))
}

func TestDunning_AutoStepKeepsAPersonsHold(t *testing.T) {
	f, ctx := dunningFixture(t)
	_, err := f.reminderFixture.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusHeld, "Disputed"))
	require.NoError(t, err)

	res, err := f.dunning().QueueStep(ctx, dunningStep("s2", types.ReminderToneFirm))
	require.NoError(t, err)

	assert.True(t, res.Staged, "the step waits for the hold to be released")
	rem := f.reminder(ctx, t)
	assert.Equal(t, types.ReminderStatusHeld, rem.ReminderStatus)
	assert.Equal(t, "Disputed", rem.StatusReason)
	assert.Equal(t, "s2", rem.Metadata[reminderMetaPlaybookStepID], "a release reaches the run")
	assert.Empty(t, f.emails(t, ctx, "a1"))
}

func TestDunning_LoadInvoice(t *testing.T) {
	f, ctx := dunningFixture(t)
	f.invoice(t, ctx, "void", func(i *invoice.Invoice) { i.InvoiceStatus = types.InvoiceStatusVoided })
	svc := f.dunning()

	owed, err := svc.LoadInvoice(ctx, "a1")
	require.NoError(t, err)
	assert.True(t, owed.Owed)
	assert.Equal(t, "usd", owed.Currency)

	f.pay(t, ctx, "a1")
	paid, err := svc.LoadInvoice(ctx, "a1")
	require.NoError(t, err)
	assert.False(t, paid.Owed)
	assert.False(t, paid.Voided)

	voided, err := svc.LoadInvoice(ctx, "void")
	require.NoError(t, err)
	assert.True(t, voided.Voided)
	assert.False(t, voided.Owed)
}

func TestDunning_ProjectRunWritesProgressThenCompletes(t *testing.T) {
	f, ctx := dunningFixture(t)
	require.NoError(t, f.runs.Create(ctx, &workflow.WorkflowRun{
		ID:                          "wfr_1",
		WorkflowDefinitionID:        "wfd_1",
		WorkflowDefinitionVersionID: "wfdv_1",
		IdempotencyKey:              "dunning:a1",
		RunStatus:                   types.WorkflowRunStatusRunning,
		EnvironmentID:               "env_a",
		BaseModel:                   types.GetDefaultBaseModel(ctx),
	}))
	st := playbook.NewState(time.Now(), "")
	sent := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	in := models.DunningProjectionInput{
		DunningScope: models.DunningScope{
			InvoiceID:     "a1",
			WorkflowRunID: "wfr_1",
		},
		PlaybookID:        "wfd_1",
		PlaybookVersionID: "wfdv_1",
		State:             *st,
		Steps: []models.DunningStepRecord{{
			StepID:     "s1",
			Status:     models.DunningStepSent,
			At:         sent,
			ReminderID: "rem_1",
		}},
	}
	svc := f.dunning()

	require.NoError(t, svc.ProjectRun(ctx, in))
	run, err := f.runs.Get(ctx, "wfr_1")
	require.NoError(t, err)
	assert.Equal(t, types.WorkflowRunStatusRunning, run.RunStatus)
	assert.Equal(t, models.DunningStepSent, run.Output["s1"].Output["status"])

	st.Finish(playbook.OutcomePaid)
	in.State, in.Final = *st, true
	in.Invoice = &models.DunningInvoice{
		AmountPaid: decimal.NewFromInt(11000),
		Currency:   "usd",
	}
	require.NoError(t, svc.ProjectRun(ctx, in))
	run, err = f.runs.Get(ctx, "wfr_1")
	require.NoError(t, err)
	assert.Equal(t, types.WorkflowRunStatusCompleted, run.RunStatus)
	summary := run.Output[dunningRunOutputKey].Output
	assert.Equal(t, "paid", summary["outcome"])
	assert.Equal(t, "11000", summary["amount_paid"])
	assert.Equal(t, "usd", summary["currency"])
}
