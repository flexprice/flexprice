package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// CollectionCase stores collection state for one invoice independently of its email conversations.
type CollectionCase struct{ ent.Schema }

func (CollectionCase) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.EnvironmentMixin{}}
}

func (CollectionCase) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		field.String("invoice_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("case_status").SchemaType(varchar("30")).Default("active"),
		field.String("pause_reason").SchemaType(varchar("50")).Optional().Nillable(),
		field.Time("paused_until").Optional().Nillable(),
		field.Time("last_message_at").Optional().Nillable(),
	}
}

func (CollectionCase) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "invoice_id").Unique().StorageKey("idx_collection_cases_invoice").Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
	}
}
