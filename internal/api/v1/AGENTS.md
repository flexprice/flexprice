---
layer: api/v1
owns:
  - "internal/api/v1/**"
---

# API Layer — v1 Handlers

> HTTP only. No business logic. Parse → validate → delegate → respond.

## Purpose
Gin HTTP handlers: deserialize requests, validate input, call service layer, serialize responses. Nothing else.

## Patterns to follow
- Extract body: `c.ShouldBindJSON(&req)` → return 400 on error.
- Extract path params: `c.Param("id")`.
- Call service: `h.invoiceService.SomeMethod(ctx, ...)`.
- On error: `c.Error(err); return` — the error middleware renders it. Wrap bind errors with `ierr.WithError(err).WithHint(...).Mark(ierr.ErrValidation)`. Never put `err.Error()` in a response body.
- On success: `c.JSON(http.StatusOK, response)`.
- Swagger annotations required on every handler; include `@x-scope` for non-default scopes.

## Invariants (must hold)
- Zero business logic in handlers. If you find yourself computing totals or applying discounts here, stop and move to service layer.
- No direct DB / repository calls from handlers.
- Every new route registered in `internal/api/router.go` and annotated for Swagger.
- Auth middleware already applied at router level — do not re-implement auth in handlers.
- Public API contract changes (DTOs in `internal/api/dto/`, route/handler signatures, and regenerated Swagger in `docs/swagger/`) ship in a separate contract-only PR without business-logic or repository implementation, and require human review (not auto-approved).

## Common pitfalls
- `GetPreviewInvoice` is a POST but read-only — must carry `@x-scope "read"` to avoid MCP treating it as a write.
- One-way actions, such as finalizing or voiding an invoice, must carry `@x-scope "delete"` so MCP clients treat them as destructive.
- The two recalculate routes do different things. `POST /invoices/:id/recalculate` voids a subscription invoice, unless it is already voided, and creates a replacement in a Temporal workflow. If the replacement fails, the original stays voided. `POST /invoices/:id/recalculate-v2` recomputes a draft in place and finalizes it unless `finalize=false`.
- `POST /invoices/:id/compute` returns 202 with a workflow id, or 200 with the invoice when `sync=true` or the process has no Temporal service. If Temporal is set up but the workflow cannot start, it returns the error.
- Don't log sensitive fields (PII, amounts) at DEBUG level without redaction.

## Related layers
- `internal/ee/service/invoice.go` — all logic delegated here
- `internal/api/router.go` — route registration
