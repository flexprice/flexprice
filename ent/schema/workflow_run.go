package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowRun holds the schema definition for the WorkflowRun entity.
type WorkflowRun struct {
	ent.Schema
}

const (
	WorkflowRunWorkflowDefinitionIDIdempotencyKeyConstraint = "idx_workflow_runs_definition_idempotency_key_unique"
)

// Mixin of the WorkflowRun.
func (WorkflowRun) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the WorkflowRun.
func (WorkflowRun) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),

		field.String("workflow_definition_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable(),

		field.String("workflow_definition_version_id").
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
			Nillable(),

		field.String("run_status").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			GoType(types.WorkflowRunStatus("")).
			Default(string(types.WorkflowRunStatusQueued)),

		field.JSON("output", types.WorkflowRunOutput{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),

		field.JSON("step_state", types.WorkflowStepStates{}).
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

// Edges of the WorkflowRun.
func (WorkflowRun) Edges() []ent.Edge {
	return nil
}

// Indexes of the WorkflowRun.
func (WorkflowRun) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("workflow_definition_id", "idempotency_key").
			Unique().
			StorageKey(WorkflowRunWorkflowDefinitionIDIdempotencyKeyConstraint),
		index.Fields("tenant_id", "environment_id", "workflow_definition_id", "created_at").
			StorageKey("idx_workflow_runs_tenant_env_definition_created"),
		index.Fields("tenant_id", "environment_id", "workflow_definition_id", "concurrency_value", "run_status").
			StorageKey("idx_workflow_runs_tenant_env_definition_concurrency_status"),
		index.Fields("tenant_id", "environment_id", "created_at").
			StorageKey("idx_workflow_runs_tenant_env_created"),
	}
}
