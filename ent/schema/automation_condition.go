package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationCondition stores a scoped automation component.
type AutomationCondition struct{ ent.Schema }

func (AutomationCondition) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationCondition) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("revision_id"), field.String("field"), field.String("operator"), field.JSON("value", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional(), field.Int("position").Default(0)}
}
func (AutomationCondition) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_condition_scope")}
}
