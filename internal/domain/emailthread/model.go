// Package emailthread holds the dunning conversations about invoices: one thread per provider conversation in a mailbox.
// Its messages are email logs placed in the thread (emaillog.EmailLog.EmailThreadID).
package emailthread

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/types"
)

// EmailThread is one provider conversation about an entity; Phase 1 threads are about invoices.
type EmailThread struct {
	ID               string
	EnvironmentID    string
	EntityType       types.SystemEntityType
	EntityID         string
	ConnectionID     *string
	Provider         types.EmailProvider
	ProviderThreadID string
	Subject          *string
	// ThreadStatus is closed once the invoice is paid; it never reopens, and messages are still recorded.
	ThreadStatus  types.EmailThreadStatus
	LastMessageAt *time.Time
	// AwaitingReply is true while the customer waits for an answer from the merchant; a reminder does not clear it.
	AwaitingReply  bool
	LastExchangeAt *time.Time
	types.BaseModel
}

// ThreadWithMessages is a thread and its live messages, oldest first.
type ThreadWithMessages struct {
	Thread   *EmailThread
	Messages []*emaillog.EmailLog
}

// ReplyTarget is a thread and the latest message a reply from the console answers.
type ReplyTarget struct {
	Thread  *EmailThread
	Message *emaillog.EmailLog
}

// GrantThreadMatch is a live thread of a grant's provider conversation, found across tenants.
type GrantThreadMatch struct {
	ThreadID       string
	TenantID       string
	EnvironmentID  string
	EntityType     types.SystemEntityType
	EntityID       string
	ConnectionID   string
	MailboxAddress string
}

// MarkedLog is a sent email log whose provider thread is not yet recorded.
type MarkedLog struct {
	LogID         string
	TenantID      string
	EnvironmentID string
}

// UnmatchedGrantThread is what is stored about a grant's provider thread that had no dunning thread, read in one
// statement.
type UnmatchedGrantThread struct {
	// ThreadVisible is whether a live thread is now recorded for it.
	ThreadVisible bool
	// Marked lists up to two sent emails marked with the provider thread as unrecorded.
	Marked []MarkedLog
	// SendActive is whether a send from one of the grant's mailboxes may be out and is not yet recorded.
	SendActive bool
}

// LatestMessage is a thread's newest message, other than recorded console replies, for settling a held answer.
type LatestMessage struct {
	ID        string
	Direction types.EmailDirection
	SentAt    time.Time
	// AfterChain is whether it was recorded, or last updated, once the chain of console replies began.
	AfterChain bool
}

// FromEnt converts an ent EmailThread.
func FromEnt(e *ent.EmailThread) *EmailThread {
	if e == nil {
		return nil
	}
	return &EmailThread{
		ID:               e.ID,
		EnvironmentID:    e.EnvironmentID,
		EntityType:       e.EntityType,
		EntityID:         e.EntityID,
		ConnectionID:     e.ConnectionID,
		Provider:         e.Provider,
		ProviderThreadID: e.ProviderThreadID,
		Subject:          e.Subject,
		ThreadStatus:     e.ThreadStatus,
		LastMessageAt:    e.LastMessageAt,
		AwaitingReply:    e.AwaitingReply,
		LastExchangeAt:   e.LastExchangeAt,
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
