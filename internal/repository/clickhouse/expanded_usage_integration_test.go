package clickhouse

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestExpandedUsageDaily_Integration(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewMeterUsageExpandedRepository(store)
	tenant := uuid.NewString()
	ctx := types.SetEnvironmentID(context.WithValue(context.Background(), types.CtxTenantID, tenant), "env")
	stamp := time.Now().UTC()
	day := types.FloorToStartOfDay(stamp, "Asia/Kolkata")
	var rows []usageanalytics.ExpandedUsage
	for _, value := range []string{"4.125", "-1.25", "100000000000.500000000000001"} {
		rows = append(rows, usageanalytics.ExpandedUsage{
			Record:        &events.MeterUsage{Event: events.Event{Timestamp: stamp, IngestedAt: stamp, ExternalCustomerID: "cust", TenantID: tenant, EnvironmentID: "env", ID: uuid.NewString()}, MeterID: "meter", QtyTotal: decimal.RequireFromString(value)},
			LocalDayStart: day, Slots: [8]string{"project"},
		})
	}
	require.Error(t, repo.BulkInsert(types.SetEnvironmentID(ctx, "other"), rows))
	require.NoError(t, repo.BulkInsert(ctx, rows[:2]))
	require.NoError(t, repo.BulkInsert(ctx, rows[2:]))
	// Rebuild inputs must bypass the incremental view.
	require.NoError(t, store.GetConn().Exec(ctx, `INSERT INTO meter_usage_expanded
 SELECT * REPLACE (toUInt8(1) AS is_backfill, generateUUIDv4()::String AS id)
 FROM meter_usage_expanded WHERE tenant_id = ? AND environment_id = ?`, tenant, "env"))
	var sum, maximum decimal.Decimal
	var count int64
	require.NoError(t, store.GetConn().QueryRow(ctx, `SELECT sum(quantity),sum(event_count),max(max_qty)
 FROM analytics_rollup_daily WHERE tenant_id = ? AND environment_id = ? AND bucket_start = ? AND property_1 = 'project'`, tenant, "env", day).Scan(&sum, &count, &maximum))
	require.Equal(t, "100000000003.375000000000001", sum.String())
	require.Equal(t, int64(3), count)
	require.Equal(t, "100000000000.500000000000001", maximum.String())
}
