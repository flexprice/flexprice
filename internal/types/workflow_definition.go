package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// WorkflowUseCase separates kinds of workflow definitions that share the workflow tables.
type WorkflowUseCase string

const (
	// WorkflowUseCaseAutomation is a general workflow run from /v1/workflows.
	WorkflowUseCaseAutomation WorkflowUseCase = "automation"
	// WorkflowUseCaseDunningPlaybook is a Dunning Playbook run from /v1/playbooks, one run per overdue invoice.
	WorkflowUseCaseDunningPlaybook WorkflowUseCase = "dunning_playbook"
)

var WorkflowUseCaseValues = []WorkflowUseCase{WorkflowUseCaseAutomation, WorkflowUseCaseDunningPlaybook}

func (u WorkflowUseCase) Validate() error {
	if !lo.Contains(WorkflowUseCaseValues, u) {
		return ierr.NewErrorf("invalid workflow use case %q", u).
			WithHint("The workflow use case must be automation or dunning_playbook.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowTriggerType is how a workflow's runs start.
type WorkflowTriggerType string

const (
	// WorkflowTriggerTypeManual starts runs from POST /v1/workflows/runs.
	WorkflowTriggerTypeManual WorkflowTriggerType = "manual"
	// WorkflowTriggerTypeInvoiceOverdue starts a Dunning Playbook run when an invoice goes overdue.
	WorkflowTriggerTypeInvoiceOverdue WorkflowTriggerType = "invoice_overdue"
)

// WorkflowTriggerTypeValues lists every stored trigger type; general workflows may use only manual.
var WorkflowTriggerTypeValues = []WorkflowTriggerType{WorkflowTriggerTypeManual, WorkflowTriggerTypeInvoiceOverdue}

func (t WorkflowTriggerType) Validate() error {
	if !lo.Contains(WorkflowTriggerTypeValues, t) {
		return ierr.NewErrorf("invalid workflow trigger type %q", t).
			WithHint("The trigger type must be manual or invoice_overdue.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowInputType is the type of a workflow run input.
type WorkflowInputType string

const (
	WorkflowInputTypeString    WorkflowInputType = "string"
	WorkflowInputTypeNumber    WorkflowInputType = "number"
	WorkflowInputTypeBoolean   WorkflowInputType = "boolean"
	WorkflowInputTypeTimestamp WorkflowInputType = "timestamp"
)

// WorkflowInputTypeValues lists the run input types.
var WorkflowInputTypeValues = []WorkflowInputType{
	WorkflowInputTypeString,
	WorkflowInputTypeNumber,
	WorkflowInputTypeBoolean,
	WorkflowInputTypeTimestamp,
}

func (t WorkflowInputType) Validate() error {
	if !lo.Contains(WorkflowInputTypeValues, t) {
		return ierr.NewErrorf("invalid workflow input type %q", t).
			WithHint("The input type must be string, number, boolean or timestamp.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

type WorkflowStepKind string

const WorkflowStepKindAction WorkflowStepKind = "action"

var WorkflowStepKindValues = []WorkflowStepKind{WorkflowStepKindAction}

func (k WorkflowStepKind) Validate() error {
	if !lo.Contains(WorkflowStepKindValues, k) {
		return ierr.NewErrorf("invalid workflow step kind %q", k).
			WithHint("The step kind must be action.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowValueType says where a workflow step input's value comes from.
type WorkflowValueType string

const (
	// WorkflowValueTypeFixed is a value used as written.
	WorkflowValueTypeFixed WorkflowValueType = "fixed"
	// WorkflowValueTypeRef is a reference, read when the step runs.
	WorkflowValueTypeRef WorkflowValueType = "ref"
)

var WorkflowValueTypeValues = []WorkflowValueType{WorkflowValueTypeFixed, WorkflowValueTypeRef}

func (t WorkflowValueType) Validate() error {
	if !lo.Contains(WorkflowValueTypeValues, t) {
		return ierr.NewErrorf("invalid workflow value type %q", t).
			WithHint("The value type must be fixed or ref.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowActionKind is the kind of a workflow action catalog entry.
type WorkflowActionKind string

const WorkflowActionKindAction WorkflowActionKind = "action"

var WorkflowActionKindValues = []WorkflowActionKind{WorkflowActionKindAction}

func (k WorkflowActionKind) Validate() error {
	if !lo.Contains(WorkflowActionKindValues, k) {
		return ierr.NewErrorf("invalid workflow action kind %q", k).
			WithHint("The action kind must be action.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowActionCategory groups workflow actions in the dashboard palette.
type WorkflowActionCategory string

const (
	WorkflowActionCategoryCustomer     WorkflowActionCategory = "customer"
	WorkflowActionCategorySubscription WorkflowActionCategory = "subscription"
	// WorkflowActionCategoryDunning holds Dunning Playbook steps; only Playbooks can use them.
	WorkflowActionCategoryDunning WorkflowActionCategory = "dunning"
)

var WorkflowActionCategoryValues = []WorkflowActionCategory{
	WorkflowActionCategoryCustomer,
	WorkflowActionCategorySubscription,
	WorkflowActionCategoryDunning,
}

func (c WorkflowActionCategory) Validate() error {
	if !lo.Contains(WorkflowActionCategoryValues, c) {
		return ierr.NewErrorf("invalid workflow action category %q", c).
			WithHint("The action category must be customer, subscription or dunning.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WorkflowDefinitionFilter represents the filter options for workflows
type WorkflowDefinitionFilter struct {
	*QueryFilter
	*TimeRangeFilter

	LookupKeys []string `form:"lookup_keys" json:"lookup_keys"`

	// WorkflowUseCase is set by the service that owns the use case, never by the request.
	WorkflowUseCase WorkflowUseCase `form:"-" json:"-"`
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

func (f *WorkflowDefinitionFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// WorkflowActionFilter represents the filter options for workflow actions
type WorkflowActionFilter struct {
	*QueryFilter

	Names      []string                 `form:"names" json:"names"`
	Categories []WorkflowActionCategory `form:"categories" json:"categories"`
}

func NewWorkflowActionFilter() *WorkflowActionFilter {
	return &WorkflowActionFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func (f *WorkflowActionFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

func (f *WorkflowActionFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetOffset()
}

func (f *WorkflowActionFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	for _, category := range f.Categories {
		if err := category.Validate(); err != nil {
			return err
		}
	}

	return nil
}
