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

## Billed lines and displayed rows

A charge is billed as one line item per price version and charge period, or per price version when the subscription's `line_item_grouping` merges its periods, so a price change adds lines. Customers see one row per charge instead: `InvoiceResponse.grouped_line_items`, computed on read in `internal/ee/service/invoice_line_item_grouping.go` and used by the PDF, the invoice emails and the portal. Nothing is stored. The field is absent when nothing combines or a lookup fails: show `line_items` then.

- Usage combines by meter, fixed charges by root price, within one subscription and its plan, add-on or own contract prices. Subscription line items play no part. When several charges on one meter bill the same days, each combines by root price instead.
- Amounts, quantities, discounts, prepaid credits and entitlement quantities are summed. A row whose lines have different prices, or fixed amounts prorated differently, has no `price_id`; label `amount / quantity` as an average there, since nobody was charged that rate. Its period runs from the first line's start to the last line's end, including any stretch between them that billed nothing.
- These stay as billed: lines of one charge whose periods overlap, meters that do not add up over time (latest, average, distinct count, and a peak unless it is summed over buckets of one size), commitment and instalment lines, credits, the separate lines a mid-period change adds for proration, and lines that name no catalogue charge, such as those on a one-off invoice. A one-time price charged twice does combine. Overage combines apart from normal usage.
- Rows and `line_items` are returned by name, then period start. The PDF puts ungrouped rows first, then each price group's rows under its heading. A one-off invoice keeps the order its lines were added in, on its PDF too; editing a line replaces it, so it moves to the end.
- `line_items` stay the record. Credit notes, line edits, revenue recognition, webhooks and provider syncs read those.
- A stored PDF keeps the rows it was rendered with.
- The subscription's `line_item_grouping` is separate: it decides how many lines are stored for a charge shorter than the billing period, not what is displayed.

Temporal integration points noted in hotspots: **`internal/api/v1/invoice`** directly references global Temporal service at certain operations.

## Modules touched

- `internal/ee/service/invoice.go` (dominant orchestrator)
- `internal/api/v1/invoice.go`
- `internal/domain/invoice/**`
- `internal/repository/ent` invoice + line item repositories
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

`invoice_status` (`types.InvoiceStatus`) and `payment_status` (`types.PaymentStatus`) move separately. There is no "open" or "paid" invoice status.

```
DRAFT ↔ SKIPPED                      compute finds nothing to bill; a later compute can reopen it
DRAFT → FINALIZED                    one-way
DRAFT / SKIPPED / FINALIZED → VOIDED one-way; value the customer already paid is refunded
```

Paid means `payment_status` is `SUCCEEDED` or `OVERPAID`. It does not mean finalized: a draft can be marked paid too. Credit notes never change `invoice_status`, and a draft credit note changes nothing on the invoice. Once finalized:

- A **refund** credit note raises the refunded amount and sets `payment_status` to `PARTIALLY_REFUNDED` or `REFUNDED`.
- An **adjustment** credit note raises the adjustment amount, which lowers the amount due and the amount remaining. It sets `payment_status` to `SUCCEEDED` only when nothing is left to pay, and leaves the refunded amount alone.

## Related flows

- [billing.md](billing.md)
- [webhook-processing.md](webhook-processing.md)
