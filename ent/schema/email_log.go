package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// Idx_email_log_auto_once is exported so the repository can match pq.Error.Constraint
// when a second automatic email is inserted for the same entity and template.
const Idx_email_log_auto_once = "idx_email_log_auto_once"

// Idx_email_log_idempotency_key is exported so the repository can match pq.Error.Constraint
// when a manual send repeats an idempotency key.
const Idx_email_log_idempotency_key = "idx_email_log_idempotency_key"

// Idx_email_log_thread_provider_message is exported so the repository can name the conflict that drops a provider
// message already recorded in a dunning thread.
const Idx_email_log_thread_provider_message = "idx_email_log_thread_provider_message"

// EmailLog holds the schema definition for one email sent to a customer, or received from one in a dunning thread.
type EmailLog struct {
	ent.Schema
}

func (EmailLog) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (EmailLog) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }

	return []ent.Field{
		field.String("id").
			SchemaType(varchar("50")).
			Unique().
			Immutable(),

		field.String("entity_type").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable().
			GoType(types.SystemEntityType("")),

		field.String("entity_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		field.String("customer_id").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable(),

		field.String("template_key").
			SchemaType(varchar("100")).
			NotEmpty().
			Immutable().
			GoType(types.EmailTemplateKey("")),

		field.String("trigger").
			SchemaType(varchar("20")).
			NotEmpty().
			Immutable().
			GoType(types.EmailTrigger("")),

		// From, Reply-To and provider change only when a queued email falls back from a disconnected mailbox
		// to the shared sender, before anything was sent (EmailLogRepository.SwitchSender).
		field.String("from_address").
			SchemaType(varchar("320")).
			NotEmpty(),

		field.String("reply_to").
			SchemaType(varchar("320")).
			NotEmpty(),

		field.Strings("to_addresses").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Immutable(),

		field.Strings("cc_addresses").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Optional().
			Immutable().
			Default([]string{}),

		field.Text("subject").
			Immutable(),

		field.String("provider").
			SchemaType(varchar("20")).
			NotEmpty().
			GoType(types.EmailProvider("")),

		// Microsoft Graph message ids run past 100 characters.
		field.String("provider_message_id").
			SchemaType(varchar("255")).
			Optional().
			Nillable(),

		field.String("delivery_status").
			SchemaType(varchar("30")).
			NotEmpty().
			GoType(types.EmailDeliveryStatus("")),

		field.Text("status_reason").
			Optional().
			Nillable(),

		field.Time("sent_at").
			SchemaType(map[string]string{"postgres": "timestamptz"}).
			Optional().
			Nillable(),

		field.Time("delivered_at").
			SchemaType(map[string]string{"postgres": "timestamptz"}).
			Optional().
			Nillable(),

		field.String("idempotency_key").
			SchemaType(varchar("128")).
			Optional().
			Nillable().
			Immutable(),

		field.Other("metadata", types.Metadata{}).
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Optional().
			Default(types.Metadata{}),

		field.String("direction").
			SchemaType(varchar("20")).
			Default(string(types.EmailDirectionOutbound)).
			GoType(types.EmailDirection("")),

		// email_thread_id places the email in a dunning thread; only a sent or received one is a message of it.
		field.String("email_thread_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable(),

		// connection_id is the connected mailbox that sent or received the email.
		field.String("connection_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable(),

		field.String("from_name").
			SchemaType(varchar("320")).
			Optional().
			Nillable(),

		// body_text is what the sender wrote, without the quoted history.
		field.Text("body_text").
			Optional().
			Nillable(),

		// attachments names the files the email carried.
		field.Strings("attachments").
			SchemaType(map[string]string{"postgres": "jsonb"}).
			Optional(),

		// answered_email_log_id is the thread message a console reply answers.
		field.String("answered_email_log_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable().
			Immutable(),
	}
}

func (EmailLog) Indexes() []ent.Index {
	return []ent.Index{
		// One email per provider message.
		index.Fields("provider", "provider_message_id").
			Unique().
			Annotations(entsql.IndexWhere("provider_message_id IS NOT NULL")),
		index.Fields("tenant_id", "environment_id", "entity_type", "entity_id", "created_at").
			StorageKey("idx_email_log_entity_created_at").
			Annotations(entsql.DescColumns("created_at")),
		// At most one automatic email per entity and template, even if the trigger is redelivered.
		index.Fields("tenant_id", "environment_id", "entity_id", "template_key").
			Unique().
			StorageKey(Idx_email_log_auto_once).
			Annotations(entsql.IndexWhere("((trigger)::text = 'auto'::text)")),
		index.Fields("tenant_id", "environment_id", "delivery_status", "created_at"),
		// A repeated manual send with the same key returns the first email.
		index.Fields("tenant_id", "environment_id", "idempotency_key").
			Unique().
			StorageKey(Idx_email_log_idempotency_key).
			Annotations(entsql.IndexWhere("idempotency_key IS NOT NULL")),
		// The email dispatcher finds environments with queued emails without scanning every email sent.
		index.Fields("tenant_id", "environment_id", "created_at").
			StorageKey("idx_email_log_queued").
			Annotations(entsql.IndexWhere("((delivery_status)::text = 'queued'::text)")),
		// A reply finds the sent mailbox email whose thread could not be recorded. The mark is rare and cleared on
		// recovery, so the index stays tiny however much other mail reaches the mailbox.
		index.Fields("tenant_id", "environment_id").
			StorageKey("idx_email_log_nylas_unrecorded_thread").
			Annotations(entsql.IndexWhere("((metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL)")),
		// A provider message is recorded once per dunning thread, whichever path sees it first.
		index.Fields("email_thread_id", "provider_message_id").
			Unique().
			StorageKey(Idx_email_log_thread_provider_message).
			Annotations(entsql.IndexWhere("((email_thread_id IS NOT NULL) AND (provider_message_id IS NOT NULL))")),
		// A dunning thread's messages in order.
		index.Fields("tenant_id", "environment_id", "email_thread_id", "sent_at").
			StorageKey("idx_email_log_thread_sent_at").
			Annotations(entsql.IndexWhere("(email_thread_id IS NOT NULL)")),
	}
}
