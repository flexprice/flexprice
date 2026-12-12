package ent

import (
	"context"

	"github.com/flexprice/flexprice/internal/tracing"
	"github.com/flexprice/flexprice/internal/types"
)

// tracingSvc is wired once at startup via SetTracingService (see
// internal/repository.InitTracing), letting every repository method emit a
// span without threading *tracing.Service through each constructor.
var tracingSvc *tracing.Service

// SetTracingService wires the tracing service used by StartRepositorySpan.
// Must be called once during app startup before any repository method runs.
func SetTracingService(svc *tracing.Service) {
	tracingSvc = svc
}

// StartRepositorySpan creates a span for an Ent/Postgres repository operation.
//
// Gated by FLEXPRICE_OTEL_TRACES_STORAGE_SPANS_ENABLED (same flag as the
// lower-level per-statement Postgres spans). Emitted as a SpanKindClient span
// with db.system=postgresql so it is recognized as a database call by trace
// backends (e.g. SigNoz's Database Calls tab).
func StartRepositorySpan(ctx context.Context, repository, operation string, params map[string]interface{}) *tracing.Span {
	if tracingSvc == nil {
		return nil
	}
	span, _ := tracingSvc.StartRepositorySpan(ctx, "postgresql", repository, operation, params)
	return span
}

// FinishSpan safely finishes a span, handling nil spans.
func FinishSpan(span *tracing.Span) {
	if span == nil {
		return
	}
	span.Finish()
}

// SetSpanError marks a span as failed and adds error information.
func SetSpanError(span *tracing.Span, err error) {
	span.SetStatusError(err)
}

// SetSpanSuccess marks a span as successful.
func SetSpanSuccess(span *tracing.Span) {
	span.SetStatusOK()
}

// endRepositorySpan marks the span failed when err is set, else successful, and finishes it. Deferred with a named
// error result, it covers every return of a method.
func endRepositorySpan(span *tracing.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		SetSpanError(span, err)
	} else {
		SetSpanSuccess(span)
	}
	FinishSpan(span)
}

// afterCommit runs fn once the surrounding transaction commits, or now when there is none.
func afterCommit(ctx context.Context, fn func()) {
	if !types.RegisterPostCommit(ctx, fn) {
		fn()
	}
}
