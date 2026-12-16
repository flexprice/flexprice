package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// ArrFact is one segment of a subscription line or commitment over which its
// annualized rate doesn't change. No BaseMixin: the table is derived and fully
// recomputable, and rows are hard-deleted.
type ArrFact struct {
	ent.Schema
}

func (ArrFact) Fields() []ent.Field {
	numeric := map[string]string{"postgres": "numeric(38,9)"}
	text := map[string]string{"postgres": "text"}
	date := map[string]string{"postgres": "date"}

	return []ent.Field{
		field.String("id").SchemaType(text).Unique().Immutable(),

		field.String("tenant_id").SchemaType(text).NotEmpty().Immutable(),
		field.String("environment_id").SchemaType(text).NotEmpty().Immutable(),
		field.String("customer_id").SchemaType(text).NotEmpty().Immutable(),
		field.String("subscription_id").SchemaType(text).NotEmpty().Immutable(),
		field.String("plan_id").SchemaType(text).Optional().Nillable(),
		field.String("product_id").SchemaType(text).Optional().Nillable(),

		field.String("line_type").GoType(types.ARRLineType("")).SchemaType(text),
		field.String("line_id").SchemaType(text).NotEmpty(),

		field.Time("seg_start").SchemaType(date),
		field.Time("seg_end").SchemaType(date).Optional().Nillable(),

		field.String("currency").SchemaType(text),
		field.Other("gross_arr", decimal.Decimal{}).SchemaType(numeric),
		field.Other("discount_arr", decimal.Decimal{}).SchemaType(numeric).Default(decimal.Zero),
	}
}

func (ArrFact) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "line_id", "seg_start").
			Unique().
			StorageKey("arr_facts_segment"),
		index.Fields("tenant_id", "environment_id", "subscription_id").
			StorageKey("arr_facts_subscription"),
	}
}

func (ArrFact) Edges() []ent.Edge { return nil }
