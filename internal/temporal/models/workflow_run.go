package models

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

// WorkflowRun represents a running workflow
type WorkflowRun interface {
	// GetID returns the workflow ID
	GetID() string
	// GetRunID returns the workflow run ID
	GetRunID() string
	// Get blocks until the workflow completes and returns the result
	Get(ctx context.Context, valuePtr interface{}) error
}

// workflowRun wraps the SDK workflow run
type workflowRun struct {
	run client.WorkflowRun
}

// NewWorkflowRun creates a new workflow run wrapper
func NewWorkflowRun(run client.WorkflowRun) WorkflowRun {
	return &workflowRun{
		run: run,
	}
}

// GetID returns the workflow ID
func (w *workflowRun) GetID() string {
	return w.run.GetID()
}

// GetRunID returns the workflow run ID
func (w *workflowRun) GetRunID() string {
	return w.run.GetRunID()
}

// Get blocks until the workflow completes and returns the result
func (w *workflowRun) Get(ctx context.Context, valuePtr interface{}) error {
	return w.run.Get(ctx, valuePtr)
}

// WorkflowExecutionState is an execution's run ID and status.
type WorkflowExecutionState struct {
	RunID  string
	Status types.WorkflowExecutionStatus
}

// StartWorkflowOptions represents options for starting a workflow
type StartWorkflowOptions struct {
	// ID is the workflow ID
	ID string
	// TaskQueue is the task queue name
	TaskQueue string
	// WorkflowExecutionTimeout is the timeout for the entire workflow execution
	WorkflowExecutionTimeout time.Duration
	// WorkflowRunTimeout is the timeout for a single workflow run
	WorkflowRunTimeout time.Duration
	// WorkflowTaskTimeout is the timeout for workflow task processing
	WorkflowTaskTimeout time.Duration

	// StartDelay is the delay before starting the workflow
	StartDelay time.Duration

	// WorkflowIDReusePolicy controls reuse of completed workflow IDs.
	WorkflowIDReusePolicy enumspb.WorkflowIdReusePolicy

	// WorkflowExecutionErrorWhenAlreadyStarted returns WorkflowExecutionAlreadyStarted when a run
	// with this ID is still open. Without it the SDK silently hands back the running workflow.
	WorkflowExecutionErrorWhenAlreadyStarted bool

	// Memo is stored with the execution and returned by describe.
	Memo map[string]interface{}
}

// ToSDKOptions converts StartWorkflowOptions to Temporal SDK client.StartWorkflowOptions
func (o *StartWorkflowOptions) ToSDKOptions() client.StartWorkflowOptions {
	options := client.StartWorkflowOptions{
		ID:                       o.ID,
		TaskQueue:                o.TaskQueue,
		WorkflowExecutionTimeout: o.WorkflowExecutionTimeout,
		WorkflowRunTimeout:       o.WorkflowRunTimeout,
		WorkflowTaskTimeout:      o.WorkflowTaskTimeout,
		WorkflowIDReusePolicy:    o.WorkflowIDReusePolicy,

		WorkflowExecutionErrorWhenAlreadyStarted: o.WorkflowExecutionErrorWhenAlreadyStarted,
		Memo:                                     o.Memo,
	}

	if o.StartDelay.Seconds() > 0 {
		options.StartDelay = o.StartDelay
	}

	return options
}

// TemporalWorkflowResult represents the result of starting a Temporal workflow
type TemporalWorkflowResult struct {
	Message    string `json:"message"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
}
