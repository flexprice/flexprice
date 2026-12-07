package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationStepResult is the outcome of one step for one target in one run. Stage and step counts are
// derived from these rows. An approval step's request and decision live on its row.
type AutomationStepResult struct {
	ent.Schema
}

func (AutomationStepResult) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (AutomationStepResult) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	jsonb := map[string]string{"postgres": "jsonb"}
	text := map[string]string{"postgres": "text"}
	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		field.String("automation_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("run_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("revision_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("step_id").SchemaType(varchar("64")).NotEmpty().Immutable(),
		field.String("step_type").SchemaType(varchar("20")).Immutable(),
		field.String("action").SchemaType(varchar("50")).Optional().Nillable().Immutable(),
		field.String("target_type").SchemaType(varchar("50")).Immutable(),
		field.String("target_id").SchemaType(varchar("50")).Immutable(),
		// state is pending, running, waiting, succeeded, failed, skipped or cancelled.
		field.String("state").SchemaType(varchar("20")).Default("pending"),
		field.String("reason").SchemaType(varchar("50")).Optional().Nillable(),
		// outcome is the owning service's result for an effect, e.g. queued, sent, awaiting_review.
		field.String("outcome").SchemaType(varchar("30")).Optional().Nillable(),
		// effect_key names the logical business effect; unique so it happens once.
		field.String("effect_key").SchemaType(varchar("255")).Optional().Nillable(),
		field.Int("attempts").Default(0),
		field.JSON("result_ref", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.JSON("output", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.String("error").SchemaType(text).Optional().Nillable(),
		field.Time("started_at").Optional().Nillable(),
		field.Time("ended_at").Optional().Nillable(),
		// Approval steps only.
		field.Time("deadline").Optional().Nillable(),
		field.String("decision").SchemaType(varchar("20")).Optional().Nillable(),
		field.String("decided_by").SchemaType(varchar("50")).Optional().Nillable(),
		field.Time("decided_at").Optional().Nillable(),
		field.String("decision_note").SchemaType(text).Optional().Nillable(),
		field.String("title").SchemaType(text).Optional().Nillable(),
	}
}

func (AutomationStepResult) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "run_id", "step_id", "target_id").
			Unique().StorageKey("uq_automation_step_results_target"),
		index.Fields("tenant_id", "environment_id", "effect_key").
			Unique().StorageKey("uq_automation_step_results_effect").
			Annotations(entsql.IndexWhere("effect_key IS NOT NULL")),
		index.Fields("tenant_id", "environment_id", "automation_id", "step_type", "state").
			StorageKey("idx_automation_step_results_state"),
	}
}
