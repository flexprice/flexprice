package service

import (
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// arrDaySpan is a half-open [start, end) local-day interval; nil end means open-ended.
type arrDaySpan struct {
	start time.Time
	end   *time.Time
}

// subscriptionWindow returns the effective [start, end) local-day span for ARR.
// It stays open-ended until actually cancelled, avoiding flicker if a scheduled cancellation is reverted
// before it fires. A failed renewal (incomplete) keeps counting; one that never activated has no window.
func subscriptionWindow(sub *subscription.Subscription, loc *time.Location) (arrDaySpan, bool) {
	if sub == nil || sub.StartDate.IsZero() {
		return arrDaySpan{}, false
	}
	if sub.Status != "" && sub.Status != types.StatusPublished {
		return arrDaySpan{}, false
	}
	if sub.SubscriptionStatus == types.SubscriptionStatusDraft || sub.SubscriptionStatus == types.SubscriptionStatusTrialing {
		return arrDaySpan{}, false
	}

	mayNeverHaveStarted := sub.SubscriptionStatus == types.SubscriptionStatusIncomplete || sub.SubscriptionStatus == types.SubscriptionStatusCancelled
	if mayNeverHaveStarted && sub.ActivatedAt == nil {
		return arrDaySpan{}, false
	}

	start := sub.StartDate
	if sub.TrialEnd != nil && sub.TrialEnd.After(start) {
		start = *sub.TrialEnd
	}
	startDay := utils.LocalDay(start, loc)

	var endTS *time.Time
	if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
		// CancelledAt is the request time; CancelAt is the effective date, e.g. earlier for a backdated cancel.
		dates := lo.Filter([]*time.Time{sub.EndDate, sub.CancelledAt}, func(t *time.Time, _ int) bool { return t != nil && !t.IsZero() })
		switch {
		case sub.CancelAt != nil && !sub.CancelAt.IsZero():
			endTS = sub.CancelAt
		case len(dates) > 0:
			endTS = lo.MinBy(dates, func(a, b *time.Time) bool { return a.Before(*b) })
		case !sub.UpdatedAt.IsZero():
			endTS = &sub.UpdatedAt
		default:
			return arrDaySpan{}, false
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
		var endTS *time.Time
		if p.PauseStatus == types.PauseStatusCompleted {
			endTS = p.ResumedAt
			if endTS == nil {
				endTS = p.PauseEnd
			}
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
