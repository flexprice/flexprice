package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// Suggestion is one reviewable suggestion about an entity, such as Ferry's reading of a customer's reply on an
// invoice. review_status is the operator's decision; status is the base record status.
type Suggestion struct{ ent.Schema }

func (Suggestion) Mixin() []ent.Mixin {
	return []ent.Mixin{baseMixin.BaseMixin{}, baseMixin.EnvironmentMixin{}}
}

func (Suggestion) Fields() []ent.Field {
	varchar := func(n string) map[string]string { return map[string]string{"postgres": "varchar(" + n + ")"} }
	jsonb := map[string]string{"postgres": "jsonb"}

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

		// source_email_log_id is the message the suggestion read; each message is read once per suggestion type.
		field.String("source_email_log_id").
			SchemaType(varchar("50")).
			Optional().
			Nillable().
			Immutable(),

		field.String("suggestion_type").
			SchemaType(varchar("50")).
			NotEmpty().
			Immutable().
			GoType(types.SuggestionType("")),

		field.String("source").
			SchemaType(varchar("20")).
			NotEmpty().
			Immutable().
			GoType(types.SuggestionSource("")),

		field.Int("confidence").
			Default(0).
			Immutable(),

		field.JSON("evidence", &types.ReplyTriageEvidence{}).
			SchemaType(jsonb).
			Optional().
			Immutable(),

		field.JSON("payload", &types.ReplyTriagePayload{}).
			SchemaType(jsonb).
			Immutable(),

		field.String("review_status").
			SchemaType(varchar("20")).
			Default(string(types.SuggestionStatusPending)).
			GoType(types.SuggestionStatus("")),

		// override_payload is what the operator settled on when it differs from payload.
		field.JSON("override_payload", &types.ReplyTriagePayload{}).
			SchemaType(jsonb).
			Optional(),

		field.String("reviewed_by").
			SchemaType(varchar("50")).
			Optional().
			Nillable(),

		field.Time("reviewed_at").
			Optional().
			Nillable(),
	}
}

func (Suggestion) Indexes() []ent.Index {
	return []ent.Index{
		// A redelivered webhook or a retried workflow cannot read one message twice.
		index.Fields("tenant_id", "environment_id", "source_email_log_id", "suggestion_type").
			Unique().
			StorageKey("idx_suggestions_source_message").
			Annotations(entsql.IndexWhere("((source_email_log_id IS NOT NULL) AND ((status)::text = 'published'::text))")),
		// The Replies tab and supersede read an invoice's suggestions by review status.
		index.Fields("tenant_id", "environment_id", "entity_type", "entity_id", "review_status").
			StorageKey("idx_suggestions_entity_review"),
	}
}
