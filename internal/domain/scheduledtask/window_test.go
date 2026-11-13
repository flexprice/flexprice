package scheduledtask

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

func ip(v int) *int { return &v }

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWindow(t *testing.T) {
	tests := []struct {
		name      string
		interval  types.ScheduledTaskInterval
		schedule  *types.ExportSchedule
		start     string
		wantStart string
		wantEnd   string
		wantErr   bool
	}{
		{"daily kolkata", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Minute: 30, Timezone: "Asia/Kolkata"}, "2026-11-09T19:00:00Z", "2026-11-08T18:30:00Z", "2026-11-09T18:30:00Z", false},
		{"hourly minute 15", types.ScheduledTaskIntervalHourly, &types.ExportSchedule{Minute: 15, Timezone: "UTC"}, "2026-11-10T10:15:00Z", "2026-11-10T09:00:00Z", "2026-11-10T10:00:00Z", false},
		{"hourly LA second 01:15 PST", types.ScheduledTaskIntervalHourly, &types.ExportSchedule{Minute: 15, Timezone: "America/Los_Angeles"}, "2026-11-01T09:15:00Z", "2026-11-01T08:00:00Z", "2026-11-01T09:00:00Z", false},
		{"hourly LA first 01:15 PDT", types.ScheduledTaskIntervalHourly, &types.ExportSchedule{Minute: 15, Timezone: "America/Los_Angeles"}, "2026-11-01T08:15:00Z", "2026-11-01T07:00:00Z", "2026-11-01T08:00:00Z", false},
		{"hourly minute 0", types.ScheduledTaskIntervalHourly, &types.ExportSchedule{Timezone: "UTC"}, "2026-11-10T10:00:00Z", "2026-11-10T09:00:00Z", "2026-11-10T10:00:00Z", false},
		{"weekly wednesday", types.ScheduledTaskIntervalWeekly, &types.ExportSchedule{Hour: 9, DayOfWeek: ip(3), Timezone: "UTC"}, "2026-11-11T09:00:00Z", "2026-11-02T00:00:00Z", "2026-11-09T00:00:00Z", false},
		{"monthly kolkata", types.ScheduledTaskIntervalMonthly, &types.ExportSchedule{Hour: 2, DayOfMonth: ip(1), Timezone: "Asia/Kolkata"}, "2026-11-30T20:30:00Z", "2026-10-31T18:30:00Z", "2026-11-30T18:30:00Z", false},
		{"daily LA fall back", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Hour: 1, Timezone: "America/Los_Angeles"}, "2026-11-02T09:00:00Z", "2026-11-01T07:00:00Z", "2026-11-02T08:00:00Z", false},
		{"daily midnight kolkata", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Timezone: "Asia/Kolkata"}, "2026-11-09T18:30:00Z", "2026-11-08T18:30:00Z", "2026-11-09T18:30:00Z", false},
		{"monthly day 1 midnight UTC", types.ScheduledTaskIntervalMonthly, &types.ExportSchedule{DayOfMonth: ip(1), Timezone: "UTC"}, "2026-12-01T00:00:00Z", "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", false},
		{"manual", types.ScheduledTaskIntervalManual, nil, "2026-11-10T00:10:00Z", "2026-11-09T00:00:00Z", "2026-11-10T00:00:00Z", false},
		{"catch-up", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Hour: 9, Timezone: "UTC"}, "2026-11-01T09:00:00Z", "2026-10-31T00:00:00Z", "2026-11-01T00:00:00Z", false},
		{"daily nil schedule", types.ScheduledTaskIntervalDaily, nil, "2026-11-10T00:00:00Z", "", "", true},
		{"unknown timezone", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Timezone: "Mars/Base"}, "2026-11-10T00:00:00Z", "", "", true},
		{"retired 15MIN", "15MIN", &types.ExportSchedule{Timezone: "UTC"}, "2026-11-10T00:00:00Z", "", "", true},
		{"retired custom nil schedule", "custom", nil, "2026-11-10T00:00:00Z", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end, err := Window(tt.interval, tt.schedule, mustTime(t, tt.start))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !start.Equal(mustTime(t, tt.wantStart)) || !end.Equal(mustTime(t, tt.wantEnd)) {
				t.Fatalf("got %s..%s want %s..%s", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), tt.wantStart, tt.wantEnd)
			}
			if start.Location() != time.UTC || end.Location() != time.UTC {
				t.Fatal("expected UTC instants")
			}
		})
	}
}

func TestCron(t *testing.T) {
	tests := []struct {
		name     string
		interval types.ScheduledTaskInterval
		schedule *types.ExportSchedule
		want     string
		wantErr  bool
	}{
		{"daily", types.ScheduledTaskIntervalDaily, &types.ExportSchedule{Hour: 9, Minute: 30, Timezone: "UTC"}, "30 9 * * *", false},
		{"weekly", types.ScheduledTaskIntervalWeekly, &types.ExportSchedule{Hour: 9, DayOfWeek: ip(1), Timezone: "UTC"}, "0 9 * * 1", false},
		{"monthly", types.ScheduledTaskIntervalMonthly, &types.ExportSchedule{Hour: 2, DayOfMonth: ip(1), Timezone: "UTC"}, "0 2 1 * *", false},
		{"hourly", types.ScheduledTaskIntervalHourly, &types.ExportSchedule{Minute: 15, Timezone: "UTC"}, "15 * * * *", false},
		{"manual", types.ScheduledTaskIntervalManual, nil, "", true},
		{"weekly without day", types.ScheduledTaskIntervalWeekly, &types.ExportSchedule{Hour: 9, Timezone: "UTC"}, "", true},
		{"monthly without day", types.ScheduledTaskIntervalMonthly, &types.ExportSchedule{Hour: 9, Timezone: "UTC"}, "", true},
		{"retired 15MIN", "15MIN", &types.ExportSchedule{Timezone: "UTC"}, "", true},
		{"retired 30MIN nil schedule", "30MIN", nil, "", true},
		{"retired custom nil schedule", "custom", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Cron(tt.interval, tt.schedule)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestCronLegacyDefaults(t *testing.T) {
	tests := map[types.ScheduledTaskInterval]string{
		types.ScheduledTaskIntervalHourly: "15 * * * *",
		types.ScheduledTaskIntervalDaily:  "15 0 * * *",
		types.ScheduledTaskIntervalWeekly: "15 0 * * *",
	}
	for interval, want := range tests {
		got, err := Cron(interval, nil)
		if err != nil || got != want {
			t.Fatalf("%s: got %q err=%v want %q", interval, got, err, want)
		}
	}
}

func TestBoundsLegacyCurrentPeriod(t *testing.T) {
	tests := []struct {
		interval  types.ScheduledTaskInterval
		at        string
		wantStart string
		wantEnd   string
	}{
		{types.ScheduledTaskIntervalHourly, "2026-11-10T10:30:00Z", "2026-11-10T10:00:00Z", "2026-11-10T11:00:00Z"},
		{types.ScheduledTaskIntervalDaily, "2026-11-10T10:30:00Z", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"},
		{types.ScheduledTaskIntervalWeekly, "2026-11-10T10:30:00Z", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"},
	}
	for _, tt := range tests {
		start, end, err := Bounds(tt.interval, nil, mustTime(t, tt.at))
		if err != nil || !start.Equal(mustTime(t, tt.wantStart)) || !end.Equal(mustTime(t, tt.wantEnd)) {
			t.Fatalf("%s: got %s..%s err=%v", tt.interval, start, end, err)
		}
	}
	for _, retired := range []types.ScheduledTaskInterval{"15MIN", "30MIN", "custom"} {
		if _, _, err := Bounds(retired, nil, mustTime(t, "2026-11-10T10:30:00Z")); err == nil {
			t.Fatalf("%s: want retired error", retired)
		}
	}
}

func TestBoundsScheduledMatchesWindow(t *testing.T) {
	at := mustTime(t, "2026-11-09T19:00:00Z")
	sched := &types.ExportSchedule{Minute: 30, Timezone: "Asia/Kolkata"}
	for _, c := range []struct {
		interval types.ScheduledTaskInterval
		schedule *types.ExportSchedule
	}{{types.ScheduledTaskIntervalDaily, sched}, {types.ScheduledTaskIntervalManual, nil}} {
		ws, we, _ := Window(c.interval, c.schedule, at)
		bs, be, err := Bounds(c.interval, c.schedule, at)
		if err != nil || !ws.Equal(bs) || !we.Equal(be) {
			t.Fatalf("%s: bounds %s..%s window %s..%s", c.interval, bs, be, ws, we)
		}
	}
}

func TestReportWindow(t *testing.T) {
	tests := []struct {
		name      string
		interval  types.ScheduledTaskInterval
		tz        string
		start     string
		wantStart string
		wantEnd   string
		wantErr   bool
	}{
		{"daily", types.ScheduledTaskIntervalDaily, "UTC", "2026-11-10T19:00:00Z", "2026-11-09T00:00:00Z", "2026-11-10T00:00:00Z", false},
		{"weekly", types.ScheduledTaskIntervalWeekly, "UTC", "2026-11-11T05:00:00Z", "2026-11-02T00:00:00Z", "2026-11-09T00:00:00Z", false},
		{"monthly", types.ScheduledTaskIntervalMonthly, "UTC", "2026-11-01T00:30:00Z", "2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z", false},
		{"manual no schedule", types.ScheduledTaskIntervalManual, "", "2026-11-11T08:00:00Z", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z", false},
		{"hourly", types.ScheduledTaskIntervalHourly, "UTC", "2026-11-11T08:00:00Z", "", "", true},
		{"daily IST", types.ScheduledTaskIntervalDaily, "Asia/Kolkata", "2026-11-10T19:00:00Z", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z", false},
		{"weekly IST", types.ScheduledTaskIntervalWeekly, "Asia/Kolkata", "2026-11-15T19:00:00Z", "2026-11-09T00:00:00Z", "2026-11-16T00:00:00Z", false},
		{"monthly IST", types.ScheduledTaskIntervalMonthly, "Asia/Kolkata", "2026-11-30T19:00:00Z", "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", false},
		{"monthly LA", types.ScheduledTaskIntervalMonthly, "America/Los_Angeles", "2026-12-01T05:00:00Z", "2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sched *types.ExportSchedule
			if tt.tz != "" {
				sched = &types.ExportSchedule{Timezone: tt.tz}
			}
			s, e, err := ReportWindow(tt.interval, sched, mustTime(t, tt.start))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !s.Equal(mustTime(t, tt.wantStart)) || !e.Equal(mustTime(t, tt.wantEnd)) {
				t.Fatalf("got [%v, %v)", s, e)
			}
		})
	}
}

func TestReportRange(t *testing.T) {
	got := ReportRange(mustTime(t, "2026-11-09T00:00:00Z"), mustTime(t, "2026-11-10T00:00:00Z"))
	if got != "2026-11-09..2026-11-10" {
		t.Fatal(got)
	}
}
