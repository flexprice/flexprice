package workflowdefinition

import (
	"encoding/json"

	"github.com/flexprice/flexprice/ent"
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
	Definition           json.RawMessage `json:"definition" activity:"drop"`
	EnvironmentID        string          `json:"environment_id"`
	types.BaseModel
}

// FromEnt converts an ent Workflow to a domain Workflow.
func FromEnt(e *ent.WorkflowDefinition) *WorkflowDefinition {
	if e == nil {
		return nil
	}

	return &WorkflowDefinition{
		ID:               e.ID,
		LookupKey:        e.LookupKey,
		Name:             e.Name,
		CurrentVersionID: e.CurrentVersionID,
		EnvironmentID:    e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// FromEntList converts ent Workflows to domain Workflows.
func FromEntList(list []*ent.WorkflowDefinition) []*WorkflowDefinition {
	out := make([]*WorkflowDefinition, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}
	return out
}

// VersionFromEnt converts an ent WorkflowDefinitionVersion to a domain Version.
func VersionFromEnt(e *ent.WorkflowDefinitionVersion) *Version {
	if e == nil {
		return nil
	}

	return &Version{
		ID:                   e.ID,
		WorkflowDefinitionID: e.WorkflowDefinitionID,
		Version:              e.Version,
		SchemaVersion:        e.SchemaVersion,
		Definition:           json.RawMessage(e.Definition),
		EnvironmentID:        e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// VersionFromEntList converts ent WorkflowDefinitionVersions to domain Versions.
func VersionFromEntList(list []*ent.WorkflowDefinitionVersion) []*Version {
	out := make([]*Version, 0, len(list))
	for _, e := range list {
		out = append(out, VersionFromEnt(e))
	}
	return out
}
