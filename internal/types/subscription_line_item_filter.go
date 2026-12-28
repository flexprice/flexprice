package types

import (
	"slices"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// SubscriptionLineItemFilter defines filters for querying subscription line items
type SubscriptionLineItemFilter struct {
	*QueryFilter
	*TimeRangeFilter

	Filters []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort    []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`

	// Specific filters
	SubscriptionLineItemIDs []string                        `json:"subscription_line_item_ids,omitempty" form:"subscription_line_item_ids"`
	SubscriptionIDs         []string                        `json:"subscription_ids,omitempty" form:"subscription_ids"`
	CustomerIDs             []string                        `json:"customer_ids,omitempty" form:"customer_ids"`
	PriceIDs                []string                        `json:"price_ids,omitempty" form:"price_ids"`
	MeterIDs                []string                        `json:"meter_ids,omitempty" form:"meter_ids"`
	Currencies              []string                        `json:"currencies,omitempty" form:"currencies"`
	BillingPeriods          []string                        `json:"billing_periods,omitempty" form:"billing_periods"`
	EntityIDs               []string                        `json:"entity_ids,omitempty" form:"entity_ids"`
	EntityType              *SubscriptionLineItemEntityType `json:"entity_type,omitempty" form:"entity_type"`
	AddonAssociationIDs     []string                        `json:"addon_association_ids,omitempty" form:"addon_association_ids"`
	ActiveFilter            bool                            `json:"active_filter,omitempty" form:"active_filter" default:"true"`
	CurrentPeriodStart      *time.Time                      `json:"current_period_start,omitempty" form:"current_period_start"`
	PriceTypes              []PriceType                     `json:"-" form:"-"`

	// IncludeCommitted ORs lines carrying a commitment or no price type into PriceTypes.
	IncludeCommitted bool `json:"-" form:"-"`

	// IDAfter keeps line items whose ID sorts after it. With Sort "id" it pages by key.
	IDAfter string `json:"-" form:"-"`
}

// NewSubscriptionLineItemFilter creates a new subscription line item filter with default options
func NewSubscriptionLineItemFilter() *SubscriptionLineItemFilter {
	return &SubscriptionLineItemFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitSubscriptionLineItemFilter creates a new subscription line item filter without pagination
func NewNoLimitSubscriptionLineItemFilter() *SubscriptionLineItemFilter {
	return &SubscriptionLineItemFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the subscription line item filter
func (f *SubscriptionLineItemFilter) Validate() error {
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

	return nil
}

// GetLimit returns the limit value for the filter
func (f *SubscriptionLineItemFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset returns the offset value for the filter
func (f *SubscriptionLineItemFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort returns the sort value for the filter
func (f *SubscriptionLineItemFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder returns the order value for the filter
func (f *SubscriptionLineItemFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetStatus returns the status value for the filter
func (f *SubscriptionLineItemFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetExpand returns the expand value for the filter
func (f *SubscriptionLineItemFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

// IsUnlimited returns whether the filter has unlimited pagination
func (f *SubscriptionLineItemFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return false
	}
	return f.QueryFilter.IsUnlimited()
}

// IncludesProjectedLineItems reports whether the search can match a projected plan charge.
func (f *SubscriptionLineItemFilter) IncludesProjectedLineItems() bool {
	status := f.GetStatus()
	return len(f.AddonAssociationIDs) == 0 &&
		(f.EntityType == nil || *f.EntityType == SubscriptionLineItemEntityTypePlan) &&
		(status == "" || status == string(StatusPublished))
}

// FiltersSubscriptionsByPrice reports whether prices should narrow the subscription query.
func (f *SubscriptionLineItemFilter) FiltersSubscriptionsByPrice() bool {
	if len(f.SubscriptionIDs) > 0 && len(f.SubscriptionIDs) <= MaxSubscriptionsPerProjection {
		return false
	}
	if len(f.SubscriptionLineItemIDs) > 0 && len(f.SubscriptionLineItemIDs) <= MaxSubscriptionsPerProjection {
		return false
	}
	return len(f.PriceIDs) > 0 || len(f.MeterIDs) > 0
}

// MaxSubscriptionsPerProjection bounds the subscriptions whose price schedules one search can load.
const MaxSubscriptionsPerProjection = 500

// ValidateLineItemProjectionScope prevents a partial page or count when a search is too broad.
func ValidateLineItemProjectionScope(owners int) error {
	if owners <= MaxSubscriptionsPerProjection {
		return nil
	}
	return ierr.NewError("too many subscriptions for plan charge search").
		WithHint("Narrow the search or split IDs into batches of at most 500 latest subscriptions.").
		Mark(ierr.ErrValidation)
}

// SubscriptionBillingPeriods narrows the subscription query for recurring charges.
// Setup fees can belong to a subscription of any cadence.
func (f *SubscriptionLineItemFilter) SubscriptionBillingPeriods() []BillingPeriod {
	if slices.Contains(f.BillingPeriods, string(BILLING_PERIOD_ONETIME)) {
		return nil
	}
	periods := make([]BillingPeriod, len(f.BillingPeriods))
	for i, period := range f.BillingPeriods {
		periods[i] = BillingPeriod(period)
	}
	return periods
}
