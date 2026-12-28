package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Promise is a customer's promise to pay an invoice, or one tranche of it. While it is open, reminders for the
// invoice are held; payment keeps it, and a promised date past its grace breaks it.
type Promise struct{ ent.Schema }

func (Promise) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.EnvironmentMixin{}}
}

func (Promise) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }

	return []ent.Field{
		field.String("id").
			SchemaType(varchar("50")).
			Unique().
			Immutable(),

		field.String("invoice_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		field.String("customer_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		// source_email_log_id is the reply the promise was read from; empty for one a person entered.
		field.String("source_email_log_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable().
			Immutable(),

		// tranche_group_id ties the tranches of one promise to pay in parts.
		field.String("tranche_group_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable().
			Immutable(),

		field.Int("tranche_index").
			Default(1).
			Immutable(),

		field.Other("promised_amount", decimal.Decimal{}).
			SchemaType(map[string]string{"postgres": "numeric(20,8)"}).
			Immutable(),

		field.String("currency").
			SchemaType(varchar("10")).
			NotEmpty().
			Immutable(),

		// promised_date is empty while the promise needs a date.
		field.Time("promised_date").
			SchemaType(map[string]string{"postgres": "date"}).
			Optional().
			Nillable(),

		field.Int("grace_days").
			Default(0),

		// grace_until is the last instant the promise holds reminders: the end of promised_date plus grace_days.
		field.Time("grace_until").
			Optional().
			Nillable(),

		field.String("state").
			SchemaType(varchar("20")).
			GoType(types.PromiseState("")),

		field.String("note").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable(),

		field.Time("resolved_at").
			Optional().
			Nillable(),

		field.String("resolved_reason").
			SchemaType(varchar("30")).
			Optional().
			Nillable().
			GoType(types.PromiseResolvedReason("")),
	}
}

func (Promise) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "invoice_id", "created_at").
			StorageKey("idx_promises_invoice_created").
			Annotations(entsql.DescColumns("created_at")),
		// The grace sweep finds the active promises past their grace.
		index.Fields("grace_until").
			StorageKey("idx_promises_active_grace").
			Annotations(entsql.IndexWhere("(((state)::text = 'active'::text) AND ((status)::text = 'published'::text))")),
	}
}
