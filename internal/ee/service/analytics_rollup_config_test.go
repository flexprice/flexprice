package service

import (
	"context"
	"errors"
	"testing"
	"time"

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
	repo := &testutil.InMemoryRollupConfigStore{}
	svc := NewAnalyticsRollupConfigService(repo)

	for _, mappings := range [][]types.PropertyMapping{
		nil,
		{{Column: "property_01", EventProperty: "user"}},
		{{Column: "property_0", EventProperty: "user"}},
		{{Column: "property_9", EventProperty: "user"}},
		{{Column: "property_1", EventProperty: " "}},
		{{Column: "property_1", EventProperty: "bad'key"}},
		{{Column: "property_1", EventProperty: "user"}, {Column: "property_2", EventProperty: "user"}},
		{{Column: "property_1", EventProperty: "user"}, {Column: "property_1", EventProperty: "project"}},
	} {
		_, err := svc.Create(ctx, mappings)
		require.True(t, ierr.IsValidation(err), "mappings: %v", mappings)
	}

	req := []types.PropertyMapping{
		{Column: "property_3", EventProperty: "team"},
		{Column: "property_1", EventProperty: "user"},
	}
	c, err := svc.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "property_3", req[0].Column)
	require.Equal(t, []types.PropertyMapping{req[1], req[0]}, c.PropertyMappings)

	retry, err := svc.Create(ctx, []types.PropertyMapping{req[1], req[0]})
	require.NoError(t, err)
	require.Equal(t, c.ID, retry.ID)
	_, err = svc.Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "other"},
	})
	require.True(t, ierr.IsAlreadyExists(err))
	for _, other := range []context.Context{types.SetEnvironmentID(ctx, "other"), context.WithValue(ctx, types.CtxTenantID, "other")} {
		_, err = svc.Get(other)
		require.True(t, ierr.IsNotFound(err))
	}
	require.NoError(t, repo.MarkBackfilled(ctx, c.ID, c.Version))
	require.NoError(t, svc.Delete(ctx))
	archived, err := repo.Lookup(ctx)
	require.NoError(t, err)
	require.NotNil(t, archived)
	require.Nil(t, archived.LiveIngestionFrom)
	require.False(t, archived.BackfillComplete)
	_, err = svc.Get(ctx)
	require.True(t, ierr.IsNotFound(err))
	_, err = svc.Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "new"},
	})
	require.Error(t, err)
	_, err = svc.Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "user"},
		{Column: "property_8", EventProperty: "project"},
	})
	require.True(t, ierr.IsValidation(err))
	restored, err := svc.Create(ctx, []types.PropertyMapping{req[1], req[0]})
	require.NoError(t, err)
	require.Equal(t, c.ID, restored.ID)
	require.NotNil(t, restored.LiveIngestionFrom)
	require.False(t, restored.BackfillComplete)
	require.Equal(t, c.PropertyMappings, restored.PropertyMappings)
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
	_, err := cfg.Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "tokens"},
		{Column: "property_3", EventProperty: "flag"},
		{Column: "property_8", EventProperty: "absent"},
	})
	require.NoError(t, err)
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("before-cutover", 1, false)))
	require.Empty(t, sink.Batches)
	c, err := cfg.Get(ctx)
	require.NoError(t, err)
	past := time.Now().Add(-time.Minute)
	c.LiveIngestionFrom = &past
	c, err = svc.RollupConfigs.UpdateRollupState(ctx, c)
	require.NoError(t, err)
	require.NoError(t, svc.RollupConfigs.MarkBackfilled(ctx, c.ID, c.Version))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("reprocess", 1, true)))
	require.Len(t, sink.Batches, 1)
	require.Len(t, sink.Batches[0], 1)
	require.True(t, sink.Batches[0][0].Record.ForceReprocess)
	require.Equal(t, types.FloorToStartOfDay(sink.Batches[0][0].Record.Timestamp, "America/New_York").UTC(), sink.Batches[0][0].LocalDayStart)

	require.True(t, sink.Batches[0][0].IsBackfill)

	missing := usageRollupEvent("missing-timezone", 1, false)
	missing.ExternalCustomerID = "unknown"
	require.NoError(t, svc.processEvent(ctx, missing))
	require.Len(t, sink.Batches, 1)
	active, err := cfg.Get(ctx)
	require.NoError(t, err)
	require.True(t, active.BackfillComplete)
	require.Equal(t, c.Version, active.Version)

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
	for _, id := range []string{"failed-1", "failed-2"} {
		require.NoError(t, svc.processEvent(ctx, usageRollupEvent(id, 3, false)))
	}
	require.Len(t, sink.Batches, 4)
	active, err = cfg.Get(ctx)
	require.NoError(t, err)
	require.True(t, active.BackfillComplete)
	require.Equal(t, c.Version, active.Version)
	require.Equal(t, c.LiveIngestionFrom, active.LiveIngestionFrom)
	sink.Err = nil
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("recovered", 3, false)))
	require.Len(t, sink.Batches, 5)
	require.NoError(t, cfg.Delete(ctx))
	require.NoError(t, svc.processEvent(ctx, usageRollupEvent("archived", 3, false)))
	require.Len(t, sink.Batches, 5)
}

func TestAnalyticsRollupConfigManualBackfill(t *testing.T) {
	ctx := usageRollupCtx()
	repo := &testutil.InMemoryRollupConfigStore{}
	svc := NewAnalyticsRollupConfigService(repo)
	req := []types.PropertyMapping{
		{Column: "property_1", EventProperty: "project"},
	}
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

func TestFlattenUsageSkipsInvalidSlot(t *testing.T) {
	m := &events.MeterUsage{}
	m.Properties = map[string]any{"project": "p", "user": "u"}
	cfg := &usageanalytics.RollupConfig{PropertyMappings: []types.PropertyMapping{
		{Column: "property_9", EventProperty: "project"},
		{Column: "property_8", EventProperty: "user"},
	}}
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

type rollupTimezoneCustomers struct {
	customer.Repository
	rows []*customer.Customer
}

func (r *rollupTimezoneCustomers) ListAll(context.Context, *types.CustomerFilter) ([]*customer.Customer, error) {
	return r.rows, nil
}

func TestExpandedUsagePrefersPublishedCustomer(t *testing.T) {
	ctx := usageRollupCtx()
	active := &customer.Customer{ExternalID: "reused", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}
	archived := &customer.Customer{ExternalID: "reused", Timezone: "America/New_York", BaseModel: types.GetDefaultBaseModel(ctx)}
	archived.Status = types.StatusArchived
	records := []*events.MeterUsage{{Event: events.Event{ExternalCustomerID: active.ExternalID}}}
	for _, rows := range [][]*customer.Customer{{active, archived}, {archived, active}} {
		repo := &rollupTimezoneCustomers{rows: []*customer.Customer{archived}}
		params := ServiceParams{CustomerRepo: repo, InMemoryCache: cache.NewInMemoryCache()}
		require.Equal(t, archived.Timezone, expandedUsageTimezones(ctx, params, records)[active.ExternalID])
		repo.rows = rows
		require.Equal(t, active.Timezone, expandedUsageTimezones(ctx, params, records)[active.ExternalID])
		if params.InMemoryCache.IsEnabled() {
			repo.rows = nil
			require.Equal(t, active.Timezone, expandedUsageTimezones(ctx, params, records)[active.ExternalID])
			params.InMemoryCache.Delete(ctx, cache.GenerateKey(ctx, "analytics_customer_timezone", active.ExternalID))
		}
	}
}
