package emaillog

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// MetaHeldForConsoleReply marks a mailbox answer recorded while a console reply held the thread's reply state; the
// state leaves it out until a settlement releases it.
const MetaHeldForConsoleReply = "held_for_console_reply"

// MetaAmbiguousReplyCopy marks a held mailbox message that matched more than one console reply as their copy, listing
// those replies' ids comma-separated: it is never taken as one reply's copy unless every other reply it matched was
// rejected, and is released once every reply it matched is settled.
const MetaAmbiguousReplyCopy = "ambiguous_reply_copy"

// MetaConsoleReplyID is the console reply whose id a mailbox's Sent message carried in its header: that reply's copy.
const MetaConsoleReplyID = "console_reply_id"

// EmailLog records one email sent to a customer and its delivery status, or one received from a customer in a dunning
// thread. Rows with EmailThreadID and SentAt set are that thread's messages.
type EmailLog struct {
	ID                string                    `json:"id"`
	EnvironmentID     string                    `json:"environment_id"`
	EntityType        types.SystemEntityType    `json:"entity_type"`
	EntityID          string                    `json:"entity_id"`
	CustomerID        string                    `json:"customer_id"`
	TemplateKey       types.EmailTemplateKey    `json:"template_key"`
	Trigger           types.EmailTrigger        `json:"trigger"`
	FromAddress       string                    `json:"from_address"`
	ReplyTo           string                    `json:"reply_to"`
	ToAddresses       []string                  `json:"to_addresses"`
	CCAddresses       []string                  `json:"cc_addresses"`
	Subject           string                    `json:"subject"`
	Provider          types.EmailProvider       `json:"provider"`
	ProviderMessageID *string                   `json:"provider_message_id,omitempty"`
	DeliveryStatus    types.EmailDeliveryStatus `json:"delivery_status"`
	StatusReason      *string                   `json:"status_reason,omitempty"`
	SentAt            *time.Time                `json:"sent_at,omitempty"`
	DeliveredAt       *time.Time                `json:"delivered_at,omitempty"`
	IdempotencyKey    *string                   `json:"idempotency_key,omitempty"`
	Metadata          types.Metadata            `json:"metadata,omitempty"`
	Direction         types.EmailDirection      `json:"direction"`
	EmailThreadID     *string                   `json:"email_thread_id,omitempty"`
	// ConnectionID is the connected mailbox that sent or received the email.
	ConnectionID *string `json:"connection_id,omitempty"`
	FromName     *string `json:"from_name,omitempty"`
	// BodyText is what the sender wrote, without the quoted history.
	BodyText    *string  `json:"body_text,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
	// AnsweredEmailLogID is the thread message a console reply answers.
	AnsweredEmailLogID *string `json:"answered_email_log_id,omitempty"`
	// NextAttemptAt is when a queued email waiting out a provider rate limit may be tried again.
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// PendingProviderThreadID is the provider thread of a sent email whose thread is not yet fully recorded, and
	// PendingProviderThreadCursor the page of it to read next.
	PendingProviderThreadID     *string `json:"pending_provider_thread_id,omitempty"`
	PendingProviderThreadCursor *string `json:"pending_provider_thread_cursor,omitempty"`
	types.BaseModel
}

// FromEnt converts an Ent EmailLog to a domain EmailLog.
func FromEnt(e *ent.EmailLog) *EmailLog {
	if e == nil {
		return nil
	}
	return &EmailLog{
		ID:                 e.ID,
		EnvironmentID:      e.EnvironmentID,
		EntityType:         e.EntityType,
		EntityID:           e.EntityID,
		CustomerID:         e.CustomerID,
		TemplateKey:        e.TemplateKey,
		Trigger:            e.Trigger,
		FromAddress:        e.FromAddress,
		ReplyTo:            e.ReplyTo,
		ToAddresses:        e.ToAddresses,
		CCAddresses:        e.CcAddresses,
		Subject:            e.Subject,
		Provider:           e.Provider,
		ProviderMessageID:  e.ProviderMessageID,
		DeliveryStatus:     e.DeliveryStatus,
		StatusReason:       e.StatusReason,
		SentAt:             e.SentAt,
		DeliveredAt:        e.DeliveredAt,
		IdempotencyKey:     e.IdempotencyKey,
		Metadata:           e.Metadata,
		Direction:          e.Direction,
		EmailThreadID:      e.EmailThreadID,
		ConnectionID:       e.ConnectionID,
		FromName:           e.FromName,
		BodyText:           e.BodyText,
		Attachments:        e.Attachments,
		AnsweredEmailLogID: e.AnsweredEmailLogID,
		NextAttemptAt:      e.NextAttemptAt,

		PendingProviderThreadID:     e.PendingProviderThreadID,
		PendingProviderThreadCursor: e.PendingProviderThreadCursor,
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

// FromEntList converts a list of Ent EmailLogs to domain EmailLogs.
func FromEntList(list []*ent.EmailLog) []*EmailLog {
	if list == nil {
		return nil
	}
	return lo.Map(list, func(item *ent.EmailLog, _ int) *EmailLog {
		return FromEnt(item)
	})
}
