package service

import (
	"context"
	"errors"
	"strings"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// ForEachConnection runs fn for each published connection of the provider with its owner entity in ctx and joins the failures.
func ForEachConnection(ctx context.Context, repo connection.Repository, provider types.SecretProvider, fn func(context.Context, *connection.Connection) error) error {
	all, err := repo.ListAllPublished(ctx)
	if err != nil {
		return err
	}
	conns := lo.Filter(all, func(c *connection.Connection, _ int) bool { return c.ProviderType == provider })
	if len(conns) == 0 {
		return ierr.NewError("connection not found").
			WithHintf("Connection with provider %s was not found in this environment", provider).
			Mark(ierr.ErrNotFound)
	}

	var errs []error
	for _, c := range conns {
		if err := fn(connection.WithOwner(ctx, c), c); err != nil {
			errs = append(errs, ierr.WithError(err).
				WithReportableDetails(map[string]any{"connection_id": c.ID}).
				Error())
		}
	}
	return errors.Join(errs...)
}

// requireNoDuplicateConnection rejects a second published connection of the provider for the owner; storage and
// Nylas mailboxes (one connection per mailbox, see requireNewMailbox) are exempt.
func requireNoDuplicateConnection(ctx context.Context, repo connection.Repository, provider types.SecretProvider, owner *string) error {
	if connection.IsStorageProvider(provider) || provider == types.SecretProviderNylas {
		return nil
	}
	existing, err := repo.List(ctx, &types.ConnectionFilter{
		QueryFilter:     types.NewNoLimitPublishedQueryFilter(),
		ProviderType:    provider,
		BillingEntityID: lo.FromPtr(owner),
	})
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return errConnectionExists(ctx, existing[0], owner)
	}
	return nil
}

// requireNewMailbox rejects a second published Nylas connection for the same mailbox in the environment. Several
// mailboxes may be connected, each as its own connection, so the owner-level rule above exempts Nylas. The mailbox lock
// serializes concurrent creates; it must run inside the transaction that creates the connection.
func requireNewMailbox(ctx context.Context, p ServiceParams, address string) error {
	address = strings.ToLower(strings.TrimSpace(address))
	if address == "" {
		return ierr.NewError("mailbox address is required").
			WithHint("A mailbox connection needs the mailbox's email address").
			Mark(ierr.ErrValidation)
	}
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: "nylas_mailbox:" + tenantID + ":" + envID + ":" + address}); err != nil {
		return err
	}
	rows, err := p.DB.Writer(ctx).QueryContext(ctx, `
		SELECT id FROM connections
		WHERE tenant_id = $1 AND environment_id = $2 AND provider_type = 'nylas' AND status = 'published'
		  AND lower(metadata->>'email_address') = $3
		LIMIT 1`, tenantID, envID, address)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to check the mailbox").Mark(ierr.ErrDatabase)
	}
	existing, err := scanReturnedID(rows, "Failed to check the mailbox")
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return ierr.NewError("mailbox already connected").
		WithHint("This mailbox is already connected in this environment").
		WithReportableDetails(map[string]any{"existing_connection_id": existing}).
		Mark(ierr.ErrAlreadyExists)
}

// hasPublishedConnection reports whether the environment has any published connection of the provider.
func hasPublishedConnection(ctx context.Context, repo connection.Repository, provider types.SecretProvider) (bool, error) {
	all, err := repo.ListAllPublished(ctx)
	if err != nil {
		return false, err
	}
	return lo.ContainsBy(all, func(c *connection.Connection) bool { return c.ProviderType == provider }), nil
}
