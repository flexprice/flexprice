package workflow

import (
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// WorkflowDefinition is a saved automation that runs its current version.
type WorkflowDefinition struct {
	ID               string                `json:"id"`
	LookupKey        string                `json:"lookup_key"`
	Name             string                `json:"name"`
	CurrentVersionID string                `json:"current_version_id"`
	WorkflowUseCase  types.WorkflowUseCase `json:"-"`
	Position         int                   `json:"-"`
	IsDefault        bool                  `json:"-"`
	Enabled          bool                  `json:"-"`
	EnvironmentID    string                `json:"environment_id"`
	types.BaseModel
}

func FromEnt(e *ent.WorkflowDefinition) *WorkflowDefinition {
	if e == nil {
		return nil
	}

	return &WorkflowDefinition{
		ID:               e.ID,
		LookupKey:        e.LookupKey,
		Name:             e.Name,
		CurrentVersionID: e.CurrentVersionID,
		WorkflowUseCase:  e.WorkflowUseCase,
		Position:         e.Position,
		IsDefault:        e.IsDefault,
		Enabled:          e.Enabled,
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

func FromEntList(list []*ent.WorkflowDefinition) []*WorkflowDefinition {
	out := make([]*WorkflowDefinition, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}
	return out
}
