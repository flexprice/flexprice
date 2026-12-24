package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func arrDate(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func arrDatePtr(y int, m time.Month, d int) *time.Time {
	t := arrDate(y, m, d)
	return &t
}

func TestSubscriptionWindow(t *testing.T) {
	ist := types.LoadTimezone("Asia/Kolkata")
	ny := types.LoadTimezone("America/New_York")

	tests := []struct {
		name      string
		sub       *subscription.Subscription
		loc       *time.Location
		wantOK    bool
		wantStart time.Time
		wantEnd   *time.Time
	}{
		{
			name: "active open-ended subscription",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusActive,
				StartDate:          time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 15),
		},
		{
			name: "draft produces no window",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusDraft,
				StartDate:          time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			},
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name: "timezone shifts UTC instant to next local day (Asia/Kolkata)",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusActive,
				StartDate:          time.Date(2026, 1, 31, 18, 30, 0, 0, time.UTC), // Feb 1 00:00 IST
			},
			loc:       ist,
			wantOK:    true,
			wantStart: arrDate(2026, 2, 1),
		},
		{
			name: "timezone shifts UTC instant to previous local day (America/New_York)",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusActive,
				StartDate:          time.Date(2026, 2, 1, 3, 0, 0, 0, time.UTC), // Jan 31 22:00 EST
			},
			loc:       ny,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 31),
		},
		{
			name: "trial shifts start to trial end",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusActive,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				TrialEnd:           lo.ToPtr(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 15),
		},
		{
			name: "cancelled during trial produces no window",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				TrialEnd:           lo.ToPtr(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)),
				CancelledAt:        lo.ToPtr(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)),
			},
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name: "cancelled subscription closes at CancelledAt",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				CancelledAt:        lo.ToPtr(time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)),
				EndDate:            lo.ToPtr(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 1),
			wantEnd:   arrDatePtr(2026, 3, 15),
		},
		{
			name: "backdated immediate cancel closes at the effective date, not when it was requested",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				CancelledAt:        lo.ToPtr(time.Date(2026, 3, 20, 9, 0, 0, 0, time.UTC)),
				CancelAt:           lo.ToPtr(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
				EndDate:            lo.ToPtr(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 1),
			wantEnd:   arrDatePtr(2026, 3, 1),
		},
		{
			name: "period-end cancel closes at CancelAt, not when it was scheduled",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				CancelAtPeriodEnd:  true,
				CancelledAt:        lo.ToPtr(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)),
				CancelAt:           lo.ToPtr(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 1),
			wantEnd:   arrDatePtr(2026, 2, 1),
		},
		{
			name: "active subscription with scheduled future cancellation stays open-ended",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusActive,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				CancelAtPeriodEnd:  true,
				CancelAt:           lo.ToPtr(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				CurrentPeriodEnd:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
				EndDate:            lo.ToPtr(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)),
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 1),
			wantEnd:   nil,
		},
		{
			name: "failed renewal stays open-ended",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusIncomplete,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
				BaseModel: types.BaseModel{
					UpdatedAt: time.Date(2026, 2, 10, 9, 0, 0, 0, time.UTC),
				},
			},
			loc:       time.UTC,
			wantOK:    true,
			wantStart: arrDate(2026, 1, 1),
			wantEnd:   nil,
		},
		{
			name: "incomplete that never activated has no window",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusIncomplete,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				TrialEnd:           lo.ToPtr(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)),
				BaseModel: types.BaseModel{
					UpdatedAt: time.Date(2026, 2, 10, 9, 0, 0, 0, time.UTC),
				},
			},
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name: "cancelled without ever activating has no window",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				CancelledAt:        lo.ToPtr(time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)),
			},
			loc:    time.UTC,
			wantOK: false,
		},
		{
			name: "same-day start and cancel drops zero-length window",
			sub: &subscription.Subscription{
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				StartDate:          time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC),
				ActivatedAt:        lo.ToPtr(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)),
				CancelledAt:        lo.ToPtr(time.Date(2026, 1, 1, 20, 0, 0, 0, time.UTC)),
			},
			loc:    time.UTC,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := subscriptionWindow(tc.sub, tc.loc)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				return
			}
			require.Equal(t, tc.wantStart, got.start)
			require.Equal(t, tc.wantEnd, got.end)
		})
	}
}

func TestSubtractAndCutSpans(t *testing.T) {
	subWin := arrDaySpan{start: arrDate(2026, 1, 1), end: nil}

	tests := []struct {
		name    string
		subWin  arrDaySpan
		pauses  []*subscription.SubscriptionPause
		cutDays []time.Time
		want    []arrDaySpan
	}{
		{
			name:   "open span with no pauses or cuts",
			subWin: subWin,
			want:   []arrDaySpan{{start: arrDate(2026, 1, 1), end: nil}},
		},
		{
			name:   "completed pause splits open span into before and after",
			subWin: subWin,
			pauses: []*subscription.SubscriptionPause{
				{
					PauseStatus: types.PauseStatusCompleted,
					PauseStart:  arrDate(2026, 2, 1),
					ResumedAt:   arrDatePtr(2026, 3, 1),
				},
			},
			want: []arrDaySpan{
				{start: arrDate(2026, 1, 1), end: arrDatePtr(2026, 2, 1)},
				{start: arrDate(2026, 3, 1), end: nil},
			},
		},
		{
			name:   "active pause with scheduled PauseEnd stays open until resumed",
			subWin: subWin,
			pauses: []*subscription.SubscriptionPause{
				{
					PauseStatus: types.PauseStatusActive,
					PauseStart:  arrDate(2026, 2, 15),
					PauseEnd:    arrDatePtr(2026, 3, 1),
				},
			},
			want: []arrDaySpan{
				{start: arrDate(2026, 1, 1), end: arrDatePtr(2026, 2, 15)},
			},
		},
		{
			name:   "scheduled and cancelled pauses ignored",
			subWin: subWin,
			pauses: []*subscription.SubscriptionPause{
				{
					PauseStatus: types.PauseStatusScheduled,
					PauseStart:  arrDate(2026, 2, 1),
					PauseEnd:    arrDatePtr(2026, 3, 1),
				},
				{
					PauseStatus: types.PauseStatusCancelled,
					PauseStart:  arrDate(2026, 4, 1),
					PauseEnd:    arrDatePtr(2026, 5, 1),
				},
			},
			want: []arrDaySpan{{start: arrDate(2026, 1, 1), end: nil}},
		},
		{
			name:   "same-day pause and resume ignored",
			subWin: subWin,
			pauses: []*subscription.SubscriptionPause{
				{
					PauseStatus: types.PauseStatusCompleted,
					PauseStart:  time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC),
					ResumedAt:   lo.ToPtr(time.Date(2026, 2, 1, 18, 0, 0, 0, time.UTC)),
				},
			},
			want: []arrDaySpan{{start: arrDate(2026, 1, 1), end: nil}},
		},
		{
			name:   "cut days split segment and deduplicate",
			subWin: arrDaySpan{start: arrDate(2026, 1, 1), end: arrDatePtr(2026, 6, 1)},
			cutDays: []time.Time{
				arrDate(2025, 12, 1), // before span: ignored
				arrDate(2026, 4, 1),
				arrDate(2026, 2, 1),
				arrDate(2026, 2, 1), // duplicate
				arrDate(2026, 6, 1), // at end: ignored
				arrDate(2026, 8, 1), // after span: ignored
			},
			want: []arrDaySpan{
				{start: arrDate(2026, 1, 1), end: arrDatePtr(2026, 2, 1)},
				{start: arrDate(2026, 2, 1), end: arrDatePtr(2026, 4, 1)},
				{start: arrDate(2026, 4, 1), end: arrDatePtr(2026, 6, 1)},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			active := subtractSpans(tc.subWin, pauseSpans(tc.pauses, time.UTC))
			got := cutSpans(active, tc.cutDays)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMergeAdjacentARRFacts(t *testing.T) {
	makeFact := func(productID string, start time.Time, end *time.Time, gross, discount int64) *arrfact.ARRFact {
		return arrfact.NewBuilder(nil).
			WithProductID(productID).
			WithSegmentStart(start).
			WithSegmentEnd(end).
			WithCurrency("usd").
			WithGrossAmount(decimal.NewFromInt(gross)).
			WithDiscount(decimal.NewFromInt(discount)).
			Build()
	}

	t.Run("merges adjacent same-rate segments per product and keeps different rates split", func(t *testing.T) {
		facts := []*arrfact.ARRFact{
			makeFact("prod_a", arrDate(2026, 3, 1), nil, 12000, 0),
			makeFact("prod_a", arrDate(2026, 1, 1), arrDatePtr(2026, 2, 1), 12000, 2400),
			makeFact("prod_a", arrDate(2026, 2, 1), arrDatePtr(2026, 3, 1), 12000, 0),
		}
		got := mergeAdjacentARRFacts(facts)
		require.Len(t, got, 2)
		require.Equal(t, arrDate(2026, 1, 1), got[0].SegmentStart())
		require.Equal(t, arrDatePtr(2026, 2, 1), got[0].SegmentEnd())
		require.Equal(t, arrDate(2026, 2, 1), got[1].SegmentStart())
		require.Nil(t, got[1].SegmentEnd())
	})

	t.Run("does not merge across pause gap or different products", func(t *testing.T) {
		facts := []*arrfact.ARRFact{
			makeFact("prod_a", arrDate(2026, 1, 1), arrDatePtr(2026, 2, 1), 12000, 0),
			makeFact("prod_a", arrDate(2026, 3, 1), arrDatePtr(2026, 4, 1), 12000, 0),
			makeFact("prod_b", arrDate(2026, 4, 1), nil, 12000, 0),
		}
		got := mergeAdjacentARRFacts(facts)
		require.Len(t, got, 3)
	})
}
