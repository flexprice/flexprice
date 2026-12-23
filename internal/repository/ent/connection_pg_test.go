//go:build pgintegration

package ent_test

import (
	"context"
	"testing"

	"github.com/lib/pq"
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

// A mailbox is found by address in its own tenant and environment only, whatever the address's case.
func TestConnectionFindPublishedMailbox(t *testing.T) {
	f, repo := connectionFixture(t)
	mailbox := createMailbox(f.ctx, t, repo, "AR-"+f.run+"@flex.test", "hash-"+f.run)
	createMailbox(f.other, t, repo, "ar-"+f.run+"-other@flex.test", "hash-other-"+f.run)

	found, err := repo.FindPublishedMailbox(f.ctx, "ar-"+f.run+"@FLEX.test")
	require.NoError(t, err)
	require.Equal(t, mailbox.ID, found)

	_, err = repo.FindPublishedMailbox(f.other, "ar-"+f.run+"@flex.test")
	require.True(t, ierr.IsNotFound(err), "another tenant does not see the mailbox")
	_, err = repo.FindPublishedMailbox(f.otherEnv, "ar-"+f.run+"@flex.test")
	require.True(t, ierr.IsNotFound(err), "another environment does not see the mailbox")
}

// The shared-grant check sees a holder in another tenant, but not the connection itself or an archived one.
func TestConnectionGrantHeldElsewhere(t *testing.T) {
	f, repo := connectionFixture(t)
	hash := "hash-" + f.run
	mine := createMailbox(f.ctx, t, repo, "ar-"+f.run+"@flex.test", hash)

	held, err := repo.GrantHeldElsewhere(f.ctx, mine.ID, hash)
	require.NoError(t, err)
	require.False(t, held, "the connection itself is not another holder")

	theirs := createMailbox(f.other, t, repo, "ar-"+f.run+"@flex.test", hash)
	held, err = repo.GrantHeldElsewhere(f.ctx, mine.ID, hash)
	require.NoError(t, err)
	require.True(t, held, "a connection in another tenant holds the grant")

	require.NoError(t, repo.Delete(f.other, theirs))
	held, err = repo.GrantHeldElsewhere(f.ctx, mine.ID, hash)
	require.NoError(t, err)
	require.False(t, held, "an archived connection no longer holds it")
}
