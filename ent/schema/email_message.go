package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// EmailMessage stores conversation content; email_logs remains the delivery-attempt ledger.
type EmailMessage struct{ ent.Schema }

func (EmailMessage) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.EnvironmentMixin{}}
}

func (EmailMessage) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }

	return []ent.Field{
		field.String("id").
			SchemaType(varchar("50")).
			Unique().
			Immutable(),

		field.String("thread_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		// direction is inbound for mail from the customer and outbound for mail sent to them.
		field.String("direction").
			SchemaType(varchar("20")).
			NotEmpty().
			Immutable(),

		// provider_message_id is the email provider's own ID for the message.
		field.String("provider_message_id").
			SchemaType(varchar("255")).
			Optional().
			Nillable().
			Immutable(),

		field.String("from_address").
			SchemaType(varchar("320")).
			NotEmpty().
			Immutable(),

		// from_name is the sender's display name.
		field.String("from_name").
			SchemaType(varchar("320")).
			Optional().
			Nillable().
			Immutable(),

		field.Strings("to_addresses").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Immutable(),

		field.String("subject").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable().
			Immutable(),

		field.String("body_text").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable().
			Immutable(),

		// attachments names the files the message carried, such as the invoice PDF.
		field.Strings("attachments").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Optional().
			Immutable(),

		field.Time("sent_at").
			Immutable(),
	}
}

func (EmailMessage) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "thread_id", "sent_at").
			StorageKey("idx_email_messages_thread_sent_at"),
		// One row per provider message in a thread, whatever its direction: an API reply and its webhook echo can race,
		// and a message first stored inbound becomes outbound in place once the provider files it as sent.
		index.Fields("thread_id", "provider_message_id").
			Unique().
			StorageKey("idx_email_messages_thread_provider_message").
			Annotations(entsql.IndexWhere("provider_message_id IS NOT NULL")),
	}
}
