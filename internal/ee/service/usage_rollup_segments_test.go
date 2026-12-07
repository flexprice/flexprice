package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestNewPeriodSegments(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return start.AddDate(0, 0, d) }
	subs := []*subscription.Subscription{
		{ID: "sub_1", CurrentPeriodStart: start, CurrentPeriodEnd: day(30)},
		{ID: "sub_2", CurrentPeriodStart: day(14), CurrentPeriodEnd: day(44)},
	}
	usage := func(meterID string, from, to time.Time) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{MeterID: meterID, PriceType: types.PRICE_TYPE_USAGE, StartDate: from, EndDate: to}
	}
	segments := newPeriodSegments(subs, map[string][]*subscription.SubscriptionLineItem{
		"sub_1": {
			usage("m_a", start.AddDate(0, -1, 0), day(10)), // started before the period
			usage("m_a", day(10), day(20)),
			usage("m_a", day(20), time.Time{}),
			usage("m_b", start, time.Time{}),
			usage("m_c", day(5), day(40)), // ends after the period
			{MeterID: "m_a", PriceType: types.PRICE_TYPE_FIXED, StartDate: day(3)},
		},
		"sub_2": {usage("m_a", day(14), time.Time{})},
	})
	require.Equal(t, []time.Time{start, day(10), day(20)}, segments[start]["m_a"], "starts inside the period, sorted and unique")
	require.Equal(t, []time.Time{start}, segments[start]["m_b"])
	require.Equal(t, []time.Time{start, day(5)}, segments[start]["m_c"])
	require.Equal(t, []time.Time{day(14)}, segments[day(14)]["m_a"], "each period has its own segments")
	require.Equal(t, []time.Time{start, day(5), day(10), day(20)}, segments.boundaries(start))

	require.Equal(t, start, segments.segmentStart(start, "m_a", day(9)))
	require.Equal(t, day(10), segments.segmentStart(start, "m_a", day(10)), "a boundary starts its own segment")
	require.Equal(t, day(20), segments.segmentStart(start, "m_a", day(25)))
	require.Equal(t, start, segments.segmentStart(start, "m_none", day(25)), "a meter with no line items is one segment")
}

func TestSplitWindow(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 11, 1, h, 0, 0, 0, time.UTC) }
	w := usageWindow{start: at(2), end: at(8)}
	require.Equal(t, []usageWindow{w}, splitWindow(w, nil))
	require.Equal(t, []usageWindow{w}, splitWindow(w, []time.Time{at(0), at(2), at(8), at(9)}), "boundaries on or outside the edges do not cut")
	require.Equal(t, []usageWindow{{at(2), at(3)}, {at(3), at(5)}, {at(5), at(8)}}, splitWindow(w, []time.Time{at(1), at(3), at(5)}))
}

func TestSegmentQuantities(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 11, 1, h, 0, 0, 0, time.UTC) }
	d := decimal.NewFromInt
	q := make(segmentQuantities)
	q.add(types.AggregationSum, "m_sum", at(0), d(4))
	q.add(types.AggregationSum, "m_sum", at(0).In(time.FixedZone("IST", 19800)), d(2))
	q.add(types.AggregationSum, "m_sum", at(6), d(9))
	q.add(types.AggregationMax, "m_max", at(0), d(-3))
	q.add(types.AggregationMax, "m_max", at(0), d(-7))
	q.add(types.AggregationMax, "m_max", at(6), d(5))

	total, ok := q.over(types.AggregationSum, "m_sum", at(0), at(24))
	require.True(t, ok)
	require.Equal(t, "15", total.String(), "segments of any zone fold into one key")
	total, _ = q.over(types.AggregationSum, "m_sum", at(0), at(6))
	require.Equal(t, "6", total.String(), "segments starting at the end are left out")
	total, _ = q.over(types.AggregationMax, "m_max", at(0), at(6))
	require.Equal(t, "-3", total.String(), "MAX keeps the higher value, even when negative")
	total, _ = q.over(types.AggregationMax, "m_max", at(0), at(24))
	require.Equal(t, "5", total.String())
	_, ok = q.over(types.AggregationSum, "m_sum", at(7), at(24))
	require.False(t, ok, "no segment starts in the range")
}
