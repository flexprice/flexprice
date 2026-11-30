package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestTracingMiddleware_SkipsHealth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	cfg := &config.Configuration{}
	cfg.Otel.Enabled = true
	cfg.Otel.Traces.Enabled = true
	cfg.Otel.ServiceName = "test"

	r := gin.New()
	r.Use(TracingMiddleware(cfg)...)
	r.GET("/health", func(c *gin.Context) { c.String(http.StatusOK, "health-ok") })
	r.GET("/v1/ping", func(c *gin.Context) { c.String(http.StatusOK, "ping-ok") })

	for p, body := range map[string]string{"/health": "health-ok", "/v1/ping": "ping-ok"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, body, w.Body.String())
	}

	ended := rec.Ended()
	assert.Len(t, ended, 1)
	assert.Contains(t, ended[0].Name(), "/v1/ping")
}

func TestTenantContextMiddleware_ProductionEnvAttribute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name    string
		envType types.EnvironmentType
		want    bool
		wantSet bool
	}{
		{name: "production", envType: types.EnvironmentProduction, want: true, wantSet: true},
		{name: "development", envType: types.EnvironmentDevelopment, want: false, wantSet: true},
		{name: "unknown", envType: "", wantSet: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))

			r := gin.New()
			r.Use(func(c *gin.Context) {
				ctx, span := tp.Tracer("test").Start(c.Request.Context(), "req")
				defer span.End()
				ctx = types.SetEnvironmentID(ctx, "env_1")
				if tc.envType != "" {
					ctx = types.SetEnvironmentType(ctx, tc.envType)
				}
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			})
			r.Use(TenantContextMiddleware)
			r.GET("/v1/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/ping", nil))

			ended := rec.Ended()
			require.Len(t, ended, 1)
			var got attribute.Value
			var found bool
			for _, kv := range ended[0].Attributes() {
				if kv.Key == "app.production_env" {
					got, found = kv.Value, true
				}
			}
			assert.Equal(t, tc.wantSet, found)
			if tc.wantSet {
				assert.Equal(t, tc.want, got.AsBool())
			}
		})
	}
}
