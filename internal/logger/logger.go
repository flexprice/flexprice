package logger

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/spanerr"
	"github.com/flexprice/flexprice/internal/types"
	"go.opentelemetry.io/contrib/bridges/otelzap"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Logger wraps zap.SugaredLogger to provide logging functionality.
//
// Outputs:
//   - stdout (zap JSON encoder)
//   - OTLP logs (optional, via OtelEnabled config; goes to SigNoz / any OTLP backend)
//
// Trace-log correlation: call WithContext(ctx) / Ctx(ctx) to bind a request
// context. This injects trace_id and span_id as string fields (visible in stdout
// and OTLP attributes) AND sets the OTLP log record-level TraceId/SpanId fields
// via the otelzap bridge so SigNoz can link logs to their trace in the Span
// Details "Logs" tab. Error capture into Sentry is NOT done here —
// callers use tracing.Service.CaptureException explicitly.
type Logger struct {
	*zap.SugaredLogger
	otelLogProvider *sdklog.LoggerProvider
	// captureExceptions enables auto-recording error-level logs as OTel
	// exception span events (SigNoz Exceptions tab). Mirrors
	// otel.traces.capture_exceptions; see logErrorToSpan.
	captureExceptions bool
	providerCalls     bool
	// ctxBound is true once WithContext has wrapped the core with otelCtxCore.
	// Guards against repeated WithContext calls accumulating nested wrappers,
	// which would append multiple _span_ctx fields on every Write.
	ctxBound bool
}

// ---------------------------------------------------------------------------
// Trace-log correlation helpers
// ---------------------------------------------------------------------------

// otelCtxCore wraps a zapcore.Core and injects the request context into every
// Write call. The otelzap bridge detects context.Context values in fields and
// extracts the active span's TraceId/SpanId into the OTLP log record's
// record-level fields (not attributes). Without this, SigNoz cannot auto-link
// logs to their trace in the Span Details "Logs" tab.
//
// The context is wrapped in noopJSONContext so the stdout JSON encoder emits
// "_span_ctx":null rather than attempting to reflect-encode the context.
// The otelzap bridge removes the field from OTLP attributes after extraction,
// so OTLP log records are clean.
type otelCtxCore struct {
	zapcore.Core
	ctx context.Context
}

func (c *otelCtxCore) Enabled(level zapcore.Level) bool {
	return c.Core.Enabled(level)
}

func (c *otelCtxCore) With(fields []zapcore.Field) zapcore.Core {
	return &otelCtxCore{Core: c.Core.With(fields), ctx: c.ctx}
}

func (c *otelCtxCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	// Append the span context field last so otelzap can extract TraceId/SpanId.
	// noopJSONContext satisfies context.Context (detected by otelzap) and
	// marshals to null so stdout JSON output is not polluted with raw Go context values.
	return c.Core.Write(entry, append(fields, zap.Any("_span_ctx", noopJSONContext{c.ctx})))
}

// Check adds otelCtxCore itself to the CheckedEntry instead of delegating to the
// inner core directly. This is critical: if we delegate (c.Core.Check), the inner
// tee adds its own constituent cores (jsonCore, otelTeeCore) to the CE. Their Write
// methods are then called WITHOUT going through otelCtxCore.Write — so _span_ctx
// is never injected and the OTLP log record never gets TraceId/SpanId set.
// By adding ourselves (ce.AddCore(entry, c)), ce.Write calls our Write, which
// appends _span_ctx and then calls c.Core.Write for all inner cores.
func (c *otelCtxCore) Check(entry zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Core.Enabled(entry.Level) {
		return ce.AddCore(entry, c)
	}
	return ce
}

// noopJSONContext embeds context.Context so otelzap detects it via type assertion,
// but marshals to JSON null so stdout logs don't contain a raw context dump.
type noopJSONContext struct{ context.Context }

func (noopJSONContext) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// NewLogger creates and returns a new Logger instance
func NewLogger(cfg *config.Configuration) (*Logger, error) {
	config := zap.NewProductionConfig()

	if cfg.Logging.DBLevel == types.LogLevelDebug {
		config = zap.NewDevelopmentConfig()
	}

	// Apply the configured log level (debug/info/warn/error) to the zap logger.
	// zap's AtomicLevel.UnmarshalText understands standard level strings.
	if err := config.Level.UnmarshalText([]byte(cfg.Logging.Level)); err != nil {
		// Fallback to info if the level string is invalid
		config.Level = zap.NewAtomicLevelAt(zapcore.InfoLevel)
	}

	config.EncoderConfig.TimeKey = "timestamp"
	config.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder

	// Disable stack traces for warnings to reduce log noise
	config.DisableStacktrace = true

	zapLogger, err := config.Build()
	if err != nil {
		return nil, err
	}

	// Initialize OpenTelemetry log exporter (for any OTLP backend). Reads the
	// unified otel.logs.* config first; falls back to legacy logging.otel_*
	// fields (deprecated) so existing deployments keep working.
	logsCfg, headers, legacy := resolveOtelLogsConfig(cfg)
	var otelLogProvider *sdklog.LoggerProvider
	if logsCfg.Enabled && logsCfg.Endpoint != "" {
		if legacy {
			zapLogger.Sugar().Warn("DEPRECATED: configure OTel log export under `otel.logs.*` instead of `logging.otel_*`; legacy keys will be removed in a future release")
		}
		otelLogProvider, err = newOtelLogProvider(context.Background(), cfg, logsCfg, headers)
		if err != nil {
			zapLogger.Sugar().Warnf("Failed to initialize OTel log exporter: %v, falling back to stdout only", err)
			otelLogProvider = nil
		} else {
			zapLogger.Sugar().Infof("OTel log exporter initialized (endpoint: %s, protocol: %s, header_count: %d)", logsCfg.Endpoint, logsCfg.Protocol, len(headers))
		}
		if cfg.Logging.OtelDebug {
			// Route otel SDK internal errors (e.g. failed exports, auth errors) to zap so they appear in logs.
			otel.SetErrorHandler(otel.ErrorHandlerFunc(func(e error) {
				zapLogger.Sugar().Errorf("OTel export error: %v", e)
			}))
		}
	}

	// Build the final zap logger, optionally tee-ing into the otelzap bridge.
	// zapcore.NewTee's Enabled() is true if ANY core enables the level. The otelzap
	// core delegates to OTel Logger.Enabled(), which (with the SDK batch processor)
	// accepts all severities, so Debug would still flow to OTLP when the main core
	// is gated to Info. Wrap the otel core with the same LevelEnabler as the
	// preset logger so OTLP respects logging.level.
	finalLogger := zapLogger
	if otelLogProvider != nil {
		otelCore := otelzap.NewCore(cfg.Otel.ResolveServiceName(cfg), otelzap.WithLoggerProvider(otelLogProvider))
		otelTeeCore, incrErr := zapcore.NewIncreaseLevelCore(otelCore, config.Level)
		if incrErr != nil {
			return nil, incrErr
		}
		finalLogger = zap.New(zapcore.NewTee(zapLogger.Core(), otelTeeCore), zap.WithCaller(true))
	}

	// With OTLP, identity lives on the resource (logResourceAttrs); per-line copies
	// duplicate the keys. Stdout-only logs have no resource, so they keep them.
	sugar := finalLogger.Sugar()
	if otelLogProvider == nil {
		sugar = sugar.With(identityFields(cfg)...)
	}

	return &Logger{
		SugaredLogger:     sugar,
		otelLogProvider:   otelLogProvider,
		captureExceptions: cfg.Otel.Enabled && cfg.Otel.Traces.Enabled && cfg.Otel.Traces.CaptureExceptions,
		providerCalls:     cfg.Logging.ProviderCallsEnabled,
	}, nil
}

// NewNoopLogger returns a logger that discards all output. For use in tests only.
func NewNoopLogger() *Logger {
	return &Logger{SugaredLogger: zap.NewNop().Sugar()}
}

// NewFromSugared creates a Logger from an existing SugaredLogger. For use in tests only.
func NewFromSugared(s *zap.SugaredLogger) *Logger {
	return &Logger{SugaredLogger: s, providerCalls: true}
}

// ProviderCallsEnabled reports whether provider calls are logged.
func (l *Logger) ProviderCallsEnabled() bool {
	return l != nil && l.providerCalls
}

// resolveOtelLogsConfig picks the active log-export settings. Precedence:
//  1. otel.enabled && otel.logs.* (unified config)
//  2. logging.otel_* (legacy)
//
// The bool return is true when the legacy path supplied the values; the caller
// uses it to print a deprecation warning.
func resolveOtelLogsConfig(cfg *config.Configuration) (config.OtelLogsConfig, map[string]string, bool) {
	if cfg.Otel.Enabled && cfg.Otel.Logs.Enabled && cfg.Otel.Logs.Endpoint != "" {
		logs := cfg.Otel.Logs
		// Always normalize through ResolveProtocol so values like "http/protobuf"
		// collapse to the canonical "http" transport. Without this, an exact
		// `logsCfg.Protocol == "http"` check below would miss "http/protobuf" and
		// silently fall back to the gRPC exporter (404 against an HTTP endpoint).
		logs.Protocol = cfg.Otel.ResolveProtocol(logs.Protocol)
		headers := cfg.Otel.ResolveHeaders(logs.MergedHeaders())
		return logs, headers, false
	}

	// Legacy fallback
	if cfg.Logging.OtelEnabled && cfg.Logging.OtelEndpoint != "" {
		legacyHeaders := map[string]string{}
		if cfg.Logging.OtelAuthHeader != "" && cfg.Logging.OtelAuthValue != "" {
			legacyHeaders[cfg.Logging.OtelAuthHeader] = cfg.Logging.OtelAuthValue
		}
		protocol := cfg.Logging.OtelProtocol
		if protocol == "" {
			protocol = "grpc"
		}
		return config.OtelLogsConfig{
			Enabled:  true,
			Endpoint: cfg.Logging.OtelEndpoint,
			Protocol: protocol,
			Headers:  legacyHeaders,
		}, legacyHeaders, true
	}

	return config.OtelLogsConfig{}, nil, false
}

// logResourceAttrs builds service.name, deployment.environment, and cloud.region.
// logResource orders options like the trace and metric resources: env merges over
// our attrs, then service.name is pinned so OTEL_SERVICE_NAME cannot override it.
// A partial resource (bad OTEL_RESOURCE_ATTRIBUTES entry) is still used.
func logResource(ctx context.Context, cfg *config.Configuration) (*resource.Resource, error) {
	res, err := resource.New(ctx,
		resource.WithAttributes(logResourceAttrs(cfg)...),
		resource.WithFromEnv(),
		resource.WithAttributes(semconv.ServiceName(cfg.Otel.ResolveServiceName(cfg))),
	)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, err
	}
	return res, nil
}

func identityFields(cfg *config.Configuration) []interface{} {
	fields := []interface{}{"service.name", cfg.Otel.ResolveServiceName(cfg)}
	if cfg.Logging.Environment != "" {
		fields = append(fields, "deployment.environment", cfg.Logging.Environment)
	}
	if cfg.Logging.Region != "" {
		fields = append(fields, "cloud.region", cfg.Logging.Region)
	}
	return fields
}

func logResourceAttrs(cfg *config.Configuration) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(cfg.Otel.ResolveServiceName(cfg)),
	}
	if cfg.Logging.Environment != "" {
		attrs = append(attrs,
			semconv.DeploymentEnvironmentName(cfg.Logging.Environment),
			// SigNoz usage meter reads the legacy key.
			attribute.String("deployment.environment", cfg.Logging.Environment),
		)
	}
	if cfg.Logging.Region != "" {
		attrs = append(attrs, semconv.CloudRegion(cfg.Logging.Region))
	}
	return attrs
}

// newOtelLogProvider builds a sdklog.LoggerProvider that exports via OTLP (gRPC or HTTP).
func newOtelLogProvider(ctx context.Context, cfg *config.Configuration, logsCfg config.OtelLogsConfig, headers map[string]string) (*sdklog.LoggerProvider, error) {
	// Insecure is shared across signals at the top-level (rare to need TLS for
	// one signal but not another — usually both go to the same network zone).
	insecure := cfg.Otel.Insecure || cfg.Logging.OtelInsecure

	var exporter sdklog.Exporter
	var err error

	endpointIsURL := strings.HasPrefix(logsCfg.Endpoint, "http://") || strings.HasPrefix(logsCfg.Endpoint, "https://")

	if strings.HasPrefix(logsCfg.Protocol, "http") {
		httpOpts := []otlploghttp.Option{}
		if endpointIsURL {
			httpOpts = append(httpOpts, otlploghttp.WithEndpointURL(logsCfg.Endpoint))
		} else {
			httpOpts = append(httpOpts, otlploghttp.WithEndpoint(logsCfg.Endpoint))
		}
		if insecure {
			httpOpts = append(httpOpts, otlploghttp.WithInsecure())
		}
		if len(headers) > 0 {
			httpOpts = append(httpOpts, otlploghttp.WithHeaders(headers))
		}
		exporter, err = otlploghttp.New(ctx, httpOpts...)
	} else {
		// default: grpc
		grpcOpts := []otlploggrpc.Option{}
		if endpointIsURL {
			grpcOpts = append(grpcOpts, otlploggrpc.WithEndpointURL(logsCfg.Endpoint))
		} else {
			grpcOpts = append(grpcOpts, otlploggrpc.WithEndpoint(logsCfg.Endpoint))
		}
		if insecure {
			grpcOpts = append(grpcOpts, otlploggrpc.WithInsecure())
		}
		if len(headers) > 0 {
			grpcOpts = append(grpcOpts, otlploggrpc.WithHeaders(headers))
		}
		exporter, err = otlploggrpc.New(ctx, grpcOpts...)
	}
	if err != nil {
		return nil, err
	}

	res, err := logResource(ctx, cfg)
	if err != nil {
		return nil, err
	}

	// OtelDebug: synchronous processor exports immediately — use to confirm delivery without waiting for batch timer.
	var processor sdklog.Processor
	if cfg.Logging.OtelDebug {
		processor = sdklog.NewSimpleProcessor(exporter)
	} else {
		processor = sdklog.NewBatchProcessor(exporter)
	}

	provider := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(processor),
		sdklog.WithResource(res),
	)
	return provider, nil
}

// Shutdown flushes and closes the OTel log provider. Call this on application exit.
func (l *Logger) Shutdown(ctx context.Context) {
	if l.otelLogProvider != nil {
		_ = l.otelLogProvider.Shutdown(ctx)
	}
}

// OtelLogProvider returns the underlying OTel LoggerProvider (e.g. to register as global).
func (l *Logger) OtelLogProvider() otellog.LoggerProvider {
	return l.otelLogProvider
}

// ---------------------------------------------------------------------------
// Context binding
// ---------------------------------------------------------------------------

// WithContext binds request-scoped fields and (if present) the active OTel
// span's trace_id / span_id so logs correlate to traces in SigNoz.
//
// Two correlation mechanisms are applied:
//  1. trace_id / span_id are injected as string fields — visible in stdout JSON
//     and as OTLP log attributes for human-readable inspection.
//  2. The context is injected via otelCtxCore so the otelzap bridge sets the
//     OTLP log record's record-level TraceId and SpanId fields — these are what
//     SigNoz uses to link logs to their trace in the Span Details "Logs" tab.
func (l *Logger) WithContext(ctx context.Context) *Logger {
	// Guard against nil ctx: noopJSONContext embeds context.Context as an
	// interface, so noopJSONContext{nil}.Value(...) panics deep in the OTel SDK.
	if ctx == nil {
		ctx = context.Background()
	}

	fields := []interface{}{
		"request_id", types.GetRequestID(ctx),
		"tenant_id", types.GetTenantID(ctx),
		"user_id", types.GetUserID(ctx),
		"environment_id", types.GetEnvironmentID(ctx),
	}
	if isProduction, known := types.IsProductionEnvironment(ctx); known {
		fields = append(fields, "prod_env", isProduction)
	}

	sc := trace.SpanFromContext(ctx).SpanContext()
	if sc.IsValid() {
		fields = append(fields,
			"trace_id", sc.TraceID().String(),
			"span_id", sc.SpanID().String(),
		)
	}

	newSugared := l.SugaredLogger.With(fields...)

	// Inject ctx into the otelzap bridge so it can populate the OTLP log record's
	// record-level TraceId/SpanId (not just string attributes). This enables
	// SigNoz's native trace-log correlation. We do this even for ended spans —
	// the span context (TraceId, SpanId) remains valid after span.End().
	//
	// Guard: only wrap once. Repeated WithContext calls (e.g. middleware chains
	// calling Ctx(ctx) on an already-context-bound logger) would otherwise
	// accumulate nested otelCtxCore layers, producing duplicate _span_ctx fields
	// on every Write. ctxBound is set on the returned Logger to prevent this.
	ctxBound := l.ctxBound
	if sc.IsValid() && !l.ctxBound {
		newSugared = newSugared.WithOptions(zap.WrapCore(func(c zapcore.Core) zapcore.Core {
			return &otelCtxCore{Core: c, ctx: ctx}
		}))
		ctxBound = true
	}

	return &Logger{
		SugaredLogger:     newSugared,
		otelLogProvider:   l.otelLogProvider,
		captureExceptions: l.captureExceptions,
		providerCalls:     l.providerCalls,
		ctxBound:          ctxBound,
	}
}

// Ctx is a short alias for WithContext — use at the top of service methods to
// get a request-scoped logger that carries the correct OTel trace ID:
//
//	log := s.Logger.Ctx(ctx)
//	log.Errorw("failed", "error", err)
func (l *Logger) Ctx(ctx context.Context) *Logger {
	return l.WithContext(ctx)
}

// ---------------------------------------------------------------------------
// ctx-first logging API (preferred)
// ---------------------------------------------------------------------------

// enabled checks core level gating.
func (l *Logger) enabled(level zapcore.Level) bool {
	return l.SugaredLogger.Desugar().Core().Enabled(level)
}

// Debug logs at debug level with auto-bound context fields.
func (l *Logger) Debug(ctx context.Context, msg string, fields ...any) {
	if !l.enabled(zapcore.DebugLevel) {
		return
	}
	l.WithContext(ctx).SugaredLogger.Debugw(msg, fields...)
}

// Info logs at info level with auto-bound context fields.
func (l *Logger) Info(ctx context.Context, msg string, fields ...any) {
	if !l.enabled(zapcore.InfoLevel) {
		return
	}
	l.WithContext(ctx).SugaredLogger.Infow(msg, fields...)
}

// Warn logs at warn level. Only use in bootstrap/startup code.
func (l *Logger) Warn(ctx context.Context, msg string, fields ...any) {
	if !l.enabled(zapcore.WarnLevel) {
		return
	}
	l.WithContext(ctx).SugaredLogger.Warnw(msg, fields...)
}

// Error logs at error level with auto-bound context fields. When OTel exception
// capture is enabled and ctx carries a recording span, the error is also
// recorded as an "exception" span event so it appears in SigNoz's Exceptions tab
// (Sentry-parity auto-capture, near-zero call-site churn).
func (l *Logger) Error(ctx context.Context, msg string, fields ...any) {
	fields = withErrorContext(fields)
	l.WithContext(ctx).SugaredLogger.Errorw(msg, fields...)
	l.logErrorToSpan(ctx, msg, fields...)
}

// withErrorContext appends the hint of a raw "error" field value, which names
// the ids a failure is about. Reportable details are not logged: they may hold
// personal data such as a signup email.
func withErrorContext(fields []any) []any {
	for i := 0; i+1 < len(fields); i += 2 {
		if key, ok := fields[i].(string); !ok || key != "error" {
			continue
		}
		err, ok := fields[i+1].(error)
		if !ok || err == nil {
			return fields
		}

		extra := errorContext(err)
		if len(extra) == 0 {
			return fields
		}
		return append(fields[:len(fields):len(fields)], extra...)
	}
	return fields
}

// errorContext returns the error's hint as a log field.
func errorContext(err error) []any {
	hint := ierr.Hint(err)
	if hint == "" {
		return nil
	}
	return []any{"error_hint", hint}
}

// logErrorToSpan records an error-level log as an OTel exception span event.
// It derives exception.type / exception.message from the structured "error" and
// "error_type" fields the codebase already emits via logger.Err(err); the field
// value may be a raw error or its string form (both call styles exist). No-op
// when capture is disabled or ctx has no recording span (spanerr handles the
// latter) — spanless errors reach the Exceptions tab via CaptureException.
func (l *Logger) logErrorToSpan(ctx context.Context, msg string, fields ...any) {
	if !l.captureExceptions || ctx == nil {
		return
	}
	errType, message := "", ""
	for i := 0; i+1 < len(fields); i += 2 {
		key, ok := fields[i].(string)
		if !ok {
			continue
		}
		switch key {
		case "error":
			switch v := fields[i+1].(type) {
			case error:
				message = v.Error()
				if errType == "" {
					errType = fmt.Sprintf("%T", v)
				}
			case string:
				message = v
			}
		case "error_type":
			if v, ok := fields[i+1].(string); ok && v != "" {
				errType = v
			}
		}
	}
	if message == "" {
		message = msg
	}
	spanerr.RecordException(ctx, errType, message)
}

// Fatal logs at fatal level then calls os.Exit(1). Use only in cmd/.
func (l *Logger) Fatal(ctx context.Context, msg string, fields ...any) {
	l.WithContext(ctx).SugaredLogger.Fatalw(msg, fields...)
}

// ---------------------------------------------------------------------------
// Legacy w-variants (kept for gradual migration, do not use in new code)
// ---------------------------------------------------------------------------

// Debugw logs at debug level with key-value pairs.
func (l *Logger) Debugw(msg string, keysAndValues ...interface{}) {
	l.SugaredLogger.Debugw(msg, keysAndValues...)
}

// Infow logs at info level with key-value pairs.
func (l *Logger) Infow(msg string, keysAndValues ...interface{}) {
	l.SugaredLogger.Infow(msg, keysAndValues...)
}

// Warnw logs at warn level with key-value pairs.
func (l *Logger) Warnw(msg string, keysAndValues ...interface{}) {
	l.SugaredLogger.Warnw(msg, keysAndValues...)
}

// Errorw logs at error level with key-value pairs.
func (l *Logger) Errorw(msg string, keysAndValues ...interface{}) {
	l.SugaredLogger.Errorw(msg, keysAndValues...)
}

// ---------------------------------------------------------------------------
// Structured field helpers
// ---------------------------------------------------------------------------

// Err produces structured fields for an error. Always use on log.Error calls.
func Err(err error) []any {
	if err == nil {
		return []any{"error", "<nil>", "error_type", "<nil>"}
	}
	fields := []any{"error", err.Error(), "error_type", fmt.Sprintf("%T", err)}
	return append(fields, errorContext(err)...)
}

// Op produces a structured "operation" field. Value should be "<entity>.<verb_past>".
func Op(name string) []any {
	return []any{"operation", name}
}

// Event produces "entity", "action", and "operation" fields.
func Event(entity, action string) []any {
	return []any{"entity", entity, "action", action, "operation", entity + "." + action}
}

// Entity produces an "<entity>_id" field.
func Entity(name, id string) []any {
	return []any{name + "_id", id}
}

// ---------------------------------------------------------------------------
// Framework adapter loggers
// ---------------------------------------------------------------------------

// retryableHTTPLogger adapts our Logger to go-retryablehttp's logging interface
type retryableHTTPLogger struct {
	logger *Logger
}

// GetRetryableHTTPLogger returns a retryable HTTP client-compatible logger
func (l *Logger) GetRetryableHTTPLogger() *retryableHTTPLogger {
	return &retryableHTTPLogger{logger: l}
}

// Printf implements the Logger interface for go-retryablehttp
func (r *retryableHTTPLogger) Printf(format string, v ...interface{}) {
	r.logger.Info(context.Background(), fmt.Sprintf(format, v...))
}

// GetEntLogger returns an ent-compatible logger function bound to the given ctx.
func (l *Logger) GetEntLogger(ctx context.Context) func(...any) {
	return func(args ...any) {
		if len(args) == 0 {
			return
		}
		if len(args) == 1 {
			if query, ok := args[0].(string); ok {
				l.Debug(ctx, "ent_query", "query", query)
				return
			}
		}
		l.Debug(ctx, "ent_query", "query", fmt.Sprint(args...))
	}
}

// ginLogger adapts our Logger to gin's logging interface
type ginLogger struct {
	logger *Logger
}

// GetGinLogger returns a gin-compatible logger
func (l *Logger) GetGinLogger() *ginLogger {
	return &ginLogger{logger: l}
}

// Write implements the io.Writer interface for gin
func (g *ginLogger) Write(p []byte) (n int, err error) {
	g.logger.Info(context.Background(), string(p))
	return len(p), nil
}
