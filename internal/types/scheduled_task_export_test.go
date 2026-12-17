package types

import (
	"strings"
	"testing"
	"time"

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

func TestNewFileDelivery(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name         string
		connectionID string
		cfg          *S3JobConfig
		wantType     string
		wantTarget   string
	}{
		{"no connection", "", nil, ExportDeliveryTypeFlexprice, "Flexprice"},
		{"connection without config", "conn_1", nil, ExportDeliveryTypeS3, "s3"},
		{"s3 config", "conn_1", &S3JobConfig{ExportStorage: ExportStorage{Bucket: "b", KeyPrefix: "p/", Provider: SecretProviderS3}}, ExportDeliveryTypeS3, "b/p/"},
		{"gcs config", "conn_1", &S3JobConfig{ExportStorage: ExportStorage{Bucket: "g", KeyPrefix: "x/", Provider: SecretProviderGCS}}, ExportDeliveryTypeGCS, "g/x/"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NewFileDelivery(tc.connectionID, tc.cfg, at)
			if got.Type != tc.wantType || got.Target != tc.wantTarget {
				t.Fatalf("got type=%q target=%q, want type=%q target=%q", got.Type, got.Target, tc.wantType, tc.wantTarget)
			}
			if got.Status != ExportDeliveryStatusDelivered || !got.At.Equal(at) {
				t.Fatalf("got status=%q at=%v", got.Status, got.At)
			}
		})
	}
}
