package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlaybooksConfig(t *testing.T) {
	cfg := PlaybooksConfig{Timezone: "Asia/Kolkata", SendTime: "09:15", ReviewPolicy: "per_step"}
	require.NoError(t, cfg.Validate())
	for _, tc := range []struct{ name, zone, send, policy string }{
		{"unknown timezone", "invalid/zone", "09:15", "per_step"},
		{"host timezone", "Local", "09:15", "per_step"},
		{"empty timezone", "", "09:15", "per_step"},
		{"bad time", "UTC", "24:00", "per_step"},
		{"noncanonical time", "UTC", "9:00", "per_step"},
		{"bad policy", "UTC", "09:15", "sometimes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, (PlaybooksConfig{Timezone: tc.zone, SendTime: tc.send, ReviewPolicy: tc.policy}).Validate())
		})
	}
	// UTC is still on the previous date, but the tenant's due day is January 2.
	due := time.Date(2026, 1, 1, 20, 0, 0, 0, time.UTC)
	require.Equal(t, "2026-01-05T03:45:00Z", cfg.DueAt(due, 3).UTC().Format(time.RFC3339))
	for _, tc := range []struct {
		policy     string
		step, want bool
	}{
		{"per_step", false, false}, {"per_step", true, true}, {"always_review", true, false}, {"automatic", false, true},
	} {
		cfg.ReviewPolicy = tc.policy
		require.Equal(t, tc.want, cfg.AutoSend(tc.step))
	}
	// Calendar-day offsets preserve the local hour across a DST boundary.
	cfg = PlaybooksConfig{Timezone: "America/New_York", SendTime: "09:00", ReviewPolicy: "per_step"}
	before := time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC)
	require.Equal(t, "2026-03-07T14:00:00Z", cfg.DueAt(before, 0).UTC().Format(time.RFC3339))
	require.Equal(t, "2026-03-08T13:00:00Z", cfg.DueAt(before, 1).UTC().Format(time.RFC3339))
	require.Equal(t, 1, cfg.DaysBetween(before, before.Add(23*time.Hour)))
	cfg.SendTime = "02:30"
	require.Equal(t, "2026-03-08T07:30:00Z", cfg.DueAt(before, 1).UTC().Format(time.RFC3339), "a nonexistent local time moves forward through the DST gap")
}
