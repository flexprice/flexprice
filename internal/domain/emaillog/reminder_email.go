package emaillog

import (
	"fmt"
	"time"
)

// Metadata keys on a payment reminder email's log.
const (
	MetaReminderBody = "reminder_body"
	MetaReminderID   = "reminder_id"
)

// ReminderEmail is an approved payment reminder, frozen for sending.
type ReminderEmail struct {
	InvoiceID  string
	CustomerID string
	ReminderID string
	Recipients []string
	Subject    string
	Body       string
	// IdempotencyKey identifies one send: ReminderEmailKey for an approval, or the Playbook step's own key.
	IdempotencyKey string
}

// ReminderEmailKey is stable for one approval: a repeated approval returns its email, a later one makes a new email.
func ReminderEmailKey(invoiceID, reminderID string, approvedAt time.Time) string {
	return fmt.Sprintf("reminder:%s:%s:%d", invoiceID, reminderID, approvedAt.UnixMicro())
}
