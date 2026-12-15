package export

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

type stubTaskRepo struct {
	scheduledtask.Repository
	row    *scheduledtask.ScheduledTask
	writer bool
}

func (r *stubTaskRepo) Get(ctx context.Context, _ string) (*scheduledtask.ScheduledTask, error) {
	r.writer = types.ShouldForceWriter(ctx)
	return r.row, nil
}

func newDetailsActivity(t *testing.T, row *scheduledtask.ScheduledTask) *ScheduledTaskActivity {
	t.Helper()
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	return NewScheduledTaskActivity(&stubTaskRepo{row: row}, nil, log)
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	require.NoError(t, err)
	return v
}

func TestDetails_ScheduledRowUsesScheduleWindow(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{
		ID:       "st1",
		Interval: types.ScheduledTaskIntervalDaily,
		Schedule: &types.ExportSchedule{Minute: 30, Timezone: "Asia/Kolkata"},
	})
	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	require.NoError(t, err)
	require.Equal(t, mustTime(t, "2026-11-08T18:30:00Z"), got.StartTime)
	require.Equal(t, mustTime(t, "2026-11-09T18:30:00Z"), got.EndTime)
	require.True(t, got.ManagedCopy)
}

func TestDetails_ReadsTaskFromWriter(t *testing.T) {
	repo := &stubTaskRepo{row: &scheduledtask.ScheduledTask{ID: "st1", Interval: types.ScheduledTaskIntervalManual}}
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)
	a := NewScheduledTaskActivity(repo, nil, log)

	_, err = a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{ScheduledTaskID: "st1"})
	require.NoError(t, err)
	require.True(t, repo.writer)
}

func TestDetails_OldRowUnchanged(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{ID: "st1", ConnectionID: "conn_1", Interval: types.ScheduledTaskIntervalDaily})
	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	require.NoError(t, err)
	require.Equal(t, mustTime(t, "2026-11-08T00:00:00Z"), got.StartTime)
	require.Equal(t, mustTime(t, "2026-11-09T00:00:00Z"), got.EndTime)
	require.False(t, got.ManagedCopy)
}

func TestDetails_ManualDefaultsToPreviousUTCDay(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{ID: "st1", Interval: types.ScheduledTaskIntervalManual})
	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-10T10:00:00Z"),
	})
	require.NoError(t, err)
	require.Equal(t, mustTime(t, "2026-11-09T00:00:00Z"), got.StartTime)
	require.Equal(t, mustTime(t, "2026-11-10T00:00:00Z"), got.EndTime)
	require.True(t, got.Enabled)
	require.False(t, got.HasSchedule)
}

func TestDetails_RetiredIntervalIsNonRetryable(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{ID: "st1", Interval: "15MIN"})
	_, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.True(t, appErr.NonRetryable())
}

func TestDetails_BadTimezoneIsNonRetryable(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{
		ID:       "st1",
		Interval: types.ScheduledTaskIntervalDaily,
		Schedule: &types.ExportSchedule{Timezone: "Not/AZone"},
	})
	_, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.True(t, appErr.NonRetryable())
}

func TestDetails_ReportRowUsesLastFullUTCDayAndCarriesSourceConfig(t *testing.T) {
	cfg := &types.ExportSourceConfig{ReportKey: "invoice_total", ReportParams: &types.ReportParams{Shape: "timeseries"}}
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{
		ID:           "st1",
		EntityType:   types.ScheduledTaskEntityTypeReport,
		Interval:     types.ScheduledTaskIntervalDaily,
		Schedule:     &types.ExportSchedule{Minute: 30, Timezone: "Asia/Kolkata"},
		SourceConfig: cfg,
	})
	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	require.NoError(t, err)
	require.Equal(t, mustTime(t, "2026-11-08T00:00:00Z"), got.StartTime)
	require.Equal(t, mustTime(t, "2026-11-09T00:00:00Z"), got.EndTime)
	require.Equal(t, cfg, got.SourceConfig)
}

func TestDetails_NilEmailConfigHasNoRecipients(t *testing.T) {
	a := newDetailsActivity(t, &scheduledtask.ScheduledTask{
		ID:       "st1",
		Interval: types.ScheduledTaskIntervalDaily,
		Schedule: &types.ExportSchedule{Minute: 30, Timezone: "Asia/Kolkata"},
	})
	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{
		ScheduledTaskID:       "st1",
		WorkflowExecutionTime: mustTime(t, "2026-11-09T19:00:00Z"),
	})
	require.NoError(t, err)
	require.Empty(t, got.EmailRecipients)
}

func TestGetScheduledTaskDetails_Destinations(t *testing.T) {
	list := []types.ExportDestination{{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b"}}, {ConnectionID: "c2", ExportStorage: types.ExportStorage{Bucket: "b"}}}
	tests := []struct {
		name         string
		row          *scheduledtask.ScheduledTask
		wantDests    int
		wantOrphaned bool
	}{
		{"legacy row", &scheduledtask.ScheduledTask{ID: "st1", ConnectionID: "c1", Interval: types.ScheduledTaskIntervalManual, JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Region: "us-east-1"}}}, 1, false},
		{"list row", &scheduledtask.ScheduledTask{ID: "st1", ConnectionID: "c1", Destinations: list, Interval: types.ScheduledTaskIntervalManual}, 2, false},
		{"flexprice hosted", &scheduledtask.ScheduledTask{ID: "st1", Interval: types.ScheduledTaskIntervalManual}, 0, false},
		{"orphaned row", &scheduledtask.ScheduledTask{ID: "st1", ConnectionID: "gone", Destinations: []types.ExportDestination{}, Interval: types.ScheduledTaskIntervalManual}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newDetailsActivity(t, tt.row)
			got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{ScheduledTaskID: "st1"})
			require.NoError(t, err)
			require.Len(t, got.Destinations, tt.wantDests)
			require.Equal(t, tt.wantOrphaned, got.Orphaned)
		})
	}
}

func TestDetails_MultiDestinationIgnoresInvalidMirror(t *testing.T) {
	row := &scheduledtask.ScheduledTask{
		ID:           "st1",
		ConnectionID: "c1",
		Interval:     types.ScheduledTaskIntervalManual,
		JobConfig:    &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1", EndpointURL: "http://bad"}},
		Destinations: []types.ExportDestination{
			{ConnectionID: "c1", ExportStorage: types.ExportStorage{Bucket: "b1", Region: "us-east-1"}},
			{ConnectionID: "c2", ExportStorage: types.ExportStorage{Bucket: "b2", Region: "us-east-1"}},
		},
	}
	a := newDetailsActivity(t, row)

	got, err := a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{ScheduledTaskID: "st1"})
	require.NoError(t, err)
	require.Len(t, got.Destinations, 2)

	row.Destinations = row.Destinations[:1]
	_, err = a.GetScheduledTaskDetails(context.Background(), GetScheduledTaskDetailsInput{ScheduledTaskID: "st1"})
	require.Error(t, err)
}
