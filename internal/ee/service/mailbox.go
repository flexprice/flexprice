package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// MailboxLockWait bounds the wait for a mailbox's or a grant's lock, held only while a mailbox is stored, sent from or
// its grant revoked.
var MailboxLockWait = 10 * time.Second

// MailboxService owns the connected Nylas mailboxes: their grants, locks and status, and removing them.
type MailboxService interface {
	// StartOAuth returns the provider sign-in URL that connects a mailbox.
	StartOAuth(ctx context.Context, req *dto.StartMailboxOAuthRequest) (*dto.StartMailboxOAuthResponse, error)

	// CompleteOAuth connects the mailbox of a sign-in the calling user started in this environment.
	CompleteOAuth(ctx context.Context, req *dto.CompleteMailboxOAuthRequest) (*dto.CompleteMailboxOAuthResponse, error)

	// Client is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
	Client() (nylas.Client, error)

	// HoldsGrant locks the mailbox, and its row when forUpdate, until the transaction ends, and reports whether it is
	// still published with the grant whose hash is grantHash. A missing mailbox does not hold it.
	HoldsGrant(ctx context.Context, id, grantHash string, forUpdate bool) (bool, error)

	// Grant is a sendable mailbox and its decrypted grant ID, read from the primary.
	Grant(ctx context.Context, connectionID string) (*connection.Connection, string, error)

	// GrantHolders are the Nylas mailboxes, in any tenant or environment, holding the grant whose hash is grantHash,
	// keyed by connection ID.
	GrantHolders(ctx context.Context, grantHash string) (map[string]*connection.Connection, error)

	// MarkGrantDisconnected marks every mailbox holding the grant for reauthorization, except one authorized again
	// after expiredAt.
	MarkGrantDisconnected(ctx context.Context, grantID string, expiredAt time.Time) error

	// current reads the mailbox, published or archived, for the email sends of this package.
	current(ctx context.Context, id string) (*connection.Connection, error)

	// defaultSender is the mailbox reminders send from, or nil when they stay on the shared sender.
	defaultSender(ctx context.Context) (*connection.Connection, error)

	// Delete removes a mailbox and revokes its grant at Nylas unless another mailbox holds it.
	Delete(ctx context.Context, id string) error

	// SetConnectionService gives CompleteOAuth the service that creates a new mailbox's connection. It is set once at
	// startup, because ConnectionService is built from the ServiceParams that hold this service.
	SetConnectionService(connections ConnectionService)
}

type mailboxService struct {
	client            nylas.Client
	connections       connection.Repository
	connectionService ConnectionService
	db                postgres.IClient
	encryption        security.EncryptionService
	config            *config.Configuration
	logger            *logger.Logger
	now               func() time.Time
}

// NewMailboxService takes a nil client when Nylas is not configured.
func NewMailboxService(
	client nylas.Client,
	connections connection.Repository,
	db postgres.IClient,
	encryption security.EncryptionService,
	cfg *config.Configuration,
	log *logger.Logger,
) MailboxService {
	return &mailboxService{client: client, connections: connections, db: db, encryption: encryption, config: cfg, logger: log, now: clock.Now}
}

func (s *mailboxService) SetConnectionService(connections ConnectionService) {
	s.connectionService = connections
}

func usable(conn *connection.Connection) bool {
	return conn.ProviderType == types.SecretProviderNylas && conn.EncryptedSecretData.Nylas != nil &&
		conn.Status == types.StatusPublished && conn.MailboxSendable()
}

func connectionNotFound(id string) error {
	return ierr.NewError("connection not found").WithHintf("Connection with ID %s was not found", id).Mark(ierr.ErrNotFound)
}

// grantLockKeyPrefix keys the advisory lock held while a Nylas grant is stored on a mailbox or revoked, by grant hash.
const grantLockKeyPrefix = "nylas_grant:"

// Client is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func (s *mailboxService) Client() (nylas.Client, error) {
	if s.client == nil {
		return nil, ierr.NewError("nylas is not configured").WithHint("Connected mailboxes are not configured").Mark(ierr.ErrInvalidOperation)
	}

	return s.client, nil
}

// lock is shared by sends and exclusive for a change, held until the transaction ends.
func (s *mailboxService) lock(ctx context.Context, id string, exclusive bool) error {
	lock := s.db.LockSharedWithWait
	if exclusive {
		lock = s.db.LockWithWait
	}

	if err := lock(ctx, postgres.LockRequest{Key: "nylas_mailbox:" + id, Timeout: lo.ToPtr(MailboxLockWait)}); err != nil {
		return ierr.WithError(err).WithHint("The mailbox is being updated; try again").Mark(ierr.ErrServiceUnavailable)
	}

	return nil
}

func (s *mailboxService) current(ctx context.Context, id string) (*connection.Connection, error) {
	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs = []string{id}
	filter.Filters = []*types.FilterCondition{types.ConnectionStatusIn(types.StatusPublished, types.StatusArchived)}

	conns, err := s.connections.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	if len(conns) == 0 {
		return nil, connectionNotFound(id)
	}

	return conns[0], nil
}

func (s *mailboxService) HoldsGrant(ctx context.Context, id, grantHash string, forUpdate bool) (bool, error) {
	var conn *connection.Connection

	err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lock(txCtx, id, forUpdate); err != nil {
			return err
		}

		var err error
		if forUpdate {
			conn, err = s.connections.GetForUpdate(txCtx, id)
		} else {
			conn, err = s.current(txCtx, id)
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

// patchMetadata writes patch, and secret when not nil, over the stored mailbox read under its row lock, so keys patch
// does not name keep their stored values: a concurrent reconnect's grant is never written back stale. conn is updated
// to match.
func (s *mailboxService) patchMetadata(ctx context.Context, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	return s.db.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.lock(txCtx, conn.ID, true); err != nil {
			return err
		}

		cur, err := s.connections.GetForUpdate(txCtx, conn.ID)
		if err != nil {
			return err
		}

		if cur.Status != types.StatusPublished {
			return connectionNotFound(conn.ID)
		}

		cur.Metadata = lo.Assign(map[string]interface{}{}, cur.Metadata, patch)
		if secret != nil {
			cur.EncryptedSecretData = *secret
		}

		cur.UpdatedAt, cur.UpdatedBy = clock.Now(), types.GetUserID(txCtx)

		if err := s.connections.Update(txCtx, cur); err != nil {
			return err
		}

		conn.Metadata, conn.EncryptedSecretData = cur.Metadata, cur.EncryptedSecretData

		return nil
	})
}

// defaultSender picks the oldest sendable mailbox in the billing entity's scope. Reminders stay on the shared sender
// while replies cannot be received (no webhook secret), without a Nylas client, and in local mode, which writes emails
// to disk instead of sending them.
func (s *mailboxService) defaultSender(ctx context.Context) (*connection.Connection, error) {
	if s.client == nil || s.config.Email.Nylas.WebhookSecret == "" ||
		s.config.Email.Provider == string(types.EmailProviderLocal) {
		return nil, nil
	}

	connections, err := s.connections.ListPublishedInScope(ctx)
	if err != nil {
		return nil, err
	}

	// A new slice, so sorting leaves the cached list as it was.
	mailboxes := lo.Filter(connections, func(c *connection.Connection, _ int) bool {
		return c.ProviderType == types.SecretProviderNylas && c.EncryptedSecretData.Nylas != nil && c.MailboxSendable()
	})
	sort.SliceStable(mailboxes, func(i, j int) bool {
		if !mailboxes[i].CreatedAt.Equal(mailboxes[j].CreatedAt) {
			return mailboxes[i].CreatedAt.Before(mailboxes[j].CreatedAt)
		}

		return mailboxes[i].ID < mailboxes[j].ID
	})

	if len(mailboxes) == 0 {
		return nil, nil
	}

	return mailboxes[0], nil
}

// Grant reads the primary: a cached or replica copy can still show a removed or reconnected mailbox as it was.
func (s *mailboxService) Grant(ctx context.Context, connectionID string) (*connection.Connection, string, error) {
	conn, err := s.primaryConnection(ctx, connectionID)
	if err != nil {
		return nil, "", err
	}

	if !usable(conn) {
		return nil, "", ierr.NewError("mailbox is not connected").
			WithHint("Reconnect the mailbox this email is sent from").
			Mark(ierr.ErrInvalidOperation)
	}

	grantID, err := s.encryption.Decrypt(conn.EncryptedSecretData.Nylas.GrantID)
	if err != nil {
		return nil, "", ierr.WithError(err).WithHint("Could not read the mailbox grant").Mark(ierr.ErrInternal)
	}

	return conn, grantID, nil
}

func (s *mailboxService) primaryConnection(ctx context.Context, connectionID string) (*connection.Connection, error) {
	var conn *connection.Connection

	err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		var err error

		conn, err = s.current(txCtx, connectionID)

		return err
	})
	if err == nil && conn.Status != types.StatusPublished {
		return nil, connectionNotFound(connectionID)
	}

	return conn, err
}

// GrantHolders reads the writer: a mailbox committed moments ago may not have reached a replica yet.
func (s *mailboxService) GrantHolders(ctx context.Context, grantHash string) (map[string]*connection.Connection, error) {
	conns, err := s.connections.List(types.WithForceWriter(ctx), &types.ConnectionFilter{
		ProviderType: types.SecretProviderNylas, GrantHash: grantHash, AcrossTenants: true,
	})
	if err != nil {
		return nil, err
	}

	return lo.KeyBy(conns, func(c *connection.Connection) string { return c.ID }), nil
}

// MarkGrantDisconnected reads the holders under the grant's lock, so a mailbox being stored with the grant commits
// first and is marked too. It tries every holder and returns the first failure after, so Nylas redelivers and the
// holders already marked stay marked.
func (s *mailboxService) MarkGrantDisconnected(ctx context.Context, grantID string, expiredAt time.Time) error {
	if grantID == "" {
		return nil
	}

	grantHash := s.encryption.Hash(grantID)

	var holders map[string]*connection.Connection

	err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + grantHash, Timeout: lo.ToPtr(MailboxLockWait)}
		if err := s.db.LockWithWait(txCtx, lock); err != nil {
			return err
		}

		var err error
		holders, err = s.GrantHolders(txCtx, grantHash)

		return err
	})
	if err != nil {
		return err
	}

	var firstErr error

	for _, h := range holders {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, h.TenantID), h.EnvironmentID)

		err := s.db.WithTx(envCtx, func(txCtx context.Context) error {
			return s.markReauthRequired(txCtx, h.ID, grantHash, expiredAt)
		})
		if err == nil {
			continue
		}

		s.logger.Error(envCtx, "could not mark a mailbox of an expired grant disconnected", "error", err, "connection_id", h.ID)

		if firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

// markReauthRequired re-checks the grant under the row lock, so a reconnect that installed a new grant meanwhile is
// left alone. A mailbox being removed stays marked so. Nylas keeps the grant ID through a reauthorization, so an
// expiry delivered late or again must not undo a reauthorization made after it.
func (s *mailboxService) markReauthRequired(ctx context.Context, id, grantHash string, expiredAt time.Time) error {
	held, err := s.HoldsGrant(ctx, id, grantHash, true)
	if err != nil || !held {
		return err
	}

	conn, err := s.connections.GetForUpdate(ctx, id)
	if err != nil {
		return err
	}

	if conn.MailboxStatus() == types.MailboxStatusDisconnected {
		return nil
	}

	authorizedAt, err := time.Parse(time.RFC3339, utils.MapString(conn.Metadata, types.MailboxMetaAuthorizedAt))
	if err == nil && authorizedAt.After(expiredAt) {
		s.logger.Info(ctx, "mailbox was authorized again after its grant expired, keeping it connected", "connection_id", id)
		return nil
	}

	if err := s.patchMetadata(ctx, conn, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)}, nil); err != nil {
		return err
	}

	s.logger.Info(ctx, "mailbox grant disconnected", "connection_id", id)

	return nil
}

// Delete marks the mailbox disconnected before revoking, since a revoke cannot roll back with the database: a removal
// that stops after the revoke leaves it reading as such, and removing it again finishes. Each step rechecks, under the
// grant's lock, that the mailbox still holds the grant it read.
func (s *mailboxService) Delete(ctx context.Context, id string) error {
	conn, err := s.connections.Get(ctx, id)
	if err != nil {
		return err
	}

	if conn.ProviderType != types.SecretProviderNylas {
		return ierr.NewError("mailbox not found").WithHint("Mailbox was not found").Mark(ierr.ErrNotFound)
	}

	// The grant is read from the row, even while the mailbox awaits reauthorization, so removing it revokes the grant.
	grantID, grantErr := s.storedGrantID(conn)

	readHash := utils.MapString(conn.Metadata, "grant_hash") // still fenced when the grant cannot be read
	if grantErr == nil {
		readHash = s.encryption.Hash(grantID)
	}

	// Without Nylas configured the grant cannot be revoked, which must not stop the mailbox being removed.
	client, clientErr := s.Client()
	if clientErr != nil && grantErr == nil {
		s.logger.Error(ctx, "removing a mailbox without revoking its grant", "error", clientErr, "connection_id", id)
	}

	ctx = connection.WithOwner(ctx, conn)

	if readHash == "" {
		conn.Status = types.StatusArchived
		return s.connections.Delete(ctx, conn)
	}

	// A revoke cannot roll back with the database, so the mailbox is first marked disconnected, which nothing sends
	// from and a reconnect refuses: a removal that stops after the revoke leaves it reading as such, and removing it
	// again finishes. Each step rechecks, under the grant's lock, that the mailbox still holds the grant it read.
	disconnecting := map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusDisconnected)}

	if err := s.underGrantLock(ctx, id, readHash, func(txCtx context.Context) error {
		return s.patchMetadata(txCtx, conn, disconnecting, nil)
	}); err != nil {
		return err
	}

	conn.Status = types.StatusArchived

	// Not cancelled with the request, so a revoke Nylas applied is followed by the archive.
	return s.underGrantLock(context.WithoutCancel(ctx), id, readHash, func(txCtx context.Context) error {
		if err := s.requireDisconnecting(txCtx, id); err != nil {
			return err
		}

		if grantErr == nil && clientErr == nil {
			if err := s.revokeGrantIfUnshared(txCtx, client, id, grantID, readHash); err != nil {
				return ierr.WithError(err).WithHint("Could not disconnect the mailbox; try removing it again").Mark(ierr.ErrServiceUnavailable)
			}
		}

		return s.connections.Delete(txCtx, conn)
	})
}

// requireDisconnecting confirms, under the row lock underGrantLock took, that the mailbox is still marked for removal.
func (s *mailboxService) requireDisconnecting(ctx context.Context, id string) error {
	cur, err := s.connections.GetForUpdate(ctx, id)
	if err != nil {
		return err
	}

	if cur.MailboxStatus() != types.MailboxStatusDisconnected {
		return mailboxErrMailboxChanged()
	}

	return nil
}

// storedGrantID decrypts the grant stored on a mailbox, whatever its sender status.
func (s *mailboxService) storedGrantID(conn *connection.Connection) (string, error) {
	if conn.EncryptedSecretData.Nylas == nil || conn.EncryptedSecretData.Nylas.GrantID == "" {
		return "", ierr.NewError("mailbox has no grant").Mark(ierr.ErrNotFound)
	}

	return s.encryption.Decrypt(conn.EncryptedSecretData.Nylas.GrantID)
}

func mailboxErrMailboxChanged() error {
	return ierr.NewError("mailbox changed").
		WithHint("The mailbox was reconnected while it was being removed; try removing it again").
		Mark(ierr.ErrVersionConflict)
}

// underGrantLock runs fn in a transaction holding the grant's lock, once the mailbox is confirmed to still hold the
// grant. Removals and connections of a grant take its lock, so two removals cannot each see the other as its holder.
func (s *mailboxService) underGrantLock(ctx context.Context, id, grantHash string, fn func(context.Context) error) error {
	return s.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + grantHash, Timeout: lo.ToPtr(MailboxLockWait)}
		if err := s.db.LockWithWait(txCtx, lock); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try removing it again").Mark(ierr.ErrServiceUnavailable)
		}

		current, err := s.HoldsGrant(txCtx, id, grantHash, true)
		if err != nil {
			return err
		}

		if !current {
			return mailboxErrMailboxChanged()
		}

		return fn(txCtx)
	})
}

// revokeGrantIfUnshared revokes grantID at Nylas unless a published Nylas mailbox other than connectionID, in any
// tenant or environment, holds it. It counts, so no other tenant's row data is read. The caller holds the grant's lock,
// so no mailbox can store the grant between the check and the revoke.
func (s *mailboxService) revokeGrantIfUnshared(ctx context.Context, client nylas.Client, connectionID, grantID, grantHash string) error {
	shared, err := s.connections.Count(ctx, &types.ConnectionFilter{
		ProviderType:  types.SecretProviderNylas,
		GrantHash:     grantHash,
		AcrossTenants: true,
		Filters: []*types.FilterCondition{{
			Field:    lo.ToPtr("id"),
			Operator: lo.ToPtr(types.NOT_IN),
			DataType: lo.ToPtr(types.DataTypeArray),
			Value:    &types.Value{Array: []string{connectionID}},
		}},
	})
	if err != nil || shared > 0 {
		return err
	}

	return client.RevokeGrant(ctx, grantID)
}
