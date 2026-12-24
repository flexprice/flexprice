package clickhouse

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// newRealClickHouseTestStore builds a real *clickhouse.ClickHouseStore backed
// by an actual ClickHouse instance. Configuration comes from
// FLEXPRICE_TEST_CLICKHOUSE_* env vars (defaults match the docker-compose dev
// stack), mirroring internal/repository/ent/revenue_fact_test.go's harness.
//
// Skips (instead of failing) when no reachable ClickHouse is configured, so it
// does not break `make test` / CI runs without a live database.
func newRealClickHouseTestStore(t *testing.T) *clickhouse.ClickHouseStore {
	t.Helper()

	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	database := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_DATABASE", "flexprice")

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{
			Address:        address,
			Username:       username,
			Password:       password,
			Database:       database,
			MaxMemoryUsage: 1,
		},
	}

	store, err := clickhouse.NewClickHouseStore(cfg, nil)
	if err != nil {
		t.Skipf("skipping: real ClickHouse test instance not reachable at %s (%v)", address, err)
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := store.GetConn().Ping(ctx); err != nil {
		t.Skipf("skipping: real ClickHouse test instance not reachable at %s (%v)", address, err)
		return nil
	}

	t.Cleanup(func() {
		_ = store.Close()
	})

	return store
}

func chEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestGetDailyUsageByMeter_Integration proves GetDailyUsageByMeter runs against
// a real ClickHouse instance and keys its per-day rows by meter. Skips
// automatically when ClickHouse isn't reachable (see
// newRealClickHouseTestStore) — this test's job is to compile and exercise real
// wiring, not to assert on seeded data.
func TestGetDailyUsageByMeter_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)

	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)

	repo := NewMeterUsageRepository(store, log)

	meterA := "test_meter_" + uuid.NewString()
	meterB := "test_meter_" + uuid.NewString()
	params := &events.DailyUsageParams{
		TenantID:      "test_tenant_" + uuid.NewString(),
		EnvironmentID: "test_env_" + uuid.NewString(),
		MeterIDs:      []string{meterA, meterB},
		StartTime:     time.Now().UTC().AddDate(0, 0, -30),
		EndTime:       time.Now().UTC(),
		UseFinal:      true,
	}

	byMeter, err := repo.GetDailyUsageByMeter(context.Background(), params)
	require.NoError(t, err)

	// Whatever comes back must be attributed to a meter we asked for, and the
	// days within a meter must be ordered — the caller accumulates in order.
	for meterID, points := range byMeter {
		require.Contains(t, params.MeterIDs, meterID, "a meter we did not ask for came back")
		for i := 1; i < len(points); i++ {
			require.False(t, points[i].Day.Before(points[i-1].Day), "days must be ordered within a meter")
		}
	}

	// An empty meter list must not issue a query at all.
	empty, err := repo.GetDailyUsageByMeter(context.Background(), &events.DailyUsageParams{
		TenantID: params.TenantID, EnvironmentID: params.EnvironmentID,
	})
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestGetUsageMultiMeterBillingGroups_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := &MeterUsageRepository{
		store: store,
		qb:    NewMeterUsageQueryBuilder(),
	}
	params := &events.MeterUsageQueryParams{
		TenantID:            "batch_tenant",
		EnvironmentID:       "batch_env",
		ExternalCustomerIDs: []string{"batch_customer"},
		MeterIDs:            []string{"meter_a", "meter_b"},
		AggregationType:     types.AggregationMax,
		WindowSize:          types.WindowSizeDay,
		GroupBy:             []string{"properties.instance"},
		StartTime:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		EndTime:             time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
	}
	// A CTE fixture exercises the real query and scanner without writing shared tables.
	fixture := `WITH meter_usage AS (
		SELECT row.1 AS meter_id, row.2 AS id, toJSONString(map('instance', row.3)) AS properties, toDecimal128(row.4, 8) AS qty_total,
			toDateTime('2026-01-01 12:00:00', 'UTC') AS timestamp,
			'batch_tenant' AS tenant_id, row.5 AS environment_id, row.6 AS external_customer_id
		FROM (SELECT arrayJoin([
			('meter_a', 'a1', 'x', 60, 'batch_env', 'batch_customer'),
			('meter_a', 'a2', 'x', 120, 'batch_env', 'batch_customer'),
			('meter_a', 'a3', 'y', 180, 'batch_env', 'batch_customer'),
			('meter_b', 'b1', 'x', 70, 'batch_env', 'batch_customer'),
			('meter_a', 'other_env', 'x', 9999, 'other_env', 'batch_customer'),
			('meter_a', 'other_customer', 'x', 9999, 'batch_env', 'other_customer')
		]) AS row)
	) `
	query := fixture + BuildMultiMeterQuery("MAX(qty_total)", params, repo.qb)
	_, args := repo.qb.BuildWhereClause(params)
	results, err := repo.executeMultiMeterWindowedQuery(context.Background(), query, args, params)
	require.NoError(t, err)
	require.Len(t, results, 2)
	for _, result := range results {
		switch result.MeterID {
		case "meter_a":
			require.Equal(t, "300", result.TotalValue.String())
			require.Len(t, result.Points, 2)
			require.Equal(t, "120", result.Points[0].Value.String())
			require.Equal(t, "180", result.Points[1].Value.String())
		case "meter_b":
			require.Equal(t, "70", result.TotalValue.String())
			require.Len(t, result.Points, 1)
		default:
			t.Fatalf("unexpected meter %s", result.MeterID)
		}
	}
}

// One query totals each meter over several time ranges. Range edges compare at whole seconds, as meter_usage
// stores timestamps.
func TestGetUsageByRanges_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	repo := NewMeterUsageRepository(store, log)
	ctx := context.Background()

	tenantID, envID, customerID := "test_tenant_"+uuid.NewString(), "test_env_"+uuid.NewString(), "ext_"+uuid.NewString()
	meterA, meterB, meterC := "meter_a_"+uuid.NewString(), "meter_b_"+uuid.NewString(), "meter_c_"+uuid.NewString()
	base := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	row := func(meterID string, at time.Duration, qty int64) *events.MeterUsage {
		return &events.MeterUsage{Event: events.Event{ID: uuid.NewString(), TenantID: tenantID, EnvironmentID: envID,
			ExternalCustomerID: customerID, Timestamp: base.Add(at)}, MeterID: meterID, QtyTotal: decimal.NewFromInt(qty)}
	}
	require.NoError(t, repo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		row(meterA, time.Hour, 2), row(meterA, time.Hour+30*time.Second, 3), row(meterA, 2*time.Hour, 5),
		row(meterB, time.Hour+30*time.Second, 7), row(meterB, 4*time.Hour, 11),
		row(meterC, time.Hour+15*time.Minute, 1), row(meterC, time.Hour+16*time.Minute, 1),
	}))

	edge := base.Add(time.Hour + 30*time.Second + 400*time.Millisecond)
	sums, err := repo.GetUsageByRanges(ctx, &events.MeterUsageQueryParams{TenantID: tenantID, EnvironmentID: envID,
		ExternalCustomerID: customerID, AggregationType: types.AggregationSum, MeterIDs: []string{meterA, meterB},
		TimeRanges: []events.TimeRange{{Start: base, End: edge}, {Start: edge, End: base.Add(3 * time.Hour)}}})
	require.NoError(t, err)
	got := map[string]string{}
	for _, total := range sums {
		got[fmt.Sprintf("%s/%d", total.MeterID, total.Range)] = total.Quantity.String()
	}
	require.Equal(t, map[string]string{
		meterA + "/0": "2", // the 30s row is in the edge's second, which belongs to the later range
		meterA + "/1": "8",
		meterB + "/1": "7", // the 4h row is outside every range
	}, got)

	counts, err := repo.GetUsageByRanges(ctx, &events.MeterUsageQueryParams{TenantID: tenantID, EnvironmentID: envID,
		ExternalCustomerID: customerID, AggregationType: types.AggregationCount, MeterIDs: []string{meterC},
		TimeRanges: []events.TimeRange{{Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}}})
	require.NoError(t, err)
	require.Len(t, counts, 1)
	require.Equal(t, "2", counts[0].Quantity.String())
}

func TestGetSampleEvents_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	repo := NewMeterUsageRepository(store, log)
	ctx := context.Background()

	tenantID, meterA, meterB := "test_tenant_"+uuid.NewString(), "meter_a_"+uuid.NewString(), "meter_b_"+uuid.NewString()
	at := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	row := func(id, tenant, meterID string, ts time.Time) *events.MeterUsage {
		return &events.MeterUsage{MeterID: meterID, QtyTotal: decimal.NewFromInt(1), Event: events.Event{
			ID: id, TenantID: tenant, EnvironmentID: "env", ExternalCustomerID: "ext", EventName: "llm", Source: "api",
			Timestamp: ts, Properties: map[string]interface{}{"model": id},
		}}
	}
	require.NoError(t, repo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{
		row("e1", tenantID, meterA, at), row("e1", tenantID, meterB, at), row("e2", tenantID, meterA, at), row("e3", tenantID, meterB, at),
		row("too_old", tenantID, meterA, at.Add(-2*time.Hour)), row("other_meter", tenantID, "meter_c", at),
	}))
	for _, id := range []string{"e1", "e2", "e3", "e4"} {
		otherTenant, otherEnv := row(id, tenantID+"_2", meterA, at), row(id, tenantID, meterA, at)
		otherEnv.EnvironmentID = "other_env"
		otherTenant.Properties = map[string]interface{}{"model": "another tenant's"}
		otherEnv.Properties = map[string]interface{}{"model": "another environment's"}
		require.NoError(t, repo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{otherTenant, otherEnv}))
	}

	params := &events.MeterUsageQueryParams{TenantID: tenantID, EnvironmentID: "env", MeterIDs: []string{meterA, meterB},
		StartTime: at.Add(-time.Hour), EndTime: at.Add(time.Hour)}
	for limit, want := range map[int]int{2: 2, 3: 3, 10: 3} {
		samples, err := repo.GetSampleEvents(ctx, params, limit)
		require.NoError(t, err)
		ids := map[string]bool{}
		for _, sample := range samples {
			ids[sample.ID] = true
			require.Contains(t, []string{"e1", "e2", "e3"}, sample.ID)
			require.Equal(t, map[string]interface{}{"model": sample.ID}, sample.Properties)
			require.True(t, at.Equal(sample.Timestamp), "got %s", sample.Timestamp)
			require.Equal(t, []string{"ext", "llm", "api"}, []string{sample.ExternalCustomerID, sample.EventName, sample.Source})
		}
		require.Len(t, samples, want)
		require.Len(t, ids, want, "an event counted by two meters is one sample")
	}
}
