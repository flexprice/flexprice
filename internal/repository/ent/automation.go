package ent

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/flexprice/flexprice/ent"
	entautomation "github.com/flexprice/flexprice/ent/automation"
	"github.com/flexprice/flexprice/ent/automationrevision"
	"github.com/flexprice/flexprice/ent/automationrun"
	"github.com/flexprice/flexprice/ent/automationstepresult"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// Constraint names the repository maps to domain errors.
const (
	constraintRunOccurrence = "uq_automation_runs_occurrence"
	constraintResultTarget  = "uq_automation_step_results_target"
	constraintResultEffect  = "uq_automation_step_results_effect"
)

type automationRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

// NewAutomationRepository stores Playbooks in Postgres.
func NewAutomationRepository(client postgres.IClient, log *logger.Logger) automation.Repository {
	return &automationRepository{client: client, log: log}
}

func scope(ctx context.Context) (string, string) {
	return types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
}

func dbErr(err error, hint string) error {
	return ierr.WithError(err).WithHint(hint).Mark(ierr.ErrDatabase)
}

func constraintOf(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Constraint
	}
	return ""
}

func notFound(err error, what string) error {
	return ierr.WithError(err).WithHintf("%s not found", what).Mark(ierr.ErrNotFound)
}

// ── automations ──────────────────────────────────────────────────────────────

func (r *automationRepository) Create(ctx context.Context, a *automation.Automation, rev *automation.Revision) error {
	return r.client.WithTx(ctx, func(ctx context.Context) error {
		c := r.client.Writer(ctx)
		if err := r.insertRevision(ctx, c, rev); err != nil {
			return err
		}
		_, err := c.Automation.Create().
			SetID(a.ID).
			SetTenantID(a.TenantID).
			SetEnvironmentID(a.EnvironmentID).
			SetStatus(string(a.Status)).
			SetCreatedBy(a.CreatedBy).
			SetUpdatedBy(a.UpdatedBy).
			SetCreatedAt(a.CreatedAt).
			SetUpdatedAt(a.UpdatedAt).
			SetResourceType(a.ResourceType).
			SetState(a.State).
			SetVersion(a.Version).
			SetNillableDraftRevisionID(a.DraftRevisionID).
			SetNillablePublishedRevisionID(a.PublishedRevisionID).
			SetTriggerType(a.TriggerType).
			SetNillableTriggerEvent(a.TriggerEvent).
			SetName(a.Name).
			Save(ctx)
		if err != nil {
			return dbErr(err, "Failed to create the Playbook")
		}
		return nil
	})
}

func (r *automationRepository) Get(ctx context.Context, id string) (*automation.Automation, error) {
	t, e := scope(ctx)
	row, err := r.client.Reader(ctx).Automation.Query().
		Where(entautomation.ID(id), entautomation.TenantID(t), entautomation.EnvironmentID(e),
			entautomation.Status(string(types.StatusPublished))).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, notFound(err, "Playbook")
	}
	if err != nil {
		return nil, dbErr(err, "Failed to read the Playbook")
	}
	return automationFromEnt(row), nil
}

func (r *automationRepository) List(ctx context.Context, f automation.ListFilter) ([]*automation.Automation, int, error) {
	t, e := scope(ctx)
	q := r.client.Reader(ctx).Automation.Query().
		Where(entautomation.TenantID(t), entautomation.EnvironmentID(e), entautomation.Status(string(types.StatusPublished)))
	if len(f.States) > 0 {
		q = q.Where(entautomation.StateIn(f.States...))
	}
	if f.ResourceType != "" {
		q = q.Where(entautomation.ResourceType(f.ResourceType))
	}
	if f.TriggerEvent != "" {
		q = q.Where(entautomation.TriggerEvent(f.TriggerEvent))
	}
	if s := strings.TrimSpace(f.Search); s != "" {
		q = q.Where(entautomation.NameContainsFold(s))
	}
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to count Playbooks")
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit).Offset(f.Offset)
	}
	rows, err := q.Order(ent.Desc(entautomation.FieldUpdatedAt), ent.Asc(entautomation.FieldID)).All(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to list Playbooks")
	}
	out := make([]*automation.Automation, len(rows))
	for i, row := range rows {
		out[i] = automationFromEnt(row)
	}
	return out, total, nil
}

func (r *automationRepository) Update(ctx context.Context, a *automation.Automation) error {
	t, e := scope(ctx)
	upd := r.client.Writer(ctx).Automation.Update().
		Where(entautomation.ID(a.ID), entautomation.TenantID(t), entautomation.EnvironmentID(e), entautomation.Version(a.Version)).
		SetState(a.State).
		SetVersion(a.Version + 1).
		SetTriggerType(a.TriggerType).
		SetName(a.Name).
		SetStatus(string(a.Status)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if a.DraftRevisionID != nil {
		upd = upd.SetDraftRevisionID(*a.DraftRevisionID)
	} else {
		upd = upd.ClearDraftRevisionID()
	}
	if a.PublishedRevisionID != nil {
		upd = upd.SetPublishedRevisionID(*a.PublishedRevisionID)
	} else {
		upd = upd.ClearPublishedRevisionID()
	}
	if a.TriggerEvent != nil {
		upd = upd.SetTriggerEvent(*a.TriggerEvent)
	} else {
		upd = upd.ClearTriggerEvent()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return dbErr(err, "Failed to update the Playbook")
	}
	if n == 0 {
		return ierr.NewError("playbook changed").
			WithHint("This Playbook was changed by someone else. Reload it and try again.").
			Mark(ierr.ErrVersionConflict)
	}
	a.Version++
	return nil
}

// ── revisions ────────────────────────────────────────────────────────────────

func (r *automationRepository) insertRevision(ctx context.Context, c *ent.Client, rev *automation.Revision) error {
	trigger, target, steps, settings, err := definitionMaps(rev.Definition)
	if err != nil {
		return ierr.WithError(err).WithHint("The configuration could not be stored").Mark(ierr.ErrValidation)
	}
	_, err = c.AutomationRevision.Create().
		SetID(rev.ID).
		SetTenantID(rev.TenantID).
		SetEnvironmentID(rev.EnvironmentID).
		SetStatus(string(rev.Status)).
		SetCreatedBy(rev.CreatedBy).
		SetUpdatedBy(rev.UpdatedBy).
		SetCreatedAt(rev.CreatedAt).
		SetUpdatedAt(rev.UpdatedAt).
		SetAutomationID(rev.AutomationID).
		SetRevisionNumber(rev.RevisionNumber).
		SetState(rev.State).
		SetName(rev.Name).
		SetNillableDescription(rev.Description).
		SetTrigger(trigger).
		SetTarget(target).
		SetSteps(steps).
		SetSettings(settings).
		SetNillablePublishedAt(rev.PublishedAt).
		SetNillablePublishedBy(rev.PublishedBy).
		Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).WithHint("Another revision was saved at the same time. Reload and try again.").Mark(ierr.ErrVersionConflict)
		}
		return dbErr(err, "Failed to save the Playbook revision")
	}
	return nil
}

func definitionMaps(d automation.Definition) (trigger, target, steps, settings map[string]interface{}, err error) {
	if trigger, err = automation.ToMap(d.Trigger); err != nil {
		return
	}
	if target, err = automation.ToMap(d.Target); err != nil {
		return
	}
	if steps, err = automation.ToMap(d.Steps); err != nil {
		return
	}
	settings, err = automation.ToMap(d.Settings)
	return
}

func (r *automationRepository) CreateRevision(ctx context.Context, rev *automation.Revision) error {
	return r.insertRevision(ctx, r.client.Writer(ctx), rev)
}

func (r *automationRepository) GetRevision(ctx context.Context, id string) (*automation.Revision, error) {
	t, e := scope(ctx)
	row, err := r.client.Reader(ctx).AutomationRevision.Query().
		Where(automationrevision.ID(id), automationrevision.TenantID(t), automationrevision.EnvironmentID(e)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, notFound(err, "Playbook revision")
	}
	if err != nil {
		return nil, dbErr(err, "Failed to read the Playbook revision")
	}
	return revisionFromEnt(row)
}

func (r *automationRepository) ListRevisions(ctx context.Context, automationID string) ([]*automation.Revision, error) {
	t, e := scope(ctx)
	rows, err := r.client.Reader(ctx).AutomationRevision.Query().
		Where(automationrevision.AutomationID(automationID), automationrevision.TenantID(t), automationrevision.EnvironmentID(e)).
		Order(ent.Desc(automationrevision.FieldRevisionNumber)).
		All(ctx)
	if err != nil {
		return nil, dbErr(err, "Failed to list Playbook revisions")
	}
	out := make([]*automation.Revision, 0, len(rows))
	for _, row := range rows {
		rev, err := revisionFromEnt(row)
		if err != nil {
			return nil, err
		}
		out = append(out, rev)
	}
	return out, nil
}

func (r *automationRepository) UpdateRevision(ctx context.Context, rev *automation.Revision) error {
	t, e := scope(ctx)
	trigger, target, steps, settings, err := definitionMaps(rev.Definition)
	if err != nil {
		return ierr.WithError(err).WithHint("The configuration could not be stored").Mark(ierr.ErrValidation)
	}
	upd := r.client.Writer(ctx).AutomationRevision.Update().
		Where(automationrevision.ID(rev.ID), automationrevision.TenantID(t), automationrevision.EnvironmentID(e),
			automationrevision.State(automation.RevisionDraft)).
		SetName(rev.Name).
		SetTrigger(trigger).
		SetTarget(target).
		SetSteps(steps).
		SetSettings(settings).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx))
	if rev.Description != nil {
		upd = upd.SetDescription(*rev.Description)
	} else {
		upd = upd.ClearDescription()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return dbErr(err, "Failed to save the Playbook draft")
	}
	if n == 0 {
		return ierr.NewError("revision is not a draft").
			WithHint("Published revisions cannot change. Edit the draft instead.").
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

func (r *automationRepository) SetRevisionState(ctx context.Context, id, from, to string, at *time.Time, by *string) error {
	t, e := scope(ctx)
	upd := r.client.Writer(ctx).AutomationRevision.Update().
		Where(automationrevision.ID(id), automationrevision.TenantID(t), automationrevision.EnvironmentID(e), automationrevision.State(from)).
		SetState(to).
		SetUpdatedAt(clock.Now())
	if at != nil {
		upd = upd.SetPublishedAt(*at)
	}
	if by != nil {
		upd = upd.SetPublishedBy(*by)
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return dbErr(err, "Failed to update the Playbook revision")
	}
	if n == 0 {
		return ierr.NewErrorf("revision is not %s", from).
			WithHint("This revision changed meanwhile. Reload and try again.").
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

func (r *automationRepository) NextRevisionNumber(ctx context.Context, automationID string) (int, error) {
	t, e := scope(ctx)
	rows, err := r.client.Writer(ctx).AutomationRevision.Query().
		Where(automationrevision.AutomationID(automationID), automationrevision.TenantID(t), automationrevision.EnvironmentID(e)).
		Order(ent.Desc(automationrevision.FieldRevisionNumber)).
		Limit(1).All(ctx)
	if err != nil {
		return 0, dbErr(err, "Failed to number the Playbook revision")
	}
	if len(rows) == 0 {
		return 1, nil
	}
	return rows[0].RevisionNumber + 1, nil
}

// ── runs ─────────────────────────────────────────────────────────────────────

func (r *automationRepository) CreateRun(ctx context.Context, run *automation.Run) (*automation.Run, bool, error) {
	_, err := r.client.Writer(ctx).AutomationRun.Create().
		SetID(run.ID).
		SetTenantID(run.TenantID).
		SetEnvironmentID(run.EnvironmentID).
		SetStatus(string(run.Status)).
		SetCreatedBy(run.CreatedBy).
		SetUpdatedBy(run.UpdatedBy).
		SetCreatedAt(run.CreatedAt).
		SetUpdatedAt(run.UpdatedAt).
		SetAutomationID(run.AutomationID).
		SetRevisionID(run.RevisionID).
		SetTriggerType(run.TriggerType).
		SetOccurrenceKey(run.OccurrenceKey).
		SetWorkflowID(run.WorkflowID).
		SetNillableRerunOf(run.RerunOf).
		SetRepeatEffects(run.RepeatEffects).
		SetNillableTargetID(run.TargetID).
		SetEvaluatedAt(run.EvaluatedAt).
		SetExecutionStatus(run.ExecutionStatus).
		SetBusinessOutcome(run.BusinessOutcome).
		SetStartedAt(run.StartedAt).
		Save(ctx)
	if err == nil {
		return run, true, nil
	}
	if constraintOf(err) != constraintRunOccurrence {
		return nil, false, dbErr(err, "Failed to record the Playbook run")
	}
	t, e := scope(ctx)
	row, qerr := r.client.Writer(ctx).AutomationRun.Query().
		Where(automationrun.TenantID(t), automationrun.EnvironmentID(e),
			automationrun.AutomationID(run.AutomationID), automationrun.OccurrenceKey(run.OccurrenceKey)).
		Only(ctx)
	if qerr != nil {
		return nil, false, dbErr(qerr, "Failed to read the Playbook run")
	}
	return runFromEnt(row), false, nil
}

func (r *automationRepository) GetRun(ctx context.Context, id string) (*automation.Run, error) {
	t, e := scope(ctx)
	row, err := r.client.Reader(ctx).AutomationRun.Query().
		Where(automationrun.ID(id), automationrun.TenantID(t), automationrun.EnvironmentID(e)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, notFound(err, "Playbook run")
	}
	if err != nil {
		return nil, dbErr(err, "Failed to read the Playbook run")
	}
	return runFromEnt(row), nil
}

func (r *automationRepository) ListRuns(ctx context.Context, f automation.RunFilter) ([]*automation.Run, int, error) {
	t, e := scope(ctx)
	q := r.client.Reader(ctx).AutomationRun.Query().
		Where(automationrun.TenantID(t), automationrun.EnvironmentID(e))
	if f.AutomationID != "" {
		q = q.Where(automationrun.AutomationID(f.AutomationID))
	}
	if len(f.Outcomes) > 0 {
		q = q.Where(automationrun.BusinessOutcomeIn(f.Outcomes...))
	}
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to count Playbook runs")
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit).Offset(f.Offset)
	}
	rows, err := q.Order(ent.Desc(automationrun.FieldStartedAt), ent.Desc(automationrun.FieldID)).All(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to list Playbook runs")
	}
	out := make([]*automation.Run, len(rows))
	for i, row := range rows {
		out[i] = runFromEnt(row)
	}
	return out, total, nil
}

func (r *automationRepository) UpdateRun(ctx context.Context, run *automation.Run) error {
	t, e := scope(ctx)
	upd := r.client.Writer(ctx).AutomationRun.Update().
		Where(automationrun.ID(run.ID), automationrun.TenantID(t), automationrun.EnvironmentID(e)).
		SetExecutionStatus(run.ExecutionStatus).
		SetBusinessOutcome(run.BusinessOutcome).
		SetEvaluatedCount(run.EvaluatedCount).
		SetMatchedCount(run.MatchedCount).
		SetUpdatedAt(clock.Now())
	if run.EndedAt != nil {
		upd = upd.SetEndedAt(*run.EndedAt)
	}
	if run.Error != nil {
		upd = upd.SetError(*run.Error)
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return dbErr(err, "Failed to update the Playbook run")
	}
	if n == 0 {
		return ierr.NewError("run not found").WithHint("Playbook run not found").Mark(ierr.ErrNotFound)
	}
	return nil
}

// ── step results ─────────────────────────────────────────────────────────────

func (r *automationRepository) UpsertResult(ctx context.Context, res *automation.StepResult) (*automation.StepResult, bool, error) {
	_, err := r.client.Writer(ctx).AutomationStepResult.Create().
		SetID(res.ID).
		SetTenantID(res.TenantID).
		SetEnvironmentID(res.EnvironmentID).
		SetStatus(string(res.Status)).
		SetCreatedBy(res.CreatedBy).
		SetUpdatedBy(res.UpdatedBy).
		SetCreatedAt(res.CreatedAt).
		SetUpdatedAt(res.UpdatedAt).
		SetAutomationID(res.AutomationID).
		SetRunID(res.RunID).
		SetRevisionID(res.RevisionID).
		SetStepID(res.StepID).
		SetStepType(res.StepType).
		SetNillableAction(res.Action).
		SetTargetType(res.TargetType).
		SetTargetID(res.TargetID).
		SetState(res.State).
		SetNillableReason(res.Reason).
		SetNillableOutcome(res.Outcome).
		SetAttempts(res.Attempts).
		SetResultRef(res.ResultRef).
		SetOutput(res.Output).
		SetNillableError(res.Error).
		SetNillableStartedAt(res.StartedAt).
		SetNillableEndedAt(res.EndedAt).
		SetNillableDeadline(res.Deadline).
		SetNillableTitle(res.Title).
		Save(ctx)
	if err == nil {
		return res, true, nil
	}
	if constraintOf(err) != constraintResultTarget {
		return nil, false, dbErr(err, "Failed to record the step result")
	}
	t, e := scope(ctx)
	row, qerr := r.client.Writer(ctx).AutomationStepResult.Query().
		Where(automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e),
			automationstepresult.RunID(res.RunID), automationstepresult.StepID(res.StepID), automationstepresult.TargetID(res.TargetID)).
		Only(ctx)
	if qerr != nil {
		return nil, false, dbErr(qerr, "Failed to read the step result")
	}
	return resultFromEnt(row), false, nil
}

func (r *automationRepository) GetResult(ctx context.Context, id string) (*automation.StepResult, error) {
	t, e := scope(ctx)
	row, err := r.client.Writer(ctx).AutomationStepResult.Query().
		Where(automationstepresult.ID(id), automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, notFound(err, "Step result")
	}
	if err != nil {
		return nil, dbErr(err, "Failed to read the step result")
	}
	return resultFromEnt(row), nil
}

func (r *automationRepository) FindEffect(ctx context.Context, effectKey string) (*automation.StepResult, error) {
	t, e := scope(ctx)
	row, err := r.client.Writer(ctx).AutomationStepResult.Query().
		Where(automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e), automationstepresult.EffectKey(effectKey)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return nil, notFound(err, "Effect")
	}
	if err != nil {
		return nil, dbErr(err, "Failed to read the effect")
	}
	return resultFromEnt(row), nil
}

func (r *automationRepository) ClaimEffect(ctx context.Context, resultID, effectKey string) error {
	t, e := scope(ctx)
	_, err := r.client.Writer(ctx).AutomationStepResult.Update().
		Where(automationstepresult.ID(resultID), automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e)).
		SetEffectKey(effectKey).
		SetUpdatedAt(clock.Now()).
		Save(ctx)
	if err != nil {
		if constraintOf(err) == constraintResultEffect {
			return ierr.WithError(err).WithHint("This effect already happened").Mark(ierr.ErrAlreadyExists)
		}
		return dbErr(err, "Failed to claim the effect")
	}
	return nil
}

func (r *automationRepository) UpdateResult(ctx context.Context, res *automation.StepResult) error {
	t, e := scope(ctx)
	upd := r.client.Writer(ctx).AutomationStepResult.Update().
		Where(automationstepresult.ID(res.ID), automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e)).
		SetState(res.State).
		SetAttempts(res.Attempts).
		SetResultRef(res.ResultRef).
		SetOutput(res.Output).
		SetUpdatedAt(clock.Now())
	if res.Reason != nil {
		upd = upd.SetReason(*res.Reason)
	}
	if res.Outcome != nil {
		upd = upd.SetOutcome(*res.Outcome)
	}
	if res.Error != nil {
		upd = upd.SetError(*res.Error)
	} else {
		upd = upd.ClearError()
	}
	if res.StartedAt != nil {
		upd = upd.SetStartedAt(*res.StartedAt)
	}
	if res.EndedAt != nil {
		upd = upd.SetEndedAt(*res.EndedAt)
	}
	if res.Deadline != nil {
		upd = upd.SetDeadline(*res.Deadline)
	}
	if res.Title != nil {
		upd = upd.SetTitle(*res.Title)
	}
	if _, err := upd.Save(ctx); err != nil {
		return dbErr(err, "Failed to update the step result")
	}
	return nil
}

func (r *automationRepository) DecideApproval(ctx context.Context, id, decision string, by, note *string, at time.Time) (*automation.StepResult, error) {
	t, e := scope(ctx)
	q := r.client.Writer(ctx).AutomationStepResult.Update().
		Where(automationstepresult.ID(id), automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e),
			// Approval steps and reviewed actions both wait with a deadline.
			automationstepresult.DeadlineNotNil(),
			automationstepresult.State(automation.ResultWaiting),
			automationstepresult.DecisionIsNil())
	if decision == automation.DecisionApproved || decision == automation.DecisionRejected {
		// The deadline is exclusive: a decision at or after it is late.
		q = q.Where(automationstepresult.Or(automationstepresult.DeadlineIsNil(), automationstepresult.DeadlineGT(at)))
	}
	upd := q.SetDecision(decision).SetDecidedAt(at).SetUpdatedAt(clock.Now())
	if by != nil {
		upd = upd.SetDecidedBy(*by)
	}
	if note != nil {
		upd = upd.SetDecisionNote(*note)
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, dbErr(err, "Failed to record the decision")
	}
	cur, gerr := r.GetResult(ctx, id)
	if gerr != nil {
		return nil, gerr
	}
	if n == 0 {
		hint := "This approval was already decided."
		switch {
		case cur.Deadline == nil:
			hint = "This step does not wait for a decision."
		case cur.Decision == nil && cur.Deadline != nil && !at.Before(*cur.Deadline):
			hint = "The deadline for this approval has passed."
		case cur.Decision == nil && cur.State != automation.ResultWaiting:
			hint = "This approval is no longer waiting for a decision."
		}
		return cur, ierr.NewError("approval not pending").WithHint(hint).Mark(ierr.ErrVersionConflict)
	}
	return cur, nil
}

func (r *automationRepository) ListResults(ctx context.Context, f automation.ResultFilter) ([]*automation.StepResult, int, error) {
	t, e := scope(ctx)
	q := r.client.Reader(ctx).AutomationStepResult.Query().
		Where(automationstepresult.TenantID(t), automationstepresult.EnvironmentID(e))
	if f.AutomationID != "" {
		q = q.Where(automationstepresult.AutomationID(f.AutomationID))
	}
	if f.RunID != "" {
		q = q.Where(automationstepresult.RunID(f.RunID))
	}
	if f.StepID != "" {
		q = q.Where(automationstepresult.StepID(f.StepID))
	}
	if f.TargetID != "" {
		q = q.Where(automationstepresult.TargetID(f.TargetID))
	}
	if f.StepType != "" {
		q = q.Where(automationstepresult.StepType(f.StepType))
	}
	if len(f.States) > 0 {
		q = q.Where(automationstepresult.StateIn(f.States...))
	}
	if f.Undecided {
		q = q.Where(automationstepresult.DecisionIsNil())
	}
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to count step results")
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit).Offset(f.Offset)
	}
	rows, err := q.Order(ent.Asc(automationstepresult.FieldCreatedAt), ent.Asc(automationstepresult.FieldID)).All(ctx)
	if err != nil {
		return nil, 0, dbErr(err, "Failed to list step results")
	}
	out := make([]*automation.StepResult, len(rows))
	for i, row := range rows {
		out[i] = resultFromEnt(row)
	}
	return out, total, nil
}

const countResultsSQL = `SELECT step_id, state, COALESCE(outcome, ''), COALESCE(reason, ''), COUNT(*)
FROM automation_step_results
WHERE tenant_id = $1 AND environment_id = $2 AND %s
GROUP BY step_id, state, COALESCE(outcome, ''), COALESCE(reason, '')
ORDER BY step_id, state`

func (r *automationRepository) countResults(ctx context.Context, where string, args ...any) ([]automation.StepCount, error) {
	t, e := scope(ctx)
	rows, err := r.client.Reader(ctx).QueryContext(ctx, strings.Replace(countResultsSQL, "%s", where, 1), append([]any{t, e}, args...)...)
	if err != nil {
		return nil, dbErr(err, "Failed to count step results")
	}
	defer func(rows *sql.Rows) { _ = rows.Close() }(rows)
	var out []automation.StepCount
	for rows.Next() {
		var c automation.StepCount
		if err := rows.Scan(&c.StepID, &c.State, &c.Outcome, &c.Reason, &c.Count); err != nil {
			return nil, dbErr(err, "Failed to read step result counts")
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err, "Failed to read step result counts")
	}
	return out, nil
}

func (r *automationRepository) CountResults(ctx context.Context, runID string) ([]automation.StepCount, error) {
	return r.countResults(ctx, "run_id = $3", runID)
}

func (r *automationRepository) CountResultsByAutomation(ctx context.Context, automationID string, since time.Time) ([]automation.StepCount, error) {
	return r.countResults(ctx, "automation_id = $3 AND created_at >= $4", automationID, since)
}

// ── conversions ──────────────────────────────────────────────────────────────

func baseFromEnt(tenantID, status, createdBy, updatedBy string, createdAt, updatedAt time.Time) types.BaseModel {
	return types.BaseModel{
		TenantID: tenantID, Status: types.Status(status),
		CreatedAt: createdAt, UpdatedAt: updatedAt, CreatedBy: createdBy, UpdatedBy: updatedBy,
	}
}

func automationFromEnt(e *ent.Automation) *automation.Automation {
	return &automation.Automation{
		ID: e.ID, EnvironmentID: e.EnvironmentID, ResourceType: e.ResourceType, State: e.State, Version: e.Version,
		DraftRevisionID: e.DraftRevisionID, PublishedRevisionID: e.PublishedRevisionID,
		TriggerType: e.TriggerType, TriggerEvent: e.TriggerEvent, Name: e.Name,
		BaseModel: baseFromEnt(e.TenantID, e.Status, e.CreatedBy, e.UpdatedBy, e.CreatedAt, e.UpdatedAt),
	}
}

func revisionFromEnt(e *ent.AutomationRevision) (*automation.Revision, error) {
	def, err := automation.ParseDefinition(e.Trigger, e.Target, e.Steps, e.Settings)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The stored Playbook configuration could not be read").Mark(ierr.ErrInternal)
	}
	return &automation.Revision{
		ID: e.ID, EnvironmentID: e.EnvironmentID, AutomationID: e.AutomationID, RevisionNumber: e.RevisionNumber,
		State: e.State, Name: e.Name, Description: e.Description, Definition: *def,
		PublishedAt: e.PublishedAt, PublishedBy: e.PublishedBy,
		BaseModel: baseFromEnt(e.TenantID, e.Status, e.CreatedBy, e.UpdatedBy, e.CreatedAt, e.UpdatedAt),
	}, nil
}

func runFromEnt(e *ent.AutomationRun) *automation.Run {
	return &automation.Run{
		ID: e.ID, EnvironmentID: e.EnvironmentID, AutomationID: e.AutomationID, RevisionID: e.RevisionID,
		TriggerType: e.TriggerType, OccurrenceKey: e.OccurrenceKey, WorkflowID: e.WorkflowID, RerunOf: e.RerunOf,
		RepeatEffects: e.RepeatEffects, TargetID: e.TargetID, EvaluatedAt: e.EvaluatedAt,
		ExecutionStatus: e.ExecutionStatus, BusinessOutcome: e.BusinessOutcome,
		EvaluatedCount: e.EvaluatedCount, MatchedCount: e.MatchedCount,
		StartedAt: e.StartedAt, EndedAt: e.EndedAt, Error: e.Error,
		BaseModel: baseFromEnt(e.TenantID, e.Status, e.CreatedBy, e.UpdatedBy, e.CreatedAt, e.UpdatedAt),
	}
}

func resultFromEnt(e *ent.AutomationStepResult) *automation.StepResult {
	return &automation.StepResult{
		ID: e.ID, EnvironmentID: e.EnvironmentID, AutomationID: e.AutomationID, RunID: e.RunID, RevisionID: e.RevisionID,
		StepID: e.StepID, StepType: e.StepType, Action: e.Action, TargetType: e.TargetType, TargetID: e.TargetID,
		State: e.State, Reason: e.Reason, Outcome: e.Outcome, EffectKey: e.EffectKey, Attempts: e.Attempts,
		ResultRef: e.ResultRef, Output: e.Output, Error: e.Error, StartedAt: e.StartedAt, EndedAt: e.EndedAt,
		Deadline: e.Deadline, Decision: e.Decision, DecidedBy: e.DecidedBy, DecidedAt: e.DecidedAt,
		DecisionNote: e.DecisionNote, Title: e.Title,
		BaseModel: baseFromEnt(e.TenantID, e.Status, e.CreatedBy, e.UpdatedBy, e.CreatedAt, e.UpdatedAt),
	}
}
