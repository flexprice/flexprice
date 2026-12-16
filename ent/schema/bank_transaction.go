package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// BankTransaction holds the schema definition for one bank statement line, staged until a person confirms where its money goes.
type BankTransaction struct {
	ent.Schema
}

const (
	BankTransactionIdempotencyKeyUniqueConstraint = "idx_bank_transaction_tenant_env_idempotency_key"
	BankTransactionFileIndex                      = "idx_bank_transaction_tenant_env_file_sha256"
	BankTransactionStatusValueDateIndex           = "idx_bank_transaction_tenant_env_status_value_date"
)

func (BankTransaction) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (BankTransaction) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	text := map[string]string{"postgres": "text"}
	numeric := map[string]string{"postgres": "numeric(20,8)"}
	jsonb := map[string]string{"postgres": "jsonb"}

	return []ent.Field{
		field.String("id").
			SchemaType(varchar("50")).
			Unique().
			Immutable(),

		// The bank's transaction id within its account when the statement has one, else the row's content.
		field.String("idempotency_key").
			SchemaType(varchar("64")).
			Immutable(),

		field.String("file_sha256").
			SchemaType(varchar("64")).
			NotEmpty(),

		field.String("file_name").
			SchemaType(varchar("255")).
			NotEmpty(),

		field.Other("amount", decimal.Decimal{}).
			SchemaType(numeric),

		field.String("currency").
			SchemaType(varchar("10")),

		field.Time("value_date"),

		field.String("narration").
			SchemaType(text).
			Default(""),

		field.String("payer_name").
			SchemaType(varchar("255")).
			Default(""),

		field.String("source").
			GoType(types.BankTransactionSource("")).
			SchemaType(varchar("30")).
			Default(string(types.BankTransactionSourceStatementUpload)).
			Immutable(),

		field.String("reconciliation_status").
			GoType(types.BankTransactionStatus("")).
			SchemaType(varchar("20")).
			Default(string(types.BankTransactionStatusPending)),

		// The reason a person gave for the line's last ignore or reopen.
		field.String("reconciliation_reason").
			SchemaType(text).
			Default(""),

		field.String("classification").
			GoType(types.MatchClassification("")).
			SchemaType(varchar("30")).
			Default(""),

		field.Time("classified_at").
			Optional().
			Nillable(),

		// What matching suggests for the line: one entry per suggestion type, the latest run's.
		field.JSON("suggestions", suggestion.Suggestions{}).
			SchemaType(jsonb).
			Optional(),

		// The person's choice of customer and split: editable while pending, frozen once confirmed.
		field.String("customer_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable(),

		field.JSON("split", &Split{}).
			SchemaType(jsonb).
			Optional(),

		field.String("confirmed_by").
			SchemaType(varchar("50")).
			Default(""),

		field.Time("confirmed_at").
			Optional().
			Nillable(),
	}
}

func (BankTransaction) Edges() []ent.Edge {
	return nil
}

func (BankTransaction) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "idempotency_key").
			Unique().
			StorageKey(BankTransactionIdempotencyKeyUniqueConstraint).
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
		index.Fields("tenant_id", "environment_id", "file_sha256").
			StorageKey(BankTransactionFileIndex),
		index.Fields("tenant_id", "environment_id", "reconciliation_status", "value_date").
			StorageKey(BankTransactionStatusValueDateIndex),
	}
}

// Split is the stored shape of where a bank transaction's money goes: amounts to invoices and the unapplied rest.
type Split struct {
	Lines           []Line          `json:"lines"`
	UnappliedAmount decimal.Decimal `json:"unapplied_amount" swaggertype:"string"`
	// CustomerName is the confirmed customer's name when the line was confirmed.
	CustomerName string `json:"customer_name,omitempty"`
}

// Line is an amount to one invoice.
type Line struct {
	InvoiceID string          `json:"invoice_id" validate:"required"`
	Amount    decimal.Decimal `json:"amount" swaggertype:"string"`
	// InvoiceNumber is the invoice's number, set when the line is confirmed; a request's value is ignored.
	InvoiceNumber string `json:"invoice_number,omitempty"`
}
