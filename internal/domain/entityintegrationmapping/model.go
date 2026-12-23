package entityintegrationmapping

import (
	"context"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// EntityIntegrationMapping represents an entity integration mapping in the system
type EntityIntegrationMapping struct {
	// ID is the unique identifier for the mapping
	ID string `db:"id" json:"id"`

	// EntityID is the FlexPrice entity ID (e.g., customer_id, plan_id, etc.)
	EntityID string `db:"entity_id" json:"entity_id"`

	// EntityType is the type of entity (e.g., customer, plan, invoice, subscription, etc.)
	EntityType types.IntegrationEntityType `db:"entity_type" json:"entity_type"`

	// ProviderType is the payment provider type (e.g., stripe, razorpay, etc.)
	ProviderType string `db:"provider_type" json:"provider_type"`

	// ProviderEntityID is the provider's entity ID (e.g., stripe_customer_id, etc.)
	ProviderEntityID string `db:"provider_entity_id" json:"provider_entity_id"`

	// Metadata contains provider-specific data
	Metadata map[string]interface{} `db:"metadata" json:"metadata"`

	// EnvironmentID is the environment identifier
	EnvironmentID string `db:"environment_id" json:"environment_id"`

	// ConnectionID is the connection the external ID belongs to; nil for providers without a connection
	ConnectionID *string `db:"connection_id" json:"connection_id,omitempty"`

	types.BaseModel
}

// FromEnt converts an ent EntityIntegrationMapping to a domain EntityIntegrationMapping
func FromEnt(e *ent.EntityIntegrationMapping) *EntityIntegrationMapping {
	if e == nil {
		return nil
	}
	return &EntityIntegrationMapping{
		ID:               e.ID,
		EntityID:         e.EntityID,
		EntityType:       types.IntegrationEntityType(e.EntityType),
		ProviderType:     e.ProviderType,
		ProviderEntityID: e.ProviderEntityID,
		Metadata:         e.Metadata,
		EnvironmentID:    e.EnvironmentID,
		ConnectionID:     e.ConnectionID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// FromEntList converts a list of ent EntityIntegrationMapping to domain EntityIntegrationMapping
func FromEntList(mappings []*ent.EntityIntegrationMapping) []*EntityIntegrationMapping {
	result := make([]*EntityIntegrationMapping, len(mappings))
	for i, e := range mappings {
		result[i] = FromEnt(e)
	}
	return result
}

// ValidateEntityType validates the entity type
func ValidateEntityType(entityType types.IntegrationEntityType) bool {
	return entityType.Validate() == nil
}

// ValidateProviderType validates the provider type
func ValidateProviderType(providerType types.IntegrationProviderType) bool {
	return providerType.Validate() == nil
}

// Validate validates the EntityIntegrationMapping
func Validate(m *EntityIntegrationMapping) error {
	if m.EntityID == "" {
		return ierr.NewError("entity_id is required").
			WithHint("Entity ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	if m.EntityType == "" {
		return ierr.NewError("entity_type is required").
			WithHint("Entity type cannot be empty").
			Mark(ierr.ErrValidation)
	}

	if err := m.EntityType.Validate(); err != nil {
		return err
	}

	if m.ProviderType == "" {
		return ierr.NewError("provider_type is required").
			WithHint("Provider type cannot be empty").
			Mark(ierr.ErrValidation)
	}

	if !ValidateProviderType(types.IntegrationProviderType(m.ProviderType)) {
		return ierr.NewError("invalid provider_type").
			WithHint("Provider type must be one of: stripe, razorpay, paypal, quickbooks, zoho_books, paddle, hubspot, chargebee, nomod, moyasar, whop, tabs, aws_marketplace, gcp_marketplace, azure_marketplace").
			Mark(ierr.ErrValidation)
	}

	if m.ProviderEntityID == "" {
		return ierr.NewError("provider_entity_id is required").
			WithHint("Provider entity ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	// Validate field lengths
	if len(m.EntityID) > 255 {
		return ierr.NewError("entity_id too long").
			WithHint("Entity ID must be less than 255 characters").
			Mark(ierr.ErrValidation)
	}

	// EntityType length validation is handled by the enum validation

	if len(m.ProviderType) > 50 {
		return ierr.NewError("provider_type too long").
			WithHint("Provider type must be less than 50 characters").
			Mark(ierr.ErrValidation)
	}

	if len(m.ProviderEntityID) > 255 {
		return ierr.NewError("provider_entity_id too long").
			WithHint("Provider entity ID must be less than 255 characters").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// ValidateConnection requires a connection for a connection-backed provider.
func ValidateConnection(m *EntityIntegrationMapping) error {
	if types.SecretProvider(m.ProviderType).Validate() == nil && lo.FromPtr(m.ConnectionID) == "" {
		return ierr.NewError("connection_id is required").
			WithHint("Connection ID cannot be empty for a connection-backed provider").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// EntityIntegrationMappingCloneOverrides holds overrides for CopyWith.
// Nil fields mean "keep existing value".
type EntityIntegrationMappingCloneOverrides struct {
	ID       *string
	EntityID *string
}

// CopyWith returns a shallow copy with a fresh ID/BaseModel and any overrides applied.
func (m *EntityIntegrationMapping) CopyWith(ctx context.Context, overrides *EntityIntegrationMappingCloneOverrides) *EntityIntegrationMapping {
	if m == nil {
		return nil
	}
	out := *m
	out.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING)
	out.BaseModel = types.GetDefaultBaseModel(ctx)
	out.EnvironmentID = types.GetEnvironmentID(ctx)
	if overrides == nil {
		return &out
	}
	if overrides.ID != nil {
		out.ID = *overrides.ID
	}
	if overrides.EntityID != nil {
		out.EntityID = *overrides.EntityID
	}
	return &out
}
