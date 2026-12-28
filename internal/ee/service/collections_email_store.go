package service

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// The dunning conversation lives in email_threads (one per provider conversation about an invoice, EmailThreadRepo)
// and the email logs placed in them, sent or received (EmailLogRepo); collections_email_conversation.go composes it.
// Every write runs in the caller's transaction, after lockInvoiceConversation.

// Metadata keys on an email log sent from a connected mailbox, which its connection_id names.
const (
	// emailMetaSendAttempt numbers retries after Nylas rate limited a send, to give each a fresh idempotency key.
	emailMetaSendAttempt = "nylas_send_attempt"
	// emailMetaKeyFirstUsed holds when the current idempotency key was first sent to Nylas (RFC 3339).
	emailMetaKeyFirstUsed = "nylas_key_first_used_at"
	// emailMetaKeyGrant is the hash of the grant the current key was first sent through; Nylas keys are per grant.
	emailMetaKeyGrant = "nylas_key_grant_hash"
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
	invoiceID, err := threadInvoiceID(ctx, p, threadID)
	if err != nil {
		return err
	}
	return lockInvoiceConversation(ctx, p, invoiceID)
}

// recordInvoiceThread records the invoice's dunning thread t, or moves on the live one of its provider thread; the
// thread's provider_thread_id is the only record of the provider's thread. A thread first recorded once the invoice
// is paid starts closed. It runs in the caller's transaction, after lockInvoiceConversation. The invoice row is
// locked, so a settlement either waits and then closes this thread, or commits before its status is read.
func recordInvoiceThread(ctx context.Context, p ServiceParams, t *emailthread.EmailThread) (string, error) {
	inv, err := p.InvoiceRepo.GetForUpdate(ctx, t.EntityID)
	if err != nil {
		return "", err
	}
	t.ThreadStatus = types.EmailThreadStatusOpen
	if invoiceSettled(inv) {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}
	return upsertProviderThread(ctx, p, t)
}

// closeSettledInvoiceThreads closes the invoice's dunning threads once its payment status settles it, and marks its
// open or broken promises kept. Every path that settles an owed invoice calls it in the transaction of its invoice
// update, after the invoice row, without the conversation lock (closeEntityThreads). The promise write's guard is
// the state filter: a settled invoice has none left to mark on a repeat.
func closeSettledInvoiceThreads(ctx context.Context, p ServiceParams, inv *invoice.Invoice) error {
	if !invoiceSettled(inv) {
		return nil
	}
	if err := closeEntityThreads(ctx, p, types.SystemEntityTypeInvoice, inv.ID); err != nil {
		return err
	}
	_, err := resolveInvoicePromises(ctx, p, inv.ID, types.SettledPromiseStates(), types.PromiseStateKept, types.PromiseResolvedPaymentSettled)
	return err
}

// invoiceSettled reports whether nothing is left to collect: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
}

// nylasClient is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func nylasClient(p ServiceParams) (*nylas.Client, error) {
	client, err := nylas.New(nylas.Config{APIKey: p.Config.Email.Nylas.APIKey, BaseURL: p.Config.Email.Nylas.BaseURL})
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Sending from connected mailboxes is not configured").Mark(ierr.ErrInvalidOperation)
	}
	return client, nil
}

// defaultNylasSender is the first connected mailbox for the billing entity in ctx, or nil when there is none or Nylas
// is off; playbooks will choose the sender instead. Mailboxes are environment-wide unless owned by an entity; one owned
// by another entity is never used, and the entity's own wins over the environment's. Without a webhook secret replies
// could not be received, so reminders stay on the shared sender.
func defaultNylasSender(ctx context.Context, p ServiceParams) (*connection.Connection, error) {
	if p.Config.Email.Nylas.APIKey == "" || p.Config.Email.Nylas.WebhookSecret == "" {
		return nil, nil
	}
	connections, err := p.ConnectionRepo.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	// Filtered into a new slice, so sorting leaves the listed (possibly cached) one as it was.
	mailboxes := lo.Filter(connections, func(c *connection.Connection, _ int) bool {
		return c.ProviderType == types.SecretProviderNylas && c.EncryptedSecretData.Nylas != nil && mailboxSendable(c)
	})
	sort.SliceStable(mailboxes, func(i, j int) bool {
		if !mailboxes[i].CreatedAt.Equal(mailboxes[j].CreatedAt) {
			return mailboxes[i].CreatedAt.Before(mailboxes[j].CreatedAt)
		}
		return mailboxes[i].ID < mailboxes[j].ID
	})
	entityID := types.GetBillingEntityID(ctx)
	var shared *connection.Connection
	for _, conn := range mailboxes {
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

// nylasMailboxUsable reports a published, connected Nylas mailbox with a grant.
func nylasMailboxUsable(conn *connection.Connection) bool {
	return conn.ProviderType == types.SecretProviderNylas && conn.EncryptedSecretData.Nylas != nil &&
		conn.Status == types.StatusPublished && mailboxSendable(conn)
}

// primaryConnection reads a published connection from the primary, past the cache, in a short transaction of its own.
func primaryConnection(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, error) {
	var conn *connection.Connection
	err := p.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		conn, err = currentConnection(txCtx, p, connectionID)
		return err
	})
	if err == nil && conn.Status != types.StatusPublished {
		return nil, ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", connectionID).Mark(ierr.ErrNotFound)
	}
	return conn, err
}

// mailboxSendable reports a mailbox that is connected: not awaiting reconnection and not being removed.
func mailboxSendable(conn *connection.Connection) bool {
	return metadataString(conn.Metadata, "sender_status") == "connected"
}

// nylasGrant loads a connected mailbox and its decrypted grant id. A mailbox that reads as lost is read again from the
// primary, past the cache, before it is reported lost: a lagging replica can still show a reconnected one as expired.
func nylasGrant(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, string, error) {
	conn, err := p.ConnectionRepo.Get(ctx, connectionID)
	if ierr.IsNotFound(err) || (err == nil && !nylasMailboxUsable(conn)) {
		conn, err = primaryConnection(ctx, p, connectionID)
	}
	if err != nil {
		return nil, "", err
	}
	if !nylasMailboxUsable(conn) {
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
