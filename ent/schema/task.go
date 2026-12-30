package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// Task holds the schema definition for the Task entity.
type Task struct {
	ent.Schema
}

// Mixin of the Task.
func (Task) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the Task.
func (Task) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(100)",
			}).
			Unique().
			Immutable(),
		field.String("task_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty(),
		field.String("entity_type").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			NotEmpty(),
		field.String("scheduled_task_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Comment("Reference to the scheduled task that created this task (for export tasks)"),
		field.String("workflow_id").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional().
			Nillable().
			Comment("Temporal workflow ID (wrapper workflow) for tracking the execution"),
		field.String("file_url").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Default(""),
		field.String("file_name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional().
			Nillable(),
		field.String("file_type").
			SchemaType(map[string]string{
				"postgres": "varchar(10)",
			}).
			NotEmpty(),
		field.String("task_status").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Default("PENDING"),
		field.Int("total_records").
			Optional().
			Nillable(),
		field.Int("processed_records").
			Default(0),
		field.Int("successful_records").
			Default(0),
		field.Int("failed_records").
			Default(0),
		field.Text("error_summary").
			Optional().
			Nillable(),
		field.JSON("metadata", map[string]interface{}{}).
			Optional().
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}),
		field.Time("started_at").
			Optional().
			Nillable(),
		field.Time("completed_at").
			Optional().
			Nillable(),
		field.Time("failed_at").
			Optional().
			Nillable(),
	}
}

// Edges of the Task.
func (Task) Edges() []ent.Edge {
	return nil // No edges for now
}

// Indexes of the Task.
func (Task) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "task_type", "entity_type", "status").
			StorageKey("idx_tasks_tenant_env_type_status"),
		index.Fields("tenant_id", "environment_id", "created_by", "status").
			StorageKey("idx_tasks_tenant_env_user"),
		index.Fields("tenant_id", "environment_id", "task_status", "status").
			StorageKey("idx_tasks_tenant_env_task_status"),
		index.Fields("created_at").
			StorageKey("idx_tasks_unfinished_exports").
			Annotations(entsql.IndexWhere("(((task_type)::text = 'EXPORT'::text) AND ((task_status)::text = ANY ((ARRAY['PENDING'::character varying, 'PROCESSING'::character varying])::text[])) AND ((status)::text = 'published'::text))")),
	}
}
