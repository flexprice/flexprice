package dto

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCreateScheduledTaskRequestValidate(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"today payload ok", `{"connection_id":"c1","entity_type":"invoice","interval":"daily","enabled":true,"job_config":{"bucket":"b","region":"r"}}`, false},
		{"today payload without job_config", `{"connection_id":"c1","entity_type":"invoice","interval":"daily"}`, true},
		{"connection weekly with schedule", `{"connection_id":"c1","entity_type":"invoice","interval":"weekly","schedule":{"day_of_week":1,"timezone":"UTC"},"job_config":{"bucket":"b"}}`, false},
		{"no connection metadata only", `{"entity_type":"invoice","interval":"daily","job_config":{"export_metadata_fields":[],"compression":"gzip"}}`, false},
		{"no connection bucket", `{"entity_type":"invoice","interval":"daily","job_config":{"bucket":"b"}}`, true},
		{"weekly without schedule", `{"entity_type":"invoice","interval":"weekly"}`, true},
		{"manual with schedule", `{"entity_type":"invoice","interval":"manual","schedule":{"timezone":"UTC"}}`, true},
		{"manual ok", `{"entity_type":"invoice","interval":"manual"}`, false},
		{"daily without schedule", `{"entity_type":"invoice","interval":"daily"}`, false},
		{"custom no connection", `{"entity_type":"invoice","interval":"custom"}`, true},
		{"15MIN with connection", `{"connection_id":"c1","entity_type":"invoice","interval":"15MIN","job_config":{"bucket":"b"}}`, true},
		{"hourly with connection", `{"connection_id":"c1","entity_type":"invoice","interval":"hourly","job_config":{"bucket":"b"}}`, false},
		{"name too long", `{"name":"` + strings.Repeat("a", 121) + `","entity_type":"invoice","interval":"daily"}`, true},
		{"unknown entity type", `{"entity_type":"bogus","interval":"daily"}`, true},
		{"unknown interval", `{"entity_type":"invoice","interval":"yearly"}`, true},
		{"no connection bad compression", `{"entity_type":"invoice","interval":"daily","job_config":{"compression":"zip"}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req CreateScheduledTaskRequest
			require.NoError(t, json.Unmarshal([]byte(tt.body), &req))
			err := req.Validate()
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUpdateScheduledTaskRequestValidate(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"empty", `{}`, true},
		{"enabled false", `{"enabled":false}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req UpdateScheduledTaskRequest
			require.NoError(t, json.Unmarshal([]byte(tt.body), &req))
			err := req.Validate()
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestScheduledTaskResponse_ManagedCopyHidesStorage(t *testing.T) {
	task := &scheduledtask.ScheduledTask{
		ID: "st1",
		JobConfig: &types.S3JobConfig{
			ExportStorage:        types.ExportStorage{Bucket: "fp-bucket", Region: "us-west-2", KeyPrefix: "exports/t1/e1/st1", Provider: types.SecretProviderS3},
			Compression:          types.S3CompressionTypeGzip,
			ExportMetadataFields: types.ExportMetadataFields{{EntityType: "customer", FieldKey: "region"}},
		},
	}
	raw, err := json.Marshal(ToScheduledTaskResponse(task))
	require.NoError(t, err)
	var m struct {
		JobConfig map[string]any `json:"job_config"`
	}
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, map[string]any{
		"compression":            "gzip",
		"export_metadata_fields": []any{map[string]any{"entity_type": "customer", "field_key": "region"}},
	}, m.JobConfig)
	require.Equal(t, "fp-bucket", task.JobConfig.Bucket)
}

func TestScheduledTaskResponse_ConnectionKeepsStorage(t *testing.T) {
	task := &scheduledtask.ScheduledTask{
		ID:           "st1",
		ConnectionID: "c1",
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "customer", Region: "eu-west-1", KeyPrefix: "out"}},
	}
	resp := ToScheduledTaskResponse(task)
	require.Equal(t, task.JobConfig, resp.JobConfig)
}
