package dto

import (
	"context"
	"encoding/json"

	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateFlowRequest saves a new flow as version 1.
type CreateFlowRequest struct {
	LookupKey  string          `json:"lookup_key" validate:"required,max=255"`
	Name       string          `json:"name" validate:"required,max=255"`
	Definition json.RawMessage `json:"definition" swaggertype:"object" validate:"required"`
}

func (r *CreateFlowRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *CreateFlowRequest) ToFlow(ctx context.Context) *domainFlow.Flow {
	return &domainFlow.Flow{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FLOW),
		LookupKey:     r.LookupKey,
		Name:          r.Name,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
}

// UpdateFlowRequest saves a new version of a flow and makes it current.
type UpdateFlowRequest struct {
	Name       string          `json:"name" validate:"required,max=255"`
	Definition json.RawMessage `json:"definition" swaggertype:"object" validate:"required"`
}

func (r *UpdateFlowRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ToFlowVersion builds a version of a flow from a validated definition.
func ToFlowVersion(ctx context.Context, flowID string, number int, definition json.RawMessage) *domainFlow.Version {
	return &domainFlow.Version{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_FLOW_VERSION),
		FlowID:        flowID,
		Version:       number,
		SchemaVersion: flowdef.SchemaVersion,
		Definition:    definition,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
}

// FlowResponse is a flow with its current version number and, outside lists, its current definition.
type FlowResponse struct {
	*domainFlow.Flow
	CurrentVersion int                 `json:"current_version"`
	Definition     *flowdef.Definition `json:"definition,omitempty" swaggertype:"object"`
}

// ListFlowsResponse is a page of flows.
type ListFlowsResponse = types.ListResponse[*FlowResponse] // @name ListFlowsResponse

// FlowVersionResponse is one saved version of a flow.
type FlowVersionResponse struct {
	*domainFlow.Version
	Definition *flowdef.Definition `json:"definition" swaggertype:"object"`
}

// FlowActionResponse is one palette entry.
type FlowActionResponse struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Category    string `json:"category"`
	Version     int    `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func ToFlowActionResponse(a *flowdef.Action) FlowActionResponse {
	return FlowActionResponse{
		Name:        a.Name,
		Kind:        string(a.Kind),
		Category:    string(a.Category),
		Version:     a.Version,
		Title:       a.Title,
		Description: a.Description,
	}
}

// ListFlowActionsResponse is the action palette.
type ListFlowActionsResponse struct {
	Items []FlowActionResponse `json:"items"`
}

// FlowActionSchemaResponse is an action with its input and output JSON Schemas.
type FlowActionSchemaResponse struct {
	FlowActionResponse
	InputSchema  json.RawMessage `json:"input_schema" swaggertype:"object"`
	OutputSchema json.RawMessage `json:"output_schema" swaggertype:"object"`
}
