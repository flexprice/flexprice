package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationTrigger stores a scoped automation component.
type AutomationTrigger struct{ ent.Schema }

func (AutomationTrigger) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationTrigger) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("revision_id"), field.String("trigger_type"), field.JSON("schedule_config", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional(), field.String("timezone"), field.Time("next_evaluation_at").Optional().Nillable()}
}
func (AutomationTrigger) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "revision_id").Unique().StorageKey("uq_trigger_revision"),
		index.Fields("tenant_id", "environment_id", "next_evaluation_at").StorageKey("idx_trigger_pending"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_trigger_scope")}
}
