package scheduledtask

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// validateSchedule checks fields for interval; now bounds the DST scan.
func validateSchedule(s *types.ExportSchedule, interval types.ScheduledTaskInterval, now time.Time) error {
	if s.Hour < 0 || s.Hour > 23 {
		return ierr.NewError("invalid schedule hour").
			WithHint("Hour must be between 0 and 23").
			Mark(ierr.ErrValidation)
	}
	if s.Minute < 0 || s.Minute > 59 {
		return ierr.NewError("invalid schedule minute").
			WithHint("Minute must be between 0 and 59").
			Mark(ierr.ErrValidation)
	}
	loc, err := ScheduleLocation(s)
	if err != nil {
		return ierr.NewError("invalid schedule timezone").
			WithHint("Timezone must be a valid IANA name such as Asia/Kolkata").
			Mark(ierr.ErrValidation)
	}
	if interval == types.ScheduledTaskIntervalWeekly {
		if s.DayOfWeek == nil || *s.DayOfWeek < 0 || *s.DayOfWeek > 6 {
			return ierr.NewError("invalid schedule day_of_week").
				WithHint("Weekly schedules require day_of_week between 0 (Sunday) and 6").
				Mark(ierr.ErrValidation)
		}
	} else if s.DayOfWeek != nil {
		return ierr.NewError("unexpected schedule day_of_week").
			WithHint("day_of_week is only allowed for weekly schedules").
			Mark(ierr.ErrValidation)
	}
	if interval == types.ScheduledTaskIntervalMonthly {
		if s.DayOfMonth == nil || *s.DayOfMonth < 1 || *s.DayOfMonth > 28 {
			return ierr.NewError("invalid schedule day_of_month").
				WithHint("Monthly schedules require day_of_month between 1 and 28").
				Mark(ierr.ErrValidation)
		}
	} else if s.DayOfMonth != nil {
		return ierr.NewError("unexpected schedule day_of_month").
			WithHint("day_of_month is only allowed for monthly schedules").
			Mark(ierr.ErrValidation)
	}
	if interval != types.ScheduledTaskIntervalHourly && ambiguousUnderDST(s, loc, interval, now) {
		return ierr.NewError("schedule time is ambiguous under daylight saving").
			WithHintf("%02d:%02d does not exist or occurs twice on some run days in %s. Pick a time outside the clock change.", s.Hour, s.Minute, s.Timezone).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ambiguousUnderDST reports a skipped or repeated run time within two years.
func ambiguousUnderDST(s *types.ExportSchedule, loc *time.Location, interval types.ScheduledTaskInterval, from time.Time) bool {
	day := from.In(loc)
	for i := 0; i < 2*366; i++ {
		date := time.Date(day.Year(), day.Month(), day.Day()+i, 12, 0, 0, 0, loc)
		if interval == types.ScheduledTaskIntervalWeekly && int(date.Weekday()) != *s.DayOfWeek {
			continue
		}
		if interval == types.ScheduledTaskIntervalMonthly && date.Day() != *s.DayOfMonth {
			continue
		}
		t := time.Date(date.Year(), date.Month(), date.Day(), s.Hour, s.Minute, 0, 0, loc)
		if t.Hour() != s.Hour || t.Minute() != s.Minute {
			return true
		}
		// Go may resolve to either occurrence.
		for _, shift := range []time.Duration{-time.Hour, -30 * time.Minute, 30 * time.Minute, time.Hour} {
			repeat := t.Add(shift).In(loc)
			if repeat.Hour() == s.Hour && repeat.Minute() == s.Minute {
				return true
			}
		}
	}
	return false
}

// ScheduleLocation resolves the timezone.
func ScheduleLocation(s *types.ExportSchedule) (*time.Location, error) {
	if s.Timezone == "" || s.Timezone == "Local" {
		return nil, ierr.NewError("timezone is required").
			WithHint("Schedule timezone must be specified").
			Mark(ierr.ErrValidation)
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Timezone must be a valid IANA name such as Asia/Kolkata").
			Mark(ierr.ErrValidation)
	}
	return loc, nil
}

// ValidateExportSchedule checks schedule presence.
func ValidateExportSchedule(interval types.ScheduledTaskInterval, s *types.ExportSchedule, now time.Time) error {
	switch interval {
	case types.ScheduledTaskIntervalWeekly, types.ScheduledTaskIntervalMonthly:
		if s == nil {
			return ierr.NewError("schedule is required").
				WithHint("Weekly and monthly exports require a schedule").
				Mark(ierr.ErrValidation)
		}
	case types.ScheduledTaskIntervalManual:
		if s != nil {
			return ierr.NewError("schedule not allowed").
				WithHint("Manual exports do not take a schedule").
				Mark(ierr.ErrValidation)
		}
	}
	if s == nil {
		return nil
	}
	return validateSchedule(s, interval, now)
}
