package activity

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// contractSnapshot is the logged state of a contract, whose domain fields are private. It leaves out the name, which
// carries the customer's, and what was read from the document.
type contractSnapshot struct {
	ID             string               `json:"id"`
	CustomerID     string               `json:"customer_id,omitempty"`
	ContractStatus types.ContractStatus `json:"contract_status"`
	Currency       string               `json:"currency,omitempty"`
	ContractValue  *decimal.Decimal     `json:"contract_value,omitempty"`
	TermStart      *time.Time           `json:"term_start,omitempty"`
	TermEnd        *time.Time           `json:"term_end,omitempty"`
	EndedAt        *time.Time           `json:"ended_at,omitempty"`
	EnvironmentID  string               `json:"environment_id"`

	types.BaseModel
}

func contractSnapshotFromEnt(e *ent.Contract) *contractSnapshot {
	return &contractSnapshot{
		ID:             e.ID,
		CustomerID:     e.CustomerID,
		ContractStatus: types.ContractStatus(e.ContractStatus),
		Currency:       e.Currency,
		ContractValue:  e.ContractValue,
		TermStart:      e.TermStart,
		TermEnd:        e.TermEnd,
		EndedAt:        e.EndedAt,
		EnvironmentID:  e.EnvironmentID,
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

// isDraftContract reports a contract still being drafted: reading its document and saving its review log nothing.
func isDraftContract(row any) bool {
	c, ok := row.(*ent.Contract)
	return ok && c.ContractStatus == string(types.ContractStatusDraft)
}
