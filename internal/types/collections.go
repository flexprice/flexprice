package types

import (
	"slices"
	"time"

	"github.com/samber/lo"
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

// ReminderFilterNeedsReply is the reminder list filter for invoices awaiting a reply to their customer.
const ReminderFilterNeedsReply = "needs_reply"

// ColumnAwaitingReply says how a board column treats invoices awaiting a reply: only them (true), never them (false),
// or either (nil). An invoice awaiting a reply leaves the reminder columns until someone answers.
func ColumnAwaitingReply(column CollectionsColumnKey) *bool {
	switch column {
	case CollectionsColumnReplied:
		return lo.ToPtr(true)
	case CollectionsColumnOverdue, CollectionsColumnChasing, CollectionsColumnHeld:
		return lo.ToPtr(false)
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
