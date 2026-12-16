package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	baseMixin "github.com/flexprice/flexprice/ent/schema/mixin"
	"github.com/flexprice/flexprice/internal/types"
)

var Idx_tenant_environment_external_id_unique = "idx_tenant_environment_external_id_unique"
var Idx_customer_metadata_gin = "idx_customer_metadata_gin"

// Customer holds the schema definition for the Customer entity.
type Customer struct {
	ent.Schema
}

// Mixin of the Customer.
func (Customer) Mixin() []ent.Mixin {
	return []ent.Mixin{
		baseMixin.BaseMixin{},
		baseMixin.EnvironmentMixin{},
		baseMixin.MetadataMixin{},
	}
}

// Fields of the Customer.
func (Customer) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Unique().
			Immutable(),
		field.String("external_id").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			NotEmpty(),
		field.String("name").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			NotEmpty(),
		field.String("email").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional(),

		field.String("contact").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Optional().
			Nillable(),
		field.String("billing_currency").
			SchemaType(map[string]string{
				"postgres": "varchar(10)",
			}).
			Optional().
			Nillable(),
		// Address fields
		field.String("address_line1").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional(),
		field.String("address_line2").
			SchemaType(map[string]string{
				"postgres": "varchar(255)",
			}).
			Optional(),
		field.String("address_city").
			SchemaType(map[string]string{
				"postgres": "varchar(100)",
			}).
			Optional(),
		field.String("address_state").
			SchemaType(map[string]string{
				"postgres": "varchar(100)",
			}).
			Optional(),
		field.String("address_postal_code").
			SchemaType(map[string]string{
				"postgres": "varchar(20)",
			}).
			Optional(),
		field.String("address_country").
			SchemaType(map[string]string{
				"postgres": "varchar(2)",
			}).
			Optional(),
		field.String("timezone").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Default("UTC").
			Optional(),
		field.String("tax_treatment").
			GoType(types.TaxTreatment("")).
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Default(string(types.TaxTreatmentTaxable)).
			NotEmpty(),
		field.JSON("contact_persons", []*ContactPerson{}).
			Optional(),
		field.String("billing_entity_id").
			SchemaType(map[string]string{
				"postgres": "varchar(50)",
			}).
			Optional().
			Nillable(),
		field.JSON("settings", &types.SettingsOverride{}).
			Optional(),
		// usage_rollup_eligible marks a customer whose wallet balance can be served from the usage rollup;
		// NULL means not evaluated since the last write that can change it.
		field.Bool("usage_rollup_eligible").
			Optional().
			Nillable(),
	}
}

// ContactPerson is the stored shape of a customer's contact person.
type ContactPerson struct {
	ID          string            `json:"id,omitempty"`
	IsPrimary   bool              `json:"is_primary,omitempty"`
	Salutation  string            `json:"salutation,omitempty"`
	FirstName   string            `json:"first_name"`
	LastName    string            `json:"last_name,omitempty"`
	Email       string            `json:"email,omitempty"`
	Mobile      string            `json:"mobile,omitempty"`
	Designation string            `json:"designation,omitempty"`
	Department  string            `json:"department,omitempty"`
	EmailTypes  []types.EmailType `json:"email_types,omitempty"`
}

// Edges of the Customer.
func (Customer) Edges() []ent.Edge {
	return nil
}

// Indexes of the Customer.
func (Customer) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "environment_id", "external_id").
			Unique().
			Annotations(entsql.IndexWhere("((external_id IS NOT NULL) AND ((external_id)::text <> ''::text) AND ((status)::text = 'published'::text))")).
			StorageKey(Idx_tenant_environment_external_id_unique),
		index.Fields("tenant_id", "environment_id"),
		// Add email index for efficient email-based lookups
		index.Fields("tenant_id", "environment_id", "email").
			Annotations(entsql.IndexWhere("((email IS NOT NULL) AND ((email)::text <> ''::text) AND ((status)::text = 'published'::text))")).
			StorageKey("idx_customer_tenant_environment_email"),
		// GIN index for efficient JSONB containment queries on metadata (@> operator)
		index.Fields("metadata").
			Annotations(entsql.IndexAnnotation{Type: "GIN"}).
			StorageKey(Idx_customer_metadata_gin),
		index.Fields("tenant_id", "environment_id", "billing_entity_id").
			StorageKey("idx_customers_tenant_env_billing_entity"),
		index.Fields("tenant_id", "environment_id").
			StorageKey("idx_customers_settings_override").
			Annotations(entsql.IndexWhere("((settings IS NOT NULL) AND ((status)::text = 'published'::text))")),
		index.Fields("tenant_id", "environment_id", "id").
			StorageKey("idx_customers_usage_rollup_eligible").
			Annotations(entsql.IndexWhere("(usage_rollup_eligible = true)")),
	}
}
