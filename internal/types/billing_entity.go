package types

// BillingEntityMode is an environment's billing entities state; it only moves forward.
type BillingEntityMode string

const (
	BillingEntityModeOff      BillingEntityMode = "off"
	BillingEntityModeEnabling BillingEntityMode = "enabling"
	BillingEntityModeEnabled  BillingEntityMode = "enabled"
)

// Normalize reads an empty mode as off.
func (m BillingEntityMode) Normalize() BillingEntityMode {
	if m == "" {
		return BillingEntityModeOff
	}
	return m
}

func (m BillingEntityMode) Validate() error {
	return validateEnum("billing_entity_mode", m, []BillingEntityMode{
		BillingEntityModeOff,
		BillingEntityModeEnabling,
		BillingEntityModeEnabled,
	})
}

// BillingAddress is a billing entity's postal address, in the tenant billing details shape.
type BillingAddress struct {
	Line1      string `json:"address_line1,omitempty"`
	Line2      string `json:"address_line2,omitempty"`
	City       string `json:"address_city,omitempty"`
	State      string `json:"address_state,omitempty"`
	PostalCode string `json:"address_postal_code,omitempty"`
	Country    string `json:"address_country,omitempty"`
}

// BillingDetails are the contact details a billing entity prints as biller.
type BillingDetails struct {
	Email     string         `json:"email,omitempty"`
	HelpEmail string         `json:"help_email,omitempty"`
	Phone     string         `json:"phone,omitempty"`
	Address   BillingAddress `json:"address,omitempty"`
}

// InvoiceBillingEntity is the billing entity frozen on a finalized invoice.
type InvoiceBillingEntity struct {
	BillingEntityID string         `json:"billing_entity_id"`
	Name            string         `json:"name"`
	BillingDetails  BillingDetails `json:"billing_details"`
}

// BillingEntityFilter represents the filter options for billing entities
type BillingEntityFilter struct {
	*QueryFilter

	BillingEntityIDs []string `json:"billing_entity_ids,omitempty" form:"billing_entity_ids"`
	IsDefault        *bool    `json:"is_default,omitempty" form:"is_default"`
}

// NewBillingEntityFilter creates a new billing entity filter with default options
func NewBillingEntityFilter() *BillingEntityFilter {
	return &BillingEntityFilter{QueryFilter: NewDefaultQueryFilter()}
}

// NewNoLimitBillingEntityFilter creates a new billing entity filter without pagination
func NewNoLimitBillingEntityFilter() *BillingEntityFilter {
	return &BillingEntityFilter{QueryFilter: NewNoLimitQueryFilter()}
}

func (f *BillingEntityFilter) Validate() error {
	if f.QueryFilter != nil {
		return f.QueryFilter.Validate()
	}
	return nil
}
