package ent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type automationRepository struct{ db postgres.IClient }

// NewAutomationRepository creates the central scoped definition and execution ledger.
func NewAutomationRepository(db postgres.IClient) automation.Repository {
	return &automationRepository{db: db}
}
func automationScope(ctx context.Context) []any {
	return []any{types.GetTenantID(ctx), types.GetEnvironmentID(ctx)}
}
func automationLock(ctx context.Context) string {
	return "automations:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx)
}
func (r *automationRepository) query(ctx context.Context, q string, args ...any) ([]json.RawMessage, error) {
	rows, err := r.db.Reader(ctx).QueryContext(ctx, q, append(automationScope(ctx), args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(b))
	}
	return out, rows.Err()
}
func (r *automationRepository) exec(ctx context.Context, q string, args ...any) error {
	_, err := r.db.Writer(ctx).ExecContext(ctx, q, append(automationScope(ctx), args...)...)
	return err
}
func (r *automationRepository) locked(ctx context.Context, fn func(context.Context) error) error {
	return r.db.WithTx(ctx, func(tx context.Context) error {
		if err := r.db.LockWithWait(tx, postgres.LockRequest{Key: automationLock(tx)}); err != nil {
			return err
		}
		return fn(tx)
	})
}
func automationMissing() error { return ierr.NewError("automation not found").Mark(ierr.ErrNotFound) }
func automationConflict() error {
	return ierr.NewError("automation version or lifecycle changed").Mark(ierr.ErrVersionConflict)
}

func (r *automationRepository) Save(ctx context.Context, d *automation.Definition, expected int) error {
	return r.locked(ctx, func(tx context.Context) error {
		if expected == 0 {
			if err := r.exec(tx, `INSERT INTO automations (id,tenant_id,environment_id,status,created_at,updated_at,kind,resource_type,state,version,published_revision_id) VALUES ($3,$1,$2,'published',$4,$4,$5,$6,'draft',1,NULL)`, d.ID, clock.Now(), d.Configuration.Kind, d.Configuration.ResourceType); err != nil {
				return err
			}
		} else {
			current, err := r.Get(tx, d.ID, "")
			if err != nil {
				return err
			}
			if current.Version != expected || current.State == "archived" {
				return automationConflict()
			}
			if err := r.exec(tx, `UPDATE automations SET version=version+1,updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, d.ID, clock.Now()); err != nil {
				return err
			}
		}
		var n int
		rows, err := r.db.Reader(tx).QueryContext(tx, `SELECT COALESCE(max(revision_number),0)+1 FROM automation_revisions WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3`, types.GetTenantID(tx), types.GetEnvironmentID(tx), d.ID)
		if err != nil {
			return err
		}
		if rows.Next() {
			err = rows.Scan(&n)
		}
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if err := r.exec(tx, `INSERT INTO automation_revisions(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_number,state,name,description,priority,created_by) VALUES($3,$1,$2,'published',$4,$4,$5,$6,'draft',$7,$8,$9,$10)`, d.RevisionID, clock.Now(), d.ID, n, d.Configuration.Name, d.Configuration.Description, d.Configuration.Priority, types.GetUserID(tx)); err != nil {
			return err
		}
		trig, _ := json.Marshal(d.Configuration.Trigger.Schedule)
		if err := r.exec(tx, `INSERT INTO automation_triggers(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_id,trigger_type,schedule_config,timezone) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9)`, types.GenerateUUIDWithPrefix("atrg"), clock.Now(), d.ID, d.RevisionID, d.Configuration.Trigger.Type, trig, d.Configuration.Trigger.Schedule.Timezone); err != nil {
			return err
		}
		for i, c := range d.Configuration.Conditions {
			if err := r.exec(tx, `INSERT INTO automation_conditions(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_id,field,operator,value,position) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9,$10)`, types.GenerateUUIDWithPrefix("acnd"), clock.Now(), d.ID, d.RevisionID, c.Field, c.Operator, []byte(c.Value), i); err != nil {
				return err
			}
		}
		for _, a := range d.Configuration.Actions {
			id := types.GenerateUUIDWithPrefix("aact")
			if err := r.exec(tx, `INSERT INTO automation_actions(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_id,action_key,action_type,position,anchor,offset_days,config) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, id, clock.Now(), d.ID, d.RevisionID, a.Key, a.Type, a.Position, a.Timing.Anchor, a.Timing.OffsetDays, []byte(a.Config)); err != nil {
				return err
			}
			if a.Email != nil {
				e := a.Email
				if err := r.exec(tx, `INSERT INTO automation_email_configs(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_id,action_id,recipient_strategy,subject,body,review_policy) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9,$10,$11)`, types.GenerateUUIDWithPrefix("aeml"), clock.Now(), d.ID, d.RevisionID, id, e.RecipientStrategy, e.Subject, e.Body, e.ReviewPolicy); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

const automationDefinitionSQL = `SELECT json_build_object('id',a.id,'state',a.state,'version',a.version,'revision_id',r.id,'revision_state',r.state,'authorized_by',COALESCE(NULLIF(r.updated_by,''),r.created_by,''),'published_revision_id',a.published_revision_id,'next_evaluation_at',(SELECT t.next_evaluation_at FROM automation_triggers t WHERE t.tenant_id=$1 AND t.environment_id=$2 AND t.revision_id=r.id LIMIT 1),'configuration',json_build_object('name',r.name,'description',r.description,'kind',a.kind,'resource_type',a.resource_type,'priority',r.priority,'trigger',COALESCE((SELECT json_build_object('type',t.trigger_type,'schedule',t.schedule_config) FROM automation_triggers t WHERE t.tenant_id=$1 AND t.environment_id=$2 AND t.revision_id=r.id LIMIT 1),'{}'::json),'conditions',COALESCE((SELECT json_agg(json_build_object('field',c.field,'operator',c.operator,'value',c.value) ORDER BY c.position) FROM automation_conditions c WHERE c.tenant_id=$1 AND c.environment_id=$2 AND c.revision_id=r.id),'[]'::json),'actions',COALESCE((SELECT json_agg(json_strip_nulls(json_build_object('action_key',x.action_key,'type',x.action_type,'position',x.position,'config',x.config,'timing',json_build_object('anchor',x.anchor,'offset_days',x.offset_days),'email',(SELECT json_build_object('recipient_strategy',e.recipient_strategy,'subject',e.subject,'body',e.body,'review_policy',e.review_policy) FROM automation_email_configs e WHERE e.tenant_id=$1 AND e.environment_id=$2 AND e.action_id=x.id))) ORDER BY x.position) FROM automation_actions x WHERE x.tenant_id=$1 AND x.environment_id=$2 AND x.revision_id=r.id),'[]'::json))) FROM automations a JOIN LATERAL (SELECT * FROM automation_revisions v WHERE v.tenant_id=$1 AND v.environment_id=$2 AND v.automation_id=a.id AND ($4='' OR v.id=$4) ORDER BY v.revision_number DESC LIMIT 1) r ON true WHERE a.tenant_id=$1 AND a.environment_id=$2 AND a.id=$3`

func (r *automationRepository) Get(ctx context.Context, id, revision string) (*automation.Definition, error) {
	rows, err := r.query(ctx, automationDefinitionSQL, id, revision)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, automationMissing()
	}
	var d automation.Definition
	if err = json.Unmarshal(rows[0], &d); err != nil {
		return nil, err
	}
	return &d, nil
}
func (r *automationRepository) List(ctx context.Context, after string, limit int, filters ...automation.DefinitionFilter) ([]*automation.Definition, error) {
	filter := automation.DefinitionFilter{}
	if len(filters) > 0 {
		filter = filters[0]
	}
	rows, err := r.query(ctx, `SELECT to_json(id) FROM automations WHERE tenant_id=$1 AND environment_id=$2 AND id>$3 AND ($5='' OR kind=$5) AND ($6='' OR state=$6) ORDER BY id LIMIT $4`, after, limit, filter.Kind, filter.State)
	if err != nil {
		return nil, err
	}
	out := []*automation.Definition{}
	for _, raw := range rows {
		var id string
		if err = json.Unmarshal(raw, &id); err != nil {
			return nil, err
		}
		d, err := r.Get(ctx, id, "")
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}
func (r *automationRepository) Lifecycle(ctx context.Context, id string, version int, state, revision string) error {
	return r.locked(ctx, func(tx context.Context) error {
		d, err := r.Get(tx, id, revision)
		if err != nil {
			return err
		}
		if d.Version != version || d.State == "archived" {
			return automationConflict()
		}
		if state == "active" {
			if revision == "" {
				revision = d.PublishedRevisionID
			}
			if revision == "" {
				return automationConflict()
			}
			if err := r.exec(tx, `UPDATE automation_revisions SET state='published',published_at=$4,updated_at=$4,updated_by=$6 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3 AND automation_id=$5 AND state='draft'`, revision, clock.Now(), id, types.GetUserID(tx)); err != nil {
				return err
			}
		}
		if err := r.exec(tx, `UPDATE automations SET state=$4,published_revision_id=CASE WHEN $5='' THEN published_revision_id ELSE $5 END,version=version+1,updated_at=$6 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, id, state, revision, clock.Now()); err != nil {
			return err
		}
		if state == "paused" {
			if err := r.exec(tx, `UPDATE automation_executions SET state='paused',updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND state IN ('pending','running')`, id, clock.Now()); err != nil {
				return err
			}
		}
		if state == "active" {
			if err := r.exec(tx, `UPDATE automation_executions SET state=CASE WHEN started_at IS NULL THEN 'pending' ELSE 'running' END,updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND state='paused'`, id, clock.Now()); err != nil {
				return err
			}
		}
		if state == "archived" {
			if err := r.exec(tx, `UPDATE automation_action_executions SET state='cancelled',ended_at=$4,updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND state IN ('pending','waiting_for_approval','queued','running')`, id, clock.Now()); err != nil {
				return err
			}
			if err := r.exec(tx, `UPDATE automation_executions SET state='stopped',stop_reason='automation_archived',ended_at=$4,updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND state IN ('pending','running','paused')`, id, clock.Now()); err != nil {
				return err
			}
			return r.exec(tx, `DELETE FROM automation_resource_claims WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3`, id)
		}
		return nil
	})
}

func (r *automationRepository) Claim(ctx context.Context, d *automation.Definition, res automation.Resource, due []time.Time) (*automation.Execution, error) {
	var out *automation.Execution
	if len(due) != len(d.Configuration.Actions) {
		return nil, ierr.NewError("action due dates do not match configuration").Mark(ierr.ErrValidation)
	}
	err := r.locked(ctx, func(tx context.Context) error {
		current, err := r.Get(tx, d.ID, "")
		if err != nil {
			return err
		}
		if current.State != "active" || current.PublishedRevisionID != d.RevisionID {
			return automationConflict()
		}
		// A permanent occurrence prevents replay on revision changes or another matching collection rule.
		rows, err := r.query(tx, `SELECT to_json(e) FROM automation_executions e WHERE tenant_id=$1 AND environment_id=$2 AND resource_type=$3 AND resource_id=$4 AND occurrence_key=$5`, d.Configuration.ResourceType, res.ID, d.Configuration.Kind+":initial")
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			var e automation.Execution
			if err = json.Unmarshal(rows[0], &e); err != nil {
				return err
			}
			out = &e
			return nil
		}
		id := types.GenerateUUIDWithPrefix("aexe")
		out = &automation.Execution{ID: id, AutomationID: d.ID, RevisionID: d.RevisionID, ResourceID: res.ID, State: "pending"}
		if err := r.exec(tx, `INSERT INTO automation_executions(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,revision_id,resource_type,resource_id,occurrence_key,state) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9,'pending')`, id, clock.Now(), d.ID, d.RevisionID, d.Configuration.ResourceType, res.ID, d.Configuration.Kind+":initial"); err != nil {
			return err
		}
		if err := r.exec(tx, `INSERT INTO automation_resource_claims(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,execution_id,collection_group,resource_type,resource_id,claimed_at) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$9,$7,$8,$4)`, types.GenerateUUIDWithPrefix("aclm"), clock.Now(), d.ID, id, d.Configuration.ResourceType, res.ID, d.Configuration.Kind); err != nil {
			return err
		}
		for i, a := range d.Configuration.Actions {
			if due[i].IsZero() {
				continue
			}
			if err := r.exec(tx, `INSERT INTO automation_action_executions(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,execution_id,revision_id,action_id,action_key,state,due_at,attempts) SELECT $3::varchar,$1::varchar,$2::varchar,'published',$4::timestamptz,$4::timestamptz,$5::varchar,$6::varchar,$9::varchar,x.id,$7::varchar,'pending',$8::timestamptz,0 FROM automation_actions x WHERE x.tenant_id=$1 AND x.environment_id=$2 AND x.revision_id=$9 AND x.action_key=$7`, types.GenerateUUIDWithPrefix("aaex"), clock.Now(), d.ID, id, a.Key, due[i], d.RevisionID); err != nil {
				return err
			}
		}
		if err := r.exec(tx, `INSERT INTO automation_outbox(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,execution_id,command_type,deduplication_key,state,attempts,available_at) VALUES($3,$1,$2,'published',$4,$4,$5,$6,'start_workflow',$6,'pending',0,$4)`, types.GenerateUUIDWithPrefix("aout"), clock.Now(), d.ID, id); err != nil {
			return err
		}
		return r.event(tx, out, nil, "enrolled", "", "pending")
	})
	return out, err
}
func (r *automationRepository) Executions(ctx context.Context, id, after string, limit int) ([]*automation.Execution, error) {
	rows, err := r.query(ctx, `SELECT to_json(e) FROM automation_executions e WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND id>$4 ORDER BY id LIMIT $5`, id, after, limit)
	out := []*automation.Execution{}
	for _, b := range rows {
		var e automation.Execution
		if x := json.Unmarshal(b, &e); x != nil {
			return nil, x
		}
		out = append(out, &e)
	}
	return out, err
}
func (r *automationRepository) GetExecution(ctx context.Context, id, eid string) (*automation.Execution, error) {
	rows, err := r.query(ctx, `SELECT to_json(e) FROM automation_executions e WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND id=$4`, id, eid)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, automationMissing()
	}
	var e automation.Execution
	err = json.Unmarshal(rows[0], &e)
	return &e, err
}
func (r *automationRepository) Actions(ctx context.Context, id string) ([]*automation.ActionExecution, error) {
	rows, err := r.query(ctx, `SELECT to_json(x) FROM automation_action_executions x WHERE tenant_id=$1 AND environment_id=$2 AND execution_id=$3 ORDER BY (SELECT position FROM automation_actions a WHERE a.tenant_id=$1 AND a.environment_id=$2 AND a.id=x.action_id),x.id`, id)
	out := []*automation.ActionExecution{}
	for _, b := range rows {
		var a automation.ActionExecution
		if x := json.Unmarshal(b, &a); x != nil {
			return nil, x
		}
		out = append(out, &a)
	}
	return out, err
}
func (r *automationRepository) event(ctx context.Context, e *automation.Execution, a *automation.ActionExecution, kind, from, to string) error {
	aid := ""
	if a != nil {
		aid = a.ID
	}
	return r.exec(ctx, `INSERT INTO automation_execution_events(id,tenant_id,environment_id,status,created_at,updated_at,automation_id,execution_id,action_execution_id,event_type,from_state,to_state,occurred_at,correlation_id) VALUES($3,$1,$2,'published',$4,$4,$5,$6,$7,$8,$9,$10,$4,$6)`, types.GenerateUUIDWithPrefix("aevt"), clock.Now(), e.AutomationID, e.ID, aid, kind, from, to)
}
func (r *automationRepository) Transition(ctx context.Context, e *automation.Execution, a *automation.ActionExecution, state string, result json.RawMessage, reason string) error {
	return r.locked(ctx, func(tx context.Context) error {
		cur, err := r.GetExecution(tx, e.AutomationID, e.ID)
		if err != nil {
			return err
		}
		if cur.State == "completed" || cur.State == "stopped" || cur.State == "failed" {
			return nil
		}
		if a == nil {
			if err := r.exec(tx, `UPDATE automation_executions SET state=$4,stop_reason=$5,ended_at=$6,updated_at=$6 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, e.ID, state, reason, clock.Now()); err != nil {
				return err
			}
			if err := r.exec(tx, `DELETE FROM automation_resource_claims WHERE tenant_id=$1 AND environment_id=$2 AND execution_id=$3`, e.ID); err != nil {
				return err
			}
			if err := r.exec(tx, `UPDATE automation_action_executions SET state='cancelled',updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND execution_id=$3 AND state IN ('pending','waiting_for_approval','queued','running')`, e.ID, clock.Now()); err != nil {
				return err
			}
			return r.event(tx, e, nil, "execution_"+state, cur.State, state)
		}
		if err := r.exec(tx, `UPDATE automation_executions SET state='running',started_at=COALESCE(started_at,$4),updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3 AND state='pending'`, e.ID, clock.Now()); err != nil {
			return err
		}
		rows, err := r.db.Writer(tx).ExecContext(tx, `UPDATE automation_action_executions SET state=$4,result_ref=$5,error_code=$6,attempts=attempts+1,updated_at=$7 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3 AND execution_id=$8 AND state=$9`, types.GetTenantID(tx), types.GetEnvironmentID(tx), a.ID, state, []byte(result), reason, clock.Now(), e.ID, a.State)
		if err != nil {
			return err
		}
		n, err := rows.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return automationConflict()
		}
		return r.event(tx, e, a, "action_"+state, a.State, state)
	})
}
func (r *automationRepository) Events(ctx context.Context, id, after string, limit int) ([]automation.Event, error) {
	rows, err := r.query(ctx, `SELECT json_build_object('id',id,'execution_id',execution_id,'action_execution_id',action_execution_id,'event_type',event_type,'from_state',from_state,'to_state',to_state,'occurred_at',occurred_at) FROM automation_execution_events WHERE tenant_id=$1 AND environment_id=$2 AND execution_id=$3 AND id>$4 ORDER BY id LIMIT $5`, id, after, limit)
	out := []automation.Event{}
	for _, b := range rows {
		var e automation.Event
		if x := json.Unmarshal(b, &e); x != nil {
			return nil, x
		}
		out = append(out, e)
	}
	return out, err
}
func (r *automationRepository) PendingStarts(ctx context.Context) ([]*automation.Execution, error) {
	rows, err := r.query(ctx, `SELECT to_json(e) FROM automation_executions e JOIN automation_outbox o ON o.execution_id=e.id AND o.tenant_id=e.tenant_id AND o.environment_id=e.environment_id WHERE e.tenant_id=$1 AND e.environment_id=$2 AND e.state IN ('pending','running','paused') ORDER BY o.updated_at,o.id LIMIT 200`)
	out := []*automation.Execution{}
	for _, b := range rows {
		var e automation.Execution
		if x := json.Unmarshal(b, &e); x != nil {
			return nil, x
		}
		out = append(out, &e)
	}
	return out, err
}
func (r *automationRepository) MarkStarted(ctx context.Context, id string) error {
	return r.db.WithTx(ctx, func(tx context.Context) error {
		if err := r.exec(tx, `UPDATE automation_executions SET workflow_execution_ref=$4,updated_at=$5 WHERE tenant_id=$1 AND environment_id=$2 AND id=$3`, id, "automation-execution:"+id, clock.Now()); err != nil {
			return err
		}
		return r.exec(tx, `UPDATE automation_outbox SET state='delivered',processed_at=$4,updated_at=$4 WHERE tenant_id=$1 AND environment_id=$2 AND execution_id=$3`, id, clock.Now())
	})
}

func (r *automationRepository) MarkEvaluated(ctx context.Context, id, revision string, next time.Time) error {
	return r.exec(ctx, `UPDATE automation_triggers SET next_evaluation_at=$5,updated_at=$6 WHERE tenant_id=$1 AND environment_id=$2 AND automation_id=$3 AND revision_id=$4`, id, revision, next, clock.Now())
}
