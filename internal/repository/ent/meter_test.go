package ent

import (
	"context"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	entgen "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/cache"
	domainMeter "github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

func TestMeterCacheInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(context.Context)
		cached bool
	}{
		{"commit clears both lookups", types.RunPostCommitHooks, false},
		{"rollback preserves both lookups", types.DiscardPostCommitHooks, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.WithPostCommitHooks(entitlementCacheTestContext())
			shared := newFakeRedisCache()
			repo := meterRepository{cache: shared}
			keys := []string{cache.GenerateKey(ctx, cache.PrefixMeter, "meter1"), cache.GenerateKey(ctx, cache.PrefixMeter, "event_name", "request")}
			for _, key := range keys {
				shared.Set(ctx, key, "old", 0)
			}
			other := cache.GenerateKey(types.SetEnvironmentID(ctx, "other"), cache.PrefixMeter, "event_name", "request")
			shared.Set(ctx, other, "other", 0)
			repo.invalidateCache(ctx, "meter1", "request")
			require.Len(t, shared.store, 3)
			tc.finish(ctx)
			for _, key := range keys {
				_, found := shared.Get(ctx, key)
				require.Equal(t, tc.cached, found)
			}
			require.Contains(t, shared.store, other)
		})
	}
}

func TestMeterUpdateFiltersLocksCurrentRow(t *testing.T) {
	db := newRealPostgresTestClient(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "meter-test"), "sandbox")
	shared := newFakeRedisCache()
	repo := NewMeterRepository(db, logger.NewNoopLogger(), shared)
	m := &domainMeter.Meter{
		ID:          types.GenerateUUIDWithPrefix("meter"),
		Name:        "Requests",
		EventName:   "request",
		Aggregation: domainMeter.Aggregation{Type: types.AggregationCount},
		ResetUsage:  types.ResetUsageBillingPeriod,
		BaseModel:   types.GetDefaultBaseModel(ctx),
		Filters:     []domainMeter.Filter{{Key: "account", Values: []string{"staff"}, Exclude: true}},
	}
	require.NoError(t, repo.CreateMeter(ctx, m))
	t.Cleanup(func() {
		_, err := db.Writer(ctx).ExecContext(ctx,
			"DELETE FROM meters WHERE id = $1 AND tenant_id = $2 AND environment_id = $3",
			m.ID, m.TenantID, m.EnvironmentID)
		require.NoError(t, err)
	})

	// Simulate a delayed cache fill from before "staff" was added.
	key := cache.GenerateKey(ctx, cache.PrefixMeter, m.ID)
	shared.Set(ctx, key, &domainMeter.Meter{ID: m.ID}, 0)
	addition := domainMeter.Filter{Key: "region", Values: []string{"us"}}
	var lockErr error
	updated, err := repo.UpdateFilters(ctx, m.ID, func(filters []domainMeter.Filter) []domainMeter.Filter {
		// A second connection must be unable to acquire the row during the merge.
		_, lockErr = db.Writer(ctx).ExecContext(ctx,
			"SELECT id FROM meters WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE NOWAIT",
			m.ID, m.TenantID, m.EnvironmentID)
		return append(filters, addition)
	})
	require.NoError(t, err)
	var pgErr *pq.Error
	require.ErrorAs(t, lockErr, &pgErr)
	require.Equal(t, "lock_not_available", pgErr.Code.Name())
	require.NotContains(t, shared.store, key)
	stored, err := repo.GetMeter(ctx, m.ID)
	require.NoError(t, err)
	require.Equal(t, append(m.Filters, addition), stored.Filters)
	require.Equal(t, stored.Filters, updated.Filters)
}

func TestMeterEventNameCache(t *testing.T) {
	ctx := entitlementCacheTestContext()
	local := cache.NewInMemoryCache()
	client := &stubClient{ent: entgen.NewClient(entgen.Driver(&stubDriver{}))}
	queries := 0
	client.ent.Meter.Intercept(entgen.InterceptFunc(func(entgen.Querier) entgen.Querier {
		return entgen.QuerierFunc(func(context.Context, entgen.Query) (entgen.Value, error) {
			queries++
			return []*entgen.Meter{{ID: "meter1"}}, nil
		})
	}))
	repo := NewMeterRepository(client, logger.NewNoopLogger(), local).(*meterRepository)
	name := types.GenerateUUIDWithPrefix("request")
	key := cache.GenerateKey(ctx, cache.PrefixMeter, "event_name", name)
	t.Cleanup(func() { local.ForceCacheDelete(ctx, key) })

	for range 200 {
		meters, err := repo.GetMatchingMetersByEventName(ctx, name)
		require.NoError(t, err)
		require.Len(t, meters, 1)
		require.Equal(t, "meter1", meters[0].ID)
	}
	require.Equal(t, 1, queries)

	txCtx := context.WithValue(ctx, txFlagKey{}, true)
	_, err := repo.GetMatchingMetersByEventName(txCtx, name)
	require.NoError(t, err)
	require.Equal(t, 2, queries)

	repo.invalidateCache(ctx, "meter1", name)
	_, err = repo.GetMatchingMetersByEventName(ctx, name)
	require.NoError(t, err)
	require.Equal(t, 3, queries)
}
