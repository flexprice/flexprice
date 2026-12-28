// Package emailthread holds email conversations about an entity: one thread per provider conversation in a mailbox.
// Its messages are the email logs placed in the thread (emaillog.EmailLog.EmailThreadID) that were sent or received.
package emailthread

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
)

// EmailThread is one provider conversation about an entity.
type EmailThread struct {
	ID               string
	EnvironmentID    string
	EntityType       types.SystemEntityType
	EntityID         string
	ConnectionID     *string
	Provider         types.EmailProvider
	ProviderThreadID string
	Subject          *string
	// ThreadStatus is open or closed; a closed thread never reopens, and messages are still recorded on it.
	ThreadStatus  types.EmailThreadStatus
	LastMessageAt *time.Time
	// AwaitingReply is true while the latest message from the customer has no answer from the merchant.
	AwaitingReply  bool
	LastExchangeAt *time.Time
	// ReplyCount is how many messages the customer wrote in the thread; LastReplyAt when the latest was written.
	ReplyCount  int
	LastReplyAt *time.Time
	types.BaseModel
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
		ReplyCount:       e.ReplyCount,
		LastReplyAt:      e.LastReplyAt,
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

// FromEntList converts ent EmailThreads.
func FromEntList(list []*ent.EmailThread) []*EmailThread {
	out := make([]*EmailThread, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}
	return out
}
