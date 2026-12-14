package scheduledtask

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestValidateSourceConfig(t *testing.T) {
	report := &types.ExportSourceConfig{ReportKey: "k", ReportParams: &types.ReportParams{Shape: "timeseries"}}
	view := &types.ExportSourceConfig{ViewID: "v"}
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, report))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeAnalyticsView, view))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeEvents, nil))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, nil))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeEvents, report))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, view))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeAnalyticsView, report))
	require.True(t, IsReportSource(types.ScheduledTaskEntityTypeReport))
	require.False(t, IsReportSource(types.ScheduledTaskEntityTypeEvents))
}
