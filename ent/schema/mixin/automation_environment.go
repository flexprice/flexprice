package mixin

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/mixin"
)

// AutomationEnvironmentMixin requires an environment for every central automation record.
type AutomationEnvironmentMixin struct{ mixin.Schema }

func (AutomationEnvironmentMixin) Fields() []ent.Field {
	return []ent.Field{field.String("environment_id").SchemaType(map[string]string{"postgres": "varchar(50)"}).NotEmpty().Immutable()}
}
