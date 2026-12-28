package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// InvoiceLineItem holds the schema definition for the InvoiceLineItem entity.
type InvoiceLineItem struct {
	ent.Schema
}

// Mixin of the InvoiceLineItem.
func (InvoiceLineItem) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the InvoiceLineItem.
func (InvoiceLineItem) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),
		field.String("invoice_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			Immutable(),
		field.String("customer_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			Immutable(),
		field.String("subscription_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("entity_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("entity_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable().
			GoType(types.InvoiceLineItemEntityType("")),
		field.String("plan_display_name").
			Optional().
			Nillable().
			Immutable(),
		field.String("price_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("price_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable().
			GoType(types.PriceType("")),
		field.String("meter_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("meter_display_name").
			Optional().
			Nillable().
			Immutable(),
		field.String("price_unit_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("price_unit").
			SchemaType(map[string]string{
				"postgres": "varchar(3)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.Other("price_unit_amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Nillable().
			Immutable(),
		field.String("display_name").
			Optional().
			Nillable().
			Immutable(),
		field.Other("amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Default(decimal.Zero),
		// Exact minus billed, in the currency the charge was priced in; set on fixed subscription charges only.
		field.Other("rounding_difference", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(25,15)",
			}).
			Optional().
			Nillable(),
		field.Other("quantity", decimal.Decimal{}).
			SchemaType(map[string]string{
				// Token meters reach 10^12 units a month; numeric(20,8) caps just under that.
				"postgres": "numeric(30,8)",
			}).
			Default(decimal.Zero),
		// Not immutable: conversion at finalize rewrites the line into the billing currency (§3.6).
		field.String("currency").
			SchemaType(map[string]string{
				"postgres": "varchar(10)",
			}).
			NotEmpty(),
		field.Time("period_start").
			Optional().
			Nillable(),
		field.Time("period_end").
			Optional().
			Nillable(),
		field.JSON("metadata", map[string]string{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),
		field.JSON("commitment_info", &types.CommitmentInfo{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),
		field.Other("prepaid_credits_applied", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			// TODO: remove optional and nillable after migration
			Optional().
			Nillable().
			Default(decimal.Zero).
			Comment("Amount in invoice currency reduced from line item due to prepaid credits application"),

		field.Other("line_item_discount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			// TODO: remove optional and nillable after migration
			Optional().
			Nillable().
			Default(decimal.Zero).
			Comment("Discount amount in invoice currency applied to this line item"),

		field.Other("invoice_level_discount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			// TODO: remove optional and nillable after migration
			Optional().
			Nillable().
			Default(decimal.Zero).
			Comment("Discount amount in invoice currency applied to all line items on the invoice"),

		field.String("subscription_line_item_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable().
			Comment("ID of the subscription_line_item that generated this invoice line item"),

		field.String("commitment_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),

		field.String("billing_instalment_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable(),

		field.String("product_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		field.Other("adjusted_entitlement_quantity", decimal.Decimal{}).
			SchemaType(map[string]string{
				// Up to quantity, so as wide as quantity.
				"postgres": "numeric(30,8)",
			}).
			Optional().
			Nillable().
			Comment("Entitlement-covered units deducted from raw usage. Nil when no entitlement applied"),

		field.String("parent_line_item_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable().
			Comment("ID of the line item this one replaced, if it was created by editing an existing line item"),

		field.JSON("custom_currency", &types.CustomCurrencyLineItem{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),
		field.JSON("fx_conversion", &types.FxConversion{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Optional(),
	}
}

// Edges of the InvoiceLineItem.
func (InvoiceLineItem) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("invoice", Invoice.Type).
			Ref("line_items").
			Field("invoice_id").
			Unique().
			Required().
			Immutable(),
		edge.To("coupon_applications", CouponApplication.Type).
			Comment("Invoice line item can have multiple coupon applications"),
	}
}

// Indexes of the InvoiceLineItem.
func (InvoiceLineItem) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "invoice_id", "status"),
		index.Fields("tenant_id", "environment_id", "customer_id", "status"),
		index.Fields("tenant_id", "environment_id", "subscription_id", "status"),
		index.Fields("tenant_id", "environment_id", "price_id", "status"),
		index.Fields("tenant_id", "environment_id", "meter_id", "status"),
		index.Fields("period_start", "period_end"),
		index.Fields("subscription_id", "status"),
		index.Fields("tenant_id", "environment_id", "commitment_id").
			Annotations(entsql.IndexWhere("(commitment_id IS NOT NULL)")),
		index.Fields("tenant_id", "environment_id", "billing_instalment_id").
			Annotations(entsql.IndexWhere("(billing_instalment_id IS NOT NULL)")),
	}
}
