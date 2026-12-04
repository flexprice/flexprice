package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationExecutionEvent stores a scoped automation component.
type AutomationExecutionEvent struct{ ent.Schema }

func (AutomationExecutionEvent) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationExecutionEvent) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("execution_id"), field.String("action_execution_id").Optional(), field.String("event_type"), field.String("from_state").Optional(), field.String("to_state").Optional(), field.Time("occurred_at"), field.JSON("details", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional(), field.String("correlation_id")}
}
func (AutomationExecutionEvent) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "execution_id", "id").StorageKey("idx_event_cursor"),
		index.Fields("tenant_id", "environment_id", "execution_id", "occurred_at", "id").StorageKey("idx_execution_event_pending"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_execution_event_scope")}
}
