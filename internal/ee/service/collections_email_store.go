package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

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
