package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// Workflow holds the schema definition for the Workflow entity.
type WorkflowDefinition struct {
	ent.Schema
}

const (
	WorkflowDefinitionTenantIDEnvironmentIDLookupKeyConstraint = "idx_workflow_definitions_tenant_env_lookup_key_published"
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
	}
}
