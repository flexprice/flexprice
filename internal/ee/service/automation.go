package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// AutomationService authors, publishes and operates Playbooks.
type AutomationService interface {
	Catalog(ctx context.Context) (*dto.CatalogResponse, error)
	Create(ctx context.Context, req *dto.CreateAutomationRequest) (*dto.AutomationResponse, error)
	Get(ctx context.Context, id string) (*dto.AutomationResponse, error)
	List(ctx context.Context, f automation.ListFilter) (*dto.ListAutomationsResponse, error)
	SaveDraft(ctx context.Context, id string, req *dto.SaveDraftRequest) (*dto.AutomationResponse, error)
	DiscardDraft(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	Publish(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	Pause(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	Resume(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	Archive(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	ListRevisions(ctx context.Context, id string) ([]*automation.Revision, error)
	RestoreRevision(ctx context.Context, id, revisionID string, req *dto.VersionedRequest) (*dto.AutomationResponse, error)
	Preview(ctx context.Context, id string, req *dto.PreviewAutomationRequest) (*dto.PreviewAutomationResponse, error)

	StartRun(ctx context.Context, id string, req *dto.StartRunRequest) (*automation.Run, error)
	ListRuns(ctx context.Context, f automation.RunFilter) (*dto.ListRunsResponse, error)
	GetRun(ctx context.Context, runID string) (*dto.RunResponse, error)
	ListResults(ctx context.Context, f automation.ResultFilter) (*dto.ListResultsResponse, error)
	Stats(ctx context.Context, id string, days int) (*dto.AutomationStatsResponse, error)
	Decide(ctx context.Context, resultID string, req *dto.DecideRequest) (*dto.StepResultView, error)

	// HandleSystemEvent starts runs of active Playbooks whose trigger is this event.
	HandleSystemEvent(ctx context.Context, event *types.WebhookEvent)
}

// previewScanLimit bounds how many records a preview reads.
const previewScanLimit = 5000

type automationService struct {
	ServiceParams
	temporalClient temporalclient.TemporalClient
}

// NewAutomationService builds the Playbooks service. temporalClient manages schedules; it may be nil in tests,
// where schedules are not managed.
func NewAutomationService(params ServiceParams, temporalClient temporalclient.TemporalClient) AutomationService {
	return &automationService{ServiceParams: params, temporalClient: temporalClient}
}

func (s *automationService) catalog(ctx context.Context) automationCatalog {
	return automationCatalog{ctx: ctx, resources: automationAdapters(s.ServiceParams), actions: automationActions(s.ServiceParams)}
}

func (s *automationService) Catalog(ctx context.Context) (*dto.CatalogResponse, error) {
	cat := s.catalog(ctx)
	out := &dto.CatalogResponse{}
	for _, name := range []string{ResourceInvoice, ResourceCustomer, ResourceSubscription} {
		out.Resources = append(out.Resources, cat.resources[name].Spec())
	}
	names := lo.Keys(cat.actions)
	sort.Strings(names)
	for _, name := range names {
		why := cat.actions[name].Unavailable(ctx)
		out.Actions = append(out.Actions, dto.CatalogAction{ActionSpec: cat.actions[name].Spec(), Available: why == "", UnavailableReason: why})
	}
	cfg, err := GetSetting[types.PlaybooksConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	if err != nil {
		return nil, err
	}
	out.Controls.RequireReview = cfg.RequireReview
	return out, nil
}

func (s *automationService) validationError(issues []automation.Issue) error {
	return ierr.NewError("playbook configuration is invalid").
		WithHint(issues[0].Message).
		WithReportableDetails(map[string]any{"issues": issues}).
		Mark(ierr.ErrValidation)
}

func triggerFields(d automation.Definition) (string, *string) {
	t := d.Trigger.Type
	if t == "" {
		t = automation.TriggerManual
	}
	if t == automation.TriggerEvent && d.Trigger.Event != "" {
		return t, lo.ToPtr(d.Trigger.Event)
	}
	return t, nil
}

func (s *automationService) Create(ctx context.Context, req *dto.CreateAutomationRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	def := *req.Definition
	if issues := automation.Validate(&def, s.catalog(ctx), req.Name, false); len(issues) > 0 {
		return nil, s.validationError(issues)
	}
	a := &automation.Automation{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION),
		EnvironmentID: types.GetEnvironmentID(ctx),
		ResourceType:  def.Target.Resource,
		State:         automation.StateDraft,
		Version:       1,
		Name:          strings.TrimSpace(req.Name),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	a.TriggerType, a.TriggerEvent = triggerFields(def)
	rev := &automation.Revision{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_REVISION),
		EnvironmentID:  a.EnvironmentID,
		AutomationID:   a.ID,
		RevisionNumber: 1,
		State:          automation.RevisionDraft,
		Name:           a.Name,
		Description:    req.Description,
		Definition:     def,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	a.DraftRevisionID = lo.ToPtr(rev.ID)
	if err := s.AutomationRepo.Create(ctx, a, rev); err != nil {
		return nil, err
	}
	return s.Get(ctx, a.ID)
}

func (s *automationService) Get(ctx context.Context, id string) (*dto.AutomationResponse, error) {
	a, err := s.AutomationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &dto.AutomationResponse{Automation: a, Issues: []automation.Issue{}}
	if a.DraftRevisionID != nil {
		if out.Draft, err = s.AutomationRepo.GetRevision(ctx, *a.DraftRevisionID); err != nil {
			return nil, err
		}
	}
	if a.PublishedRevisionID != nil {
		if out.Published, err = s.AutomationRepo.GetRevision(ctx, *a.PublishedRevisionID); err != nil {
			return nil, err
		}
	}
	if rev := lo.CoalesceOrEmpty(out.Draft, out.Published); rev != nil {
		out.Issues = lo.CoalesceSliceOrEmpty(automation.Validate(&rev.Definition, s.catalog(ctx), rev.Name, true), []automation.Issue{})
	}
	out.NextRunAt = s.nextRunAt(ctx, a)
	return out, nil
}

func (s *automationService) List(ctx context.Context, f automation.ListFilter) (*dto.ListAutomationsResponse, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	if len(f.States) == 0 {
		f.States = []string{automation.StateDraft, automation.StateActive, automation.StatePaused}
	}
	list, total, err := s.AutomationRepo.List(ctx, f)
	if err != nil {
		return nil, err
	}
	out := &dto.ListAutomationsResponse{Items: []*dto.AutomationSummary{}, Total: total, Limit: f.Limit, Offset: f.Offset}
	for _, a := range list {
		item := &dto.AutomationSummary{Automation: a, HasDraftChanges: a.DraftRevisionID != nil, Issues: []automation.Issue{}}
		var rev *automation.Revision
		if a.PublishedRevisionID != nil {
			if rev, err = s.AutomationRepo.GetRevision(ctx, *a.PublishedRevisionID); err != nil {
				return nil, err
			}
			item.PublishedNumber = lo.ToPtr(rev.RevisionNumber)
		}
		if a.DraftRevisionID != nil {
			if rev, err = s.AutomationRepo.GetRevision(ctx, *a.DraftRevisionID); err != nil {
				return nil, err
			}
			item.Issues = lo.CoalesceSliceOrEmpty(automation.Validate(&rev.Definition, s.catalog(ctx), rev.Name, true), []automation.Issue{})
		}
		if rev != nil {
			item.Description = rev.Description
			item.Trigger = describeTrigger(rev.Definition.Trigger)
		}
		runs, _, err := s.AutomationRepo.ListRuns(ctx, automation.RunFilter{AutomationID: a.ID, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 {
			item.LastRun = runs[0]
		}
		_, waiting, err := s.AutomationRepo.ListResults(ctx, automation.ResultFilter{AutomationID: a.ID, States: []string{automation.ResultWaiting}, Undecided: true, Limit: 1})
		if err != nil {
			return nil, err
		}
		item.WaitingApprovals = waiting
		item.NextRunAt = s.nextRunAt(ctx, a)
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func describeTrigger(t automation.Trigger) string {
	switch t.Type {
	case automation.TriggerSchedule:
		if t.Schedule == nil {
			return "On a schedule"
		}
		switch t.Schedule.Frequency {
		case automation.FrequencyHourly:
			return "Every hour"
		case automation.FrequencyDaily:
			return fmt.Sprintf("Daily at %s %s", t.Schedule.LocalTime, t.Schedule.Timezone)
		case automation.FrequencyWeekly:
			return fmt.Sprintf("Weekly at %s %s", t.Schedule.LocalTime, t.Schedule.Timezone)
		case automation.FrequencyMonthly:
			return fmt.Sprintf("Monthly at %s %s", t.Schedule.LocalTime, t.Schedule.Timezone)
		}
		return "On a schedule"
	case automation.TriggerEvent:
		return "When " + t.Event
	}
	return "Run on demand"
}

// editable returns the automation after checking its version, refusing archived Playbooks.
func (s *automationService) editable(ctx context.Context, id string, version int) (*automation.Automation, error) {
	a, err := s.AutomationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.Version != version {
		return nil, ierr.NewError("playbook changed").
			WithHint("This Playbook was changed by someone else. Reload it and try again.").
			Mark(ierr.ErrVersionConflict)
	}
	if a.State == automation.StateArchived {
		return nil, ierr.NewError("playbook archived").WithHint("Archived Playbooks cannot change.").Mark(ierr.ErrInvalidOperation)
	}
	return a, nil
}

func (s *automationService) SaveDraft(ctx context.Context, id string, req *dto.SaveDraftRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	def := *req.Definition
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		a, err := s.editable(ctx, id, req.ExpectedVersion)
		if err != nil {
			return err
		}
		if def.Target.Resource != a.ResourceType {
			return ierr.NewError("resource cannot change").
				WithHintf("This Playbook evaluates %s records; create a new Playbook for other records.", a.ResourceType).
				Mark(ierr.ErrValidation)
		}
		if issues := automation.Validate(&def, s.catalog(ctx), req.Name, false); len(issues) > 0 {
			return s.validationError(issues)
		}
		name := strings.TrimSpace(req.Name)
		if a.DraftRevisionID == nil {
			n, err := s.AutomationRepo.NextRevisionNumber(ctx, a.ID)
			if err != nil {
				return err
			}
			rev := &automation.Revision{
				ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_REVISION),
				EnvironmentID:  a.EnvironmentID,
				AutomationID:   a.ID,
				RevisionNumber: n,
				State:          automation.RevisionDraft,
				Name:           name,
				Description:    req.Description,
				Definition:     def,
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}
			if err := s.AutomationRepo.CreateRevision(ctx, rev); err != nil {
				return err
			}
			a.DraftRevisionID = lo.ToPtr(rev.ID)
		} else {
			rev, err := s.AutomationRepo.GetRevision(ctx, *a.DraftRevisionID)
			if err != nil {
				return err
			}
			rev.Name, rev.Description, rev.Definition = name, req.Description, def
			if err := s.AutomationRepo.UpdateRevision(ctx, rev); err != nil {
				return err
			}
		}
		// The list shows the published name and trigger until a draft is published, unless nothing is published.
		if a.PublishedRevisionID == nil {
			a.Name = name
			a.TriggerType, a.TriggerEvent = triggerFields(def)
		}
		return s.AutomationRepo.Update(ctx, a)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *automationService) DiscardDraft(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		a, err := s.editable(ctx, id, req.ExpectedVersion)
		if err != nil {
			return err
		}
		if a.DraftRevisionID == nil {
			return ierr.NewError("no draft").WithHint("There are no unpublished changes to discard.").Mark(ierr.ErrInvalidOperation)
		}
		if a.PublishedRevisionID == nil {
			return ierr.NewError("nothing published").
				WithHint("This Playbook was never published. Archive it instead of discarding its only version.").
				Mark(ierr.ErrInvalidOperation)
		}
		if err := s.AutomationRepo.SetRevisionState(ctx, *a.DraftRevisionID, automation.RevisionDraft, automation.RevisionSuperseded, nil, nil); err != nil {
			return err
		}
		a.DraftRevisionID = nil
		return s.AutomationRepo.Update(ctx, a)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *automationService) Publish(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	var published *automation.Automation
	var rev *automation.Revision
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		a, err := s.editable(ctx, id, req.ExpectedVersion)
		if err != nil {
			return err
		}
		if a.DraftRevisionID == nil {
			return ierr.NewError("no draft").WithHint("There are no changes to publish.").Mark(ierr.ErrInvalidOperation)
		}
		if rev, err = s.AutomationRepo.GetRevision(ctx, *a.DraftRevisionID); err != nil {
			return err
		}
		if issues := automation.Validate(&rev.Definition, s.catalog(ctx), rev.Name, true); len(issues) > 0 {
			return s.validationError(issues)
		}
		now := clock.Now()
		if a.PublishedRevisionID != nil {
			if err := s.AutomationRepo.SetRevisionState(ctx, *a.PublishedRevisionID, automation.RevisionPublished, automation.RevisionSuperseded, nil, nil); err != nil {
				return err
			}
		}
		if err := s.AutomationRepo.SetRevisionState(ctx, rev.ID, automation.RevisionDraft, automation.RevisionPublished, &now, lo.EmptyableToPtr(types.GetUserID(ctx))); err != nil {
			return err
		}
		a.PublishedRevisionID, a.DraftRevisionID = lo.ToPtr(rev.ID), nil
		a.Name = rev.Name
		a.TriggerType, a.TriggerEvent = triggerFields(rev.Definition)
		if a.State == automation.StateDraft {
			a.State = automation.StateActive
		}
		if err := s.AutomationRepo.Update(ctx, a); err != nil {
			return err
		}
		published = a
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.syncSchedule(ctx, published, rev); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *automationService) setState(ctx context.Context, id string, version int, allowed []string, next string) (*dto.AutomationResponse, error) {
	var a *automation.Automation
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		var err error
		if a, err = s.editable(ctx, id, version); err != nil {
			return err
		}
		if !lo.Contains(allowed, a.State) {
			return ierr.NewErrorf("cannot move from %s to %s", a.State, next).
				WithHintf("This Playbook is %s, so it cannot be set to %s.", a.State, next).
				Mark(ierr.ErrInvalidOperation)
		}
		a.State = next
		return s.AutomationRepo.Update(ctx, a)
	})
	if err != nil {
		return nil, err
	}
	var rev *automation.Revision
	if a.PublishedRevisionID != nil {
		if rev, err = s.AutomationRepo.GetRevision(ctx, *a.PublishedRevisionID); err != nil {
			return nil, err
		}
	}
	if err := s.syncSchedule(ctx, a, rev); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *automationService) Pause(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.setState(ctx, id, req.ExpectedVersion, []string{automation.StateActive}, automation.StatePaused)
}

func (s *automationService) Resume(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.setState(ctx, id, req.ExpectedVersion, []string{automation.StatePaused}, automation.StateActive)
}

// Archive stops new runs and cancels work still waiting; history is kept.
func (s *automationService) Archive(ctx context.Context, id string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	out, err := s.setState(ctx, id, req.ExpectedVersion, []string{automation.StateDraft, automation.StateActive, automation.StatePaused}, automation.StateArchived)
	if err != nil {
		return nil, err
	}
	s.cancelOpenWork(ctx, id)
	return out, nil
}

// cancelOpenWork cancels the workflows of records whose path is still waiting or running.
func (s *automationService) cancelOpenWork(ctx context.Context, id string) {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return
	}
	open, _, err := s.AutomationRepo.ListResults(ctx, automation.ResultFilter{
		AutomationID: id, States: []string{automation.ResultWaiting, automation.ResultRunning, automation.ResultPending},
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to list open playbook work", "error", err, "automation_id", id)
		return
	}
	seen := map[string]bool{}
	for _, r := range open {
		wid, err := s.targetWorkflowID(ctx, r)
		if err != nil || seen[wid] {
			continue
		}
		seen[wid] = true
		if err := temporal.CancelWorkflow(ctx, wid, ""); err != nil {
			s.Logger.Info(ctx, "playbook target workflow not cancelled", "workflow_id", wid, "reason", err.Error())
		}
	}
}

func (s *automationService) targetWorkflowID(ctx context.Context, r *automation.StepResult) (string, error) {
	rev, err := s.AutomationRepo.GetRevision(ctx, r.RevisionID)
	if err != nil {
		return "", err
	}
	return models.PlaybookTargetWorkflowID(rev.Definition.Settings.WithDefaults().Participation, r.AutomationID, r.RunID, r.TargetID), nil
}

func (s *automationService) ListRevisions(ctx context.Context, id string) ([]*automation.Revision, error) {
	if _, err := s.AutomationRepo.Get(ctx, id); err != nil {
		return nil, err
	}
	return s.AutomationRepo.ListRevisions(ctx, id)
}

// RestoreRevision makes an earlier revision the draft, for review before it is published again.
func (s *automationService) RestoreRevision(ctx context.Context, id, revisionID string, req *dto.VersionedRequest) (*dto.AutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	old, err := s.AutomationRepo.GetRevision(ctx, revisionID)
	if err != nil {
		return nil, err
	}
	if old.AutomationID != id {
		return nil, ierr.NewError("revision not found").WithHint("This revision belongs to another Playbook.").Mark(ierr.ErrNotFound)
	}
	def := old.Definition
	return s.SaveDraft(ctx, id, &dto.SaveDraftRequest{
		ExpectedVersion: req.ExpectedVersion, Name: old.Name, Description: old.Description, Definition: &def,
	})
}

// ── schedules ────────────────────────────────────────────────────────────────

func cronOf(sch *automation.Schedule) string {
	hh, mm := "0", "0"
	if parts := strings.SplitN(sch.LocalTime, ":", 2); len(parts) == 2 {
		hh, mm = strings.TrimLeft(parts[0], "0"), strings.TrimLeft(parts[1], "0")
		hh, mm = lo.CoalesceOrEmpty(hh, "0"), lo.CoalesceOrEmpty(mm, "0")
	}
	switch sch.Frequency {
	case automation.FrequencyHourly:
		return fmt.Sprintf("%d * * * *", lo.FromPtr(sch.Minute))
	case automation.FrequencyWeekly:
		return fmt.Sprintf("%s %s * * %d", mm, hh, lo.FromPtr(sch.DayOfWeek))
	case automation.FrequencyMonthly:
		return fmt.Sprintf("%s %s %d * *", mm, hh, lo.FromPtr(sch.DayOfMonth))
	}
	return fmt.Sprintf("%s %s * * *", mm, hh)
}

// syncSchedule makes the Temporal schedule match the Playbook: present and running when it is active with a
// schedule trigger, paused when paused, and gone otherwise.
func (s *automationService) syncSchedule(ctx context.Context, a *automation.Automation, rev *automation.Revision) error {
	if s.temporalClient == nil {
		return nil
	}
	id := models.PlaybookScheduleID(a.ID)
	handle := s.temporalClient.GetScheduleHandle(ctx, id)
	desc, err := handle.Describe(ctx)
	var nf *serviceerror.NotFound
	exists := err == nil
	if err != nil && !strings.Contains(err.Error(), "not found") && !errorsAs(err, &nf) {
		return ierr.WithError(err).WithHint("The Playbook's schedule could not be read").Mark(ierr.ErrServiceUnavailable)
	}
	wantSchedule := rev != nil && rev.Definition.Trigger.Type == automation.TriggerSchedule && rev.Definition.Trigger.Schedule != nil &&
		(a.State == automation.StateActive || a.State == automation.StatePaused)
	if !wantSchedule {
		if exists {
			if err := handle.Delete(ctx); err != nil && !errorsAs(err, &nf) {
				return ierr.WithError(err).WithHint("The Playbook's schedule could not be removed").Mark(ierr.ErrServiceUnavailable)
			}
		}
		return nil
	}
	sch := rev.Definition.Trigger.Schedule
	spec := client.ScheduleSpec{CronExpressions: []string{cronOf(sch)}, TimeZoneName: lo.CoalesceOrEmpty(sch.Timezone, "UTC")}
	action := &client.ScheduleWorkflowAction{
		ID:        models.PlaybookRunWorkflowID(a.ID, "schedule"),
		Workflow:  string(types.TemporalPlaybookRunWorkflow),
		TaskQueue: string(types.TemporalTaskQueueWorkflows),
		Args: []interface{}{models.PlaybookRunWorkflowInput{
			PlaybookScope: models.PlaybookScope{TenantID: a.TenantID, EnvironmentID: a.EnvironmentID, UserID: types.GetUserID(ctx)},
			AutomationID:  a.ID,
			TriggerType:   automation.RunTriggerSchedule,
		}},
	}
	paused := a.State == automation.StatePaused
	if !exists {
		_, err := s.temporalClient.CreateSchedule(ctx, models.CreateScheduleOptions{
			ID: id, Spec: spec, Action: action, Paused: paused,
			Overlap:       enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
			CatchupWindow: time.Minute,
		})
		if err != nil {
			return ierr.WithError(err).WithHint("The Playbook's schedule could not be created").Mark(ierr.ErrServiceUnavailable)
		}
		return nil
	}
	err = handle.Update(ctx, client.ScheduleUpdateOptions{DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
		in.Description.Schedule.Spec = &spec
		in.Description.Schedule.Action = action
		return &client.ScheduleUpdate{Schedule: &in.Description.Schedule}, nil
	}})
	if err != nil {
		return ierr.WithError(err).WithHint("The Playbook's schedule could not be updated").Mark(ierr.ErrServiceUnavailable)
	}
	if paused != desc.Schedule.State.Paused {
		if paused {
			err = handle.Pause(ctx, client.SchedulePauseOptions{Note: "Playbook paused"})
		} else {
			err = handle.Unpause(ctx, client.ScheduleUnpauseOptions{Note: "Playbook resumed"})
		}
		if err != nil {
			return ierr.WithError(err).WithHint("The Playbook's schedule could not be paused or resumed").Mark(ierr.ErrServiceUnavailable)
		}
	}
	return nil
}

func (s *automationService) nextRunAt(ctx context.Context, a *automation.Automation) *time.Time {
	if s.temporalClient == nil || a.State != automation.StateActive || a.TriggerType != automation.TriggerSchedule {
		return nil
	}
	desc, err := s.temporalClient.GetScheduleHandle(ctx, models.PlaybookScheduleID(a.ID)).Describe(ctx)
	if err != nil || desc == nil || len(desc.Info.NextActionTimes) == 0 {
		return nil
	}
	return lo.ToPtr(desc.Info.NextActionTimes[0])
}

// ── preview ──────────────────────────────────────────────────────────────────

func (s *automationService) Preview(ctx context.Context, id string, req *dto.PreviewAutomationRequest) (*dto.PreviewAutomationResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	a, err := s.AutomationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	revID := lo.FromPtr(a.DraftRevisionID)
	if req.Version == "published" || revID == "" {
		revID = lo.FromPtr(a.PublishedRevisionID)
	}
	if revID == "" {
		return nil, ierr.NewError("nothing to preview").WithHint("Save a draft first.").Mark(ierr.ErrInvalidOperation)
	}
	rev, err := s.AutomationRepo.GetRevision(ctx, revID)
	if err != nil {
		return nil, err
	}
	limit := lo.Ternary(req.Limit > 0, req.Limit, 25)
	cat := s.catalog(ctx)
	out := &dto.PreviewAutomationResponse{
		RevisionID: rev.ID, Matches: []dto.PreviewMatch{}, NonMatches: []dto.PreviewMatch{}, StepMatches: map[string]int{},
		Issues: lo.CoalesceSliceOrEmpty(automation.Validate(&rev.Definition, cat, rev.Name, true), []automation.Issue{}),
	}
	ad, ok := cat.resources[rev.Definition.Target.Resource]
	if !ok {
		return out, nil
	}
	now := clock.Now()
	review, err := s.previewReview(ctx)
	if err != nil {
		return nil, err
	}
	for offset := 0; offset < previewScanLimit; offset += 200 {
		page, err := ad.Page(ctx, offset, 200, now)
		if err != nil {
			return nil, err
		}
		for _, rec := range page {
			out.Evaluated++
			ok, err := automation.Evaluate(rev.Definition.Target.Filter, rec.Facts)
			if err != nil {
				return nil, ierr.WithError(err).WithHint("The filter could not be evaluated").Mark(ierr.ErrValidation)
			}
			label := previewLabel(rev.Definition.Target.Resource, rec)
			if !ok {
				if len(out.NonMatches) < 5 {
					out.NonMatches = append(out.NonMatches, dto.PreviewMatch{TargetID: rec.ID, Label: label, Steps: []dto.PreviewDecision{}})
				}
				continue
			}
			out.Matched++
			decisions := previewSteps(rev.Definition.Steps, rec.Facts, cat, review, false)
			for _, d := range decisions {
				if d.Decision == "eligible" || d.Decision == "review" {
					out.StepMatches[d.StepID]++
				}
			}
			if len(out.Matches) < limit {
				out.Matches = append(out.Matches, dto.PreviewMatch{TargetID: rec.ID, Label: label, Steps: decisions})
			}
		}
		if len(page) < 200 {
			return out, nil
		}
	}
	out.Truncated = true
	return out, nil
}

func (s *automationService) previewReview(ctx context.Context) (bool, error) {
	cfg, err := GetSetting[types.PlaybooksConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyPlaybooksConfig)
	return cfg.RequireReview, err
}

func previewLabel(resource string, rec automationRecord) string {
	switch resource {
	case ResourceInvoice:
		num, _ := rec.Facts["invoice.number"].(string)
		name, _ := rec.Facts["invoice.customer.name"].(string)
		remaining, _ := rec.Facts["invoice.amount_remaining"].(automation.Money)
		return strings.TrimSpace(fmt.Sprintf("%s · %s · %s due", lo.CoalesceOrEmpty(num, rec.ID), name, automation.FormatValue(remaining)))
	case ResourceCustomer:
		name, _ := rec.Facts["customer.name"].(string)
		return lo.CoalesceOrEmpty(name, rec.ID)
	case ResourceSubscription:
		name, _ := rec.Facts["subscription.customer.name"].(string)
		return strings.TrimSpace(rec.ID + " · " + name)
	}
	return rec.ID
}

// previewSteps decides each step for one record now. Steps after a wait, an approval or a branch depend on
// facts at that later time, so they are reported as depends.
func previewSteps(st *automation.Step, f automation.Facts, cat automationCatalog, tenantReview bool, later bool) []dto.PreviewDecision {
	if st == nil {
		return []dto.PreviewDecision{}
	}
	out := []dto.PreviewDecision{}
	decide := func(s *automation.Step) dto.PreviewDecision {
		if later {
			return dto.PreviewDecision{StepID: s.ID, Decision: "depends", Reason: "Decided when the record reaches this step."}
		}
		ok, err := automation.Evaluate(s.When, f)
		if err != nil || !ok {
			return dto.PreviewDecision{StepID: s.ID, Decision: "not_eligible", Reason: "Its condition is not met now."}
		}
		if s.Type == automation.StepAction {
			if a, found := cat.actions[s.Action]; found {
				spec := a.Spec()
				if spec.SupportsReview && (s.Review == automation.ReviewRequire || tenantReview) {
					return dto.PreviewDecision{StepID: s.ID, Decision: "review", Reason: "Eligible; waits for a person's approval."}
				}
			}
		}
		return dto.PreviewDecision{StepID: s.ID, Decision: "eligible"}
	}
	switch st.Type {
	case automation.StepGroup:
		for _, c := range st.Steps {
			out = append(out, previewSteps(c, f, cat, tenantReview, later)...)
			if st.Mode == automation.ModeSequential && (c.Type == automation.StepWait || c.Type == automation.StepApproval || c.Type == automation.StepBranch) {
				later = true
			}
		}
	case automation.StepBranch:
		out = append(out, decide(st))
		for _, c := range st.Cases {
			for _, x := range c.Steps {
				out = append(out, previewSteps(x, f, cat, tenantReview, true)...)
			}
		}
		for _, x := range st.Default {
			out = append(out, previewSteps(x, f, cat, tenantReview, true)...)
		}
	default:
		out = append(out, decide(st))
	}
	return out
}

// ── runs ─────────────────────────────────────────────────────────────────────

func (s *automationService) StartRun(ctx context.Context, id string, req *dto.StartRunRequest) (*automation.Run, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	a, err := s.AutomationRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.State == automation.StateArchived || a.PublishedRevisionID == nil {
		return nil, ierr.NewError("playbook cannot run").WithHint("Publish this Playbook before running it.").Mark(ierr.ErrInvalidOperation)
	}
	trigger := automation.RunTriggerManual
	if req.RerunOf != "" {
		prior, err := s.AutomationRepo.GetRun(ctx, req.RerunOf)
		if err != nil {
			return nil, err
		}
		if prior.AutomationID != a.ID {
			return nil, ierr.NewError("run not found").WithHint("That run belongs to another Playbook.").Mark(ierr.ErrNotFound)
		}
		trigger = automation.RunTriggerRerun
	}
	occurrence := "manual-" + types.GenerateUUID()
	return s.startRun(ctx, a, models.PlaybookRunWorkflowInput{
		PlaybookScope: models.PlaybookScope{TenantID: a.TenantID, EnvironmentID: a.EnvironmentID, UserID: types.GetUserID(ctx)},
		AutomationID:  a.ID, TriggerType: trigger, OccurrenceKey: occurrence, TargetID: req.TargetID,
		RerunOf: req.RerunOf, RepeatEffects: req.RepeatEffects,
	})
}

// startRun binds the run row first, so the caller gets its ID, then starts its workflow.
func (s *automationService) startRun(ctx context.Context, a *automation.Automation, in models.PlaybookRunWorkflowInput) (*automation.Run, error) {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return nil, ierr.NewError("temporal unavailable").WithHint("Runs cannot start right now. Try again shortly.").Mark(ierr.ErrServiceUnavailable)
	}
	wid := models.PlaybookRunWorkflowID(a.ID, in.OccurrenceKey)
	bound, err := NewAutomationEngine(s.ServiceParams).BindRun(ctx, models.PlaybookBindRunInput{
		PlaybookScope: in.PlaybookScope, AutomationID: a.ID, TriggerType: in.TriggerType, OccurrenceKey: in.OccurrenceKey,
		WorkflowID: wid, TargetID: in.TargetID, RerunOf: in.RerunOf, RepeatEffects: in.RepeatEffects, Now: clock.Now(),
	})
	if err != nil {
		return nil, err
	}
	if bound.Skip {
		return nil, ierr.NewError("playbook cannot run").WithHint(bound.SkipReason).Mark(ierr.ErrInvalidOperation)
	}
	in.RunID = bound.RunID
	if _, err := temporal.StartWorkflow(ctx, models.StartWorkflowOptions{
		ID:        wid,
		TaskQueue: string(types.TemporalTaskQueueWorkflows),
	}, types.TemporalPlaybookRunWorkflow, in); err != nil {
		return nil, err
	}
	return s.AutomationRepo.GetRun(ctx, bound.RunID)
}

func (s *automationService) HandleSystemEvent(ctx context.Context, event *types.WebhookEvent) {
	if event == nil || event.EntityID == "" {
		return
	}
	list, _, err := s.AutomationRepo.List(ctx, automation.ListFilter{States: []string{automation.StateActive}, TriggerEvent: string(event.EventName)})
	if err != nil {
		s.Logger.Error(ctx, "failed to find playbooks for an event", "error", err, "event_name", event.EventName)
		return
	}
	for _, a := range list {
		if a.TriggerType != automation.TriggerEvent || string(entityTypeOf(a.ResourceType)) != string(event.EntityType) {
			continue
		}
		_, err := s.startRun(ctx, a, models.PlaybookRunWorkflowInput{
			PlaybookScope: models.PlaybookScope{TenantID: event.TenantID, EnvironmentID: event.EnvironmentID},
			AutomationID:  a.ID, TriggerType: automation.RunTriggerEvent,
			OccurrenceKey: "event-" + event.ID, TargetID: event.EntityID,
		})
		if err != nil && !ierr.IsAlreadyExists(err) {
			s.Logger.Error(ctx, "failed to start a playbook run for an event", "error", err, "automation_id", a.ID, "event_id", event.ID)
		}
	}
}

func (s *automationService) ListRuns(ctx context.Context, f automation.RunFilter) (*dto.ListRunsResponse, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 25
	}
	if _, err := s.AutomationRepo.Get(ctx, f.AutomationID); err != nil {
		return nil, err
	}
	runs, total, err := s.AutomationRepo.ListRuns(ctx, f)
	if err != nil {
		return nil, err
	}
	return &dto.ListRunsResponse{Items: lo.CoalesceSliceOrEmpty(runs, []*automation.Run{}), Total: total, Limit: f.Limit, Offset: f.Offset}, nil
}

func summarise(counts []automation.StepCount) []dto.StepSummary {
	byStep := map[string]*dto.StepSummary{}
	var order []string
	for _, c := range counts {
		sum, ok := byStep[c.StepID]
		if !ok {
			sum = &dto.StepSummary{StepID: c.StepID, ByState: map[string]int{}, ByOutcome: map[string]int{}, ByReason: map[string]int{}}
			byStep[c.StepID] = sum
			order = append(order, c.StepID)
		}
		sum.Total += c.Count
		sum.ByState[c.State] += c.Count
		if c.Outcome != "" {
			sum.ByOutcome[c.Outcome] += c.Count
		}
		if c.Reason != "" {
			sum.ByReason[c.Reason] += c.Count
		}
	}
	return lo.Map(order, func(id string, _ int) dto.StepSummary { return *byStep[id] })
}

func (s *automationService) GetRun(ctx context.Context, runID string) (*dto.RunResponse, error) {
	run, err := s.AutomationRepo.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	rev, err := s.AutomationRepo.GetRevision(ctx, run.RevisionID)
	if err != nil {
		return nil, err
	}
	counts, err := s.AutomationRepo.CountResults(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	steps := summarise(counts)
	// Order steps as configured, so the run reads like the Playbook.
	pos := map[string]int{}
	i := 0
	rev.Definition.Steps.Walk(func(st *automation.Step) { pos[st.ID] = i; i++ })
	sort.SliceStable(steps, func(a, b int) bool { return pos[steps[a].StepID] < pos[steps[b].StepID] })
	_, targets, err := s.AutomationRepo.ListResults(ctx, automation.ResultFilter{RunID: run.ID, StepID: firstStepID(rev.Definition.Steps), Limit: 1})
	if err != nil {
		return nil, err
	}
	return &dto.RunResponse{Run: run, RevisionNumber: rev.RevisionNumber, Steps: steps, Targets: targets}, nil
}

func firstStepID(st *automation.Step) string {
	id := ""
	st.Walk(func(s *automation.Step) {
		if id == "" && s.Type != automation.StepGroup {
			id = s.ID
		}
	})
	return id
}

func (s *automationService) ListResults(ctx context.Context, f automation.ResultFilter) (*dto.ListResultsResponse, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	list, total, err := s.AutomationRepo.ListResults(ctx, f)
	if err != nil {
		return nil, err
	}
	out := &dto.ListResultsResponse{Items: []*dto.StepResultView{}, Total: total, Limit: f.Limit, Offset: f.Offset}
	for _, r := range list {
		view := &dto.StepResultView{StepResult: r}
		if id, ok := r.ResultRef["email_log_id"].(string); ok && id != "" {
			if e, err := s.EmailLogRepo.Get(ctx, id); err == nil {
				view.Delivery = &dto.DeliveryView{Status: string(e.DeliveryStatus), SentAt: e.SentAt, Reason: lo.FromPtr(e.StatusReason)}
			}
		}
		out.Items = append(out.Items, view)
	}
	return out, nil
}

func (s *automationService) Stats(ctx context.Context, id string, days int) (*dto.AutomationStatsResponse, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	if _, err := s.AutomationRepo.Get(ctx, id); err != nil {
		return nil, err
	}
	since := clock.Now().Add(-time.Duration(days) * 24 * time.Hour)
	out := &dto.AutomationStatsResponse{Since: since, ByOutcome: map[string]int{}}
	for offset := 0; ; offset += 100 {
		runs, _, err := s.AutomationRepo.ListRuns(ctx, automation.RunFilter{AutomationID: id, Limit: 100, Offset: offset})
		if err != nil {
			return nil, err
		}
		stop := len(runs) < 100
		for _, r := range runs {
			if r.StartedAt.Before(since) {
				stop = true
				break
			}
			out.Runs++
			out.ByOutcome[r.BusinessOutcome]++
			out.Evaluated += r.EvaluatedCount
			out.Matched += r.MatchedCount
		}
		if stop {
			break
		}
	}
	counts, err := s.AutomationRepo.CountResultsByAutomation(ctx, id, since)
	if err != nil {
		return nil, err
	}
	out.Steps = summarise(counts)
	return out, nil
}

// Decide records a person's decision on a waiting review or approval; the first decision wins. The record's
// workflow is then told, so it continues without waiting for the timeout.
func (s *automationService) Decide(ctx context.Context, resultID string, req *dto.DecideRequest) (*dto.StepResultView, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	cur, err := s.AutomationRepo.GetResult(ctx, resultID)
	if err != nil {
		return nil, err
	}
	if cur.State != automation.ResultWaiting || cur.Deadline == nil {
		return nil, ierr.NewError("nothing to decide").WithHint("This step is not waiting for a decision.").Mark(ierr.ErrVersionConflict)
	}
	r, err := s.AutomationRepo.DecideApproval(ctx, resultID, req.Decision, lo.EmptyableToPtr(types.GetUserID(ctx)), req.Note, clock.Now())
	if err != nil {
		return nil, err
	}
	if temporal := temporalservice.GetGlobalTemporalService(); temporal != nil {
		if wid, err := s.targetWorkflowID(ctx, r); err == nil {
			if err := temporal.SignalWorkflow(ctx, wid, "", models.PlaybookDecisionSignal, models.PlaybookDecision{ResultID: r.ID, Decision: req.Decision}); err != nil {
				// The decision is stored; the workflow reads it when its wait ends.
				s.Logger.Info(ctx, "playbook decision not signalled", "result_id", r.ID, "workflow_id", wid, "reason", err.Error())
			}
		}
	}
	return &dto.StepResultView{StepResult: r}, nil
}

func errorsAs(err error, target any) bool { return ierr.As(err, target) }
