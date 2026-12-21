package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// The dunning conversation store is raw SQL until its ent code is generated: collection_cases (one per invoice),
// email_threads (one per provider conversation) and email_messages. Every write runs in the caller's transaction.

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
	// emailMetaRetryNotBefore holds when a rate-limited mailbox email may be tried again (RFC 3339).
	emailMetaRetryNotBefore = "nylas_retry_not_before"
	// emailMetaUnrecordedThread is the provider thread of a sent mailbox email not yet fully recorded: its thread
	// failed to record, or a resumed send may have replies in the mailbox. Cleared by reconcileMailboxThread.
	emailMetaUnrecordedThread = "nylas_unrecorded_thread"
)

// Case pause reasons.
const casePauseCustomerReplied = "customer_replied"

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
}

// upsertCollectionCase returns the invoice's live case, creating it on first contact. A reminder leaves the case's
// last_message_at alone: that clock belongs to the customer's replies and the merchant's answers, so a reminder sent
// after a reply that has yet to arrive cannot make the reply look stale.
func upsertCollectionCase(ctx context.Context, p ServiceParams, invoiceID string, at time.Time) (string, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		INSERT INTO collection_cases (id, tenant_id, environment_id, invoice_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (tenant_id, environment_id, invoice_id) WHERE ((status)::text = 'published'::text)
		DO UPDATE SET updated_at = EXCLUDED.updated_at
		RETURNING id`,
		types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COLLECTION_CASE), types.GetTenantID(ctx), types.GetEnvironmentID(ctx), invoiceID, at)
	if err != nil {
		return "", ierr.WithError(err).WithHint("Failed to record the collection case").Mark(ierr.ErrDatabase)
	}
	return scanReturnedID(rows, "Failed to record the collection case")
}

// upsertEmailThread returns the case's thread for a provider conversation in a mailbox, creating it when new.
func upsertEmailThread(ctx context.Context, p ServiceParams, caseID, connectionID, providerThreadID, subject string, at time.Time) (string, error) {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		INSERT INTO email_threads (id, tenant_id, environment_id, collection_case_id, connection_id, provider, provider_thread_id,
		                           subject, last_message_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'nylas', $6, $7, $8, $8, $8)
		ON CONFLICT (tenant_id, environment_id, connection_id, provider_thread_id)
		  WHERE connection_id IS NOT NULL AND ((status)::text = 'published'::text)
		DO UPDATE SET last_message_at = GREATEST(email_threads.last_message_at, EXCLUDED.last_message_at), updated_at = EXCLUDED.updated_at
		RETURNING id`,
		types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), types.GetTenantID(ctx), types.GetEnvironmentID(ctx),
		caseID, connectionID, providerThreadID, subject, at)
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
	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_MESSAGE)
	res, err := db.ExecContext(ctx, `
		INSERT INTO email_messages (id, tenant_id, environment_id, thread_id, direction, provider, provider_message_id,
		                            from_address, to_addresses, subject, body_text, body_html, quoted_text, sent_at, headers,
		                            created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'nylas', NULLIF($6, ''), $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, ''), $13,
		        CASE WHEN $14 = '' THEN NULL ELSE jsonb_build_object('from_name', $14::text) END, clock_timestamp(), clock_timestamp())
		ON CONFLICT DO NOTHING`,
		id, tenantID, envID, m.ThreadID, m.Direction, m.ProviderMessageID,
		strings.ToLower(m.FromAddress), to, m.Subject, m.BodyText, m.BodyHTML, m.QuotedText, m.SentAt, m.FromName)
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

// lockThreadCase locks the case of a thread before the thread or its messages are written. Every writer takes the
// case first (a reminder's send locks it before opening its thread), so their locks never cross.
func lockThreadCase(ctx context.Context, p ServiceParams, threadID string) error {
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		SELECT c.id FROM collection_cases c
		JOIN email_threads t ON t.collection_case_id = c.id AND t.tenant_id = c.tenant_id AND t.environment_id = c.environment_id
		WHERE t.id = $1 AND t.tenant_id = $2 AND t.environment_id = $3
		FOR UPDATE OF c`,
		threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the collection case").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()
	rows.Next() // a thread belongs to one case
	if err := rows.Err(); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the collection case").Mark(ierr.ErrDatabase)
	}
	return nil
}

// setCaseReplyState pauses a thread's case when the customer replied, and resumes it when the merchant answered.
// A message older than the case's latest reply or answer is late and leaves the state alone; on a tie the later
// delivery wins. Reminders do not count, see upsertCollectionCase.
func setCaseReplyState(ctx context.Context, p ServiceParams, threadID string, customerReplied bool, at time.Time) error {
	query := `
		UPDATE collection_cases c
		SET case_status = 'active', pause_reason = NULL, paused_until = NULL,
		    last_message_at = GREATEST(c.last_message_at, $1), updated_at = now()
		FROM email_threads t
		WHERE t.id = $2 AND t.collection_case_id = c.id AND c.tenant_id = $3 AND c.environment_id = $4
		  AND (c.last_message_at IS NULL OR c.last_message_at <= $1)`
	args := []any{at, threadID, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)}
	if customerReplied {
		query = `
		UPDATE collection_cases c
		SET case_status = 'paused', pause_reason = $5,
		    last_message_at = GREATEST(c.last_message_at, $1), updated_at = now()
		FROM email_threads t
		WHERE t.id = $2 AND t.collection_case_id = c.id AND c.tenant_id = $3 AND c.environment_id = $4
		  AND (c.last_message_at IS NULL OR c.last_message_at <= $1)`
		args = append(args, casePauseCustomerReplied)
	}
	if _, err := p.DB.Writer(ctx).ExecContext(ctx, query, args...); err != nil {
		return ierr.WithError(err).WithHint("Failed to update the collection case").Mark(ierr.ErrDatabase)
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
