package alias

import (
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Alias maps a normalized detail (a payer name) to the entity it belongs to, with where it was learned.
// Status deleted turns it off.
type Alias struct {
	ID              string                `json:"id"`
	EntityID        string                `json:"entity_id"`
	EntityType      types.AliasEntityType `json:"entity_type"`
	ValueNormalized string                `json:"value_normalized" activity:"drop"`
	SourceType      types.AliasSource     `json:"source_type"`
	SourceID        string                `json:"source_id"`
	EnvironmentID   string                `json:"environment_id"`

	types.BaseModel
}

func FromEnt(a *ent.Alias) *Alias {
	if a == nil {
		return nil
	}
	return &Alias{
		ID:              a.ID,
		EntityID:        a.EntityID,
		EntityType:      a.EntityType,
		ValueNormalized: a.ValueNormalized,
		SourceType:      a.SourceType,
		SourceID:        a.SourceID,
		EnvironmentID:   a.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  a.TenantID,
			Status:    types.Status(a.Status),
			CreatedAt: a.CreatedAt,
			UpdatedAt: a.UpdatedAt,
			CreatedBy: a.CreatedBy,
			UpdatedBy: a.UpdatedBy,
		},
	}
}
