package clickhouse

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maliciousProperty and maliciousValue mirror the live-verified staging PoC:
// POST /v1/events/usage with filters: {"x') OR 1=1 -- ": ["a"]} caused a
// 500 database_error because the property name reached ClickHouse unescaped.
const (
	maliciousProperty = "x') OR 1=1 -- "
	maliciousValue    = "y') OR 1=1 -- "
)

func testCtx() context.Context {
	ctx := context.Background()
	ctx = types.SetTenantID(ctx, "tenant_injection_test")
	ctx = types.SetEnvironmentID(ctx, "env_injection_test")
	return ctx
}

func baseUsageParams() *events.UsageParams {
	return &events.UsageParams{
		EventName:    "api_calls",
		PropertyName: "value",
		StartTime:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		EndTime:      time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC),
	}
}

// assertNoRawInjection asserts the raw malicious strings never appear literally
// in the query text, and that they DO appear in args (bound via `?`).
func assertNoRawInjection(t *testing.T, query string, args []interface{}) {
	t.Helper()
	assert.NotContains(t, query, "OR 1=1", "malicious payload leaked into SQL string")
	assert.NotContains(t, query, maliciousProperty, "raw filter property leaked into SQL string")
	assert.NotContains(t, query, maliciousValue, "raw filter value leaked into SQL string")
	assert.Contains(t, args, maliciousProperty, "filter property must be bound as an arg")
	assert.Contains(t, args, maliciousValue, "filter value must be bound as an arg")
}

func TestBuildFilterConditions(t *testing.T) {
	cases := []struct {
		name     string
		filters  map[string][]string
		excluded map[string][]string
		validate func(*testing.T, string, []interface{})
	}{
		{
			name:    "Parameterized",
			filters: map[string][]string{maliciousProperty: {"a"}},
			validate: func(t *testing.T, clause string, args []interface{}) {
				assert.NotContains(t, clause, "OR 1=1", "raw filter value leaked into SQL string")
				assert.NotContains(t, clause, "x')", "raw property name leaked into SQL string")
				assert.Contains(t, clause, "JSONExtractString(properties, ?)")
				assert.Contains(t, args, maliciousProperty)
				assert.Contains(t, args, "a")
			},
		},
		{
			name:     "Excluded properties are optional and bound",
			excluded: map[string][]string{maliciousProperty: {"staff", "test"}},
			validate: func(t *testing.T, clause string, args []interface{}) {
				assert.Contains(t, clause, "NOT (JSONHas(properties, ?)")
				assert.NotContains(t, clause, maliciousProperty)
				assert.Contains(t, args, maliciousProperty)
				assert.Contains(t, args, []string{"staff", "test"})
			},
		},
		{
			name:    "MultiValue",
			filters: map[string][]string{"region": {"us", "eu"}},
			validate: func(t *testing.T, clause string, args []interface{}) {
				assert.Contains(t, clause, "JSONExtractString(properties, ?) IN (?,?)")
				assert.Equal(t, []interface{}{"region", "us", "eu"}, args)
			},
		},
		{
			name:    "Empty",
			filters: nil,
			validate: func(t *testing.T, clause string, args []interface{}) {
				assert.Equal(t, "", clause)
				assert.Nil(t, args)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clause, args := buildFilterConditions(tc.filters, tc.excluded)
			tc.validate(t, clause, args)
		})
	}
}

func TestBuildUsageEventCustomerFilters_Parameterized(t *testing.T) {
	params := &events.UsageParams{
		ExternalCustomerID: maliciousProperty,
		CustomerID:         maliciousValue,
	}
	externalFilter, customerFilter, args := buildUsageEventCustomerFilters(params)

	assert.Equal(t, "AND external_customer_id = ?", externalFilter)
	assert.Equal(t, "AND customer_id = ?", customerFilter)
	assert.NotContains(t, externalFilter, "OR 1=1")
	assert.NotContains(t, customerFilter, "OR 1=1")
	assert.Contains(t, args, maliciousProperty)
	assert.Contains(t, args, maliciousValue)
}

func TestBuildUsageEventCustomerFilters_MultiExternalIDs(t *testing.T) {
	params := &events.UsageParams{
		ExternalCustomerIDs: []string{maliciousProperty, "cust-2"},
	}
	externalFilter, _, args := buildUsageEventCustomerFilters(params)

	assert.Contains(t, externalFilter, "IN (?, ?)")
	assert.NotContains(t, externalFilter, maliciousProperty)
	assert.Equal(t, []interface{}{maliciousProperty, "cust-2"}, args)
}

// --- Aggregator.GetQuery injection tests ---
// Each aggregator's GetQuery must never interpolate filter property names/values,
// customer IDs, or event name into the raw query string — they must appear only
// in the returned args slice.

func TestAggregatorGetQuery_NoInjection(t *testing.T) {
	ctx := testCtx()

	aggregators := []events.Aggregator{
		&CountAggregator{},
		&SumAggregator{},
		&AvgAggregator{},
		&CountUniqueAggregator{},
		&LatestAggregator{},
		&SumWithMultiAggregator{},
		&MaxAggregator{},
		&WeightedSumAggregator{},
	}

	for _, agg := range aggregators {
		for _, bucketSize := range []types.WindowSize{"", types.WindowSizeHour} {
			name := string(agg.GetType())
			if bucketSize != "" {
				name += "_windowed"
			}
			t.Run(name, func(t *testing.T) {
				params := baseUsageParams()
				// Sum/Max branch on BucketSize; the other six aggregators window on
				// WindowSize. Set both so every "_windowed" subtest exercises the
				// windowed query path rather than silently rerunning the plain one.
				params.BucketSize = bucketSize
				params.WindowSize = bucketSize
				params.ExternalCustomerID = maliciousProperty
				params.Filters = map[string][]string{maliciousProperty: {maliciousValue}}
				if agg.GetType() == types.AggregationSumWithMultiplier {
					m := decimal.NewFromInt(1)
					params.Multiplier = &m
				}

				query, args := agg.GetQuery(ctx, params)

				assertNoRawInjection(t, query, args)
			})
		}
	}
}

func TestCountAggregator_GetQuery_TenantEnvironmentEventNameBound(t *testing.T) {
	ctx := testCtx()
	params := baseUsageParams()
	params.EventName = maliciousProperty

	agg := &CountAggregator{}
	query, args := agg.GetQuery(ctx, params)

	assert.NotContains(t, query, "OR 1=1")
	assert.NotContains(t, query, maliciousProperty)
	assert.Contains(t, args, maliciousProperty)
	assert.Contains(t, args, "tenant_injection_test")
	assert.Contains(t, args, "env_injection_test")
}

// The consumer decides with MeterTimeFilters.Matches and raw usage queries decide in SQL, so
// both must agree on every event.
func TestTimeFilterConditionAgreesWithMatches(t *testing.T) {
	store := newRealClickHouseTestStore(t)
	scope := "time_filter_test_" + uuid.NewString()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, scope), scope)
	repo := NewEventRepository(store, logger.NewNoopLogger())

	// New York skips an hour on 8 March 2026.
	start := time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	var timestamps []time.Time
	for at := start; at.Before(end); at = at.Add(15 * time.Minute) {
		timestamps = append(timestamps, at, at.Add(-time.Millisecond))
	}
	batch := make([]*events.Event, 0, len(timestamps))
	for _, at := range timestamps {
		batch = append(batch, events.NewEvent(scope, scope, scope, map[string]any{"value": 1}, at, uuid.NewString(), "", "", scope))
	}
	require.NoError(t, repo.BulkInsertEvents(ctx, batch))

	window := func(timezone string, from, to types.Bucket, effectiveFrom *time.Time) types.MeterTimeFilter {
		return types.MeterTimeFilter{Timezone: timezone, Windows: types.ActiveWindows{{Start: from, End: to}}, EffectiveFrom: effectiveFrom}
	}
	first, second := start.Add(20*time.Hour), start.Add(50*time.Hour)
	justAfterFirst := first.Add(time.Microsecond)
	allDay := types.MeterTimeFilter{Timezone: "Asia/Kolkata", Windows: types.ActiveWindows{}, EffectiveFrom: &second}
	twoWindows := window("Asia/Kolkata", types.Bucket{Hour: 9}, types.Bucket{Hour: 12}, nil)
	twoWindows.Windows = append(twoWindows.Windows, types.ActiveWindow{Start: types.Bucket{Hour: 18}, End: types.Bucket{Hour: 24}})

	for _, tc := range []struct {
		name    string
		filters types.MeterTimeFilters
	}{
		{"none", nil},
		{"daytime", types.MeterTimeFilters{window("Asia/Kolkata", types.Bucket{Hour: 8}, types.Bucket{Hour: 20}, nil)}},
		{"overnight", types.MeterTimeFilters{window("Asia/Kolkata", types.Bucket{Hour: 20}, types.Bucket{Hour: 8}, nil)}},
		{"two windows", types.MeterTimeFilters{twoWindows}},
		{"daylight saving change", types.MeterTimeFilters{window("America/New_York", types.Bucket{Hour: 1, Minute: 30}, types.Bucket{Hour: 3, Minute: 30}, nil)}},
		{"starts later", types.MeterTimeFilters{window("Asia/Kolkata", types.Bucket{Hour: 8}, types.Bucket{Hour: 20}, &first)}},
		{"starts a microsecond after an event", types.MeterTimeFilters{window("Asia/Kolkata", types.Bucket{Hour: 8}, types.Bucket{Hour: 20}, &justAfterFirst)}},
		{"moved twice, with a new timezone", types.MeterTimeFilters{
			window("Asia/Kolkata", types.Bucket{Hour: 8}, types.Bucket{Hour: 20}, nil),
			window("America/New_York", types.Bucket{Hour: 20}, types.Bucket{Hour: 8}, &first),
			window("Asia/Kolkata", types.Bucket{Hour: 9}, types.Bucket{Hour: 21}, &second),
		}},
		{"removed", types.MeterTimeFilters{window("Asia/Kolkata", types.Bucket{Hour: 8}, types.Bucket{Hour: 20}, nil), allDay}},
		{"only all day", types.MeterTimeFilters{{Timezone: "Asia/Kolkata", Windows: types.ActiveWindows{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want int64
			for _, at := range timestamps {
				if !at.Before(start) && tc.filters.Matches(at) {
					want++
				}
			}

			for _, aggregation := range []types.AggregationType{types.AggregationCount, types.AggregationSum} {
				usage, err := repo.GetUsage(ctx, &events.UsageParams{
					EventName: scope, ExternalCustomerID: scope, PropertyName: "value", AggregationType: aggregation,
					StartTime: start, EndTime: end, TimeFilters: tc.filters,
				})
				require.NoError(t, err)
				require.Equal(t, decimal.NewFromInt(want).String(), usage.Value.String(), aggregation)
			}

			_, total, err := repo.GetEvents(ctx, &events.GetEventsParams{
				EventName: scope, StartTime: start, EndTime: end, TimeFilters: tc.filters, PageSize: 1, CountTotal: true,
			})
			require.NoError(t, err)
			require.EqualValues(t, want, total)
		})
	}
}

func TestBuildTimeFilterConditionBindsTimezone(t *testing.T) {
	condition, args := buildTimeFilterCondition(types.MeterTimeFilters{
		{Timezone: maliciousValue, Windows: types.ActiveWindows{{Start: types.Bucket{Hour: 8}, End: types.Bucket{Hour: 20}}}},
	})
	assert.NotContains(t, condition, maliciousValue)
	assert.Contains(t, args, maliciousValue)
}
