package types

import (
	"testing"
	"time"
)

func TestEntitlementGrantDurationOf(t *testing.T) {
	cases := []struct {
		name    string
		value   int
		unit    EntitlementGrantDurationUnit
		want    time.Duration
		wantErr bool
	}{
		{"5 hours", 5, EntitlementGrantDurationUnitHour, 5 * time.Hour, false},
		{"1 day", 1, EntitlementGrantDurationUnitDay, 24 * time.Hour, false},
		{"2 weeks", 2, EntitlementGrantDurationUnitWeek, 14 * 24 * time.Hour, false},
		{"zero value rejected", 0, EntitlementGrantDurationUnitHour, 0, true},
		{"unknown unit rejected", 3, "month", 0, true},
		{"subscription_period is not a fixed duration", 1, EntitlementGrantDurationUnitSubscriptionPeriod, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EntitlementGrantDurationOf(tc.value, tc.unit)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("want %v, got %v", tc.want, got)
			}
		})
	}
}

func TestEntitlementGrantFilter_WithCycleOverlap(t *testing.T) {
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	f := NewNoLimitEntitlementGrantFilter().WithCycleOverlap(start, end)

	// Billing path is status-free: a grant that lived + died inside a cycle
	// still contributes overage.
	if len(f.Statuses) != 0 {
		t.Fatalf("WithCycleOverlap should not filter on status, got %v", f.Statuses)
	}
	if f.ValidFromBefore == nil || !f.ValidFromBefore.Equal(end) {
		t.Fatalf("ValidFromBefore mismatch")
	}
	if f.ValidToAfter == nil || !f.ValidToAfter.Equal(start) {
		t.Fatalf("ValidToAfter mismatch")
	}
}
