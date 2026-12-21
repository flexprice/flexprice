package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/flexprice/flexprice/ent/schema/mixin"
)

// AnalyticsRollupConfig reserves stable property slots for an environment.
type AnalyticsRollupConfig struct{ ent.Schema }

func (AnalyticsRollupConfig) Mixin() []ent.Mixin {
	return []ent.Mixin{mixin.BaseMixin{}, mixin.EnvironmentMixin{}}
}

func (AnalyticsRollupConfig) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").SchemaType(map[string]string{"postgres": "varchar(50)"}).Unique().Immutable(),
		field.Bool("enabled").Default(false),
		field.JSON("property_slots", map[string]string{}).SchemaType(map[string]string{"postgres": "jsonb"}),
		field.JSON("slot_activated_at", map[string]time.Time{}).SchemaType(map[string]string{"postgres": "jsonb"}),
		field.Int64("version").Default(1),
	}
}

func (AnalyticsRollupConfig) Indexes() []ent.Index {
	// Retain slot ownership across archive and reactivation so historical columns never change meaning.
	return []ent.Index{index.Fields("tenant_id", "environment_id").Unique().StorageKey("idx_analytics_rollup_configs_scope")}
}
