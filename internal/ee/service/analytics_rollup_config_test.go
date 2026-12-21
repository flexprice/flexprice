package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsRollupConfig(t *testing.T) {
	ctx := usageRollupCtx()
	svc := NewAnalyticsRollupConfigService(&testutil.InMemoryRollupConfigStore{}, cache.NewInMemoryCache())
	for _, slots := range []map[string]string{nil, {"f0": "user"}, {"f9": "user"}, {"f1": " "}, {"f1": "user", "f2": "user"}, {"f1": "bad'key"}} {
		_, err := svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: slots})
		require.Error(t, err)
	}
	req := dto.CreateAnalyticsRollupConfig{Enabled: true, PropertySlots: map[string]string{"f1": "user"}}
	c, err := svc.Create(ctx, req)
	require.NoError(t, err)
	_, err = svc.Create(ctx, req)
	require.True(t, ierr.IsAlreadyExists(err))
	for _, other := range []context.Context{types.SetEnvironmentID(ctx, "other"), context.WithValue(ctx, types.CtxTenantID, "other")} {
		_, err = svc.Get(other)
		require.True(t, ierr.IsNotFound(err))
	}
	req.PropertySlots["f8"] = "project"
	update := dto.UpdateAnalyticsRollupConfig{CreateAnalyticsRollupConfig: req, Version: c.Version}
	next, err := svc.Update(ctx, update)
	require.NoError(t, err)
	require.Equal(t, c.Version+1, next.Version)
	_, err = svc.Update(ctx, update)
	require.True(t, ierr.IsVersionConflict(err))
	record := &events.MeterUsage{Event: events.Event{Properties: map[string]any{"user": "alice", "project": 42}, Timestamp: next.SlotActivatedAt["f8"].Add(-time.Second)}}
	slots, err := flattenUsage(record, next)
	require.NoError(t, err)
	require.Equal(t, "alice", slots[0])
	require.Empty(t, slots[7])
	record.Timestamp = next.SlotActivatedAt["f8"]
	slots, err = flattenUsage(record, next)
	require.NoError(t, err)
	require.Equal(t, "42", slots[7])
	require.NoError(t, svc.Delete(ctx))
	_, err = svc.Get(ctx)
	require.True(t, ierr.IsNotFound(err))
	_, err = svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "new"}})
	require.Error(t, err)
	restored, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, c.ID, restored.ID)
}

func TestExpandedUsageConsumer(t *testing.T) {
	ctx := usageRollupCtx()
	svc, _ := newUsageRollupConsumer(t, true)
	svc.InMemoryCache = cache.NewInMemoryCache()
	svc.rollupConfigs = &testutil.InMemoryRollupConfigStore{}
	sink := &testutil.InMemoryExpandedUsageStore{}
	svc.expandedUsage = sink
	cfg := NewAnalyticsRollupConfigService(svc.rollupConfigs, svc.InMemoryCache)
	svc.InMemoryCache.ForceCacheDelete(ctx, rollupConfigKey(ctx))
	t.Cleanup(func() {
		svc.InMemoryCache.ForceCacheDelete(ctx, rollupConfigKey(ctx))
		svc.InMemoryCache.Delete(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", "cust_1"))
	})
	require.NoError(t, svc.CustomerRepo.Create(ctx, &customer.Customer{ID: "c", ExternalID: "cust_1", Timezone: "America/New_York", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("absent", 2, false)))
	require.Empty(t, sink.Batches)
	_, err := cfg.Create(ctx, dto.CreateAnalyticsRollupConfig{Enabled: true, PropertySlots: map[string]string{"f1": "tokens", "f3": "flag", "f8": "absent"}})
	require.NoError(t, err)
	evt := usageRollupEvent("e1", 2, false)
	evt.Timestamp = time.Date(2026, 3, 8, 19, 0, 0, 0, time.UTC)
	evt.Properties["flag"] = true
	batch := events.EventBatch{TenantID: "tenant_on", EnvironmentID: "env_1", Events: []*events.Event{evt, evt, usageRollupEvent("e2", 4, false)}}
	require.NoError(t, svc.processBulkMessage(ctx, scopedMsg(t, batch)))
	require.Len(t, sink.Batches, 1)
	require.Len(t, sink.Batches[0], 2)
	row := sink.Batches[0][0]
	require.Equal(t, time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC), row.LocalDayStart)
	require.Equal(t, [8]string{"2", "", "true"}, row.Slots)
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("reprocess", 1, true)))
	require.Len(t, sink.Batches, 1)
	sink.Err = errors.New("unavailable")
	for range 2 {
		require.NoError(t, svc.processEvent(ctx, usageRollupEvent("single", 3, false)))
	}
	require.Len(t, sink.Batches, 2)
	require.NoError(t, cfg.Delete(ctx))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("archived", 3, false)))
	require.Len(t, sink.Batches, 2)
}
