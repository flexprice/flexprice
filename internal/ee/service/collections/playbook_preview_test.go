package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

const matchAllConfig = `{"steps":[{"name":"Friendly","wait_days":3,"action":"send_email","tone":"friendly"},{"name":"Final","wait_days":7,"action":"send_email","tone":"final"}]}`

func matchedIDs(resp *dto.PreviewPlaybookResponse) []string {
	return lo.Map(resp.MatchedInvoices, func(m dto.PreviewMatchedInvoice, _ int) string { return m.InvoiceID })
}

// storeSizes counts what a preview must not write.
func (f *playbookFixture) storeSizes(ctx context.Context, t *testing.T) []int {
	t.Helper()
	defs, err := f.defs.Count(ctx, types.NewWorkflowDefinitionFilter())
	require.NoError(t, err)
	return []int{defs, f.runCount(ctx, t), len(f.reminders.All(ctx)), len(f.emails(t, ctx, "a1"))}
}

func TestPlaybookPreview_MatchesWithTheDraftInItsPlace(t *testing.T) {
	f, ctx := dunningFixture(t)
	f.overdue(t, ctx, "small", "cust_1", 50, 3)
	high, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "High value",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)
	before := f.storeSizes(ctx, t)

	tests := []struct {
		name       string
		config     string
		playbookID string
		want       []string
	}{
		{"a new draft goes below the Playbooks already there", matchAllConfig, "", []string{"small"}},
		{"a new draft only sees what earlier Playbooks leave", highValueConfig, "", []string{}},
		{"an edited Playbook keeps its place", highValueConfig, high.ID, []string{"a1"}},
		{"an edit that loosens the conditions takes more", matchAllConfig, high.ID, []string{"a1", "small"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
				Config:     json.RawMessage(tt.config),
				PlaybookID: tt.playbookID,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, matchedIDs(resp))
		})
	}

	resp, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:     json.RawMessage(highValueConfig),
		PlaybookID: high.ID,
	})
	require.NoError(t, err)
	assert.Equal(t, dto.PreviewMatchedInvoice{
		InvoiceID:     "a1",
		InvoiceNumber: "INV-a1",
		CustomerName:  "Acme",
		AmountDue:     decimal.NewFromInt(11000),
		Currency:      "usd",
	}, resp.MatchedInvoices[0])
	assert.Equal(t, before, f.storeSizes(ctx, t), "a preview writes nothing")
}

func TestPlaybookPreview_TimelinesPerScenario(t *testing.T) {
	f, ctx := dunningFixture(t)

	all, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{Config: json.RawMessage(matchAllConfig)})
	require.NoError(t, err)
	assert.Equal(t, playbook.Scenarios, lo.Map(all.Timelines, func(tl dto.PreviewTimeline, _ int) playbook.Scenario { return tl.Scenario }))

	one, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:   json.RawMessage(matchAllConfig),
		Scenario: "none",
	})
	require.NoError(t, err)
	require.Len(t, one.Timelines, 1)
	entries := one.Timelines[0].Entries
	require.Len(t, entries, 3)
	start := types.UTCDay(clock.Now())
	assert.Equal(t, "Invoice overdue", entries[0].Title)
	assert.True(t, start.Equal(entries[0].At), "the run starts with an invoice going overdue today")
	assert.Equal(t, []string{"s1", "s2"}, []string{entries[1].StepID, entries[2].StepID})
	assert.Equal(t, playbook.EntryKindEmail, entries[1].Kind)
	assert.False(t, entries[1].At.Before(start.AddDate(0, 0, 3)), "the first step waits its days from overdue")
}

func TestPlaybookPreview_EmailsForTheSampleInvoice(t *testing.T) {
	f, ctx := dunningFixture(t)
	f.withEmail(t, ctx, emailSetup{
		provider:  true,
		enabled:   true,
		attachPDF: true,
	})
	start := types.UTCDay(clock.Now())

	resp, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:   json.RawMessage(matchAllConfig),
		Scenario: "none",
	})
	require.NoError(t, err)
	assert.Equal(t, dto.PreviewSampleInvoice{
		InvoiceID:     "a1",
		InvoiceNumber: "INV-a1",
		CustomerName:  "Acme",
		CustomerEmail: "ap@acme.test",
		AmountDue:     decimal.NewFromInt(11000),
		Currency:      "usd",
		DueDate:       start,
	}, resp.SampleInvoice, "the first matched invoice, played as falling due today")

	entries := resp.Timelines[0].Entries
	assert.Nil(t, entries[0].Email, "an event carries no email")
	friendly, final := entries[1], entries[2]
	require.NotNil(t, friendly.Email)
	require.NotNil(t, final.Email)

	subject, body, err := renderReminder(types.ReminderToneFriendly, "Acme", "Flex", reminderInvoice{
		number:    "INV-a1",
		currency:  "usd",
		remaining: decimal.NewFromInt(11000),
		due:       start,
	}, friendly.At)
	require.NoError(t, err)
	assert.Equal(t, dto.PreviewEmail{
		ToName:      "Acme",
		ToEmail:     "ap@acme.test",
		Subject:     subject,
		Body:        body,
		Attachments: []string{"INV-a1.pdf"},
		Delivery:    types.PlaybookApprovalModeAsk,
	}, *friendly.Email, "the live step's text, on the step's own date")
	assert.Contains(t, final.Email.Body, fmt.Sprintf("%d days overdue", types.CalendarDaysBetween(start, final.At)))
	assert.True(t, strings.HasPrefix(final.Email.Subject, "Final notice:"), "each step writes in its own tone")
}

func TestPlaybookPreview_BuiltInSampleWhenNothingMatches(t *testing.T) {
	f, ctx := dunningFixture(t)
	f.withEmail(t, ctx, emailSetup{
		provider:  true,
		enabled:   true,
		attachPDF: false,
	})
	euro := `{"conditions":[{"field":"invoice.currency","op":"eq","value":"eur"}],"steps":[{"name":"Friendly","wait_days":3,"action":"send_email","tone":"friendly","approval_mode":"auto"}]}`

	resp, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:   json.RawMessage(euro),
		Scenario: "none",
	})
	require.NoError(t, err)
	assert.Empty(t, resp.MatchedInvoices)
	assert.Empty(t, resp.SampleInvoice.InvoiceID, "the built-in sample is no real invoice")
	assert.Equal(t, "Acme Analytics", resp.SampleInvoice.CustomerName)

	email := resp.Timelines[0].Entries[1].Email
	require.NotNil(t, email)
	assert.Equal(t, "billing@acme.example", email.ToEmail)
	assert.Contains(t, email.Body, "Hi Acme Analytics,")
	assert.Contains(t, email.Body, "Flex Billing", "signed with the tenant's name")
	assert.Equal(t, []string{}, email.Attachments, "no PDF when the email settings do not attach it")
	assert.Equal(t, types.PlaybookApprovalModeAuto, email.Delivery)
}

func TestPlaybookPreview_StepAfterAMissedPromiseCitesIt(t *testing.T) {
	f, ctx := dunningFixture(t)

	resp, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:   json.RawMessage(matchAllConfig),
		Scenario: "promise_missed",
	})
	require.NoError(t, err)
	entries := resp.Timelines[0].Entries

	promise, ok := lo.Find(entries, func(e dto.PreviewEntry) bool { return e.Title == "Promise to pay" })
	require.True(t, ok)
	promised := promise.At.AddDate(0, 0, 7)
	missedLine := "You let us know payment would arrive by " + promised.Format("Jan 2")

	emails := lo.Filter(entries, func(e dto.PreviewEntry, _ int) bool { return e.Email != nil })
	require.Len(t, emails, 2)
	assert.NotContains(t, emails[0].Email.Body, "You let us know", "the first email comes before any promise")
	assert.Equal(t, "Promise missed", emails[1].Badge)
	assert.Contains(t, emails[1].Email.Body, "Hi Acme,\n\n"+missedLine)
}

func TestPlaybookPreview_Rejects(t *testing.T) {
	f, ctx := dunningFixture(t)
	_, err := f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{Config: json.RawMessage(`{"steps":[]}`)})
	requireKind(t, err, ierr.ErrValidation)
	_, err = f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:   json.RawMessage(matchAllConfig),
		Scenario: "angry",
	})
	requireKind(t, err, ierr.ErrValidation)
	_, err = f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{
		Config:     json.RawMessage(matchAllConfig),
		PlaybookID: "wfd_missing",
	})
	requireKind(t, err, ierr.ErrNotFound)
	f.setCollections(t, ctx, false)
	_, err = f.svc.PreviewPlaybook(ctx, dto.PreviewPlaybookRequest{Config: json.RawMessage(matchAllConfig)})
	requireKind(t, err, ierr.ErrPermissionDenied)
}

// finishedRun stores a completed Dunning run for the Playbook, as its final projection would after a JSON round trip.
func (f *playbookFixture) finishedRun(ctx context.Context, t *testing.T, playbookID string, outcome playbook.Outcome, paid int64, sentAt *time.Time, completedAt time.Time) {
	t.Helper()
	in := models.DunningProjectionInput{
		PlaybookID: playbookID,
		State: playbook.State{
			Outcome:  outcome,
			Promises: []playbook.Promise{},
		},
		Invoice: &models.DunningInvoice{
			AmountPaid: decimal.NewFromInt(paid),
			Currency:   "usd",
		},
	}
	if sentAt != nil {
		in.Steps = []models.DunningStepRecord{{
			StepID: "s1",
			Status: models.DunningStepSent,
			At:     *sentAt,
		}}
	}
	raw, err := json.Marshal(dunningRunOutput(in))
	require.NoError(t, err)
	var output types.WorkflowRunOutput
	require.NoError(t, json.Unmarshal(raw, &output))

	run := &workflow.WorkflowRun{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_RUN),
		WorkflowDefinitionID: playbookID,
		IdempotencyKey:       types.GenerateUUID(),
		RunStatus:            types.WorkflowRunStatusRunning,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.runs.Create(ctx, run))
	_, err = f.runs.MarkCompleted(ctx, run.ID, output, completedAt)
	require.NoError(t, err)
}

func TestPlaybookStats_InProgressAndRecovered(t *testing.T) {
	f, ctx := dunningFixture(t)
	high, err := f.svc.CreatePlaybook(ctx, dto.CreatePlaybookRequest{
		Name:   "High value",
		Config: json.RawMessage(highValueConfig),
	})
	require.NoError(t, err)
	now := clock.Now()
	daysAgo := func(d int) time.Time { return now.AddDate(0, 0, -d) }

	require.NoError(t, f.runs.Create(ctx, &workflow.WorkflowRun{
		ID:                   "wfr_running",
		WorkflowDefinitionID: high.ID,
		IdempotencyKey:       "k",
		RunStatus:            types.WorkflowRunStatusRunning,
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}))
	f.finishedRun(ctx, t, high.ID, playbook.OutcomePaid, 1000, lo.ToPtr(daysAgo(10)), daysAgo(2))
	f.finishedRun(ctx, t, high.ID, playbook.OutcomePaid, 250, lo.ToPtr(daysAgo(20)), daysAgo(5))
	f.finishedRun(ctx, t, high.ID, playbook.OutcomePaid, 7, nil, daysAgo(2))                    // sent nothing
	f.finishedRun(ctx, t, high.ID, playbook.OutcomePaid, 9, lo.ToPtr(daysAgo(70)), daysAgo(40)) // paid too long ago
	f.finishedRun(ctx, t, high.ID, playbook.OutcomePaid, 11, lo.ToPtr(daysAgo(45)), daysAgo(3)) // step long before the payment
	f.finishedRun(ctx, t, high.ID, playbook.OutcomeVoided, 13, lo.ToPtr(daysAgo(4)), daysAgo(3))

	got, err := f.svc.GetPlaybook(ctx, high.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Stats.InProgress)
	require.Len(t, got.Stats.Recovered30d, 1)
	assert.Equal(t, "usd", got.Stats.Recovered30d[0].Currency)
	assert.True(t, decimal.NewFromInt(1250).Equal(got.Stats.Recovered30d[0].Amount), got.Stats.Recovered30d[0].Amount.String())

	list, err := f.svc.ListPlaybooks(ctx, nil)
	require.NoError(t, err)
	catchAll := lo.LastOrEmpty(list.Items)
	assert.Zero(t, catchAll.Stats.InProgress)
	assert.Equal(t, []dto.PlaybookRecoveredAmount{}, catchAll.Stats.Recovered30d)
}
