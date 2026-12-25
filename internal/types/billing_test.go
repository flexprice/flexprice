package types

import (
	"testing"
	"time"

	"github.com/samber/lo"
)

func TestCalculateCalendarBillingAnchor(t *testing.T) {
	tests := []struct {
		name          string
		startDate     time.Time
		billingPeriod BillingPeriod
		want          time.Time
	}{
		{
			name:          "Start of next day (DAILY)",
			startDate:     time.Date(2024, 3, 10, 15, 30, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_DAILY,
			want:          time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "Start of next week (WEEKLY) from Wednesday",
			startDate:     time.Date(2024, 3, 6, 12, 0, 0, 0, time.UTC), // Wednesday
			billingPeriod: BILLING_PERIOD_WEEKLY,
			want:          time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC), // Next Monday
		},
		{
			name:          "Start of next week (WEEKLY) from Sunday",
			startDate:     time.Date(2024, 3, 10, 8, 0, 0, 0, time.UTC), // Sunday
			billingPeriod: BILLING_PERIOD_WEEKLY,
			want:          time.Date(2024, 3, 11, 0, 0, 0, 0, time.UTC), // Next Monday
		},
		{
			name:          "Start of next month (MONTHLY)",
			startDate:     time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_MONTHLY,
			want:          time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "Start of next quarter (QUARTER) Q1",
			startDate:     time.Date(2024, 2, 15, 0, 0, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_QUARTER,
			want:          time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "Start of next half-year (HALF_YEAR) H1",
			startDate:     time.Date(2024, 3, 20, 0, 0, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_HALF_YEAR,
			want:          time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "Start of next half-year (HALF_YEAR) H2",
			startDate:     time.Date(2024, 10, 5, 0, 0, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_HALF_YEAR,
			want:          time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:          "Start of next year (ANNUAL)",
			startDate:     time.Date(2024, 5, 10, 0, 0, 0, 0, time.UTC),
			billingPeriod: BILLING_PERIOD_ANNUAL,
			want:          time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateCalendarBillingAnchor(tt.startDate, tt.billingPeriod, "")
			if !got.Equal(tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNextBillingDateWithSubscriptionEndDate(t *testing.T) {
	tests := []struct {
		name                string
		currentPeriodStart  time.Time
		billingAnchor       time.Time
		unit                int
		billingPeriod       BillingPeriod
		subscriptionEndDate *time.Time
		want                time.Time
		description         string
	}{
		{
			name:                "monthly billing with end date after next period",
			currentPeriodStart:  time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			billingAnchor:       time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			unit:                1,
			billingPeriod:       BILLING_PERIOD_MONTHLY,
			subscriptionEndDate: lo.ToPtr(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)),
			want:                time.Date(2024, 2, 15, 12, 0, 0, 0, time.UTC),
			description:         "Should calculate next billing date normally when end date is after",
		},
		{
			name:                "monthly billing with end date before next period",
			currentPeriodStart:  time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			billingAnchor:       time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			unit:                1,
			billingPeriod:       BILLING_PERIOD_MONTHLY,
			subscriptionEndDate: lo.ToPtr(time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)),
			want:                time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
			description:         "Should cliff to end date when next period would exceed it",
		},
		{
			name:                "weekly billing with end date",
			currentPeriodStart:  time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC), // Monday
			billingAnchor:       time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			unit:                1,
			billingPeriod:       BILLING_PERIOD_WEEKLY,
			subscriptionEndDate: lo.ToPtr(time.Date(2024, 1, 18, 10, 0, 0, 0, time.UTC)), // Thursday
			want:                time.Date(2024, 1, 18, 10, 0, 0, 0, time.UTC),
			description:         "Should cliff to end date for weekly billing",
		},
		{
			name:                "daily billing with end date",
			currentPeriodStart:  time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			billingAnchor:       time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
			unit:                3,
			billingPeriod:       BILLING_PERIOD_DAILY,
			subscriptionEndDate: lo.ToPtr(time.Date(2024, 1, 17, 6, 0, 0, 0, time.UTC)),
			want:                time.Date(2024, 1, 17, 6, 0, 0, 0, time.UTC),
			description:         "Should cliff to end date for daily billing when end date is before next period",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextBillingDate(&NextBillingDateParams{
				CurrentPeriodStart:  tt.currentPeriodStart,
				BillingAnchor:       tt.billingAnchor,
				Unit:                tt.unit,
				Period:              tt.billingPeriod,
				SubscriptionEndDate: tt.subscriptionEndDate,
			})
			if err != nil {
				t.Errorf("NextBillingDate() error = %v", err)
				return
			}
			if !got.Equal(tt.want) {
				t.Errorf("NextBillingDate() = %v, want %v\nDescription: %s", got, tt.want, tt.description)
			}
		})
	}
}

func TestNextBillingDate_Monthly_FirstAnchorStripeLike(t *testing.T) {
	tests := []struct {
		name               string
		currentPeriodStart time.Time
		billingAnchor      time.Time
		unit               int
		want               time.Time
	}{
		{
			name:               "start before anchor day same month snaps to anchor",
			currentPeriodStart: time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC),
			billingAnchor:      time.Date(2024, 1, 14, 12, 0, 0, 0, time.UTC),
			unit:               1,
			want:               time.Date(2024, 4, 14, 12, 0, 0, 0, time.UTC),
		},
		{
			name:               "start earlier on anchor day ends at that day's anchor time",
			currentPeriodStart: time.Date(2024, 4, 14, 0, 0, 0, 0, time.UTC),
			billingAnchor:      time.Date(2024, 1, 14, 12, 0, 0, 0, time.UTC),
			unit:               1,
			want:               time.Date(2024, 4, 14, 12, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextBillingDate(&NextBillingDateParams{
				CurrentPeriodStart: tt.currentPeriodStart,
				BillingAnchor:      tt.billingAnchor,
				Unit:               tt.unit,
				Period:             BILLING_PERIOD_MONTHLY,
			})
			if err != nil {
				t.Fatalf("NextBillingDate() error = %v", err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("NextBillingDate() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("chain Apr1 anchor14 unit2 then next from Apr14", func(t *testing.T) {
		anchor := time.Date(2024, 1, 14, 0, 0, 0, 0, time.UTC)
		first, err := NextBillingDate(&NextBillingDateParams{
			CurrentPeriodStart: time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC),
			BillingAnchor:      anchor,
			Unit:               2,
			Period:             BILLING_PERIOD_MONTHLY,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !first.Equal(time.Date(2024, 5, 14, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("first = %v", first)
		}
		second, err := NextBillingDate(&NextBillingDateParams{
			CurrentPeriodStart: first,
			BillingAnchor:      anchor,
			Unit:               2,
			Period:             BILLING_PERIOD_MONTHLY,
		})
		if err != nil {
			t.Fatal(err)
		}
		want := time.Date(2024, 7, 14, 0, 0, 0, 0, time.UTC)
		if !second.Equal(want) {
			t.Errorf("second = %v, want %v", second, want)
		}
	})
}

// TestCalculateBillingPeriods_Monthly_FirstPeriodCliffedToSubscriptionEnd ensures period generation
// uses NextBillingDate with the subscription end so the first (possibly short) period does not extend past end.
func TestCalculateBillingPeriods_Monthly_FirstPeriodCliffedToSubscriptionEnd(t *testing.T) {
	start := time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)
	anchor := time.Date(2024, 1, 14, 12, 0, 0, 0, time.UTC)
	subscriptionEnd := lo.ToPtr(time.Date(2024, 4, 12, 0, 0, 0, 0, time.UTC))

	periods, err := CalculateBillingPeriods(&CalculateBillingPeriodsParams{InitialPeriodStart: start, EndDate: subscriptionEnd, Anchor: anchor, PeriodCount: 1, BillingPeriod: BILLING_PERIOD_MONTHLY})
	if err != nil {
		t.Fatalf("CalculateBillingPeriods: %v", err)
	}
	if len(periods) != 1 {
		t.Fatalf("len(periods) = %d, want 1", len(periods))
	}
	wantEnd := time.Date(2024, 4, 12, 0, 0, 0, 0, time.UTC)
	if !periods[0].Start.Equal(start) || !periods[0].End.Equal(wantEnd) {
		t.Errorf("first period = [%v, %v], want [%v, %v]", periods[0].Start, periods[0].End, start, wantEnd)
	}
}

func TestLineItemGroupingDefaultPreservesExistingBehavior(t *testing.T) {
	if got := LineItemGrouping("").Default(); got != LineItemGroupingPerChargePeriod {
		t.Errorf("Default() = %q, want %q (unset must keep per-charge-period fan-out)", got, LineItemGroupingPerChargePeriod)
	}
	if got := LineItemGroupingPerBillingPeriod.Default(); got != LineItemGroupingPerBillingPeriod {
		t.Errorf("Default() = %q, want it to preserve an explicit value", got)
	}
}
