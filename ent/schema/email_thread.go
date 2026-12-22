package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// EmailThread is one provider conversation about an invoice. Its reply state says whether the customer's latest
// message awaits an answer; reminders never change it.
type EmailThread struct{ ent.Schema }

func (EmailThread) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.EnvironmentMixin{}}
}

func (EmailThread) Fields() []ent.Field {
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

		// connection_id is the mailbox connection the thread belongs to.
		field.String("connection_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable(),

		field.String("provider").
			SchemaType(varchar("30")).
			NotEmpty(),

		// provider_thread_id is the email provider's own ID for the conversation.
		field.String("provider_thread_id").
			SchemaType(varchar("255")).
			NotEmpty(),

		field.String("subject").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable(),

		field.String("thread_status").
			SchemaType(varchar("30")).
			Default("open"),

		field.Time("last_message_at").
			Optional().
			Nillable(),

		// customer_replied is true while the customer's latest reply in the thread is unanswered.
		field.Bool("customer_replied").
			Default(false),

		// last_exchange_at is when the customer last replied or the merchant last answered; reminders do not count.
		field.Time("last_exchange_at").
			Optional().
			Nillable(),

		field.JSON("metadata", map[string]interface{}{}).
			Optional().
			SchemaType(map[string]string{"postgres": "jsonb"}),
	}
}

func (EmailThread) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "invoice_id", "last_message_at").
			StorageKey("idx_email_threads_invoice_activity").
			Annotations(entsql.DescColumns("last_message_at")),
		index.Fields("tenant_id", "environment_id", "connection_id", "provider_thread_id").
			Unique().
			StorageKey("idx_email_threads_provider_thread").
			Annotations(entsql.IndexWhere("connection_id IS NOT NULL AND ((status)::text = 'published'::text)")),
	}
}
