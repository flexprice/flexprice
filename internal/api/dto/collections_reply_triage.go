package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/promise"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// SuggestionResponse is one reading of a customer reply and the operator's decision on it.
type SuggestionResponse struct {
	ID               string                    `json:"id"`
	SourceEmailLogID string                    `json:"source_email_log_id"`
	SuggestionType   types.SuggestionType      `json:"suggestion_type"`
	Source           types.SuggestionSource    `json:"source"`
	Confidence       int                       `json:"confidence"`
	Status           types.SuggestionStatus    `json:"status"`
	Evidence         types.ReplyTriageEvidence `json:"evidence"`
	Payload          types.ReplyTriagePayload  `json:"payload"`
	OverridePayload  *types.ReplyTriagePayload `json:"override_payload,omitempty"`
	ReviewedBy       *string                   `json:"reviewed_by,omitempty"`
	ReviewedAt       *time.Time                `json:"reviewed_at,omitempty"`
	CreatedAt        time.Time                 `json:"created_at"`
}

func NewSuggestionResponse(s *suggestion.StoredSuggestion) *SuggestionResponse {
	if s == nil {
		return nil
	}
	evidence := types.ReplyTriageEvidence{QuoteStart: -1, QuoteEnd: -1, QuoteStartUTF16: -1, QuoteEndUTF16: -1}
	if s.Evidence != nil {
		evidence = *s.Evidence
	}
	payload := s.Payload
	if payload.Extracted.Tranches == nil {
		payload.Extracted.Tranches = []types.PromiseTranche{}
	}
	return &SuggestionResponse{
		ID: s.ID, SourceEmailLogID: lo.FromPtr(s.SourceEmailLogID), SuggestionType: s.SuggestionType, Source: s.Source,
		Confidence: s.Confidence, Status: s.ReviewStatus, Evidence: evidence, Payload: payload, OverridePayload: s.OverridePayload,
		ReviewedBy: s.ReviewedBy, ReviewedAt: s.ReviewedAt, CreatedAt: s.CreatedAt,
	}
}

// PromiseResponse is a customer's promise to pay an invoice, or one tranche of it. promised_date is YYYY-MM-DD.
type PromiseResponse struct {
	ID               string                       `json:"id"`
	InvoiceID        string                       `json:"invoice_id"`
	SourceEmailLogID *string                      `json:"source_email_log_id,omitempty"`
	TrancheGroupID   *string                      `json:"tranche_group_id,omitempty"`
	TrancheIndex     int                          `json:"tranche_index"`
	PromisedAmount   decimal.Decimal              `json:"promised_amount" swaggertype:"string"`
	Currency         string                       `json:"currency"`
	PromisedDate     *string                      `json:"promised_date,omitempty"`
	GraceUntil       *time.Time                   `json:"grace_until,omitempty"`
	State            types.PromiseState           `json:"state"`
	Note             *string                      `json:"note,omitempty"`
	ResolvedAt       *time.Time                   `json:"resolved_at,omitempty"`
	ResolvedReason   *types.PromiseResolvedReason `json:"resolved_reason,omitempty"`
	CreatedAt        time.Time                    `json:"created_at"`
}

func NewPromiseResponse(p *promise.Promise) PromiseResponse {
	return PromiseResponse{
		ID: p.ID, InvoiceID: p.InvoiceID, SourceEmailLogID: p.SourceEmailLogID, TrancheGroupID: p.TrancheGroupID,
		TrancheIndex: p.TrancheIndex, PromisedAmount: p.PromisedAmount, Currency: p.Currency, PromisedDate: calendarDate(p.PromisedDate),
		GraceUntil: p.GraceUntil, State: p.State, Note: p.Note, ResolvedAt: p.ResolvedAt, ResolvedReason: p.ResolvedReason,
		CreatedAt: p.CreatedAt,
	}
}

func NewPromiseResponses(promises []*promise.Promise) []PromiseResponse {
	out := make([]PromiseResponse, 0, len(promises))
	for _, p := range promises {
		out = append(out, NewPromiseResponse(p))
	}
	return out
}

// PromiseSummary is the invoice's current open promise on its board card and reminder row.
type PromiseSummary struct {
	State        types.PromiseState `json:"state"`
	PromisedDate *string            `json:"promised_date,omitempty"`
	GraceUntil   *time.Time         `json:"grace_until,omitempty"`
	// Tranches is how many open instalments the promise has; 1 for a single date.
	Tranches int `json:"tranches"`
}

func NewPromiseSummary(p *promise.Promise) *PromiseSummary {
	if p == nil {
		return nil
	}
	return &PromiseSummary{State: p.State, PromisedDate: calendarDate(p.PromisedDate), GraceUntil: p.GraceUntil, Tranches: 1}
}

func calendarDate(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return lo.ToPtr(t.UTC().Format(time.DateOnly))
}

// TriageReplyRequest settles one reading of a customer reply. edit takes edited_payload (or edited_draft_body alone);
// change_intent takes override_intent, optionally with edited_payload. send_reply sends the draft (edited_draft_body
// when given) into the reply's thread, or thread_id.
type TriageReplyRequest struct {
	SuggestionID    string                    `json:"suggestion_id" binding:"required,max=50"`
	Decision        types.ReplyTriageDecision `json:"decision" binding:"required"`
	OverrideIntent  *types.ReplyTriageIntent  `json:"override_intent,omitempty"`
	EditedPayload   *types.ReplyTriagePayload `json:"edited_payload,omitempty"`
	EditedDraftBody *string                   `json:"edited_draft_body,omitempty" binding:"omitempty,max=50000"`
	SendReply       bool                      `json:"send_reply,omitempty"`
	ThreadID        *string                   `json:"thread_id,omitempty" binding:"omitempty,max=50"`
}

func (r *TriageReplyRequest) Validate() error {
	if err := r.Decision.Validate(); err != nil {
		return err
	}
	switch {
	case r.Decision == types.ReplyTriageReject && (r.SendReply || r.EditedPayload != nil || r.OverrideIntent != nil):
		return triageInvalid("A rejected reading sends no reply and keeps no edits.")
	case r.Decision == types.ReplyTriageEdit && r.EditedPayload == nil && r.EditedDraftBody == nil:
		return triageInvalid("An edit needs edited_payload or edited_draft_body.")
	case r.Decision == types.ReplyTriageChangeIntent && r.OverrideIntent == nil:
		return triageInvalid("Changing the intent needs override_intent.")
	case r.Decision == types.ReplyTriageAccept && (r.EditedPayload != nil || r.OverrideIntent != nil):
		return triageInvalid("Accept keeps the reading as suggested; use edit or change_intent to change it.")
	}
	if r.OverrideIntent != nil {
		if err := r.OverrideIntent.Validate(); err != nil {
			return err
		}
	}
	if r.EditedPayload != nil {
		return ValidateReplyTriagePayload(r.EditedPayload)
	}
	return nil
}

// ValidateReplyTriagePayload checks an operator's edited reading: a known intent, calendar dates and positive amounts.
func ValidateReplyTriagePayload(p *types.ReplyTriagePayload) error {
	if err := p.Intent.Validate(); err != nil {
		return err
	}
	x := p.Extracted
	if x.PromisedDate != nil {
		if _, err := types.ParseCalendarDate(*x.PromisedDate); err != nil {
			return err
		}
	}
	if x.PromisedAmount != nil && !x.PromisedAmount.IsPositive() {
		return triageInvalid("The promised amount must be positive.")
	}
	for _, t := range x.Tranches {
		if _, err := types.ParseCalendarDate(t.Date); err != nil {
			return err
		}
		if !t.Amount.IsPositive() {
			return triageInvalid("Every tranche needs a positive amount.")
		}
	}
	return nil
}

func triageInvalid(hint string) error {
	return ierr.NewError("invalid triage request").WithHint(hint).Mark(ierr.ErrValidation)
}

// TriageReplyResponse is the settled reading, the promises the decision recorded, and the reply it sent, if any.
type TriageReplyResponse struct {
	Suggestion      *SuggestionResponse `json:"suggestion"`
	Promises        []PromiseResponse   `json:"promises"`
	ReplyEmailLogID *string             `json:"reply_email_log_id,omitempty"`
}

// UpdatePromiseRequest dates a promise that needs one, moves an active promise's date, or cancels it.
type UpdatePromiseRequest struct {
	// PromisedDate is YYYY-MM-DD.
	PromisedDate *string `json:"promised_date,omitempty"`
	Cancel       bool    `json:"cancel,omitempty"`
}

func (r *UpdatePromiseRequest) Validate() error {
	if (r.PromisedDate == nil) == !r.Cancel {
		return ierr.NewError("invalid promise update").WithHint("Give either promised_date or cancel.").Mark(ierr.ErrValidation)
	}
	if r.PromisedDate != nil {
		_, err := types.ParseCalendarDate(*r.PromisedDate)
		return err
	}
	return nil
}
