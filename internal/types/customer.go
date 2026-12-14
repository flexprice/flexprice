package types

import (
	"fmt"
	"strings"
	"unicode/utf8"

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
	// Search matches customers whose name, email or external id contains it, ignoring case.
	Search string `json:"search,omitempty" form:"search" validate:"omitempty,max=200" binding:"omitempty,max=200"`
	// NamePrefixes keeps customers whose name starts with any of these, ignoring case. Internal only.
	NamePrefixes []string `json:"-" form:"-"`
	// NameContains keeps customers whose name contains it, ignoring case. Internal only.
	NameContains string `json:"-" form:"-"`

	// billing_entity_id filters by the customer's billing entity
	BillingEntityID string `json:"billing_entity_id,omitempty" form:"billing_entity_id"`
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

	if utf8.RuneCountInString(f.Search) > customerSearchMaxLength {
		return ierr.NewErrorf("search is longer than %d characters", customerSearchMaxLength).
			WithHintf("Search with at most %d characters", customerSearchMaxLength).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// customerSearchMaxLength is the longest customer search, in characters.
const customerSearchMaxLength = 200

// GetLimit implements BaseFilter interface
func (f *CustomerFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *CustomerFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *CustomerFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *CustomerFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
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

// GetExpand implements BaseFilter interface
func (f *CustomerFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *CustomerFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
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
