package types

// MeterFilter represents the filter options for meter queries
type MeterFilter struct {
	*QueryFilter
	*TimeRangeFilter
	EventName string   `json:"event_name,omitempty"`
	MeterIDs  []string `json:"meter_ids,omitempty"`
}

// NewMeterFilter creates a new MeterFilter with default values
func NewMeterFilter() *MeterFilter {
	return &MeterFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitMeterFilter creates a new MeterFilter with no pagination limits
func NewNoLimitMeterFilter() *MeterFilter {
	return &MeterFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// MeterSortField represents the available fields for sorting meters
type MeterSortField string

const (
	MeterSortFieldCreatedAt MeterSortField = "created_at"
	MeterSortFieldName      MeterSortField = "name"
	MeterSortFieldEventName MeterSortField = "event_name"
)

// Validate validates the meter filter
func (f *MeterFilter) Validate() error {
	if f == nil {
		return nil
	}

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
