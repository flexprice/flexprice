// Package emailthread holds the dunning conversations of invoices: one thread per provider conversation in a mailbox,
// and the messages recorded in it.
package emailthread

import (
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Message directions.
const (
	DirectionInbound  = "inbound"
	DirectionOutbound = "outbound"
)

// metaInsight is the thread metadata key holding the latest reading of the customer's reply.
const metaInsight = "ferry"

// EmailThread is one provider conversation about an invoice.
type EmailThread struct {
	ID               string
	EnvironmentID    string
	InvoiceID        string
	ConnectionID     *string
	Provider         string
	ProviderThreadID string
	Subject          *string
	ThreadStatus     string
	LastMessageAt    *time.Time
	// CustomerReplied is true while the customer's latest reply is unanswered.
	CustomerReplied bool
	LastExchangeAt  *time.Time
	Metadata        map[string]interface{}
	types.BaseModel
}

// Insight is the thread's reading of the customer's reply, or nil when there is none or it cannot be read.
func (t *EmailThread) Insight() *types.ReplyInsight {
	raw, ok := t.Metadata[metaInsight]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var read types.ReplyInsight
	if json.Unmarshal(b, &read) != nil {
		return nil
	}
	return &read
}

// EmailMessage is one message recorded in a thread. Subject and BodyText are stored as given, empty included;
// an empty ProviderMessageID, BodyHTML or QuotedText is stored as NULL.
type EmailMessage struct {
	ID                string
	EnvironmentID     string
	ThreadID          string
	Direction         string
	Provider          string
	ProviderMessageID string
	FromAddress       string
	ToAddresses       []string
	Subject           string
	BodyText          string
	BodyHTML          string
	QuotedText        string
	// Headers carries from_name and attachments, the file names the message carried.
	Headers map[string]interface{}
	SentAt  *time.Time
	types.BaseModel
}

// FromName is the sender's display name, or "" when none was recorded.
func (m *EmailMessage) FromName() string {
	name, _ := m.Headers["from_name"].(string)
	return name
}

// Attachments returns the file names the message carried.
func (m *EmailMessage) Attachments() ([]string, error) {
	raw, ok := m.Headers["attachments"]
	if !ok || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return nil, err
	}
	return names, nil
}

// MessageHeaders builds the headers of a new message, nil when it has neither a sender name nor attachments.
func MessageHeaders(fromName string, attachments []string) map[string]interface{} {
	if fromName == "" && len(attachments) == 0 {
		return nil
	}
	h := map[string]interface{}{}
	if fromName != "" {
		h["from_name"] = fromName
	}
	if len(attachments) > 0 {
		h["attachments"] = attachments
	}
	return h
}

// ThreadWithMessages is a thread and its live messages, oldest first.
type ThreadWithMessages struct {
	Thread   *EmailThread
	Messages []*EmailMessage
}

// ReplyTarget is a thread and the latest message a reply from the console answers.
type ReplyTarget struct {
	Thread  *EmailThread
	Message *EmailMessage
}

// GrantThreadMatch is a live thread of a grant's provider conversation, found across tenants.
type GrantThreadMatch struct {
	ThreadID       string
	TenantID       string
	EnvironmentID  string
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
	Direction string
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
		InvoiceID:        e.InvoiceID,
		ConnectionID:     e.ConnectionID,
		Provider:         e.Provider,
		ProviderThreadID: e.ProviderThreadID,
		Subject:          e.Subject,
		ThreadStatus:     e.ThreadStatus,
		LastMessageAt:    e.LastMessageAt,
		CustomerReplied:  e.CustomerReplied,
		LastExchangeAt:   e.LastExchangeAt,
		Metadata:         e.Metadata,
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

// MessageFromEnt converts an ent EmailMessage.
func MessageFromEnt(e *ent.EmailMessage) *EmailMessage {
	if e == nil {
		return nil
	}
	return &EmailMessage{
		ID:                e.ID,
		EnvironmentID:     e.EnvironmentID,
		ThreadID:          e.ThreadID,
		Direction:         e.Direction,
		Provider:          e.Provider,
		ProviderMessageID: lo.FromPtr(e.ProviderMessageID),
		FromAddress:       e.FromAddress,
		ToAddresses:       e.ToAddresses,
		Subject:           lo.FromPtr(e.Subject),
		BodyText:          lo.FromPtr(e.BodyText),
		BodyHTML:          lo.FromPtr(e.BodyHTML),
		QuotedText:        lo.FromPtr(e.QuotedText),
		Headers:           e.Headers,
		SentAt:            e.SentAt,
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
