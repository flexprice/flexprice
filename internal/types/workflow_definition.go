package types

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
