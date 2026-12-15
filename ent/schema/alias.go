package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// Alias holds the schema definition for a normalized detail (a payer name) mapped to the entity it belongs to,
// with where that was learned. Status deleted turns it off.
type Alias struct {
	ent.Schema
}

const (
	Idx_alias_tenant_env_entity_type_value = "idx_alias_tenant_env_entity_type_value"
)

func (Alias) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (Alias) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }

	return []ent.Field{
		field.String("id").
			SchemaType(varchar("50")).
			Unique().
			Immutable(),

		field.String("entity_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		field.String("entity_type").
			GoType(types.AliasEntityType("")).
			SchemaType(varchar("20")).
			NotEmpty().
			Immutable(),

		field.String("value_normalized").
			SchemaType(varchar("255")).
			NotEmpty().
			Immutable(),

		field.String("source_type").
			GoType(types.AliasSource("")).
			SchemaType(varchar("20")).
			NotEmpty(),

		field.String("source_id").
			SchemaType(varchar("50")).
			NotEmpty(),
	}
}

func (Alias) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "aliases"},
	}
}

func (Alias) Edges() []ent.Edge {
	return nil
}

func (Alias) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "entity_type", "value_normalized").
			Unique().
			StorageKey(Idx_alias_tenant_env_entity_type_value).
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
	}
}
