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
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsRollupConfig(t *testing.T) {
	ctx := usageRollupCtx()
	svc := NewAnalyticsRollupConfigService(&testutil.InMemoryRollupConfigStore{})
	for _, slots := range []map[string]string{nil, {"property_01": "user"}, {"property_0": "user"}, {"property_9": "user"}, {"property_1": " "}, {"property_1": "user", "property_2": "user"}, {"property_1": "bad'key"}} {
		_, err := svc.Create(ctx, slots)
		require.Error(t, err)
	}
	req := map[string]string{"property_1": "user"}
	c, err := svc.Create(ctx, req)
	require.NoError(t, err)
	retry, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, c.ID, retry.ID)
	_, err = svc.Create(ctx, map[string]string{"property_1": "other"})
	require.True(t, ierr.IsAlreadyExists(err))
	for _, other := range []context.Context{types.SetEnvironmentID(ctx, "other"), context.WithValue(ctx, types.CtxTenantID, "other")} {
		_, err = svc.Get(other)
		require.True(t, ierr.IsNotFound(err))
	}
	require.NoError(t, svc.Delete(ctx))
	_, err = svc.Get(ctx)
	require.True(t, ierr.IsNotFound(err))
	_, err = svc.Create(ctx, map[string]string{"property_1": "new"})
	require.Error(t, err)
	_, err = svc.Create(ctx, map[string]string{"property_1": "user", "property_8": "project"})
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
	svc.RollupConfigs = &testutil.InMemoryRollupConfigStore{}
	sink := &testutil.InMemoryExpandedUsageStore{}
	svc.MeterUsageExpandedRepo = sink
	cfg := NewAnalyticsRollupConfigService(svc.RollupConfigs)
	t.Cleanup(func() {
		svc.InMemoryCache.Delete(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", "cust_1"))
	})
	require.NoError(t, svc.CustomerRepo.Create(ctx, &customer.Customer{ID: "c", ExternalID: "cust_1", Timezone: "America/New_York", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("absent", 2, false)))
	require.Empty(t, sink.Batches)
	_, err := cfg.Create(ctx, map[string]string{"property_1": "tokens", "property_3": "flag", "property_8": "absent"})
	require.NoError(t, err)
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("before-cutover", 1, false)))
	require.Empty(t, sink.Batches)
	c, err := cfg.Get(ctx)
	require.NoError(t, err)
	past := time.Now().Add(-time.Minute)
	c.LiveIngestionFrom = &past
	c, err = svc.RollupConfigs.SetLifecycle(ctx, c)
	require.NoError(t, err)
	require.NoError(t, svc.RollupConfigs.MarkBackfilled(ctx, c.ID, c.Version))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("reprocess", 1, true)))
	require.Len(t, sink.Batches, 1)
	require.Len(t, sink.Batches[0], 1)
	require.True(t, sink.Batches[0][0].Record.ForceReprocess)
	require.Equal(t, types.FloorToStartOfDay(sink.Batches[0][0].Record.Timestamp, "America/New_York").UTC(), sink.Batches[0][0].LocalDayStart)

	require.True(t, sink.Batches[0][0].IsBackfill)
	require.Error(t, svc.RollupConfigs.MarkBackfilled(ctx, c.ID, c.Version))
	c, err = cfg.Get(ctx)
	require.NoError(t, err)
	require.False(t, c.BackfillComplete)
	require.True(t, c.LiveIngestionFrom.After(time.Now()))
	c.LiveIngestionFrom = &past
	c, err = svc.RollupConfigs.SetLifecycle(ctx, c)
	require.NoError(t, err)
	require.NoError(t, svc.RollupConfigs.MarkBackfilled(ctx, c.ID, c.Version))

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
	c, err = cfg.Get(ctx)
	require.NoError(t, err)
	require.False(t, c.BackfillComplete)
	require.NoError(t, cfg.Delete(ctx))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("archived", 3, false)))
	require.Len(t, sink.Batches, 3)
}

func TestAnalyticsRollupConfigManualBackfill(t *testing.T) {
	ctx := usageRollupCtx()
	repo := &testutil.InMemoryRollupConfigStore{}
	svc := NewAnalyticsRollupConfigService(repo)
	req := map[string]string{"property_1": "project"}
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

func TestRollupLegacyCutover(t *testing.T) {
	ctx := usageRollupCtx()
	repo := &testutil.InMemoryRollupConfigStore{}
	svc := NewAnalyticsRollupConfigService(repo)
	slots := map[string]string{"property_1": "user"}
	old, err := repo.Create(ctx, &usageanalytics.RollupConfig{ID: "legacy", Version: 1, PropertySlots: slots, BaseModel: types.GetDefaultBaseModel(ctx)})
	require.NoError(t, err)
	got, err := svc.Create(ctx, slots)
	require.NoError(t, err)
	require.NotNil(t, got.LiveIngestionFrom)
	require.Greater(t, got.Version, old.Version)
}

func TestFlattenUsageSkipsInvalidSlot(t *testing.T) {
	m := &events.MeterUsage{}
	m.Properties = map[string]any{"project": "p", "user": "u"}
	cfg := &usageanalytics.RollupConfig{PropertySlots: map[string]string{"property_9": "project", "property_8": "user"}}
	slots, err := flattenUsage(m, cfg)
	require.NoError(t, err)
	require.Equal(t, [8]string{7: "u"}, slots)
}

func TestExpandedUsageLocalMidnight(t *testing.T) {
	m := &events.MeterUsage{Event: events.Event{Timestamp: time.Date(2024, 9, 8, 16, 0, 0, 0, time.UTC)}}
	row, err := expandUsage(m, &usageanalytics.RollupConfig{}, "America/Santiago")
	require.NoError(t, err)
	require.Equal(t, time.Date(2024, 9, 8, 4, 0, 0, 0, time.UTC), row.LocalDayStart)
}

func (s *CustomerServiceSuite) TestTimezoneEditRequiresAnalyticsRebuild() {
	ctx := usageRollupCtx()
	repo := &testutil.InMemoryRollupConfigStore{}
	s.service.(*customerService).RollupConfigs = repo
	cfg := NewAnalyticsRollupConfigService(repo)
	c, err := cfg.Create(ctx, map[string]string{"property_1": "user"})
	s.Require().NoError(err)
	s.Require().NoError(repo.MarkBackfilled(ctx, c.ID, c.Version))
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{ID: "customer", ExternalID: "ext", Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(ctx)}))
	for _, zone := range []string{"UTC", "Asia/Kolkata"} {
		_, err = s.service.UpdateCustomer(ctx, "customer", dto.UpdateCustomerRequest{Timezone: &zone})
		s.Require().NoError(err)
		state, err := cfg.Get(ctx)
		s.Require().NoError(err)
		s.Equal(zone == "UTC", state.BackfillComplete)
	}
}

func TestExpandArchivedCustomer(t *testing.T) {
	ctx := usageRollupCtx()
	svc, _ := newUsageRollupConsumer(t, true)
	svc.InMemoryCache = cache.NewInMemoryCache()
	c := &customer.Customer{ID: "archived", ExternalID: "historic", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}
	c.Status = types.StatusArchived
	require.NoError(t, svc.CustomerRepo.Create(ctx, c))
	m := &events.MeterUsage{Event: events.Event{ExternalCustomerID: c.ExternalID}}
	require.Equal(t, c.Timezone, expandedUsageTimezones(ctx, svc.ServiceParams, []*events.MeterUsage{m})[c.ExternalID])
}
