package types

import "time"

// SubscriptionPhaseFilter defines filters for querying subscription phases
type SubscriptionPhaseFilter struct {
	*QueryFilter
	*TimeRangeFilter

	// Specific filters
	SubscriptionIDs []string   `json:"subscription_ids,omitempty" form:"subscription_ids"`
	PhaseIDs        []string   `json:"phase_ids,omitempty" form:"phase_ids"`
	ActiveOnly      bool       `json:"active_only,omitempty" form:"active_only"`
	ActiveAt        *time.Time `json:"active_at,omitempty" form:"active_at"`
}

// NewSubscriptionPhaseFilter creates a new subscription phase filter with default options
func NewSubscriptionPhaseFilter() *SubscriptionPhaseFilter {
	return &SubscriptionPhaseFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitSubscriptionPhaseFilter creates a new subscription phase filter without pagination
func NewNoLimitSubscriptionPhaseFilter() *SubscriptionPhaseFilter {
	return &SubscriptionPhaseFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the subscription phase filter
func (f *SubscriptionPhaseFilter) Validate() error {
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

// IsUnlimited returns whether the filter has unlimited pagination
func (f *SubscriptionPhaseFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return false
	}
	return f.QueryFilter.IsUnlimited()
}
