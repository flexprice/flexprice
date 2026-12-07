package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// Automation is the stable identity of a Playbook. Its configuration lives on automation_revisions;
// this row only points at the draft being edited and the revision that new runs use.
type Automation struct {
	ent.Schema
}

func (Automation) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (Automation) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		// resource_type is fixed at creation: a Playbook that selects invoices never starts selecting customers.
		field.String("resource_type").SchemaType(varchar("50")).NotEmpty().Immutable(),
		// state is the business lifecycle: draft, active, paused or archived.
		field.String("state").SchemaType(varchar("20")).Default("draft"),
		// version increments on every write and guards concurrent edits.
		field.Int("version").Default(1),
		field.String("draft_revision_id").SchemaType(varchar("50")).Optional().Nillable(),
		field.String("published_revision_id").SchemaType(varchar("50")).Optional().Nillable(),
		// trigger_type mirrors the published (or else draft) revision's trigger, for listing and event routing.
		field.String("trigger_type").SchemaType(varchar("20")).Default("manual"),
		field.String("trigger_event").SchemaType(varchar("100")).Optional().Nillable(),
		field.String("name").SchemaType(varchar("255")).Default(""),
	}
}

func (Automation) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "state", "id").StorageKey("idx_automations_state"),
		index.Fields("tenant_id", "environment_id", "trigger_event").StorageKey("idx_automations_trigger_event"),
	}
}
