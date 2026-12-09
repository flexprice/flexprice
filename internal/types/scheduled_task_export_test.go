package types

import (
	"strings"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

func TestScheduledTaskIntervalValidate(t *testing.T) {
	tests := []struct {
		interval ScheduledTaskInterval
		wantErr  bool
	}{
		{ScheduledTaskIntervalHourly, false},
		{ScheduledTaskIntervalDaily, false},
		{ScheduledTaskIntervalWeekly, false},
		{ScheduledTaskIntervalMonthly, false},
		{ScheduledTaskIntervalManual, false},
		{"15MIN", true},
		{"30MIN", true},
		{"custom", true},
		{"", true},
		{"yearly", true},
	}
	for _, tt := range tests {
		t.Run(string(tt.interval), func(t *testing.T) {
			err := tt.interval.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
			if tt.interval == "15MIN" || tt.interval == "30MIN" || tt.interval == "custom" {
				if err == nil || !strings.Contains(err.Error(), "retired") {
					t.Fatalf("want retired error, got %v", err)
				}
			}
			if err != nil && !ierr.IsValidation(err) {
				t.Fatalf("want validation error, got %v", err)
			}
		})
	}
}
