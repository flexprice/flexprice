package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationEmailConfig stores a scoped automation component.
type AutomationEmailConfig struct{ ent.Schema }

func (AutomationEmailConfig) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationEmailConfig) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("revision_id"), field.String("action_id"), field.String("recipient_strategy"), field.String("subject"), field.String("body"), field.String("review_policy")}
}
func (AutomationEmailConfig) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_email_config_scope"), index.Fields("tenant_id", "environment_id", "action_id").Unique().StorageKey("uq_automation_email_config_business")}
}
