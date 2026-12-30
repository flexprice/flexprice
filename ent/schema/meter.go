package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Meter holds the schema definition for the Meter entity.
type Meter struct {
	ent.Schema
}

// Mixin of the Meter.
func (Meter) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the Meter.
func (Meter) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),
		field.String("event_name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			NotEmpty(),
		field.String("name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			NotEmpty(),
		field.JSON("aggregation", MeterAggregation{}).
			Default(MeterAggregation{
				Type:  types.AggregationCount,
				Field: "",
			}),
		field.JSON("filters", []MeterFilter{}).
			Default([]MeterFilter{}),
		field.String("filter_expression").
			SchemaType(map[string]string{
				"postgres": "varchar(2048)",
			}).
			Optional(),
		field.String("reset_usage").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Default(string(types.ResetUsageBillingPeriod)),
	}
}

// Indexes of the Meter.
func (Meter) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id"),
		index.Fields("tenant_id", "environment_id", "status").
			StorageKey("idx_meter_tenant_env_status").
			Annotations(entsql.IndexWhere(
				"((status)::text = ANY (ARRAY['published'::text, 'archived'::text]))",
			)),
	}
}

// Additional types needed for JSON fields
type MeterFilter struct {
	Key     string   `json:"key"`
	Values  []string `json:"values"`
	Exclude bool     `json:"exclude,omitempty"`
}

// MeterAggregation defines the aggregation configuration for a meter
type MeterAggregation struct {
	Type  types.AggregationType `json:"type"`
	Field string                `json:"field,omitempty"`
	// Expression is an optional CEL expression to compute per-event quantity from event.properties.
	// When set, it replaces Field-based extraction. Property names are used directly (e.g., token * duration * pixel).
	Expression string           `json:"expression,omitempty"`
	Multiplier *decimal.Decimal `json:"multiplier,omitempty"`
	BucketSize types.WindowSize `json:"bucket_size,omitempty"`
	// GroupBy is the property name in event.properties to group by before aggregating.
	// Requires MAX aggregation. Windowing comes from the price, so this no longer
	// implies a meter-level bucket_size.
	// When set, aggregation is applied per unique value of this property within each bucket,
	// then the per-group results are summed to produce the bucket total.
	GroupBy string `json:"group_by,omitempty"`
}
