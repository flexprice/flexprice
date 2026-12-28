package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/email/autoreply"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Nylas webhook types the dunning inbox handles; others are acknowledged and ignored.
const (
	nylasMessageCreated          = "message.created"
	nylasMessageCreatedTruncated = "message.created.truncated"
	// A message the mailbox sends can sit in Outbox first; its move to Sent arrives as an update.
	nylasMessageUpdated          = "message.updated"
	nylasMessageUpdatedTruncated = "message.updated.truncated"
	nylasGrantExpired            = "grant.expired"
	nylasGrantDeleted            = "grant.deleted"
)

type nylasWebhook struct {
	Type string `json:"type"`
	Data struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

// HandleNylasWebhook verifies a Nylas notification and records a new message in its dunning thread. A customer's
// message puts the invoice in Replies for an answer; a message the merchant sent from the mailbox itself answers it.
// Messages outside dunning threads, and repeats, are ignored.
func (s *reminderService) HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error {
	if !nylas.VerifyWebhookSignature(body, header.Get("X-Nylas-Signature"), s.Config.Email.Nylas.WebhookSecret) {
		return ierr.NewError("invalid Nylas webhook signature").
			WithHint("The webhook signature does not match the configured secret").
			Mark(ierr.ErrPermissionDenied)
	}
	var event nylasWebhook
	if err := json.Unmarshal(body, &event); err != nil {
		return ierr.WithError(err).WithHint("Invalid Nylas webhook payload").Mark(ierr.ErrValidation)
	}

	switch event.Type {
	case nylasMessageCreated, nylasMessageCreatedTruncated, nylasMessageUpdated, nylasMessageUpdatedTruncated:
		var msg nylas.Message
		if err := json.Unmarshal(event.Data.Object, &msg); err != nil {
			return ierr.WithError(err).WithHint("Invalid Nylas message payload").Mark(ierr.ErrValidation)
		}
		updated := event.Type == nylasMessageUpdated || event.Type == nylasMessageUpdatedTruncated
		truncated := event.Type == nylasMessageCreatedTruncated || event.Type == nylasMessageUpdatedTruncated
		return s.recordNylasMessage(ctx, &msg, truncated, updated)
	case nylasGrantExpired, nylasGrantDeleted:
		var grant struct {
			GrantID string `json:"grant_id"`
		}
		if err := json.Unmarshal(event.Data.Object, &grant); err != nil {
			return ierr.WithError(err).WithHint("Invalid Nylas grant payload").Mark(ierr.ErrValidation)
		}
		return s.markGrantDisconnected(ctx, grant.GrantID)
	}
	return nil
}

// recordNylasMessage stores a created message. An update matters only for a message reaching the mailbox's Sent folder,
// so other updates (read state, labels) are ignored.
func (s *reminderService) recordNylasMessage(ctx context.Context, msg *nylas.Message, truncated, updated bool) error {
	if msg.ID == "" || msg.GrantID == "" || msg.ThreadID == "" {
		return nil
	}
	match, err := s.findNylasThread(ctx, msg.GrantID, msg.ThreadID)
	if err == nil && match == nil {
		match, err = s.matchUnrecordedSend(ctx, msg.GrantID, msg.ThreadID)
	}
	if err != nil || match == nil {
		return err
	}
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, match.TenantID), match.EnvironmentID)
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return err
	}
	if updated && !claimsMailbox(msg, match.MailboxAddress) {
		// A send-as alias's message is the merchant's only once filed in Sent.
		if sent, err := client.IsSent(ctx, msg); err != nil || !sent {
			return err
		}
	}
	grantID := msg.GrantID
	// Webhooks carry no headers, so a message from anyone but the mailbox is read once more for the auto-reply check.
	fromOther := len(msg.From) == 0 || !strings.EqualFold(msg.From[0].Email, match.MailboxAddress)
	if truncated || msg.Body == "" || (fromOther && msg.Headers == nil) {
		if msg, err = client.GetMessage(ctx, grantID, msg.ID); err != nil {
			return err
		}
	}
	inv, err := s.InvoiceRepo.Get(ctx, match.EntityID)
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "dunning thread's invoice is gone, ignoring its message", "thread_id", match.ThreadID)
		return nil
	}
	if err != nil {
		return err
	}

	row := nylasMessageRow(match, inv.CustomerID, msg)
	if err := s.classifyNylasRow(ctx, client, msg, row, match); err != nil {
		return err
	}
	id, recorded, err := s.storeNylasMessage(ctx, row, grantID, match.MailboxAddress)
	if err != nil {
		return err
	}
	if recorded {
		s.Logger.Info(ctx, "dunning email recorded", "thread_id", match.ThreadID, "direction", row.Direction)
	}
	// Started after the commit, and again on a redelivery: a failed start is retried by Nylas, a started one is kept.
	customer := row.Direction == types.EmailDirectionInbound && !claimsMailbox(msg, match.MailboxAddress)
	if id != "" && customer && !row.IsAutoReply() {
		return startReplyTriage(ctx, s.ServiceParams, id)
	}
	return nil
}

// classifyNylasRow settles who wrote row. Anyone can forge From, and the merchant may send as an alias, so only the
// provider's Sent folder makes a message the merchant's: outbound, answering the customer. A copy claiming the mailbox
// outside Sent is stored inbound and leaves the reply state alone. Anyone else's message is checked for an auto-reply.
func (s *reminderService) classifyNylasRow(ctx context.Context, client *nylas.Client, msg *nylas.Message, row *emaillog.EmailLog,
	match *grantThreadMatch) error {
	sent, err := client.IsSent(ctx, msg)
	if err != nil {
		return err
	}
	if sent {
		asMailboxMessage(row, match.MailboxAddress)
		return nil
	}
	if claimsMailbox(msg, match.MailboxAddress) {
		s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.ThreadID)
		return nil
	}
	if autoreply.Detect(msg.MIMEHeader(), msg.Subject) {
		row.Metadata[emaillog.MetaAutoReply] = "true"
	}
	return nil
}

// storeNylasMessage records the message, read with grantID, in its thread and recomputes the thread's reply state. It
// returns the thread's row for the message ("" when skipped) and whether the message was new to the thread or newly
// known as sent. A message of a grant the mailbox no longer holds is skipped: the mailbox's shared lock keeps it from
// changing until the message is stored.
func (s *reminderService) storeNylasMessage(ctx context.Context, row *emaillog.EmailLog, grantID, mailbox string) (string, bool, error) {
	recorded, stored := false, ""
	threadID, providerMessageID, sentAt := lo.FromPtr(row.EmailThreadID), lo.FromPtr(row.ProviderMessageID), lo.FromPtr(row.SentAt)
	outbound := row.Direction == types.EmailDirectionOutbound
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		live, err := mailboxHoldsGrant(txCtx, s.ServiceParams, lo.FromPtr(row.ConnectionID), s.EncryptionService.Hash(grantID), false)
		if err != nil {
			return err
		}
		if !live {
			s.Logger.Info(txCtx, "mailbox no longer holds the message's grant, ignoring it", "thread_id", threadID)
			return nil
		}
		if err := lockThreadInvoice(txCtx, s.ServiceParams, threadID); err != nil {
			return err
		}
		id, isNew, err := recordThreadMessage(txCtx, s.ServiceParams, row)
		if err != nil {
			return err
		}
		recorded, stored = isNew, id
		if isNew {
			if err := touchThread(txCtx, s.ServiceParams, threadID, sentAt); err != nil {
				return err
			}
		}
		if id == "" {
			s.Logger.Info(txCtx, "provider message is already stored outside this thread, ignoring", "thread_id", threadID)
			return nil
		}
		if !recorded && outbound {
			// Seen before, outside Sent; now filed there, it is the merchant's answer after all.
			sentID, err := markMessageSent(txCtx, s.ServiceParams, threadID, providerMessageID, mailbox)
			if err != nil {
				return err
			}
			if sentID != "" {
				id, recorded = sentID, true
			}
		}
		if !recorded {
			return nil
		}
		if err := s.recordAutoReplySuggestion(txCtx, row, id); err != nil {
			return err
		}
		return s.applyMessageReplyState(txCtx, row, id, mailbox)
	})
	if err != nil {
		return "", false, err
	}
	return stored, recorded, nil
}

// applyMessageReplyState recomputes the thread's reply state for a message newly recorded as id, under the invoice's
// lock. A copy claiming the mailbox as sender, not filed in Sent, is inbound from mailbox, which the state ignores.
func (s *reminderService) applyMessageReplyState(ctx context.Context, row *emaillog.EmailLog, id, mailbox string) error {
	threadID := lo.FromPtr(row.EmailThreadID)
	if row.Direction == types.EmailDirectionOutbound {
		// The echo of a reply sent from the console cannot say which message it answered; the console's own recording
		// decides that under this lock, so the echo is held out of the state until superseded or released.
		held, err := consoleAnswerHeld(ctx, s.ServiceParams, threadID, mailbox)
		if err != nil {
			return err
		}
		if held {
			if err := setAnswerHeld(ctx, s.ServiceParams, threadID, id, true); err != nil {
				return err
			}
		}
	}
	return recomputeReplyState(ctx, s.ServiceParams, threadID, mailbox)
}

// recordAutoReplySuggestion settles an auto-reply recorded as id with a rules suggestion, so it never waits for a
// person or reaches Ferry. It runs only for a message new to its thread under the conversation lock, so a redelivery
// writes nothing; the unique (source message, type) index backs that.
func (s *reminderService) recordAutoReplySuggestion(ctx context.Context, row *emaillog.EmailLog, id string) error {
	if row.Direction != types.EmailDirectionInbound || !row.IsAutoReply() {
		return nil
	}
	return s.SuggestionRepo.Create(ctx, &suggestion.StoredSuggestion{
		ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixSuggestion),
		EnvironmentID:    types.GetEnvironmentID(ctx),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         row.EntityID,
		SourceEmailLogID: lo.ToPtr(id),
		SuggestionType:   types.SuggestionTypeReplyTriage,
		Source:           types.SuggestionSourceRules,
		Confidence:       100,
		Evidence:         &types.ReplyTriageEvidence{Reason: "rfc3834", QuoteStart: -1, QuoteEnd: -1, QuoteStartUTF16: -1, QuoteEndUTF16: -1},
		Payload: types.ReplyTriagePayload{Intent: types.ReplyIntentAutoReply, SuggestedAction: types.ReplyIntentAutoReply.SuggestedAction(),
			Extracted: types.ReplyTriageExtracted{Tranches: []types.PromiseTranche{}}},
		ReviewStatus: types.SuggestionStatusAutoApplied,
		BaseModel:    types.GetDefaultBaseModel(ctx),
	})
}

// nylasMessageRow is a provider message as its dunning thread stores it: the customer's, until shown otherwise.
func nylasMessageRow(match *grantThreadMatch, customerID string, msg *nylas.Message) *emaillog.EmailLog {
	from, fromName := "", ""
	if len(msg.From) > 0 {
		from, fromName = strings.ToLower(msg.From[0].Email), msg.From[0].Name
	}
	// Where the sender asked for answers: their Reply-To, else From.
	replyTo := from
	if len(msg.ReplyTo) > 0 && strings.TrimSpace(msg.ReplyTo[0].Email) != "" {
		replyTo = strings.ToLower(strings.TrimSpace(msg.ReplyTo[0].Email))
	}
	to := make([]string, 0, len(msg.To))
	for _, a := range msg.To {
		to = append(to, strings.ToLower(a.Email))
	}
	// The Date header is the sender's, so only a past date orders a message; a future one would outrank every later
	// exchange and pin the thread's reply state.
	sentAt := clock.Now()
	if sent := time.Unix(msg.Date, 0).UTC(); msg.Date > 0 && sent.Before(sentAt) {
		sentAt = sent
	}
	// The quoted history is dropped so the thread shows only what the sender wrote.
	reply, _ := nylas.SplitQuoted(nylas.HTMLToText(msg.Body))
	return &emaillog.EmailLog{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EntityType:        match.EntityType,
		EntityID:          match.EntityID,
		CustomerID:        customerID,
		TemplateKey:       types.EmailTemplateCustomerReply,
		Trigger:           types.EmailTriggerInbound,
		FromAddress:       from,
		ReplyTo:           replyTo,
		ToAddresses:       to,
		Subject:           msg.Subject,
		Provider:          types.EmailProviderNylas,
		ProviderMessageID: lo.ToPtr(msg.ID),
		DeliveryStatus:    types.EmailDeliveryStatusReceived,
		SentAt:            &sentAt,
		Direction:         types.EmailDirectionInbound,
		EmailThreadID:     lo.ToPtr(match.ThreadID),
		ConnectionID:      lo.ToPtr(match.ConnectionID),
		FromName:          lo.EmptyableToPtr(fromName),
		BodyText:          lo.EmptyableToPtr(reply),
		Metadata:          types.Metadata{},
	}
}

// claimsMailbox reports whether msg names mailbox as its sender.
func claimsMailbox(msg *nylas.Message, mailbox string) bool {
	return len(msg.From) > 0 && msg.From[0].Email != "" && strings.EqualFold(msg.From[0].Email, mailbox)
}

// asMailboxMessage makes a message one the merchant sent from the mailbox itself.
func asMailboxMessage(row *emaillog.EmailLog, mailbox string) {
	row.Direction = types.EmailDirectionOutbound
	row.TemplateKey = types.EmailTemplateMailboxMessage
	row.Trigger = types.EmailTriggerExternal
	row.DeliveryStatus = types.EmailDeliveryStatusSent
	row.ReplyTo = strings.ToLower(mailbox)
}

// findNylasThread finds the live dunning thread of a grant's provider thread, or nil when the message is not part
// of one. The grant is matched by its hash, since connections store the grant id encrypted.
func (s *reminderService) findNylasThread(ctx context.Context, grantID, providerThreadID string) (*grantThreadMatch, error) {
	mailboxes, err := grantHolders(ctx, s.ServiceParams, s.EncryptionService.Hash(grantID))
	if err != nil {
		return nil, err
	}
	matches, err := grantThreads(ctx, s.ServiceParams, mailboxes, providerThreadID)
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	// One mailbox connected in several environments shares its grant. A provider thread is only ever opened by one
	// send, so two matches mean the message cannot be placed safely: it is dropped rather than given to either.
	if len(matches) > 1 {
		s.Logger.Info(ctx, "nylas message matches threads in several environments, ignoring", "provider_thread_id", providerThreadID)
		return nil, nil
	}
	return matches[0], nil
}

// markGrantDisconnected flags the mailboxes of an expired or deleted grant so Settings asks to reconnect them,
// and reminders stop using them as the default sender. Every holder is tried; any failure is returned after, so Nylas
// redelivers and the holders already marked are left as they are.
func (s *reminderService) markGrantDisconnected(ctx context.Context, grantID string) error {
	if grantID == "" {
		return nil
	}
	grantHash := s.EncryptionService.Hash(grantID)
	holders, err := grantHolders(ctx, s.ServiceParams, grantHash)
	if err != nil {
		return err
	}
	var firstErr error
	for _, h := range holders {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, h.TenantID), h.EnvironmentID)
		err := s.DB.WithTx(envCtx, func(txCtx context.Context) error {
			return s.markConnectionDisconnected(txCtx, h.ID, grantHash)
		})
		if err == nil {
			continue
		}
		s.Logger.Error(envCtx, "could not mark a mailbox of an expired grant disconnected", "error", err, "connection_id", h.ID)
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// markConnectionDisconnected marks one mailbox as needing reauthorization, only while it still holds the grant the
// notification named. The row is locked and the grant re-checked first, so a reconnect that installed a new grant
// meanwhile is neither undone nor marked disconnected.
func (s *reminderService) markConnectionDisconnected(ctx context.Context, id, grantHash string) error {
	held, err := mailboxHoldsGrant(ctx, s.ServiceParams, id, grantHash, true)
	if err != nil || !held {
		return err
	}
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	// A mailbox being removed stays marked so; reauthorizing it is not offered.
	if mailboxStatus(conn) == types.MailboxStatusDisconnected {
		return nil
	}
	if err := patchMailboxMetadata(ctx, s.ServiceParams, conn, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)}, nil); err != nil {
		return err
	}
	s.Logger.Info(ctx, "mailbox grant disconnected", "connection_id", id)
	return nil
}

// consoleReplyWindow bounds how long a console reply counts as in flight; one stuck longer is treated as gone.
const consoleReplyWindow = 10 * time.Minute

// consoleAnswerHeld reports whether an outbound echo leaves the reply state alone: a console reply is still
// sending, or one that ended uncertain answered a message the customer has written after since.
func consoleAnswerHeld(ctx context.Context, p ServiceParams, threadID, mailbox string) (bool, error) {
	// A console reply is in flight while queued within the window; one whose send ended uncertain is not, as its echo
	// is the only confirmation it will get.
	inFlight, err := queuedConsoleReplies(ctx, p, threadID, consoleReplyWindow, false)
	if err != nil || len(inFlight) > 0 {
		return len(inFlight) > 0, err
	}
	uncertain, err := queuedConsoleReplies(ctx, p, threadID, consoleReplyWindow, true)
	if err != nil || len(uncertain) == 0 {
		return false, err
	}
	return inboundSince(ctx, p, threadID, lo.FromPtr(uncertain[0].AnsweredEmailLogID), mailbox)
}

// settleAnswerHeldForConsoleReply releases a mailbox answer held by console replies, then recomputes the reply state:
// the thread's newest message but recorded console replies, when outbound and recorded (or filed in Sent) after the
// first console reply of the chain, each queued within the window of the one before, was queued. A holder decides.
func settleAnswerHeldForConsoleReply(ctx context.Context, p ServiceParams, threadID, mailbox string, queuedAt time.Time) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, p, threadID); err != nil {
			return err
		}
		held, err := consoleAnswerHeld(txCtx, p, threadID, mailbox)
		if err != nil {
			return err
		}
		if !held {
			if err := releaseAnswerHeldForConsoleReply(txCtx, p, threadID, mailbox, queuedAt); err != nil {
				return err
			}
		}
		return recomputeReplyState(txCtx, p, threadID, mailbox)
	})
}

// releaseAnswerHeldForConsoleReply releases the thread's newest message but recorded console replies when it is a
// mailbox answer recorded once the chain of console replies ending at queuedAt began.
func releaseAnswerHeldForConsoleReply(ctx context.Context, p ServiceParams, threadID, mailbox string, queuedAt time.Time) error {
	latest, err := latestUnrecordedMessage(ctx, p, threadID, mailbox, queuedAt, consoleReplyWindow)
	if err != nil {
		return err
	}
	if latest == nil || latest.direction != types.EmailDirectionOutbound || !latest.afterChain {
		return nil
	}
	return setAnswerHeld(ctx, p, threadID, latest.id, false)
}
