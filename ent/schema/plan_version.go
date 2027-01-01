package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// PlanVersion holds the schema definition for a published change to a plan's prices.
type PlanVersion struct {
	ent.Schema
}

func (PlanVersion) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (PlanVersion) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{"postgres": "varchar(50)"}).
			Unique().
			Immutable(),

		field.String("plan_id").
			SchemaType(map[string]string{"postgres": "varchar(50)"}).
			NotEmpty().
			Immutable(),

		// Counted per plan, starting at 1.
		field.Int("version").
			Positive().
			Immutable(),

		field.String("audience").
			SchemaType(map[string]string{"postgres": "varchar(20)"}).
			NotEmpty().
			Immutable().
			GoType(types.PlanVersionAudience("")),

		// The plan's price sequence after the version's price changes were applied.
		field.Int64("price_sequence").
			Immutable(),

		field.Time("published_at").
			Immutable(),

		field.String("published_by").
			SchemaType(map[string]string{"postgres": "varchar(50)"}).
			Optional().
			Immutable(),
	}
}

func (PlanVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "plan_id", "version").
			Unique(),
	}
}
