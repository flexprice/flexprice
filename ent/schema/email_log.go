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

// Idx_email_log_provider_message is exported so the repository can match pq.Error.Constraint when a provider
// message is stored a second time.
const Idx_email_log_provider_message = "emaillog_provider_provider_message_id"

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

		// Who sends it is fixed once the email is queued: a mailbox changed or disconnected before sending never
		// rewrites the sender, mailbox or provider of an email already queued.
		field.String("from_address").
			SchemaType(varchar("320")).
			NotEmpty().
			Immutable(),

		field.String("reply_to").
			SchemaType(varchar("320")).
			NotEmpty().
			Immutable(),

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
			Immutable().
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
			Immutable().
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
			Nillable().
			Immutable(),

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

		// next_attempt_at is when a queued email waiting out a provider rate limit may be tried again.
		field.Time("next_attempt_at").
			SchemaType(map[string]string{"postgres": "timestamptz"}).
			Optional().
			Nillable(),

		// pending_provider_thread_id is the provider thread of a sent email whose thread is not yet fully recorded;
		// pending_provider_thread_cursor is the page of it to read next.
		field.String("pending_provider_thread_id").
			SchemaType(varchar("255")).
			Optional().
			Nillable(),

		field.Text("pending_provider_thread_cursor").
			Optional().
			Nillable(),

		// send_uncertain marks a queued email an earlier attempt may have sent, so a retry reuses its idempotency key
		// and the console reply that may have gone out keeps holding the answer it was sent for.
		field.Bool("send_uncertain").
			Default(false),
	}
}

func (EmailLog) Indexes() []ent.Index {
	return []ent.Index{
		// One email per provider message, so a redelivered dunning thread message is recorded once.
		index.Fields("provider", "provider_message_id").
			Unique().
			StorageKey(Idx_email_log_provider_message).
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
		// A reply finds the sent email whose thread is not yet recorded. The column is rarely set and cleared on
		// recovery, so the index stays tiny however much other mail reaches the mailbox.
		index.Fields("tenant_id", "environment_id", "pending_provider_thread_id").
			StorageKey("idx_email_log_pending_provider_thread").
			Annotations(entsql.IndexWhere("(pending_provider_thread_id IS NOT NULL)")),
		// A dunning thread's messages in order.
		index.Fields("tenant_id", "environment_id", "email_thread_id", "sent_at").
			StorageKey("idx_email_log_thread_sent_at").
			Annotations(entsql.IndexWhere("(email_thread_id IS NOT NULL)")),
	}
}
