package customerdeletion

import (
	"slices"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// Open states hold the one-request-per-customer slot
var openStates = []types.CustomerDeletionState{
	types.CustomerDeletionStatePendingSuppression,
	types.CustomerDeletionStateSuppressed,
	types.CustomerDeletionStateRedacting,
}

// Terminal states free the slot permanently
var terminalStates = []types.CustomerDeletionState{
	types.CustomerDeletionStateCompleted,
	types.CustomerDeletionStateFailed,
	types.CustomerDeletionStateCancelled,
}

func OpenStates() []types.CustomerDeletionState {
	return append([]types.CustomerDeletionState(nil), openStates...)
}

func OpenStateValues() []string {
	values := make([]string, len(openStates))
	for i, state := range openStates {
		values[i] = state.String()
	}
	return values
}

func IsOpenState(state types.CustomerDeletionState) bool {
	return slices.Contains(openStates, state)
}

func IsTerminalState(state types.CustomerDeletionState) bool {
	return slices.Contains(terminalStates, state)
}

// Terminal states never reopen
var allowedTransitions = map[types.CustomerDeletionState][]types.CustomerDeletionState{
	types.CustomerDeletionStatePendingSuppression: {
		types.CustomerDeletionStateSuppressed,
		types.CustomerDeletionStateFailed,
		types.CustomerDeletionStateCancelled,
	},
	types.CustomerDeletionStateSuppressed: {
		types.CustomerDeletionStateRedacting,
		types.CustomerDeletionStateCompleted,
		types.CustomerDeletionStateFailed,
		types.CustomerDeletionStateCancelled,
	},
	types.CustomerDeletionStateRedacting: {
		types.CustomerDeletionStateCompleted,
		types.CustomerDeletionStateFailed,
	},
}

func CanTransition(from, to types.CustomerDeletionState) bool {
	return slices.Contains(allowedTransitions[from], to)
}

type CustomerDeletionRequest struct {
	ID                    string                             `db:"id" json:"id"`
	CustomerID            string                             `db:"customer_id" json:"customer_id"`
	ExternalID            string                             `db:"external_id" json:"external_id,omitempty"`
	SubjectRef            string                             `db:"subject_ref" json:"subject_ref,omitempty"`
	State                 types.CustomerDeletionState        `db:"state" json:"state"`
	RequestedAt           time.Time                          `db:"requested_at" json:"requested_at"`
	SuppressedAt          *time.Time                         `db:"suppressed_at" json:"suppressed_at,omitempty"`
	RedactedAt            *time.Time                         `db:"redacted_at" json:"redacted_at,omitempty"`
	CooldownUntil         *time.Time                         `db:"cooldown_until" json:"cooldown_until,omitempty"`
	IrreversibleStartedAt *time.Time                         `db:"irreversible_started_at" json:"irreversible_started_at,omitempty"`
	RequestedVia          types.CustomerDeletionRequestedVia `db:"requested_via" json:"requested_via"`
	RetentionPolicy       map[string]interface{}             `db:"retention_policy" json:"retention_policy,omitempty"`
	FailureReason         string                             `db:"failure_reason" json:"failure_reason,omitempty"`
	EnvironmentID         string                             `db:"environment_id" json:"environment_id"`

	types.BaseModel
}

type CustomerDeletionCategory struct {
	ID                 string                             `db:"id" json:"id"`
	RequestID          string                             `db:"request_id" json:"request_id"`
	Category           types.CustomerDeletionCategoryType `db:"category" json:"category"`
	Disposition        types.CustomerDeletionDisposition  `db:"disposition" json:"disposition"`
	LegalBasis         string                             `db:"legal_basis" json:"legal_basis,omitempty"`
	VerifiedAt         *time.Time                         `db:"verified_at" json:"verified_at,omitempty"`
	VerificationResult map[string]interface{}             `db:"verification_result" json:"verification_result,omitempty"`
	EnvironmentID      string                             `db:"environment_id" json:"environment_id"`

	types.BaseModel
}

func FromEnt(r *ent.CustomerDeletionRequest) *CustomerDeletionRequest {
	if r == nil {
		return nil
	}
	return &CustomerDeletionRequest{
		ID:                    r.ID,
		CustomerID:            r.CustomerID,
		ExternalID:            r.ExternalID,
		SubjectRef:            r.SubjectRef,
		State:                 types.CustomerDeletionState(r.State),
		RequestedAt:           r.RequestedAt,
		SuppressedAt:          r.SuppressedAt,
		RedactedAt:            r.RedactedAt,
		CooldownUntil:         r.CooldownUntil,
		IrreversibleStartedAt: r.IrreversibleStartedAt,
		RequestedVia:          types.CustomerDeletionRequestedVia(r.RequestedVia),
		RetentionPolicy:       r.RetentionPolicy,
		FailureReason:         r.FailureReason,
		EnvironmentID:         r.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  r.TenantID,
			Status:    types.Status(r.Status),
			CreatedAt: r.CreatedAt,
			UpdatedAt: r.UpdatedAt,
			CreatedBy: r.CreatedBy,
			UpdatedBy: r.UpdatedBy,
		},
	}
}

func CategoryFromEnt(c *ent.CustomerDeletionCategory) *CustomerDeletionCategory {
	if c == nil {
		return nil
	}
	return &CustomerDeletionCategory{
		ID:                 c.ID,
		RequestID:          c.RequestID,
		Category:           types.CustomerDeletionCategoryType(c.Category),
		Disposition:        types.CustomerDeletionDisposition(c.Disposition),
		LegalBasis:         c.LegalBasis,
		VerifiedAt:         c.VerifiedAt,
		VerificationResult: c.VerificationResult,
		EnvironmentID:      c.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  c.TenantID,
			Status:    types.Status(c.Status),
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
			CreatedBy: c.CreatedBy,
			UpdatedBy: c.UpdatedBy,
		},
	}
}

func CategoryListFromEnt(cs []*ent.CustomerDeletionCategory) []*CustomerDeletionCategory {
	if cs == nil {
		return nil
	}
	out := make([]*CustomerDeletionCategory, len(cs))
	for i, c := range cs {
		out[i] = CategoryFromEnt(c)
	}
	return out
}
