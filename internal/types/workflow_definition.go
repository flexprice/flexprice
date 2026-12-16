package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// WorkflowTriggerType is how a workflow's runs start.
type WorkflowTriggerType string

const (
	// WorkflowTriggerTypeManual starts runs from POST /v1/workflows/runs.
	WorkflowTriggerTypeManual WorkflowTriggerType = "manual"
)

// WorkflowTriggerTypeValues lists the trigger types a definition may use.
var WorkflowTriggerTypeValues = []WorkflowTriggerType{WorkflowTriggerTypeManual}

func (t WorkflowTriggerType) Validate() error {
	if !lo.Contains(WorkflowTriggerTypeValues, t) {
		return ierr.NewErrorf("invalid workflow trigger type %q", t).
			WithHint("The trigger type must be manual.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowDefinitionFilter represents the filter options for workflows
type WorkflowDefinitionFilter struct {
	*QueryFilter
	*TimeRangeFilter

	LookupKeys []string `form:"lookup_keys" json:"lookup_keys"`
}

func NewWorkflowDefinitionFilter() *WorkflowDefinitionFilter {
	return &WorkflowDefinitionFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func (f *WorkflowDefinitionFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetLimit()
}

func (f *WorkflowDefinitionFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetOffset()
}

func (f *WorkflowDefinitionFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetStatus()
}

func (f *WorkflowDefinitionFilter) GetSort() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetSort()
}

func (f *WorkflowDefinitionFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetOrder()
}

func (f *WorkflowDefinitionFilter) Validate() error {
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
