package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Price holds the schema definition for the Price entity.
type Price struct {
	ent.Schema
}

// Mixin of the Price.
func (Price) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the Price.
func (Price) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),

		// display_name is the name of the price
		field.String("display_name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional(),

		field.Other("amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(25,15)",
			}).
			Immutable().
			Default(decimal.Zero),

		field.String("currency").
			SchemaType(map[string]string{
				"postgres": "varchar(3)",
			}).
			Immutable().
			NotEmpty(),

		field.String("display_amount").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Immutable().
			Optional().
			NotEmpty(),

		// price_unit_type is the type of the price unit- Fiat, Custom
		field.String("price_unit_type").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			NotEmpty().
			Default(string(types.PRICE_UNIT_TYPE_FIAT)).
			GoType(types.PriceUnitType("")),

		// price_unit_id is the id of the price unit
		field.String("price_unit_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable().
			Optional().
			Nillable(),
		// price_unit is the code of the price unit
		field.String("price_unit").
			SchemaType(map[string]string{
				"postgres": "varchar(3)",
			}).
			Immutable().
			Optional().
			Nillable(),

		// price_unit_amount is the amount of the price unit
		field.Other("price_unit_amount", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(25,15)",
			}).
			Immutable().
			Optional().
			Nillable().
			Default(decimal.Zero),

		// display_price_unit_amount is the amount of the price unit in the display currency
		field.String("display_price_unit_amount").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Immutable().
			Optional(),

		// conversion_rate is the conversion rate of the price unit to the fiat currency
		// amount in the fiat currency =  number of price units * conversion_rate (e.g. 1 BTC = 10000 USD)
		// ex if conversion_rate is 1, then 1 USD = 1 BTC
		// ex if conversion_rate is 2, then 1 USD = 0.5 BTC
		// ex if conversion_rate is 0.5, then 1 USD = 2 BTC
		field.Other("conversion_rate", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(25,15)",
			}).
			Immutable().
			Optional().
			Nillable().
			Default(decimal.NewFromInt(1)), // 1 USD = 1 BTC

		// min_quantity is the minimum quantity of the price
		field.Other("min_quantity", decimal.Decimal{}).
			SchemaType(map[string]string{
				"postgres": "numeric(20,8)",
			}).
			Immutable().
			Optional().
			Nillable(),

		field.String("type").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			NotEmpty().
			GoType(types.PriceType("")),

		field.String("billing_period").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			NotEmpty().
			GoType(types.BillingPeriod("")),

		field.Int("billing_period_count").
			Immutable().
			NonNegative(),

		field.String("billing_model").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			NotEmpty().
			Immutable().
			GoType(types.BillingModel("")),

		field.String("billing_cadence").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Default(string(types.BILLING_CADENCE_RECURRING)).
			Immutable().
			NotEmpty().
			GoType(types.BillingCadence("")),

		field.String("invoice_cadence").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Optional(). // TODO: Remove this once we have migrated all the data
			Immutable().
			GoType(types.InvoiceCadence("")),

		field.Int("trial_period_days").
			Default(0).
			NonNegative().
			Immutable(),

		field.String("meter_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable().
			Optional().
			Nillable(),

		field.JSON("filter_values", map[string][]string{}).
			Optional(),

		field.String("tier_mode").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			Optional().
			Nillable().
			GoType(types.BillingTier("")),

		// bucket_size windows the meter's aggregation for this price: the meter
		// aggregates within each window and the window results are summed.
		// Immutable so a change versions the price instead of silently
		// redefining the billable unit on every historical invoice.
		field.String("bucket_size").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			Optional().
			GoType(types.WindowSize("")),

		field.JSON("tiers", []*types.PriceTier{}).
			Immutable().
			Optional(),

		field.JSON("price_unit_tiers", []*types.PriceTier{}).
			Immutable().
			Optional(),

		field.JSON("transform_quantity", types.TransformQuantity{}).
			Immutable().
			Optional(),

		field.String("lookup_key").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional(),

		field.Text("description").
			Optional(),

		field.JSON("metadata", map[string]string{}).
			Optional(),

		field.String("entity_type").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Immutable().
			NotEmpty().
			Default(string(types.PRICE_ENTITY_TYPE_PLAN)).
			GoType(types.PriceEntityType("")),

		field.String("entity_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable().
			NotEmpty(),

		field.String("parent_price_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		// The exact plan or add-on price version this subscription price's amounts were computed from.
		// parent_price_id is the charge (its first version); this is the version. Set only on MARKUP
		// overrides: price sync ends the line item of a version that ended, sees that a new version already
		// has its copy, and a markup change rebuilds the rate from this version. A MANUAL override sets its
		// own pricing, so it has none.
		field.String("overridden_price_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		// How a subscription's override was made: MANUAL (pricing set by hand) or MARKUP (computed from
		// overridden_price_id). Null on plan and add-on prices, and on overrides made before it was recorded.
		field.String("override_source").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			GoType(types.PriceOverrideSource("")).
			Optional().
			Nillable(),

		field.Time("start_date").
			Nillable().
			Default(time.Now).
			Optional().
			Immutable(),

		field.Time("end_date").
			Optional().
			Nillable(),

		field.String("group_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		// Set once, on create or on update while empty; the service enforces it.
		field.String("product_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		// Monotonic sequence stamped on every plan-price state change that
		// subscriptions need to react to (create, end_date set, compat edit).
		// Used by the plan-price sync to find prices changed since each
		// subscription's last reconciliation.
		//
		// Declared as `bigserial` so Atlas's introspector and the schema agree
		// on the column being serial-backed — otherwise the diff produces a
		// spurious DROP SEQUENCE that fails because the column still depends
		// on it. The sequence is also pre-created by V4_prices_sequence.up.sql
		// for first-time setups where `migrate-postgres` runs before `migrate-ent`.
		field.Int64("sequence").
			SchemaType(map[string]string{
				"postgres": "bigserial",
			}),
	}
}

// Edges of the Price.
func (Price) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("costsheet", Costsheet.Type),
		edge.To("price_unit_edge", PriceUnit.Type).
			Field("price_unit_id").
			Immutable().
			Unique(),
	}
}

// Indexes of the Price.
func (Price) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "lookup_key").
			Unique().
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND (lookup_key IS NOT NULL) AND ((lookup_key)::text <> ''::text) AND (end_date IS NULL))")),
		index.Fields("tenant_id", "environment_id"),
		index.Fields("start_date", "end_date"),
		index.Fields("tenant_id", "environment_id", "group_id"),
		index.Fields("tenant_id", "environment_id", "product_id"),
		// To get "what changed since the sub's last synced_price_sequence"
		index.Fields("tenant_id", "environment_id", "entity_id", "entity_type", "sequence").
			Annotations(entsql.IndexWhere("((status)::text = 'published'::text)")),
		// Covers the subscription-scoped override NOT EXISTS in the plan-price sync
		// discovery CTE (plan_price_sync_v2.go), which probes by
		// (entity_id = sub_id, entity_type = 'SUBSCRIPTION', parent_price_id = plan_price_id).
		// Scoped to SUBSCRIPTION-scoped published rows to keep the index small.
		index.Fields("tenant_id", "environment_id", "entity_id", "parent_price_id").
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND ((entity_type)::text = 'SUBSCRIPTION'::text))")),
		// Covers the markup-copy probes in the plan-price sync: by (entity_id = sub_id, overridden_price_id = plan_price_id).
		index.Fields("tenant_id", "environment_id", "entity_id", "overridden_price_id").
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND ((entity_type)::text = 'SUBSCRIPTION'::text) AND (overridden_price_id IS NOT NULL))")),
	}
}
