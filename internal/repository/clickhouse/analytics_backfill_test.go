package clickhouse

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsBackfill_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	usageRepo := NewMeterUsageRepository(store, nil)
	expandedRepo := NewMeterUsageExpandedRepository(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), "env")
	day := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	cut := day.Add(12 * time.Hour)
	conn := store.GetConn()
	for i, id := range []string{"a", "b", "live"} {
		require.NoError(t, conn.Exec(ctx, `INSERT INTO meter_usage (tenant_id,environment_id,external_customer_id,meter_id,timestamp,id,ingested_at,event_name,qty_total,properties)
 VALUES (?, 'env','cust','meter',?,?,fromUnixTimestamp64Milli(?),'api',4.125,?)`, tenant, day, id, cut.UnixMilli()+int64(i-2), `{"project":"p"}`))
	}
	days, err := usageRepo.ListMeterUsageDaysToBackfill(ctx, cut)
	require.NoError(t, err)
	require.Equal(t, []time.Time{day}, days)
	page, next, err := usageRepo.ReadMeterUsagePage(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Len(t, page, 2)
	require.Equal(t, "p", page[0].Properties["project"])
	after, _, err := usageRepo.ReadMeterUsagePage(ctx, day, cut, &events.BackfillCursor{Customer: "cust", Meter: "meter", Timestamp: day, ID: "a", IngestedAt: page[0].IngestedAt})
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, "b", after[0].ID)
	bucket := types.FloorToStartOfDay(day, "Asia/Kolkata").UTC()
	row := usageanalytics.ExpandedUsage{IsBackfill: true, Record: page[0], LocalDayStart: bucket, Slots: [8]string{"p"}}
	require.NoError(t, expandedRepo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	// A retry after a partial insert replays both rows, including a.
	page, _, err = usageRepo.ReadMeterUsagePage(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Len(t, page, 2)
	for _, record := range page {
		row.Record = record
		require.NoError(t, expandedRepo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	}
	require.NoError(t, expandedRepo.VerifyExpandedDay(ctx, day, cut))
	require.ErrorContains(t, expandedRepo.VerifyExpandedDay(ctx, day, cut.Add(time.Second)), "missing a canonical event")
	partitions, err := expandedRepo.ListDailyRollupPartitionsToRebuild(ctx, time.Time{})
	require.NoError(t, err)
	require.Equal(t, []time.Time{day.Add(-24 * time.Hour)}, partitions)
	assertEventCount := func(want int64) {
		t.Helper()
		var count int64
		require.NoError(t, conn.QueryRow(ctx, `SELECT sum(event_count) FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=?`, tenant, "env").Scan(&count))
		require.Equal(t, want, count)
	}
	assertEventCount(0)
	// Live usage shares the partition and must survive every replacement.
	live := *row.Record
	live.ID = "live"
	live.IngestedAt = cut
	row.Record = &live
	row.IsBackfill = false
	require.NoError(t, expandedRepo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	require.NoError(t, expandedRepo.VerifyExpandedDay(ctx, day, cut.Add(time.Second)))
	for range 2 {
		require.NoError(t, expandedRepo.RebuildDailyRollupPartition(ctx, partitions[0]))
		assertEventCount(3)
	}
	// A duplicate live delivery changes the additive MV even when FINAL collapses the source.
	require.NoError(t, expandedRepo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	assertEventCount(4)
	require.NoError(t, expandedRepo.RebuildDailyRollupPartition(ctx, partitions[0]))
	assertEventCount(3)
}

func TestAnalyticsBackfillRemovesPreviousBucket_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewMeterUsageExpandedRepository(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), "env")
	day := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	record := &events.MeterUsage{Event: events.Event{TenantID: tenant, EnvironmentID: "env", ID: "moved", ExternalCustomerID: "customer", Timestamp: day, IngestedAt: day}, MeterID: "meter", QtyTotal: decimal.NewFromInt(1)}
	row := usageanalytics.ExpandedUsage{Record: record, LocalDayStart: day}
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	row.LocalDayStart = day.Add(-330 * time.Minute)
	row.IsBackfill = true
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	dates, err := repo.ListDailyRollupPartitionsToRebuild(ctx, day.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []time.Time{day.Add(-24 * time.Hour), day}, dates)
	for _, date := range dates {
		require.NoError(t, repo.RebuildDailyRollupPartition(ctx, date))
	}
	var count int64
	var bucket time.Time
	require.NoError(t, store.GetConn().QueryRow(ctx, `SELECT sum(event_count),min(bucket_start) FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=?`, tenant, "env").Scan(&count, &bucket))
	require.Equal(t, int64(1), count)
	require.True(t, bucket.Equal(row.LocalDayStart))
}

func TestAnalyticsBackfillPage_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	usageRepo := NewMeterUsageRepository(store, nil)
	expandedRepo := NewMeterUsageExpandedRepository(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), "env")
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	cut := day.Add(time.Hour)
	// The last row on page one and first row on page two share the same
	// replacement key. Disable insert-time merging in the fixture so both
	// versions remain visible to the paginated query.
	conn := store.GetConn()
	err := conn.Exec(ctx, `INSERT INTO meter_usage (tenant_id,environment_id,external_customer_id,meter_id,timestamp,id,ingested_at,event_name,qty_total,properties)
 SELECT ?, 'env','cust','meter',?,if(number<9999,toString(number),'versioned'),
 fromUnixTimestamp64Milli(? + toInt64(number)), 'api',if(number=9999,99,if(number=10000,7,1)),''
 FROM numbers(10001) SETTINGS optimize_on_insert=0`, tenant, day, day.UnixMilli())
	require.NoError(t, err)
	page, next, err := usageRepo.ReadMeterUsagePage(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Len(t, page, backfillPageSize)
	require.NotNil(t, next)
	require.Equal(t, "versioned", next.ID)
	require.Equal(t, "99", page[len(page)-1].QtyTotal.String())
	rows := make([]usageanalytics.ExpandedUsage, len(page))
	for i, m := range page {
		rows[i] = usageanalytics.ExpandedUsage{IsBackfill: true, Record: m, LocalDayStart: day}
	}
	require.NoError(t, expandedRepo.BulkInsert(ctx, rows))
	page, next, err = usageRepo.ReadMeterUsagePage(ctx, day, cut, next)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Len(t, page, 1)
	require.Equal(t, "versioned", page[0].ID)
	require.Equal(t, "7", page[0].QtyTotal.String())
	require.NoError(t, expandedRepo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{{IsBackfill: true, Record: page[0], LocalDayStart: day}}))
	// Replaying the older page last must not overwrite the newer quantity.
	require.NoError(t, expandedRepo.BulkInsert(ctx, rows))
	require.NoError(t, expandedRepo.RebuildDailyRollupPartition(ctx, day))
	var count int64
	var quantity, peak string
	require.NoError(t, conn.QueryRow(ctx, `SELECT sum(event_count), toString(sum(quantity)), toString(max(max_qty))
 FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=? AND bucket_start=?`, tenant, "env", day).Scan(&count, &quantity, &peak))
	require.Equal(t, int64(10000), count)
	require.Equal(t, "10006", quantity)
	require.Equal(t, "7", peak)
}
