package dto

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/domain/workflowdefinition"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/flexprice/flexprice/internal/workflows"
	"github.com/flexprice/flexprice/internal/workflows/actions"
)

// CreateWorkflowDefinitionRequest saves a new workflow as version 1.
type CreateWorkflowDefinitionRequest struct {
	LookupKey  string          `json:"lookup_key" validate:"required,max=255"`
	Name       string          `json:"name" validate:"required,max=255"`
	Definition json.RawMessage `json:"definition" swaggertype:"object" validate:"required"`
}

func (r *CreateWorkflowDefinitionRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *CreateWorkflowDefinitionRequest) ToWorkflowDefinition(ctx context.Context) *workflowdefinition.WorkflowDefinition {
	return &workflowdefinition.WorkflowDefinition{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_DEFINITION),
		LookupKey:     r.LookupKey,
		Name:          r.Name,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
}

// UpdateWorkflowDefinitionRequest saves a new version of a workflow and makes it current.
type UpdateWorkflowDefinitionRequest struct {
	Name       string          `json:"name" validate:"required,max=255"`
	Definition json.RawMessage `json:"definition" swaggertype:"object" validate:"required"`
}

func (r *UpdateWorkflowDefinitionRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ToWorkflowDefinitionVersion builds a version of a workflow from a validated definition.
func ToWorkflowDefinitionVersion(ctx context.Context, workflowDefinitionID string, number int, def *workflows.Definition, definition json.RawMessage) *workflowdefinition.Version {
	return &workflowdefinition.Version{
		ID:                   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WORKFLOW_DEFINITION_VERSION),
		WorkflowDefinitionID: workflowDefinitionID,
		Version:              number,
		SchemaVersion:        workflows.SchemaVersion,
		TriggerType:          def.Trigger.Type,
		Definition:           definition,
		EnvironmentID:        types.GetEnvironmentID(ctx),
		BaseModel:            types.GetDefaultBaseModel(ctx),
	}
}

// WorkflowDefinitionResponse is a workflow with its current version number and, outside lists, its current definition.
type WorkflowDefinitionResponse struct {
	*workflowdefinition.WorkflowDefinition
	CurrentVersion int                   `json:"current_version"`
	Definition     *workflows.Definition `json:"definition,omitempty" swaggertype:"object"`
}

// ListWorkflowDefinitionsResponse is a page of workflows.
type ListWorkflowDefinitionsResponse = types.ListResponse[*WorkflowDefinitionResponse] // @name ListWorkflowDefinitionsResponse

// WorkflowDefinitionVersionResponse is one saved version of a workflow.
type WorkflowDefinitionVersionResponse struct {
	*workflowdefinition.Version
	Definition *workflows.Definition `json:"definition" swaggertype:"object"`
}

// WorkflowActionResponse is one palette entry.
type WorkflowActionResponse struct {
	Name        string                       `json:"name"`
	Kind        types.WorkflowActionKind     `json:"kind" swaggertype:"string"`
	Category    types.WorkflowActionCategory `json:"category" swaggertype:"string"`
	Version     int                          `json:"version"`
	Title       string                       `json:"title"`
	Description string                       `json:"description"`
}

func ToWorkflowActionResponse(a *actions.Action) WorkflowActionResponse {
	return WorkflowActionResponse{
		Name:        a.Name,
		Kind:        a.Kind,
		Category:    a.Category,
		Version:     a.Version,
		Title:       a.Title,
		Description: a.Description,
	}
}

// ListWorkflowActionsResponse is a page of the action palette.
type ListWorkflowActionsResponse = types.ListResponse[WorkflowActionResponse] // @name ListWorkflowActionsResponse

// WorkflowActionSchemaResponse is an action with its input and output JSON Schemas.
type WorkflowActionSchemaResponse struct {
	WorkflowActionResponse
	InputSchema  json.RawMessage `json:"input_schema" swaggertype:"object"`
	OutputSchema json.RawMessage `json:"output_schema" swaggertype:"object"`
}
