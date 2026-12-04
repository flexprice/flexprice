package cache

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestNewUsageRollupKeys(t *testing.T) {
	hour := time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		usage      usagerollup.HourlyUsage
		wantQty    string
		wantMax    string
		wantActive string
		wantField  string
	}{
		{
			name:       "sum",
			usage:      usagerollup.HourlyUsage{ExternalCustomerID: "cust_1", Hour: hour, MeterID: "meter_a", Aggregation: types.AggregationSum},
			wantQty:    "tenant_1:env_1:usage_rollup_qty:v1::cust_1:2026111813",
			wantMax:    "tenant_1:env_1:usage_rollup_max:v1::cust_1:2026111813",
			wantActive: "tenant_1:env_1:usage_rollup_active:v1::2026111813",
			wantField:  "sum:meter_a",
		},
		{
			name:       "count with a non-UTC hour",
			usage:      usagerollup.HourlyUsage{ExternalCustomerID: "cust_1", Hour: hour.In(time.FixedZone("IST", 5*3600+1800)), MeterID: "meter_b", Aggregation: types.AggregationCount},
			wantQty:    "tenant_1:env_1:usage_rollup_qty:v1::cust_1:2026111813",
			wantMax:    "tenant_1:env_1:usage_rollup_max:v1::cust_1:2026111813",
			wantActive: "tenant_1:env_1:usage_rollup_active:v1::2026111813",
			wantField:  "count:meter_b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := newUsageRollupKeys(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1"), tt.usage)
			require.Equal(t, tt.wantQty, keys.qty)
			require.Equal(t, tt.wantMax, keys.max)
			require.Equal(t, tt.wantActive, keys.active)
			require.Equal(t, tt.wantField, keys.field)
		})
	}
}

func TestNewHourlyUsageRepositoryWithoutRedis(t *testing.T) {
	tests := []struct {
		name        string
		usageRollup config.UsageRollupConfig
		singleDup   bool
		bulkDedup   bool
		wantErrMsg  string
	}{
		{name: "disabled returns no store, whatever dedup is"},
		{name: "enabled without tenants returns no store", usageRollup: config.UsageRollupConfig{Enabled: true}, singleDup: true, bulkDedup: true},
		{name: "enabled for listed tenants without Redis fails", usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_1"}}, singleDup: true, bulkDedup: true, wantErrMsg: "Redis is not available"},
		{name: "enabled with single-event dedup off fails", usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_1"}}, bulkDedup: true, wantErrMsg: "meter_usage_tracking.redis_deduplication_enabled=true"},
		{name: "enabled with bulk dedup off fails", usageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_1"}}, singleDup: true, wantErrMsg: "bulk_meter_usage_tracking.redis_deduplication_enabled=true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Configuration{
				UsageRollup:            tt.usageRollup,
				MeterUsageTracking:     config.MeterUsageTrackingConfig{RedisDeduplicationEnabled: tt.singleDup},
				BulkMeterUsageTracking: config.BulkMeterUsageTrackingConfig{RedisDeduplicationEnabled: tt.bulkDedup},
			}
			store, err := NewHourlyUsageRepository(cfg, nil, logger.NewNoopLogger())
			require.Nil(t, store)
			if tt.wantErrMsg != "" {
				require.ErrorContains(t, err, tt.wantErrMsg)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestActiveSetOutlivesLastRead(t *testing.T) {
	var c config.UsageRollupConfig
	hour := time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	run := hour.Add(time.Hour + c.GetLateWindow() + c.GetCutoffGrace())
	require.True(t, c.Cutoff(run).Equal(hour.Add(time.Hour)), "this run checkpoints the hour")
	require.True(t, hour.Add(activeSetTTL(c)).After(run.Add(30*time.Minute)),
		"a set written at the start of its hour must outlive the run that reads it, with room for a retry")
}

func TestMergeHourlyUsage(t *testing.T) {
	hour := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	at := func(hours int) time.Time { return hour.Add(time.Duration(hours) * time.Hour) }
	d := decimal.RequireFromString
	usage := func(customer string, ts time.Time, meterID string, aggregation types.AggregationType, qty string) usagerollup.HourlyUsage {
		return usagerollup.HourlyUsage{ExternalCustomerID: customer, Hour: ts, MeterID: meterID, Aggregation: aggregation, Quantity: d(qty)}
	}
	tests := []struct {
		name string
		in   []usagerollup.HourlyUsage
		want []usagerollup.HourlyUsage
	}{
		{
			name: "sum adds within an hour and keeps hours apart",
			in: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m1", types.AggregationSum, "2.5"),
				usage("c1", at(0), "m1", types.AggregationSum, "-0.5"),
				usage("c1", at(1), "m1", types.AggregationSum, "4"),
			},
			want: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m1", types.AggregationSum, "2"),
				usage("c1", at(1), "m1", types.AggregationSum, "4"),
			},
		},
		{
			name: "count adds the event counts",
			in: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m2", types.AggregationCount, "1"),
				usage("c1", at(0), "m2", types.AggregationCount, "1"),
			},
			want: []usagerollup.HourlyUsage{usage("c1", at(0), "m2", types.AggregationCount, "2")},
		},
		{
			name: "max keeps the highest value, including when all are negative",
			in: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m3", types.AggregationMax, "-5"),
				usage("c1", at(0), "m3", types.AggregationMax, "-2"),
				usage("c1", at(0), "m3", types.AggregationMax, "-9"),
			},
			want: []usagerollup.HourlyUsage{usage("c1", at(0), "m3", types.AggregationMax, "-2")},
		},
		{
			name: "customers and meters stay separate",
			in: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m1", types.AggregationSum, "1"),
				usage("c2", at(0), "m1", types.AggregationSum, "1"),
				usage("c1", at(0), "m4", types.AggregationSum, "1"),
			},
			want: []usagerollup.HourlyUsage{
				usage("c1", at(0), "m1", types.AggregationSum, "1"),
				usage("c2", at(0), "m1", types.AggregationSum, "1"),
				usage("c1", at(0), "m4", types.AggregationSum, "1"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeHourlyUsage(tt.in)
			require.Len(t, got, len(tt.want))
			for i := range tt.want {
				require.Equal(t, tt.want[i].ExternalCustomerID, got[i].ExternalCustomerID)
				require.True(t, tt.want[i].Hour.Equal(got[i].Hour), "hour %s, want %s", got[i].Hour, tt.want[i].Hour)
				require.Equal(t, tt.want[i].MeterID, got[i].MeterID)
				require.Equal(t, tt.want[i].Aggregation, got[i].Aggregation)
				require.True(t, tt.want[i].Quantity.Equal(got[i].Quantity), "quantity %s, want %s", got[i].Quantity, tt.want[i].Quantity)
			}
		})
	}
}

// Increment merges a batch per customer, meter and hour, and writes it through the Redis cache.
func TestIncrementWritesHourlyUsage(t *testing.T) {
	redis := testutil.NewInMemoryRedis().(*testutil.InMemoryRedis)
	repo := &hourlyUsageRepository{cache: redis}
	hour := time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC)
	usage := func(meterID string, aggregation types.AggregationType, qty int64) usagerollup.HourlyUsage {
		return usagerollup.HourlyUsage{ExternalCustomerID: "cust_1", Hour: hour, MeterID: meterID, Aggregation: aggregation, Quantity: decimal.NewFromInt(qty)}
	}
	batch := []usagerollup.HourlyUsage{
		usage("meter_sum", types.AggregationSum, 2),
		usage("meter_sum", types.AggregationSum, 3),
		usage("meter_count", types.AggregationCount, 1),
		usage("meter_max", types.AggregationMax, 4),
		usage("meter_max", types.AggregationMax, 9),
	}

	require.Error(t, repo.Increment(context.Background(), batch), "tenant and environment are required")

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")
	require.NoError(t, repo.Increment(ctx, batch))
	require.Equal(t, "5", redis.HashField("tenant_1:env_1:usage_rollup_qty:v1::cust_1:2026111813", "sum:meter_sum").String())
	require.Equal(t, "1", redis.HashField("tenant_1:env_1:usage_rollup_qty:v1::cust_1:2026111813", "count:meter_count").String())
	maxScore, ok := redis.MaxScore("tenant_1:env_1:usage_rollup_max:v1::cust_1:2026111813", "meter_max")
	require.True(t, ok)
	require.Equal(t, float64(9), maxScore)
	require.True(t, redis.SetHas("tenant_1:env_1:usage_rollup_active:v1::2026111813", "cust_1"))
}

// Usage written by Increment reads back per meter from ListCustomerHourlyUsage.
func TestHourlyUsageRepositoryRoundTrip(t *testing.T) {
	store := &hourlyUsageRepository{cache: testutil.NewInMemoryRedis()}
	ctx := types.SetEnvironmentID(context.WithValue(context.Background(), types.CtxTenantID, "tenant_rt"), "env_rt")
	hour := time.Now().UTC().Truncate(time.Hour)
	usage := func(meterID string, aggregation types.AggregationType, qty string) usagerollup.HourlyUsage {
		return usagerollup.HourlyUsage{ExternalCustomerID: "cust_rt", Hour: hour, MeterID: meterID, Aggregation: aggregation, Quantity: decimal.RequireFromString(qty)}
	}
	require.NoError(t, store.Increment(ctx, []usagerollup.HourlyUsage{
		usage("m_sum", types.AggregationSum, "0.1"), usage("m_count", types.AggregationCount, "3"), usage("m_max", types.AggregationMax, "-2"),
	}))
	require.NoError(t, store.Increment(ctx, []usagerollup.HourlyUsage{
		usage("m_sum", types.AggregationSum, "0.2"), usage("m_max", types.AggregationMax, "-5"),
	}))

	got, err := store.ListCustomerHourlyUsage(ctx, "cust_rt", []time.Time{hour, hour.Add(time.Hour)})
	require.NoError(t, err)
	byMeter := map[string]usagerollup.HourlyUsage{}
	for _, b := range got {
		byMeter[b.MeterID] = b
	}
	require.Len(t, byMeter, 3)
	require.Equal(t, "0.3", byMeter["m_sum"].Quantity.String())
	require.Equal(t, types.AggregationCount, byMeter["m_count"].Aggregation)
	require.Equal(t, "3", byMeter["m_count"].Quantity.String())
	require.Equal(t, "-2", byMeter["m_max"].Quantity.String())
}
