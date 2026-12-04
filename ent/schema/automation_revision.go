package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationRevision stores a scoped automation component.
type AutomationRevision struct{ ent.Schema }

func (AutomationRevision) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationRevision) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.Int("revision_number").Default(0), field.String("name"), field.String("description").Optional(), field.Int("priority").Default(0), field.String("state"), field.Time("published_at").Optional().Nillable()}
}
func (AutomationRevision) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "automation_id", "id").Unique().StorageKey("uq_automation_revision_owner"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_revision_scope"), index.Fields("tenant_id", "environment_id", "automation_id", "revision_number").Unique().StorageKey("uq_automation_revision_business")}
}
