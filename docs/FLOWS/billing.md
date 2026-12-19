# Flow: Billing

## Trigger

Billing is **scheduled and event-driven**:

- **Temporal schedules** instantiated at worker startup (`EnsureSchedules`).
- Cron-style HTTP stubs under **`/v1/cron/...`** (documented as secondary to Temporal automation).
- State transitions originating from **`SubscriptionService`** / **`BillingService`** as subscription periods advance, usage aggregates finalize, coupons apply, commitments accrue.

## Execution path (conceptual aggregation)

Billing threads multiple engines:

1. **Subscription-period evaluation** selects applicable price components (seat, tiered meter, addons, commitments) — anchored in **`internal/ee/service/billing.go`** (and specialized files like billing meter usage splits).
2. **Usage retrieval** leverages ClickHouse analytics repositories + feature trackers previously populated (`event-processing` pipeline).
3. **Proration & tax** calculators (`domain/proration` + tax services).
4. **Invoice materialization**: line items aggregated, persisted via Ent invoice repositories (**`BillingService`** + **`InvoiceService`** interplay).
5. **Payment intents / processor routing** delegated to integrations via **`IntegrationFactory`** and payment processor service.

Temporal workflows encapsulate risky multi-step arcs (billing runs, integrations sync) invoked from deeper service methods (`GetGlobalTemporalService` hotspots remain).

### Advance renewal invoices

When `subscription_config.renewal_invoice_lead_days` is above 0, the two-minute `ScheduleSubscriptionBillingWorkflow` runs `RaiseRenewalInvoicesActivity` after it dispatches the rollovers. For each active standalone or parent subscription whose renewal date X is less than lead days away, and whose own line items in the next period `[X, Y)` all bill in advance, `RaiseDueRenewalInvoices` in `internal/ee/service/subscription.go` drafts one `SUBSCRIPTION_RENEWAL` invoice for `[X, Y)`, computes it, and when auto-finalization is on finalizes and collects it. The invoice holds only advance charges, including continuing grouped children's. Its issue date is finalization time and its due date counts from X.

- A renewal is computed once. A renewal that is computed and not skipped keeps its charges, even if voided. An empty renewal is marked skipped without setting `last_computed_at`.
- The cycle invoice for `[W, X)` leaves out the next period's advance charges while the period is open with lead days enabled, or whenever a computed renewal billed them. Otherwise it bills them, as it does without the setting.
- For payment-gated subscriptions, early renewal payment or decline before X does not change current subscription status; once the period starts, the overdue sweep marks the subscription incomplete after `due_date + grace_period_days`, and recurring credits for the period check the renewal invoice.

## Modules touched

- Core: `internal/ee/service/billing*.go`, `subscription.go`, `invoice.go`, `payment*.go`
- Temporal: workflows under `internal/temporal/workflows/subscription`, `invoice`, `cron`
- Domain: pricing, entitlement, invoice, wallet, coupons, addons
- Integrations when external sync required post-billing milestones

## Database operations

- Heavy **PostgreSQL** writes: invoices + line items, subscription phase transitions, entitlement quantities, ledger-like wallet movements (depending on product path).
- **ClickHouse reads** for usage shaping.

## External systems

- PSP connectors (Stripe, Razorpay, Paddle, Moyasar, Nomod, etc.) downstream of invoice finalization cues.
- Optional accounting/export connectors post invoice states.

## Async operations

Temporal workflows retry activities; webhook publisher emits post-state notifications.

## Failure points

| Area | Impact |
| ---- | ------- |
| Idempotency lapses around period boundaries | Double invoice risk |
| ClickHouse staleness vs PG subscription clock | Incorrect rated quantities |
| Integration timeouts | Paid state inconsistent with PSP |
| Massive billing single-file complexity | Regression risk on localized edits |

## Retry behavior

- Temporal activities configurable per registration.
- PSP operations often implement internal retry wrappers (consult specific integration packages).

## State transitions

Representative coarse states (consult domain enums/models for authoritative lists):

```
draft invoice → finalized → paid / void / credited
wallet balance adjusts with applications of credits/grants alongside invoice settlement
subscriptions advance billing periods (active ↔ paused ↔ cancelled variants)
```

## Related flows

- [invoice-lifecycle.md](invoice-lifecycle.md)
- [subscription-lifecycle.md](subscription-lifecycle.md)
