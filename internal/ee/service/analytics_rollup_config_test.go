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
	svc := NewAnalyticsRollupConfigService(&testutil.InMemoryRollupConfigStore{})
	for _, slots := range []map[string]string{nil, {"f0": "user"}, {"f9": "user"}, {"f1": " "}, {"f1": "user", "f2": "user"}, {"f1": "bad'key"}} {
		_, err := svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: slots})
		require.Error(t, err)
	}
	req := dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "user"}}
	c, err := svc.Create(ctx, req)
	require.NoError(t, err)
	retry, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, c.ID, retry.ID)
	_, err = svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "other"}})
	require.True(t, ierr.IsAlreadyExists(err))
	for _, other := range []context.Context{types.SetEnvironmentID(ctx, "other"), context.WithValue(ctx, types.CtxTenantID, "other")} {
		_, err = svc.Get(other)
		require.True(t, ierr.IsNotFound(err))
	}
	require.NoError(t, svc.Delete(ctx))
	_, err = svc.Get(ctx)
	require.True(t, ierr.IsNotFound(err))
	_, err = svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "new"}})
	require.Error(t, err)
	_, err = svc.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "user", "f8": "project"}})
	require.True(t, ierr.IsValidation(err))
	restored, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, c.ID, restored.ID)
	require.Equal(t, c.PropertySlots, restored.PropertySlots)
}

func TestExpandedUsageConsumer(t *testing.T) {
	ctx := usageRollupCtx()
	svc, _ := newUsageRollupConsumer(t, true)
	svc.InMemoryCache = cache.NewInMemoryCache()
	svc.rollupConfigs = &testutil.InMemoryRollupConfigStore{}
	sink := &testutil.InMemoryExpandedUsageStore{}
	svc.MeterUsageExpandedRepo = sink
	cfg := NewAnalyticsRollupConfigService(svc.rollupConfigs)
	t.Cleanup(func() {
		svc.InMemoryCache.Delete(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", "cust_1"))
	})
	require.NoError(t, svc.CustomerRepo.Create(ctx, &customer.Customer{ID: "c", ExternalID: "cust_1", Timezone: "America/New_York", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("absent", 2, false)))
	require.Empty(t, sink.Batches)
	_, err := cfg.Create(ctx, dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "tokens", "f3": "flag", "f8": "absent"}})
	require.NoError(t, err)
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("before-cutover", 1, false)))
	require.Empty(t, sink.Batches)
	c, err := cfg.Get(ctx)
	require.NoError(t, err)
	past := time.Now().Add(-time.Minute)
	c.LiveIngestionFrom = &past
	_, err = svc.rollupConfigs.SetLifecycle(ctx, c)
	require.NoError(t, err)
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("reprocess", 1, true)))
	require.Len(t, sink.Batches, 1)
	require.Len(t, sink.Batches[0], 1)
	require.True(t, sink.Batches[0][0].Record.ForceReprocess)
	require.Equal(t, types.FloorToStartOfDay(sink.Batches[0][0].Record.Timestamp, "America/New_York").UTC(), sink.Batches[0][0].LocalDayStart)

	evt := usageRollupEvent("e1", 2, false)
	evt.Timestamp = time.Date(2026, 3, 8, 19, 0, 0, 0, time.UTC)
	evt.Properties["flag"] = true
	batch := events.EventBatch{TenantID: "tenant_on", EnvironmentID: "env_1", Events: []*events.Event{evt, evt, usageRollupEvent("e2", 4, false)}}
	require.NoError(t, svc.processBulkMessage(ctx, scopedMsg(t, batch)))
	require.Len(t, sink.Batches, 2)
	require.Len(t, sink.Batches[1], 2)
	row := sink.Batches[1][0]
	require.Equal(t, time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC), row.LocalDayStart)
	require.Equal(t, [8]string{"2", "", "true"}, row.Slots)
	sink.Err = errors.New("unavailable")
	for range 2 {
		require.NoError(t, svc.processEvent(ctx, usageRollupEvent("single", 3, false)))
	}
	require.Len(t, sink.Batches, 3)
	require.NoError(t, cfg.Delete(ctx))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("archived", 3, false)))
	require.Len(t, sink.Batches, 3)
}

func TestAnalyticsRollupConfigManualBackfill(t *testing.T) {
	ctx := usageRollupCtx()
	repo := &testutil.InMemoryRollupConfigStore{}
	svc := NewAnalyticsRollupConfigService(repo)
	req := dto.CreateAnalyticsRollupConfig{PropertySlots: map[string]string{"f1": "project"}}
	pending, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.False(t, pending.BackfillComplete)
	require.NotNil(t, pending.LiveIngestionFrom)
	retry, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, pending.LiveIngestionFrom, retry.LiveIngestionFrom)
	require.NoError(t, repo.MarkBackfilled(ctx, pending.ID, pending.Version))
	ready, err := svc.Get(ctx)
	require.NoError(t, err)
	require.True(t, ready.BackfillComplete)
	require.NoError(t, svc.Delete(ctx))
	restored, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.False(t, restored.BackfillComplete)
	require.NoError(t, svc.Delete(ctx))
	require.Error(t, repo.MarkBackfilled(ctx, restored.ID, restored.Version))
}
