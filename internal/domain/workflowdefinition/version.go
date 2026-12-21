package workflowdefinition

import (
	"encoding/json"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Version is one immutable definition of a workflow.
type Version struct {
	ID                   string                    `json:"id"`
	WorkflowDefinitionID string                    `json:"workflow_definition_id"`
	Version              int                       `json:"version"`
	SchemaVersion        int                       `json:"schema_version"`
	TriggerType          types.WorkflowTriggerType `json:"trigger_type"`
	Definition           json.RawMessage           `json:"definition"`
	EnvironmentID        string                    `json:"environment_id"`
	types.BaseModel
}

func VersionFromEnt(e *ent.WorkflowDefinitionVersion) *Version {
	if e == nil {
		return nil
	}

	return &Version{
		ID:                   e.ID,
		WorkflowDefinitionID: e.WorkflowDefinitionID,
		Version:              e.Version,
		SchemaVersion:        e.SchemaVersion,
		TriggerType:          e.TriggerType,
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

func VersionFromEntList(list []*ent.WorkflowDefinitionVersion) []*Version {
	out := make([]*Version, 0, len(list))
	for _, e := range list {
		out = append(out, VersionFromEnt(e))
	}
	return out
}
