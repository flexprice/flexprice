package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationExecution stores a scoped automation component.
type AutomationExecution struct{ ent.Schema }

func (AutomationExecution) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationExecution) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("revision_id"), field.String("resource_type"), field.String("resource_id"), field.String("occurrence_key"), field.String("state"), field.Time("next_action_at").Optional().Nillable(), field.Time("started_at").Optional().Nillable(), field.Time("ended_at").Optional().Nillable(), field.String("stop_reason").Optional(), field.String("workflow_execution_ref").Optional()}
}
func (AutomationExecution) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "automation_id", "id").Unique().StorageKey("uq_execution_automation_owner"), index.Fields("tenant_id", "environment_id", "automation_id", "revision_id", "id").Unique().StorageKey("uq_execution_revision_owner"),
		index.Fields("tenant_id", "environment_id", "state", "id").StorageKey("idx_execution_pending"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_execution_scope"), index.Fields("tenant_id", "environment_id", "resource_type", "resource_id", "occurrence_key").Unique().StorageKey("uq_automation_execution_business")}
}
