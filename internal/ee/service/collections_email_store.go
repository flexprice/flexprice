package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// The dunning conversation store is raw SQL: email_threads (one per provider conversation about an invoice) and
// email_messages. Every write runs in the caller's transaction, after lockInvoiceConversation.

// Metadata keys on an email log sent from a connected mailbox.
const (
	emailMetaNylasConnectionID = "nylas_connection_id"
	// emailMetaSharedReplyTo is the reply-to the shared sender would use, for a fallback before sending.
	emailMetaSharedReplyTo = "shared_reply_to"
	// emailMetaMailboxFallback records why an email queued for a mailbox went from the shared domain instead.
	emailMetaMailboxFallback = "mailbox_fallback"
	// emailMetaSendAttempt numbers retries after Nylas rate limited a send, to give each a fresh idempotency key.
	emailMetaSendAttempt = "nylas_send_attempt"
	// emailMetaSendUncertain marks a mailbox email an earlier attempt may have sent, so it never moves providers.
	emailMetaSendUncertain = "nylas_send_uncertain"
	// emailMetaKeyFirstUsed holds when the current idempotency key was first sent to Nylas (RFC 3339).
	emailMetaKeyFirstUsed = "nylas_key_first_used_at"
	// emailMetaKeyGrant is the hash of the grant the current key was first sent through; Nylas keys are per grant.
	emailMetaKeyGrant = "nylas_key_grant_hash"
	// emailMetaRetryNotBefore holds when a rate-limited mailbox email may be tried again (RFC 3339).
	emailMetaRetryNotBefore = "nylas_retry_not_before"
	// emailMetaUnrecordedThread is the provider thread of a sent mailbox email not yet fully recorded: its thread
	// failed to record, or a resumed send may have replies in the mailbox. Cleared by reconcileMailboxThread.
	emailMetaUnrecordedThread = "nylas_unrecorded_thread"
	// emailMetaUnrecordedCursor is the page of the marked thread to read next, so a long thread resumes where it stopped.
	emailMetaUnrecordedCursor = "nylas_unrecorded_cursor"
	// emailMetaReconcileFailedAt is when reconciling the marked thread last failed; writing it requeues the email.
	emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"
)

// emailMessageRow is one message to record in a thread.
type emailMessageRow struct {
	ThreadID          string
	Direction         string // inbound or outbound
	ProviderMessageID string
	FromAddress       string
	FromName          string
	ToAddresses       []string
	Subject           string
	BodyText          string
	BodyHTML          string
	QuotedText        string
	SentAt            time.Time
	// Attachments names the files the message carried; the thread shows them under the text.
	Attachments []string
}

// lockInvoiceConversation takes the invoice's conversation lock for the rest of the transaction. Every writer to
// its threads takes it first (see collections.ConversationLockKey), so a reply cannot be recorded mid-send.
func lockInvoiceConversation(ctx context.Context, p ServiceParams, invoiceID string) error {
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: collections.ConversationLockKey(ctx, invoiceID)}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}
	return nil
}

// upsertEmailThread returns the invoice's thread for a provider conversation in a mailbox, creating it when new. A
// reminder leaves the reply state alone, so one sent after a reply that has yet to arrive cannot make it look stale.
func upsertEmailThread(ctx context.Context, p ServiceParams, invoiceID, connectionID, providerThreadID, subject string, at time.Time) (string, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		INSERT INTO email_threads (id, tenant_id, environment_id, invoice_id, connection_id, provider, provider_thread_id,
		                           subject, last_message_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'nylas', $6, $7, $8, $8, $8)
		ON CONFLICT (tenant_id, environment_id, connection_id, provider_thread_id)
		  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text)
		DO UPDATE SET last_message_at = GREATEST(email_threads.last_message_at, EXCLUDED.last_message_at), updated_at = EXCLUDED.updated_at
		RETURNING id`,
		types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), types.GetTenantID(ctx), types.GetEnvironmentID(ctx),
		invoiceID, connectionID, providerThreadID, subject, at)
	if err != nil {
		return "", ierr.WithError(err).WithHint("Failed to record the email thread").Mark(ierr.ErrDatabase)
	}
	return scanReturnedID(rows, "Failed to record the email thread")
}

// insertEmailMessage records a message and moves its thread's activity time. It returns false when the provider
// message is already in the thread, as when Nylas echoes a message this service sent.
func insertEmailMessage(ctx context.Context, p ServiceParams, m emailMessageRow) (string, bool, error) {
	db := p.DB.Writer(ctx)
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	existingMessage := func() (string, error) {
		if m.ProviderMessageID == "" {
			return "", ierr.NewError("no provider message").Mark(ierr.ErrNotFound)
		}
		rows, err := db.QueryContext(ctx,
			`SELECT id FROM email_messages WHERE tenant_id = $1 AND environment_id = $2 AND thread_id = $3 AND provider_message_id = $4 LIMIT 1`,
			tenantID, envID, m.ThreadID, m.ProviderMessageID)
		if err != nil {
			return "", ierr.WithError(err).WithHint("Failed to read email messages").Mark(ierr.ErrDatabase)
		}
		return scanReturnedID(rows, "Failed to read email messages")
	}
	if existing, err := existingMessage(); err == nil {
		return existing, false, nil
	} else if !ierr.IsNotFound(err) {
		return "", false, err
	}

	to, err := json.Marshal(m.ToAddresses)
	if err != nil {
		return "", false, err
	}
	var headers []byte
	if m.FromName != "" || len(m.Attachments) > 0 {
		h := map[string]any{}
		if m.FromName != "" {
			h["from_name"] = m.FromName
		}
		if len(m.Attachments) > 0 {
			h["attachments"] = m.Attachments
		}
		if headers, err = json.Marshal(h); err != nil {
			return "", false, err
		}
	}
	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE)
	res, err := db.ExecContext(ctx, `
		INSERT INTO email_messages (id, tenant_id, environment_id, thread_id, direction, provider, provider_message_id,
		                            from_address, to_addresses, subject, body_text, body_html, quoted_text, sent_at, headers,
		                            created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'nylas', NULLIF($6, ''), $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, ''), $13,
		        $14::jsonb, clock_timestamp(), clock_timestamp())
		ON CONFLICT DO NOTHING`,
		id, tenantID, envID, m.ThreadID, m.Direction, m.ProviderMessageID,
		strings.ToLower(m.FromAddress), to, m.Subject, m.BodyText, m.BodyHTML, m.QuotedText, m.SentAt, nullableJSON(headers))
	if err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to record the email message").Mark(ierr.ErrDatabase)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A concurrent insert of the same provider message won; report the row it wrote.
		existing, err := existingMessage()
		if err != nil && !ierr.IsNotFound(err) {
			return "", false, err
		}
		return existing, false, nil
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE email_threads SET last_message_at = GREATEST(last_message_at, $1), updated_at = now(),
		       metadata = metadata - 'ferry' -- the reading was of an earlier message
		WHERE id = $2 AND tenant_id = $3 AND environment_id = $4`,
		m.SentAt, m.ThreadID, tenantID, envID); err != nil {
		return "", false, ierr.WithError(err).WithHint("Failed to update the email thread").Mark(ierr.ErrDatabase)
	}
	return id, true, nil
}

// lockThreadInvoice takes the conversation lock of the invoice a thread belongs to, before the thread or its messages
// are written.
func lockThreadInvoice(ctx context.Context, p ServiceParams, threadID string) error {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx,
		`SELECT invoice_id FROM email_threads WHERE id = $1 AND tenant_id = $2 AND environment_id = $3`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to read the email thread").Mark(ierr.ErrDatabase)
	}
	invoiceID, err := scanReturnedID(rows, "Failed to read the email thread")
	if err != nil {
		return err
	}
	return lockInvoiceConversation(ctx, p, invoiceID)
}

// setThreadReplyState marks a thread replied when the customer wrote, and answered when the merchant did. A message
// older than the thread's latest exchange is late and leaves the state alone; on a tie the later delivery wins. The
// invoice's state is its newest exchange across threads. Reminders do not count, see upsertEmailThread.
func setThreadReplyState(ctx context.Context, p ServiceParams, threadID string, customerReplied bool, at time.Time) error {
	if _, err := p.DB.Writer(ctx).ExecContext(ctx, `
		UPDATE email_threads SET customer_replied = $1, last_exchange_at = $2, updated_at = now()
		WHERE id = $3 AND tenant_id = $4 AND environment_id = $5
		  AND (last_exchange_at IS NULL OR last_exchange_at <= $2)`,
		customerReplied, at, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)); err != nil {
		return ierr.WithError(err).WithHint("Failed to update the email thread").Mark(ierr.ErrDatabase)
	}
	return nil
}

func scanReturnedID(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}, hint string) (string, error) {
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", ierr.WithError(err).WithHint(hint).Mark(ierr.ErrDatabase)
		}
		return "", ierr.NewError("no row").WithHint(hint).Mark(ierr.ErrNotFound)
	}
	var id string
	if err := rows.Scan(&id); err != nil {
		return "", ierr.WithError(err).WithHint(hint).Mark(ierr.ErrDatabase)
	}
	return id, nil
}

// nylasClient is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func nylasClient(p ServiceParams) (*nylas.Client, error) {
	client, err := nylas.New(nylas.Config{APIKey: p.Config.Email.Nylas.APIKey, BaseURL: p.Config.Email.Nylas.BaseURL})
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Sending from connected mailboxes is not configured").Mark(ierr.ErrInvalidOperation)
	}
	return client, nil
}

// defaultNylasSender is the default connected mailbox for the billing entity in ctx, or nil when there is none or
// Nylas is off. Mailboxes are environment-wide unless owned by an entity; one owned by another entity is never used,
// and the entity's own default wins over the environment's. Without a webhook secret replies could not be received,
// so reminders stay on the shared sender.
func defaultNylasSender(ctx context.Context, p ServiceParams) (*connection.Connection, error) {
	if p.Config.Email.Nylas.APIKey == "" || p.Config.Email.Nylas.WebhookSecret == "" {
		return nil, nil
	}
	connections, err := p.ConnectionRepo.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	entityID := types.GetBillingEntityID(ctx)
	var shared *connection.Connection
	for _, conn := range connections {
		if conn.ProviderType != types.SecretProviderNylas || !metadataBool(conn.Metadata, "is_default") ||
			conn.EncryptedSecretData.Nylas == nil || metadataString(conn.Metadata, "sender_status") != "connected" {
			continue
		}
		switch owner := lo.FromPtr(conn.BillingEntityID); {
		case owner == "":
			if shared == nil {
				shared = conn
			}
		case owner == entityID:
			return conn, nil
		}
	}
	return shared, nil
}

// nylasGrant loads a connected mailbox and its decrypted grant id.
func nylasGrant(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, string, error) {
	conn, err := p.ConnectionRepo.Get(ctx, connectionID)
	if err != nil {
		return nil, "", err
	}
	if conn.ProviderType != types.SecretProviderNylas || conn.EncryptedSecretData.Nylas == nil || conn.Status != types.StatusPublished ||
		metadataString(conn.Metadata, "sender_status") == "reauth_required" {
		return nil, "", ierr.NewError("mailbox is not connected").
			WithHint("Reconnect the mailbox this email is sent from").
			Mark(ierr.ErrInvalidOperation)
	}
	grantID, err := p.EncryptionService.Decrypt(conn.EncryptedSecretData.Nylas.GrantID)
	if err != nil {
		return nil, "", ierr.WithError(err).WithHint("Could not read the mailbox grant").Mark(ierr.ErrInternal)
	}
	return conn, grantID, nil
}

// nullableJSON is NULL for no document, so a message without headers stores none.
func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}
