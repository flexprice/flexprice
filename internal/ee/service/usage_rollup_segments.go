package service

import (
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// periodSegments holds, per billing period start, each meter's segment starts: the period start and every usage
// line item start or end inside the period. Between two starts a meter has one set of line items, so one price.
type periodSegments map[time.Time]map[string][]time.Time

// newPeriodSegments builds the segments of a customer's subscriptions from their usage line items.
func newPeriodSegments(subs []*subscription.Subscription, lineItemsBySub map[string][]*subscription.SubscriptionLineItem) periodSegments {
	segments := make(periodSegments)
	for _, sub := range subs {
		periodStart := sub.CurrentPeriodStart.UTC()
		byMeter := segments[periodStart]
		if byMeter == nil {
			byMeter = make(map[string][]time.Time)
			segments[periodStart] = byMeter
		}
		addMeterBoundaries(byMeter, lineItemsBySub[sub.ID], periodStart, sub.CurrentPeriodEnd.UTC())
	}
	for _, byMeter := range segments {
		for meterID, starts := range byMeter {
			sort.Slice(starts, func(i, j int) bool { return starts[i].Before(starts[j]) })
			byMeter[meterID] = lo.Uniq(starts)
		}
	}
	return segments
}

func addMeterBoundaries(byMeter map[string][]time.Time, lineItems []*subscription.SubscriptionLineItem, periodStart, periodEnd time.Time) {
	for _, li := range lineItems {
		if li.PriceType != types.PRICE_TYPE_USAGE || li.MeterID == "" {
			continue
		}
		if byMeter[li.MeterID] == nil {
			byMeter[li.MeterID] = []time.Time{periodStart}
		}
		for _, t := range []time.Time{li.StartDate, li.EndDate} {
			if t.After(periodStart) && t.Before(periodEnd) {
				byMeter[li.MeterID] = append(byMeter[li.MeterID], t.UTC())
			}
		}
	}
}

// boundaries is every meter's segment starts in one sorted list, for splitting a read shared by all meters.
func (s periodSegments) boundaries(periodStart time.Time) []time.Time {
	var all []time.Time
	for _, starts := range s[periodStart] {
		all = append(all, starts...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Before(all[j]) })
	return lo.Uniq(all)
}

// segmentStart is the start of the meter's segment that holds t. A meter with no line items is one segment.
func (s periodSegments) segmentStart(periodStart time.Time, meterID string, t time.Time) time.Time {
	return latestStart(s[periodStart][meterID], periodStart, t)
}

// latestStart is the last of starts at or before t, or periodStart when none is.
func latestStart(starts []time.Time, periodStart, t time.Time) time.Time {
	start := periodStart.UTC()
	for _, b := range starts {
		if !b.After(t) {
			start = b
		}
	}
	return start
}

// splitWindow cuts w at every boundary strictly inside it.
func splitWindow(w usageWindow, boundaries []time.Time) []usageWindow {
	pieces := make([]usageWindow, 0, 1)
	start := w.start
	for _, b := range boundaries {
		if b.After(start) && b.Before(w.end) {
			pieces = append(pieces, usageWindow{start: start, end: b})
			start = b
		}
	}
	return append(pieces, usageWindow{start: start, end: w.end})
}

// segmentQuantities is each meter's usage by segment start.
type segmentQuantities map[string]map[time.Time]decimal.Decimal

// add folds quantity into a segment: MAX keeps the higher value, SUM and COUNT add.
func (q segmentQuantities) add(aggregation types.AggregationType, meterID string, segmentStart time.Time, quantity decimal.Decimal) {
	segments := q[meterID]
	if segments == nil {
		segments = make(map[time.Time]decimal.Decimal)
		q[meterID] = segments
	}
	segmentStart = segmentStart.UTC()
	stored, hasStored := segments[segmentStart]
	segments[segmentStart] = mergeQuantity(aggregation, stored, hasStored, quantity)
}

// over is the meter's usage in the segments starting in [start, end), and whether there was any.
func (q segmentQuantities) over(aggregation types.AggregationType, meterID string, start, end time.Time) (decimal.Decimal, bool) {
	var total decimal.Decimal
	found := false
	for segmentStart, quantity := range q[meterID] {
		if segmentStart.Before(start) || !segmentStart.Before(end) {
			continue
		}
		total = mergeQuantity(aggregation, total, found, quantity)
		found = true
	}
	return total, found
}

func mergeQuantity(aggregation types.AggregationType, stored decimal.Decimal, hasStored bool, quantity decimal.Decimal) decimal.Decimal {
	if aggregation == types.AggregationMax {
		if hasStored && stored.GreaterThan(quantity) {
			return stored
		}
		return quantity
	}
	return stored.Add(quantity)
}
