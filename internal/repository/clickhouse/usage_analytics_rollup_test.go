package clickhouse

import (
	"context"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func rollupParams(start, end time.Time, zone *time.Location) *usageanalytics.QueryParams {
	q := testQuery(nil)
	q.Start, q.End, q.Timezone = start, end, zone
	return &usageanalytics.QueryParams{TenantID: "tenant", EnvironmentID: "env", Query: q,
		Lines:  []usageanalytics.LineWindow{testLine("li", "meter", start, end, "1")},
		Rollup: &usageanalytics.RollupRead{Slots: map[string]int{"user": 1, "app": 8}, Zones: map[string]*time.Location{"cust_a": zone}}}
}

func TestUsageRollupSources(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := time.Date(2026, 3, 8, 0, 0, 0, 0, ny)
	end := start.AddDate(0, 0, 1)
	require.Equal(t, 23*time.Hour, end.Sub(start))
	p := rollupParams(start, end, ny)
	sql := buildBreakdownSQL(p).query
	require.Contains(t, sql, "FROM analytics_rollup_daily")
	require.Contains(t, sql, "mu.property_1")
	require.NotContains(t, sql, "meter_usage_expanded")
	require.NotContains(t, sql, " FINAL")
	require.NotContains(t, sql, "UNION ALL")
	require.NotContains(t, sql, "JSONExtract")
	p.Query.Deduplicate = true
	require.NotContains(t, buildBreakdownSQL(p).query, "analytics_rollup_daily")
	require.Contains(t, buildBreakdownSQL(p).query, "FROM meter_usage_expanded AS mu FINAL")
	p.Query.WindowSize = types.WindowSizeDay
	p.Query.Timezone = time.UTC
	sql = buildPointsSQL(p, [][]string{{"a"}}).query
	require.Contains(t, sql, "FROM meter_usage_expanded AS mu FINAL")
	require.NotContains(t, sql, "analytics_rollup_daily")
	p = rollupParams(oct1.Add(time.Hour), nov1.Add(time.Hour), time.UTC)
	sql = buildBreakdownSQL(p).query
	require.Contains(t, sql, "UNION ALL")
	require.Contains(t, sql, "FROM meter_usage_expanded AS mu")
	require.NotContains(t, sql, " FINAL")
	require.NotContains(t, sql, "FROM meter_usage AS")
	b := breakdownSQLBuilder{query: p.Query, params: p}
	reads := b.usageReads()
	require.Len(t, reads, 2)
	require.Len(t, reads[0].slices, 1)
	require.Len(t, reads[1].slices, 2)
	require.Equal(t, oct1.AddDate(0, 0, 1).Unix(), reads[0].slices[0].start)
	require.Equal(t, nov1.Unix(), reads[0].slices[0].end)
}

func TestColumnBreakdownPricesDailyRowsDirectly(t *testing.T) {
	p := rollupParams(oct1, nov1.Add(time.Hour), time.UTC)
	p.Query.Columns = &keyApp
	sql := buildBreakdownSQL(p).query
	require.Contains(t, sql, "mu.property_8")
	require.Contains(t, sql, "toDecimal256(mu.quantity, 15) AS qty")
	require.Contains(t, sql, "toUInt64(mu.event_count) AS events")
	require.Contains(t, sql, "sum(toDecimal256(mu.qty_total, 15)) AS qty")
	require.Equal(t, 1, strings.Count(sql, "GROUP BY l.line_id"))
	p.Query.Columns = nil
	require.Equal(t, 2, strings.Count(buildBreakdownSQL(p).query, "GROUP BY l.line_id"))
}

func TestUsageRollupMixed_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	log := logger.NewNoopLogger()
	repo := NewUsageAnalyticsRepository(store, log)
	raw := &MeterUsageRepository{store: store, logger: log, qb: NewMeterUsageQueryBuilder()}
	p := rollupParams(oct1, nov1, time.UTC)
	p.TenantID = uuid.NewString()
	ctx := types.SetEnvironmentID(context.WithValue(context.Background(), types.CtxTenantID, p.TenantID), p.EnvironmentID)
	cut := oct15.Add(15 * time.Hour)
	p.Lines = []usageanalytics.LineWindow{testLine("old", "meter", oct1, cut, "1"), testLine("new", "meter", cut, nov1, "2")}
	p.Lines[1].ListUnitPrice = decimal.NewFromInt(3)
	p.Query.WindowSize = types.WindowSizeDay
	p.Query.Limit = 1
	p.Query.WithLineItemIDs = true
	p.Query.Columns = &keyApp
	p.Query.Metrics = []usageanalytics.Metric{{Key: keyApp, Type: types.AggregationCountUnique}}
	var records []*events.MeterUsage
	var rows []usageanalytics.ExpandedUsage
	for _, item := range []struct {
		project, app string
		stamp        time.Time
		qty          int64
	}{
		{"a", "build", oct1, 100}, {"b", "build", oct1, 45}, {"b", "build", oct1.Add(time.Hour), 45},
		{"b", "build", cut.Add(-time.Second), 1}, {"b", "run", cut, 25}, {"a", "run", nov1, 999},
	} {
		m := &events.MeterUsage{Event: events.Event{TenantID: p.TenantID, EnvironmentID: p.EnvironmentID, ExternalCustomerID: "cust_a", ID: uuid.NewString(), EventName: "usage", Timestamp: item.stamp, IngestedAt: item.stamp, Properties: map[string]any{"user": item.project, "app": item.app}}, MeterID: "meter", QtyTotal: decimal.NewFromInt(item.qty)}
		records = append(records, m)
		rows = append(rows, usageanalytics.ExpandedUsage{Record: m, LocalDayStart: item.stamp.Truncate(24 * time.Hour), Slots: [8]string{0: item.project, 7: item.app}})
	}
	require.NoError(t, raw.BulkInsertMeterUsage(ctx, records))
	require.NoError(t, NewMeterUsageExpandedRepository(store).BulkInsert(ctx, rows))
	compare := func() *usageanalytics.Result {
		t.Helper()
		rawParams := *p
		rawParams.Rollup = nil
		want, err := repo.GetBreakdown(ctx, &rawParams)
		require.NoError(t, err)
		got, err := repo.GetBreakdown(ctx, p)
		require.NoError(t, err)
		requireSameUsageResult(t, want, got)
		return got
	}
	first := compare()
	require.Equal(t, []string{"b"}, first.Items[0].Group)
	require.Equal(t, "141", first.Items[0].Amount.String())
	require.Equal(t, "166", first.Items[0].Subtotal.String())
	require.Equal(t, uint64(4), first.Items[0].EventCount)
	require.Equal(t, uint64(5), first.Totals.EventCount)
	p.Query.Offset = 1
	compare()
	p.Query.Offset = 5
	compare()
	p.Query.Offset = 0
	p.Lines = append(p.Lines, testLine("addon", "meter", oct1, nov1, "0.15"))
	p.Query.Filters = []usageanalytics.Filter{{Key: keyApp, Op: usageanalytics.FilterIn, Values: []string{"build"}}}
	compare()
}

func TestUsageRollupDeduplicate_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewUsageAnalyticsRepository(store, logger.NewNoopLogger())
	p := rollupParams(oct1, nov1, time.UTC)
	p.TenantID = uuid.NewString()
	p.Query.Deduplicate = true
	p.Query.WindowSize = types.WindowSizeDay
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), p.TenantID), p.EnvironmentID)
	require.NoError(t, store.GetConn().Exec(ctx, `INSERT INTO meter_usage_expanded
 (tenant_id, environment_id, external_customer_id, meter_id, id, timestamp, local_day_start, qty_total, property_1)
 SELECT ?, ?, 'cust_a', 'meter', 'replay', ?, ?, 7, 'a' FROM numbers(2)`,
		p.TenantID, p.EnvironmentID, oct1, oct1))
	got, err := repo.GetBreakdown(ctx, p)
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.Totals.EventCount)
	require.Equal(t, "7", got.Items[0].Amount.String())
}

func TestUsageAnalyticsLargeSum_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewUsageAnalyticsRepository(store, logger.NewNoopLogger())
	p := rollupParams(oct1, nov1, time.UTC)
	p.TenantID = uuid.NewString()
	p.Rollup = nil
	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), p.TenantID), p.EnvironmentID)
	require.NoError(t, store.GetConn().Exec(ctx, `INSERT INTO meter_usage
 (tenant_id, environment_id, external_customer_id, meter_id, id, timestamp, qty_total, properties)
 SELECT ?, ?, 'cust_a', 'meter', toString(number), ?, toDecimal128('90000000000000000000000', 15), '{}' FROM numbers(2)`,
		p.TenantID, p.EnvironmentID, oct1))
	got, err := repo.GetBreakdown(ctx, p)
	require.NoError(t, err)
	require.Equal(t, "180000000000000000000000", got.Items[0].Amount.String())
}

// Compare the rollup path against independently priced events, including a
// child whose local day starts at a different instant from its parent's.
func TestUsageRollupReference_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	log := logger.NewNoopLogger()
	raw := &MeterUsageRepository{store: store, logger: log, qb: NewMeterUsageQueryBuilder()}
	refUsage := testutil.NewInMemoryMeterUsageStore()
	ref := testutil.NewInMemoryUsageAnalyticsStore(refUsage)
	rng := rand.New(rand.NewSource(3115))
	f := seedUsageFixture(t, rng, raw, refUsage, false)
	repo := NewUsageAnalyticsRepository(store, log)
	ctx := context.Background()
	require.NoError(t, store.GetConn().Exec(ctx, `INSERT INTO meter_usage_expanded
 (tenant_id,environment_id,external_customer_id,timestamp,meter_id,id,ingested_at,local_day_start,qty_total,property_1,property_2,property_3)
 SELECT tenant_id,environment_id,external_customer_id,timestamp,meter_id,id,ingested_at,
 if(external_customer_id='child',toStartOfDay(timestamp,'Asia/Kolkata'),toStartOfDay(timestamp,'UTC')),qty_total,
 if(JSONType(properties,'user')='String', JSONExtractString(properties,'user'), JSONExtractRaw(properties,'user')),
 JSONExtractString(properties,'app'),JSONExtractString(properties,'owner')
 FROM meter_usage WHERE tenant_id=? AND environment_id=?`, f.tenantID, f.envID))
	zone, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	read := &usageanalytics.RollupRead{Slots: map[string]int{"user": 1, "app": 2, "owner": 3}, Zones: map[string]*time.Location{"parent": time.UTC, "child": zone}}
	for i := range 80 {
		q := randomUsageAnalyticsQuery(rng, i%2 == 0)
		if slices.Contains(q.Keys(), keySource) {
			continue
		}
		params := &usageanalytics.QueryParams{TenantID: f.tenantID, EnvironmentID: f.envID, Query: q, Lines: f.lines, Rollup: read}
		want, err := ref.GetBreakdown(ctx, params)
		require.NoError(t, err)
		got, err := repo.GetBreakdown(ctx, params)
		require.NoError(t, err)
		requireSameUsageResult(t, want, got)
	}
}
