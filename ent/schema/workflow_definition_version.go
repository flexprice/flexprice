package schema

import (
	"encoding/json"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowDefinitionVersion holds the schema definition for the WorkflowDefinitionVersion entity.
type WorkflowDefinitionVersion struct {
	ent.Schema
}

const (
	WorkflowDefinitionVersionWorkflowDefinitionIDVersionConstraint = "idx_workflow_definition_versions_definition_version_unique"
)

// Mixin of the WorkflowDefinitionVersion.
func (WorkflowDefinitionVersion) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the WorkflowDefinitionVersion.
func (WorkflowDefinitionVersion) Fields() []ent.Field {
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
			Immutable().
			NotEmpty(),

		field.Int("version").
			Immutable(),

		field.Int("schema_version").
			Immutable(),

		field.String("trigger_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Immutable().
			NotEmpty().
			GoType(types.WorkflowTriggerType("")),

		field.JSON("definition", json.RawMessage{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Immutable(),
	}
}

// Edges of the WorkflowDefinitionVersion.
func (WorkflowDefinitionVersion) Edges() []ent.Edge {
	return nil
}

// Indexes of the WorkflowDefinitionVersion.
func (WorkflowDefinitionVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "workflow_definition_id", "version").
			Unique().
			StorageKey(WorkflowDefinitionVersionWorkflowDefinitionIDVersionConstraint),
	}
}
