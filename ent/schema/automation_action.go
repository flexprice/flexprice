package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationAction stores a scoped automation component.
type AutomationAction struct{ ent.Schema }

func (AutomationAction) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationAction) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("revision_id"), field.String("action_key"), field.String("action_type"), field.Int("position").Default(0), field.String("anchor"), field.Int("offset_days").Default(0), field.JSON("config", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional()}
}
func (AutomationAction) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "automation_id", "revision_id", "id").Unique().StorageKey("uq_action_revision_owner"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_action_scope"), index.Fields("tenant_id", "environment_id", "revision_id", "action_key").Unique().StorageKey("uq_automation_action_business")}
}
