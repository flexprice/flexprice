package customer

import (
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Alias maps a normalized detail (payer account or name) to the customer it belongs to, with where it was learned.
// Status deleted turns it off.
type Alias struct {
	ID              string                     `json:"id"`
	CustomerID      string                     `json:"customer_id"`
	Kind            types.CustomerAliasKind    `json:"kind"`
	ValueNormalized string                     `json:"value_normalized" activity:"drop"`
	SourceType      *types.CustomerAliasSource `json:"source_type,omitempty"`
	SourceID        *string                    `json:"source_id,omitempty"`
	EnvironmentID   string                     `json:"environment_id"`

	types.BaseModel
}

func AliasFromEnt(a *ent.CustomerAlias) *Alias {
	if a == nil {
		return nil
	}
	return &Alias{
		ID:              a.ID,
		CustomerID:      a.CustomerID,
		Kind:            a.Kind,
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
