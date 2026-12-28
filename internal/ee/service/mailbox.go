package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// Connected mailboxes (Nylas connections) as both the email engine and dunning collections use them: the engine
// sends queued emails from one, collections records the conversations they start.

// NylasGrantLockWait bounds the wait for a mailbox's or a grant's lock, held only while a mailbox is stored, removed
// or its grant revoked.
var NylasGrantLockWait = 10 * time.Second

// Metadata keys on an email log sent from a connected mailbox, which its connection_id names.
const (
	// EmailMetaSendAttempt numbers retries after Nylas rate limited a send, to give each a fresh idempotency key.
	EmailMetaSendAttempt = "nylas_send_attempt"
	// EmailMetaKeyFirstUsed holds when the current idempotency key was first sent to Nylas (RFC 3339).
	EmailMetaKeyFirstUsed = "nylas_key_first_used_at"
	// EmailMetaKeyGrant is the hash of the grant the current key was first sent through; Nylas keys are per grant.
	EmailMetaKeyGrant = "nylas_key_grant_hash"
)

// RequireNylasClient is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func RequireNylasClient(p ServiceParams) (*nylas.Client, error) {
	if p.NylasClient == nil {
		return nil, ierr.NewError("nylas is not configured").WithHint("Connected mailboxes are not configured").Mark(ierr.ErrInvalidOperation)
	}

	return p.NylasClient, nil
}

// MailboxStatusOf reads a Nylas connection's MailboxStatus from its metadata.
func MailboxStatusOf(conn *connection.Connection) types.MailboxStatus {
	return types.MailboxStatus(utils.MapString(conn.Metadata, types.MailboxMetaSenderStatus))
}

// mailboxLockKey is the advisory lock of a mailbox: shared while sending from it, exclusive while it changes.
func mailboxLockKey(id string) string {
	return "nylas_mailbox:" + id
}

// LockMailbox holds the mailbox's lock until the transaction ends. Sends share it, so they never wait for each other;
// a change takes it exclusively and waits for the sends in flight, and a send after the change reads the new mailbox.
func LockMailbox(ctx context.Context, p ServiceParams, id string, exclusive bool) error {
	lock := p.DB.LockSharedWithWait
	if exclusive {
		lock = p.DB.LockWithWait
	}

	if err := lock(ctx, postgres.LockRequest{Key: mailboxLockKey(id), Timeout: lo.ToPtr(NylasGrantLockWait)}); err != nil {
		return ierr.WithError(err).WithHint("The mailbox is being updated; try again").Mark(ierr.ErrServiceUnavailable)
	}

	return nil
}

// CurrentConnection reads a connection, archived or not, in the transaction in ctx: from the primary, past the cache.
func CurrentConnection(ctx context.Context, p ServiceParams, id string) (*connection.Connection, error) {
	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs, filter.AnyStatus = []string{id}, true

	conns, err := p.ConnectionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	if len(conns) == 0 {
		return nil, ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", id).Mark(ierr.ErrNotFound)
	}

	return conns[0], nil
}

// MailboxHoldsGrant holds the mailbox's lock until the transaction ends, exclusive and with its row locked when
// forUpdate, and reports whether it is still published with the grant whose hash is grantHash. A missing mailbox does
// not hold it. Outside a transaction it only checks.
func MailboxHoldsGrant(ctx context.Context, p ServiceParams, id, grantHash string, forUpdate bool) (bool, error) {
	var conn *connection.Connection

	err := p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := LockMailbox(txCtx, p, id, forUpdate); err != nil {
			return err
		}

		var err error
		if forUpdate {
			conn, err = p.ConnectionRepo.GetForUpdate(txCtx, id)
		} else {
			conn, err = CurrentConnection(txCtx, p, id)
		}

		return err
	})
	if ierr.IsNotFound(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return conn.Status == types.StatusPublished && utils.MapString(conn.Metadata, "grant_hash") == grantHash, nil
}

// PatchMailboxMetadata writes patch, and secret when not nil, over the stored mailbox read under its row lock, so keys
// patch does not name keep their stored values: a concurrent reconnect's grant is never written back stale. conn is
// updated to match.
func PatchMailboxMetadata(ctx context.Context, p ServiceParams, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	return p.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := LockMailbox(txCtx, p, conn.ID, true); err != nil {
			return err
		}

		cur, err := p.ConnectionRepo.GetForUpdate(txCtx, conn.ID)
		if err != nil {
			return err
		}

		if cur.Status != types.StatusPublished {
			return ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", conn.ID).Mark(ierr.ErrNotFound)
		}

		cur.Metadata = lo.Assign(map[string]interface{}{}, cur.Metadata, patch)
		if secret != nil {
			cur.EncryptedSecretData = *secret
		}

		cur.UpdatedAt, cur.UpdatedBy = clock.Now(), types.GetUserID(txCtx)

		if err := p.ConnectionRepo.Update(txCtx, cur); err != nil {
			return err
		}

		conn.Metadata, conn.EncryptedSecretData = cur.Metadata, cur.EncryptedSecretData

		return nil
	})
}

// DefaultNylasSender is the first connected mailbox for the billing entity in ctx, or nil when there is none or Nylas
// is off; playbooks will choose the sender instead. Mailboxes are environment-wide unless owned by an entity; one owned
// by another entity is never used, and the entity's own wins over the environment's. Without a webhook secret replies
// could not be received, so reminders stay on the shared sender.
func DefaultNylasSender(ctx context.Context, p ServiceParams) (*connection.Connection, error) {
	if p.Config.Email.Nylas.APIKey == "" || p.Config.Email.Nylas.WebhookSecret == "" {
		return nil, nil
	}

	connections, err := p.ConnectionRepo.ListAllPublished(ctx)
	if err != nil {
		return nil, err
	}
	// Filtered into a new slice, so sorting leaves the listed (possibly cached) one as it was.
	mailboxes := lo.Filter(connections, func(c *connection.Connection, _ int) bool {
		return c.ProviderType == types.SecretProviderNylas && c.EncryptedSecretData.Nylas != nil && MailboxSendable(c)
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
		conn.Status == types.StatusPublished && MailboxSendable(conn)
}

// primaryConnection reads a published connection from the primary, past the cache, in a short transaction of its own.
func primaryConnection(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, error) {
	var conn *connection.Connection

	err := p.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error

		conn, err = CurrentConnection(txCtx, p, connectionID)

		return err
	})
	if err == nil && conn.Status != types.StatusPublished {
		return nil, ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", connectionID).Mark(ierr.ErrNotFound)
	}

	return conn, err
}

// MailboxSendable reports a mailbox that is connected: not awaiting reconnection and not being removed.
func MailboxSendable(conn *connection.Connection) bool {
	return MailboxStatusOf(conn) == types.MailboxStatusConnected
}

// NylasGrant loads a connected mailbox and its decrypted grant id. A mailbox that reads as lost is read again from the
// primary, past the cache, before it is reported lost: a lagging replica can still show a reconnected one as expired.
func NylasGrant(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, string, error) {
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
