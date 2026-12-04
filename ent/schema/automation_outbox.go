package schema

import (
	"encoding/json"
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationOutbox stores a scoped automation component.
type AutomationOutbox struct{ ent.Schema }

func (AutomationOutbox) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.AutomationEnvironmentMixin{}}
}
func (AutomationOutbox) Fields() []ent.Field {
	return []ent.Field{field.String("id").Unique().Immutable(), field.String("automation_id"), field.String("execution_id"), field.String("command_type"), field.String("deduplication_key"), field.JSON("payload", json.RawMessage{}).SchemaType(map[string]string{"postgres": "jsonb"}).Optional(), field.String("state"), field.Int("attempts").Default(0), field.Time("available_at"), field.Time("processed_at").Optional().Nillable()}
}
func (AutomationOutbox) Indexes() []ent.Index {
	return []ent.Index{index.Fields("tenant_id", "environment_id", "updated_at", "id").StorageKey("idx_outbox_recovery"), index.Fields("tenant_id", "environment_id", "id").Unique().StorageKey("uq_automation_outbox_scope"), index.Fields("tenant_id", "environment_id", "deduplication_key").Unique().StorageKey("uq_automation_outbox_business")}
}

func (AutomationOutbox) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "automation_outbox"}}
}
