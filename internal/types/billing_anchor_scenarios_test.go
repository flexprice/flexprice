package types

import (
	"testing"
	"time"
)

// TestNextBillingDate_AnchorEqualToStartVsAnchorAfterStart documents NextBillingDate when the
// billing anchor equals the current period start (“same”) versus when the anchor is strictly
// after the period start (“after”), for each billing period type.
//
// “Same” means currentPeriodStart and billingAnchor are identical instants (subscription start
// aligned with the chosen anchor).
//
// “After” means billingAnchor is strictly after currentPeriodStart (e.g. later calendar boundary
// or later day-of-month / clock in the monthly case).
func TestNextBillingDate_AnchorEqualToStartVsAnchorAfterStart(t *testing.T) {
	loc := time.UTC
	unit := 1

	tests := []struct {
		name    string
		period  BillingPeriod
		current time.Time
		anchor  time.Time
		want    time.Time
	}{
		{
			name:    "daily_anchor_clock_after_start_same_calendar_day_uses_anchor_clock_next_day",
			period:  BILLING_PERIOD_DAILY,
			current: time.Date(2024, 3, 10, 8, 0, 0, 0, loc),
			anchor:  time.Date(2024, 1, 1, 14, 30, 0, 0, loc),
			want:    time.Date(2024, 3, 11, 14, 30, 0, 0, loc),
		},

		{
			name:    "weekly_anchor_weekday_after_current_weekday_moves_to_first_occurrence",
			period:  BILLING_PERIOD_WEEKLY,
			current: time.Date(2024, 3, 4, 10, 0, 0, 0, loc), // Mon
			anchor:  time.Date(2024, 1, 3, 14, 0, 0, 0, loc), // Wed
			want:    time.Date(2024, 3, 6, 14, 0, 0, 0, loc),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextBillingDate(&NextBillingDateParams{
				CurrentPeriodStart: tt.current,
				BillingAnchor:      tt.anchor,
				Unit:               unit,
				Period:             tt.period,
				Timezone:           DefaultTimezone,
			})
			if err != nil {
				t.Fatalf("NextBillingDate() error = %v", err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("NextBillingDate() = %v, want %v", got, tt.want)
			}
		})
	}
}
