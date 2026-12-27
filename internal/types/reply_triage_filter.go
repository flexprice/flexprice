package types

import "time"

// SuggestionFilter selects stored suggestions of the tenant and environment in ctx, newest first by default. Services
// build it; no request binds it.
type SuggestionFilter struct {
	*QueryFilter

	EntityType        SystemEntityType   `json:"-" form:"-"`
	EntityIDs         []string           `json:"-" form:"-"`
	SourceEmailLogIDs []string           `json:"-" form:"-"`
	SuggestionTypes   []SuggestionType   `json:"-" form:"-"`
	ReviewStatuses    []SuggestionStatus `json:"-" form:"-"`
}

// NewSuggestionFilter selects published suggestions without a limit.
func NewSuggestionFilter() *SuggestionFilter {
	return &SuggestionFilter{QueryFilter: NewNoLimitQueryFilter()}
}

func (f *SuggestionFilter) query() *QueryFilter {
	if f.QueryFilter == nil {
		return NewNoLimitQueryFilter()
	}
	return f.QueryFilter
}

// GetLimit implements BaseFilter interface
func (f *SuggestionFilter) GetLimit() int { return f.query().GetLimit() }

// GetOffset implements BaseFilter interface
func (f *SuggestionFilter) GetOffset() int { return f.query().GetOffset() }

// GetSort implements BaseFilter interface
func (f *SuggestionFilter) GetSort() string { return f.query().GetSort() }

// GetOrder implements BaseFilter interface
func (f *SuggestionFilter) GetOrder() string { return f.query().GetOrder() }

// GetStatus implements BaseFilter interface
func (f *SuggestionFilter) GetStatus() string { return f.query().GetStatus() }

// GetExpand implements BaseFilter interface
func (f *SuggestionFilter) GetExpand() Expand { return f.query().GetExpand() }

// IsUnlimited implements BaseFilter interface
func (f *SuggestionFilter) IsUnlimited() bool { return f.query().IsUnlimited() }

// Validate implements BaseFilter interface
func (f *SuggestionFilter) Validate() error { return f.query().Validate() }

// PromiseFilter selects promises to pay, newest first by default. Services build it; no request binds it.
type PromiseFilter struct {
	*QueryFilter

	InvoiceIDs []string       `json:"-" form:"-"`
	States     []PromiseState `json:"-" form:"-"`
	// GraceEndedBefore keeps promises whose grace_until is before this time.
	GraceEndedBefore *time.Time `json:"-" form:"-"`
	// AcrossTenants drops the tenant and environment scope. It is the cross-tenant exception of the root AGENTS.md:
	// only the promise grace sweep sets it, and it scopes each follow-up to the promise's own tenant and environment.
	AcrossTenants bool `json:"-" form:"-"`
}

// NewPromiseFilter selects published promises without a limit.
func NewPromiseFilter() *PromiseFilter {
	return &PromiseFilter{QueryFilter: NewNoLimitQueryFilter()}
}

func (f *PromiseFilter) query() *QueryFilter {
	if f.QueryFilter == nil {
		return NewNoLimitQueryFilter()
	}
	return f.QueryFilter
}

// GetLimit implements BaseFilter interface
func (f *PromiseFilter) GetLimit() int { return f.query().GetLimit() }

// GetOffset implements BaseFilter interface
func (f *PromiseFilter) GetOffset() int { return f.query().GetOffset() }

// GetSort implements BaseFilter interface
func (f *PromiseFilter) GetSort() string { return f.query().GetSort() }

// GetOrder implements BaseFilter interface
func (f *PromiseFilter) GetOrder() string { return f.query().GetOrder() }

// GetStatus implements BaseFilter interface
func (f *PromiseFilter) GetStatus() string { return f.query().GetStatus() }

// GetExpand implements BaseFilter interface
func (f *PromiseFilter) GetExpand() Expand { return f.query().GetExpand() }

// IsUnlimited implements BaseFilter interface
func (f *PromiseFilter) IsUnlimited() bool { return f.query().IsUnlimited() }

// Validate implements BaseFilter interface
func (f *PromiseFilter) Validate() error { return f.query().Validate() }
