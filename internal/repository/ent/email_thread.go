package ent

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/samber/lo"

	domainEmailLog "github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// Most queries here are raw SQL: partial-index upserts, jsonb fields, LATERAL joins and recursive CTEs that ent cannot
// express. Every query runs on the caller's transaction through Reader/Writer. A thread's messages are its email logs
// that were sent or received (sent_at set); queued console replies share the thread but are not messages yet.

type emailThreadRepository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewEmailThreadRepository(client postgres.IClient, log *logger.Logger) emailthread.Repository {
	return &emailThreadRepository{client: client, log: log}
}

func (r *emailThreadRepository) UpsertForProviderThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "upsert_email_thread", map[string]interface{}{"entity_type": t.EntityType, "entity_id": t.EntityID})
	defer FinishSpan(span)

	at := lo.FromPtr(t.LastMessageAt)
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		INSERT INTO email_threads (id, tenant_id, environment_id, entity_type, entity_id, connection_id, provider,
		                           provider_thread_id, subject, thread_status, last_message_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $11)
		ON CONFLICT (tenant_id, environment_id, connection_id, provider_thread_id)
		  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text)
		DO UPDATE SET last_message_at = GREATEST(email_threads.last_message_at, EXCLUDED.last_message_at), updated_at = EXCLUDED.updated_at
		RETURNING id`,
		t.ID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), t.EntityType, t.EntityID, lo.FromPtr(t.ConnectionID),
		t.Provider, t.ProviderThreadID, lo.FromPtr(t.Subject), t.ThreadStatus, at)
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

func (r *emailThreadRepository) CloseForEntity(ctx context.Context, entityType types.SystemEntityType, entityID string) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "close_email_threads_for_entity", map[string]any{"entity_type": entityType, "entity_id": entityID})
	defer FinishSpan(span)

	if _, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads SET thread_status = $1, updated_at = now()
		WHERE tenant_id = $2 AND environment_id = $3 AND entity_type = $4 AND entity_id = $5
		  AND status = 'published' AND thread_status <> $1`,
		types.EmailThreadStatusClosed, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), entityType, entityID); err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to close the email threads")
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) TouchLastMessageAt(ctx context.Context, threadID string, at time.Time) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "touch_email_thread_last_message_at", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	res, err := r.client.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads SET last_message_at = GREATEST(last_message_at, $1), updated_at = now()
		WHERE id = $2 AND tenant_id = $3 AND environment_id = $4`,
		at, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email thread")
	}
	if err := requireRowAffected(res, "Email thread was not found"); err != nil {
		SetSpanError(span, err)
		return err
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) GetInvoiceID(ctx context.Context, threadID string) (string, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "get_email_thread_invoice_id", map[string]interface{}{"thread_id": threadID})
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

// RecomputeReplyState reads the thread's email logs, but it writes email_threads, so it lives here. A mailbox answer
// covers the customer's messages written up to it; a console reply, those written up to the message it answered (by
// sent_at, then recording order). Only a change is written; the final SELECT tells a missing thread from an unchanged one.
func (r *emailThreadRepository) RecomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "recompute_email_thread_reply_state", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		WITH m AS (
			SELECT direction, trigger, template_key, delivery_status, sent_at, created_at, answered_email_log_id, from_address, metadata
			FROM email_logs
			WHERE tenant_id = $2 AND environment_id = $3 AND email_thread_id = $1 AND status = 'published' AND sent_at IS NOT NULL),
		customer AS (
			SELECT sent_at, created_at FROM m
			WHERE direction = 'inbound' AND lower(from_address) <> lower($4)
			  AND metadata->>'`+domainEmailLog.MetaAutoReply+`' IS DISTINCT FROM 'true'
			ORDER BY sent_at DESC, created_at DESC LIMIT 1),
		answers AS (
			SELECT m.sent_at, m.sent_at AS covers_sent_at, m.created_at AS covers_created_at FROM m
			WHERE m.direction = 'outbound' AND m.trigger = 'external'
			  AND m.metadata->>'`+domainEmailLog.MetaHeldForConsoleReply+`' IS DISTINCT FROM 'true'
			UNION ALL
			SELECT m.sent_at, a.sent_at, a.created_at FROM m
			JOIN email_logs a ON a.id = m.answered_email_log_id AND a.tenant_id = $2 AND a.environment_id = $3
			  AND a.email_thread_id = $1 AND a.sent_at IS NOT NULL
			WHERE m.template_key = 'dunning_reply' AND m.delivery_status = 'sent'),
		state AS (
			SELECT EXISTS (
			         SELECT 1 FROM customer c WHERE NOT EXISTS (
			           SELECT 1 FROM answers x WHERE (x.covers_sent_at, x.covers_created_at) >= (c.sent_at, c.created_at))) AS awaiting,
			       GREATEST((SELECT sent_at FROM customer), (SELECT max(sent_at) FROM answers)) AS at),
		changed AS (
			UPDATE email_threads t SET awaiting_reply = s.awaiting, last_exchange_at = s.at, updated_at = now()
			FROM state s
			WHERE t.id = $1 AND t.tenant_id = $2 AND t.environment_id = $3
			  AND (t.awaiting_reply IS DISTINCT FROM s.awaiting OR t.last_exchange_at IS DISTINCT FROM s.at))
		SELECT EXISTS (SELECT 1 FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3)`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx), mailbox)
	if err != nil {
		SetSpanError(span, err)
		return dbError(err, "Failed to update the email thread")
	}
	found, err := scanOneBool(rows, "Failed to update the email thread")
	if err == nil && !found {
		err = ierr.NewError("email thread not found").WithHint("Email thread was not found").Mark(ierr.ErrNotFound)
	}
	if err != nil {
		SetSpanError(span, err)
		return err
	}
	SetSpanSuccess(span)
	return nil
}

func (r *emailThreadRepository) ListByInvoice(ctx context.Context, invoiceID string) ([]*emailthread.ThreadWithMessages, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "list_email_threads_by_invoice", map[string]interface{}{"invoice_id": invoiceID})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, `
		SELECT t.id, t.provider, t.subject, t.thread_status, t.last_message_at,
		       m.id, m.direction, m.from_address, m.from_name, m.to_addresses, m.subject, m.body_text, m.attachments, m.sent_at,
		       coalesce(m.metadata->>'`+domainEmailLog.MetaAutoReply+`' = 'true', false)
		FROM email_threads t
		LEFT JOIN email_logs m ON m.email_thread_id = t.id AND m.tenant_id = t.tenant_id AND m.environment_id = t.environment_id
		  AND m.sent_at IS NOT NULL AND m.status = 'published'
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
		var subject, messageID, direction, fromAddress, fromName, messageSubject, bodyText sql.NullString
		var lastMessageAt, sentAt sql.NullTime
		var toAddresses, attachments []byte
		var autoReply bool
		if err := rows.Scan(&t.ID, &t.Provider, &subject, &t.ThreadStatus, &lastMessageAt,
			&messageID, &direction, &fromAddress, &fromName, &toAddresses, &messageSubject, &bodyText, &attachments, &sentAt, &autoReply); err != nil {
			return dbError(err, "Failed to read email threads")
		}
		entry, ok := byID[t.ID]
		if !ok {
			t.Subject, t.LastMessageAt = nullString(subject), nullTime(lastMessageAt)
			entry = &emailthread.ThreadWithMessages{Thread: &t, Messages: []*domainEmailLog.EmailLog{}}
			byID[t.ID] = entry
			threads = append(threads, entry)
		}
		if !messageID.Valid {
			return nil
		}
		m := &domainEmailLog.EmailLog{
			ID: messageID.String, EmailThreadID: &entry.Thread.ID, Direction: types.EmailDirection(direction.String),
			FromAddress: fromAddress.String, FromName: nullString(fromName), Subject: messageSubject.String,
			BodyText: nullString(bodyText), SentAt: nullTime(sentAt), Metadata: types.Metadata{},
		}
		if autoReply {
			m.Metadata[domainEmailLog.MetaAutoReply] = "true"
		}
		if len(toAddresses) > 0 {
			if err := json.Unmarshal(toAddresses, &m.ToAddresses); err != nil {
				return dbError(err, "Failed to read email message recipients")
			}
		}
		if len(attachments) > 0 {
			if err := json.Unmarshal(attachments, &m.Attachments); err != nil {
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

func (r *emailThreadRepository) GetReplyTarget(ctx context.Context, invoiceID, threadID string) (*emailthread.ReplyTarget, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "get_email_thread_reply_target", map[string]interface{}{"invoice_id": invoiceID, "thread_id": threadID})
	defer FinishSpan(span)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, `
		SELECT t.connection_id, t.provider_thread_id, t.subject, m.id, m.provider_message_id, m.direction, m.from_address, m.to_addresses
		FROM email_threads t
		LEFT JOIN connections mb ON mb.id = t.connection_id AND mb.tenant_id = t.tenant_id AND mb.environment_id = t.environment_id
		-- The reply answers the latest message, skipping one that claims the mailbox as sender without having been
		-- sent by it (its recipients were chosen by whoever forged it) and auto-replies, which no one reads.
		JOIN LATERAL (SELECT id, provider_message_id, direction, from_address, to_addresses FROM email_logs
		             WHERE email_thread_id = t.id AND tenant_id = t.tenant_id AND environment_id = t.environment_id
		               AND sent_at IS NOT NULL AND status = 'published'
		               AND NOT (direction = 'inbound' AND lower(from_address) = lower(coalesce(mb.metadata->>'email_address', '')))
		               AND metadata->>'`+domainEmailLog.MetaAutoReply+`' IS DISTINCT FROM 'true'
		             ORDER BY sent_at DESC, created_at DESC LIMIT 1) m ON TRUE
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
	m := &domainEmailLog.EmailLog{EmailThreadID: &t.ID}
	var connectionID, subject, providerMessageID, fromAddress sql.NullString
	var direction string
	var toRaw []byte
	if err := rows.Scan(&connectionID, &t.ProviderThreadID, &subject, &m.ID, &providerMessageID, &direction, &fromAddress, &toRaw); err != nil {
		return nil, dbError(err, "Could not load the email thread")
	}
	t.ConnectionID, t.Subject = nullString(connectionID), nullString(subject)
	m.ProviderMessageID, m.Direction, m.FromAddress = nullString(providerMessageID), types.EmailDirection(direction), fromAddress.String
	// Unreadable recipients read as none; the reply then goes to the sender.
	if json.Unmarshal(toRaw, &m.ToAddresses) != nil {
		m.ToAddresses = nil
	}
	return &emailthread.ReplyTarget{Thread: t, Message: m}, nil
}

func (r *emailThreadRepository) InboundSince(ctx context.Context, threadID, answeredID, mailbox string) (bool, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "inbound_since", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	// Ordered by when a message was written, as GetReplyTarget picks the answered one; a tie goes by recording order.
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		WITH answered AS (
			SELECT a.sent_at, a.created_at FROM email_logs a
			WHERE a.tenant_id = $1 AND a.environment_id = $2 AND a.email_thread_id = $3 AND a.id = $4
			  AND a.sent_at IS NOT NULL)
		SELECT EXISTS (
			SELECT 1 FROM email_logs n
			WHERE n.tenant_id = $1 AND n.environment_id = $2 AND n.email_thread_id = $3 AND n.status = 'published'
			  AND n.direction = 'inbound' AND lower(n.from_address) <> lower($5)
			  AND n.metadata->>'`+domainEmailLog.MetaAutoReply+`' IS DISTINCT FROM 'true'
			  AND NOT EXISTS (SELECT 1 FROM answered a
				WHERE (n.sent_at, n.created_at) <= (a.sent_at, a.created_at)))`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, answeredID, mailbox)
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

// FindByGrant is a cross-tenant read: a Nylas notification names only the grant, so the tenant comes from the match.
func (r *emailThreadRepository) FindByGrant(ctx context.Context, grantHash, providerThreadID string) ([]*emailthread.GrantThreadMatch, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "find_email_threads_by_grant", map[string]interface{}{"provider_thread_id": providerThreadID})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
		SELECT t.id, t.tenant_id, t.environment_id, t.entity_type, t.entity_id, c.id, coalesce(c.metadata->>'email_address', '')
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
		if err := rows.Scan(&m.ThreadID, &m.TenantID, &m.EnvironmentID, &m.EntityType, &m.EntityID, &m.ConnectionID, &m.MailboxAddress); err != nil {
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
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "unmatched_grant_thread", map[string]interface{}{"provider_thread_id": providerThreadID})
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
					  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.connection_id = c.id
					WHERE (l.metadata ->> 'nylas_unrecorded_thread'::text) IS NOT NULL
					  AND l.metadata->>'nylas_unrecorded_thread' = $1 AND l.provider = 'nylas' AND l.status = 'published'
					LIMIT 2) l), '[]'),
			EXISTS (
				SELECT 1 FROM email_logs l JOIN conns c
				  ON l.tenant_id = c.tenant_id AND l.environment_id = c.environment_id AND l.connection_id = c.id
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
func (r *emailThreadRepository) LatestUnrecordedMessage(ctx context.Context, threadID, mailbox string, queuedAt time.Time, window time.Duration) (*emailthread.LatestMessage, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "email_thread", "latest_unrecorded_email_message", map[string]interface{}{"thread_id": threadID})
	defer FinishSpan(span)

	// holders walks back from queuedAt through the thread's console replies, each queued within window of the next.
	// Only messages from outside Flexprice count: a reminder never answers the customer. One is recorded when stored,
	// or when filed in Sent; an inbound copy claiming the mailbox as sender, not confirmed in Sent, is skipped.
	rows, err := r.client.Writer(ctx).QueryContext(ctx, `
			WITH RECURSIVE holders(at) AS (
				SELECT $4::timestamptz
				UNION
				SELECT l.created_at FROM email_logs l JOIN holders h
				  ON l.created_at >= h.at - make_interval(secs => $5) AND l.created_at < h.at
				WHERE l.tenant_id = $1 AND l.environment_id = $2 AND l.template_key = 'dunning_reply' AND l.status = 'published'
				  AND l.delivery_status IN ('queued', 'sent', 'failed') AND l.email_thread_id = $3)
			SELECT m.id, m.direction, m.sent_at, GREATEST(m.created_at, m.updated_at) >= (SELECT MIN(at) FROM holders)
			FROM email_logs m
			WHERE m.tenant_id = $1 AND m.environment_id = $2 AND m.email_thread_id = $3 AND m.sent_at IS NOT NULL
			  AND m.status = 'published' AND m.trigger IN ('inbound', 'external')
			  AND NOT (m.direction = 'inbound' AND lower(m.from_address) = lower($6))
			  AND m.metadata->>'`+domainEmailLog.MetaAutoReply+`' IS DISTINCT FROM 'true'
			ORDER BY m.sent_at DESC, m.created_at DESC LIMIT 1`,
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), threadID, queuedAt, window.Seconds(), mailbox)
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to read the email thread")
	}
	var latest *emailthread.LatestMessage
	err = scanRows(rows, func() error {
		latest = &emailthread.LatestMessage{}
		var direction string
		if err := rows.Scan(&latest.ID, &direction, &latest.SentAt, &latest.AfterChain); err != nil {
			return err
		}
		latest.Direction = types.EmailDirection(direction)
		return nil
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

// requireRowAffected returns ErrNotFound when a write by id matched no row.
func requireRowAffected(res sql.Result, hint string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return dbError(err, hint)
	}
	if n == 0 {
		return ierr.NewError("no row").WithHint(hint).Mark(ierr.ErrNotFound)
	}
	return nil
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
