package types

import ierr "github.com/flexprice/flexprice/internal/errors"

// PlanFilter represents the filter options for plans
type PlanFilter struct {
	*QueryFilter
	*TimeRangeFilter
	*MetadataFilter

	// filters allows complex filtering based on multiple fields
	Filters   []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort      []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`
	PlanIDs   []string           `json:"plan_ids,omitempty" form:"plan_ids" validate:"omitempty"`
	LookupKey *string            `json:"lookup_key,omitempty" form:"lookup_key" validate:"omitempty"`
}

// NewPlanFilter creates a new plan filter with default options
func NewPlanFilter() *PlanFilter {
	return &PlanFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitPlanFilter creates a new plan filter without pagination
func NewNoLimitPlanFilter() *PlanFilter {
	return &PlanFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the filter options
func (f *PlanFilter) Validate() error {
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

	for _, planID := range f.PlanIDs {
		if planID == "" {
			return ierr.NewError("plan id can not be empty").
				WithHint("Plan info can not be empty").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// GetLimit implements BaseFilter interface
func (f *PlanFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *PlanFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetStatus implements BaseFilter interface
func (f *PlanFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetSort implements BaseFilter interface
func (f *PlanFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *PlanFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetExpand implements BaseFilter interface
func (f *PlanFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *PlanFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// PlanVersionAudience is who a plan version's price changes apply to when it is published.
type PlanVersionAudience string

const (
	// PlanVersionAudienceNewContracts leaves existing subscriptions on their line items.
	PlanVersionAudienceNewContracts PlanVersionAudience = "new_contracts"
	// PlanVersionAudienceEveryone applies the version's price changes to existing subscriptions too.
	PlanVersionAudienceEveryone PlanVersionAudience = "everyone"
)

func (a PlanVersionAudience) Validate() error {
	switch a {
	case PlanVersionAudienceNewContracts, PlanVersionAudienceEveryone:
		return nil
	default:
		return ierr.NewError("invalid plan version audience").
			WithHint("Audience must be new_contracts or everyone").
			WithReportableDetails(map[string]any{"audience": a}).
			Mark(ierr.ErrValidation)
	}
}

// PlanVersionFilter filters a plan's versions.
type PlanVersionFilter struct {
	*QueryFilter
	*TimeRangeFilter

	// PlanIDs is set from the request path, not from the query.
	PlanIDs   []string              `json:"plan_ids,omitempty" form:"-"`
	Versions  []int                 `json:"versions,omitempty" form:"versions"`
	Audiences []PlanVersionAudience `json:"audiences,omitempty" form:"audiences"`
}

// NewPlanVersionFilter returns a plan version filter with the default pagination.
func NewPlanVersionFilter() *PlanVersionFilter {
	return &PlanVersionFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitPlanVersionFilter returns a plan version filter without pagination.
func NewNoLimitPlanVersionFilter() *PlanVersionFilter {
	return &PlanVersionFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f *PlanVersionFilter) Validate() error {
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

	for _, audience := range f.Audiences {
		if err := audience.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (f *PlanVersionFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

func (f *PlanVersionFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

func (f *PlanVersionFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

func (f *PlanVersionFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

func (f *PlanVersionFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

func (f *PlanVersionFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *PlanVersionFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return false
	}
	return f.QueryFilter.IsUnlimited()
}
