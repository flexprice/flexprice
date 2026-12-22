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

		field.String("provider").
			SchemaType(varchar("30")).
			NotEmpty().
			Immutable(),

		// provider_message_id is the email provider's own ID for the message.
		field.String("provider_message_id").
			SchemaType(varchar("255")).
			Optional().
			Nillable().
			Immutable(),

		// message_id, in_reply_to and references_ids hold the RFC 5322 threading headers.
		field.String("message_id").
			SchemaType(varchar("998")).
			Optional().
			Nillable().
			Immutable(),

		field.String("in_reply_to").
			SchemaType(varchar("998")).
			Optional().
			Nillable().
			Immutable(),

		field.Strings("references_ids").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Optional().
			Immutable(),

		field.String("from_address").
			SchemaType(varchar("320")).
			NotEmpty().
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

		field.String("body_html").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable().
			Immutable(),

		// quoted_text is the earlier conversation quoted below the reply, split off from body_text.
		field.String("quoted_text").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable().
			Immutable(),

		field.JSON("headers", map[string]interface{}{}).
			Optional().
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Immutable(),

		field.Time("sent_at").
			Optional().
			Nillable().
			Immutable(),
	}
}

func (EmailMessage) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "thread_id", "sent_at").
			StorageKey("idx_email_messages_thread_sent_at"),
		// A customer message is stored once per thread; scoped to the thread so one thread's copy never hides another's.
		index.Fields("thread_id", "provider", "provider_message_id").
			Unique().
			StorageKey("idx_email_messages_provider_message").
			Annotations(entsql.IndexWhere("provider_message_id IS NOT NULL AND ((direction)::text = 'inbound'::text)")),
		// An API reply and its outbound webhook echo can race; one row per sent message in a thread.
		index.Fields("thread_id", "provider_message_id").
			Unique().
			StorageKey("idx_email_messages_thread_outbound").
			Annotations(entsql.IndexWhere("provider_message_id IS NOT NULL AND ((direction)::text = 'outbound'::text)")),
		index.Fields("message_id").
			StorageKey("idx_email_messages_message_id"),
	}
}
