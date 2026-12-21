package workflow

import (
	"encoding/json"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowDefinitionVersion is one immutable definition of a workflow.
type WorkflowDefinitionVersion struct {
	ID                   string                    `json:"id"`
	WorkflowDefinitionID string                    `json:"workflow_definition_id"`
	Version              int                       `json:"version"`
	SchemaVersion        int                       `json:"schema_version"`
	TriggerType          types.WorkflowTriggerType `json:"trigger_type"`
	Definition           json.RawMessage           `json:"definition"`
	EnvironmentID        string                    `json:"environment_id"`
	types.BaseModel
}

func WorkflowDefinitionVersionFromEnt(e *ent.WorkflowDefinitionVersion) *WorkflowDefinitionVersion {
	if e == nil {
		return nil
	}

	return &WorkflowDefinitionVersion{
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

func WorkflowDefinitionVersionFromEntList(list []*ent.WorkflowDefinitionVersion) []*WorkflowDefinitionVersion {
	out := make([]*WorkflowDefinitionVersion, 0, len(list))
	for _, e := range list {
		out = append(out, WorkflowDefinitionVersionFromEnt(e))
	}
	return out
}
