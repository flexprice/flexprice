//go:build pgintegration

package ent_test

import (
	"context"
	"encoding/json"
	"github.com/flexprice/flexprice/internal/domain/automation"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
	"time"
)

func TestAutomationPostgresLifecycleAndClaims(t *testing.T) {
	f := newReminderFixture(t)
	repo := entrepo.NewAutomationRepository(f.client)
	ctx := f.ctx
	customerID := "customer_" + f.run
	f.insertCustomer(t, ctx, customerSpec{id: customerID, name: "Customer", email: "customer@example.test"})
	customerFacts := entrepo.NewAutomationCustomerRepository(f.client)
	fact, ok, err := customerFacts.Load(ctx, customerID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, customerID, fact.CustomerID)
	_, ok, err = customerFacts.Load(f.otherEnv, customerID)
	require.NoError(t, err)
	require.False(t, ok)
	t.Cleanup(func() {
		_, err := f.client.Writer(ctx).ExecContext(ctx, `UPDATE automations SET state='archived',published_revision_id=NULL WHERE tenant_id=$1 AND environment_id=$2`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
		require.NoError(t, err)
		for _, table := range []string{"automation_execution_events", "automation_outbox", "automation_resource_claims", "automation_action_executions", "automation_executions", "automation_email_configs", "automation_actions", "automation_conditions", "automation_triggers", "automation_revisions", "automations"} {
			_, err := f.client.Writer(ctx).ExecContext(ctx, "DELETE FROM "+table+" WHERE tenant_id=$1 AND environment_id=$2", types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
			require.NoError(t, err)
		}
	})
	config := automation.Configuration{Name: "Invoice followup", Kind: "invoice_playbook", ResourceType: "invoice", Priority: 1, Trigger: automation.Trigger{Type: "schedule", Schedule: automation.Schedule{Frequency: "daily", LocalTime: "09:00", Timezone: "UTC"}}, Conditions: []automation.Condition{{Field: "remaining_balance", Operator: "gt", Value: json.RawMessage(`"0"`)}}, Actions: []automation.Action{{Key: "first", Type: "send_email", Position: 1, Timing: automation.Timing{Anchor: "invoice_due_date", OffsetDays: 3}, Email: &automation.Email{RecipientStrategy: "resource_billing_contact", Subject: "Reminder", Body: "Pay", ReviewPolicy: "require_review"}}}}
	d := &automation.Definition{ID: "auto_" + f.run, RevisionID: "rev_" + f.run, Configuration: config}
	require.NoError(t, repo.Save(ctx, d, 0))
	loaded, err := repo.Get(ctx, d.ID, "")
	require.NoError(t, err)
	require.Equal(t, config, loaded.Configuration)
	require.Equal(t, 1, loaded.Version)
	require.Equal(t, "user_test", loaded.AuthorizedBy)
	_, err = repo.Get(f.other, d.ID, "")
	require.Error(t, err)
	_, err = repo.Get(f.otherEnv, d.ID, "")
	require.Error(t, err)
	require.NoError(t, repo.Lifecycle(ctx, d.ID, 1, "active", d.RevisionID))
	loaded, err = repo.Get(ctx, d.ID, "")
	require.NoError(t, err)
	require.Equal(t, "active", loaded.State)
	// Two concurrent triggers converge on one durable occurrence and one outbox command.
	var wg sync.WaitGroup
	results := make(chan *automation.Execution, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := repo.Claim(ctx, loaded, automation.Resource{ID: "inv_same", Anchor: time.Now()}, []time.Time{time.Now().Add(time.Hour)})
			results <- e
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var eid string
	for e := range results {
		if eid == "" {
			eid = e.ID
		}
		require.Equal(t, eid, e.ID)
	}
	pending, err := repo.PendingStarts(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	steps, err := repo.Actions(ctx, eid)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	require.NoError(t, repo.MarkStarted(ctx, eid))
	started, err := repo.GetExecution(ctx, d.ID, eid)
	require.NoError(t, err)
	require.Equal(t, "automation-execution:"+eid, started.WorkflowExecutionRef)
	require.NoError(t, repo.Lifecycle(ctx, d.ID, 2, "paused", ""))
	paused, err := repo.GetExecution(ctx, d.ID, eid)
	require.NoError(t, err)
	require.Equal(t, "paused", paused.State)
	require.NoError(t, repo.Lifecycle(ctx, d.ID, 3, "active", ""))
	resumed, err := repo.GetExecution(ctx, d.ID, eid)
	require.NoError(t, err)
	require.Equal(t, "pending", resumed.State)

	// Editing cannot mutate the published components or erase a pending execution's revision.
	next := &automation.Definition{ID: d.ID, RevisionID: "rev_next_" + f.run, Configuration: config}
	next.Configuration.Actions = append([]automation.Action(nil), config.Actions...)
	next.Configuration.Actions[0].Timing.OffsetDays = 10
	next.Configuration.Name = "Unpublished title"
	next.Configuration.Description = "Unpublished description"
	next.Configuration.Priority = 99
	require.NoError(t, repo.Save(ctx, next, 4))
	original, err := repo.Get(ctx, d.ID, d.RevisionID)
	require.NoError(t, err)
	require.Equal(t, 3, original.Configuration.Actions[0].Timing.OffsetDays)
	require.Equal(t, config.Name, original.Configuration.Name)
	require.Equal(t, config.Description, original.Configuration.Description)
	require.Equal(t, config.Priority, original.Configuration.Priority)
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automation_revisions SET name='unsafe edit' WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), d.RevisionID)
	require.ErrorContains(t, err, "published revision is immutable")
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automation_actions SET offset_days=99 WHERE tenant_id=$1 AND environment_id=$2 AND revision_id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), d.RevisionID)
	require.ErrorContains(t, err, "published component is immutable")
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automation_action_executions SET action_id=(SELECT id FROM automation_actions WHERE tenant_id=$1 AND environment_id=$2 AND revision_id=$4 LIMIT 1) WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), steps[0].ID, next.RevisionID)
	require.ErrorContains(t, err, "fk_execution_action")
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automation_executions SET revision_id=$4 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), eid, next.RevisionID)
	require.ErrorContains(t, err, "published revision")
	_, err = f.client.Writer(ctx).ExecContext(ctx, `INSERT INTO automation_triggers(id,tenant_id,environment_id,created_at,updated_at,automation_id,revision_id,trigger_type,timezone) VALUES('duplicate_trigger',$1,$2,now(),now(),$3,$4,'schedule','UTC')`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), d.ID, d.RevisionID)
	require.ErrorContains(t, err, "uq_trigger_revision")
	require.NoError(t, repo.MarkEvaluated(ctx, d.ID, d.RevisionID, time.Now().Add(time.Hour)))
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automations SET environment_id=NULL WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), d.ID)
	require.ErrorContains(t, err, "null value")
	require.Error(t, repo.Save(ctx, next, 4))
	e, err := repo.GetExecution(ctx, d.ID, eid)
	require.NoError(t, err)
	require.Equal(t, d.RevisionID, e.RevisionID)
	require.NoError(t, repo.Transition(ctx, e, steps[0], "queued", json.RawMessage(`{"type":"email","id":"mail1"}`), ""))
	require.Error(t, repo.Transition(ctx, e, steps[0], "queued", nil, ""))
	events, err := repo.Events(ctx, eid, "", 100)
	require.NoError(t, err)
	require.Len(t, events, 2)
	// A component failure rolls the whole draft back.
	broken := &automation.Definition{ID: "auto_bad_" + f.run, RevisionID: "rev_bad_" + f.run, Configuration: next.Configuration}
	broken.Configuration.Actions = append(broken.Configuration.Actions, broken.Configuration.Actions[0])
	require.Error(t, repo.Save(ctx, broken, 0))
	_, err = repo.Get(ctx, broken.ID, "")
	require.Error(t, err)
	require.NoError(t, repo.Lifecycle(ctx, d.ID, 5, "archived", ""))
	e, err = repo.GetExecution(ctx, d.ID, eid)
	require.NoError(t, err)
	require.Equal(t, "stopped", e.State)
	steps, err = repo.Actions(ctx, eid)
	require.NoError(t, err)
	require.Equal(t, "cancelled", steps[0].State)
	// Typed business configuration is revision-owned and immutable after publication.
	business := &automation.Definition{ID: "auto_customer_" + f.run, RevisionID: "rev_customer_" + f.run, Configuration: automation.Configuration{
		Name: "Customer wallet", Kind: "customer_playbook", ResourceType: "customer", Priority: 2, Trigger: config.Trigger,
		Actions: []automation.Action{{Key: "wallet", Type: "create_wallet", Position: 1, Timing: automation.Timing{Anchor: "customer_created_at"}, Config: json.RawMessage(`{"currency":"usd"}`)}},
	}}
	require.NoError(t, repo.Save(ctx, business, 0))
	savedBusiness, err := repo.Get(ctx, business.ID, "")
	require.NoError(t, err)
	require.JSONEq(t, string(business.Configuration.Actions[0].Config), string(savedBusiness.Configuration.Actions[0].Config))
	require.NoError(t, repo.Lifecycle(ctx, business.ID, 1, "active", business.RevisionID))
	_, err = f.client.Writer(ctx).ExecContext(ctx, `UPDATE automation_actions SET config='{"currency":"eur"}'::jsonb WHERE tenant_id=$1 AND environment_id=$2 AND revision_id=$3`, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), business.RevisionID)
	require.ErrorContains(t, err, "published component is immutable")
	// Raw scoped FK rejects a component that names a different tenant.
	_, err = f.client.Writer(ctx).ExecContext(context.Background(), `INSERT INTO automation_revisions(id,tenant_id,environment_id,created_at,updated_at,automation_id,revision_number,state) VALUES('invalid_scope','other',$1,now(),now(),$2,1,'draft')`, types.GetEnvironmentID(ctx), d.ID)
	require.Error(t, err)
}
