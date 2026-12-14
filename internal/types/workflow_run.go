package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type WorkflowRunStatus string

const (
	WorkflowRunStatusQueued    WorkflowRunStatus = "queued"
	WorkflowRunStatusRunning   WorkflowRunStatus = "running"
	WorkflowRunStatusCompleted WorkflowRunStatus = "completed"
	WorkflowRunStatusFailed    WorkflowRunStatus = "failed"
)

var WorkflowRunStatusValues = []WorkflowRunStatus{
	WorkflowRunStatusQueued,
	WorkflowRunStatusRunning,
	WorkflowRunStatusCompleted,
	WorkflowRunStatusFailed,
}

func (s WorkflowRunStatus) Validate() error {
	if !lo.Contains(WorkflowRunStatusValues, s) {
		return ierr.NewError("invalid workflow run status").
			WithHint("Workflow run status must be queued, running, completed or failed").
			WithReportableDetails(map[string]any{
				"allowed_values": WorkflowRunStatusValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (s WorkflowRunStatus) IsFinal() bool {
	return s == WorkflowRunStatusCompleted || s == WorkflowRunStatusFailed
}

// WorkflowRunConflictReason says why POST /workflow-runs returned 409.
type WorkflowRunConflictReason string

const (
	WorkflowRunConflictReasonRunInProgress        WorkflowRunConflictReason = "run_in_progress"
	WorkflowRunConflictReasonIdempotencyKeyReused WorkflowRunConflictReason = "idempotency_key_reused"
)

// WorkflowStepStatus is the outcome of one step.
type WorkflowStepStatus string

const (
	WorkflowStepStatusSucceeded WorkflowStepStatus = "succeeded"
	WorkflowStepStatusFailed    WorkflowStepStatus = "failed"
)

// WorkflowRunError is the failure recorded on a step.
type WorkflowRunError struct {
	// StepID is the failed step; empty when the run stopped outside a step.
	StepID  string `json:"step_id,omitempty"`
	Message string `json:"message"`
}

// WorkflowStepResult is the recorded outcome of one step.
type WorkflowStepResult struct {
	Status WorkflowStepStatus     `json:"status"`
	Output map[string]interface{} `json:"output,omitempty"`
	Error  *WorkflowRunError      `json:"error,omitempty"`
}

// WorkflowRunOutput maps step id to its result.
type WorkflowRunOutput map[string]WorkflowStepResult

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

// WorkflowRunFilter represents the filter options for workflow runs
type WorkflowRunFilter struct {
	*QueryFilter
	*TimeRangeFilter

	WorkflowDefinitionID string              `form:"workflow_definition_id" json:"workflow_definition_id"`
	RunStatus            []WorkflowRunStatus `form:"status" json:"status" collection_format:"csv"`
}

func NewWorkflowRunFilter() *WorkflowRunFilter {
	return &WorkflowRunFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func (f *WorkflowRunFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetLimit()
}

func (f *WorkflowRunFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetOffset()
}

func (f *WorkflowRunFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetStatus()
}

func (f *WorkflowRunFilter) GetSort() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetSort()
}

func (f *WorkflowRunFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetOrder()
}

func (f *WorkflowRunFilter) Validate() error {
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

	for _, status := range f.RunStatus {
		if err := status.Validate(); err != nil {
			return err
		}
	}

	return nil
}
