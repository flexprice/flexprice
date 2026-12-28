package dto

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
)

// IntegrationEntityMapping represents a provider integration mapping
// @Description Integration entity mapping for external provider systems
type IntegrationEntityMapping struct {
	// provider is the integration provider name (e.g., "stripe", "razorpay")
	Provider string `json:"provider" validate:"required,oneof=stripe razorpay paypal"`

	// id is the external entity ID from the provider
	ID string `json:"id" validate:"required"`
}

// CreateCustomerRequest represents the request to create a new customer
// @Description Request object for creating a new customer in the system
type CreateCustomerRequest struct {
	// external_id is the unique identifier from your system to reference this customer (required)
	ExternalID string `json:"external_id" validate:"required"`

	// name is the full name or company name of the customer
	Name string `json:"name" validate:"required,max=255"`

	// email is the customer's email address and must be a valid email format if provided
	Email string `json:"email" validate:"omitempty,email"`

	// contact is an optional contact number for the customer (e.g. phone)
	Contact *string `json:"contact,omitempty" validate:"omitempty,max=20"`

	// billing_currency is the fiat currency invoices are issued in; empty means the charge currency is used as-is
	BillingCurrency *string `json:"billing_currency,omitempty" validate:"omitempty,max=10"`

	// address_line1 is the primary address line with maximum 255 characters
	AddressLine1 string `json:"address_line1" validate:"omitempty,max=255"`

	// address_line2 is the secondary address line with maximum 255 characters
	AddressLine2 string `json:"address_line2" validate:"omitempty,max=255"`

	// address_city is the city name with maximum 100 characters
	AddressCity string `json:"address_city" validate:"omitempty,max=100"`

	// address_state is the state, province, or region name with maximum 100 characters
	AddressState string `json:"address_state" validate:"omitempty,max=100"`

	// address_postal_code is the ZIP code or postal code with maximum 20 characters
	AddressPostalCode string `json:"address_postal_code" validate:"omitempty,max=20"`

	// address_country is the two-letter ISO 3166-1 alpha-2 country code
	AddressCountry string `json:"address_country" validate:"omitempty,len=2,iso3166_1_alpha2"`

	// timezone is the customer's IANA timezone name (e.g. "Asia/Kolkata", "America/New_York")
	// Defaults to "UTC" if not provided
	Timezone string `json:"timezone" validate:"omitempty,timezone"`

	// tax_treatment is the customer's tax treatment. Defaults to "taxable" if not provided.
	TaxTreatment types.TaxTreatment `json:"tax_treatment,omitempty"`

	// contact_persons are people at the customer; at most one may be primary
	ContactPersons []*customer.ContactPerson `json:"contact_persons,omitempty" validate:"omitempty,max=5,dive"`

	// settings overrides the environment settings for this customer's subscriptions
	Settings *types.SettingsOverride `json:"settings,omitempty"`

	// metadata contains additional key-value pairs for storing extra information
	Metadata map[string]string `json:"metadata,omitempty"`

	// skip_onboarding_workflow when true, prevents the customer onboarding workflow from being triggered
	// This is used internally when a customer is created via a workflow to prevent infinite loops
	// Default: false
	SkipOnboardingWorkflow bool `json:"skip_onboarding_workflow,omitempty"`

	// onboarding_workflow_name is given if a custom onboarding workflow is to be triggered for this customer
	OnboardingWorkflowName string `json:"onboarding_workflow_name,omitempty"`

	// tax_rate_overrides contains tax rate configurations to be linked to this customer
	TaxRateOverrides []*TaxRateOverride `json:"tax_rate_overrides,omitempty"`

	// integration_entity_mapping contains provider integration mappings for this customer
	IntegrationEntityMapping []*CreateEntityIntegrationMappingRequest `json:"integration_entity_mapping,omitempty"`

	// billing_entity_id is the billing entity that bills this customer; defaults to the environment's
	// default entity. Accepted only once billing entities are enabled, and never changes afterwards.
	BillingEntityID *string `json:"billing_entity_id,omitempty"`
}

// UpdateCustomerRequest represents the request to update an existing customer
// @Description Request object for updating an existing customer. All fields are optional - only provided fields will be updated
type UpdateCustomerRequest struct {
	// external_id is the updated external identifier for the customer
	ExternalID *string `json:"external_id"`

	// name is the updated name or company name for the customer
	Name *string `json:"name"`

	// email is the updated email address and must be a valid email format if provided
	Email *string `json:"email" validate:"omitempty,email"`

	// contact is the updated contact number for the customer (e.g. phone)
	Contact *string `json:"contact" validate:"omitempty,max=20"`

	// billing_currency updates the invoicing currency; send "" to clear it back to the charge currency
	BillingCurrency *string `json:"billing_currency" validate:"omitempty,max=10"`

	// address_line1 is the updated primary address line with maximum 255 characters
	AddressLine1 *string `json:"address_line1" validate:"omitempty,max=255"`

	// address_line2 is the updated secondary address line with maximum 255 characters
	AddressLine2 *string `json:"address_line2" validate:"omitempty,max=255"`

	// address_city is the updated city name with maximum 100 characters
	AddressCity *string `json:"address_city" validate:"omitempty,max=100"`

	// address_state is the updated state, province, or region name with maximum 100 characters
	AddressState *string `json:"address_state" validate:"omitempty,max=100"`

	// address_postal_code is the updated postal code with maximum 20 characters
	AddressPostalCode *string `json:"address_postal_code" validate:"omitempty,max=20"`

	// address_country is the updated two-letter ISO 3166-1 alpha-2 country code
	AddressCountry *string `json:"address_country" validate:"omitempty,len=2,iso3166_1_alpha2"`

	// timezone is the updated IANA timezone name for the customer (e.g. "Asia/Kolkata", "America/New_York")
	Timezone *string `json:"timezone" validate:"omitempty,timezone"`

	// tax_treatment is the updated tax treatment for the customer
	TaxTreatment *types.TaxTreatment `json:"tax_treatment,omitempty"`

	// contact_persons replaces the customer's contact persons when provided; at most one may be primary
	ContactPersons []*customer.ContactPerson `json:"contact_persons,omitempty" validate:"omitempty,max=5,dive"`

	// settings merges into the customer's setting overrides when provided; send {} to inherit the environment settings
	Settings *types.SettingsOverride `json:"settings,omitempty"`

	// metadata contains updated key-value pairs that will replace existing metadata
	Metadata map[string]string `json:"metadata,omitempty"`

	// integration_entity_mapping contains provider integration mappings for this customer
	IntegrationEntityMapping []*CreateEntityIntegrationMappingRequest `json:"integration_entity_mapping,omitempty"`

	// billing_entity_id cannot be changed here; sending it is rejected. Use POST /customers/{id}/billing-entity
	BillingEntityID *string `json:"billing_entity_id,omitempty"`
}

// ChangeCustomerBillingEntityRequest moves a customer to another billing entity
type ChangeCustomerBillingEntityRequest struct {
	// billing_entity_id is the billing entity that bills the customer from now on
	BillingEntityID string `json:"billing_entity_id" binding:"required" validate:"required"`

	// reassign_tax_rates replaces the customer's tax rates with the new entity's auto-apply default rates; existing rates are kept when false
	ReassignTaxRates bool `json:"reassign_tax_rates,omitempty"`
}

func (r *ChangeCustomerBillingEntityRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ChangeCustomerBillingEntityResponse describes a billing entity move
type ChangeCustomerBillingEntityResponse struct {
	Customer *CustomerResponse `json:"customer"`

	// changed is false when the customer already belongs to the target entity
	Changed bool `json:"changed"`

	FromBillingEntityID string `json:"from_billing_entity_id,omitempty"`
	ToBillingEntityID   string `json:"to_billing_entity_id"`

	// child_customer_ids are the customers billed through this one (grouped or invoicing children) that move with it
	ChildCustomerIDs []string `json:"child_customer_ids"`

	// moved_draft_invoice_count counts the drafts, across the customer and its children, that move to the target entity
	MovedDraftInvoiceCount int `json:"moved_draft_invoice_count"`

	Warnings []string `json:"warnings"`
}

// CustomerResponse represents the response for customer operations
// @Description Customer response object containing all customer information
type CustomerResponse struct {
	*customer.Customer
	Integrations []*EntityIntegrationMappingResponse `json:"integrations,omitempty"`
}

func EmptyCustomerResponse() *CustomerResponse {
	return &CustomerResponse{
		Customer:     &customer.Customer{},
		Integrations: []*EntityIntegrationMappingResponse{},
	}
}

// ListCustomersResponse represents the response for listing customers
// @Description Response object for listing customers with pagination
type ListCustomersResponse = types.ListResponse[*CustomerResponse] // @name ListCustomersResponse

// FindCustomerInBillingEntity returns the first listed customer the entity bills, or nil; an empty entity matches any customer.
func FindCustomerInBillingEntity(list *ListCustomersResponse, entityID string) *CustomerResponse {
	if list == nil {
		return nil
	}
	match, _ := lo.Find(list.Items, func(c *CustomerResponse) bool { return c.InBillingEntity(entityID) })
	return match
}

func (r *CreateCustomerRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if err := rejectBillingEntityOnlySettings(r.Settings); err != nil {
		return err
	}
	if err := rejectSkipInvoicing(r.Settings); err != nil {
		return err
	}

	// Validate timezone is a valid IANA timezone name
	if r.Timezone != "" && r.Timezone != types.DefaultTimezone {
		if _, err := time.LoadLocation(r.Timezone); err != nil {
			return ierr.NewError("invalid timezone").
				WithHint("Timezone must be a valid IANA timezone name (e.g. \"Asia/Kolkata\", \"America/New_York\")").
				Mark(ierr.ErrValidation)
		}
	}

	// Validate tax rate overrides if provided
	if len(r.TaxRateOverrides) > 0 {
		for i, taxRate := range r.TaxRateOverrides {
			if err := taxRate.Validate(); err != nil {
				return ierr.WithError(err).
					WithHint("Invalid tax rate configuration at index " + strconv.Itoa(i)).
					Mark(ierr.ErrValidation)
			}
		}
	}

	// Validate integration entity mappings if provided
	if len(r.IntegrationEntityMapping) > 0 {
		for i, mapping := range r.IntegrationEntityMapping {
			if err := validator.ValidateRequest(mapping); err != nil {
				return ierr.WithError(err).
					WithHint("Invalid integration entity mapping at index " + strconv.Itoa(i)).
					Mark(ierr.ErrValidation)
			}
		}
	}

	if err := types.ValidateTaxMetadata(r.Metadata); err != nil {
		return err
	}

	if r.TaxTreatment != "" {
		if err := r.TaxTreatment.Validate(); err != nil {
			return err
		}
	}

	return customer.ValidatePersons(r.ContactPersons)
}

// NormalizeBillingCurrency lowercases a billing currency, returning nil for a nil or empty value
// so an unset or cleared currency stores as NULL.
func NormalizeBillingCurrency(code *string) *string {
	if code == nil {
		return nil
	}
	trimmed := strings.ToLower(strings.TrimSpace(*code))
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func rejectSkipInvoicing(s *types.SettingsOverride) error {
	if s == nil || s.SubscriptionConfig == nil || s.SubscriptionConfig.SkipInvoicing == nil {
		return nil
	}
	return ierr.NewError("skip_invoicing can only be set on a subscription").
		WithHint("Set skip_invoicing when creating the subscription, not on the customer").
		Mark(ierr.ErrValidation)
}

// rejectBillingEntityOnlySettings refuses overrides that only a billing entity may hold.
func rejectBillingEntityOnlySettings(s *types.SettingsOverride) error {
	if s == nil || s.BrandingConfig == nil {
		return nil
	}
	return ierr.NewError("branding_config can only be set on a billing entity").
		WithHint("branding_config can only be set on a billing entity, through its branding endpoints").
		Mark(ierr.ErrValidation)
}

// NormalizeSettingsOverride returns nil when no override is set, so cleared overrides store as NULL.
func NormalizeSettingsOverride(s *types.SettingsOverride) *types.SettingsOverride {
	if s == nil || s.SubscriptionConfig == nil || lo.IsEmpty(*s.SubscriptionConfig) {
		return nil
	}
	return s
}

func MergeSettingsOverride(existing, update *types.SettingsOverride) *types.SettingsOverride {
	update = NormalizeSettingsOverride(update)
	existing = NormalizeSettingsOverride(existing)
	if existing == nil {
		return update
	}
	if update == nil {
		// Clearing the overrides keeps skip_invoicing, which is fixed when the subscription is created.
		return NormalizeSettingsOverride(&types.SettingsOverride{
			SubscriptionConfig: &types.SubscriptionConfigOverride{SkipInvoicing: existing.SubscriptionConfig.SkipInvoicing},
		})
	}
	merged := *existing.SubscriptionConfig
	if update.SubscriptionConfig.GracePeriodDays != nil {
		merged.GracePeriodDays = update.SubscriptionConfig.GracePeriodDays
	}
	if update.SubscriptionConfig.AutoCancellationEnabled != nil {
		merged.AutoCancellationEnabled = update.SubscriptionConfig.AutoCancellationEnabled
	}
	return &types.SettingsOverride{SubscriptionConfig: &merged}
}

func (r *CreateCustomerRequest) ToCustomer(ctx context.Context) *customer.Customer {
	tz := r.Timezone
	if tz == "" {
		tz = types.DefaultTimezone
	}
	taxTreatment := r.TaxTreatment
	if taxTreatment == "" {
		taxTreatment = types.TaxTreatmentTaxable
	}
	return &customer.Customer{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID:        r.ExternalID,
		Name:              r.Name,
		Email:             r.Email,
		Contact:           r.Contact,
		BillingCurrency:   NormalizeBillingCurrency(r.BillingCurrency),
		ContactPersons:    r.ContactPersons,
		Settings:          NormalizeSettingsOverride(r.Settings),
		AddressLine1:      r.AddressLine1,
		AddressLine2:      r.AddressLine2,
		AddressCity:       r.AddressCity,
		AddressState:      r.AddressState,
		AddressPostalCode: r.AddressPostalCode,
		AddressCountry:    r.AddressCountry,
		Timezone:          tz,
		TaxTreatment:      taxTreatment,
		Metadata:          r.Metadata,
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
}

func (r *UpdateCustomerRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if err := rejectBillingEntityOnlySettings(r.Settings); err != nil {
		return err
	}
	if err := rejectSkipInvoicing(r.Settings); err != nil {
		return err
	}

	if r.BillingEntityID != nil {
		return ierr.NewError("billing_entity_id cannot be changed").
			WithHint("A customer's billing entity is set at creation and cannot be changed").
			Mark(ierr.ErrValidation)
	}

	// Validate timezone is a valid IANA timezone name
	if r.Timezone != nil && *r.Timezone != "" && *r.Timezone != types.DefaultTimezone {
		if _, err := time.LoadLocation(*r.Timezone); err != nil {
			return ierr.NewError("invalid timezone").
				WithHint("Timezone must be a valid IANA timezone name (e.g. \"Asia/Kolkata\", \"America/New_York\")").
				Mark(ierr.ErrValidation)
		}
	}

	if err := types.ValidateTaxMetadata(r.Metadata); err != nil {
		return err
	}

	if r.TaxTreatment != nil {
		if err := r.TaxTreatment.Validate(); err != nil {
			return err
		}
	}

	return customer.ValidatePersons(r.ContactPersons)
}

// PortalSessionResponse is the response containing the portal URL
type PortalSessionResponse struct {
	URL       string    `json:"url"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}
