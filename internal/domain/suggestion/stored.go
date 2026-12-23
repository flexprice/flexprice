package suggestion

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// StoredSuggestion is a suggestion kept for review in the suggestions table, such as Ferry's reading of a customer
// reply on an invoice. ReviewStatus is the operator's decision; OverridePayload what they settled on instead. ent/schema
// imports this package, so the repository converts from ent.
type StoredSuggestion struct {
	ID               string                     `json:"id"`
	EnvironmentID    string                     `json:"environment_id"`
	EntityType       types.SystemEntityType     `json:"entity_type"`
	EntityID         string                     `json:"entity_id"`
	SourceEmailLogID *string                    `json:"source_email_log_id,omitempty"`
	SuggestionType   types.SuggestionType       `json:"suggestion_type"`
	Source           types.SuggestionSource     `json:"source"`
	Confidence       int                        `json:"confidence"`
	Evidence         *types.ReplyTriageEvidence `json:"evidence,omitempty"`
	Payload          types.ReplyTriagePayload   `json:"payload"`
	ReviewStatus     types.SuggestionStatus     `json:"review_status"`
	OverridePayload  *types.ReplyTriagePayload  `json:"override_payload,omitempty"`
	ReviewedBy       *string                    `json:"reviewed_by,omitempty"`
	ReviewedAt       *time.Time                 `json:"reviewed_at,omitempty"`
	types.BaseModel
}

// EffectivePayload is what the review settled on: the override when there is one, else what was suggested.
func (s *StoredSuggestion) EffectivePayload() types.ReplyTriagePayload {
	if s.OverridePayload != nil {
		return *s.OverridePayload
	}
	return s.Payload
}

// NewReview returns a copy of s with the operator's decision recorded.
func (s *StoredSuggestion) NewReview(status types.SuggestionStatus, override *types.ReplyTriagePayload, by string, at time.Time) *StoredSuggestion {
	next := *s
	next.ReviewStatus = status
	next.OverridePayload = override
	next.ReviewedBy = &by
	next.ReviewedAt = &at
	return &next
}

// ReplyTriageState is the reply triage an invoice shows on its board card and Replies row.
type ReplyTriageState struct {
	// Intent is the settled intent of the latest reading of the newest reply still awaiting an answer; empty when none.
	Intent types.ReplyTriageIntent
	// Pending is true while any reading of the invoice's replies awaits review.
	Pending bool
}
