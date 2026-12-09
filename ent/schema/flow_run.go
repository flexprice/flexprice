package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// FlowRun holds the schema definition for the FlowRun entity.
type FlowRun struct {
	ent.Schema
}

const (
	FlowRunFlowIDIdempotencyKeyConstraint = "idx_flow_runs_flow_idempotency_key_unique"
)

// Mixin of the FlowRun.
func (FlowRun) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the FlowRun.
func (FlowRun) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),

		field.String("flow_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable(),

		field.String("flow_version_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable(),

		field.String("idempotency_key").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Immutable(),

		field.String("request_hash").
			SchemaType(map[string]string{
				"postgres": "varchar(64)",
			}).
			Immutable(),

		field.JSON("input", map[string]interface{}{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),

		field.String("concurrency_value").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional().
			Default(""),

		field.String("run_status").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			GoType(types.FlowRunStatus("")).
			Default(string(types.FlowRunStatusQueued)),

		field.JSON("output", types.FlowRunOutput{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),

		field.JSON("step_state", types.FlowStepStates{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),

		field.String("failed_step_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),

		field.String("failure_reason").
			SchemaType(map[string]string{
				"postgres": "varchar(100)",
			}).
			Optional().
			Nillable(),

		field.Text("failure_message").
			Optional().
			Nillable(),

		field.String("temporal_workflow_id").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}),

		field.String("temporal_run_id").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional().
			Nillable(),

		field.Time("started_at").
			Optional().
			Nillable(),

		field.Time("completed_at").
			Optional().
			Nillable(),
	}
}

// Edges of the FlowRun.
func (FlowRun) Edges() []ent.Edge {
	return nil
}

// Indexes of the FlowRun.
func (FlowRun) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("flow_id", "idempotency_key").
			Unique().
			StorageKey(FlowRunFlowIDIdempotencyKeyConstraint),
		index.Fields("tenant_id", "environment_id", "flow_id", "created_at").
			StorageKey("idx_flow_runs_tenant_env_flow_created"),
		index.Fields("tenant_id", "environment_id", "flow_id", "concurrency_value", "run_status").
			StorageKey("idx_flow_runs_tenant_env_flow_concurrency_status"),
		index.Fields("tenant_id", "environment_id", "created_at").
			StorageKey("idx_flow_runs_tenant_env_created"),
	}
}
