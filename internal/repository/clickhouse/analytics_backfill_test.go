package clickhouse

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsBackfill_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewAnalyticsBackfillStore(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), "env")
	day := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	cut := day.Add(12 * time.Hour)
	conn := store.GetConn()
	for i, id := range []string{"a", "b", "live"} {
		require.NoError(t, conn.Exec(ctx, `INSERT INTO meter_usage (tenant_id,environment_id,external_customer_id,meter_id,timestamp,id,ingested_at,event_name,qty_total,properties)
 VALUES (?, 'env','cust','meter',?,?,fromUnixTimestamp64Milli(?),'api',4.125,?)`, tenant, day, id, cut.UnixMilli()+int64(i-2), `{"project":"p"}`))
	}
	days, err := repo.Days(ctx, cut)
	require.NoError(t, err)
	require.Equal(t, []time.Time{day}, days)
	page, next, err := repo.Page(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Len(t, page, 2)
	require.Equal(t, "p", page[0].Properties["project"])
	after, _, err := repo.Page(ctx, day, cut, &models.AnalyticsCursor{Customer: "cust", Meter: "meter", Timestamp: day, ID: "a"})
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, "b", after[0].ID)
	bucket := types.FloorToStartOfDay(day, "Asia/Kolkata").UTC()
	row := usageanalytics.ExpandedUsage{IsBackfill: true, Record: page[0], LocalDayStart: bucket, Slots: [8]string{"p"}}
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	// Retry the identical block before verifying the partial write.
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	// Lost acknowledgement after a partial write. A new attempt sends only b.
	page, _, err = repo.Page(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "b", page[0].ID)
	require.ErrorContains(t, repo.VerifyDay(ctx, day, cut), "mismatch")
	row.Record = page[0]
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	page, _, err = repo.Page(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Empty(t, page)
	require.NoError(t, repo.VerifyDay(ctx, day, cut))
	partitions, err := repo.RollupDays(ctx)
	require.NoError(t, err)
	require.Equal(t, []time.Time{day.Add(-24 * time.Hour)}, partitions)
	var count int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT sum(event_count) FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=?`, tenant, "env").Scan(&count))
	require.Zero(t, count)
	require.ErrorContains(t, repo.VerifyDay(ctx, day, cut.Add(time.Second)), "mismatch")
	// Live usage shares the partition and must survive every replacement.
	live := *row.Record
	live.ID = "live"
	live.IngestedAt = cut
	row.Record = &live
	row.IsBackfill = false
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	require.NoError(t, repo.VerifyDay(ctx, day, cut.Add(time.Second)))
	for range 2 {
		require.NoError(t, repo.RebuildPartition(ctx, partitions[0]))
		require.NoError(t, conn.QueryRow(ctx, `SELECT sum(event_count) FROM analytics_rollup_daily WHERE tenant_id=? AND environment_id=?`, tenant, "env").Scan(&count))
		require.Equal(t, int64(3), count)
	}
	// A duplicate live delivery changes the additive MV even when FINAL collapses the source.
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{row}))
	require.ErrorContains(t, repo.VerifyBuckets(ctx, partitions[0]), "mismatch")
	require.NoError(t, repo.RebuildPartition(ctx, partitions[0]))
}

func TestAnalyticsBackfillPage_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewAnalyticsBackfillStore(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), "env")
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	cut := day.Add(time.Hour)
	err := store.GetConn().Exec(ctx, `INSERT INTO meter_usage (tenant_id,environment_id,external_customer_id,meter_id,timestamp,id,ingested_at,event_name,qty_total,properties)
 SELECT ?, 'env','cust','meter',?,concat('evt_',toString(generateUUIDv4()),toString(generateUUIDv4())),?,'api',1,'' FROM numbers(10001)`, tenant, day, day)
	require.NoError(t, err)
	page, next, err := repo.Page(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Len(t, page, backfillPageSize)
	require.NotNil(t, next)
	rows := make([]usageanalytics.ExpandedUsage, len(page))
	for i, m := range page {
		rows[i] = usageanalytics.ExpandedUsage{IsBackfill: true, Record: m, LocalDayStart: day}
	}
	require.NoError(t, repo.BulkInsert(ctx, rows))
	page, next, err = repo.Page(ctx, day, cut, nil)
	require.NoError(t, err)
	require.Empty(t, page)
	require.NotNil(t, next)
	page, next, err = repo.Page(ctx, day, cut, next)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Nil(t, next)
	require.NoError(t, repo.BulkInsert(ctx, []usageanalytics.ExpandedUsage{{IsBackfill: true, Record: page[0], LocalDayStart: day}}))
	require.NoError(t, repo.VerifyDay(ctx, day, cut))
	require.NoError(t, repo.RebuildPartition(ctx, day))
}
