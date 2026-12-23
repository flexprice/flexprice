package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// The dunning conversation lives in email_threads (one per provider conversation about an invoice, EmailThreadRepo)
// and the email logs placed in them, sent or received (EmailLogRepo). Every write runs in the caller's transaction,
// after lockInvoiceConversation.

// Metadata keys on an email log sent from a connected mailbox, which its connection_id names.
const (
	// emailMetaSharedReplyTo is the reply-to the shared sender would use, for a fallback before sending.
	emailMetaSharedReplyTo = "shared_reply_to"
	// emailMetaMailboxFallback records why an email queued for a mailbox went from the shared domain instead.
	emailMetaMailboxFallback = "mailbox_fallback"
	// emailMetaSendAttempt numbers retries after Nylas rate limited a send, to give each a fresh idempotency key.
	emailMetaSendAttempt = "nylas_send_attempt"
	// emailMetaSendUncertain marks a mailbox email an earlier attempt may have sent, so it never moves providers.
	emailMetaSendUncertain = emaillog.MetaSendUncertain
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

// lockInvoiceConversation takes the invoice's conversation lock for the rest of the transaction. Every writer to
// its threads takes it first (see collections.ConversationLockKey), so a reply cannot be recorded mid-send.
func lockInvoiceConversation(ctx context.Context, p ServiceParams, invoiceID string) error {
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: collections.ConversationLockKey(ctx, invoiceID)}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}
	return nil
}

// lockThreadInvoice takes the conversation lock of the invoice a thread belongs to, before the thread or its messages
// are written.
func lockThreadInvoice(ctx context.Context, p ServiceParams, threadID string) error {
	invoiceID, err := p.EmailThreadRepo.GetInvoiceID(ctx, threadID)
	if err != nil {
		return err
	}
	return lockInvoiceConversation(ctx, p, invoiceID)
}

// recordInvoiceThread records the invoice's dunning thread t, or moves on the live one of its provider thread, and
// maps the provider thread to it in entity_integration_mappings. A thread first recorded once the invoice is paid
// starts closed. It runs in the caller's transaction, after lockInvoiceConversation.
func recordInvoiceThread(ctx context.Context, p ServiceParams, t *emailthread.EmailThread) (string, error) {
	inv, err := p.InvoiceRepo.GetWithoutLineItems(ctx, t.EntityID)
	if err != nil {
		return "", err
	}
	t.ThreadStatus = types.EmailThreadStatusOpen
	if invoiceSettled(inv) {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}
	threadID, err := p.EmailThreadRepo.UpsertForProviderThread(ctx, t)
	if err != nil {
		return "", err
	}
	// Without a connection the mapping's unique index cannot hold it to one row.
	if lo.FromPtr(t.ConnectionID) == "" {
		return threadID, nil
	}
	mapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityID:         threadID,
		EntityType:       types.IntegrationEntityTypeEmailThread,
		ProviderType:     string(t.Provider),
		ProviderEntityID: t.ProviderThreadID,
		ConnectionID:     t.ConnectionID,
		Metadata:         map[string]interface{}{},
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	if err := p.EntityIntegrationMappingRepo.CreateIfAbsent(ctx, mapping); err != nil {
		return "", err
	}
	return threadID, nil
}

// closeSettledInvoiceThreads closes the invoice's dunning threads once its payment status settles it. Every path that
// settles an owed invoice calls it in the transaction of its invoice update, without the conversation lock
// (emailthread.Repository.CloseForEntity).
func closeSettledInvoiceThreads(ctx context.Context, p ServiceParams, inv *invoice.Invoice) error {
	if !invoiceSettled(inv) {
		return nil
	}
	return p.EmailThreadRepo.CloseForEntity(ctx, types.SystemEntityTypeInvoice, inv.ID)
}

// invoiceSettled reports whether nothing is left to collect: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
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
