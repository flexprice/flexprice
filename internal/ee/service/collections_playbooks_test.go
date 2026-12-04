package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type playbookFixture struct {
	*reminderFixture
	store *testutil.InMemoryPlaybookStore
	users *testutil.InMemoryUserStore
	pb    PlaybookService
}

func newPlaybookFixture(t *testing.T, ctx context.Context) *playbookFixture {
	t.Helper()
	rf := newReminderFixture(t, ctx)
	f := &playbookFixture{reminderFixture: rf, store: testutil.NewInMemoryPlaybookStore(rf.invoices, rf.customers, rf.logs), users: testutil.NewInMemoryUserStore()}
	// Existing flow tests use midnight so they exercise execution regardless of the wall clock.
	require.NoError(t, rf.settings.Create(ctx, &settings.Setting{ID: types.GenerateUUIDWithPrefix("setting"), Key: types.SettingKeyPlaybooksConfig, Value: map[string]interface{}{"timezone": "UTC", "send_time": "00:00", "review_policy": "per_step"}, BaseModel: types.GetDefaultBaseModel(ctx)}))
	f.rebuild()
	return f
}

// rebuild makes the playbook service again from the fixture's current settings (call after withEmail).
func (f *playbookFixture) rebuild() {
	params := f.params(f.reminders)
	params.PlaybookRepo, params.PlaybookRunRepo, params.UserRepo = f.store, f.store, f.users
	f.pb = NewPlaybookService(params)
}

// steady turns the guardrails off so a test runs the same on any day of the week.
func steady(req *dto.UpdatePlaybookRequest) *dto.UpdatePlaybookRequest {
	req.MinGapDays, req.SkipWeekends = lo.ToPtr(0), lo.ToPtr(false)
	return req
}

// livePlaybook creates a playbook with the given audience and steps and activates it.
func (f *playbookFixture) livePlaybook(t *testing.T, ctx context.Context, name string, trigger types.PlaybookTrigger, audience types.PlaybookAudience, steps ...types.PlaybookStep) *dto.PlaybookResponse {
	t.Helper()
	created, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: name})
	require.NoError(t, err)
	saved, err := f.pb.Update(ctx, created.ID, steady(&dto.UpdatePlaybookRequest{
		Version: created.Version, Name: name, Trigger: trigger, Audience: audience, Steps: steps,
		Stops: []types.PlaybookStopCondition{types.PlaybookStopManuallyPaused},
	}))
	require.NoError(t, err)
	live, err := f.pb.Activate(ctx, saved.ID, &dto.PlaybookVersionRequest{Version: saved.Version})
	require.NoError(t, err)
	return live
}

func (f *playbookFixture) reminderFor(t *testing.T, ctx context.Context, invoiceID string) *collections.InvoiceReminder {
	t.Helper()
	r, ok := lo.Find(f.reminders.All(ctx), func(r *collections.InvoiceReminder) bool { return r.InvoiceID == invoiceID })
	require.True(t, ok, "no reminder for %s", invoiceID)
	return r
}

func pbEmail(id string, day int, tone types.ReminderTone, auto bool) types.PlaybookStep {
	return types.PlaybookStep{ID: id, Kind: types.PlaybookStepEmail, Day: day, Tone: tone, Subject: "{{invoice}} for {{customer}}", Body: "Hi {{customer}}, {{invoice}} for {{amount}} was due {{due_date}} ({{days_overdue}} days).", SendWithoutReview: auto}
}

var everyone = types.PlaybookAudience{Kind: types.PlaybookAudienceAll}

func TestPlaybook_CreateBlankAndFromTemplate(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)

	blank, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{})
	require.NoError(t, err)
	require.Equal(t, "Untitled playbook", blank.Name)
	require.Equal(t, types.PlaybookStateDraft, blank.State)
	require.Equal(t, 1, blank.Priority)
	require.Equal(t, 1, blank.Version)
	require.Len(t, blank.Steps, 1)
	require.Equal(t, []types.PlaybookStopCondition{types.PlaybookStopInvoicePaid, types.PlaybookStopManuallyPaused}, blank.Stops)
	require.Empty(t, blank.Problems, "the blank playbook is ready to go live")

	ent, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{TemplateID: "enterprise"})
	require.NoError(t, err)
	require.Equal(t, "Enterprise, account-managed", ent.Name)
	require.Equal(t, 2, ent.Priority)
	require.Equal(t, "enterprise", ent.TemplateID)
	require.Equal(t, types.PlaybookAudience{Kind: types.PlaybookAudienceSegment, Key: "segment", Value: "enterprise"}, ent.Audience)
	require.Equal(t, []int{7, 14, 21, 35}, lo.Map(ent.Steps, func(s types.PlaybookStep, _ int) int { return s.Day }))
	require.ElementsMatch(t, []string{"to", "assignee"}, lo.Map(ent.Problems, func(p types.PlaybookProblem, _ int) string { return p.Field }),
		"the template's alert and task need a recipient before it can go live")

	_, err = f.pb.Create(ctx, &dto.CreatePlaybookRequest{TemplateID: "nope"})
	requireKind(t, err, ierr.ErrValidation)

	templates, err := f.pb.ListTemplates(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"standard", "before-due", "enterprise", "high-value", "final-push"},
		lo.Map(templates.Items, func(t dto.PlaybookTemplateResponse, _ int) string { return t.ID }))
}

func TestPlaybook_UpdateRefusesStaleVersionAndKeepsLivePlaybooksReady(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	p, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "Chase"})
	require.NoError(t, err)

	draft := steady(&dto.UpdatePlaybookRequest{Version: p.Version, Name: "Chase", Trigger: types.PlaybookTriggerOverdue,
		Steps: []types.PlaybookStep{{ID: "s1", Kind: types.PlaybookStepEmail, Day: 3, Tone: types.ReminderToneFriendly}}})
	saved, err := f.pb.Update(ctx, p.ID, draft)
	require.NoError(t, err, "a draft may be incomplete")
	require.Equal(t, 2, saved.Version)
	require.Len(t, saved.Problems, 2)

	_, err = f.pb.Update(ctx, p.ID, draft)
	requireKind(t, err, ierr.ErrVersionConflict)

	_, err = f.pb.Activate(ctx, p.ID, &dto.PlaybookVersionRequest{Version: saved.Version})
	requireKind(t, err, ierr.ErrInvalidOperation)
	require.Len(t, playbookErrorDetails(err)["problems"], 2, "activation lists every problem, as the API returns it in details")

	draft.Version, draft.Steps = saved.Version, []types.PlaybookStep{pbEmail("s1", 3, types.ReminderToneFriendly, false)}
	saved, err = f.pb.Update(ctx, p.ID, draft)
	require.NoError(t, err)
	live, err := f.pb.Activate(ctx, p.ID, &dto.PlaybookVersionRequest{Version: saved.Version})
	require.NoError(t, err)
	require.Equal(t, types.PlaybookStateLive, live.State)
	require.NotNil(t, live.ActivatedAt)

	draft.Version, draft.Steps = live.Version, []types.PlaybookStep{{ID: "s1", Kind: types.PlaybookStepEmail, Day: 3, Tone: types.ReminderToneFriendly}}
	_, err = f.pb.Update(ctx, p.ID, draft)
	requireKind(t, err, ierr.ErrInvalidOperation)

	_, err = f.pb.Activate(ctx, p.ID, &dto.PlaybookVersionRequest{Version: live.Version})
	requireKind(t, err, ierr.ErrVersionConflict)
}

func TestPlaybook_UpdateRequestValidation(t *testing.T) {
	valid := func() *dto.UpdatePlaybookRequest {
		return &dto.UpdatePlaybookRequest{Version: 1, Name: "x", Trigger: types.PlaybookTriggerOverdue, Steps: []types.PlaybookStep{pbEmail("a", 3, types.ReminderToneFriendly, false)}}
	}
	cases := map[string]func(r *dto.UpdatePlaybookRequest){
		"no version":       func(r *dto.UpdatePlaybookRequest) { r.Version = 0 },
		"no trigger":       func(r *dto.UpdatePlaybookRequest) { r.Trigger = "" },
		"bad trigger":      func(r *dto.UpdatePlaybookRequest) { r.Trigger = "later" },
		"day too late":     func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Day = 181 },
		"day too early":    func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Day = -31 },
		"bad tone":         func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Tone = "angry" },
		"unknown variable": func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Body = "Hi {{first_name}}" },
		"duplicate ids": func(r *dto.UpdatePlaybookRequest) {
			r.Steps = append(r.Steps, pbEmail("a", 9, types.ReminderToneFirm, false))
		},
		"bad step id":  func(r *dto.UpdatePlaybookRequest) { r.Steps[0].ID = "has space" },
		"unknown kind": func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Kind = "sms" },
		"bad stop":     func(r *dto.UpdatePlaybookRequest) { r.Stops = []types.PlaybookStopCondition{"moon"} },
		"gap too long": func(r *dto.UpdatePlaybookRequest) { r.MinGapDays = lo.ToPtr(31) },
		"segment no value": func(r *dto.UpdatePlaybookRequest) {
			r.Audience = types.PlaybookAudience{Kind: types.PlaybookAudienceSegment}
		},
		"amount no currency": func(r *dto.UpdatePlaybookRequest) {
			r.Audience = types.PlaybookAudience{Kind: types.PlaybookAudienceAmountOver, Amount: lo.ToPtr(decimal.NewFromInt(5))}
		},
		"zero amount": func(r *dto.UpdatePlaybookRequest) {
			r.Audience = types.PlaybookAudience{Kind: types.PlaybookAudienceAmountOver, Amount: lo.ToPtr(decimal.Zero), Currency: "usd"}
		},
		"days zero": func(r *dto.UpdatePlaybookRequest) {
			r.Audience = types.PlaybookAudience{Kind: types.PlaybookAudienceDaysOverdueOver}
		},
		"too many":     func(r *dto.UpdatePlaybookRequest) { r.Steps = make([]types.PlaybookStep, 21) },
		"long subject": func(r *dto.UpdatePlaybookRequest) { r.Steps[0].Subject = string(make([]byte, 256)) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := valid()
			mutate(r)
			requireKind(t, r.Validate(), ierr.ErrValidation)
		})
	}

	r := valid()
	r.Audience = types.PlaybookAudience{Kind: types.PlaybookAudienceAmountOver, Amount: lo.ToPtr(decimal.NewFromInt(10)), Currency: " USD ", Days: 4, Value: "x"}
	r.Stops = []types.PlaybookStopCondition{types.PlaybookStopDisputeFiled, types.PlaybookStopDisputeFiled}
	require.NoError(t, r.Validate())
	require.Equal(t, types.PlaybookAudience{Kind: types.PlaybookAudienceAmountOver, Amount: lo.ToPtr(decimal.NewFromInt(10)), Currency: "usd"}, r.Audience, "fields of other kinds are dropped")
	require.Equal(t, []types.PlaybookStopCondition{types.PlaybookStopInvoicePaid, types.PlaybookStopDisputeFiled}, r.Stops, "invoice_paid is always on")
}

func TestPlaybook_Readiness(t *testing.T) {
	p := &collections.Playbook{Name: "x", Trigger: types.PlaybookTriggerBeforeDue, Steps: []types.PlaybookStep{
		pbEmail("late", 4, types.ReminderToneFriendly, false),
		{ID: "early", Kind: types.PlaybookStepEmail, Day: -2, Tone: types.ReminderToneFriendly, Subject: "s", Body: "b"},
		{ID: "alert", Kind: types.PlaybookStepInternal, Day: 5, Channel: types.PlaybookChannelEmail, To: "not-an-email", Note: "n"},
		{ID: "task", Kind: types.PlaybookStepTask, Day: 6, Note: "call", Assignee: &types.PlaybookTaskAssignee{Email: "ops@flex.test"}},
	}}
	require.Equal(t, []types.PlaybookProblem{
		{StepID: "early", Field: "send_without_review", Message: "A reminder before the due date is sent without review; turn on send without review"},
		{StepID: "alert", Field: "to", Message: "Enter a valid email address"},
	}, p.Problems())

	p = &collections.Playbook{Trigger: types.PlaybookTriggerBeforeDue, Steps: []types.PlaybookStep{{ID: "t", Kind: types.PlaybookStepTask, Day: 3}}}
	require.ElementsMatch(t, []string{"name", "assignee", "note", "steps", "trigger"}, lo.Map(p.Problems(), func(p types.PlaybookProblem, _ int) string { return p.Field }))
}

func TestPlaybook_ReorderAndDeleteRenumber(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	a, _ := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "A"})
	b, _ := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "B"})
	c, _ := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "C"})

	_, err := f.pb.Reorder(ctx, &dto.ReorderPlaybooksRequest{IDs: []string{c.ID, a.ID}})
	requireKind(t, err, ierr.ErrValidation)
	_, err = f.pb.Reorder(ctx, &dto.ReorderPlaybooksRequest{IDs: []string{c.ID, a.ID, a.ID}})
	requireKind(t, err, ierr.ErrValidation)

	list, err := f.pb.Reorder(ctx, &dto.ReorderPlaybooksRequest{IDs: []string{c.ID, a.ID, b.ID}})
	require.NoError(t, err)
	require.Equal(t, []string{"C", "A", "B"}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) string { return p.Name }))
	require.Equal(t, []int{1, 2, 3}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) int { return p.Priority }))

	require.NoError(t, f.pb.Delete(ctx, a.ID))
	list, err = f.pb.List(ctx, &dto.ListPlaybooksRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"C", "B"}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) string { return p.Name }))
	require.Equal(t, []int{1, 2}, lo.Map(list.Items, func(p *dto.PlaybookResponse, _ int) int { return p.Priority }))

	dup, err := f.pb.Duplicate(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "C (copy)", dup.Name)
	require.Equal(t, 3, dup.Priority)
	require.Equal(t, types.PlaybookStateDraft, dup.State)

	_, err = f.pb.Get(ctx, a.ID)
	requireKind(t, err, ierr.ErrNotFound)
}

func TestPlaybook_SupersededSteps(t *testing.T) {
	day0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	now := day0.AddDate(0, 0, 10).Add(9 * time.Hour)
	steps := []*collections.PlaybookStepRun{
		{ID: "1", RunID: "r", DueAt: day0, State: types.PlaybookStepRunPending},
		{ID: "2", RunID: "r", DueAt: day0.AddDate(0, 0, 7), State: types.PlaybookStepRunPending},
		{ID: "3", RunID: "r", DueAt: day0.AddDate(0, 0, 7), State: types.PlaybookStepRunPending},
		{ID: "4", RunID: "r", DueAt: day0.AddDate(0, 0, 14), State: types.PlaybookStepRunPending},
		{ID: "5", RunID: "r", DueAt: day0.AddDate(0, 0, 1), State: types.PlaybookStepRunDone},
		{ID: "6", RunID: "other", DueAt: day0, State: types.PlaybookStepRunPending},
	}
	require.Equal(t, []string{"1"}, lo.Map(supersededSteps(steps, now), func(s *collections.PlaybookStepRun, _ int) string { return s.ID }),
		"only steps older than each run's latest due day are skipped; steps sharing that day all run")
}

// playbookErrorDetails reads the details an error carries, as the error middleware renders them.
func playbookErrorDetails(err error) map[string]any {
	out := map[string]any{}
	for _, sdp := range errors.GetAllSafeDetails(err) {
		for _, payload := range sdp.SafeDetails {
			if raw, ok := strings.CutPrefix(payload, "__json__:"); ok {
				_ = json.Unmarshal([]byte(raw), &out)
			}
		}
	}
	return out
}

func TestPlaybook_TenantSettings(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	svc := NewSettingsService(f.params(f.reminders))
	_, err := svc.UpdateSettingByKey(ctx, types.SettingKeyPlaybooksConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"timezone": "Asia/Kolkata", "send_time": "09:15", "review_policy": "always_review"}})
	require.NoError(t, err)
	// Tenant policy is shared across environments but isolated from other tenants.
	cfg, err := GetSetting[types.PlaybooksConfig](svc.(*settingsService), reminderCtxFor("tenant_a", "env_b"), types.SettingKeyPlaybooksConfig)
	require.NoError(t, err)
	require.Equal(t, "Asia/Kolkata", cfg.Timezone)
	require.Equal(t, "always_review", cfg.ReviewPolicy)
	other, err := GetSetting[types.PlaybooksConfig](svc.(*settingsService), reminderCtxFor("tenant_b", "env_a"), types.SettingKeyPlaybooksConfig)
	require.NoError(t, err)
	require.Equal(t, "UTC", other.Timezone)
	require.Equal(t, "per_step", other.ReviewPolicy)
	_, err = svc.UpdateSettingByKey(ctx, types.SettingKeyPlaybooksConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"send_time": "25:00"}})
	requireKind(t, err, ierr.ErrValidation)
	_, err = svc.UpdateSettingByKey(ctx, types.SettingKeyPlaybooksConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"send_time": "10:30"}})
	require.NoError(t, err)
	cfg, err = GetSetting[types.PlaybooksConfig](svc.(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	require.NoError(t, err)
	require.Equal(t, "Asia/Kolkata", cfg.Timezone)
	require.Equal(t, "always_review", cfg.ReviewPolicy)
	require.NoError(t, svc.DeleteSettingByKey(ctx, types.SettingKeyPlaybooksConfig))
	cfg, err = GetSetting[types.PlaybooksConfig](svc.(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	require.NoError(t, err)
	require.Equal(t, "09:00", cfg.SendTime)
}

func TestPlaybook_BeforeDueReadinessUsesTenantPolicy(t *testing.T) {
	for _, policy := range []string{"automatic", "always_review"} {
		t.Run(policy, func(t *testing.T) {
			ctx := reminderCtxFor("tenant_a", "env_a")
			f := newPlaybookFixture(t, ctx)
			_, err := NewSettingsService(f.params(f.reminders)).UpdateSettingByKey(ctx, types.SettingKeyPlaybooksConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"review_policy": policy}})
			require.NoError(t, err)
			p, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "Early"})
			require.NoError(t, err)
			p, err = f.pb.Update(ctx, p.ID, steady(&dto.UpdatePlaybookRequest{Version: p.Version, Name: p.Name, Trigger: types.PlaybookTriggerBeforeDue, Audience: everyone, Steps: []types.PlaybookStep{pbEmail("one", -3, types.ReminderToneFriendly, false)}}))
			require.NoError(t, err)
			got, err := f.pb.Get(ctx, p.ID)
			require.NoError(t, err)
			_, err = f.pb.Activate(ctx, p.ID, &dto.PlaybookVersionRequest{Version: p.Version})
			if policy == "automatic" {
				require.Empty(t, got.Problems)
				require.NoError(t, err)
			} else {
				require.NotEmpty(t, got.Problems)
				require.Error(t, err)
			}
		})
	}
}

func TestPlaybook_EmailRetryAfterAnotherStepReusesDelivery(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	f.withEmail(t, ctx, emailsOn)
	f.rebuild()
	f.customer(t, ctx, "c1", "Acme", "ap@acme.test")
	f.overdue(t, ctx, "i1", "c1", 100, 3)
	customer, err := f.customers.Get(ctx, "c1")
	require.NoError(t, err)
	svc := &reminderService{ServiceParams: f.params(f.reminders)}
	for _, step := range []string{"a", "b", "a"} {
		_, _, err := svc.applyPlaybookStep(ctx, "i1", customer, reminderMail{tone: types.ReminderToneFriendly, subject: step, body: "Please pay"}, "p1", step, true, "cpsr_"+step, "run1")
		require.NoError(t, err)
	}
	emails := f.emails(t, ctx, "i1")
	require.Len(t, emails, 2)
	require.Equal(t, "b", f.reminderFor(t, ctx, "i1").Subject, "a retry does not replace the later step's reminder")
}

func TestPlaybook_ReorderRejectsStaleEditor(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	a, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "A"})
	require.NoError(t, err)
	b, err := f.pb.Create(ctx, &dto.CreatePlaybookRequest{Name: "B"})
	require.NoError(t, err)
	_, err = f.pb.Reorder(ctx, &dto.ReorderPlaybooksRequest{IDs: []string{b.ID, a.ID}})
	require.NoError(t, err)
	_, err = f.pb.Update(ctx, a.ID, &dto.UpdatePlaybookRequest{Version: a.Version, Name: "Old editor", Trigger: a.Trigger, Audience: a.Audience, Steps: a.Steps, Stops: a.Stops})
	requireKind(t, err, ierr.ErrVersionConflict)
}

func TestPlaybook_HigherPriorityMatchingUsesTargetInvoices(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	f.customer(t, ctx, "c1", "Acme", "ap@acme.test")
	for i := 0; i < 1002; i++ {
		f.overdue(t, ctx, fmt.Sprintf("invoice_%04d", i), "c1", 100, 3)
	}
	p := f.livePlaybook(t, ctx, "Higher", types.PlaybookTriggerOverdue, everyone, pbEmail("one", 3, types.ReminderToneFriendly, false))
	inv, err := f.invoices.Get(ctx, "invoice_1001")
	require.NoError(t, err)
	target := []collections.PlaybookCandidate{{InvoiceID: inv.ID, CustomerID: inv.CustomerID, DueDate: *inv.DueDate}}
	taken, err := f.pb.(*playbookService).takenByHigher(ctx, target, []*collections.Playbook{{ID: p.ID, Trigger: p.Trigger, Audience: p.Audience, Steps: p.Steps}}, clock.Now())
	require.NoError(t, err)
	require.True(t, taken[inv.ID])
}

func TestPlaybook_InternalNoticeIsNotExposedByInvoiceEmailAPIs(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newPlaybookFixture(t, ctx)
	f.withEmail(t, ctx, emailsOn)
	f.rebuild()
	f.customer(t, ctx, "c1", "Acme", "ap@acme.test")
	f.overdue(t, ctx, "i1", "c1", 100, 3)
	svc := NewEmailNotificationService(f.params(f.reminders))
	_, err := svc.QueueTeamNotice(ctx, TeamNotice{InvoiceID: "i1", CustomerID: "c1", StepRunID: "secret", Recipients: []string{"finance@acme.test"}, Subject: "Internal", Body: "Internal collection discussion"})
	require.NoError(t, err)
	list, err := svc.ListInvoiceEmails(ctx, "i1")
	require.NoError(t, err)
	require.Empty(t, list.Items)
	filter := types.NewEmailLogFilter()
	list, err = svc.ListEmails(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, list.Items)
	for _, prefix := range []string{"collections_notice:", "reminder:", "playbook_reminder:"} {
		require.Error(t, (&dto.SendInvoiceEmailRequest{IdempotencyKey: lo.ToPtr(prefix + "secret")}).Validate())
	}
}
