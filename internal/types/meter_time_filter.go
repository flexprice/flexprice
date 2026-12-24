package types

import (
	"slices"
	"time"

	"github.com/samber/lo"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// MeterTimeFilterMinLeadMinutes is how far ahead a time filter change must take effect.
// It has to outlast the meter cache, or consumers holding the old rules would still
// classify events that the new rules already cover.
const MeterTimeFilterMinLeadMinutes = 15

const timeOfDayLayout = "15:04"

// TimeWindow is a daily range of local time, from Start up to but not including End.
// An End earlier than Start falls on the next day.
type TimeWindow struct {
	Start string `json:"start" validate:"required" example:"08:00"`
	End   string `json:"end" validate:"required" example:"20:00"`
}

// MeterTimeFilter limits a meter to events whose local time of day is in one of Windows.
type MeterTimeFilter struct {
	// Timezone is the IANA timezone the windows are read in
	Timezone string `json:"timezone" validate:"required" example:"Asia/Kolkata"`

	// Windows are the daily times the meter counts. An empty list counts all day.
	Windows []TimeWindow `json:"windows" validate:"required"`

	// EffectiveFrom is when the filter starts to apply, by event timestamp. Not allowed when
	// creating a meter. On an update it must be at least 15 minutes ahead and defaults to the
	// next midnight in Timezone. Sending the hours already in force without it cancels a
	// scheduled change that is still at least 15 minutes away.
	EffectiveFrom *time.Time `json:"effective_from,omitempty" example:"2026-01-01T18:30:00Z"`
}

// MeterTimeFilters is every time filter a meter has had, oldest first. An event is matched
// against the one in force at its own timestamp, so an edit never reclassifies old usage.
type MeterTimeFilters []MeterTimeFilter

// Minutes returns the window's bounds as minutes since local midnight.
func (w TimeWindow) Minutes() (start, end int, err error) {
	if start, err = minuteOfDay(w.Start); err != nil {
		return 0, 0, err
	}
	if end, err = minuteOfDay(w.End); err != nil {
		return 0, 0, err
	}
	if start == end {
		return 0, 0, ierr.NewError("time window start and end are equal").
			WithHint("A time window must start and end at different times. Remove the time filter to count all day.").
			WithReportableDetails(map[string]any{"start": w.Start, "end": w.End}).
			Mark(ierr.ErrValidation)
	}
	return start, end, nil
}

func minuteOfDay(value string) (int, error) {
	parsed, err := time.Parse(timeOfDayLayout, value)
	if err != nil || len(value) != len(timeOfDayLayout) {
		return 0, ierr.NewError("invalid time of day").
			WithHint("Times must use the 24-hour HH:MM format, from 00:00 to 23:59").
			WithReportableDetails(map[string]any{"time": value}).
			Mark(ierr.ErrValidation)
	}
	return parsed.Hour()*60 + parsed.Minute(), nil
}

func (f MeterTimeFilter) Validate() error {
	resolved := ResolveTimezone(f.Timezone)
	// time.LoadLocation also accepts "", as UTC, and "Local", as the host's timezone.
	if resolved == "" || resolved == "Local" || ValidateTimezone(resolved) != nil {
		return ierr.NewError("invalid time filter timezone").
			WithHint("Provide a valid IANA timezone, for example Asia/Kolkata").
			WithReportableDetails(map[string]any{"timezone": f.Timezone}).
			Mark(ierr.ErrValidation)
	}
	if f.Windows == nil {
		return ierr.NewError("time filter windows are required").
			WithHint("Provide the time windows to count, or an empty list to count all day").
			Mark(ierr.ErrValidation)
	}
	for _, window := range f.Windows {
		if _, _, err := window.Minutes(); err != nil {
			return err
		}
	}
	return nil
}

// ValidateInitial checks the filter a meter is created with.
func (f MeterTimeFilter) ValidateInitial() error {
	if f.EffectiveFrom != nil {
		return ierr.NewError("effective_from is not allowed on a new meter").
			WithHint("A new meter's time filter applies from the start. Set effective_from only when changing it.").
			Mark(ierr.ErrValidation)
	}
	if len(f.Windows) == 0 {
		return ierr.NewError("time filter windows cannot be empty").
			WithHint("Provide at least one time window, or omit time_filter to count all day").
			Mark(ierr.ErrValidation)
	}
	return f.Validate()
}

func (f MeterTimeFilter) matches(t time.Time) bool {
	if len(f.Windows) == 0 {
		return true
	}
	local := t.In(LoadTimezone(f.Timezone))
	minute := local.Hour()*60 + local.Minute()
	for _, window := range f.Windows {
		start, end, err := window.Minutes()
		if err != nil {
			continue
		}
		if start < end && minute >= start && minute < end {
			return true
		}
		if start > end && (minute >= start || minute < end) {
			return true
		}
	}
	return false
}

// Validate checks each filter and that they are in order. Only the first may apply from the start.
func (fs MeterTimeFilters) Validate() error {
	for i, filter := range fs {
		if err := filter.Validate(); err != nil {
			return err
		}
		if i == 0 {
			continue
		}
		previous := fs[i-1].EffectiveFrom
		if filter.EffectiveFrom == nil || (previous != nil && !filter.EffectiveFrom.After(*previous)) {
			return ierr.NewError("time filters are out of order").
				WithHint("Every time filter after the first needs an effective_from later than the one before it").
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// Matches reports whether an event at t counts. Events before the first filter count all day.
func (fs MeterTimeFilters) Matches(t time.Time) bool {
	return fs.inForceAt(t).matches(t)
}

// inForceAt returns the filter that applies at t: the zero filter, all day, before the first.
func (fs MeterTimeFilters) inForceAt(t time.Time) MeterTimeFilter {
	for _, filter := range slices.Backward(fs) {
		if filter.EffectiveFrom == nil || !t.Before(*filter.EffectiveFrom) {
			return filter
		}
	}
	return MeterTimeFilter{}
}

// Schedule returns the history with next added. It replaces a change that is still far enough
// away to edit, and scheduling the filter already in force cancels that change.
func (fs MeterTimeFilters) Schedule(next MeterTimeFilter, now time.Time) (MeterTimeFilters, error) {
	if err := next.Validate(); err != nil {
		return nil, err
	}
	next.Timezone = ResolveTimezone(next.Timezone)

	earliest := now.Add(MeterTimeFilterMinLeadMinutes * time.Minute)
	undated := next.EffectiveFrom == nil
	if undated {
		next.EffectiveFrom = lo.ToPtr(nextLocalMidnight(earliest, next.Timezone))
	}
	effectiveFrom := next.EffectiveFrom.UTC().Truncate(time.Minute)
	if effectiveFrom.Before(earliest) {
		return nil, ierr.NewError("effective_from is too soon").
			WithHint("A time filter change must take effect at least 15 minutes from now").
			WithReportableDetails(map[string]any{
				"effective_from": effectiveFrom,
				"earliest":       earliest,
			}).
			Mark(ierr.ErrValidation)
	}
	next.EffectiveFrom = &effectiveFrom

	kept := make(MeterTimeFilters, 0, len(fs)+1)
	for _, filter := range fs {
		if filter.EffectiveFrom == nil || filter.EffectiveFrom.Before(earliest) {
			kept = append(kept, filter)
		}
	}

	upcoming := kept.inForceAt(effectiveFrom)
	if upcoming.sameWindows(next) {
		return kept, nil
	}
	if undated && fs.inForceAt(now).sameHours(next) {
		if upcoming.sameHours(next) {
			return kept, nil
		}
		return nil, ierr.NewError("scheduled time filter change can no longer be cancelled").
			WithHint("The scheduled change starts in less than 15 minutes, so it can no longer be cancelled. To return to the current hours after it, set the date they apply from.").
			WithReportableDetails(map[string]any{"earliest": earliest}).
			Mark(ierr.ErrValidation)
	}
	return append(kept, next), nil
}

func (f MeterTimeFilter) sameWindows(other MeterTimeFilter) bool {
	if len(f.Windows) == 0 && len(other.Windows) == 0 {
		return true
	}
	return f.Timezone == other.Timezone && slices.Equal(f.Windows, other.Windows)
}

// sameHours reports whether both filters count the same minutes, however their windows are written.
func (f MeterTimeFilter) sameHours(other MeterTimeFilter) bool {
	counted := f.countedMinutes()
	if counted != other.countedMinutes() {
		return false
	}
	allDay := !slices.Contains(counted[:], false)
	return allDay || f.Timezone == other.Timezone
}

func (f MeterTimeFilter) countedMinutes() [minutesPerDay]bool {
	var counted [minutesPerDay]bool
	if len(f.Windows) == 0 {
		for minute := range counted {
			counted[minute] = true
		}
	}
	for _, window := range f.Windows {
		start, end, err := window.Minutes()
		if err != nil {
			continue
		}
		for minute := start; minute != end; minute = (minute + 1) % minutesPerDay {
			counted[minute] = true
		}
	}
	return counted
}

func nextLocalMidnight(earliest time.Time, timezone string) time.Time {
	local := earliest.In(LoadTimezone(timezone))
	year, month, day := local.Date()
	if midnight := startOfLocalDay(year, month, day, local.Location()); !midnight.Before(earliest) {
		return midnight
	}
	return startOfLocalDay(year, month, day+1, local.Location())
}

// startOfLocalDay returns the first moment of a day. Where clocks skip midnight that is the
// moment they change, and time.Date may answer with an hour on either side of it.
func startOfLocalDay(year int, month time.Month, day int, location *time.Location) time.Time {
	midnight := time.Date(year, month, day, 0, 0, 0, 0, location)
	if midnight.Hour() == 0 {
		return midnight
	}
	before, after := midnight.ZoneBounds()
	if midnight.Hour() > 12 {
		return after
	}
	return before
}
