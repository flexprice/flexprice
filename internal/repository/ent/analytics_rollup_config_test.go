package ent

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRollupConfigIngestionCache(t *testing.T) {
	client := newRealPostgresTestClient(t)
	memory := cache.NewInMemoryCache()
	repo := NewRollupConfigRepository(client, memory)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), uuid.NewString()), "prod")
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)
	t.Cleanup(func() { memory.ForceCacheDelete(ctx, key) })

	missing, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Nil(t, missing)
	_, found := memory.ForceCacheGet(ctx, key)
	require.True(t, found)

	created, err := repo.Create(ctx, &usageanalytics.RollupConfig{
		ID:        types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig),
		BaseModel: types.GetDefaultBaseModel(ctx), PropertySlots: map[string]string{"f1": "project"},
	})
	require.NoError(t, err)
	active, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, created.ID, active.ID)
	require.Equal(t, created.PropertySlots, active.PropertySlots)
	require.Equal(t, types.StatusPublished, active.Status)
	hit, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Same(t, active, hit)

	// Lifecycle writes must not mutate or evict the cached row until commit.
	require.NoError(t, client.WithTx(ctx, func(tx context.Context) error {
		created.Status = types.StatusArchived
		if _, err := repo.SetLifecycle(tx, created); err != nil {
			return err
		}
		archived, err := repo.LookupForIngestion(tx)
		if err != nil {
			return err
		}
		require.Equal(t, types.StatusArchived, archived.Status)
		cached, ok := memory.ForceCacheGet(ctx, key)
		require.True(t, ok)
		require.Same(t, active, cached)
		return nil
	}))
	archived, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Equal(t, types.StatusArchived, archived.Status)
}
