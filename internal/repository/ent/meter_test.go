package ent

import (
	"context"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/cache"
	domainMeter "github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

func TestMeterTimeFilterLeadOutlastsCache(t *testing.T) {
	require.Greater(t, types.MeterTimeFilterMinLeadMinutes*time.Minute, matchingMetersByEventNameCacheTTL)
}

func TestMeterUpdateReadsLockedRow(t *testing.T) {
	client := newRealPostgresTestClient(t)
	ctx := testCouponContext()
	inMemory := cache.NewInMemoryCache()
	repo := NewMeterRepository(client, logger.NewNoopLogger(), inMemory)

	change := time.Date(2026, 12, 24, 18, 30, 0, 0, time.UTC)
	window := func(startHour, endHour int, from *time.Time) types.MeterTimeFilter {
		return types.MeterTimeFilter{Timezone: "Asia/Kolkata", Windows: types.ActiveWindows{{Start: types.Bucket{Hour: startHour}, End: types.Bucket{Hour: endHour}}}, EffectiveFrom: from}
	}
	created := &domainMeter.Meter{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:        "Peak tokens",
		EventName:   types.GenerateUUID(),
		Aggregation: domainMeter.Aggregation{Type: types.AggregationCount},
		TimeFilters: types.MeterTimeFilters{window(8, 20, nil)},
		ResetUsage:  types.ResetUsageBillingPeriod,
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.CreateMeter(ctx, created))
	t.Cleanup(func() {
		_, err := client.Writer(ctx).ExecContext(context.WithoutCancel(ctx), "DELETE FROM meters WHERE id = $1", created.ID)
		require.NoError(t, err)
	})

	stale := *created
	stale.TimeFilters = nil
	inMemory.ForceCacheSet(ctx, cache.GenerateKey(ctx, cache.PrefixMeter, created.ID), &stale, time.Minute)

	want := types.MeterTimeFilters{window(8, 20, nil), window(9, 21, &change)}
	require.NoError(t, client.WithTx(ctx, func(txCtx context.Context) error {
		locked, err := repo.GetForUpdate(txCtx, created.ID)
		require.NoError(t, err)
		require.Equal(t, created.TimeFilters, locked.TimeFilters)

		_, lockErr := client.Writer(ctx).ExecContext(ctx, "SELECT id FROM meters WHERE id = $1 FOR UPDATE NOWAIT", created.ID)
		var pgErr *pq.Error
		require.ErrorAs(t, lockErr, &pgErr)
		require.Equal(t, "lock_not_available", pgErr.Code.Name())

		locked.TimeFilters = want
		return repo.UpdateMeter(txCtx, locked)
	}))

	matching, err := repo.GetMatchingMetersByEventName(ctx, created.EventName)
	require.NoError(t, err)
	require.Len(t, matching, 1)
	require.Equal(t, want, matching[0].TimeFilters)

	otherTenant := types.SetTenantID(ctx, types.GenerateUUIDWithPrefix("tenant"))
	require.Error(t, repo.UpdateMeter(otherTenant, &domainMeter.Meter{ID: created.ID}))
}
