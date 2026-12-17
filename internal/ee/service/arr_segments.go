package service

import (
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// arrDaySpan is a half-open [start, end) local-day interval; nil end means open-ended.
type arrDaySpan struct {
	start time.Time
	end   *time.Time
}

// subscriptionWindow returns the effective [start, end) local-day span for ARR.
// Active/paused/trialing subscriptions stay open-ended until actually cancelled or incomplete,
// avoiding flicker if a scheduled cancellation is reverted before it fires.
func subscriptionWindow(sub *subscription.Subscription, loc *time.Location) (arrDaySpan, bool) {
	if sub == nil || sub.StartDate.IsZero() {
		return arrDaySpan{}, false
	}
	if sub.Status != "" && sub.Status != types.StatusPublished {
		return arrDaySpan{}, false
	}
	if sub.SubscriptionStatus == types.SubscriptionStatusDraft {
		return arrDaySpan{}, false
	}
	if sub.SubscriptionStatus == types.SubscriptionStatusTrialing && sub.TrialEnd == nil {
		return arrDaySpan{}, false
	}

	start := sub.StartDate
	if sub.TrialEnd != nil && sub.TrialEnd.After(start) {
		start = *sub.TrialEnd
	}
	startDay := utils.LocalDay(start, loc)

	var endTS *time.Time
	switch sub.SubscriptionStatus {
	case types.SubscriptionStatusCancelled:
		switch {
		case sub.CancelledAt != nil && !sub.CancelledAt.IsZero():
			endTS = sub.CancelledAt
		case sub.EndDate != nil && !sub.EndDate.IsZero():
			endTS = sub.EndDate
		case !sub.UpdatedAt.IsZero():
			endTS = &sub.UpdatedAt
		}
	case types.SubscriptionStatusIncomplete:
		if !sub.UpdatedAt.IsZero() {
			endTS = &sub.UpdatedAt
		}
	}

	var endDay *time.Time
	if endTS != nil {
		d := utils.LocalDay(*endTS, loc)
		if !d.After(startDay) {
			return arrDaySpan{}, false
		}
		endDay = &d
	}

	return arrDaySpan{start: startDay, end: endDay}, true
}

// pauseSpans converts ACTIVE and COMPLETED pauses into non-empty local-day exclusion spans.
func pauseSpans(pauses []*subscription.SubscriptionPause, loc *time.Location) []arrDaySpan {
	if len(pauses) == 0 {
		return nil
	}

	spans := make([]arrDaySpan, 0, len(pauses))
	for _, p := range pauses {
		if p == nil || p.PauseStart.IsZero() {
			continue
		}
		if p.PauseStatus != types.PauseStatusActive && p.PauseStatus != types.PauseStatusCompleted {
			continue
		}

		startDay := utils.LocalDay(p.PauseStart, loc)
		endTS := p.ResumedAt
		if endTS == nil {
			endTS = p.PauseEnd
		}

		var endDay *time.Time
		if endTS != nil && !endTS.IsZero() {
			d := utils.LocalDay(*endTS, loc)
			if !d.After(startDay) {
				continue
			}
			endDay = &d
		}

		spans = append(spans, arrDaySpan{start: startDay, end: endDay})
	}
	return spans
}

// buildLineSegments clamps a line to the subscription window, subtracts pauses, and splits on cutDays.
func buildLineSegments(
	subWindow arrDaySpan,
	pauses []arrDaySpan,
	lineStart time.Time,
	lineEnd *time.Time,
	cutDays []time.Time,
	loc *time.Location,
) []arrDaySpan {
	startDay := subWindow.start
	if !lineStart.IsZero() {
		startDay = utils.LocalDay(lineStart, loc)
	}

	var endDay *time.Time
	if lineEnd != nil && !lineEnd.IsZero() {
		d := utils.LocalDay(*lineEnd, loc)
		endDay = &d
	}

	clamped, ok := clampSpan(arrDaySpan{start: startDay, end: endDay}, subWindow)
	if !ok {
		return nil
	}

	active := subtractSpans(clamped, pauses)
	if len(active) == 0 {
		return nil
	}

	return cutSpans(active, cutDays)
}

func clampSpan(a, b arrDaySpan) (arrDaySpan, bool) {
	start := a.start
	if b.start.After(start) {
		start = b.start
	}

	end := a.end
	if b.end != nil && (end == nil || b.end.Before(*end)) {
		d := *b.end
		end = &d
	}

	if end != nil && !end.After(start) {
		return arrDaySpan{}, false
	}
	return arrDaySpan{start: start, end: end}, true
}

func subtractSpans(base arrDaySpan, exclusions []arrDaySpan) []arrDaySpan {
	active := []arrDaySpan{base}
	for _, ex := range exclusions {
		next := make([]arrDaySpan, 0, len(active))
		for _, cur := range active {
			if cur.end != nil && !cur.end.After(ex.start) {
				next = append(next, cur)
				continue
			}
			if ex.end != nil && !ex.end.After(cur.start) {
				next = append(next, cur)
				continue
			}
			if ex.start.After(cur.start) {
				cut := ex.start
				next = append(next, arrDaySpan{start: cur.start, end: &cut})
			}
			if ex.end != nil && (cur.end == nil || cur.end.After(*ex.end)) {
				next = append(next, arrDaySpan{start: *ex.end, end: cur.end})
			}
		}
		active = next
		if len(active) == 0 {
			return nil
		}
	}
	return active
}

func cutSpans(spans []arrDaySpan, cutDays []time.Time) []arrDaySpan {
	if len(cutDays) == 0 {
		return spans
	}

	sorted := make([]time.Time, len(cutDays))
	copy(sorted, cutDays)
	slices.SortFunc(sorted, func(a, b time.Time) int {
		return a.Compare(b)
	})
	sorted = slices.CompactFunc(sorted, func(a, b time.Time) bool {
		return a.Equal(b)
	})

	out := make([]arrDaySpan, 0, len(spans)+len(sorted))
	for _, sp := range spans {
		curStart := sp.start
		for _, cut := range sorted {
			if !cut.After(curStart) {
				continue
			}
			if sp.end != nil && !cut.Before(*sp.end) {
				break
			}
			end := cut
			out = append(out, arrDaySpan{start: curStart, end: &end})
			curStart = cut
		}
		out = append(out, arrDaySpan{start: curStart, end: sp.end})
	}
	return out
}

// mergeAdjacentARRFacts collapses consecutive same-product segments whose rates are identical.
// e.g. (prod_a, [Jan 1, Mar 1), $12k) + (prod_a, [Mar 1, nil), $12k) → (prod_a, [Jan 1, nil), $12k).
func mergeAdjacentARRFacts(facts []*arrfact.ARRFact) []*arrfact.ARRFact {
	if len(facts) < 2 {
		return facts
	}

	sorted := make([]*arrfact.ARRFact, len(facts))
	copy(sorted, facts)
	slices.SortFunc(sorted, func(a, b *arrfact.ARRFact) int {
		if a.ProductID() < b.ProductID() {
			return -1
		}
		if a.ProductID() > b.ProductID() {
			return 1
		}
		return a.SegmentStart().Compare(b.SegmentStart())
	})

	merged := make([]*arrfact.ARRFact, 0, len(sorted))
	for _, cur := range sorted {
		if len(merged) == 0 {
			merged = append(merged, cur)
			continue
		}
		prev := merged[len(merged)-1]
		if prev.ProductID() == cur.ProductID() && prev.SegmentEnd() != nil && prev.SegmentEnd().Equal(cur.SegmentStart()) {
			candidate := arrfact.NewBuilder(prev).WithSegmentEnd(cur.SegmentEnd()).Build()
			if candidate.SameRate(cur) {
				merged[len(merged)-1] = candidate
				continue
			}
		}
		merged = append(merged, cur)
	}
	return merged
}
