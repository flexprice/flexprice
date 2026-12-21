package tracing

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/types"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Every span started from a tenant-scoped context carries tenant_id, the same key logs use.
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

	sp, _ := s.StartRepositorySpan(ctx, "postgresql", "price", "list", nil)
	sp.Finish()
	sp, _ = s.StartMonitoringSpan(ctx, "check", nil)
	sp.Finish()

	ended := rec.Ended()
	if len(ended) != 2 {
		t.Fatalf("got %d spans, want 2", len(ended))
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
