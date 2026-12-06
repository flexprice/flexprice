package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationRun is one logical evaluation of a Playbook: a schedule fire, a manual request or an event.
// Temporal retries and Continue-As-New stay inside one run. The row is a reporting projection;
// Temporal decides what executes.
type AutomationRun struct {
	ent.Schema
}

func (AutomationRun) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (AutomationRun) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		field.String("automation_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		// revision_id pins the published configuration before any effect; recovery reuses it.
		field.String("revision_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		// trigger_type is schedule, manual, event or rerun.
		field.String("trigger_type").SchemaType(varchar("20")).Immutable(),
		// occurrence_key identifies the logical occurrence (schedule fire time, event id, request id).
		field.String("occurrence_key").SchemaType(varchar("255")).Immutable(),
		field.String("workflow_id").SchemaType(varchar("255")).Immutable(),
		field.String("rerun_of").SchemaType(varchar("50")).Optional().Nillable().Immutable(),
		field.Bool("repeat_effects").Default(false).Immutable(),
		field.String("target_id").SchemaType(varchar("50")).Optional().Nillable().Immutable(),
		field.Time("evaluated_at").Immutable(),
		// execution_status is running, completed, failed or cancelled.
		field.String("execution_status").SchemaType(varchar("20")).Default("running"),
		// business_outcome is running, no_matches, completed, partial_failure or failed.
		field.String("business_outcome").SchemaType(varchar("20")).Default("running"),
		field.Int("evaluated_count").Default(0),
		field.Int("matched_count").Default(0),
		field.Time("started_at").Immutable(),
		field.Time("ended_at").Optional().Nillable(),
		field.String("error").SchemaType(map[string]string{"postgres": "text"}).Optional().Nillable(),
	}
}

func (AutomationRun) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "automation_id", "occurrence_key").
			Unique().StorageKey("uq_automation_runs_occurrence"),
		index.Fields("tenant_id", "environment_id", "automation_id", "started_at").StorageKey("idx_automation_runs_started"),
	}
}
