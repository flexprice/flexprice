package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
)

// SuggestionStatus is where the review of a stored suggestion stands.
type SuggestionStatus string

const (
	SuggestionStatusPending     SuggestionStatus = "pending"
	SuggestionStatusAccepted    SuggestionStatus = "accepted"
	SuggestionStatusEdited      SuggestionStatus = "edited"
	SuggestionStatusRejected    SuggestionStatus = "rejected"
	SuggestionStatusOverridden  SuggestionStatus = "overridden"
	SuggestionStatusAutoApplied SuggestionStatus = "auto_applied"
	SuggestionStatusSuperseded  SuggestionStatus = "superseded"
)

func (s SuggestionStatus) Validate() error {
	return validateEnum("suggestion_status", s, []SuggestionStatus{
		SuggestionStatusPending, SuggestionStatusAccepted, SuggestionStatusEdited, SuggestionStatusRejected,
		SuggestionStatusOverridden, SuggestionStatusAutoApplied, SuggestionStatusSuperseded,
	})
}

// ReplyTriageIntent is what a customer's reply in a dunning thread asks for or says.
type ReplyTriageIntent string

const (
	ReplyIntentPromiseToPay  ReplyTriageIntent = "promise_to_pay"
	ReplyIntentSaysPaid      ReplyTriageIntent = "says_paid"
	ReplyIntentDispute       ReplyTriageIntent = "dispute"
	ReplyIntentQuestion      ReplyTriageIntent = "question"
	ReplyIntentContactChange ReplyTriageIntent = "contact_change"
	ReplyIntentAutoReply     ReplyTriageIntent = "auto_reply"
	ReplyIntentUnsure        ReplyTriageIntent = "unsure"
)

// ReplyTriageIntents lists every intent, in the order the console shows them.
func ReplyTriageIntents() []ReplyTriageIntent {
	return []ReplyTriageIntent{
		ReplyIntentPromiseToPay, ReplyIntentSaysPaid, ReplyIntentDispute, ReplyIntentQuestion,
		ReplyIntentContactChange, ReplyIntentAutoReply, ReplyIntentUnsure,
	}
}

func (i ReplyTriageIntent) Validate() error {
	if i == "" {
		return ierr.NewError("intent is required").WithHint("Name the reply's intent").Mark(ierr.ErrValidation)
	}
	return validateEnum("intent", i, ReplyTriageIntents())
}

// SuggestedAction is what the console offers for a reply read as i.
func (i ReplyTriageIntent) SuggestedAction() string {
	switch i {
	case ReplyIntentPromiseToPay:
		return "record_promise"
	case ReplyIntentSaysPaid:
		return "check_payment"
	case ReplyIntentDispute:
		return "review_dispute"
	case ReplyIntentQuestion:
		return "answer_question"
	case ReplyIntentContactChange:
		return "update_contact"
	case ReplyIntentAutoReply:
		return "none"
	}
	return "review"
}

// ReplyTriageDecision is what an operator does with a reply triage suggestion.
type ReplyTriageDecision string

const (
	ReplyTriageAccept       ReplyTriageDecision = "accept"
	ReplyTriageEdit         ReplyTriageDecision = "edit"
	ReplyTriageReject       ReplyTriageDecision = "reject"
	ReplyTriageChangeIntent ReplyTriageDecision = "change_intent"
)

func (d ReplyTriageDecision) Validate() error {
	if d == "" {
		return ierr.NewError("decision is required").WithHint("decision is accept, edit, reject or change_intent").Mark(ierr.ErrValidation)
	}
	return validateEnum("decision", d, []ReplyTriageDecision{ReplyTriageAccept, ReplyTriageEdit, ReplyTriageReject, ReplyTriageChangeIntent})
}

// ReviewStatus is the suggestion status a decision records.
func (d ReplyTriageDecision) ReviewStatus() SuggestionStatus {
	switch d {
	case ReplyTriageEdit:
		return SuggestionStatusEdited
	case ReplyTriageReject:
		return SuggestionStatusRejected
	case ReplyTriageChangeIntent:
		return SuggestionStatusOverridden
	}
	return SuggestionStatusAccepted
}

// ReplyTriagePayload is what reading a reply found: its intent, the next step, the facts it states and a drafted
// answer. Dates are YYYY-MM-DD.
type ReplyTriagePayload struct {
	Intent          ReplyTriageIntent    `json:"intent"`
	SuggestedAction string               `json:"suggested_action"`
	Extracted       ReplyTriageExtracted `json:"extracted"`
	DraftReply      ReplyDraft           `json:"draft_reply"`
}

type ReplyTriageExtracted struct {
	PromisedDate      *string          `json:"promised_date,omitempty"`
	PromisedAmount    *decimal.Decimal `json:"promised_amount,omitempty" swaggertype:"string"`
	Tranches          []PromiseTranche `json:"tranches"`
	ClaimedPaymentRef *string          `json:"claimed_payment_ref,omitempty"`
	DisputeCategory   *string          `json:"dispute_category,omitempty"`
	NewContact        *ReplyContact    `json:"new_contact,omitempty"`
}

// PromiseTranche is one dated part of a promise to pay in instalments.
type PromiseTranche struct {
	Amount decimal.Decimal `json:"amount" swaggertype:"string"`
	Date   string          `json:"date"`
}

type ReplyContact struct {
	Name           string `json:"name"`
	Email          string `json:"email"`
	Role           string `json:"role"`
	ReplacePrimary bool   `json:"replace_primary"`
}

type ReplyDraft struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// ReplyTriageEvidence is why a reply was read as it was. Quote offsets are runes into the message's body text, and
// UTF-16 code units for the console; -1 when the quote could not be found in it.
type ReplyTriageEvidence struct {
	Reason          string `json:"reason,omitempty"`
	Model           string `json:"model,omitempty"`
	PromptVersion   string `json:"prompt_version,omitempty"`
	Quote           string `json:"quote"`
	QuoteStart      int    `json:"quote_start"`
	QuoteEnd        int    `json:"quote_end"`
	QuoteStartUTF16 int    `json:"quote_start_utf16"`
	QuoteEndUTF16   int    `json:"quote_end_utf16"`
}

// ParseCalendarDate reads a YYYY-MM-DD date as midnight UTC.
func ParseCalendarDate(s string) (time.Time, error) {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, ierr.WithError(err).WithHintf("%q is not a YYYY-MM-DD date", s).Mark(ierr.ErrValidation)
	}
	return d, nil
}

// PromiseState is where a customer's promise to pay stands.
type PromiseState string

const (
	PromiseStateNeedsDate  PromiseState = "needs_date"
	PromiseStateActive     PromiseState = "active"
	PromiseStateKept       PromiseState = "kept"
	PromiseStateBroken     PromiseState = "broken"
	PromiseStateCancelled  PromiseState = "cancelled"
	PromiseStateSuperseded PromiseState = "superseded"
)

func (s PromiseState) Validate() error {
	return validateEnum("promise_state", s, []PromiseState{
		PromiseStateNeedsDate, PromiseStateActive, PromiseStateKept, PromiseStateBroken, PromiseStateCancelled, PromiseStateSuperseded,
	})
}

// IsOpen reports a promise still waiting on the customer: one without a date, or one whose date is set.
func (s PromiseState) IsOpen() bool {
	return s == PromiseStateNeedsDate || s == PromiseStateActive
}

// OpenPromiseStates are the states a newer promise supersedes.
func OpenPromiseStates() []PromiseState {
	return []PromiseState{PromiseStateNeedsDate, PromiseStateActive}
}

// SettledPromiseStates are the states a settled invoice marks kept: a broken promise paid late is kept too.
func SettledPromiseStates() []PromiseState {
	return []PromiseState{PromiseStateNeedsDate, PromiseStateActive, PromiseStateBroken}
}

// PromiseResolvedReason says why a promise left its open state.
type PromiseResolvedReason string

const (
	PromiseResolvedPaymentSettled PromiseResolvedReason = "payment_settled"
	PromiseResolvedGraceExpired   PromiseResolvedReason = "grace_expired"
	PromiseResolvedSuperseded     PromiseResolvedReason = "superseded"
	PromiseResolvedDisputed       PromiseResolvedReason = "disputed"
	PromiseResolvedManual         PromiseResolvedReason = "manual"
)

func (r PromiseResolvedReason) Validate() error {
	return validateEnum("resolved_reason", r, []PromiseResolvedReason{
		PromiseResolvedPaymentSettled, PromiseResolvedGraceExpired, PromiseResolvedSuperseded, PromiseResolvedDisputed, PromiseResolvedManual,
	})
}

// PromiseGraceUntil is the last instant a promise for date holds: 23:59:59 on date plus graceDays, in loc.
func PromiseGraceUntil(date time.Time, graceDays int, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	day := time.Date(date.Year(), date.Month(), date.Day()+graceDays, 23, 59, 59, 0, loc)
	return day.UTC()
}
