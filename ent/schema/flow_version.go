package schema

import (
	"encoding/json"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
)

// FlowVersion holds the schema definition for the FlowVersion entity.
type FlowVersion struct {
	ent.Schema
}

const (
	FlowVersionFlowIDVersionConstraint = "idx_flow_versions_flow_version_unique"
)

// Mixin of the FlowVersion.
func (FlowVersion) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
	}
}

// Fields of the FlowVersion.
func (FlowVersion) Fields() []ent.Field {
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

		field.Int("version").
			Immutable(),

		field.Int("schema_version").
			Immutable(),

		field.JSON("definition", json.RawMessage{}).
			SchemaType(map[string]string{
				"postgres": "jsonb",
			}).
			Immutable(),
	}
}

// Edges of the FlowVersion.
func (FlowVersion) Edges() []ent.Edge {
	return nil
}

// Indexes of the FlowVersion.
func (FlowVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("flow_id", "version").
			Unique().
			StorageKey(FlowVersionFlowIDVersionConstraint),
	}
}
