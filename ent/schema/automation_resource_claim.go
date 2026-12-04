package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationResourceClaim stores a scoped automation component.
type AutomationResourceClaim struct{ ent.Schema }

func (AutomationResourceClaim) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationResourceClaim) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("execution_id"), field.String("collection_group"), field.String("resource_type"), field.String("resource_id"), field.Time("claimed_at")}
}
func (AutomationResourceClaim) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_resource_claim_scope"), index.Fields("tenant_id", "environment_id", "collection_group", "resource_type", "resource_id").Unique().StorageKey("uq_automation_resource_claim_business")}
}
