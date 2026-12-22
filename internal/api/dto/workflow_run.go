package dto

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateWorkflowRunRequest triggers a run of a workflow's current version.
type CreateWorkflowRunRequest struct {
	WorkflowDefinitionID        string                 `json:"workflow_definition_id"`
	WorkflowDefinitionLookupKey string                 `json:"workflow_definition_lookup_key"`
	IdempotencyKey              string                 `json:"idempotency_key" validate:"required,max=255"`
	Input                       map[string]interface{} `json:"input"`
}

func (r *CreateWorkflowRunRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}

	if r.WorkflowDefinitionID != "" && r.WorkflowDefinitionLookupKey != "" {
		return ierr.NewError("both workflow_definition_id and workflow_definition_lookup_key set").
			WithHint("Send workflow_definition_id or workflow_definition_lookup_key, not both.").
			Mark(ierr.ErrValidation)
	}

	if r.WorkflowDefinitionID == "" && r.WorkflowDefinitionLookupKey == "" {
		return ierr.NewError("workflow_definition_id or workflow_definition_lookup_key missing").
			WithHint("workflow_definition_id or workflow_definition_lookup_key is required.").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// ToRun builds the queued run row for a workflow definition version.
func (r *CreateWorkflowRunRequest) ToRun(ctx context.Context, workflowDefinitionID, versionID string) *workflow.WorkflowRun {
	return &workflow.WorkflowRun{
		ID:                          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_RUN),
		WorkflowDefinitionID:        workflowDefinitionID,
		WorkflowDefinitionVersionID: versionID,
		IdempotencyKey:              r.IdempotencyKey,
		Input:                       r.Input,
		RunStatus:                   types.WorkflowRunStatusQueued,
		EnvironmentID:               types.GetEnvironmentID(ctx),
		BaseModel:                   types.GetDefaultBaseModel(ctx),
	}
}

// WorkflowRunResponse is a run with its step results and, when it failed, its error.
type WorkflowRunResponse struct {
	ID                          string                  `json:"id"`
	WorkflowDefinitionID        string                  `json:"workflow_definition_id"`
	WorkflowDefinitionLookupKey string                  `json:"workflow_definition_lookup_key"`
	WorkflowDefinitionVersionID string                  `json:"workflow_definition_version_id"`
	WorkflowDefinitionVersion   int                     `json:"workflow_definition_version"`
	IdempotencyKey              string                  `json:"idempotency_key"`
	Input                       map[string]interface{}  `json:"input"`
	Status                      types.WorkflowRunStatus `json:"status"`
	Output                      types.WorkflowRunOutput `json:"output"`
	Error                       *types.WorkflowRunError `json:"error"`
	StartedAt                   *time.Time              `json:"started_at"`
	CompletedAt                 *time.Time              `json:"completed_at"`
	CreatedAt                   time.Time               `json:"created_at"`
	// WorkflowDefinition is returned only when expanded.
	WorkflowDefinition *WorkflowRunDefinitionResponse `json:"workflow_definition,omitempty"`
}

// WorkflowRunDefinitionResponse is a run's workflow with the version the run executed.
type WorkflowRunDefinitionResponse struct {
	*workflow.WorkflowDefinition
	Version *WorkflowDefinitionVersionResponse `json:"version"`
}

func ToWorkflowRunResponse(run *workflow.WorkflowRun, workflowDefinitionLookupKey string, workflowDefinitionVersion int) *WorkflowRunResponse {
	return &WorkflowRunResponse{
		ID:                          run.ID,
		WorkflowDefinitionID:        run.WorkflowDefinitionID,
		WorkflowDefinitionLookupKey: workflowDefinitionLookupKey,
		WorkflowDefinitionVersionID: run.WorkflowDefinitionVersionID,
		WorkflowDefinitionVersion:   workflowDefinitionVersion,
		IdempotencyKey:              run.IdempotencyKey,
		Input:                       run.Input,
		Status:                      run.RunStatus,
		Output:                      run.Output,
		Error:                       run.Failure(),
		StartedAt:                   run.StartedAt,
		CompletedAt:                 run.CompletedAt,
		CreatedAt:                   run.CreatedAt,
	}
}

// ListWorkflowRunsResponse is a page of runs, newest first.
type ListWorkflowRunsResponse = types.ListResponse[*WorkflowRunResponse] // @name ListWorkflowRunsResponse
