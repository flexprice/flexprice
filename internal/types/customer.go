package types

import (
	"fmt"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// CustomerFilter represents filters for customer queries
type CustomerFilter struct {
	*QueryFilter
	*TimeRangeFilter
	*MetadataFilter

	Filters     []*FilterCondition `json:"filters" form:"filters" validate:"omitempty"`
	Sort        []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`
	CustomerIDs []string           `json:"customer_ids,omitempty" form:"customer_ids" validate:"omitempty"`
	ExternalIDs []string           `json:"external_ids,omitempty" form:"external_ids" validate:"omitempty"`
	ExternalID  string             `json:"external_id,omitempty" form:"external_id" validate:"omitempty"`
	Email       string             `json:"email,omitempty" form:"email" validate:"omitempty,email"`

	// billing_entity_id filters by the customer's billing entity
	BillingEntityID string `json:"billing_entity_id,omitempty" form:"billing_entity_id"`

	// UsageRollupEligible keeps customers whose evaluated usage rollup flag has this value; unevaluated ones never match.
	UsageRollupEligible *bool `json:"-" form:"-"`

	// NameContainsAny keeps customers whose name, less its periods, contains any of these words, ignoring case: a word
	// of a normalized name ("acme" of "A.C.M.E.") always matches.
	NameContainsAny []string `json:"-" form:"-"`
}

// NewCustomerFilter creates a new CustomerFilter with default values
func NewCustomerFilter() *CustomerFilter {
	return &CustomerFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitCustomerFilter creates a new CustomerFilter with no pagination limits
func NewNoLimitCustomerFilter() *CustomerFilter {
	return &CustomerFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the customer filter
func (f CustomerFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return err
		}
	}

	if f.MetadataFilter != nil {
		if err := f.MetadataFilter.Validate(); err != nil {
			return err
		}
	}

	if f.Email != "" && !IsValidEmail(f.Email) {
		return ierr.NewError("invalid email").
			WithHint("Please provide a valid email").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// GetStatus implements BaseFilter interface.
// An unset query status defaults to published so internal lists hide archived customers.
// Search requests send a filters array (possibly empty); return empty then so
// ApplyStatusFilter includes published+archived and DSL can narrow further.
func (f *CustomerFilter) GetStatus() string {
	if f == nil {
		return string(StatusPublished)
	}
	if f.QueryFilter != nil && f.QueryFilter.Status != nil {
		if status := string(*f.QueryFilter.Status); status != "" {
			return status
		}
	}
	if f.Filters != nil {
		return ""
	}
	return string(StatusPublished)
}

// Common validation rules for IDs
func validateID(id string, idType string) error {

	// Sample Constraints for customer id and external customer id
	// 1. Cannot contain invalid characters % and space

	invalidChars := []string{"%", " "}
	for _, char := range invalidChars {
		if strings.Contains(id, char) {
			return ierr.NewError(fmt.Sprintf("invalid %s", idType)).
				WithHint(fmt.Sprintf("Please provide a valid %s - cannot contain: %s", idType, char)).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// ValidateCustomerID validates the customer id
func ValidateCustomerID(id string) error {

	if strings.HasPrefix(id, "_") || strings.HasSuffix(id, "_") {
		return ierr.NewError("invalid customer id").
			WithHint("Please provide a valid customer id").
			Mark(ierr.ErrValidation)
	}

	return validateID(id, "customer id")
}

// ValidateExternalCustomerID validates the external customer id
func ValidateExternalCustomerID(id string) error {
	return validateID(id, "external customer id")
}

// EmailType names a kind of email a customer's contact person can be responsible for.
type EmailType string

const (
	EmailTypeInvoice                EmailType = "invoice"
	EmailTypeInvoicePaymentReminder EmailType = "invoice_payment_reminder"
)

func (t EmailType) Validate() error {
	return validateEnum("email_types", t, []EmailType{EmailTypeInvoice, EmailTypeInvoicePaymentReminder})
}
