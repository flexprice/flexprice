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

const Idx_customer_alias_tenant_env_kind_value = "idx_customer_alias_tenant_env_kind_value"

// CustomerAlias maps a normalized detail (bank account, name, email, domain) to the customer it belongs to, with
// where that was learned (a payment, a person, a contract, an import). Status deleted turns it off.
type CustomerAlias struct {
	ent.Schema
}

func (CustomerAlias) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (CustomerAlias) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }

	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),
		field.String("customer_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("kind").GoType(types.CustomerAliasKind("")).SchemaType(varchar("20")).Immutable(),
		field.String("value_normalized").SchemaType(varchar("255")).NotEmpty().Immutable(),
		field.String("source_type").GoType(types.CustomerAliasSource("")).SchemaType(varchar("20")).Optional().Nillable(),
		field.String("source_id").SchemaType(varchar("50")).Optional().Nillable(),
	}
}

func (CustomerAlias) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "customer_aliases"}}
}

func (CustomerAlias) Edges() []ent.Edge {
	return nil
}

func (CustomerAlias) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "kind", "value_normalized").
			Unique().
			StorageKey(Idx_customer_alias_tenant_env_kind_value).
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
	}
}
