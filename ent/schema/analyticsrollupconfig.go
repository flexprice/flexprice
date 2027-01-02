package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// AnalyticsRollupConfig stores stable property mappings for an environment.
type AnalyticsRollupConfig struct {
	ent.Schema
}

func (AnalyticsRollupConfig) Mixin() []ent.Mixin {
	return []ent.Mixin{mixin.BaseMixin{}, mixin.EnvironmentMixin{}}
}

func (AnalyticsRollupConfig) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{"postgres": "varchar(50)"}).
			Unique().
			Immutable(),
		field.JSON("property_mappings", []types.PropertyMapping{}).
			SchemaType(map[string]string{"postgres": "jsonb"}),
		field.Time("live_ingestion_from").Optional().Nillable(),
		field.Bool("backfill_complete").Default(false),
		field.Int64("version").Default(1),
	}
}

func (AnalyticsRollupConfig) Indexes() []ent.Index {
	// Retain mappings across archive and reactivation so historical columns never change meaning.
	return []ent.Index{
		index.Fields("tenant_id", "environment_id").
			Unique().
			StorageKey("idx_analytics_rollup_configs_scope"),
	}
}
