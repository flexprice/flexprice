package types

import (
	"strconv"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

const (
	kolkata  = "Asia/Kolkata"
	newYork  = "America/New_York"
	santiago = "America/Santiago"
)

func timeFilter(timezone string, effectiveFrom *time.Time, bounds ...string) MeterTimeFilter {
	filter := MeterTimeFilter{Timezone: timezone, Windows: ActiveWindows{}, EffectiveFrom: effectiveFrom}
	for i := 0; i < len(bounds); i += 2 {
		filter.Windows = append(filter.Windows, ActiveWindow{Start: clockBucket(bounds[i]), End: clockBucket(bounds[i+1])})
	}
	return filter
}

func clockBucket(value string) Bucket {
	hour, _ := strconv.Atoi(value[:2])
	minute, _ := strconv.Atoi(value[3:])
	return Bucket{Hour: hour, Minute: minute}
}

func instant(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	require.NoError(t, err)
	return parsed
}

func TestMeterTimeFiltersMatches(t *testing.T) {
	day := MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "20:00")}
	night := MeterTimeFilters{timeFilter(kolkata, nil, "20:00", "08:00")}
	split := MeterTimeFilters{timeFilter(kolkata, nil, "09:00", "12:00", "18:00", "00:00")}
	endOfDay := MeterTimeFilters{timeFilter(kolkata, nil, "18:00", "24:00")}
	springForward := MeterTimeFilters{timeFilter(newYork, nil, "01:00", "03:30")}

	change := instant(t, "2026-12-25T00:00:00+05:30")
	moved := MeterTimeFilters{
		timeFilter(kolkata, nil, "08:00", "20:00"),
		timeFilter(kolkata, &change, "09:00", "21:00"),
	}
	added := MeterTimeFilters{timeFilter(kolkata, &change, "08:00", "20:00")}
	removed := MeterTimeFilters{
		timeFilter(kolkata, nil, "08:00", "20:00"),
		timeFilter(kolkata, &change),
	}

	for _, tc := range []struct {
		name    string
		filters MeterTimeFilters
		at      string
		want    bool
	}{
		{"no filters count all day", nil, "2026-12-24T03:00:00+05:30", true},
		{"start is included", day, "2026-12-24T08:00:00+05:30", true},
		{"last instant before the start", day, "2026-12-24T07:59:59.999+05:30", false},
		{"last instant before the end", day, "2026-12-24T19:59:59.999+05:30", true},
		{"end is excluded", day, "2026-12-24T20:00:00+05:30", false},
		{"the filter's timezone decides, not the event's", day, "2026-12-24T03:00:00Z", true},
		{"overnight window before midnight", night, "2026-12-24T23:59:59+05:30", true},
		{"overnight window after midnight", night, "2026-12-25T07:59:59+05:30", true},
		{"overnight window end is excluded", night, "2026-12-25T08:00:00+05:30", false},
		{"second window", split, "2026-12-24T23:59:59+05:30", true},
		{"between two windows", split, "2026-12-24T15:00:00+05:30", false},
		{"window ending at midnight", split, "2026-12-25T00:00:00+05:30", false},
		{"last instant before 24:00", endOfDay, "2026-12-24T23:59:59.999+05:30", true},
		{"window ending at 24:00", endOfDay, "2026-12-25T00:00:00+05:30", false},
		{"before a skipped hour", springForward, "2026-03-08T01:59:59-05:00", true},
		{"after a skipped hour", springForward, "2026-03-08T03:29:59-04:00", true},
		{"window end after a skipped hour", springForward, "2026-03-08T03:30:00-04:00", false},
		{"event before a change keeps the old window", moved, "2026-12-24T08:30:00+05:30", true},
		{"event after a change uses the new window", moved, "2026-12-25T08:30:00+05:30", false},
		{"new end applies after the change", moved, "2026-12-25T20:30:00+05:30", true},
		{"events before the first filter count all day", added, "2026-12-24T23:00:00+05:30", true},
		{"a change applies from its exact instant", added, "2026-12-25T00:00:00+05:30", false},
		{"events after the first filter are limited", added, "2026-12-25T23:00:00+05:30", false},
		{"removing the windows counts all day", removed, "2026-12-25T23:00:00+05:30", true},
		{"removing the windows keeps earlier limits", removed, "2026-12-24T23:00:00+05:30", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.filters.Matches(instant(t, tc.at)))
		})
	}
}

func TestMeterTimeFiltersSchedule(t *testing.T) {
	now := instant(t, "2026-12-24T10:00:20Z")
	at := func(value string) *time.Time { return lo.ToPtr(instant(t, value).UTC()) }

	first := timeFilter(kolkata, nil, "08:00", "20:00")
	pending := timeFilter(kolkata, at("2026-12-26T00:00:00+05:30"), "10:00", "22:00")
	imminent := timeFilter(kolkata, at("2026-12-24T10:10:00Z"), "10:00", "22:00")
	next := timeFilter(kolkata, at("2026-12-25T00:00:00+05:30"), "09:00", "21:00")

	for _, tc := range []struct {
		name    string
		history MeterTimeFilters
		now     time.Time
		next    MeterTimeFilter
		want    MeterTimeFilters
	}{
		{"appends to the filter in force", MeterTimeFilters{first}, now, next, MeterTimeFilters{first, next}},
		{"starts a history on a meter without one", nil, now, next, MeterTimeFilters{next}},
		{"replaces a pending change, even with an earlier one", MeterTimeFilters{first, pending}, now, next, MeterTimeFilters{first, next}},
		{"keeps a change that is about to apply", MeterTimeFilters{first, imminent}, now, next, MeterTimeFilters{first, imminent, next}},
		{
			"goes back to the filter in force after a change about to apply, on a given date", MeterTimeFilters{first, imminent}, now,
			timeFilter(kolkata, next.EffectiveFrom, "08:00", "20:00"),
			MeterTimeFilters{first, imminent, timeFilter(kolkata, next.EffectiveFrom, "08:00", "20:00")},
		},
		{
			"schedules the same times in another timezone after a change about to apply", MeterTimeFilters{first, imminent}, now,
			timeFilter(newYork, nil, "08:00", "20:00"),
			MeterTimeFilters{first, imminent, timeFilter(newYork, at("2026-12-25T00:00:00-05:00"), "08:00", "20:00")},
		},
		{
			"the hours in force written another way cancel a pending change", MeterTimeFilters{first, pending}, now,
			timeFilter(kolkata, nil, "08:00", "12:00", "12:00", "20:00"),
			MeterTimeFilters{first},
		},
		{
			"rewrites the hours in force on a given date", MeterTimeFilters{first}, now,
			timeFilter(kolkata, next.EffectiveFrom, "08:00", "12:00", "12:00", "20:00"),
			MeterTimeFilters{first, timeFilter(kolkata, next.EffectiveFrom, "08:00", "12:00", "12:00", "20:00")},
		},
		{"the filter in force cancels a pending change", MeterTimeFilters{first, pending}, now, timeFilter(kolkata, nil, "08:00", "20:00"), MeterTimeFilters{first}},
		{"all day cancels a first pending change", MeterTimeFilters{pending}, now, timeFilter(kolkata, nil), MeterTimeFilters{}},
		{
			"empty windows go back to all day", MeterTimeFilters{first}, now, timeFilter(kolkata, nil),
			MeterTimeFilters{first, timeFilter(kolkata, at("2026-12-25T00:00:00+05:30"))},
		},
		{
			"defaults to the next local midnight", MeterTimeFilters{first}, now, timeFilter(newYork, nil, "09:00", "21:00"),
			MeterTimeFilters{first, timeFilter(newYork, at("2026-12-25T00:00:00-05:00"), "09:00", "21:00")},
		},
		{
			"skips a midnight that is too close", MeterTimeFilters{first}, instant(t, "2026-12-24T23:50:00+05:30"), timeFilter(kolkata, nil, "09:00", "21:00"),
			MeterTimeFilters{first, timeFilter(kolkata, at("2026-12-26T00:00:00+05:30"), "09:00", "21:00")},
		},
		{
			"starts when clocks change if they skip midnight", MeterTimeFilters{first}, instant(t, "2027-09-04T14:00:00-04:00"), timeFilter(santiago, nil, "09:00", "21:00"),
			MeterTimeFilters{first, timeFilter(santiago, at("2027-09-05T01:00:00-03:00"), "09:00", "21:00")},
		},
		{
			"defaults to midnight on the day clocks skipped it", MeterTimeFilters{first}, instant(t, "2027-09-05T15:00:00-03:00"), timeFilter(santiago, nil, "09:00", "21:00"),
			MeterTimeFilters{first, timeFilter(santiago, at("2027-09-06T00:00:00-03:00"), "09:00", "21:00")},
		},
		{
			"drops seconds and resolves the timezone", MeterTimeFilters{first}, now, timeFilter("IST", at("2026-12-24T18:30:42.5Z"), "09:00", "21:00"),
			MeterTimeFilters{first, next},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := append(MeterTimeFilters{}, tc.history...)
			got, err := tc.history.Schedule(tc.next, tc.now)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.NoError(t, got.Validate())
			require.Equal(t, before, append(MeterTimeFilters{}, tc.history...))
		})
	}

	for _, tc := range []struct {
		name    string
		history MeterTimeFilters
		next    MeterTimeFilter
	}{
		{"in the past", MeterTimeFilters{first}, timeFilter(kolkata, at("2026-12-24T09:00:00Z"), "09:00", "21:00")},
		{"inside the lead time", MeterTimeFilters{first}, timeFilter(kolkata, at("2026-12-24T10:15:00Z"), "09:00", "21:00")},
		{"windows left out", MeterTimeFilters{first}, MeterTimeFilter{Timezone: kolkata}},
		{"cancelling a change about to apply", MeterTimeFilters{first, imminent}, timeFilter(kolkata, nil, "08:00", "20:00")},
		{"cancelling a first change about to apply", MeterTimeFilters{imminent}, timeFilter(kolkata, nil)},
		{
			"cancelling a change about to apply with the windows reordered",
			MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "12:00", "18:00", "20:00"), imminent},
			timeFilter(kolkata, nil, "18:00", "20:00", "08:00", "12:00"),
		},
		{"cancelling a change about to apply with a window split", MeterTimeFilters{first, imminent}, timeFilter(kolkata, nil, "08:00", "12:00", "12:00", "20:00")},
		{"cancelling a first change about to apply with windows for all day", MeterTimeFilters{imminent}, timeFilter(kolkata, nil, "00:00", "12:00", "12:00", "00:00")},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := tc.history.Schedule(tc.next, now)
			require.True(t, ierr.IsValidation(err), "got %v", err)
		})
	}
}

func TestMeterTimeFilterValidate(t *testing.T) {
	// The server image runs in UTC, where Go names the host zone "UTC" instead of "Local".
	host := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = host })

	change := instant(t, "2026-12-25T00:00:00Z")
	later := change.Add(time.Hour)
	for _, tc := range []struct {
		name    string
		filters MeterTimeFilters
		valid   bool
	}{
		{"window over midnight", MeterTimeFilters{timeFilter(kolkata, nil, "20:00", "08:00")}, true},
		{"ordered history", MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "20:00"), timeFilter(kolkata, &change), timeFilter(kolkata, &later, "09:00", "21:00")}, true},
		{"UTC", MeterTimeFilters{timeFilter("UTC", nil, "08:00", "20:00")}, true},
		{"equal start and end", MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "08:00")}, false},
		{"hour past the end of the day", MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "25:00")}, false},
		{"overlapping windows", MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "20:00", "19:00", "22:00")}, false},
		{"missing timezone", MeterTimeFilters{timeFilter("", nil, "08:00", "20:00")}, false},
		{"host timezone", MeterTimeFilters{timeFilter("Local", nil, "08:00", "20:00")}, false},
		{"unknown timezone", MeterTimeFilters{timeFilter("Mars/Olympus", nil, "08:00", "20:00")}, false},
		{"second filter without a date", MeterTimeFilters{timeFilter(kolkata, nil, "08:00", "20:00"), timeFilter(kolkata, nil, "09:00", "21:00")}, false},
		{"filters out of order", MeterTimeFilters{timeFilter(kolkata, &later, "08:00", "20:00"), timeFilter(kolkata, &change, "09:00", "21:00")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.filters.Validate()
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.True(t, ierr.IsValidation(err), "got %v", err)
		})
	}
}
