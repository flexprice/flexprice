package types

import (
	"testing"
	"time"
)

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
