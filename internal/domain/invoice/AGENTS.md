---
layer: domain/invoice
owns:
  - "internal/domain/invoice/**"
---

# Domain — Invoice Layer

> What a senior needs before touching this directory.

## Purpose
Core invoice models, repository interface, and domain logic. Ent is imported only by the `FromEnt` mappers.

## Key files
| File | Role |
|---|---|
| `model.go` | `Invoice` struct, issue date rule (`IssueDateFor`), custom currency capture and restore |
| `repository.go` | `Repository` interface — the contract the repo layer must satisfy |
| `line_item.go` | `InvoiceLineItem` model |
| `line_item_repository.go` | `LineItemRepository` interface |
| `revenue.go` | Net and tax amounts per line, and the row types revenue reports read |
| `sequence.go` | Invoice number sequence logic |

## Patterns to follow
- **No DB calls here.** Domain models are plain structs. Repository interface methods only.
- All monetary amounts: `decimal.Decimal` (never `float64`).
- `types.InvoiceStatus` is `DRAFT`, `SKIPPED`, `FINALIZED` or `VOIDED`. Paid is `PaymentStatus`, a separate field. Transitions: `docs/FLOWS/invoice-lifecycle.md`.
- `tenant_id` + `environment_id` are on the `Invoice` struct — do not omit from any new model.

## Invariants (must hold)
- Repository interface changes require coordinated update to `internal/repository/` implementation.
- No imports of `internal/ee/service/`, `internal/api/`, or any infrastructure package.
- Adding a field to `Invoice` struct → also update `ent/schema/invoice.go`, `FromEnt`, the repository's create and update, and `internal/testutil/inmemory_invoice_store.go`. The schema change ships in its own PR. Then follow "A new field" in `docs/map/billing/invoice.md`, which lists the copies outside this directory.

## Common pitfalls
- Forgetting `SubscriptionCustomerID` vs `CustomerID` distinction: subscription invoices may use a different invoicing customer.
- Decimal precision: use `decimal.NewFromString()` not float literals.

## Related layers
- `internal/ee/service/invoice.go` — business orchestration consuming this interface
- `internal/repository/` — `InvoiceRepository` implementation (Ent + PostgreSQL)
- `ent/schema/invoice.go` — DB schema (must stay in sync with model.go)
