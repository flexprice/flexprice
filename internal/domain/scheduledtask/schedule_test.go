package scheduledtask

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

var scheduleNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestValidateSchedule(t *testing.T) {
	tests := []struct {
		name     string
		interval types.ScheduledTaskInterval
		s        types.ExportSchedule
		wantErr  bool
	}{
		{"daily ok", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Hour: 9, Minute: 30, Timezone: "Asia/Kolkata"}, false},
		{"weekly missing dow", types.ScheduledTaskIntervalWeekly, types.ExportSchedule{Timezone: "UTC"}, true},
		{"weekly dow 7", types.ScheduledTaskIntervalWeekly, types.ExportSchedule{DayOfWeek: ip(7), Timezone: "UTC"}, true},
		{"monthly dom 29", types.ScheduledTaskIntervalMonthly, types.ExportSchedule{DayOfMonth: ip(29), Timezone: "UTC"}, true},
		{"monthly dom 28", types.ScheduledTaskIntervalMonthly, types.ExportSchedule{DayOfMonth: ip(28), Timezone: "UTC"}, false},
		{"daily with dow", types.ScheduledTaskIntervalDaily, types.ExportSchedule{DayOfWeek: ip(1), Timezone: "UTC"}, true},
		{"monthly missing dom", types.ScheduledTaskIntervalMonthly, types.ExportSchedule{Timezone: "UTC"}, true},
		{"hour 24", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Hour: 24, Timezone: "UTC"}, true},
		{"bad tz", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Timezone: "Mars/Base"}, true},
		{"empty tz", types.ScheduledTaskIntervalDaily, types.ExportSchedule{}, true},
		{"local tz", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Timezone: "Local"}, true},
		{"daily in dst gap", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Hour: 2, Minute: 30, Timezone: "America/Los_Angeles"}, true},
		{"daily repeated hour rejected", types.ScheduledTaskIntervalDaily, types.ExportSchedule{Hour: 1, Minute: 30, Timezone: "America/Los_Angeles"}, true},
		{"hourly ignores dst gap", types.ScheduledTaskIntervalHourly, types.ExportSchedule{Hour: 2, Minute: 30, Timezone: "America/Los_Angeles"}, false},
		{"weekly monday skips sunday gap", types.ScheduledTaskIntervalWeekly, types.ExportSchedule{Hour: 2, Minute: 30, DayOfWeek: ip(1), Timezone: "America/Los_Angeles"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateSchedule(&tt.s, tt.interval, scheduleNow); (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateExportSchedule(t *testing.T) {
	daily := &types.ExportSchedule{Hour: 1, Timezone: "UTC"}
	tests := []struct {
		name     string
		interval types.ScheduledTaskInterval
		s        *types.ExportSchedule
		wantErr  bool
	}{
		{"weekly nil", types.ScheduledTaskIntervalWeekly, nil, true},
		{"manual non-nil", types.ScheduledTaskIntervalManual, daily, true},
		{"manual nil", types.ScheduledTaskIntervalManual, nil, false},
		{"daily nil", types.ScheduledTaskIntervalDaily, nil, false},
		{"daily non-nil", types.ScheduledTaskIntervalDaily, daily, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateExportSchedule(tt.interval, tt.s, scheduleNow); (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
		})
	}
}

func TestAmbiguousUnderDST(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	daily := types.ScheduledTaskIntervalDaily
	weekly := types.ScheduledTaskIntervalWeekly
	monthly := types.ScheduledTaskIntervalMonthly
	tests := []struct {
		name     string
		loc      *time.Location
		interval types.ScheduledTaskInterval
		s        types.ExportSchedule
		want     bool
	}{
		{"la 02:00 spring forward", la, daily, types.ExportSchedule{Hour: 2}, true},
		{"la 03:00", la, daily, types.ExportSchedule{Hour: 3}, false},
		{"la 01:59 fall back", la, daily, types.ExportSchedule{Hour: 1, Minute: 59}, true},
		{"la 00:59", la, daily, types.ExportSchedule{Hour: 0, Minute: 59}, false},
		{"la weekly sunday 01:30 fall back", la, weekly, types.ExportSchedule{Hour: 1, Minute: 30, DayOfWeek: ip(0)}, true},
		{"la weekly monday 01:30", la, weekly, types.ExportSchedule{Hour: 1, Minute: 30, DayOfWeek: ip(1)}, false},
		{"la monthly day 1 01:30 hits 2026-11-01", la, monthly, types.ExportSchedule{Hour: 1, Minute: 30, DayOfMonth: ip(1)}, true},
		{"kolkata no dst", kolkata, daily, types.ExportSchedule{Hour: 2, Minute: 30}, false},
		{"la monthly day 8 02:30 hits 2026-03-08", la, monthly, types.ExportSchedule{Hour: 2, Minute: 30, DayOfMonth: ip(8)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ambiguousUnderDST(&tt.s, tt.loc, tt.interval, scheduleNow); got != tt.want {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}
