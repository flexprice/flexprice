//go:build pgintegration

package ent_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/secret"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

func TestSecretRepository_UpdateAllowedCIDRs(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { _ = client.Close() })

	run := strings.ReplaceAll(types.GenerateUUID(), "-", "")[:12]
	tenant, other := "tenant_pg_"+run, "tenant_pg_other_"+run
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(types.WithWriterPinning(context.Background()), tenant), "env_pg_"+run), "user_test")
	otherCtx := types.SetTenantID(ctx, other)
	t.Cleanup(func() {
		_, err := client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM secrets WHERE tenant_id = ANY($1)", pq.Array([]string{tenant, other}))
		require.NoError(t, err)
	})

	repo := entrepo.NewSecretRepository(client, log, cache.NewInMemoryCache())
	create := func(id string, status types.Status) {
		require.NoError(t, repo.Create(ctx, &secret.Secret{
			ID:        id,
			Name:      id,
			Type:      types.SecretTypePrivateKey,
			Provider:  types.SecretProviderFlexPrice,
			Value:     "hash_" + id + "_" + run,
			BaseModel: types.BaseModel{TenantID: tenant, Status: status},
		}))
	}
	active, archived := "secret_active_"+run, "secret_archived_"+run
	create(active, types.StatusPublished)
	create(archived, types.StatusArchived)

	_, err = repo.UpdateAllowedCIDRs(otherCtx, active, []string{"10.0.0.0/8"})
	require.True(t, ierr.IsNotFound(err), "wrong tenant: %v", err)

	_, err = repo.UpdateAllowedCIDRs(ctx, archived, []string{"10.0.0.0/8"})
	require.True(t, ierr.IsNotFound(err), "archived: %v", err)

	_, err = repo.UpdateAllowedCIDRs(ctx, active, []string{"10.0.0.0/8", "2001:db8::/32"})
	require.NoError(t, err)
	got, err := repo.Get(ctx, active)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.0/8", "2001:db8::/32"}, got.AllowedCIDRs)
}
