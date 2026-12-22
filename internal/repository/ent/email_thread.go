package ent

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/emailmessage"
	domainEmailLog "github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// Most queries here are raw SQL: partial-index upserts, jsonb fields, LATERAL joins and recursive CTEs that ent cannot
// express. Every query runs on the caller's transaction through Reader/Writer.

type emailThreadRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewEmailThreadRepository(client postgres.IClient, log *logger.Logger) emailthread.Repository {
	return &emailThreadRepository{client: client, log: log}
}

func (r *emailThreadRepository) UpsertForProviderThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	span := StartRepositorySpan(ctx, "email_thread", "upsert_email_thread", map[string]interface{}{"entity_type": t.EntityType, "entity_id": t.EntityID})
	defer FinishSpan(span)

	at := lo.FromPtr(t.LastMessageAt)
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, connection_id, provider,
		                           provider_thread_id, subject, last_message_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'nylas', $7, $8, $9, $9, $9)
		ON CONFLICT (tenant_id, environment_id, connection_id, provider_thread_id)
		  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text)
		DO UPDATE SET last_message_at = GREATEST(email_threads.last_message_at, EXCLUDED.last_message_at), updated_at = EXCLUDED.updated_at
		RETURNING id`,
		t.ID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx),
		t.EntityType, t.EntityID, lo.FromPtr(t.ConnectionID), t.ProviderThreadID, lo.FromPtr(t.Subject), at)
	if err != nil {
		SetSpanError(span, err)
		return "", dbError(err, "Failed to record the email thread")
	}
	id, err := scanOneString(rows, "Failed to record the email thread")
	if err != nil {
		SetSpanError(span, err)
		return "", err
	}
	SetSpanSuccess(span)
	return id, nil
}

func (r *emailThreadRepository) RecordMessage(ctx context.Context, m *emailthread.EmailMessage) (string, bool, error) {
	span := StartRepositorySpan(ctx, "email_thread", "record_email_message", map[string]interface{}{"thread_id": m.ThreadID})
	defer FinishSpan(span)

	id, recorded, err := r.recordMessage(ctx, m)
	if err != nil {
		SetSpanError(span, err)
		return "", false, err
	}
	SetSpanSuccess(span)
	return id, recorded, nil
}

func (r *emailThreadRepository) recordMessage(ctx context.Context, m *emailthread.EmailMessage) (string, bool, error) {
	if existing, err := r.existingMessage(ctx, m.ThreadID, m.ProviderMessageID); err == nil {
		return existing, false, nil
	} else if !ierr.IsNotFound(err) {
		return "", false, err
	}

	to, err := json.Marshal(m.ToAddresses)
	if err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to record the email message").Mark(ierr.ErrValidation)
	}
	var headers []byte
	if len(m.Headers) > 0 {
		if headers, err = json.Marshal(m.Headers); err != nil {
			return "", false, ierr.WithError(err).WithHint("Failed to record the email message").Mark(ierr.ErrValidation)
		}
	}
	db := r.client.Writer(ctx)
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	res, err := db.ExecContext(ctx, `
		INSERT INTO email_messages (id, tenant_id, environment_id, thread_id, direction, provider, provider_message_id,
		                            from_address, to_addresses, subject, body_text, body_html, quoted_text, sent_at, headers,
		                            created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'nylas', NULLIF($6, ''), $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, ''), $13,
		        $14::jsonb, clock_timestamp(), clock_timestamp())
		ON CONFLICT DO NOTHING`,
		m.ID, tenantID, envID, m.ThreadID, m.Direction, m.ProviderMessageID,
		strings.ToLower(m.FromAddress), to, m.Subject, m.BodyText, m.BodyHTML, m.QuotedText, lo.FromPtr(m.SentAt), nullableJSON(headers))
	if err != nil {
		return "", false, dbError(err, "Failed to record the email message")
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A concurrent insert of the same provider message won; report the row it wrote.
		existing, err := r.existingMessage(ctx, m.ThreadID, m.ProviderMessageID)
		if err != nil && !ierr.IsNotFound(err) {
			return "", false, err
		}
		return existing, false, nil
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE email_threads SET last_message_at = GREATEST(last_message_at, $1), updated_at = now()
		WHERE id = $2 AND tenant_id = $3 AND environment_id = $4`,
		lo.FromPtr(m.SentAt), m.ThreadID, tenantID, envID); err != nil {
		return "", false, dbError(err, "Failed to update the email thread")
	}
	return m.ID, true, nil
}

// existingMessage returns the id of the thread's message with the provider id, or ErrNotFound.
func (r *emailThreadRepository) existingMessage(ctx context.Context, threadID, providerMessageID string) (string, error) {
	if providerMessageID == "" {
		return "", ierr.NewError("no provider message").Mark(ierr.ErrNotFound)
	}
	rows, err := r.client.Writer(ctx).QueryContext(ctx,
		`SELECT id FROM email_messages WHERE tenant_id = $1 AND environment_id = $2 AND thread_id = $3 AND provider_message_id = $4 LIMIT 1`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, providerMessageID)
	if err != nil {
		return "", dbError(err, "Failed to read email messages")
	}
	return scanOneString(rows, "Failed to read email messages")
}

func (r *emailThreadRepository) GetInvoiceID(ctx context.Context, threadID string) (string, error) {
	span := StartRepositorySpan(ctx, "email_thread", "get_email_thread_invoice_id", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx,
		`SELECT entity_id FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 AND entity_type = $4`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.SystemEntityTypeInvoice)
	if err != nil {
		SetSpanError(span, err)
		return "", dbError(err, "Failed to read the email thread")
	}
	invoiceID, err := scanOneString(rows, "Failed to read the email thread")
	if err != nil {
		SetSpanError(span, err)
		return "", err
	}
	SetSpanSuccess(span)
	return invoiceID, nil
}

func (r *emailThreadRepository) SetReplyState(ctx context.Context, threadID string, awaitingReply bool, at time.Time) error {
	span := StartRepositorySpan(ctx, "email_thread", "set_email_thread_reply_state", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	if _, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads SET awaiting_reply = $1, last_exchange_at = $2, updated_at = now()
		WHERE id = $3 AND tenant_id = $4 AND environment_id = $5
		  AND (last_exchange_at IS NULL OR last_exchange_at <= $2)`,
		awaitingReply, at, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)); err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email thread")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) ListByInvoice(ctx context.Context, invoiceID string) ([]*emailthread.ThreadWithMessages, error) {
	span := StartRepositorySpan(ctx, "email_thread", "list_email_threads_by_invoice", map[string]interface{}{"invoice_id": invoiceID})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, `
		SELECT t.id, t.provider, t.subject, t.thread_status, t.last_message_at,
		       m.id, m.direction, m.from_address, m.headers, m.to_addresses, m.subject, m.body_text, m.quoted_text, m.sent_at
		FROM email_threads t
	LEFT JOIN email_messages m ON m.thread_id = t.id AND m.status = 'published'
	WHERE t.entity_type = $4 AND t.entity_id = $1 AND t.tenant_id = $2 AND t.environment_id = $3
	  AND t.status = 'published'
	ORDER BY t.last_message_at DESC NULLS LAST, m.sent_at ASC NULLS LAST, m.created_at ASC`,
		invoiceID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.SystemEntityTypeInvoice)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to list email threads")
	}
	threads, err := scanThreadsWithMessages(rows)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	SetSpanSuccess(span)
	return threads, nil
}

// scanThreadsWithMessages groups the joined rows by thread, keeping the query's order.
func scanThreadsWithMessages(rows *sql.Rows) ([]*emailthread.ThreadWithMessages, error) {
	threads := []*emailthread.ThreadWithMessages{}
	byID := map[string]*emailthread.ThreadWithMessages{}
	err := scanRows(rows, func() error {
		var t emailthread.EmailThread
		var subject, messageID, direction, fromAddress, messageSubject, bodyText, quotedText sql.NullString
		var lastMessageAt, sentAt sql.NullTime
		var headers, toAddresses []byte
		if err := rows.Scan(&t.ID, &t.Provider, &subject, &t.ThreadStatus, &lastMessageAt,
			&messageID, &direction, &fromAddress, &headers, &toAddresses, &messageSubject, &bodyText, &quotedText, &sentAt); err != nil {
			return dbError(err, "Failed to read email threads")
		}
		entry, ok := byID[t.ID]
		if !ok {
			t.Subject, t.LastMessageAt = nullString(subject), nullTime(lastMessageAt)
			entry = &emailthread.ThreadWithMessages{Thread: &t, Messages: []*emailthread.EmailMessage{}}
			byID[t.ID] = entry
			threads = append(threads, entry)
		}
		if !messageID.Valid {
			return nil
		}
		m := &emailthread.EmailMessage{
			ID: messageID.String, ThreadID: t.ID, Direction: direction.String, FromAddress: fromAddress.String,
			Subject: messageSubject.String, BodyText: bodyText.String, QuotedText: quotedText.String, SentAt: nullTime(sentAt),
		}
		if len(toAddresses) > 0 {
			if err := json.Unmarshal(toAddresses, &m.ToAddresses); err != nil {
				return dbError(err, "Failed to read email message recipients")
			}
		}
		if len(headers) > 0 {
			if err := json.Unmarshal(headers, &m.Headers); err != nil {
				return dbError(err, "Failed to read email message attachments")
			}
		}
		entry.Messages = append(entry.Messages, m)
		return nil
	})
	if err != nil {
		if ierr.IsDatabase(err) {
			return nil, err
		}
		return nil, dbError(err, "Failed to list email threads")
	}
	return threads, nil
}

func (r *emailThreadRepository) GetMessage(ctx context.Context, id string) (*emailthread.EmailMessage, error) {
	span := StartRepositorySpan(ctx, "email_thread", "get_email_message", map[string]interface{}{"email_message_id": id})
	defer FinishSpan(span)

	m, err := r.client.Writer(ctx).EmailMessage.Query().
		Where(
			emailmessage.ID(id),
			emailmessage.TenantID(types.GetTenantID(ctx)),
			emailmessage.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("The email message was not found").
				WithReportableDetails(map[string]interface{}{"email_message_id": id}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to read the sent reply").
			WithReportableDetails(map[string]interface{}{"email_message_id": id}).
			Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return emailthread.MessageFromEnt(m), nil
}

func (r *emailThreadRepository) GetReplyTarget(ctx context.Context, invoiceID, threadID string) (*emailthread.ReplyTarget, error) {
	span := StartRepositorySpan(ctx, "email_thread", "get_email_thread_reply_target", map[string]interface{}{"invoice_id": invoiceID, "thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, `
		SELECT t.connection_id, t.provider_thread_id, t.subject, m.provider_message_id, m.direction, m.from_address, m.to_addresses
		FROM email_threads t
		LEFT JOIN connections mb ON mb.id = t.connection_id AND mb.tenant_id = t.tenant_id AND mb.environment_id = t.environment_id
		-- The reply answers the latest message, skipping one that claims the mailbox as sender without having been
		-- sent by it: its recipients were chosen by whoever forged it.
		JOIN LATERAL (SELECT provider_message_id, direction, from_address, to_addresses FROM email_messages
		             WHERE thread_id = t.id AND status = 'published'
		               AND NOT (direction = 'inbound' AND lower(from_address) = lower(coalesce(mb.metadata->>'email_address', '')))
		             ORDER BY sent_at DESC NULLS LAST, created_at DESC LIMIT 1) m ON TRUE
		WHERE t.entity_type = $5 AND t.entity_id = $1 AND t.id = $2 AND t.tenant_id = $3 AND t.environment_id = $4
		  AND t.status = 'published'`,
		invoiceID, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.SystemEntityTypeInvoice)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Could not load the email thread")
	}
	target, err := scanReplyTarget(rows, invoiceID, threadID)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	SetSpanSuccess(span)
	return target, nil
}

func scanReplyTarget(rows *sql.Rows, invoiceID, threadID string) (*emailthread.ReplyTarget, error) {
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, dbError(err, "Could not load the email thread")
		}
		return nil, ierr.NewError("email thread not found").WithHint("This invoice has no matching email thread").Mark(ierr.ErrNotFound)
	}
	t := &emailthread.EmailThread{ID: threadID, EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID}
	var connectionID, subject, providerMessageID, direction, fromAddress sql.NullString
	var toRaw []byte
	if err := rows.Scan(&connectionID, &t.ProviderThreadID, &subject, &providerMessageID, &direction, &fromAddress, &toRaw); err != nil {
		return nil, dbError(err, "Could not load the email thread")
	}
	t.ConnectionID, t.Subject = nullString(connectionID), nullString(subject)
	m := &emailthread.EmailMessage{
		ThreadID: threadID, ProviderMessageID: providerMessageID.String, Direction: direction.String, FromAddress: fromAddress.String,
	}
	// Unreadable recipients read as none; the reply then goes to the sender.
	if json.Unmarshal(toRaw, &m.ToAddresses) != nil {
		m.ToAddresses = nil
	}
	return &emailthread.ReplyTarget{Thread: t, Message: m}, nil
}

func (r *emailThreadRepository) InboundSince(ctx context.Context, threadID, answered, mailbox string) (bool, error) {
	span := StartRepositorySpan(ctx, "email_thread", "inbound_since", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	// Ordered by when a message was written, as GetReplyTarget picks the answered one; a tie goes by recording order.
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		WITH answered AS (
			SELECT COALESCE(a.sent_at, '-infinity') AS sent_at, a.created_at FROM email_messages a
			WHERE a.tenant_id = $1 AND a.environment_id = $2 AND a.thread_id = $3 AND a.provider_message_id = $4
			LIMIT 1)
		SELECT EXISTS (
			SELECT 1 FROM email_messages n
			WHERE n.tenant_id = $1 AND n.environment_id = $2 AND n.thread_id = $3 AND n.status = 'published'
			  AND n.direction = 'inbound' AND lower(n.from_address) <> lower($5)
			  AND NOT EXISTS (SELECT 1 FROM answered a
				WHERE (COALESCE(n.sent_at, '-infinity'), n.created_at) <= (a.sent_at, a.created_at)))`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, answered, mailbox)
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to check the email thread for newer replies")
	}
	newer, err := scanOneBool(rows, "Failed to check the email thread for newer replies")
	if err != nil {
		SetSpanError(span, err)
		return false, err
	}
	SetSpanSuccess(span)
	return newer, nil
}

func (r *emailThreadRepository) MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error) {
	span := StartRepositorySpan(ctx, "email_thread", "mark_email_message_sent", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_messages SET direction = 'outbound', updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND environment_id = $2 AND thread_id = $3 AND provider_message_id = $4
		  AND direction = 'inbound' AND lower(from_address) = lower($5)`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, providerMessageID, mailbox)
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to update the email message")
	}
	n, err := res.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return false, dbError(err, "Failed to update the email message")
	}
	SetSpanSuccess(span)
	return n > 0, nil
}

// ReopenAfterConsoleAnswer reads the console reply's email log, but it writes email_threads, so it lives here.
func (r *emailThreadRepository) ReopenAfterConsoleAnswer(ctx context.Context, threadID, providerMessageID string) error {
	span := StartRepositorySpan(ctx, "email_thread", "reopen_email_thread_after_console_answer", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	// The latest exchange is a console reply when its log's sent_at matches; a same-second tie goes by recording order.
	if _, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads t SET awaiting_reply = true, updated_at = now()
		WHERE t.id = $1 AND t.tenant_id = $2 AND t.environment_id = $3 AND NOT t.awaiting_reply
		  AND EXISTS (
			SELECT 1 FROM email_logs l
			JOIN email_messages a ON a.thread_id = t.id AND a.provider_message_id = l.metadata->>'`+domainEmailLog.MetaAnsweredMessage+`'
			JOIN email_messages n ON n.thread_id = t.id AND n.direction = 'inbound' AND n.provider_message_id = $4
			WHERE l.tenant_id = t.tenant_id AND l.environment_id = t.environment_id AND l.entity_type = 'invoice'
			  AND t.entity_type = 'invoice' AND l.entity_id = t.entity_id AND l.template_key = 'dunning_reply'
			  AND l.metadata->>'thread_id' = t.id AND l.sent_at = t.last_exchange_at
			  AND (a.sent_at < n.sent_at OR (a.sent_at = n.sent_at AND a.created_at < n.created_at)))`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), providerMessageID); err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email thread")
	}
	SetSpanSuccess(span)
	return nil
}

// FindByGrant is a cross-tenant read: a Nylas notification names only the grant, so the tenant comes from the match.
func (r *emailThreadRepository) FindByGrant(ctx context.Context, grantHash, providerThreadID string) ([]*emailthread.GrantThreadMatch, error) {
	span := StartRepositorySpan(ctx, "email_thread", "find_email_threads_by_grant", map[string]interface{}{"provider_thread_id": providerThreadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT t.id, t.tenant_id, t.environment_id, c.id, coalesce(c.metadata->>'email_address', '')
		FROM email_threads t
		JOIN connections c ON c.id = t.connection_id AND c.tenant_id = t.tenant_id AND c.environment_id = t.environment_id
		WHERE t.provider = 'nylas' AND t.provider_thread_id = $1 AND t.status = 'published'
		  AND c.provider_type = 'nylas' AND c.status = 'published' AND c.metadata->>'grant_hash' = $2
		LIMIT 2`,
		providerThreadID, grantHash)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to match the email thread")
	}
	var matches []*emailthread.GrantThreadMatch
	err = scanRows(rows, func() error {
		var m emailthread.GrantThreadMatch
		if err := rows.Scan(&m.ThreadID, &m.TenantID, &m.EnvironmentID, &m.ConnectionID, &m.MailboxAddress); err != nil {
			return err
		}
		matches = append(matches, &m)
		return nil
	})
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to match the email thread")
	}
	SetSpanSuccess(span)
	return matches, nil
}

// UnmatchedGrantThread is a cross-tenant read for the same reason as FindByGrant, and one snapshot so a send committing
// in between cannot hide; it lives here because it places a provider thread. Each lookup is tenant-scoped through the
// grant's connections and served by a partial index, so ordinary mail never scans.
func (r *emailThreadRepository) UnmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*emailthread.UnmatchedGrantThread, error) {
	span := StartRepositorySpan(ctx, "email_thread", "unmatched_grant_thread", map[string]interface{}{"provider_thread_id": providerThreadID})
	defer FinishSpan(span)

	state, err := r.unmatchedGrantThread(ctx, grantHash, providerThreadID)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	SetSpanSuccess(span)
	return state, nil
}

func (r *emailThreadRepository) unmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*emailthread.UnmatchedGrantThread, error) {
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		WITH conns AS (
			SELECT id, tenant_id, environment_id FROM connections
			WHERE provider_type = 'nylas' AND status = 'published' AND metadata->>'grant_hash' = $2
		)
		SELECT
			EXISTS (
				SELECT 1 FROM email_threads t JOIN conns c
				  ON t.tenant_id = c.tenant_id AND t.environment_id = c.environment_id AND t.connection_id = c.id
				WHERE t.provider = 'nylas' AND t.provider_thread_id = $1 AND t.status = 'published'),
			COALESCE((
				SELECT json_agg(json_build_array(l.id, l.tenant_id, l.environment_id)) FROM (
					SELECT l.id, l.tenant_id, l.environment_id FROM email_logs l JOIN conns c
					  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.metadata->>'nylas_connection_id' = c.id
					WHERE (l.metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL
					  AND l.metadata->>'nylas_unrecorded_thread' = $1 AND l.provider = 'nylas' AND l.status = 'published'
					LIMIT 2) l), '[]'),
			EXISTS (
				SELECT 1 FROM email_logs l JOIN conns c
				  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.metadata->>'nylas_connection_id' = c.id
				WHERE ((l.delivery_status)::text = 'queued'::text) AND l.provider = 'nylas' AND l.status = 'published'
				  AND COALESCE(l.metadata->>'nylas_key_first_used_at', '') <> '')`,
		providerThreadID, grantHash)
	if err != nil {
		return nil, dbError(err, "Failed to match the email thread")
	}
	var state emailthread.UnmatchedGrantThread
	var marked []byte
	err = scanRows(rows, func() error {
		return rows.Scan(&state.ThreadVisible, &marked, &state.SendActive)
	})
	if err != nil {
		return nil, dbError(err, "Failed to match the email thread")
	}
	var found [][3]string
	if err := json.Unmarshal(marked, &found); err != nil {
		return nil, dbError(err, "Failed to match the email thread")
	}
	for _, f := range found {
		state.Marked = append(state.Marked, emailthread.MarkedLog{LogID: f[0], TenantID: f[1], EnvironmentID: f[2]})
	}
	return &state, nil
}

// LatestUnrecordedMessage walks console reply email logs to bound the chain, but it selects a thread's message, so it
// lives here.
func (r *emailThreadRepository) LatestUnrecordedMessage(ctx context.Context, threadID string, queuedAt time.Time, window time.Duration) (*emailthread.LatestMessage, error) {
	span := StartRepositorySpan(ctx, "email_thread", "latest_unrecorded_email_message", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	// holders walks back from queuedAt through the thread's console replies, each queued within window of the next.
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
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
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, queuedAt, window.Seconds())
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the email thread")
	}
	var latest *emailthread.LatestMessage
	err = scanRows(rows, func() error {
		latest = &emailthread.LatestMessage{}
		return rows.Scan(&latest.Direction, &latest.SentAt, &latest.AfterChain)
	})
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the email thread")
	}
	SetSpanSuccess(span)
	return latest, nil
}

// scanOneString reads the first column of the first row, ErrNotFound when there is none.
func scanOneString(rows *sql.Rows, hint string) (string, error) {
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", dbError(err, hint)
		}
		return "", ierr.NewError("no row").WithHint(hint).Mark(ierr.ErrNotFound)
	}
	var value string
	if err := rows.Scan(&value); err != nil {
		return "", dbError(err, hint)
	}
	return value, nil
}

// scanOneBool reads a single boolean, false when there is no row.
func scanOneBool(rows *sql.Rows, hint string) (bool, error) {
	var value bool
	if err := scanRows(rows, func() error { return rows.Scan(&value) }); err != nil {
		return false, dbError(err, hint)
	}
	return value, nil
}

func nullString(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}
