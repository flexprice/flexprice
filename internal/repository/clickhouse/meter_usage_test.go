package clickhouse

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type MeterUsageQuerySuite struct {
	suite.Suite
	qb *MeterUsageQueryBuilder
}

func TestMeterUsageQuery(t *testing.T) {
	suite.Run(t, new(MeterUsageQuerySuite))
}

func (s *MeterUsageQuerySuite) SetupTest() {
	s.qb = NewMeterUsageQueryBuilder()
}

// GetUsage and GetUsageMultiMeter build the clause for the query and again for its arguments.
func (s *MeterUsageQuerySuite) TestPropertyFilters_KeepTheirOrder() {
	params := &events.MeterUsageQueryParams{
		TenantID:        "tenant",
		EnvironmentID:   "env",
		MeterID:         "meter",
		PropertyFilters: map[string][]string{"region": {"us"}, "model": {"a", "b"}},
	}
	for range 50 {
		where, args := s.qb.BuildWhereClause(params)
		s.Require().Contains(where, "JSONExtractString(properties, ?) IN (?,?) AND JSONExtractString(properties, ?) = ?")
		s.Require().Equal([]interface{}{"model", "a", "b", "region", "us"}, args[len(args)-5:])
	}
}

// --- Aggregator + getMeterUsageAggExpr tests ---

func (s *MeterUsageQuerySuite) TestAggregation_SUM() {
	agg := GetMeterUsageAggregator(types.AggregationSum)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "SUM(qty_total)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_COUNT() {
	agg := GetMeterUsageAggregator(types.AggregationCount)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "COUNT(DISTINCT id)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_COUNT_UNIQUE() {
	agg := GetMeterUsageAggregator(types.AggregationCountUnique)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "COUNT(DISTINCT unique_hash)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_MAX() {
	agg := GetMeterUsageAggregator(types.AggregationMax)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "MAX(qty_total)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_AVG() {
	agg := GetMeterUsageAggregator(types.AggregationAvg)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "ifNotFinite(AVG(qty_total), 0)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_LATEST() {
	agg := GetMeterUsageAggregator(types.AggregationLatest)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "argMax(qty_total, timestamp)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_SUM_WITH_MULTIPLIER() {
	agg := GetMeterUsageAggregator(types.AggregationSumWithMultiplier)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "SUM(qty_total)", aggExpr)
}

func (s *MeterUsageQuerySuite) TestAggregation_WEIGHTED_SUM() {
	agg := GetMeterUsageAggregator(types.AggregationWeightedSum)
	aggExpr := getMeterUsageAggExpr(agg)
	assert.Equal(s.T(), "SUM(qty_total)", aggExpr)
}

// --- Aggregator GetType tests ---

func (s *MeterUsageQuerySuite) TestAggregatorType() {
	assert.Equal(s.T(), types.AggregationSum, GetMeterUsageAggregator(types.AggregationSum).GetType())
	assert.Equal(s.T(), types.AggregationCount, GetMeterUsageAggregator(types.AggregationCount).GetType())
	assert.Equal(s.T(), types.AggregationCountUnique, GetMeterUsageAggregator(types.AggregationCountUnique).GetType())
	assert.Equal(s.T(), types.AggregationMax, GetMeterUsageAggregator(types.AggregationMax).GetType())
	assert.Equal(s.T(), types.AggregationAvg, GetMeterUsageAggregator(types.AggregationAvg).GetType())
	assert.Equal(s.T(), types.AggregationLatest, GetMeterUsageAggregator(types.AggregationLatest).GetType())
}

// --- MeterUsageQueryBuilder.BuildWhereClause tests ---

func (s *MeterUsageQuerySuite) TestWhereClause_Basic() {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)

	params := &events.MeterUsageQueryParams{
		TenantID:           "t1",
		EnvironmentID:      "env1",
		ExternalCustomerID: "cust1",
		MeterID:            "mtr1",
		StartTime:          start,
		EndTime:            end,
	}

	where, args := s.qb.BuildWhereClause(params)

	assert.Contains(s.T(), where, "tenant_id = ?")
	assert.Contains(s.T(), where, "environment_id = ?")
	assert.Contains(s.T(), where, "external_customer_id = ?")
	assert.Contains(s.T(), where, "meter_id = ?")
	assert.Contains(s.T(), where, "timestamp >= ?")
	assert.Contains(s.T(), where, "timestamp < ?")
	assert.Len(s.T(), args, 6)
	assert.Equal(s.T(), "t1", args[0])
	assert.Equal(s.T(), "env1", args[1])
	assert.Equal(s.T(), "cust1", args[2])
	assert.Equal(s.T(), "mtr1", args[3])
}

func (s *MeterUsageQuerySuite) TestWhereClause_MultiMeter() {
	params := &events.MeterUsageQueryParams{
		TenantID:      "t1",
		EnvironmentID: "env1",
		MeterIDs:      []string{"mtr1", "mtr2", "mtr3"},
	}

	where, args := s.qb.BuildWhereClause(params)

	assert.Contains(s.T(), where, "meter_id IN (?, ?, ?)")
	assert.Len(s.T(), args, 5) // tenant + env + 3 meters
}

func (s *MeterUsageQuerySuite) TestWhereClause_NoCustomer() {
	params := &events.MeterUsageQueryParams{
		TenantID:      "t1",
		EnvironmentID: "env1",
		MeterID:       "mtr1",
	}

	where, _ := s.qb.BuildWhereClause(params)

	assert.NotContains(s.T(), where, "external_customer_id")
}

func (s *MeterUsageQuerySuite) TestWhereClause_MultiCustomer() {
	params := &events.MeterUsageQueryParams{
		TenantID:            "t1",
		EnvironmentID:       "env1",
		ExternalCustomerIDs: []string{"cust1", "cust2", "cust3"},
		MeterID:             "mtr1",
	}

	where, args := s.qb.BuildWhereClause(params)

	assert.Contains(s.T(), where, "external_customer_id IN (?, ?, ?)")
	assert.Len(s.T(), args, 6) // tenant + env + 3 customers + meter
}

func (s *MeterUsageQuerySuite) TestWhereClause_SingleCustomerTakesPrecedence() {
	params := &events.MeterUsageQueryParams{
		TenantID:            "t1",
		EnvironmentID:       "env1",
		ExternalCustomerID:  "cust_single",
		ExternalCustomerIDs: []string{"cust1", "cust2"},
	}

	where, args := s.qb.BuildWhereClause(params)

	// Single customer should take precedence, ExternalCustomerIDs ignored
	assert.Contains(s.T(), where, "external_customer_id = ?")
	assert.NotContains(s.T(), where, "IN")
	assert.Len(s.T(), args, 3) // tenant + env + single customer
}

func (s *MeterUsageQuerySuite) TestWhereClause_NoTimeRange() {
	params := &events.MeterUsageQueryParams{
		TenantID:      "t1",
		EnvironmentID: "env1",
	}

	where, args := s.qb.BuildWhereClause(params)

	assert.NotContains(s.T(), where, "timestamp")
	assert.Len(s.T(), args, 2)
}

func (s *MeterUsageQuerySuite) TestWhereClause_CountUnique() {
	params := &events.MeterUsageQueryParams{
		TenantID:        "t1",
		EnvironmentID:   "env1",
		AggregationType: types.AggregationCountUnique,
	}

	where, _ := s.qb.BuildWhereClause(params)

	assert.Contains(s.T(), where, "unique_hash != ''")
}

// --- BuildFinalClause tests ---

func (s *MeterUsageQuerySuite) TestFinalClause_Enabled() {
	finalClause, settings := s.qb.BuildFinalClause(true)
	assert.Equal(s.T(), "FINAL", finalClause)
	assert.Contains(s.T(), settings, "do_not_merge_across_partitions_select_final")
}

func (s *MeterUsageQuerySuite) TestFinalClause_Disabled() {
	finalClause, settings := s.qb.BuildFinalClause(false)
	assert.Equal(s.T(), "", finalClause)
	assert.Equal(s.T(), "", settings)
}

// --- Window size tests (using shared helpers from aggregators.go) ---

func (s *MeterUsageQuerySuite) TestWindowSize_Day() {
	result := formatWindowSize(types.WindowSizeDay, types.DefaultTimezone)
	assert.Equal(s.T(), "toStartOfDay(timestamp, 'UTC')", result)
}

func (s *MeterUsageQuerySuite) TestWindowSize_Hour() {
	result := formatWindowSize(types.WindowSizeHour, types.DefaultTimezone)
	assert.Equal(s.T(), "toStartOfHour(timestamp, 'UTC')", result)
}

func (s *MeterUsageQuerySuite) TestWindowSize_Month() {
	result := formatWindowSize(types.WindowSizeMonth, types.DefaultTimezone)
	assert.Equal(s.T(), "toStartOfMonth(timestamp, 'UTC')", result)
}

func (s *MeterUsageQuerySuite) TestWindowSize_Empty() {
	result := formatWindowSize(types.WindowSize(""), types.DefaultTimezone)
	assert.Equal(s.T(), "", result)
}

// TestWindowSize_BucketableSizes covers the sub-hourly and multi-hour window
// sizes that per-bucket commitment meters may use now that a meter window of up
// to a day is allowed for time-of-day buckets (see ValidateWindowAlignment).
// These must produce a correct ClickHouse interval grouping.
func (s *MeterUsageQuerySuite) TestWindowSize_BucketableSizes() {
	cases := []struct {
		window types.WindowSize
		expect string
	}{
		{types.WindowSize15Min, "toStartOfInterval(timestamp, INTERVAL 15 MINUTE, 'UTC')"},
		{types.WindowSize30Min, "toStartOfInterval(timestamp, INTERVAL 30 MINUTE, 'UTC')"},
		{types.WindowSize3Hour, "toStartOfInterval(timestamp, INTERVAL 3 HOUR, 'UTC')"},
		{types.WindowSize6Hour, "toStartOfInterval(timestamp, INTERVAL 6 HOUR, 'UTC')"},
		{types.WindowSize12Hour, "toStartOfInterval(timestamp, INTERVAL 12 HOUR, 'UTC')"},
	}
	for _, c := range cases {
		assert.Equal(s.T(), c.expect, formatWindowSize(c.window, types.DefaultTimezone), "window %s", c.window)
	}
}

func (s *MeterUsageQuerySuite) TestWindowSize_WithBillingAnchor() {
	anchor := time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)
	result := formatWindowSizeWithBillingAnchor(types.WindowSizeMonth, &anchor, types.DefaultTimezone)
	assert.Contains(s.T(), result, "addDays")
	assert.Contains(s.T(), result, "toStartOfMonth")
}

func (s *MeterUsageQuerySuite) TestWindowSize_MonthNoBillingAnchor() {
	result := formatWindowSizeWithBillingAnchor(types.WindowSizeMonth, nil, types.DefaultTimezone)
	assert.Equal(s.T(), "toStartOfMonth(timestamp, 'UTC')", result)
}

func (s *MeterUsageQuerySuite) TestWindowSize_DayIgnoresBillingAnchor() {
	anchor := time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)
	result := formatWindowSizeWithBillingAnchor(types.WindowSizeDay, &anchor, types.DefaultTimezone)
	assert.Equal(s.T(), "toStartOfDay(timestamp, 'UTC')", result)
}

func TestFormatWindowSizeTimezone(t *testing.T) {
	cases := []struct {
		name     string
		window   types.WindowSize
		tz       string
		expected string
	}{
		{
			// Case 1: Empty timezone + WindowSizeDay → UTC, no tz argument
			name:     "empty tz with WindowSizeDay",
			window:   types.WindowSizeDay,
			tz:       "",
			expected: "toStartOfDay(timestamp, 'UTC')",
		},
		{
			// Case 2: Explicit "UTC" + WindowSizeDay → same as empty
			name:     "UTC tz with WindowSizeDay",
			window:   types.WindowSizeDay,
			tz:       types.DefaultTimezone,
			expected: "toStartOfDay(timestamp, 'UTC')",
		},
		{
			// Case 3: IST non-UTC tz + WindowSizeDay → include tz argument
			name:     "Asia/Kolkata tz with WindowSizeDay",
			window:   types.WindowSizeDay,
			tz:       "Asia/Kolkata",
			expected: "toStartOfDay(timestamp, 'Asia/Kolkata')",
		},
		{
			// Case 4: America/New_York tz + WindowSizeMonth → include tz argument
			name:     "America/New_York tz with WindowSizeMonth",
			window:   types.WindowSizeMonth,
			tz:       "America/New_York",
			expected: "toStartOfMonth(timestamp, 'America/New_York')",
		},
		{
			// Case 5: Invalid timezone + WindowSizeDay → falls back to UTC (no tz arg)
			name:     "invalid tz falls back to UTC with WindowSizeDay",
			window:   types.WindowSizeDay,
			tz:       "Not/ATimezone",
			expected: "toStartOfDay(timestamp, 'UTC')",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := formatWindowSize(c.window, c.tz)
			assert.Equal(t, c.expected, got)
		})
	}
}

// AVG over zero rows is NaN in ClickHouse, which panics when scanned into
// decimal.Decimal; every AVG path must carry the ifNotFinite guard.
func (s *MeterUsageQuerySuite) TestAggregation_AVG_GuardsEmptySetNaN() {
	query := GetMeterUsageAggregator(types.AggregationAvg).GetQuery(context.Background(), &events.MeterUsageQueryParams{
		TenantID:      "t1",
		EnvironmentID: "e1",
		MeterID:       "m1",
		StartTime:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		EndTime:       time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}, s.qb)
	assert.Contains(s.T(), query, "ifNotFinite(AVG(qty_total), 0)")

	columns := buildMeterUsageAggregationColumns([]types.AggregationType{types.AggregationAvg})
	assert.Equal(s.T(), "ifNotFinite(AVG(qty_total), 0) AS total_usage", columns[0])
}

func (s *MeterUsageQuerySuite) TestBucketedMultiMeterQuery() {
	tests := []struct {
		name        string
		aggType     types.AggregationType
		groupBy     []string
		wantAgg     string
		wantGroupBy string
	}{
		{
			name:        "sum without group-by",
			aggType:     types.AggregationSum,
			wantAgg:     "SUM(qty_total) as value",
			wantGroupBy: "GROUP BY meter_id, bucket_start\n",
		},
		{
			name:        "max grouped by a property",
			aggType:     types.AggregationMax,
			groupBy:     []string{"properties.region"},
			wantAgg:     "MAX(qty_total) as value",
			wantGroupBy: "GROUP BY meter_id, bucket_start, JSONExtractString(properties, 'region')",
		},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			query, args := s.qb.BuildBucketedMultiMeterQuery(&events.MeterUsageQueryParams{
				TenantID:        "t1",
				EnvironmentID:   "e1",
				MeterIDs:        []string{"m1", "m2"},
				AggregationType: tc.aggType,
				WindowSize:      types.WindowSizeHour,
				GroupBy:         tc.groupBy,
				StartTime:       time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				EndTime:         time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
				UseFinal:        true,
			})

			s.Contains(query, "meter_id IN (?, ?)")
			s.Contains(query, tc.wantAgg)
			s.Contains(query, "count() as event_count")
			s.Contains(query, tc.wantGroupBy)
			s.Contains(query, "FROM meter_usage FINAL")
			s.NotContains(query, "WITH", "rows come from one scan; totals are summed by the caller")
			s.Contains(args, "m1")
			s.Contains(args, "m2")
		})
	}
}

// Billed COUNT value must stay distinct.
func (s *MeterUsageQuerySuite) TestEventCount_FinalUsesCount() {
	params := func(useFinal bool, aggType types.AggregationType) *events.MeterUsageQueryParams {
		return &events.MeterUsageQueryParams{
			TenantID:        "t1",
			EnvironmentID:   "e1",
			MeterID:         "m1",
			AggregationType: aggType,
			WindowSize:      types.WindowSizeHour,
			StartTime:       time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			EndTime:         time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			UseFinal:        useFinal,
		}
	}

	tests := []struct {
		name      string
		useFinal  bool
		wantCount string
	}{
		{name: "final", useFinal: true, wantCount: "count()"},
		{name: "no final", useFinal: false, wantCount: "count()"},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.Equal("COUNT(DISTINCT id)", getMeterUsageAggExpr(GetMeterUsageAggregator(types.AggregationCount)))

			sumQuery := GetMeterUsageAggregator(types.AggregationSum).GetQuery(context.Background(), params(tc.useFinal, types.AggregationSum), s.qb)
			s.Contains(sumQuery, tc.wantCount+" AS event_count")

			countQuery := GetMeterUsageAggregator(types.AggregationCount).GetQuery(context.Background(), params(tc.useFinal, types.AggregationCount), s.qb)
			s.Contains(countQuery, "COUNT(DISTINCT id) AS value")
			s.Contains(countQuery, tc.wantCount+" AS event_count")

			columns := buildMeterUsageAggregationColumns([]types.AggregationType{types.AggregationCount})
			s.Equal("COUNT(DISTINCT id) AS total_usage", columns[0])
			s.Equal(tc.wantCount+" AS event_count", columns[len(columns)-1])

			bucketed, _ := s.qb.BuildBucketedQuery(params(tc.useFinal, types.AggregationMax))
			s.Contains(bucketed, tc.wantCount+" as bucket_event_count")

			grouped := params(tc.useFinal, types.AggregationMax)
			grouped.GroupBy = []string{"source"}
			groupedQuery, _ := s.qb.BuildBucketedQuery(grouped)
			s.Contains(groupedQuery, tc.wantCount+" as group_event_count")

			aggregate, _, dims := s.qb.BuildBucketedAggregateQuery(grouped)
			s.Contains(aggregate, tc.wantCount+" as bucket_event_count")

			points, _ := s.qb.BuildBucketedPointsQuery(grouped, dims, "api", nil)
			s.Contains(points, tc.wantCount+" as bucket_event_count")

			s.NotContains(sumQuery+bucketed+groupedQuery+aggregate+points, "COUNT(DISTINCT id)")
		})
	}
}

// Every SUM-shaped aggregation reads the pre-multiplied qty_total, so a
// SUM_WITH_MULTIPLIER or WEIGHTED_SUM meter must not fall through to the zero
// default: the analytics path (windowed, grouped or filtered) would then report
// 0 usage for it while the scalar billing path reports the right total.
func (s *MeterUsageQuerySuite) TestAggregationColumns_PrimaryExpressionPerType() {
	tests := []struct {
		aggType types.AggregationType
		want    string
	}{
		{types.AggregationSum, "SUM(qty_total) AS total_usage"},
		{types.AggregationSumWithMultiplier, "SUM(qty_total) AS total_usage"},
		{types.AggregationWeightedSum, "SUM(qty_total) AS total_usage"},
		{types.AggregationCount, "COUNT(DISTINCT id) AS total_usage"},
		{types.AggregationCountUnique, "COUNT(DISTINCT unique_hash) AS total_usage"},
		{types.AggregationMax, "MAX(qty_total) AS total_usage"},
		{types.AggregationAvg, "ifNotFinite(AVG(qty_total), 0) AS total_usage"},
		{types.AggregationLatest, "argMax(qty_total, timestamp) AS total_usage"},
	}
	for _, tc := range tests {
		s.Run(string(tc.aggType), func() {
			columns := buildMeterUsageAggregationColumns([]types.AggregationType{tc.aggType})
			s.Equal(tc.want, columns[0])
		})
	}
	points, _ := s.qb.BuildDetailedPointsQuery(&events.MeterUsageDetailedAnalyticsParams{
		TenantID:         "t1",
		EnvironmentID:    "e1",
		StartTime:        time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		EndTime:          time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		WindowSize:       types.WindowSizeHour,
		AggregationTypes: []types.AggregationType{types.AggregationSumWithMultiplier},
	}, nil)
	s.Contains(points, "SUM(qty_total) AS total_usage")
	s.NotContains(points, "toDecimal128(0, 9) AS total_usage")
}
