package types

import (
	"fmt"
	"time"
)

// Metadata keys on a payment reminder email's log.
const (
	EmailMetaReminderBody = "reminder_body"
	EmailMetaReminderID   = "reminder_id"
	// EmailMetaApprovedAt is when the reminder was approved (RFC 3339): a reply recorded after it stops the send.
	EmailMetaApprovedAt = "reminder_approved_at"
)

// ReminderEmail is an approved payment reminder, frozen for sending.
type ReminderEmail struct {
	InvoiceID  string
	CustomerID string
	ReminderID string
	Recipients []string
	Subject    string
	Body       string
	ApprovedAt time.Time
}

// ReminderEmailKey is stable for one approval: a repeated approval returns its email, a later one makes a new email.
func ReminderEmailKey(invoiceID, reminderID string, approvedAt time.Time) string {
	return fmt.Sprintf("reminder:%s:%s:%d", invoiceID, reminderID, approvedAt.UnixMicro())
}
