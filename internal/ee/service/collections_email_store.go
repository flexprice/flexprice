package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// nylasClient is the deployment's Nylas client, or an invalid-operation error when Nylas is not configured.
func nylasClient(p ServiceParams) (*nylas.Client, error) {
	if p.NylasClient == nil {
		return nil, ierr.NewError("nylas is not configured").WithHint("Sending from connected mailboxes is not configured").Mark(ierr.ErrInvalidOperation)
	}
	return p.NylasClient, nil
}

// nylasGrant loads a connected mailbox and its decrypted grant id.
func nylasGrant(ctx context.Context, p ServiceParams, connectionID string) (*connection.Connection, string, error) {
	conn, err := p.ConnectionRepo.Get(ctx, connectionID)
	if err != nil {
		return nil, "", err
	}
	if conn.ProviderType != types.SecretProviderNylas || conn.EncryptedSecretData.Nylas == nil || conn.Status != types.StatusPublished ||
		mailboxStatus(conn) == types.MailboxStatusReauthRequired {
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
