package flow

import (
	"encoding/json"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Flow is a saved automation that runs its current version.
type Flow struct {
	ID               string `json:"id"`
	LookupKey        string `json:"lookup_key"`
	Name             string `json:"name"`
	CurrentVersionID string `json:"current_version_id"`
	EnvironmentID    string `json:"environment_id"`
	types.BaseModel
}

// Version is one immutable definition of a flow.
type Version struct {
	ID            string          `json:"id"`
	FlowID        string          `json:"flow_id"`
	Version       int             `json:"version"`
	SchemaVersion int             `json:"schema_version"`
	Definition    json.RawMessage `json:"definition" activity:"drop"`
	EnvironmentID string          `json:"environment_id"`
	types.BaseModel
}

// FromEnt converts an ent Flow to a domain Flow.
func FromEnt(e *ent.Flow) *Flow {
	if e == nil {
		return nil
	}

	return &Flow{
		ID:               e.ID,
		LookupKey:        e.LookupKey,
		Name:             e.Name,
		CurrentVersionID: lo.FromPtr(e.CurrentVersionID),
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

// FromEntList converts ent Flows to domain Flows.
func FromEntList(list []*ent.Flow) []*Flow {
	out := make([]*Flow, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}
	return out
}

// VersionFromEnt converts an ent FlowVersion to a domain Version.
func VersionFromEnt(e *ent.FlowVersion) *Version {
	if e == nil {
		return nil
	}

	return &Version{
		ID:            e.ID,
		FlowID:        e.FlowID,
		Version:       e.Version,
		SchemaVersion: e.SchemaVersion,
		Definition:    json.RawMessage(e.Definition),
		EnvironmentID: e.EnvironmentID,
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

// VersionFromEntList converts ent FlowVersions to domain Versions.
func VersionFromEntList(list []*ent.FlowVersion) []*Version {
	out := make([]*Version, 0, len(list))
	for _, e := range list {
		out = append(out, VersionFromEnt(e))
	}
	return out
}
