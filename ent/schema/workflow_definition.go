package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// Workflow holds the schema definition for the Workflow entity.
type WorkflowDefinition struct {
	ent.Schema
}

const (
	WorkflowDefinitionTenantIDEnvironmentIDLookupKeyConstraint = "idx_workflow_definitions_tenant_env_lookup_key_published"
	WorkflowDefinitionDefaultPerUseCaseConstraint              = "idx_wf_def_default_once"
)

// Mixin of the Workflow.
func (WorkflowDefinition) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the Workflow.
func (WorkflowDefinition) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),

		field.String("lookup_key").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Immutable().
			NotEmpty(),

		field.String("name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			NotEmpty(),

		field.String("current_version_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty(),

		// workflow_use_case separates Dunning Playbooks from general workflows; it never changes.
		field.String("workflow_use_case").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			GoType(types.WorkflowUseCase("")).
			Default(string(types.WorkflowUseCaseAutomation)).
			Immutable(),

		// position orders the definitions of one use case; the first match wins.
		field.Int("position").
			Default(0),

		// is_default marks the locked catch-all of a use case: always last, never deleted.
		field.Bool("is_default").
			Default(false).
			Immutable(),

		field.Bool("enabled").
			Default(true),
	}
}

// Edges of the Workflow.
func (WorkflowDefinition) Edges() []ent.Edge {
	return nil
}

// Indexes of the Workflow.
func (WorkflowDefinition) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "lookup_key").
			Unique().
			StorageKey(WorkflowDefinitionTenantIDEnvironmentIDLookupKeyConstraint).
			Annotations(entsql.IndexWhere("(((status)::text = 'published'::text) AND (lookup_key IS NOT NULL) AND ((lookup_key)::text <> ''::text))")),
		index.Fields("tenant_id", "environment_id", "status", "created_at").
			StorageKey("idx_workflow_definitions_tenant_env_status_created"),
		index.Fields("tenant_id", "environment_id", "workflow_use_case", "position").
			StorageKey("idx_wf_def_usecase_order"),
		index.Fields("tenant_id", "environment_id", "workflow_use_case").
			Unique().
			StorageKey(WorkflowDefinitionDefaultPerUseCaseConstraint).
			Annotations(entsql.IndexWhere("is_default")),
	}
}
