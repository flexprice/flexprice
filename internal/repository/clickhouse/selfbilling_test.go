package clickhouse

import (
	"context"
	"fmt"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelfBillingEventCountQuery(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"only_selected_tenants", "AND tenant_id IN {tenants:Array(String)}"},
		{"hour_bucket_in_utc", "toStartOfHour(ingested_at, 'UTC') AS hour"},
		{"distinct_event_ids", "uniqExact(id)"},
		{"ingest_window_lower_bound", "ingested_at >= {start:DateTime64(3, 'UTC')}"},
		{"ingest_window_upper_bound", "ingested_at < {end:DateTime64(3, 'UTC')}"},
		{"grouped_per_tenant_env_hour", "GROUP BY tenant_id, environment_id, hour"},
		{"memory_bounded", "SETTINGS max_memory_usage = 96636764160"},
		{"late_cutoff_per_event_not_per_run", "AND timestamp >= ingested_at - INTERVAL 30 DAY"},
		{"event_age_bound_prunes_partitions", "AND timestamp >= {earliest:DateTime64(3, 'UTC')}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Contains(t, selfBillingEventCountQuery, tt.want)
		})
	}

	assert.Equal(t, 30*24*time.Hour, selfBillingLateEventHorizon)
}

func TestSelfBillingLargeTenantScope(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	repo := NewSelfBillingRepository(store, nil)
	hour := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	ids := make([]string, 10_000)
	for i := range ids {
		ids[i] = fmt.Sprintf("tenant_%026d", i)
	}

	events, err := ext.NewTable("events",
		ext.Column("tenant_id", "String"),
		ext.Column("environment_id", "String"),
		ext.Column("id", "String"),
		ext.Column("ingested_at", "DateTime64(3, 'UTC')"),
		ext.Column("timestamp", "DateTime64(3, 'UTC')"),
	)
	require.NoError(t, err)
	for _, id := range []string{ids[0], ids[len(ids)-1], "foreign"} {
		require.NoError(t, events.Append(id, "env", "event", hour, hour))
	}

	end := hour.Add(time.Hour)
	require.NoError(t, events.Append(ids[1], "env", "next_hour", end, end))
	require.NoError(t, events.Append(ids[2], "env", "late", hour, hour.Add(-31*24*time.Hour)))

	ctx := ch.Context(context.Background(),
		ch.WithExternalTable(events),
		ch.WithSettings(ch.Settings{"max_query_size": 256 * 1024}),
	)
	rows, err := repo.CountEventsByTenantHour(ctx, hour, end, ids)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.ElementsMatch(t, []string{ids[0], ids[len(ids)-1]}, []string{rows[0].TenantID, rows[1].TenantID})
}
