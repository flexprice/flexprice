//go:build pgintegration

package ent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Run against the local Postgres with the Playbook migration applied:
//
//	set -a; . ./.env.local; set +a; go test -tags pgintegration ./internal/repository/ent -run Automation

type automationFixture struct {
	ctx, other context.Context
	repo       automation.Repository
}

func newAutomationFixture(t *testing.T) *automationFixture {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { _ = client.Close() })
	run := strings.ReplaceAll(types.GenerateUUID(), "-", "")[:12]
	scoped := func(tenant string) context.Context {
		return types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), tenant), "env_pg_"+run), "user_test")
	}
	f := &automationFixture{ctx: scoped("tenant_pb_" + run), other: scoped("tenant_pb_" + run + "_b"), repo: entrepo.NewAutomationRepository(client, log)}
	t.Cleanup(func() {
		for _, table := range []string{"automation_step_results", "automation_runs", "automation_revisions", "automations"} {
			_, err := client.Writer(context.Background()).ExecContext(context.Background(),
				"DELETE FROM "+table+" WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(f.ctx), types.GetTenantID(f.other)}))
			require.NoError(t, err)
		}
	})
	return f
}

func (f *automationFixture) create(t *testing.T) (*automation.Automation, *automation.Revision) {
	t.Helper()
	a := &automation.Automation{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION), EnvironmentID: types.GetEnvironmentID(f.ctx),
		ResourceType: "invoice", State: automation.StateDraft, Version: 1, TriggerType: automation.TriggerManual, Name: "Reminders",
		BaseModel: types.GetDefaultBaseModel(f.ctx),
	}
	rev := &automation.Revision{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_REVISION), EnvironmentID: a.EnvironmentID, AutomationID: a.ID,
		RevisionNumber: 1, State: automation.RevisionDraft, Name: "Reminders",
		Definition: automation.Definition{Target: automation.Target{Resource: "invoice"},
			Steps: &automation.Step{ID: "day_7", Type: automation.StepAction, Action: "send_invoice_reminder"}},
		BaseModel: types.GetDefaultBaseModel(f.ctx),
	}
	a.DraftRevisionID = lo.ToPtr(rev.ID)
	require.NoError(t, f.repo.Create(f.ctx, a, rev))
	return a, rev
}

func (f *automationFixture) run(t *testing.T, a *automation.Automation, rev *automation.Revision, key string) *automation.Run {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	r, created, err := f.repo.CreateRun(f.ctx, &automation.Run{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_RUN), EnvironmentID: a.EnvironmentID, AutomationID: a.ID,
		RevisionID: rev.ID, TriggerType: automation.RunTriggerManual, OccurrenceKey: key, WorkflowID: "wf-" + key,
		EvaluatedAt: now, ExecutionStatus: automation.ExecRunning, BusinessOutcome: automation.OutcomeRunning, StartedAt: now,
		BaseModel: types.GetDefaultBaseModel(f.ctx),
	})
	require.NoError(t, err)
	_ = created
	return r
}

func (f *automationFixture) result(t *testing.T, a *automation.Automation, run *automation.Run, step, target, state string) (*automation.StepResult, bool) {
	t.Helper()
	r, created, err := f.repo.UpsertResult(f.ctx, &automation.StepResult{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_AUTOMATION_STEP_RESULT), EnvironmentID: a.EnvironmentID,
		AutomationID: a.ID, RunID: run.ID, RevisionID: run.RevisionID, StepID: step, StepType: automation.StepAction,
		TargetType: "invoice", TargetID: target, State: state, ResultRef: map[string]interface{}{}, Output: map[string]interface{}{},
		BaseModel: types.GetDefaultBaseModel(f.ctx),
	})
	require.NoError(t, err)
	return r, created
}

func TestAutomationIsolationAndVersioning(t *testing.T) {
	f := newAutomationFixture(t)
	a, rev := f.create(t)

	_, err := f.repo.Get(f.other, a.ID)
	require.True(t, ierr.IsNotFound(err), "another tenant must not read this Playbook")

	got, err := f.repo.Get(f.ctx, a.ID)
	require.NoError(t, err)
	require.NoError(t, f.repo.Update(f.ctx, got))
	require.Equal(t, 2, got.Version)
	stale := *got
	stale.Version = 1
	require.True(t, ierr.IsVersionConflict(f.repo.Update(f.ctx, &stale)), "a stale version must not overwrite")

	stored, err := f.repo.GetRevision(f.ctx, rev.ID)
	require.NoError(t, err)
	require.Equal(t, "send_invoice_reminder", stored.Definition.Steps.Action)

	now := time.Now()
	require.NoError(t, f.repo.SetRevisionState(f.ctx, rev.ID, automation.RevisionDraft, automation.RevisionPublished, &now, nil))
	stored.Name = "Changed"
	require.True(t, ierr.IsVersionConflict(f.repo.UpdateRevision(f.ctx, stored)), "a published revision must never change")
	n, err := f.repo.NextRevisionNumber(f.ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, 2, n)
}

func TestAutomationRunOccurrenceIsUnique(t *testing.T) {
	f := newAutomationFixture(t)
	a, rev := f.create(t)
	first := f.run(t, a, rev, "schedule-2026-12-07")
	again := f.run(t, a, rev, "schedule-2026-12-07")
	require.Equal(t, first.ID, again.ID, "a retried occurrence recovers its run instead of creating another")
	other := f.run(t, a, rev, "schedule-2026-12-08")
	require.NotEqual(t, first.ID, other.ID)
}

func TestAutomationEffectsHappenOnce(t *testing.T) {
	f := newAutomationFixture(t)
	a, rev := f.create(t)
	run1 := f.run(t, a, rev, "o1")
	run2 := f.run(t, a, rev, "o2")

	r1, created := f.result(t, a, run1, "day_7", "inv_1", automation.ResultRunning)
	require.True(t, created)
	dup, created := f.result(t, a, run1, "day_7", "inv_1", automation.ResultRunning)
	require.False(t, created, "a retried step reuses its result row")
	require.Equal(t, r1.ID, dup.ID)

	key := a.ID + ":day_7:inv_1"
	require.NoError(t, f.repo.ClaimEffect(f.ctx, r1.ID, key))
	r2, _ := f.result(t, a, run2, "day_7", "inv_1", automation.ResultRunning)
	err := f.repo.ClaimEffect(f.ctx, r2.ID, key)
	require.True(t, ierr.IsAlreadyExists(err), "a second run must not claim the same effect")
	holder, err := f.repo.FindEffect(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, r1.ID, holder.ID)

	// Another tenant can use the same key: effect identity is scoped.
	_, err = f.repo.FindEffect(f.other, key)
	require.True(t, ierr.IsNotFound(err))

	// A holder that failed never produced the effect, so a later run takes the key over.
	r1.State = automation.ResultFailed
	require.NoError(t, f.repo.UpdateResult(f.ctx, r1))
	require.NoError(t, f.repo.ClaimEffect(f.ctx, r2.ID, key))
	holder, err = f.repo.FindEffect(f.ctx, key)
	require.NoError(t, err)
	require.Equal(t, r2.ID, holder.ID)
}

func TestAutomationFirstDecisionWins(t *testing.T) {
	f := newAutomationFixture(t)
	a, rev := f.create(t)
	run := f.run(t, a, rev, "o1")
	r, _ := f.result(t, a, run, "approval", "sub_1", automation.ResultWaiting)
	deadline := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	r.StepType, r.Deadline = automation.StepApproval, &deadline
	require.NoError(t, f.repo.UpdateResult(f.ctx, r))

	decided, err := f.repo.DecideApproval(f.ctx, r.ID, automation.DecisionApproved, lo.ToPtr("user_a"), nil, time.Now())
	require.NoError(t, err)
	require.Equal(t, automation.DecisionApproved, lo.FromPtr(decided.Decision))

	_, err = f.repo.DecideApproval(f.ctx, r.ID, automation.DecisionRejected, lo.ToPtr("user_b"), nil, time.Now())
	require.True(t, ierr.IsVersionConflict(err), "a later decision must not replace the first")
	_, err = f.repo.DecideApproval(f.ctx, r.ID, automation.DecisionTimedOut, nil, nil, time.Now())
	require.True(t, ierr.IsVersionConflict(err), "a timeout after a decision changes nothing")

	late, _ := f.result(t, a, run, "approval_2", "sub_1", automation.ResultWaiting)
	past := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	late.Deadline = &past
	require.NoError(t, f.repo.UpdateResult(f.ctx, late))
	_, err = f.repo.DecideApproval(f.ctx, late.ID, automation.DecisionApproved, lo.ToPtr("user_a"), nil, time.Now())
	require.True(t, ierr.IsVersionConflict(err), "a decision at or after the deadline is late")
	timedOut, err := f.repo.DecideApproval(f.ctx, late.ID, automation.DecisionTimedOut, nil, nil, time.Now())
	require.NoError(t, err)
	require.Equal(t, automation.DecisionTimedOut, lo.FromPtr(timedOut.Decision))

	_, err = f.repo.DecideApproval(f.other, r.ID, automation.DecisionRejected, nil, nil, time.Now())
	require.Error(t, err, "another tenant cannot decide")

	// The approvals inbox holds only undecided items with a deadline, not plain waits.
	pending, _ := f.result(t, a, run, "approval_3", "sub_2", automation.ResultWaiting)
	pending.Deadline = &deadline
	require.NoError(t, f.repo.UpdateResult(f.ctx, pending))
	f.result(t, a, run, "wait_3d", "sub_2", automation.ResultWaiting)
	inbox, total, err := f.repo.ListResults(f.ctx, automation.ResultFilter{States: []string{automation.ResultWaiting}, AwaitingDecision: true})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, pending.ID, inbox[0].ID)
	_, total, err = f.repo.ListResults(f.ctx, automation.ResultFilter{States: []string{automation.ResultWaiting}, AwaitingDecision: true, TargetID: "sub_1"})
	require.NoError(t, err)
	require.Zero(t, total)
}

func TestAutomationCountsByStep(t *testing.T) {
	f := newAutomationFixture(t)
	a, rev := f.create(t)
	run := f.run(t, a, rev, "o1")
	for i, state := range []string{automation.ResultSucceeded, automation.ResultSucceeded, automation.ResultFailed, automation.ResultSkipped} {
		r, _ := f.result(t, a, run, "day_7", "inv_"+string(rune('a'+i)), automation.ResultRunning)
		r.State = state
		if state == automation.ResultSucceeded {
			r.Outcome = lo.ToPtr("queued")
		}
		require.NoError(t, f.repo.UpdateResult(f.ctx, r))
	}
	counts, err := f.repo.CountResults(f.ctx, run.ID)
	require.NoError(t, err)
	byState := map[string]int{}
	for _, c := range counts {
		require.Equal(t, "day_7", c.StepID)
		byState[c.State+"/"+c.Outcome] += c.Count
	}
	require.Equal(t, map[string]int{"succeeded/queued": 2, "failed/": 1, "skipped/": 1}, byState)

	list, total, err := f.repo.ListResults(f.ctx, automation.ResultFilter{RunID: run.ID, States: []string{automation.ResultFailed}})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, automation.ResultFailed, list[0].State)
}
