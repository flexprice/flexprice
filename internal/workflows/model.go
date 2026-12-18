package workflows

import (
	"encoding/json"

	"github.com/flexprice/flexprice/internal/types"
)

// Workflow is a saved automation that runs its current version.
type WorkflowDefinition struct {
	ID               string `json:"id"`
	LookupKey        string `json:"lookup_key"`
	Name             string `json:"name"`
	CurrentVersionID string `json:"current_version_id"`
	EnvironmentID    string `json:"environment_id"`
	types.BaseModel
}

// Version is one immutable definition of a workflow.
type Version struct {
	ID                   string          `json:"id"`
	WorkflowDefinitionID string          `json:"workflow_definition_id"`
	Version              int             `json:"version"`
	SchemaVersion        int             `json:"schema_version"`
	Definition           json.RawMessage `json:"definition"`
	EnvironmentID        string          `json:"environment_id"`
	types.BaseModel
}
