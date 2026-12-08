package export

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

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
