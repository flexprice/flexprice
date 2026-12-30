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

var Idx_tenant_environment_invoice_number_unique = "idx_tenant_environment_invoice_number_unique"

var Idx_tenant_environment_idempotency_key_unique = "idx_tenant_environment_idempotency_key_unique"

// Invoice holds the schema definition for the Invoice entity.
type Invoice struct {
	ent.Schema
}

// Mixin of the Invoice.
func (Invoice) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the Invoice.
func (Invoice) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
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
			Nillable(),

		field.String("subscription_customer_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Immutable().
			Comment("Subscription owner customer ID; set internally for subscription invoices"),

		field.String("invoice_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			Immutable().
			GoType(types.InvoiceType("")),
		field.String("invoice_status").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Default(string(types.InvoiceStatusDraft)).
			GoType(types.InvoiceStatus("")),
		field.String("payment_status").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Default(string(types.PaymentStatusPending)).
			GoType(types.PaymentStatus("")),
		// Not immutable: conversion at finalize switches the invoice from the charge currency to
		// the customer's billing currency (§3.5).
		field.String("currency").
			SchemaType(map[string]string{
				"postgres": "varchar(10)",
			}).
			NotEmpty(),
		field.Other("amount_due", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Default(decimal.Zero),
		field.Other("amount_paid", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Default(decimal.Zero),

		field.Other("amount_remaining", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Default(decimal.Zero),

		field.Other("subtotal", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Default(decimal.Zero),

		// adjustment_amount is the total sum of credit notes of type "adjustment".
		field.Other("adjustment_amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Default(decimal.Zero),

		// Promised, not settled: the sum of finalized refund credit notes.
		// Settled cash lives on refunds.settled_amount.
		field.Other("refunded_amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Default(decimal.Zero),

		field.Other("total_tax", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Nillable().
			Default(decimal.Zero),
		field.Other("total_discount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Nillable().
			Default(decimal.Zero),
		field.Other("total", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Optional().
			Default(decimal.Zero),
		field.JSON("custom_currency", &types.CustomCurrency{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Optional(),
		field.JSON("fx_conversion", &types.FxConversion{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Optional(),
		field.JSON("billing_entity", &types.InvoiceBillingEntity{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Optional(),
		field.String("billing_entity_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),
		field.String("description").
			Optional(),
		field.Time("due_date").
			Optional().
			Nillable(),
		field.Time("paid_at").
			Optional().
			Nillable(),
		field.Time("voided_at").
			Optional().
			Nillable(),
		field.Time("finalized_at").
			Optional().
			Nillable(),
		field.Time("issue_date").
			Optional().
			Nillable(),
		field.Time("last_computed_at").
			Optional().
			Nillable(),
		// overdue_at is set once, by the overdue detector, when the invoice first goes past due unpaid.
		field.Time("overdue_at").
			Optional().
			Nillable(),
		field.String("billing_period").
			Optional().
			Nillable().
			Immutable().
			GoType(types.BillingPeriod("")),
		field.Time("period_start").
			Optional().
			Nillable().
			Immutable(),
		// Mutable so a period that ends early can move its open draft's end instead of orphaning it.
		field.Time("period_end").
			Optional().
			Nillable(),
		field.String("invoice_pdf_url").
			Optional().
			Nillable(),
		field.String("billing_reason").
			Optional(),
		field.JSON("metadata", map[string]string{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),
		field.Int("version").
			Default(1),
		field.String("invoice_number").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			Comment("Generated invoice number unique per tenant"),
		field.Int("billing_sequence").
			SchemaType(map[string]string{
				"postgres": "integer",
			}).
			Optional().
			Nillable().
			Comment("Sequence number for subscription billing periods"),

		field.Other("total_prepaid_credits_applied", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			// TODO: remove optional and nillable after migration
			Optional().
			Nillable().
			Default(decimal.Zero).
			Comment("Total prepaid credits applied to this invoice"),

		field.String("idempotency_key").
			SchemaType(map[string]string{
				"postgres": "varchar(100)",
			}).
			Optional().
			Nillable().
			Comment("Key for ensuring idempotent invoice creation"),

		field.String("recalculated_invoice_id").
			Optional().
			Nillable().
			Comment("ID of the replacement invoice created when this invoice was recalculated after voiding"),

		field.String("source_type").
			GoType(types.InvoiceSourceType("")).
			Optional().
			Immutable().
			Comment("How this invoice was created; 'checkout' marks one owned by a hosted checkout session"),

		field.Bool("is_manually_edited").
			Default(false).
			Comment("True once a user has manually added, edited, or removed a line item on this draft invoice"),

		field.String("tax_exemption_reason_code").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable().
			GoType(types.TaxExemptionReasonCode("")).
			Comment("Why no tax was charged; null only when tax was actually charged"),
	}
}

// Edges of the Invoice.
func (Invoice) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("line_items", InvoiceLineItem.Type),
		edge.To("coupon_applications", CouponApplication.Type).
			Comment("Invoice can have multiple coupon applications"),
	}
}

// Indexes of the Invoice.
func (Invoice) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "customer_id", "invoice_status", "payment_status", "status").
			StorageKey("idx_tenant_customer_status").
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
		index.Fields("tenant_id", "environment_id", "subscription_id", "invoice_status", "payment_status", "status").
			StorageKey("idx_tenant_subscription_status"),
		index.Fields("tenant_id", "environment_id", "invoice_type", "invoice_status", "payment_status", "status").
			StorageKey("idx_tenant_type_status"),
		index.Fields("tenant_id", "environment_id", "due_date", "invoice_status", "payment_status", "status").
			StorageKey("idx_tenant_due_date_status"),

		// Invoice number is unique per tenant and environment
		index.Fields("tenant_id", "environment_id", "invoice_number").
			Unique().
			Annotations(entsql.IndexWhere("((invoice_number IS NOT NULL) AND ((invoice_number)::text <> ''::text) AND ((status)::text = 'published'::text))")).
			StorageKey(Idx_tenant_environment_invoice_number_unique),
		// idempotency key is unique per tenant and environment
		index.Fields("tenant_id", "environment_id", "idempotency_key").
			Unique().
			StorageKey(Idx_tenant_environment_idempotency_key_unique).
			Annotations(entsql.IndexWhere("((idempotency_key IS NOT NULL) AND ((status)::text = 'published'::text) AND ((invoice_status)::text <> 'VOIDED'::text))")),
		// Self-billing's hourly cross-tenant sum reads finalized invoices by finalized_at.
		index.Fields("finalized_at").
			StorageKey("idx_invoices_finalized_at_published").
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND ((invoice_status)::text = 'FINALIZED'::text))")),
		// Draft finalization cron pages candidates by id.
		index.Fields("id").
			StorageKey("idx_invoices_computed_drafts_id").
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND ((invoice_status)::text = 'DRAFT'::text) AND (last_computed_at IS NOT NULL))")),
		index.Fields("tenant_id", "environment_id", "billing_entity_id").
			StorageKey("idx_invoices_tenant_env_billing_entity"),
		// Collections board: open receivables aggregated and paged by due date without touching the heap.
		index.Fields("tenant_id", "environment_id", "due_date").
			StorageKey("idx_invoices_open_receivables").
			Annotations(entsql.IndexAnnotation{
				Where:          "(((status)::text = 'published'::text) AND ((invoice_status)::text = 'FINALIZED'::text) AND ((payment_status)::text <> 'SUCCEEDED'::text) AND (amount_remaining > (0)::numeric))",
				IncludeColumns: []string{"id", "customer_id", "currency", "amount_remaining", "invoice_number"},
			}),
		// Collections board: invoices paid in the recent window, newest first, served without touching the heap.
		index.Fields("tenant_id", "environment_id", "paid_at").
			StorageKey("idx_invoices_paid_recent").
			Annotations(
				entsql.DescColumns("paid_at"),
				entsql.IndexAnnotation{
					Where:          "(((status)::text = 'published'::text) AND ((invoice_status)::text = 'FINALIZED'::text) AND ((payment_status)::text = ANY (ARRAY[('SUCCEEDED'::character varying)::text, ('OVERPAID'::character varying)::text])))",
					IncludeColumns: []string{"id", "customer_id", "currency", "amount_due", "invoice_number"},
				},
			),
		// Overdue detector: finalized invoices not yet marked overdue, read across tenants by due date.
		index.Fields("due_date").
			StorageKey("idx_invoices_overdue_pending").
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND ((invoice_status)::text = 'FINALIZED'::text) AND (overdue_at IS NULL))")),
		index.Fields("subscription_id", "period_start", "period_end").
			StorageKey("idx_subscription_period_unique").
			Annotations(entsql.IndexWhere("(((invoice_status)::text <> 'VOIDED'::text) AND (subscription_id IS NOT NULL))")),
	}
}
