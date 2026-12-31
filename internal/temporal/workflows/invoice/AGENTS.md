---
layer: temporal/workflows/invoice
owns:
  - "internal/temporal/workflows/invoice/**"
---

# Temporal — Invoice Workflows

> Long-running, retryable invoice processing. Idempotency is the north star here.

## Purpose
Wraps invoice operations that must be durable, retryable, and observable: compute, finalize, void and replace, attempt payment. Temporal guarantees at-least-once execution; workflows must therefore be idempotent.

## Patterns to follow
- Workflow functions are thin orchestrators — call activities, not service methods directly.
- Activities in `internal/temporal/activities/` carry the actual logic; workflows compose them.
- Activity retries configured via `workflow.ActivityOptions` — always set `StartToCloseTimeout` and `RetryPolicy`.
- Pass only serializable types (no interfaces, no unexported fields) as workflow inputs.
- Use `workflow.GetLogger(ctx)` for logging inside workflows (not the app logger).

## Invariants (must hold)
- All activities MUST be idempotent — Temporal will retry them on failure.
- Workflow inputs and outputs must be JSON-serializable.
- Register every new workflow + activity in `internal/temporal/registration.go`.
- Never call `internal/ee/service` directly from a workflow function — always via activity.

## Common pitfalls
- Recalculate voids the original before it creates the replacement. A retry must accept an already voided invoice, and a failed run can leave a replacement draft that the original does not link to.
- Side effects (random values, timestamps) must use `workflow.Now(ctx)` and `workflow.SideEffect()` — not `time.Now()`.
- Non-deterministic code in workflow functions breaks replay. All branching must be deterministic on the same history.
- Workflow versioning: use `workflow.GetVersion()` when changing workflow logic to preserve running instances.

## Related layers
- `internal/temporal/activities/` — activity implementations called by these workflows
- `internal/temporal/registration.go` — registration of all workflows/activities
