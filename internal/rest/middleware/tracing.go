package middleware

import (
	"net/http"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/spanerr"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// TracingMiddleware is the HTTP tracing middleware. It uses otelgin to create a
// span per request (exported to SigNoz / any OTLP backend). Panic recovery is
// handled separately by OtelRecoveryMiddleware (records the panic as an
// exception span event) plus gin's own recovery as the outermost safety net.
func TracingMiddleware(cfg *config.Configuration) []gin.HandlerFunc {
	handlers := []gin.HandlerFunc{}

	if cfg.Otel.Enabled && cfg.Otel.Traces.Enabled {
		handlers = append(handlers, otelgin.Middleware(
			cfg.Otel.ResolveServiceName(cfg),
			otelgin.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/health" }),
		))
	}

	return handlers
}

// OtelRecoveryMiddleware records a panicking request as an OTel "exception" span
// event (with the unwinding stacktrace) on the active span before re-panicking
// so gin's outer recovery middleware writes the 500 and logs it. Mount it AFTER
// TracingMiddleware so otelgin's span is present in the request context when the
// panic unwinds through this deferred handler.
func OtelRecoveryMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				spanerr.RecordPanic(c.Request.Context(), r)
				panic(r) // re-panic: gin's outer Recovery writes 500 + logs
			}
		}()
		c.Next()
	}
}

// Gin context keys used to propagate OTel trace context from SpanEnrichmentMiddleware
// to LoggingMiddleware. otelgin's deferred context-restore fires between the two
// post-phases, so we stash the span IDs and the pre-restore request context here.
const (
	ginKeyTraceID = "_otel_trace_id"
	ginKeySpanID  = "_otel_span_id"
	ginKeySpanCtx = "_otel_span_ctx" // full context.Context with active span
)

// SpanEnrichmentMiddleware runs after otelgin (registered LoggingMW, otelgin, this).
// Pre: stamps request_id on the span. Post: stashes trace/span IDs and the span
// context in gin keys before otelgin restores the context, so LoggingMiddleware
// can link logs to the trace. otelgin already sets 5xx status and records errors.
func SpanEnrichmentMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		span := trace.SpanFromContext(ctx)

		// Pre-request: attach request_id to the span for cross-signal searching.
		if span.SpanContext().IsValid() {
			if rid := types.GetRequestID(ctx); rid != "" {
				span.SetAttributes(attribute.String("request_id", rid))
			}
		}

		// Seed a per-request exception dedup scope so an error that is both
		// logged (auto-capture) and explicitly captured within this request
		// produces a single exception span event rather than two.
		c.Request = c.Request.WithContext(spanerr.WithDedup(ctx))

		c.Next()

		// Post-request: the span is still in c.Request.Context() here because
		// otelgin's deferred restore hasn't fired yet (it fires when otelgin's
		// function returns, which is after our post-phase completes).
		sc := trace.SpanFromContext(c.Request.Context()).SpanContext()
		if sc.IsValid() {
			// otelgin's restore drops the span from the request context; LoggingMiddleware
			// reads these keys to set trace_id/span_id on the log record.
			c.Set(ginKeyTraceID, sc.TraceID().String())
			c.Set(ginKeySpanID, sc.SpanID().String())
			c.Set(ginKeySpanCtx, c.Request.Context()) // save ctx BEFORE otelgin restores it
		}

		// No SetStatus/RecordError here: otelgin already does both, and repeating
		// them would double the span events.
	}
}

// TenantContextMiddleware enriches the active OTel span with tenant_id,
// environment_id, user_id, and prod_env. Mount this after AuthenticateMiddleware
// and EnvAccessMiddleware so the request context already has these set.
func TenantContextMiddleware(c *gin.Context) {
	ctx := c.Request.Context()

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	// Attach tenant / user attributes to the OTel span.
	// Note: request_id is intentionally omitted here — SpanEnrichmentMiddleware
	// (which runs on all routes, including unauthenticated ones) already sets it in
	// its pre-phase, before this middleware runs.
	if span := trace.SpanFromContext(ctx); span != nil && span.SpanContext().IsValid() {
		attrs := make([]attribute.KeyValue, 0, 4)
		if tenantID != "" {
			attrs = append(attrs, attribute.String("tenant_id", tenantID))
		}
		if environmentID != "" {
			attrs = append(attrs, attribute.String("environment_id", environmentID))
		}
		if userID != "" {
			attrs = append(attrs, attribute.String("user_id", userID))
		}
		if isProduction, known := types.IsProductionEnvironment(ctx); known {
			attrs = append(attrs, attribute.Bool("prod_env", isProduction))
		}
		if len(attrs) > 0 {
			span.SetAttributes(attrs...)
		}
	}

	c.Next()
}
