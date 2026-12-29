package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// Idx_email_threads_provider_thread is exported so the repository can match pq.Error.Constraint when a provider
// thread is recorded a second time.
const Idx_email_threads_provider_thread = "idx_email_threads_provider_thread"

// EmailThread is one provider conversation about an entity. Its reply state says whether the customer awaits an
// answer; reminders never change it.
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

		// entity_type and entity_id name what the conversation is about.
		field.String("entity_type").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable().
			GoType(types.SystemEntityType("")),

		field.String("entity_id").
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
			NotEmpty().
			GoType(types.EmailProvider("")),

		// provider_thread_id is the email provider's own ID for the conversation.
		field.String("provider_thread_id").
			SchemaType(varchar("255")).
			NotEmpty(),

		field.String("subject").
			SchemaType(map[string]string{"postgres": "text"}).
			Optional().
			Nillable(),

		// thread_status is closed once nothing is left to collect; messages are still recorded on a closed thread.
		field.String("thread_status").
			SchemaType(varchar("30")).
			Default(string(types.EmailThreadStatusOpen)).
			GoType(types.EmailThreadStatus("")),

		field.Time("last_message_at").
			Optional().
			Nillable(),

		// awaiting_reply is true while the customer waits for an answer from the merchant. A reminder does not clear it;
		// only a merchant answer to the latest customer message does.
		field.Bool("awaiting_reply").
			Default(false),

		// last_exchange_at is when the customer last replied or the merchant last answered; reminders do not count.
		field.Time("last_exchange_at").
			Optional().
			Nillable(),

		// reply_count is how many messages the customer wrote in the thread, and last_reply_at when the latest was written.
		field.Int("reply_count").
			Default(0),

		field.Time("last_reply_at").
			Optional().
			Nillable(),
	}
}

func (EmailThread) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "entity_type", "entity_id").
			StorageKey("idx_email_threads_entity"),
		index.Fields("tenant_id", "environment_id", "connection_id", "provider_thread_id").
			Unique().
			StorageKey(Idx_email_threads_provider_thread).
			Annotations(entsql.IndexWhere("connection_id IS NOT NULL AND ((status)::text = 'published'::text)")),
	}
}
