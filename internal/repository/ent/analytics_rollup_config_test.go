package ent

import (
	"context"
	"testing"
	"time"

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
		require.Same(t, active, cached.(rollupCacheEntry).Config)
		return nil
	}))
	archived, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Equal(t, types.StatusArchived, archived.Status)
}

// Exercise the serialized Redis path as two independent repository instances.
type sharedRollupCache struct{ *fakeRedisCache }

func (c sharedRollupCache) ForceCacheGet(ctx context.Context, key string) (any, bool) {
	return c.Get(ctx, key)
}
func (c sharedRollupCache) ForceCacheSet(ctx context.Context, key string, v any, ttl time.Duration) {
	c.Set(ctx, key, v, ttl)
}
func (c sharedRollupCache) ForceCacheDelete(ctx context.Context, key string) { c.Delete(ctx, key) }

func TestRollupConfigSharedCache(t *testing.T) {
	client := newRealPostgresTestClient(t)
	shared := sharedRollupCache{newFakeRedisCache()}
	api := NewRollupConfigRepository(client, shared)
	consumer := NewRollupConfigRepository(client, shared)
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), uuid.NewString()), "env")
	cut := time.Now().UTC().Truncate(time.Second)
	missing, err := consumer.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Nil(t, missing)
	created, err := api.Create(ctx, &usageanalytics.RollupConfig{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig), BaseModel: types.GetDefaultBaseModel(ctx),
		LiveIngestionFrom: &cut, PropertySlots: map[string]string{"f1": "project"},
	})
	require.NoError(t, err)
	for range 2 {
		active, err := consumer.LookupForIngestion(ctx)
		require.NoError(t, err)
		require.NotNil(t, active)
		require.Equal(t, created.ID, active.ID)
		require.True(t, cut.Equal(*active.LiveIngestionFrom))
		require.False(t, active.BackfillComplete)
	}
	require.NoError(t, api.MarkBackfilled(ctx, created.ID, created.Version))
	ready, err := consumer.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.True(t, ready.BackfillComplete)
	created.Status = types.StatusArchived
	_, err = api.SetLifecycle(ctx, created)
	require.NoError(t, err)
	require.Error(t, api.MarkBackfilled(ctx, created.ID, created.Version))
	for _, r := range []usageanalytics.RollupConfigRepository{consumer, NewRollupConfigRepository(client, nil)} {
		archived, err := r.LookupForIngestion(ctx)
		require.NoError(t, err)
		require.Equal(t, types.StatusArchived, archived.Status)
		require.False(t, archived.BackfillComplete)
	}
}
