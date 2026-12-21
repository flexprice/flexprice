package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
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

// threadMatch is the dunning thread a Nylas message belongs to, found across tenants by grant and provider thread.
type threadMatch struct {
	threadID       string
	tenantID       string
	environmentID  string
	connectionID   string
	mailboxAddress string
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

// recordNylasMessage stores a created message. An update matters only for the mailbox's own message reaching Sent,
// so updates to other messages (read state, labels) are ignored before any provider call.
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
	if updated && (len(msg.From) == 0 || !strings.EqualFold(msg.From[0].Email, match.mailboxAddress)) {
		return nil
	}
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, match.tenantID), match.environmentID)
	client, err := nylasClient(s.ServiceParams)
	if err != nil {
		return err
	}
	if truncated || msg.Body == "" {
		if msg, err = client.GetMessage(ctx, msg.GrantID, msg.ID); err != nil {
			return err
		}
	}

	row := nylasMessageRow(match.threadID, msg)
	// From names the mailbox for the merchant's own messages, but anyone can forge it. Only a message the provider
	// filed as sent is the merchant's: it is outbound and answers the customer. Until then it is stored inbound and leaves
	// the reply state alone, so the console never shows a forged message as the merchant's.
	fromMailbox := row.FromAddress != "" && strings.EqualFold(row.FromAddress, match.mailboxAddress)
	if fromMailbox {
		sent, err := client.IsSent(ctx, msg)
		if err != nil {
			return err
		}
		if sent {
			row.Direction = "outbound"
		}
	}
	if fromMailbox && row.Direction == "inbound" {
		s.Logger.Info(ctx, "message claims the mailbox as sender but is not in its Sent folder", "thread_id", match.threadID)
	}
	recorded, err := s.storeNylasMessage(ctx, row, match.mailboxAddress, !fromMailbox || row.Direction == "outbound")
	if err != nil {
		return err
	}
	if recorded {
		s.Logger.Info(ctx, "dunning email recorded", "thread_id", match.threadID, "direction", row.Direction)
	}
	return nil
}

// storeNylasMessage records the message in its thread and, when it may move the reply state, sets it.
// It reports whether the message was new to the thread or newly known as sent.
func (s *reminderService) storeNylasMessage(ctx context.Context, row emailMessageRow, mailbox string, updatesReplyState bool) (bool, error) {
	recorded := false
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, s.ServiceParams, row.ThreadID); err != nil {
			return err
		}
		var err error
		if _, recorded, err = insertEmailMessage(txCtx, s.ServiceParams, row); err != nil {
			return err
		}
		if !recorded && row.Direction == "outbound" {
			// Seen before, outside Sent; now filed there, it is the merchant's answer after all.
			if recorded, err = markMessageSent(txCtx, s.ServiceParams, row, mailbox); err != nil {
				return err
			}
		}
		if !recorded || !updatesReplyState {
			return nil
		}
		if row.Direction == "outbound" {
			// The echo of a reply sent from the console cannot say which message it answered; the console's own
			// recording decides that under this lock (inboundSince), so the echo leaves the state alone meanwhile.
			held, err := consoleAnswerHeld(txCtx, s.ServiceParams, row.ThreadID, mailbox)
			if err != nil || held {
				return err
			}
		}
		if err := setThreadReplyState(txCtx, s.ServiceParams, row.ThreadID, row.Direction == "inbound", row.SentAt); err != nil {
			return err
		}
		if row.Direction == "inbound" {
			return reopenAfterConsoleAnswer(txCtx, s.ServiceParams, row.ThreadID, row.ProviderMessageID)
		}
		return nil
	})
	return recorded, err
}

// emailMetaAnsweredMessage is the provider id of the customer message a console reply answered.
const emailMetaAnsweredMessage = "answered_message_id"

// reopenAfterConsoleAnswer puts the thread back in Replies when its latest exchange is a console reply (its log's
// sent_at, which the echo's row may not share) and the customer message was written after the one it answered.
// The answered message may be our own; a same-second tie goes by recording order.
func reopenAfterConsoleAnswer(ctx context.Context, p ServiceParams, threadID, providerMessageID string) error {
	if _, err := p.DB.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads t SET customer_replied = true, updated_at = now()
		WHERE t.id = $1 AND t.tenant_id = $2 AND t.environment_id = $3 AND NOT t.customer_replied
		  AND EXISTS (
			SELECT 1 FROM email_logs l
			JOIN email_messages a ON a.thread_id = t.id AND a.provider_message_id = l.metadata->>'`+emailMetaAnsweredMessage+`'
			JOIN email_messages n ON n.thread_id = t.id AND n.direction = 'inbound' AND n.provider_message_id = $4
			WHERE l.tenant_id = t.tenant_id AND l.environment_id = t.environment_id AND l.entity_type = 'invoice'
			  AND l.entity_id = t.invoice_id AND l.template_key = 'dunning_reply'
			  AND l.metadata->>'thread_id' = t.id AND l.sent_at = t.last_exchange_at
			  AND (a.sent_at < n.sent_at OR (a.sent_at = n.sent_at AND a.created_at < n.created_at)))`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), providerMessageID); err != nil {
		return ierr.WithError(err).WithHint("Failed to update the email thread").Mark(ierr.ErrDatabase)
	}
	return nil
}

// nylasMessageRow is a provider message as a dunning thread stores it, inbound until shown otherwise.
func nylasMessageRow(threadID string, msg *nylas.Message) emailMessageRow {
	from, fromName := "", ""
	if len(msg.From) > 0 {
		from, fromName = strings.ToLower(msg.From[0].Email), msg.From[0].Name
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
	reply, quoted := nylas.SplitQuoted(nylas.HTMLToText(msg.Body))
	return emailMessageRow{
		ThreadID: threadID, Direction: "inbound", ProviderMessageID: msg.ID,
		FromAddress: from, FromName: fromName, ToAddresses: to, Subject: msg.Subject,
		BodyText: reply, BodyHTML: msg.Body, QuotedText: quoted, SentAt: sentAt,
	}
}

// markMessageSent turns a stored inbound message from the mailbox into an outbound one, once its provider filed it
// as sent. It reports whether a row changed, so the reply state moves only on the first such update.
func markMessageSent(ctx context.Context, p ServiceParams, row emailMessageRow, mailbox string) (bool, error) {
	res, err := p.DB.Writer(ctx).ExecContext(ctx, `
		UPDATE email_messages SET direction = 'outbound', updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND environment_id = $2 AND thread_id = $3 AND provider_message_id = $4
		  AND direction = 'inbound' AND lower(from_address) = lower($5)`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), row.ThreadID, row.ProviderMessageID, mailbox)
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to update the email message").Mark(ierr.ErrDatabase)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to update the email message").Mark(ierr.ErrDatabase)
	}
	return n > 0, nil
}

// findNylasThread finds the live dunning thread of a grant's provider thread, or nil when the message is not part
// of one. The grant is matched by its hash, since connections store the grant id encrypted.
// It reads the writer: a thread committed moments ago may not have reached a replica yet.
func (s *reminderService) findNylasThread(ctx context.Context, grantID, providerThreadID string) (*threadMatch, error) {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT t.id, t.tenant_id, t.environment_id, c.id, coalesce(c.metadata->>'email_address', '')
		FROM email_threads t
		JOIN connections c ON c.id = t.connection_id AND c.tenant_id = t.tenant_id AND c.environment_id = t.environment_id
		WHERE t.provider = 'nylas' AND t.provider_thread_id = $1 AND t.status = 'published'
		  AND c.provider_type = 'nylas' AND c.status = 'published' AND c.metadata->>'grant_hash' = $2
		LIMIT 2`,
		providerThreadID, s.EncryptionService.Hash(grantID))
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil && err != sql.ErrNoRows {
			return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
		}
		return nil, nil
	}
	var m threadMatch
	if err := rows.Scan(&m.threadID, &m.tenantID, &m.environmentID, &m.connectionID, &m.mailboxAddress); err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to match the email thread").Mark(ierr.ErrDatabase)
	}
	// One mailbox connected in several environments shares its grant. A provider thread is only ever opened by one
	// send, so two matches mean the message cannot be placed safely: it is dropped rather than given to either.
	if rows.Next() {
		s.Logger.Info(ctx, "nylas message matches threads in several environments, ignoring", "provider_thread_id", providerThreadID)
		return nil, nil
	}
	return &m, rows.Err()
}

// markGrantDisconnected flags the mailboxes of an expired or deleted grant so Settings asks to reconnect them,
// and reminders stop using them as the default sender.
func (s *reminderService) markGrantDisconnected(ctx context.Context, grantID string) error {
	if grantID == "" {
		return nil
	}
	grantHash := s.EncryptionService.Hash(grantID)
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT id, tenant_id, environment_id FROM connections
		WHERE provider_type = 'nylas' AND status = 'published' AND metadata->>'grant_hash' = $1`, grantHash)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
	}
	type ref struct{ id, tenantID, environmentID string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.tenantID, &r.environmentID); err != nil {
			rows.Close()
			return ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ierr.WithError(err).WithHint("Failed to find the mailbox").Mark(ierr.ErrDatabase)
	}
	for _, r := range refs {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, r.tenantID), r.environmentID)
		if err := s.DB.WithTx(envCtx, func(txCtx context.Context) error {
			return s.markConnectionDisconnected(txCtx, r.id, grantHash)
		}); err != nil {
			return err
		}
	}
	return nil
}

// markConnectionDisconnected marks one mailbox as needing reauthorization, only while it still holds the grant the
// notification named. The row is locked and the grant re-checked first, so a reconnect that installed a new grant
// meanwhile is neither undone nor marked disconnected.
func (s *reminderService) markConnectionDisconnected(ctx context.Context, id, grantHash string) error {
	rows, err := s.DB.Writer(ctx).QueryContext(ctx, `
		SELECT 1 FROM connections
		WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND status = 'published' AND metadata->>'grant_hash' = $4
		FOR UPDATE`, id, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), grantHash)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the mailbox").Mark(ierr.ErrDatabase)
	}
	held := rows.Next()
	rows.Close()
	if err := rows.Err(); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the mailbox").Mark(ierr.ErrDatabase)
	}
	if !held {
		return nil
	}
	conn, err := s.ConnectionRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := s.ConnectionRepo.PatchMetadata(ctx, conn, map[string]interface{}{"sender_status": "reauth_required"}, nil); err != nil {
		return err
	}
	s.Logger.Info(ctx, "mailbox grant disconnected", "connection_id", id)
	return nil
}

// consoleReplyWindow bounds how long a console reply counts as in flight; one stuck longer is treated as gone.
const consoleReplyWindow = 10 * time.Minute

// consoleReplyInFlight reports whether a reply to the thread was sent from the console and not yet recorded. One
// whose send finished uncertain is not in flight: its echo is the only confirmation it will get.
func consoleReplyInFlight(ctx context.Context, p ServiceParams, threadID string) (bool, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM email_logs l JOIN email_threads t
			  ON t.id = $3 AND t.tenant_id = l.tenant_id AND t.environment_id = l.environment_id
			WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.entity_type = 'invoice' AND l.entity_id = t.invoice_id
			  AND l.template_key = 'dunning_reply' AND l.delivery_status = 'queued' AND l.status = 'published'
			  AND l.metadata->>'thread_id' = $3 AND l.created_at > now() - make_interval(secs => $4)
			  AND l.metadata->>'`+emailMetaSendUncertain+`' IS DISTINCT FROM 'true')`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, consoleReplyWindow.Seconds())
	if err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check for a reply being sent").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	var inFlight bool
	if rows.Next() {
		if err := rows.Scan(&inFlight); err != nil {
			return false, ierr.WithError(err).WithHint("Failed to check for a reply being sent").Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		return false, ierr.WithError(err).WithHint("Failed to check for a reply being sent").Mark(ierr.ErrDatabase)
	}
	return inFlight, nil
}

// consoleAnswerHeld reports whether an outbound echo leaves the reply state alone: a console reply is still
// sending, or one that ended uncertain answered a message the customer has written after since.
func consoleAnswerHeld(ctx context.Context, p ServiceParams, threadID, mailbox string) (bool, error) {
	inFlight, err := consoleReplyInFlight(ctx, p, threadID)
	if err != nil || inFlight {
		return inFlight, err
	}
	answered, uncertain, err := uncertainConsoleAnswer(ctx, p, threadID)
	if err != nil || !uncertain {
		return false, err
	}
	return inboundSince(ctx, p, threadID, answered, mailbox)
}

// uncertainConsoleAnswer returns the message answered by the thread's latest console reply whose send ended
// uncertain within the console reply window, and whether there is one.
func uncertainConsoleAnswer(ctx context.Context, p ServiceParams, threadID string) (string, bool, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		SELECT COALESCE(l.metadata->>'`+emailMetaAnsweredMessage+`', '') FROM email_logs l JOIN email_threads t
		  ON t.id = $3 AND t.tenant_id = l.tenant_id AND t.environment_id = l.environment_id
		WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.entity_type = 'invoice' AND l.entity_id = t.invoice_id
		  AND l.template_key = 'dunning_reply' AND l.delivery_status = 'queued' AND l.status = 'published'
		  AND l.metadata->>'thread_id' = $3 AND l.created_at > now() - make_interval(secs => $4)
		  AND l.metadata->>'`+emailMetaSendUncertain+`' = 'true'
		ORDER BY l.created_at DESC LIMIT 1`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, consoleReplyWindow.Seconds())
	if err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to check for an uncertain reply").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	answered, found := "", false
	if rows.Next() {
		if err := rows.Scan(&answered); err != nil {
			return "", false, ierr.WithError(err).WithHint("Failed to check for an uncertain reply").Mark(ierr.ErrDatabase)
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to check for an uncertain reply").Mark(ierr.ErrDatabase)
	}
	return answered, found, nil
}

// settleAnswerHeldForConsoleReply applies a mailbox answer held by console replies: the thread's newest message but
// recorded console replies, which set the state themselves, when outbound and recorded (or filed in Sent) after the
// first console reply of the chain, each queued within the window of the one before, was queued. A holder decides.
func settleAnswerHeldForConsoleReply(ctx context.Context, p ServiceParams, threadID, mailbox string, queuedAt time.Time) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := lockThreadInvoice(txCtx, p, threadID); err != nil {
			return err
		}
		if held, err := consoleAnswerHeld(txCtx, p, threadID, mailbox); err != nil || held {
			return err
		}
		rows, err := p.DB.Writer(txCtx).QueryContext(txCtx, `
			WITH RECURSIVE holders(at) AS (
				SELECT $4::timestamptz
				UNION
				SELECT l.created_at FROM email_logs l JOIN holders h
				  ON l.created_at >= h.at - make_interval(secs => $5) AND l.created_at < h.at
				WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.template_key = 'dunning_reply' AND l.status = 'published'
				  AND l.delivery_status IN ('queued', 'sent', 'failed') AND l.metadata->>'thread_id' = $3)
			SELECT m.direction, m.sent_at, GREATEST(m.created_at, m.updated_at) >= (SELECT MIN(at) FROM holders)
			FROM email_messages m
			WHERE m.tenant_id = $1 AND m.environment_id = $2 AND m.thread_id = $3 AND m.status = 'published' AND m.sent_at IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM email_logs r
				WHERE r.tenant_id = $1 AND r.environment_id = $2 AND r.template_key = 'dunning_reply' AND r.status = 'published'
				  AND r.delivery_status = 'sent' AND r.metadata->>'thread_id' = $3 AND r.metadata->>'email_message_id' = m.id)
			ORDER BY m.sent_at DESC, m.created_at DESC LIMIT 1`,
			types.GetTenantID(txCtx), types.GetEnvironmentID(txCtx), threadID, queuedAt, consoleReplyWindow.Seconds())
		if err != nil {
			return ierr.WithError(err).WithHint("Failed to read the email thread").Mark(ierr.ErrDatabase)
		}
		defer rows.Close()
		var direction string
		var sentAt time.Time
		var held bool
		if rows.Next() {
			if err := rows.Scan(&direction, &sentAt, &held); err != nil {
				return ierr.WithError(err).WithHint("Failed to read the email thread").Mark(ierr.ErrDatabase)
			}
		}
		if err := rows.Err(); err != nil {
			return ierr.WithError(err).WithHint("Failed to read the email thread").Mark(ierr.ErrDatabase)
		}
		rows.Close()
		if direction != "outbound" || !held {
			return nil
		}
		return setThreadReplyState(txCtx, p, threadID, false, sentAt)
	})
}
