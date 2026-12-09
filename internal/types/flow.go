package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type FlowRunStatus string

const (
	FlowRunStatusQueued    FlowRunStatus = "queued"
	FlowRunStatusRunning   FlowRunStatus = "running"
	FlowRunStatusCompleted FlowRunStatus = "completed"
	FlowRunStatusFailed    FlowRunStatus = "failed"
)

var FlowRunStatusValues = []FlowRunStatus{
	FlowRunStatusQueued,
	FlowRunStatusRunning,
	FlowRunStatusCompleted,
	FlowRunStatusFailed,
}

func (s FlowRunStatus) Validate() error {
	if !lo.Contains(FlowRunStatusValues, s) {
		return ierr.NewError("invalid flow run status").
			WithHint("Flow run status must be queued, running, completed or failed").
			WithReportableDetails(map[string]any{
				"allowed_values": FlowRunStatusValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (s FlowRunStatus) IsFinal() bool {
	return s == FlowRunStatusCompleted || s == FlowRunStatusFailed
}

// FlowRunConflictReason says why POST /flow-runs returned 409.
type FlowRunConflictReason string

const (
	FlowRunConflictReasonRunInProgress        FlowRunConflictReason = "run_in_progress"
	FlowRunConflictReasonIdempotencyKeyReused FlowRunConflictReason = "idempotency_key_reused"
)

// FlowStepStatus is the outcome of one step.
type FlowStepStatus string

const (
	FlowStepStatusSucceeded FlowStepStatus = "succeeded"
	FlowStepStatusFailed    FlowStepStatus = "failed"
)

// FlowRunError is the failure recorded on a step.
type FlowRunError struct {
	StepID  string `json:"step_id,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// FlowStepResult is the recorded outcome of one step.
type FlowStepResult struct {
	Status FlowStepStatus `json:"status"`
	Output map[string]any `json:"output,omitempty"`
	Error  *FlowRunError  `json:"error,omitempty"`
}

// FlowRunOutput maps step id to its result.
type FlowRunOutput map[string]FlowStepResult

// FlowStepDecision is what a step decided, kept so a retry repeats it.
type FlowStepDecision struct {
	Decision       string `json:"decision"`
	CustomerID     string `json:"customer_id,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	PreviousPlanID string `json:"previous_plan_id,omitempty"`
}

// FlowStepStates maps step id to its decision.
type FlowStepStates map[string]FlowStepDecision

// FlowFilter represents the filter options for flows
type FlowFilter struct {
	*QueryFilter
	*TimeRangeFilter

	LookupKeys []string `form:"lookup_keys" json:"lookup_keys"`
}

func NewFlowFilter() *FlowFilter {
	return &FlowFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func (f *FlowFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetLimit()
}

func (f *FlowFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetOffset()
}

func (f *FlowFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetStatus()
}

func (f *FlowFilter) GetSort() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetSort()
}

func (f *FlowFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetOrder()
}

func (f *FlowFilter) Validate() error {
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

// FlowRunFilter represents the filter options for flow runs
type FlowRunFilter struct {
	*QueryFilter
	*TimeRangeFilter

	FlowID           string          `form:"flow_id" json:"flow_id"`
	RunStatus        []FlowRunStatus `form:"status" json:"status"`
	ConcurrencyValue string          `form:"concurrency_value" json:"concurrency_value"`
}

func NewFlowRunFilter() *FlowRunFilter {
	return &FlowRunFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

func (f *FlowRunFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetLimit()
}

func (f *FlowRunFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return 0
	}
	return f.QueryFilter.GetOffset()
}

func (f *FlowRunFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetStatus()
}

func (f *FlowRunFilter) GetSort() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetSort()
}

func (f *FlowRunFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return ""
	}
	return f.QueryFilter.GetOrder()
}

func (f *FlowRunFilter) Validate() error {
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
