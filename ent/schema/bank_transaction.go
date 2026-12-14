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

// BankTransaction is one bank statement line, staged until a person confirms where its money goes. It carries the
// line as read, the system's suggestion and the person's choice; confirming writes payments on invoices.
type BankTransaction struct {
	ent.Schema
}

func (BankTransaction) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (BankTransaction) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	text := map[string]string{"postgres": "text"}
	money := map[string]string{"postgres": "numeric(20,8)"}
	jsonb := map[string]string{"postgres": "jsonb"}

	return []ent.Field{
		field.String("id").SchemaType(varchar("50")).Unique().Immutable(),

		// The line as read from the statement.
		field.String("fingerprint").SchemaType(varchar("64")).Immutable(),
		field.String("transaction_key").SchemaType(varchar("64")).Optional().Nillable(),
		field.String("file_sha256").SchemaType(varchar("64")).Optional().Nillable(),
		field.String("file_name").SchemaType(varchar("255")).Optional().Nillable(),
		field.Other("amount", decimal.Decimal{}).SchemaType(money),
		field.String("currency").SchemaType(varchar("10")),
		field.Time("value_date"),
		field.String("narration").SchemaType(text).Optional().Nillable(),
		field.String("payer_name").SchemaType(varchar("255")).Optional().Nillable(),
		field.String("payer_account").SchemaType(varchar("100")).Optional().Nillable(),
		field.String("source").GoType(types.BankTransactionSource("")).SchemaType(varchar("30")).
			Default(string(types.BankTransactionSourceStatementUpload)).Immutable(),

		// Where it stands.
		field.String("reconciliation_status").GoType(types.BankTransactionStatus("")).SchemaType(varchar("20")).
			Default(string(types.BankTransactionStatusPending)),
		// reconciliation_reason is the reason a person gave for the line's last ignore or undo.
		field.String("reconciliation_reason").SchemaType(text).Optional().Nillable(),
		field.String("duplicate_of_id").SchemaType(varchar("50")).Optional().Nillable(),

		// The system's suggestion; matching writes these, a person never does.
		field.String("classification").GoType(types.MatchClassification("")).SchemaType(varchar("30")).Optional().Nillable(),
		field.String("classification_version").SchemaType(varchar("20")).Optional().Nillable(),
		field.Time("classified_at").Optional().Nillable(),
		field.String("suggested_customer_id").SchemaType(varchar("50")).Optional().Nillable(),
		field.JSON("suggested_split", &types.BankTransactionSplit{}).Optional().SchemaType(jsonb),
		field.JSON("match_evidence", &types.MatchEvidence{}).Optional().SchemaType(jsonb),

		// The person's choice; editable while PENDING, frozen once CONFIRMED.
		field.String("customer_id").SchemaType(varchar("50")).Optional().Nillable(),
		field.JSON("split", &types.BankTransactionSplit{}).Optional().SchemaType(jsonb),
		field.String("confirmed_by").SchemaType(varchar("50")).Optional().Nillable(),
		field.Time("confirmed_at").Optional().Nillable(),
	}
}

func (BankTransaction) Edges() []ent.Edge {
	return nil
}

func (BankTransaction) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "fingerprint").
			Unique().
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")).
			StorageKey("idx_bank_transaction_tenant_env_fingerprint"),
		index.Fields("tenant_id", "environment_id", "transaction_key").
			Unique().
			Annotations(entsql.IndexWhere("((transaction_key IS NOT NULL) AND ((status)::text = 'published'::text))")).
			StorageKey("idx_bank_transaction_tenant_env_transaction_key"),
		index.Fields("tenant_id", "environment_id", "file_sha256").
			StorageKey("idx_bank_transaction_tenant_env_file_sha256"),
		index.Fields("tenant_id", "environment_id", "reconciliation_status", "value_date").
			StorageKey("idx_bank_transaction_tenant_env_status_value_date"),
	}
}
