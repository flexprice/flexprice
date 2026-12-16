package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/shopspring/decimal"
)

// ArrFact is one segment of a subscription's product over which its annualized
// rate doesn't change. No BaseMixin: the table is derived and fully
// recomputable, and rows are hard-deleted.
type ArrFact struct {
	ent.Schema
}

func (ArrFact) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	numeric := map[string]string{"postgres": "numeric(38,9)"}
	date := map[string]string{"postgres": "date"}

	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),

		field.String("tenant_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("environment_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("customer_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("subscription_id").SchemaType(varchar("50")).NotEmpty().Immutable(),
		field.String("plan_id").SchemaType(varchar("50")).Optional().Nillable(),
		field.String("product_id").SchemaType(varchar("50")).Default(""),

		field.Time("segment_start").SchemaType(date),
		field.Time("segment_end").SchemaType(date).Optional().Nillable(),

		field.String("currency").SchemaType(varchar("10")),
		field.Other("gross_amount", decimal.Decimal{}).SchemaType(numeric),
		field.Other("discount_applied", decimal.Decimal{}).SchemaType(numeric).Default(decimal.Zero),
	}
}

func (ArrFact) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "subscription_id", "product_id", "segment_start").
			Unique().
			StorageKey("arr_facts_segment"),
		index.Fields("tenant_id", "environment_id", "subscription_id").
			StorageKey("arr_facts_subscription"),
	}
}

func (ArrFact) Edges() []ent.Edge { return nil }
