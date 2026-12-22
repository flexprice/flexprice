package tracing

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/types"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Every span started from a tenant-scoped context carries tenant_id, the same key logs use,
// and the context tenant wins over a tenant_id passed in params.
func TestSpansCarryTenantID(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	s := &Service{
		cfg: &config.Configuration{Otel: config.OtelConfig{Traces: config.OtelTracesConfig{
			StorageSpansEnabled: true, StorageSpansSampleRate: 1,
		}}},
		tracer:         sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test"),
		tracingEnabled: true,
	}
	ctx := types.SetTenantID(context.Background(), "tenant_1")

	params := map[string]interface{}{"tenant_id": "stale"}

	sp, _ := s.StartRepositorySpan(ctx, "postgresql", "price", "list", params)
	sp.Finish()
	sp, _ = s.StartMonitoringSpan(ctx, "check", params)
	sp.Finish()
	sp, _ = s.StartSvixSpan(ctx, "send", params)
	sp.Finish()

	ended := rec.Ended()
	if len(ended) != 3 {
		t.Fatalf("got %d spans, want 3", len(ended))
	}
	for _, span := range ended {
		found := false
		for _, kv := range span.Attributes() {
			if kv.Key == "tenant_id" && kv.Value.AsString() == "tenant_1" {
				found = true
			}
		}
		if !found {
			t.Errorf("span %q has no tenant_id=tenant_1", span.Name())
		}
	}
}
