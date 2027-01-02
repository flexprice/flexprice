package ent

import (
	"context"
	"testing"
	"time"

	entgen "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRollupConfigIngestionCache(t *testing.T) {
	client := newRealPostgresTestClient(t)
	shared := newFakeRedisCache()
	repo := NewRollupConfigRepository(client, shared)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), uuid.NewString()), "prod")
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)

	missing, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Nil(t, missing)
	_, found := shared.Get(ctx, key)
	require.True(t, found)

	created, err := repo.Create(ctx, &usageanalytics.RollupConfig{
		ID:        types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig),
		BaseModel: types.GetDefaultBaseModel(ctx),
		PropertyMappings: []types.PropertyMapping{
			{Column: "property_1", EventProperty: "project"},
		},
	})
	require.NoError(t, err)
	active, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, created.ID, active.ID)
	require.Equal(t, created.PropertyMappings, active.PropertyMappings)
	require.Equal(t, types.StatusPublished, active.Status)
	hit, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Equal(t, active.ID, hit.ID)
	require.Equal(t, active.PropertyMappings, hit.PropertyMappings)

	// Lifecycle writes must not mutate or evict the cached row until commit.
	require.NoError(t, client.WithTx(ctx, func(tx context.Context) error {
		created.Status = types.StatusArchived
		created.LiveIngestionFrom = nil
		if _, err := repo.UpdateRollupState(tx, created); err != nil {
			return err
		}
		archived, err := repo.LookupForIngestion(tx)
		if err != nil {
			return err
		}
		require.Equal(t, types.StatusArchived, archived.Status)
		cached, ok := shared.Get(ctx, key)
		require.True(t, ok)
		entry, ok := cache.UnmarshalCacheValue[rollupCacheEntry](cached)
		require.True(t, ok)
		require.Equal(t, active.ID, entry.Config.ID)
		require.Equal(t, types.StatusPublished, entry.Config.Status)
		return nil
	}))
	archived, err := repo.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Equal(t, types.StatusArchived, archived.Status)
}

// Exercise the serialized Redis path as two independent repository instances.
func TestRollupConfigSharedCache(t *testing.T) {
	client := newRealPostgresTestClient(t)
	shared := newFakeRedisCache()
	api := NewRollupConfigRepository(client, shared)
	consumer := NewRollupConfigRepository(client, shared)
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), uuid.NewString()), "env")
	cut := time.Now().UTC().Truncate(time.Second)
	missing, err := consumer.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.Nil(t, missing)
	created, err := api.Create(ctx, &usageanalytics.RollupConfig{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig), BaseModel: types.GetDefaultBaseModel(ctx),
		LiveIngestionFrom: &cut,
		PropertyMappings: []types.PropertyMapping{
			{Column: "property_1", EventProperty: "project"},
		},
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
	created.LiveIngestionFrom = nil
	created, err = api.UpdateRollupState(ctx, created)
	require.NoError(t, err)
	require.NotNil(t, created.LiveIngestionFrom)
	require.True(t, cut.Equal(*created.LiveIngestionFrom))
	require.NoError(t, api.MarkBackfilled(ctx, created.ID, created.Version))
	ready, err := consumer.LookupForIngestion(ctx)
	require.NoError(t, err)
	require.True(t, ready.BackfillComplete)
	created.Status = types.StatusArchived
	created.UpdatedAt = time.Time{}
	_, err = api.UpdateRollupState(types.SetUserID(ctx, "archiver"), created)
	require.NoError(t, err)
	require.Error(t, api.MarkBackfilled(ctx, created.ID, created.Version))
	for _, r := range []usageanalytics.RollupConfigRepository{consumer, NewRollupConfigRepository(client, noopRedisCache{}), NewRollupConfigRepository(client, nil)} {
		archived, err := r.LookupForIngestion(ctx)
		require.NoError(t, err)
		require.Equal(t, types.StatusArchived, archived.Status)
		require.False(t, archived.BackfillComplete)
		require.Nil(t, archived.LiveIngestionFrom)
		require.Equal(t, "archiver", archived.UpdatedBy)
		require.False(t, archived.UpdatedAt.IsZero())
	}
}

func TestRollupConfigIngestionReadsPrimary(t *testing.T) {
	writer, replica := &stubDriver{}, &stubDriver{}
	client := postgres.NewClient(&postgres.EntClients{
		Writer:    entgen.NewClient(entgen.Driver(writer)),
		Reader:    entgen.NewClient(entgen.Driver(replica)),
		HasReader: true,
	}, nil, nil)
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), "tenant"), "env")
	for _, shared := range []cache.BaseCache{newFakeRedisCache(), nil} {
		repo := NewRollupConfigRepository(client, shared)
		_, err := repo.LookupForIngestion(ctx)
		require.Error(t, err) // Both drivers fail after recording the query.
	}
	require.Equal(t, 2, writer.queries)
	require.Zero(t, replica.queries)
}
