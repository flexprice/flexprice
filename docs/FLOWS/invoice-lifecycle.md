# Flow: Invoice lifecycle

## Trigger

Manual / API-driven issuance, automated billing schedules, PSP webhooks prompting reconciliation adjustments, Temporal invoice workflows (finalize/sync).

## Execution path

1. **Creation** (`InvoiceService` / `BillingService` pathways) allocates draft invoice scaffold with provisional line metadata.
2. **Line population** merges rated usage snapshots, recurring components, adjustments, promotional credits mapped through repositories (`invoice.Repository`, line item repos).
3. **Review / preview** endpoints (API handlers expose operations—see `internal/api/v1/invoice.go`).
4. **Finalize** transitions invoice to authoritative state; may enqueue **Temporal** workflows observed in registrations under `invoice` activities (sync to QuickBooks/Zoho/etc.).
5. **Payment capture** aligns with PSP state via `payment` domain + integration clients.
6. **Credit notes** reconcile partial reversals referencing original invoice lineage.

## Dates

- **Issue date** is the billing boundary the invoice belongs to (`invoice.IssueDateFor`): period end for cycle, proration, threshold and pause invoices; period start for create, trial, resume and update invoices. Other invoices keep the caller's `issue_date` (top-ups use `effective_date`) or their creation time.
- Drafts get it when created and when their period moves; finalization re-derives it and caps it at `finalized_at`, so it is never in the future. A future `issue_date` is rejected on create.
- **Due date** counts from the issue date. **`finalized_at`** stays the audit time of finalization.
- The `invoice_finalized` journal entry and Stripe's `effective_at` use the issue date.
- **`overdue_at`** is set once by the overdue detector (`InvoiceOverdueDetectorWorkflow`, a Temporal schedule every 15 minutes) when a finalized invoice with a balance first passes its due date. The same transaction writes the `invoice.overdue` system event, which goes out after commit; Dunning runs start from it. Invoices that fell due more than 7 days before the detector saw them are not marked, so a first run never replays old invoices. The read-side `invoice.payment.overdue`, published whenever the customer summary is read, is not a lifecycle event.

Temporal integration points noted in hotspots: **`internal/api/v1/invoice`** directly references global Temporal service at certain operations.

## Modules touched

- `internal/ee/service/invoice.go` (dominant orchestrator)
- `internal/api/v1/invoice.go`
- `internal/domain/invoice/**`
- `internal/repository/ent` invoice + line entities
- `internal/temporal/workflows/invoice*` + correlated activities (`internal/temporal/activities/invoice`)
- PSP-specific sync workflows (QuickBooks/Zoho/etc.)

## Database operations

- PostgreSQL persists canonical invoice numbering sequences (`billingsequence`-related schema) and aggregates.
- ClickHouse incidental reads if analytics overlays requested.

## External systems

Accounting / invoicing PSP sync partners; PDF generation subsystem (`internal/pdf`) + optional object storage (`internal/s3`).

## Netted subscription-update invoices (Paddle)

Plan-change and proration invoices can carry negative unused-time lines while `amount_due` is the
net. Paddle prices cannot be negative, so those credits cannot be sent as their own items.

- Invoice builders set `metadata.collapsed_invoice_display_name` (`types.InvoiceMetadataKeyCollapsedInvoiceDisplayName`).
- Paddle `SyncInvoice` bills `amount_due` as one non-catalog price on the existing catalog product
  when the positive lines do not sum to due, and names that charge with the metadata label.
- The catalog product keeps the line item's own name; only the charge is relabelled.
- Bootstrap `$0` recurring prices in `EnsureSubscriptionSynced` are unrelated and stay catalog prices.

## Async operations

Workflows synchronize external bookkeeping; webhook dispatch after major state changes (`internal/webhook`).

## Failure points

Finalization races, duplicate numbering under concurrency (mitigated via sequence tables but verify transactional boundaries).

External sync partial failures stranded in Temporal (monitor Temporal UI alerts).

Misaligned entitlement vs invoice line derivation under subscription amendments.

## Retry behavior

Temporal activities default policies; PSP operations may have finer-grained backoff.

Poison/partial commit prevention requires explicit compensation patterns implemented per workflow branch.

## State transitions

Consult `internal/types` + invoice domain enums; typical arcs:

```
draft → open/pending_payment → paid
draft → void
paid → refunded / credited (via credit notes)
```

## Related flows

- [billing.md](billing.md)
- [webhook-processing.md](webhook-processing.md)
