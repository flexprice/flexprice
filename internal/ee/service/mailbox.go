package service

import (
	"context"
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

// MailboxService owns the connected Nylas mailboxes: connecting them through their provider's sign-in, their grants,
// and removing them.
type MailboxService interface {
	// StartOAuth returns the provider sign-in URL that connects a mailbox.
	StartOAuth(ctx context.Context, req *dto.StartMailboxOAuthRequest) (*dto.StartMailboxOAuthResponse, error)

	// CompleteOAuth connects the mailbox of a sign-in the calling user started in this environment.
	CompleteOAuth(ctx context.Context, req *dto.CompleteMailboxOAuthRequest) (*dto.CompleteMailboxOAuthResponse, error)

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
	return &mailboxService{client: client, connections: connections, db: db, encryption: encryption, config: cfg, logger: log}
}

func (s *mailboxService) SetConnectionService(connections ConnectionService) {
	s.connectionService = connections
}

// grantLockWait bounds the wait for a grant's lock, held only while a mailbox is stored or its grant revoked.
var grantLockWait = 10 * time.Second

// grantLockKeyPrefix keys the advisory lock held while a Nylas grant is stored on a mailbox or revoked, by grant hash.
const grantLockKeyPrefix = "nylas_grant:"

// nylasClient is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func (s *mailboxService) nylasClient() (nylas.Client, error) {
	if s.client == nil {
		return nil, ierr.NewError("nylas is not configured").WithHint("Connected mailboxes are not configured").Mark(ierr.ErrInvalidOperation)
	}

	return s.client, nil
}

// patchMetadata writes patch, and secret when not nil, over the stored mailbox read under its row lock, so keys patch
// does not name keep their stored values: a concurrent reconnect's grant is never written back stale. conn is updated
// to match.
func (s *mailboxService) patchMetadata(ctx context.Context, conn *connection.Connection, patch map[string]interface{}, secret *types.ConnectionMetadata) error {
	return s.db.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.connections.GetForUpdate(txCtx, conn.ID)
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

		if err := s.connections.Update(txCtx, cur); err != nil {
			return err
		}

		conn.Metadata, conn.EncryptedSecretData = cur.Metadata, cur.EncryptedSecretData

		return nil
	})
}

// Delete marks the mailbox disconnected before revoking, since a revoke cannot roll back with the database.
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
	client, clientErr := s.nylasClient()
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
		return ierr.NewError("mailbox changed").
			WithHint("The mailbox was reconnected while it was being removed; try removing it again").
			Mark(ierr.ErrVersionConflict)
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

// underGrantLock runs fn in a transaction holding the grant's lock, once the mailbox is confirmed to still hold the
// grant. Removals and connections of a grant take its lock, so two removals cannot each see the other as its holder.
func (s *mailboxService) underGrantLock(ctx context.Context, id, grantHash string, fn func(context.Context) error) error {
	return s.db.WithTx(ctx, func(txCtx context.Context) error {
		lock := postgres.LockRequest{Key: grantLockKeyPrefix + grantHash, Timeout: lo.ToPtr(grantLockWait)}
		if err := s.db.LockWithWait(txCtx, lock); err != nil {
			return ierr.WithError(err).WithHint("The mailbox is being updated; try removing it again").Mark(ierr.ErrServiceUnavailable)
		}

		current, err := s.holdsGrant(txCtx, id, grantHash)
		if err != nil {
			return err
		}

		if !current {
			return ierr.NewError("mailbox changed").
				WithHint("The mailbox was reconnected while it was being removed; try removing it again").
				Mark(ierr.ErrVersionConflict)
		}

		return fn(txCtx)
	})
}

// holdsGrant locks the mailbox's row until the transaction ends and reports whether it
// is still published with the grant whose hash is grantHash. A missing mailbox does not hold it.
func (s *mailboxService) holdsGrant(ctx context.Context, id, grantHash string) (bool, error) {
	conn, err := s.connections.GetForUpdate(ctx, id)
	if ierr.IsNotFound(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return conn.Status == types.StatusPublished && utils.MapString(conn.Metadata, "grant_hash") == grantHash, nil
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
