package dto

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCreateScheduledTaskRequest_ReportSources(t *testing.T) {
	sched := `"schedule":{"hour":9,"minute":0,"timezone":"UTC"}`
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"report daily ok", `{"entity_type":"report","interval":"daily",` + sched + `,"source_config":{"report_key":"invoice_total","report_params":{"shape":"timeseries"}}}`, false},
		{"analytics_view manual ok", `{"entity_type":"analytics_view","interval":"manual","source_config":{"view_id":"view_1"}}`, false},
		{"report without source_config", `{"entity_type":"report","interval":"daily",` + sched + `}`, true},
		{"report with view_id", `{"entity_type":"report","interval":"daily",` + sched + `,"source_config":{"report_key":"k","view_id":"v","report_params":{"shape":"s"}}}`, true},
		{"analytics_view with report_key", `{"entity_type":"analytics_view","interval":"manual","source_config":{"view_id":"v","report_key":"k"}}`, true},
		{"report without shape", `{"entity_type":"report","interval":"daily",` + sched + `,"source_config":{"report_key":"k","report_params":{}}}`, true},
		{"report hourly", `{"entity_type":"report","interval":"hourly",` + sched + `,"source_config":{"report_key":"k","report_params":{"shape":"s"}}}`, true},
		{"report daily without schedule", `{"entity_type":"report","interval":"daily","source_config":{"report_key":"k","report_params":{"shape":"s"}}}`, true},
		{"report with metadata fields", `{"entity_type":"report","interval":"manual","job_config":{"export_metadata_fields":[{"entity_type":"customer","field_key":"name","column_name":"c"}]},"source_config":{"report_key":"k","report_params":{"shape":"s"}}}`, true},
		{"events with source_config", `{"entity_type":"events","interval":"daily","source_config":{"report_key":"k"}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req CreateScheduledTaskRequest
			require.NoError(t, json.Unmarshal([]byte(tt.body), &req))
			err := req.Validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestUpdateScheduledTaskRequest_EmailConfigOnly(t *testing.T) {
	var req UpdateScheduledTaskRequest
	require.NoError(t, json.Unmarshal([]byte(`{"email_config":{"recipients":[]}}`), &req))
	require.NoError(t, req.Validate())
	require.NotNil(t, req.EmailConfig)

	var empty UpdateScheduledTaskRequest
	require.Error(t, empty.Validate())
}

func TestCreateScheduledTaskRequest_RunWindowNeedsBothBounds(t *testing.T) {
	base := `{"entity_type":"analytics_view","interval":"manual","enabled":true,"run_now":true,"source_config":{"view_id":"v"},`
	tests := []struct {
		name    string
		window  string
		wantErr bool
	}{
		{"both", `"run_window":{"start_time":"2026-11-01T00:00:00Z","end_time":"2026-11-02T00:00:00Z"}}`, false},
		{"start only", `"run_window":{"start_time":"2026-11-01T00:00:00Z"}}`, true},
		{"end only", `"run_window":{"end_time":"2026-11-02T00:00:00Z"}}`, true},
		{"empty", `"run_window":{}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req CreateScheduledTaskRequest
			require.NoError(t, json.Unmarshal([]byte(base+tt.window), &req))
			err := req.Validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCreateScheduledTaskRequest_CustomerFilterAndRun(t *testing.T) {
	sched := `"schedule":{"hour":9,"minute":0,"timezone":"UTC"}`
	cf := `"source_config":{"customer_filter":{"email":"a@b.co"}}`
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"customers manual ok", `{"entity_type":"customers","interval":"manual","origin":"customers_page",` + cf + `}`, false},
		{"customers daily ok", `{"entity_type":"customers","interval":"daily","origin":"customers_page",` + sched + `,` + cf + `}`, false},
		{"customers hourly", `{"entity_type":"customers","interval":"hourly","origin":"customers_page",` + sched + `,` + cf + `}`, true},
		{"customers without filter", `{"entity_type":"customers","interval":"manual","origin":"customers_page"}`, true},
		{"filter with console origin", `{"entity_type":"customers","interval":"manual","origin":"console",` + cf + `}`, true},
		{"filter with default origin", `{"entity_type":"invoice","interval":"manual",` + cf + `}`, true},
		{"customers page origin without filter", `{"entity_type":"invoice","interval":"manual","origin":"customers_page"}`, true},
		{"invoice with filter ok", `{"entity_type":"invoice","interval":"manual","origin":"customers_page",` + cf + `}`, false},
		{"events with filter ok", `{"entity_type":"events","interval":"manual","origin":"customers_page",` + cf + `}`, false},
		{"filter on unsupported entity", `{"entity_type":"revenue_facts","interval":"manual","origin":"customers_page",` + cf + `}`, true},
		{"filter with customer ids", `{"entity_type":"customers","interval":"manual","origin":"customers_page","source_config":{"customer_filter":{"customer_ids":["c1"]}}}`, true},
		{"invalid origin", `{"entity_type":"events","interval":"manual","origin":"x"}`, true},
		{"run_now manual ok", `{"entity_type":"events","interval":"manual","enabled":true,"run_now":true}`, false},
		{"run_now not manual", `{"entity_type":"events","interval":"daily","enabled":true,"run_now":true,` + sched + `}`, true},
		{"run_now disabled", `{"entity_type":"events","interval":"manual","enabled":false,"run_now":true}`, true},
		{"run_window without run_now", `{"entity_type":"events","interval":"manual","enabled":true,"run_window":{"start_time":"2026-11-01T00:00:00Z","end_time":"2026-11-02T00:00:00Z"}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req CreateScheduledTaskRequest
			require.NoError(t, json.Unmarshal([]byte(tt.body), &req))
			err := req.Validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCreateScheduledTaskRequest_ValidateSanitizesCustomerFilter(t *testing.T) {
	body := `{"entity_type":"customers","interval":"manual","origin":"customers_page","source_config":{"customer_filter":{"email":"a@b.co","limit":5,"offset":2,"order":"asc","status":"archived"}}}`
	var req CreateScheduledTaskRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	original := req.SourceConfig
	require.NoError(t, req.Validate())

	got := req.SourceConfig.GetCustomerFilter()
	require.Equal(t, "a@b.co", got.Email)
	require.Nil(t, got.Limit)
	require.Nil(t, got.Offset)
	require.Nil(t, got.Order)
	require.Equal(t, types.StatusArchived, *got.Status)
	require.NotSame(t, original, req.SourceConfig, "validation must not mutate the caller's config")

	require.Equal(t, TriggerForceRunRequest{}, req.ForceRunRequest())
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	req.RunWindow = &ExportRunWindow{StartTime: start, EndTime: end}
	window := req.ForceRunRequest()
	require.Equal(t, start, *window.StartTime)
	require.Equal(t, end, *window.EndTime)
}
