//go:build pgintegration

package ent_test

import (
	"context"
	"testing"

	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	domainConnection "github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

func connectionFixture(t *testing.T) (*reminderFixture, domainConnection.Repository) {
	f := pinnedFixture(t)
	t.Cleanup(func() {
		_, err := f.client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM connections WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(f.ctx), types.GetTenantID(f.other)}))
		require.NoError(t, err)
	})
	return f, entrepo.NewConnectionRepository(f.client, logger.NewNoopLogger(), testutil.NewInMemoryRedis())
}

func createMailbox(ctx context.Context, t *testing.T, repo domainConnection.Repository, address, grantHash string) *domainConnection.Connection {
	t.Helper()
	c := &domainConnection.Connection{
		ID: types.GenerateUUIDWithPrefix("conn"), Name: address, ProviderType: types.SecretProviderNylas,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc-" + grantHash}},
		Metadata:            map[string]interface{}{"email_address": address, "grant_hash": grantHash},
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.Create(ctx, c))
	return c
}

// The grant-hash filter sees a holder in another tenant only with the cross-tenant flag, and never an excluded or
// archived connection.
func TestConnectionListByGrantHash(t *testing.T) {
	f, repo := connectionFixture(t)
	hash := "hash-" + f.run
	mine := createMailbox(f.ctx, t, repo, "ar-"+f.run+"@flex.test", hash)
	createMailbox(f.ctx, t, repo, "ar2-"+f.run+"@flex.test", "hash-unrelated-"+f.run)

	elsewhere := &types.ConnectionFilter{ProviderType: types.SecretProviderNylas, GrantHash: hash, AcrossTenants: true,
		Filters: []*types.FilterCondition{{
			Field: lo.ToPtr("id"), Operator: lo.ToPtr(types.NOT_IN), DataType: lo.ToPtr(types.DataTypeArray),
			Value: &types.Value{Array: []string{mine.ID}},
		}},
	}
	n, err := repo.Count(f.ctx, elsewhere)
	require.NoError(t, err)
	require.Zero(t, n, "the connection itself is not another holder")

	theirs := createMailbox(f.other, t, repo, "ar-"+f.run+"@flex.test", hash)
	n, err = repo.Count(f.ctx, elsewhere)
	require.NoError(t, err)
	require.Equal(t, 1, n, "a connection in another tenant holds the grant")
	scoped := *elsewhere
	scoped.AcrossTenants = false
	n, err = repo.Count(f.ctx, &scoped)
	require.NoError(t, err)
	require.Zero(t, n, "without the flag only the tenant in ctx is read")
	holders, err := repo.List(f.ctx, &types.ConnectionFilter{GrantHash: hash, AcrossTenants: true})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{mine.ID, theirs.ID}, lo.Map(holders, func(c *domainConnection.Connection, _ int) string { return c.ID }),
		"routing a Nylas notification lists the grant's holders in every tenant")

	require.NoError(t, repo.Delete(f.other, theirs))
	n, err = repo.Count(f.ctx, elsewhere)
	require.NoError(t, err)
	require.Zero(t, n, "an archived connection no longer holds it")
}

// The locking read returns the row, archived or not, only in its own tenant and environment.
func TestConnectionLockingReads(t *testing.T) {
	f, repo := connectionFixture(t)
	mailbox := createMailbox(f.ctx, t, repo, "ar-"+f.run+"@flex.test", "hash-"+f.run)
	require.NoError(t, f.client.WithTx(f.ctx, func(txCtx context.Context) error {
		locked, err := repo.GetForUpdate(txCtx, mailbox.ID)
		require.NoError(t, err)
		require.Equal(t, "hash-"+f.run, locked.Metadata["grant_hash"])
		return nil
	}))
	_, err := repo.GetForUpdate(f.otherEnv, mailbox.ID)
	require.True(t, ierr.IsNotFound(err), "another environment does not see the mailbox")
	_, err = repo.GetForUpdate(f.other, mailbox.ID)
	require.True(t, ierr.IsNotFound(err), "another tenant does not see the mailbox")

	require.NoError(t, repo.Delete(f.ctx, mailbox))
	archived, err := repo.GetForUpdate(f.ctx, mailbox.ID)
	require.NoError(t, err)
	require.Equal(t, types.StatusArchived, archived.Status)
}

// An empty status list is no status condition: Postgres skips it, so List and Count keep only published connections.
func TestConnectionEmptyStatusListKeepsThePublishedDefault(t *testing.T) {
	f, repo := connectionFixture(t)
	live := createMailbox(f.ctx, t, repo, "live-"+f.run+"@flex.test", "hash-live-"+f.run)
	gone := createMailbox(f.ctx, t, repo, "gone-"+f.run+"@flex.test", "hash-gone-"+f.run)
	require.NoError(t, repo.Delete(f.ctx, gone))

	filter := types.NewNoLimitConnectionFilter()
	filter.ConnectionIDs = []string{live.ID, gone.ID}
	for _, cond := range []*types.FilterCondition{
		types.ConnectionStatusIn(),
		{Field: lo.ToPtr("status"), Operator: lo.ToPtr(types.NOT_IN), DataType: lo.ToPtr(types.DataTypeArray), Value: &types.Value{Array: []string{}}},
	} {
		filter.Filters = []*types.FilterCondition{cond}
		conns, err := repo.List(f.ctx, filter)
		require.NoError(t, err)
		require.Equal(t, []string{live.ID}, lo.Map(conns, func(c *domainConnection.Connection, _ int) string { return c.ID }), lo.FromPtr(cond.Operator))

		n, err := repo.Count(f.ctx, filter)
		require.NoError(t, err)
		require.Equal(t, 1, n, lo.FromPtr(cond.Operator))
	}

	filter.Filters = []*types.FilterCondition{types.ConnectionStatusIn(types.StatusPublished, types.StatusArchived)}
	conns, err := repo.List(f.ctx, filter)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{live.ID, gone.ID}, lo.Map(conns, func(c *domainConnection.Connection, _ int) string { return c.ID }))
}
