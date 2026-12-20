package types

import (
	"slices"
	"time"
)

// CollectionsColumnKey identifies a column on the collections board.
type CollectionsColumnKey string

const (
	CollectionsColumnNotDue       CollectionsColumnKey = "not_due"
	CollectionsColumnOverdue      CollectionsColumnKey = "overdue"
	CollectionsColumnChasing      CollectionsColumnKey = "chasing"
	CollectionsColumnReplied      CollectionsColumnKey = "replied"
	CollectionsColumnHeld         CollectionsColumnKey = "held"
	CollectionsColumnPaidThisWeek CollectionsColumnKey = "paid_this_week"
)

// CollectionsBoardColumns returns the column keys in display order.
func CollectionsBoardColumns() []CollectionsColumnKey {
	return []CollectionsColumnKey{
		CollectionsColumnNotDue,
		CollectionsColumnOverdue,
		CollectionsColumnChasing,
		CollectionsColumnReplied,
		CollectionsColumnHeld,
		CollectionsColumnPaidThisWeek,
	}
}

// ReminderFilterNeedsReply is the reminder list filter for invoices whose customer replied and is awaiting an answer.
const ReminderFilterNeedsReply = "needs_reply"

// ColumnReplied says how a board column treats invoices whose customer replied: only them (true), never them
// (false), or either (nil). A replied invoice leaves the reminder columns until someone answers.
func ColumnReplied(column CollectionsColumnKey) *bool {
	switch column {
	case CollectionsColumnReplied:
		v := true
		return &v
	case CollectionsColumnOverdue, CollectionsColumnChasing, CollectionsColumnHeld:
		v := false
		return &v
	}
	return nil
}

// IsBoardColumn reports whether the key identifies a collections board column.
func (k CollectionsColumnKey) IsBoardColumn() bool {
	return slices.Contains(CollectionsBoardColumns(), k)
}

// ReminderStatus is the state of an invoice reminder; an invoice nobody acted on is pending.
type ReminderStatus string

const (
	ReminderStatusPending  ReminderStatus = "pending"
	ReminderStatusApproved ReminderStatus = "approved"
	ReminderStatusHeld     ReminderStatus = "held"
	ReminderStatusSkipped  ReminderStatus = "skipped"
)

// ReminderTone is the wording level of a reminder, set by how overdue the invoice is.
type ReminderTone string

const (
	ReminderToneFriendly ReminderTone = "friendly"
	ReminderToneFirm     ReminderTone = "firm"
	ReminderToneFinal    ReminderTone = "final"
)

const CollectionsPaidWindow = 7 * 24 * time.Hour

// IsEditable reports whether the reminder's mail can still be changed.
func (s ReminderStatus) IsEditable() bool {
	return s == ReminderStatusPending || s == ReminderStatusHeld
}

func (s ReminderStatus) Valid() bool {
	switch s {
	case ReminderStatusPending, ReminderStatusApproved, ReminderStatusHeld, ReminderStatusSkipped:
		return true
	}
	return false
}

func (t ReminderTone) Valid() bool {
	switch t {
	case ReminderToneFriendly, ReminderToneFirm, ReminderToneFinal:
		return true
	}
	return false
}

func IsOverdue(dueDate *time.Time, now time.Time) bool {
	return dueDate != nil && dueDate.Before(now)
}

func ColumnStatuses(column CollectionsColumnKey) []ReminderStatus {
	switch column {
	case CollectionsColumnOverdue:
		return []ReminderStatus{ReminderStatusPending}
	case CollectionsColumnChasing:
		return []ReminderStatus{ReminderStatusApproved}
	case CollectionsColumnHeld:
		return []ReminderStatus{ReminderStatusHeld, ReminderStatusSkipped}
	}
	return nil
}

// ReplyInsight is what was read from a customer's latest reply in a dunning thread: its intent, a one-line summary,
// the sentence it rests on and a suggested answer. Stored on the thread's metadata under "ferry"; Phase 2 (Ferry AI)
// writes it, the console only shows it.
type ReplyInsight struct {
	Intent    string `json:"intent,omitempty"`     // promise_to_pay, question, says_paid, dispute, unsure
	Label     string `json:"label,omitempty"`      // short badge, e.g. "Promise · needs date"
	Summary   string `json:"summary,omitempty"`    // one line for the list, e.g. Will pay "early next quarter"
	Highlight string `json:"highlight,omitempty"`  // the words in the reply the reading rests on
	DraftBody string `json:"draft_body,omitempty"` // suggested answer, sent only after the merchant approves it
}
