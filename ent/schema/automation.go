package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// Automation stores a scoped automation component.
type Automation struct{ ent.Schema }

func (Automation) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (Automation) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("kind"), field.String("resource_type"), field.String("state"), field.Int("version").Default(0), field.String("published_revision_id").Optional()}
}
func (Automation) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "state", "id").StorageKey("idx_automation_state"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_scope")}
}
