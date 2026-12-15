package types

type ReminderStatus string

const (
	ReminderStatusPending ReminderStatus = "pending"
	ReminderStatusHeld    ReminderStatus = "held"
	ReminderStatusSent    ReminderStatus = "sent"
)

// IsEditable is the shape CL008 asks for: the question lives on the type.
func (s ReminderStatus) IsEditable() bool {
	return s == ReminderStatusPending || s == ReminderStatusHeld
}

var editableReminderStatuses = []ReminderStatus{ReminderStatusPending, ReminderStatusHeld}

func isSettled(s ReminderStatus) bool {
	return s == ReminderStatusSent
}

type Filter struct {
	Limit    int
	Statuses []ReminderStatus
}

type DeletionState string

const DeletionPending DeletionState = "pending"

type JournalEntryStatus string

const (
	JournalEntryStatusDraft  JournalEntryStatus = "draft"
	JournalEntryStatusClosed JournalEntryStatus = "closed"
	JournalEntryStatusLegacy JournalEntryStatus = "closed"
)

type Status string

const StatusPublished Status = "published"

type Reference string
