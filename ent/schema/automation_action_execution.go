package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationActionExecution stores a scoped automation component.
type AutomationActionExecution struct{ ent.Schema }

func (AutomationActionExecution) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationActionExecution) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("execution_id"), field.String("revision_id"), field.String("action_id"), field.String("action_key"), field.String("state"), field.Time("due_at"), field.Int("attempts").Default(0), field.JSON("result_ref", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional(), field.String("error_code").Optional(), field.Time("started_at").Optional().Nillable(), field.Time("ended_at").Optional().Nillable()}
}
func (AutomationActionExecution) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "state", "due_at").StorageKey("idx_action_execution_pending"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_action_execution_scope"), index.Fields("tenant_id", "environment_id", "execution_id", "action_key").Unique().StorageKey("uq_automation_action_execution_business")}
}
