package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// AutomationRevision is one version of a Playbook's configuration. A draft can be edited; a published
// revision never changes, so runs can always be explained by the revision they used.
type AutomationRevision struct {
	ent.Schema
}

func (AutomationRevision) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (AutomationRevision) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	jsonb := map[string]string{"postgres": "jsonb"}
	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		field.String("automation_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.Int("revision_number").Immutable(),
		// state is draft, published (in use by new runs) or superseded (published earlier).
		field.String("state").SchemaType(varchar("20")).Default("draft"),
		field.String("name").SchemaType(varchar("255")).Default(""),
		field.String("description").SchemaType(map[string]string{"postgres": "text"}).Optional().Nillable(),
		field.JSON("trigger", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.JSON("target", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.JSON("steps", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.JSON("settings", map[string]interface{}{}).SchemaType(jsonb).Optional(),
		field.Time("published_at").Optional().Nillable(),
		field.String("published_by").SchemaType(varchar("50")).Optional().Nillable(),
	}
}

func (AutomationRevision) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "automation_id", "revision_number").
			Unique().StorageKey("uq_automation_revisions_number"),
	}
}
