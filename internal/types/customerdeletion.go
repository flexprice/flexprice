package types

import (
	"slices"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

type CustomerDeletionState string

const (
	CustomerDeletionStatePendingSuppression CustomerDeletionState = "pending_suppression"
	CustomerDeletionStateSuppressed         CustomerDeletionState = "suppressed"
	CustomerDeletionStateRedacting          CustomerDeletionState = "redacting"
	CustomerDeletionStateCompleted          CustomerDeletionState = "completed"
	CustomerDeletionStateFailed             CustomerDeletionState = "failed"
	CustomerDeletionStateCancelled          CustomerDeletionState = "cancelled"
)

func (s CustomerDeletionState) String() string {
	return string(s)
}

func (s CustomerDeletionState) Validate() error {
	allowed := []CustomerDeletionState{
		CustomerDeletionStatePendingSuppression,
		CustomerDeletionStateSuppressed,
		CustomerDeletionStateRedacting,
		CustomerDeletionStateCompleted,
		CustomerDeletionStateFailed,
		CustomerDeletionStateCancelled,
	}

	if !slices.Contains(allowed, s) {
		return ierr.NewError("invalid customer deletion state").
			WithHint("Please provide a valid customer deletion state").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionRequestedVia string

const (
	CustomerDeletionRequestedViaAPI     CustomerDeletionRequestedVia = "api"
	CustomerDeletionRequestedViaWritten CustomerDeletionRequestedVia = "written"
)

func (v CustomerDeletionRequestedVia) String() string {
	return string(v)
}

func (v CustomerDeletionRequestedVia) Validate() error {
	allowed := []CustomerDeletionRequestedVia{
		CustomerDeletionRequestedViaAPI,
		CustomerDeletionRequestedViaWritten,
	}

	if !slices.Contains(allowed, v) {
		return ierr.NewError("invalid customer deletion request channel").
			WithHint("Please provide a valid customer deletion request channel").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionDisposition string

const (
	CustomerDeletionDispositionPending  CustomerDeletionDisposition = "pending"
	CustomerDeletionDispositionPurged   CustomerDeletionDisposition = "purged"
	CustomerDeletionDispositionRedacted CustomerDeletionDisposition = "redacted"
	CustomerDeletionDispositionRetained CustomerDeletionDisposition = "retained"
)

func (d CustomerDeletionDisposition) String() string {
	return string(d)
}

func (d CustomerDeletionDisposition) Validate() error {
	allowed := []CustomerDeletionDisposition{
		CustomerDeletionDispositionPending,
		CustomerDeletionDispositionPurged,
		CustomerDeletionDispositionRedacted,
		CustomerDeletionDispositionRetained,
	}

	if !slices.Contains(allowed, d) {
		return ierr.NewError("invalid customer deletion disposition").
			WithHint("Please provide a valid customer deletion disposition").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionCategoryType string

const (
	CustomerDeletionCategoryCustomerPG CustomerDeletionCategoryType = "customer_pg"
)

func (c CustomerDeletionCategoryType) String() string {
	return string(c)
}

func (c CustomerDeletionCategoryType) Validate() error {
	allowed := []CustomerDeletionCategoryType{
		CustomerDeletionCategoryCustomerPG,
	}

	if !slices.Contains(allowed, c) {
		return ierr.NewError("invalid customer deletion category").
			WithHint("Please provide a valid customer deletion category").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type CustomerDeletionFilter struct {
	*QueryFilter
	*TimeRangeFilter

	States      []CustomerDeletionState `json:"states,omitempty" form:"states" validate:"omitempty"`
	CustomerIDs []string                `json:"customer_ids,omitempty" form:"customer_ids" validate:"omitempty"`
	SubjectRef  string                  `json:"subject_ref,omitempty" form:"subject_ref" validate:"omitempty"`
}

func NewCustomerDeletionFilter() *CustomerDeletionFilter {
	return &CustomerDeletionFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func NewNoLimitCustomerDeletionFilter() *CustomerDeletionFilter {
	return &CustomerDeletionFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f CustomerDeletionFilter) Validate() error {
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

	for _, state := range f.States {
		if err := state.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (f *CustomerDeletionFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

func (f *CustomerDeletionFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

func (f *CustomerDeletionFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

func (f *CustomerDeletionFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

func (f *CustomerDeletionFilter) GetStatus() string {
	if f != nil && f.QueryFilter != nil && f.QueryFilter.Status != nil {
		if status := string(*f.QueryFilter.Status); status != "" {
			return status
		}
	}
	return string(StatusPublished)
}

func (f *CustomerDeletionFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}
