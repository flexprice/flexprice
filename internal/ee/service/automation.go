package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"errors"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	sdk "go.temporal.io/sdk/client"
	sdktemporal "go.temporal.io/sdk/temporal"
)

// AutomationService exposes central configuration and scoped execution operations.
type AutomationService interface {
	EmailPreview(context.Context, string, string, string) (render.Content, error)
	Patch(context.Context, string, json.RawMessage) (*automation.Definition, error)
	Create(context.Context, automation.Configuration) (*automation.Definition, error)
	Get(context.Context, string) (*automation.Definition, error)
	List(context.Context, string, int, automation.DefinitionFilter) ([]*automation.Definition, error)
	Update(context.Context, string, int, automation.Configuration) (*automation.Definition, error)
	Lifecycle(context.Context, string, int, string, string) (*automation.Definition, error)
	Preview(context.Context, string, string, string, int) (*automation.PreviewResult, error)
	Executions(context.Context, string, string, int) ([]*automation.Execution, error)
	Execution(context.Context, string, string) (map[string]any, error)
	Events(context.Context, string, string, string, int) ([]automation.Event, error)
	Scan(context.Context, automation.WorkflowInput) error
	Tick(context.Context, automation.WorkflowInput) (automation.TickResult, error)
}
type automationService struct {
	ServiceParams
	temporal     temporalclient.TemporalClient
	providers    map[string]automation.ResourceProvider
	handlers     map[string]automation.ActionHandler
	capabilities map[string]string
}

// NewAutomationService registers invoice facts and reusable email actions on the shared engine.
func NewAutomationService(p ServiceParams, tc temporalclient.TemporalClient) AutomationService {
	actions := NewAutomationActions(p)
	business := &automationBusinessHandler{p: p, actions: actions}
	service := &automationService{ServiceParams: p, temporal: tc, capabilities: map[string]string{"invoice_playbook": "invoice", "customer_playbook": "customer"}, providers: map[string]automation.ResourceProvider{"invoice": &invoiceAutomationProvider{repo: p.AutomationInvoiceRepo}}, handlers: map[string]automation.ActionHandler{"send_email": &automationEmailHandler{p: p}, "create_customer": business, "create_wallet": business, "create_subscription": business}}
	if repo := p.AutomationResources["customer"]; repo != nil {
		service.providers["customer"] = &customerAutomationProvider{repo: repo}
	}
	return service
}
func (s *automationService) scope(ctx context.Context) error {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return automationInvalid("tenant and environment are required")
	}
	return nil
}
func (s *automationService) resourceEnabled(ctx context.Context, resource string) error {
	if resource == "invoice" {
		return requireCollectionsEnabled(ctx, s.ServiceParams)
	}
	return nil
}
func (s *automationService) validate(c automation.Configuration, ready bool) error {
	provider, ok := s.providers[c.ResourceType]
	if !ok || s.capabilities[c.Kind] != c.ResourceType {
		return automationInvalid("unsupported automation resource or kind")
	}
	if len([]rune(c.Name)) > 255 || len(c.Actions) > 100 || len(c.Conditions) > 50 {
		return automationInvalid("automation configuration exceeds limits")
	}
	if ready && strings.TrimSpace(c.Name) == "" {
		return automationInvalid("name is required")
	}
	if c.Trigger.Type != "schedule" || c.Trigger.Schedule.Frequency != "daily" {
		return automationInvalid("only daily scheduled evaluation is supported")
	}
	if err := (types.PlaybooksConfig{Timezone: c.Trigger.Schedule.Timezone, SendTime: c.Trigger.Schedule.LocalTime, ReviewPolicy: "per_step"}).Validate(); err != nil {
		return err
	}
	for _, cond := range c.Conditions {
		if err := provider.Validate(cond); err != nil {
			return err
		}
	}
	keys := map[string]bool{}
	positions := map[int]bool{}
	for _, a := range c.Actions {
		if (c.ResourceType == "invoice" && a.Type != "send_email") || (c.ResourceType == "customer" && a.Type == "send_email") {
			return automationInvalid("action is incompatible with resource")
		}
		h, ok := s.handlers[a.Type]
		if !ok {
			return automationInvalid("unsupported action type")
		}
		if a.Key == "" || keys[a.Key] || positions[a.Position] || a.Position < 1 {
			return automationInvalid("invalid or duplicate action key, position or timing")
		}
		if err := provider.ValidateTiming(a.Timing); err != nil {
			return err
		}
		keys[a.Key] = true
		positions[a.Position] = true
		if ready {
			if err := h.Validate(a); err != nil {
				return err
			}
		}
	}
	if ready && len(c.Actions) == 0 {
		return automationInvalid("at least one action is required")
	}
	if ready {
		ordered := append([]automation.Action(nil), c.Actions...)
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].Position < ordered[j].Position })
		for i := 1; i < len(ordered); i++ {
			if ordered[i].Timing.OffsetDays < ordered[i-1].Timing.OffsetDays {
				return automationInvalid("action dates must follow sequence order")
			}
		}
	}
	return nil
}
func (s *automationService) Create(ctx context.Context, c automation.Configuration) (*automation.Definition, error) {
	if err := s.resourceEnabled(ctx, c.ResourceType); err != nil {
		return nil, err
	}
	if err := s.scope(ctx); err != nil {
		return nil, err
	}
	scoped, err := automationPolicyContext(ctx, s.ServiceParams)
	if err != nil {
		return nil, err
	}
	defaults := types.PlaybooksConfigFromContext(scoped)
	if c.Trigger.Type == "" {
		c.Trigger.Type = "schedule"
	}
	if c.Trigger.Schedule.Frequency == "" {
		c.Trigger.Schedule.Frequency = "daily"
	}
	if c.Trigger.Schedule.LocalTime == "" {
		c.Trigger.Schedule.LocalTime = defaults.SendTime
	}
	if c.Trigger.Schedule.Timezone == "" {
		c.Trigger.Schedule.Timezone = defaults.Timezone
	}
	if err := s.authorizeConfiguration(ctx, c); err != nil {
		return nil, err
	}
	if err := s.validate(c, false); err != nil {
		return nil, err
	}
	d := &automation.Definition{ID: types.GenerateUUIDWithPrefix("auto"), RevisionID: types.GenerateUUIDWithPrefix("arev"), Configuration: c}
	if err := s.AutomationRepo.Save(ctx, d, 0); err != nil {
		return nil, err
	}
	return s.Get(ctx, d.ID)
}
func (s *automationService) Get(ctx context.Context, id string) (*automation.Definition, error) {
	if err := s.scope(ctx); err != nil {
		return nil, err
	}
	d, err := s.AutomationRepo.Get(ctx, id, "")
	if err != nil {
		return nil, err
	}
	if err := s.resourceEnabled(ctx, d.Configuration.ResourceType); err != nil {
		return nil, err
	}
	readiness := s.readiness(d.Configuration)
	d.Readiness = &readiness
	return d, nil
}

func (s *automationService) readiness(c automation.Configuration) automation.Readiness {
	out := automation.Readiness{CanActivate: true, Issues: []automation.Issue{}}
	add := func(path, message string) {
		out.Issues = append(out.Issues, automation.Issue{Path: path, Code: "required", Message: message})
	}
	if strings.TrimSpace(c.Name) == "" {
		add("name", "Add a playbook name.")
	}
	if len(c.Actions) == 0 {
		add("actions", "Add at least one action.")
	}
	for i, a := range c.Actions {
		path := fmt.Sprintf("actions[%d].email", i)
		if a.Type != "send_email" {
			if h, ok := s.handlers[a.Type]; ok {
				if err := h.Validate(a); err != nil {
					out.Issues = append(out.Issues, automation.Issue{Path: fmt.Sprintf("actions[%d].config", i), Code: "invalid_configuration", Message: "Complete the supported business action configuration."})
				}
			}
			continue
		}
		if a.Email == nil {
			add(path, "Configure the email action.")
			continue
		}
		if strings.TrimSpace(a.Email.Subject) == "" {
			add(path+".subject", "Add an email subject.")
		}
		if strings.TrimSpace(a.Email.Body) == "" {
			add(path+".body", "Add an email message.")
		}
	}
	if err := s.validate(c, true); err != nil && len(out.Issues) == 0 {
		out.Issues = append(out.Issues, automation.Issue{Path: "configuration", Code: "invalid_configuration", Message: "Check supported recipients, review policy and action sequence dates."})
	}
	out.CanActivate = len(out.Issues) == 0
	return out
}
func (s *automationService) List(ctx context.Context, after string, limit int, filter automation.DefinitionFilter) ([]*automation.Definition, error) {
	if err := s.scope(ctx); err != nil {
		return nil, err
	}
	return s.AutomationRepo.List(ctx, after, pageSize(limit)+1, filter)
}
func pageSize(n int) int {
	if n < 1 {
		return 20
	}
	if n > 100 {
		return 100
	}
	return n
}
func (s *automationService) Update(ctx context.Context, id string, v int, c automation.Configuration) (*automation.Definition, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.ResourceType != current.Configuration.ResourceType || c.Kind != current.Configuration.Kind {
		return nil, automationInvalid("resource and kind are immutable")
	}
	if err = s.authorizeConfiguration(ctx, c); err != nil {
		return nil, err
	}
	if err = s.validate(c, false); err != nil {
		return nil, err
	}
	d := &automation.Definition{ID: id, RevisionID: types.GenerateUUIDWithPrefix("arev"), Configuration: c}
	if err = s.AutomationRepo.Save(ctx, d, v); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
func (s *automationService) Lifecycle(ctx context.Context, id string, v int, state, revision string) (*automation.Definition, error) {
	d, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if v < 1 || d.Version != v {
		return nil, ierr.NewError("stale automation version").Mark(ierr.ErrVersionConflict)
	}
	if state != "active" && state != "paused" && state != "archived" && state != "resume" {
		return nil, automationInvalid("invalid automation lifecycle")
	}
	if state == "paused" && d.State != "active" {
		return nil, automationInvalid("only active automations can be paused")
	}
	if state == "resume" {
		if d.State != "paused" || revision != "" || d.PublishedRevisionID == "" {
			return nil, automationInvalid("resume requires a paused automation and no draft revision")
		}
		revision = d.PublishedRevisionID
	} else if state == "active" && (d.State == "archived" || d.State == "paused") {
		return nil, automationInvalid("resume a paused automation before publishing; archived automations cannot be activated")
	}
	if state == "active" || state == "resume" {
		if revision == "" {
			return nil, automationInvalid("choose a draft revision to publish")
		}
		published, err := s.AutomationRepo.Get(ctx, id, revision)
		if err != nil {
			return nil, err
		}
		if state == "active" && published.RevisionState != "draft" {
			return nil, automationInvalid("activation requires a draft revision")
		}
		if err = s.authorizeConfiguration(ctx, published.Configuration); err != nil {
			return nil, err
		}
		if err = s.validate(published.Configuration, true); err != nil {
			return nil, err
		}
		if err = s.ensureSchedule(ctx); err != nil {
			return nil, err
		}
		state = "active"
	}
	if err = s.AutomationRepo.Lifecycle(ctx, id, v, state, revision); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
func (s *automationService) ensureSchedule(ctx context.Context) error {
	if s.temporal == nil || !s.temporal.IsHealthy(ctx) {
		return ierr.NewError("Temporal is unavailable; activation was not committed").Mark(ierr.ErrServiceUnavailable)
	}
	id := "automation-scan:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)
	// A bounded coordinator tick dispatches definitions only at their configured local schedule.
	_, err := s.temporal.CreateSchedule(ctx, models.CreateScheduleOptions{ID: id, Spec: sdk.ScheduleSpec{Intervals: []sdk.ScheduleIntervalSpec{{Every: time.Minute}}}, Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP, Action: &sdk.ScheduleWorkflowAction{Workflow: "AutomationScanWorkflow", TaskQueue: types.TemporalTaskQueueCron.String(), Args: []any{automation.WorkflowInput{TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx)}}}})
	if err != nil {
		// The coordinator is one schedule per environment, so it already exists once any automation there went
		// live. The SDK reports that as ErrScheduleAlreadyRunning; the server as serviceerror.AlreadyExists.
		var exists *serviceerror.AlreadyExists
		if errors.As(err, &exists) || errors.Is(err, sdktemporal.ErrScheduleAlreadyRunning) {
			return nil
		}
		return err
	}
	return nil
}
func (s *automationService) matches(d *automation.Definition, res automation.Resource) (bool, error) {
	p := s.providers[d.Configuration.ResourceType]
	if p == nil {
		return false, automationInvalid("unknown resource provider")
	}
	for _, c := range d.Configuration.Conditions {
		ok, err := p.Match(c, res)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}
func (s *automationService) Preview(ctx context.Context, id, revision, after string, limit int) (*automation.PreviewResult, error) {
	if err := s.scope(ctx); err != nil {
		return nil, err
	}
	d, err := s.AutomationRepo.Get(ctx, id, revision)
	if err != nil {
		return nil, err
	}
	if err := s.resourceEnabled(ctx, d.Configuration.ResourceType); err != nil {
		return nil, err
	}
	limit = pageSize(limit)
	res, err := s.providers[d.Configuration.ResourceType].Candidates(ctx, after, limit+1)
	if err != nil {
		return nil, err
	}
	out := &automation.PreviewResult{AutomationID: id, RevisionID: d.RevisionID, EvaluatedAt: clock.Now(), Matches: []automation.PreviewMatch{}, Readiness: s.readiness(d.Configuration)}
	if len(res) > limit {
		res = res[:limit]
		out.Pagination.HasMore = true
		cursor := res[len(res)-1].ID
		out.Pagination.NextCursor = &cursor
	}
	scoped, err := automationPolicyContext(ctx, s.ServiceParams)
	if err != nil {
		return nil, err
	}
	policy := types.PlaybooksConfigFromContext(scoped)
	calendar := types.PlaybooksConfig{Timezone: d.Configuration.Trigger.Schedule.Timezone, SendTime: d.Configuration.Trigger.Schedule.LocalTime, ReviewPolicy: "per_step"}
	for _, x := range res {
		ok, err := s.matches(d, x)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		m := automation.PreviewMatch{ResourceID: x.ID, ResourceType: d.Configuration.ResourceType, MatchedConditions: []string{}, PlannedActions: []automation.PlannedAction{}}
		for _, c := range d.Configuration.Conditions {
			m.MatchedConditions = append(m.MatchedConditions, c.Field)
		}
		for _, a := range d.Configuration.Actions {
			due := calendar.DueAt(x.Anchor, a.Timing.OffsetDays)
			if calendar.Day(due).Before(calendar.Day(out.EvaluatedAt)) {
				continue
			}
			auto := a.Email != nil && a.Email.ReviewPolicy == "automatic_if_allowed" && policy.AutoSend(true)
			if a.Email != nil && a.Email.ReviewPolicy == "inherit" {
				auto = policy.ReviewPolicy == "automatic"
			}
			m.PlannedActions = append(m.PlannedActions, automation.PlannedAction{ActionKey: a.Key, DueAt: due, RequiresApproval: a.Type == "send_email" && !auto})
		}
		out.Matches = append(out.Matches, m)
	}
	return out, nil
}

func (s *automationService) Executions(ctx context.Context, id, after string, limit int) ([]*automation.Execution, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	return s.AutomationRepo.Executions(ctx, id, after, pageSize(limit)+1)
}
func (s *automationService) Execution(ctx context.Context, id, eid string) (map[string]any, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	e, err := s.AutomationRepo.GetExecution(ctx, id, eid)
	if err != nil {
		return nil, err
	}
	a, err := s.AutomationRepo.Actions(ctx, eid)
	return map[string]any{"execution": e, "actions": a}, err
}
func (s *automationService) Events(ctx context.Context, id, eid, after string, limit int) ([]automation.Event, error) {
	if _, err := s.Execution(ctx, id, eid); err != nil {
		return nil, err
	}
	return s.AutomationRepo.Events(ctx, eid, after, pageSize(limit)+1)
}
func automationContext(ctx context.Context, in automation.WorkflowInput) context.Context {
	return types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
}
func (s *automationService) Scan(ctx context.Context, in automation.WorkflowInput) error {
	ctx = automationContext(ctx, in)
	if err := s.scope(ctx); err != nil {
		return err
	}
	all := []*automation.Definition{}
	after := ""
	for {
		list, err := s.AutomationRepo.List(ctx, after, 100)
		if err != nil {
			return err
		}
		all = append(all, list...)
		if len(list) < 100 {
			break
		}
		after = list[len(list)-1].ID
	}
	var failures []error
	published := []*automation.Definition{}
	for _, entry := range all {
		if entry.State != "active" {
			continue
		}
		d, err := s.AutomationRepo.Get(ctx, entry.ID, entry.PublishedRevisionID)
		if err != nil {
			return err
		}
		if err := s.resourceEnabled(ctx, d.Configuration.ResourceType); err != nil {
			if ierr.IsPermissionDenied(err) {
				continue
			}
			return err
		}
		published = append(published, d)
	}
	sort.Slice(published, func(i, j int) bool {
		a, b := published[i], published[j]
		if a.Configuration.Priority == b.Configuration.Priority {
			return a.ID < b.ID
		}
		return a.Configuration.Priority < b.Configuration.Priority
	})
	for index, entry := range published {
		if entry.State != "active" {
			continue
		}
		d := entry
		if d.NextEvaluationAt != nil && d.NextEvaluationAt.After(clock.Now()) {
			continue
		}
		failuresBefore := len(failures)
		cfg := types.PlaybooksConfig{Timezone: d.Configuration.Trigger.Schedule.Timezone, SendTime: d.Configuration.Trigger.Schedule.LocalTime, ReviewPolicy: "per_step"}
		now := clock.Now()
		if now.Before(cfg.DueAt(now, 0)) {
			continue
		}
		cursor := ""
		for {
			res, err := s.providers[d.Configuration.ResourceType].Candidates(ctx, cursor, 100)
			if err != nil {
				failures = append(failures, err)
				break
			}
			for _, x := range res {
				ok, err := s.matches(d, x)
				if err != nil {
					failures = append(failures, err)
					continue
				}
				if !ok {
					continue
				}
				blocked := false
				for _, higher := range published[:index] {
					if higher.Configuration.ResourceType != d.Configuration.ResourceType {
						continue
					}
					match, err := s.matches(higher, x)
					if err != nil {
						failures = append(failures, err)
						blocked = true
						break
					}
					if match {
						blocked = true
						break
					}
				}
				if blocked {
					continue
				}
				due := make([]time.Time, len(d.Configuration.Actions))
				future := false
				for i, a := range d.Configuration.Actions {
					at := cfg.DueAt(x.Anchor, a.Timing.OffsetDays)
					if !cfg.Day(at).Before(cfg.Day(now)) {
						due[i] = at
						future = true
					}
				}
				if !future {
					continue
				}
				if _, err = s.AutomationRepo.Claim(ctx, d, x, due); err != nil {
					failures = append(failures, err)
				}
			}
			if len(res) < 100 {
				break
			}
			cursor = res[len(res)-1].ID
		}
		if len(failures) == failuresBefore {
			if err := s.AutomationRepo.MarkEvaluated(ctx, d.ID, d.RevisionID, cfg.DueAt(now, 1)); err != nil {
				failures = append(failures, err)
			}
		}
	}
	pending, err := s.AutomationRepo.PendingStarts(ctx)
	if err != nil {
		return err
	}
	for _, e := range pending {
		input := in
		input.AutomationID = e.AutomationID
		input.ExecutionID = e.ID
		_, err := s.temporal.StartWorkflow(ctx, models.StartWorkflowOptions{ID: "automation-execution:" + e.ID, TaskQueue: types.TemporalTaskQueueCron.String(), WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY}, "AutomationExecutionWorkflow", input)
		if err != nil {
			var started *serviceerror.WorkflowExecutionAlreadyStarted
			if !errors.As(err, &started) {
				failures = append(failures, err)
				continue
			}
		}
		if err = s.AutomationRepo.MarkStarted(ctx, e.ID); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
func (s *automationService) Tick(ctx context.Context, in automation.WorkflowInput) (automation.TickResult, error) {
	ctx = automationContext(ctx, in)
	out := automation.TickResult{NextAt: clock.Now().Add(time.Minute)}
	if err := s.scope(ctx); err != nil {
		return out, err
	}
	// The scope lock also serializes effects with pause/archive and retry recovery.
	err := s.DB.WithTx(ctx, func(tx context.Context) error {
		if err := s.DB.LockWithWait(tx, postgresAutomationLock(tx)); err != nil {
			return err
		}
		e, err := s.AutomationRepo.GetExecution(tx, in.AutomationID, in.ExecutionID)
		if err != nil {
			return err
		}
		if e.State == "stopped" || e.State == "completed" || e.State == "failed" {
			out.Done = true
			return nil
		}
		d, err := s.AutomationRepo.Get(tx, e.AutomationID, e.RevisionID)
		if err != nil {
			return err
		}
		if d.State == "archived" {
			out.Done = true
			return s.AutomationRepo.Transition(tx, e, nil, "stopped", nil, "automation_archived")
		}
		if d.State != "active" {
			return nil
		}
		if err := s.resourceEnabled(tx, d.Configuration.ResourceType); err != nil {
			if ierr.IsPermissionDenied(err) {
				return nil
			}
			return err
		}
		provider := s.providers[d.Configuration.ResourceType]
		res, eligible, err := provider.Load(tx, e.ResourceID)
		if err != nil {
			return err
		}
		if eligible {
			eligible, err = s.matches(d, res)
			if err != nil {
				return err
			}
		}
		if !eligible {
			out.Done = true
			return s.AutomationRepo.Transition(tx, e, nil, "stopped", nil, "resource_no_longer_eligible")
		}
		steps, err := s.AutomationRepo.Actions(tx, e.ID)
		if err != nil {
			return err
		}
		for _, step := range steps {
			if step.State == "succeeded" || step.State == "skipped" || step.State == "cancelled" {
				continue
			}
			if step.State == "failed" {
				out.Done = true
				return s.AutomationRepo.Transition(tx, e, nil, "failed", nil, "action_failed")
			}
			if step.DueAt.After(clock.Now()) {
				out.NextAt = step.DueAt
				return nil
			}
			var action *automation.Action
			for i := range d.Configuration.Actions {
				if d.Configuration.Actions[i].Key == step.ActionKey {
					action = &d.Configuration.Actions[i]
					break
				}
			}
			if action == nil {
				return automationInvalid("published action is missing")
			}
			handler := s.handlers[action.Type]
			state, result, err := handler.Execute(tx, d, e, step, res, *action)
			if err != nil {
				return err
			}
			if state != step.State {
				if err = s.AutomationRepo.Transition(tx, e, step, state, result, ""); err != nil {
					return err
				}
			}
			if state != "succeeded" {
				return nil
			}
		}
		out.Done = true
		return s.AutomationRepo.Transition(tx, e, nil, "completed", nil, "")
	})
	return out, err
}

type invoiceAutomationProvider struct{ repo automation.ResourceRepository }

func (p *invoiceAutomationProvider) Candidates(ctx context.Context, after string, limit int) ([]automation.Resource, error) {
	return p.repo.Candidates(ctx, after, limit)
}
func (p *invoiceAutomationProvider) Load(ctx context.Context, id string) (automation.Resource, bool, error) {
	return p.repo.Load(ctx, id)
}
func (p *invoiceAutomationProvider) Validate(c automation.Condition) error {
	if c.Operator != "eq" && c.Operator != "gt" {
		return automationInvalid("unsupported condition operator")
	}
	switch c.Field {
	case "status", "currency", "customer.segment":
		if c.Operator != "eq" {
			return automationInvalid("string condition requires eq")
		}
		var v string
		if json.Unmarshal(c.Value, &v) != nil {
			return automationInvalid("condition value must be a string")
		}
	case "remaining_balance":
		var v string
		if json.Unmarshal(c.Value, &v) != nil {
			return automationInvalid("amount must be a decimal string")
		}
		if _, err := decimal.NewFromString(v); err != nil {
			return automationInvalid("invalid decimal condition")
		}
	default:
		return automationInvalid("unsupported invoice condition")
	}
	return nil
}
func (p *invoiceAutomationProvider) Match(c automation.Condition, res automation.Resource) (bool, error) {
	if err := p.Validate(c); err != nil {
		return false, err
	}
	return matchAutomationCondition(c, res)
}

func matchAutomationCondition(c automation.Condition, res automation.Resource) (bool, error) {
	var a, b string
	if err := json.Unmarshal(res.Facts[c.Field], &a); err != nil {
		return false, err
	}
	if err := json.Unmarshal(c.Value, &b); err != nil {
		return false, err
	}
	if c.Field == "remaining_balance" {
		x, err := decimal.NewFromString(a)
		if err != nil {
			return false, err
		}
		y, _ := decimal.NewFromString(b)
		if c.Operator == "gt" {
			return x.GreaterThan(y), nil
		}
		return x.Equal(y), nil
	}
	return strings.EqualFold(a, b), nil
}

func (s *automationService) Patch(ctx context.Context, id string, body json.RawMessage) (*automation.Definition, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	req := current.Configuration
	if err = json.Unmarshal(body, &req); err != nil {
		return nil, automationInvalid("invalid configuration patch")
	}
	var version struct {
		ExpectedVersion int `json:"expected_version"`
	}
	if err = json.Unmarshal(body, &version); err != nil {
		return nil, automationInvalid("invalid version")
	}
	return s.Update(ctx, id, version.ExpectedVersion, req)
}

func (p *invoiceAutomationProvider) ValidateTiming(t automation.Timing) error {
	if t.Anchor != "invoice_due_date" || t.OffsetDays < 0 || t.OffsetDays > 365 {
		return automationInvalid("invoice action timing must be due-date-relative with an offset from 0 to 365")
	}
	return nil
}
