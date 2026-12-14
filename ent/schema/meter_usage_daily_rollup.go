package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// MeterUsageDailyRollup is a customer's checkpointed usage of one meter over [start_time, end_time), one UTC day
// today. It holds that range's usage up to the customer's watermark.
type MeterUsageDailyRollup struct {
	ent.Schema
}

func (MeterUsageDailyRollup) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "meter_usage_daily_rollup"}}
}

func (MeterUsageDailyRollup) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

func (MeterUsageDailyRollup) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),

		field.String("customer_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			Immutable(),

		field.String("meter_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			Immutable(),

		field.String("aggregation_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty().
			GoType(types.AggregationType("")),

		field.Time("start_time").
			Immutable(),

		field.Time("end_time").
			Immutable(),

		field.Other("total", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(34,15)",
			}),
	}
}

func (MeterUsageDailyRollup) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "customer_id", "meter_id", "start_time").
			Unique().
			StorageKey("meterusagedailyrollup_customer_meter_start"),
	}
}
