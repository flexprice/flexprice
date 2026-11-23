package export

import (
	"context"
	"errors"
	"fmt"
	"testing"

	syncExport "github.com/flexprice/flexprice/internal/ee/service/sync/export"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/sdk/temporal"
)

func TestExportFailure(t *testing.T) {
	notFound := ierr.NewError("view not found").Mark(ierr.ErrNotFound)
	tests := []struct {
		name         string
		err          error
		nonRetryable bool
	}{
		{"validation", ierr.NewError("bad").Mark(ierr.ErrValidation), true},
		{"not found", notFound, true},
		{"wrapped not found", ierr.WithError(notFound).WithHint("lookup failed").Mark(ierr.ErrDatabase), true},
		{"transient", errors.New("connection reset"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var appErr *temporal.ApplicationError
			got := exportFailure(tt.err)
			if !tt.nonRetryable {
				require.False(t, errors.As(got, &appErr) && appErr.NonRetryable())
				return
			}
			require.ErrorAs(t, got, &appErr)
			require.True(t, appErr.NonRetryable())
		})
	}
}

func TestExportFailure_ViewDeletedKeepsSafeMessage(t *testing.T) {
	notFound := ierr.NewError("view not found").Mark(ierr.ErrNotFound)
	err := exportFailure(fmt.Errorf("%w: %w", syncExport.ErrViewDeleted, notFound))

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.True(t, appErr.NonRetryable())
	require.Equal(t, ErrTypeViewDeleted, appErr.Type())
	require.Equal(t, syncExport.ViewDeletedMessage, appErr.Message())
}

func TestExportData_NilReportRunnerIsNonRetryable(t *testing.T) {
	a := &ExportActivity{logger: logger.NewNoopLogger()}
	_, err := a.ExportData(context.Background(), ExportDataInput{
		EntityType:   types.ScheduledTaskEntityTypeReport,
		TenantID:     "t",
		EnvID:        "e",
		ManagedCopy:  true,
		JobConfig:    &types.S3JobConfig{},
		SourceConfig: &types.ExportSourceConfig{ReportKey: "invoice_total"},
	})
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.True(t, appErr.NonRetryable())
}

func TestExportData_TagsSpanWithTenantAndEnvironment(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, span := provider.Tracer("test").Start(context.Background(), "temporal.activity.ExportData")

	activity := &ExportActivity{logger: logger.NewNoopLogger()}
	_, err := activity.ExportData(ctx, ExportDataInput{
		EntityType: types.ScheduledTaskEntityTypeUsageAnalytics,
		TenantID:   "tenant_123",
		EnvID:      "env_456",
	})
	require.Error(t, err)
	span.End()

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Subset(t, spans[0].Attributes(), []attribute.KeyValue{
		attribute.String("tenant_id", "tenant_123"),
		attribute.String("environment_id", "env_456"),
	})
}
