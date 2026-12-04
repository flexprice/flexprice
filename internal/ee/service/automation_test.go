package service

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	sdktemporal "go.temporal.io/sdk/temporal"
	"testing"
	"time"
)

func TestAutomationInvoiceConditions(t *testing.T) {
	p := &invoiceAutomationProvider{}
	for _, tc := range []struct {
		name, field, op, value, fact string
		want, invalid                bool
	}{
		{"decimal greater", "remaining_balance", "gt", `"100.00"`, `"100.01"`, true, false},
		{"decimal equal", "remaining_balance", "eq", `"100.00"`, `"100"`, true, false},
		{"not greater", "remaining_balance", "gt", `"100"`, `"99.99"`, false, false},
		{"segment", "customer.segment", "eq", `"enterprise"`, `"Enterprise"`, true, false},
		{"unknown field", "tenant_id", "eq", `"other"`, `"other"`, false, true},
		{"typed amount", "remaining_balance", "gt", `100`, `"101"`, false, true},
		{"unknown operator", "status", "delete", `"FINALIZED"`, `"FINALIZED"`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := p.Match(automation.Condition{Field: tc.field, Operator: tc.op, Value: json.RawMessage(tc.value)}, automation.Resource{Facts: map[string]json.RawMessage{tc.field: json.RawMessage(tc.fact)}})
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, ok)
			}
		})
	}
}
func TestAutomationDefinitionValidation(t *testing.T) {
	s := &automationService{capabilities: map[string]string{"invoice_playbook": "invoice"}, providers: map[string]automation.ResourceProvider{"invoice": &invoiceAutomationProvider{}}, handlers: map[string]automation.ActionHandler{"send_email": &automationEmailHandler{}}}
	base := automation.Configuration{Name: "Follow up", Kind: "invoice_playbook", ResourceType: "invoice", Trigger: automation.Trigger{Type: "schedule", Schedule: automation.Schedule{Frequency: "daily", LocalTime: "09:00", Timezone: "Asia/Kolkata"}}, Actions: []automation.Action{{Key: "first", Type: "send_email", Position: 1, Timing: automation.Timing{Anchor: "invoice_due_date", OffsetDays: 3}, Email: &automation.Email{RecipientStrategy: "resource_billing_contact", Subject: "Invoice", Body: "Pay {{invoice}}", ReviewPolicy: "require_review"}}}}
	require.NoError(t, s.validate(base, true))
	for _, tc := range []struct {
		name   string
		mutate func(*automation.Configuration)
	}{
		{"unsupported resource", func(c *automation.Configuration) { c.ResourceType = "contract" }},
		{"unknown handler", func(c *automation.Configuration) { c.Actions[0].Type = "cancel_subscription" }},
		{"negative date", func(c *automation.Configuration) { c.Actions[0].Timing.OffsetDays = -3 }},
		{"invalid timezone", func(c *automation.Configuration) { c.Trigger.Schedule.Timezone = "Local" }},
		{"duplicate action", func(c *automation.Configuration) { c.Actions = append(c.Actions, c.Actions[0]) }},
		{"backwards sequence", func(c *automation.Configuration) {
			a := c.Actions[0]
			a.Key, a.Position, a.Timing.OffsetDays = "second", 2, 1
			c.Actions = append(c.Actions, a)
		}},
		{"unsupported recipients", func(c *automation.Configuration) { c.Actions[0].Email.RecipientStrategy = "arbitrary" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(base)
			var c automation.Configuration
			require.NoError(t, json.Unmarshal(b, &c))
			tc.mutate(&c)
			require.Error(t, s.validate(c, true))
		})
	}
	base.Actions[0].Email.Subject = ""
	require.NoError(t, s.validate(base, false))
	require.Error(t, s.validate(base, true))
	readiness := s.readiness(base)
	require.False(t, readiness.CanActivate)
	require.Equal(t, "actions[0].email.subject", readiness.Issues[0].Path)
}

type automationReviewRepo struct {
	automation.Repository
	drafts, published []*automation.Definition
	claims            []string
	state, revision   string
}

func (r *automationReviewRepo) Get(_ context.Context, id, revision string) (*automation.Definition, error) {
	definitions := r.drafts
	if revision != "" {
		definitions = append(append([]*automation.Definition(nil), r.drafts...), r.published...)
	}
	for _, d := range definitions {
		if d.ID == id && (revision == "" || d.RevisionID == revision) {
			return d, nil
		}
	}
	return nil, automationInvalid("revision not found")
}
func (r *automationReviewRepo) List(context.Context, string, int, ...automation.DefinitionFilter) ([]*automation.Definition, error) {
	return r.drafts, nil
}
func (r *automationReviewRepo) Claim(_ context.Context, d *automation.Definition, _ automation.Resource, _ []time.Time) (*automation.Execution, error) {
	r.claims = append(r.claims, d.ID)
	return &automation.Execution{}, nil
}
func (r *automationReviewRepo) MarkEvaluated(context.Context, string, string, time.Time) error {
	return nil
}
func (r *automationReviewRepo) PendingStarts(context.Context) ([]*automation.Execution, error) {
	return nil, nil
}
func (r *automationReviewRepo) Lifecycle(_ context.Context, _ string, _ int, state, revision string) error {
	r.state, r.revision = state, revision
	return nil
}
func (r *automationReviewRepo) Save(_ context.Context, d *automation.Definition, version int) error {
	d.State, d.Version, d.RevisionState = "active", version+1, "draft"
	d.PublishedRevisionID = r.drafts[0].PublishedRevisionID
	r.drafts[0] = d
	return nil
}

type automationReviewProvider struct{ invoiceAutomationProvider }

func (p *automationReviewProvider) Candidates(context.Context, string, int) ([]automation.Resource, error) {
	return []automation.Resource{{ID: "invoice", Anchor: clock.Now().Add(24 * time.Hour)}}, nil
}

type automationReviewTemporal struct{ temporalclient.TemporalClient }

func (c *automationReviewTemporal) IsHealthy(context.Context) bool { return true }

func (c *automationReviewTemporal) CreateSchedule(context.Context, models.CreateScheduleOptions) (models.ScheduleHandle, error) {
	return nil, nil
}

func TestAutomationPublishedPriorityAndPreview(t *testing.T) {
	ctx := reminderCtxFor("tenant_review", "env_review")
	f := newPlaybookFixture(t, ctx)
	config := automation.Configuration{Name: "Follow up", Kind: "invoice_playbook", ResourceType: "invoice", Trigger: automation.Trigger{Type: "schedule", Schedule: automation.Schedule{Frequency: "daily", LocalTime: "00:00", Timezone: "UTC"}}, Actions: []automation.Action{{Key: "first", Type: "send_email", Position: 1, Timing: automation.Timing{Anchor: "invoice_due_date", OffsetDays: 3}, Email: &automation.Email{RecipientStrategy: "resource_billing_contact", Subject: "Invoice", Body: "Pay", ReviewPolicy: "require_review"}}}}
	repo := &automationReviewRepo{}
	for i, id := range []string{"a", "b"} {
		published := &automation.Definition{ID: id, State: "active", Version: 2, RevisionID: id + "_published", RevisionState: "published", PublishedRevisionID: id + "_published", Configuration: config}
		published.Configuration.Priority = i + 1
		draft := *published
		draft.RevisionID, draft.RevisionState = id+"_draft", "draft"
		draft.Configuration.Priority = 2 - i
		repo.drafts = append(repo.drafts, &draft)
		repo.published = append(repo.published, published)
	}
	params := f.params(f.reminders)
	params.AutomationRepo = repo
	s := NewAutomationService(params, &automationReviewTemporal{}).(*automationService)
	s.providers["invoice"] = &automationReviewProvider{}
	preview, err := s.Preview(ctx, "a", "", "", 20)
	require.NoError(t, err)
	require.Len(t, preview.Matches, 1)
	require.False(t, preview.SideEffectsPerformed)
	require.Empty(t, repo.claims)
	require.NoError(t, s.Scan(ctx, automation.WorkflowInput{TenantID: "tenant_review", EnvironmentID: "env_review"}))
	require.Equal(t, []string{"a"}, repo.claims)
	for _, tc := range []struct {
		name, state, target, revision string
		valid                         bool
	}{
		{"publish selected draft", "active", "active", "a_draft", true},
		{"cannot republish published revision", "active", "active", "a_published", false},
		{"activation is not resume", "paused", "active", "", false},
		{"resume existing publication", "paused", "resume", "", true},
		{"resume cannot select draft", "paused", "resume", "a_draft", false},
		{"archived cannot resume", "archived", "resume", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo.drafts[0].State = tc.state
			repo.drafts[0].Configuration.Name = "Draft"
			if tc.target == "resume" {
				repo.drafts[0].Configuration.Name = ""
			}
			_, err := s.Lifecycle(ctx, "a", 2, tc.target, tc.revision)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, "active", repo.state)
				revision := tc.revision
				if tc.target == "resume" {
					revision = "a_published"
				}
				require.Equal(t, revision, repo.revision)
			} else {
				require.Error(t, err)
			}
		})
	}
	repo.drafts[0].State = "active"
	patched, err := s.Patch(ctx, "a", json.RawMessage(`{"expected_version":2,"description":"Changed"}`))
	require.NoError(t, err)
	require.Len(t, patched.Configuration.Actions, 1)
	require.Equal(t, "Changed", patched.Configuration.Description)
	patched, err = s.Patch(ctx, "a", json.RawMessage(`{"expected_version":3,"actions":[]}`))
	require.NoError(t, err)
	require.Empty(t, patched.Configuration.Actions)
	require.False(t, patched.Readiness.CanActivate)
	require.Len(t, repo.published[0].Configuration.Actions, 1)
}

type automationTickRepo struct {
	automation.Repository
	definition  *automation.Definition
	execution   *automation.Execution
	steps       []*automation.ActionExecution
	transitions []string
}

func (r *automationTickRepo) Get(context.Context, string, string) (*automation.Definition, error) {
	return r.definition, nil
}
func (r *automationTickRepo) GetExecution(context.Context, string, string) (*automation.Execution, error) {
	return r.execution, nil
}
func (r *automationTickRepo) Actions(context.Context, string) ([]*automation.ActionExecution, error) {
	return r.steps, nil
}
func (r *automationTickRepo) Transition(_ context.Context, _ *automation.Execution, a *automation.ActionExecution, state string, _ json.RawMessage, _ string) error {
	r.transitions = append(r.transitions, state)
	if a != nil {
		a.State = state
	} else {
		r.execution.State = state
	}
	return nil
}

type automationTickProvider struct {
	automation.ResourceProvider
	eligible bool
}

func (p *automationTickProvider) Load(context.Context, string) (automation.Resource, bool, error) {
	return automation.Resource{ID: "invoice"}, p.eligible, nil
}

type automationTickHandler struct {
	automation.ActionHandler
	calls int
	state string
}

func (h *automationTickHandler) Execute(context.Context, *automation.Definition, *automation.Execution, *automation.ActionExecution, automation.Resource, automation.Action) (string, json.RawMessage, error) {
	h.calls++
	return h.state, nil, nil
}
func TestAutomationExecutionStates(t *testing.T) {
	for _, tc := range []struct {
		name, state, action    string
		eligible, future, done bool
		calls                  int
		transitions            []string
	}{
		{"completed effect is not repeated", "active", "succeeded", true, false, true, 1, []string{"succeeded", "completed"}},
		{"approval waits", "active", "waiting_for_approval", true, false, false, 1, []string{"waiting_for_approval"}},
		{"paused holds", "paused", "succeeded", true, false, false, 0, nil},
		{"payment stops pending work", "active", "succeeded", false, false, true, 0, []string{"stopped"}},
		{"future timer", "active", "succeeded", true, true, false, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := reminderCtxFor("tenant_tick", "env_tick")
			f := newPlaybookFixture(t, ctx)
			due := clock.Now().Add(-time.Hour)
			if tc.future {
				due = clock.Now().Add(24 * time.Hour)
			}
			repo := &automationTickRepo{definition: &automation.Definition{ID: "auto", RevisionID: "revision", State: tc.state, Configuration: automation.Configuration{ResourceType: "invoice", Actions: []automation.Action{{Key: "first", Type: "send_email"}}}}, execution: &automation.Execution{ID: "execution", AutomationID: "auto", RevisionID: "revision", ResourceID: "invoice", State: "pending"}, steps: []*automation.ActionExecution{{ID: "step", ActionKey: "first", State: "pending", DueAt: due}}}
			handler := &automationTickHandler{state: tc.action}
			params := f.params(f.reminders)
			params.AutomationRepo = repo
			s := &automationService{ServiceParams: params, providers: map[string]automation.ResourceProvider{"invoice": &automationTickProvider{eligible: tc.eligible}}, handlers: map[string]automation.ActionHandler{"send_email": handler}}
			input := automation.WorkflowInput{TenantID: "tenant_tick", EnvironmentID: "env_tick", AutomationID: "auto", ExecutionID: "execution"}
			result, err := s.Tick(ctx, input)
			require.NoError(t, err)
			require.Equal(t, tc.done, result.Done)
			require.Equal(t, tc.calls, handler.calls)
			require.Equal(t, tc.transitions, repo.transitions)
			if tc.done {
				_, err = s.Tick(ctx, input)
				require.NoError(t, err)
				require.Equal(t, tc.calls, handler.calls)
			}
		})
	}
}

func TestAutomationEmailDeliveryStates(t *testing.T) {
	for _, tc := range []struct {
		delivery types.EmailDeliveryStatus
		want     string
	}{{types.EmailDeliveryStatusQueued, "queued"}, {types.EmailDeliveryStatusSent, "succeeded"}, {types.EmailDeliveryStatusDelivered, "succeeded"}, {types.EmailDeliveryStatusDeliveryDelayed, "queued"}, {types.EmailDeliveryStatusBounced, "failed"}, {types.EmailDeliveryStatusSuppressed, "failed"}, {types.EmailDeliveryStatusComplained, "failed"}, {types.EmailDeliveryStatusFailed, "failed"}, {types.EmailDeliveryStatusSkipped, "skipped"}} {
		t.Run(string(tc.delivery), func(t *testing.T) {
			ctx := reminderCtxFor("tenant", "env")
			f := newPlaybookFixture(t, ctx)
			key := playbookReminderEmailKey("action")
			require.NoError(t, f.logs.Create(ctx, &emaillog.EmailLog{ID: "email", EnvironmentID: "env", TemplateKey: types.EmailTemplateInvoicePaymentReminder, IdempotencyKey: &key, DeliveryStatus: tc.delivery, BaseModel: types.GetDefaultBaseModel(ctx)}))
			h := &automationEmailHandler{p: f.params(f.reminders)}
			state, result, err := h.Execute(ctx, nil, nil, &automation.ActionExecution{ID: "action"}, automation.Resource{}, automation.Action{Email: &automation.Email{RecipientStrategy: "resource_billing_contact", Subject: "Subject", Body: "Body", ReviewPolicy: "require_review"}})
			require.NoError(t, err)
			require.Equal(t, tc.want, state)
			require.JSONEq(t, `{"type":"email","id":"email"}`, string(result))
		})
	}
}

// scheduleStub is a Temporal client whose only working calls are IsHealthy and CreateSchedule.
type scheduleStub struct {
	temporalclient.TemporalClient
	err   error
	calls int
}

func (s *scheduleStub) IsHealthy(context.Context) bool { return true }

func (s *scheduleStub) CreateSchedule(context.Context, models.CreateScheduleOptions) (models.ScheduleHandle, error) {
	s.calls++
	return nil, s.err
}

// The coordinator schedule is shared by every automation of an environment, so activating a second automation finds
// it already there; that must not fail activation, whichever way Temporal reports it.
func TestAutomationEnsureScheduleToleratesExistingCoordinator(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"created", nil, false},
		{"sdk reports it already running", sdktemporal.ErrScheduleAlreadyRunning, false},
		{"server reports it already exists", serviceerror.NewAlreadyExists("schedule exists"), false},
		{"other failure", errors.New("temporal down"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &scheduleStub{err: tc.err}
			err := (&automationService{temporal: stub}).ensureSchedule(ctx)
			require.Equal(t, 1, stub.calls)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
