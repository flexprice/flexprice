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

### Early cycle invoices

With a positive `subscription_config.renewal_invoice_lead_days`, `ScheduleBillingActivity` calls `RaiseEarlyCycleInvoices` after dispatching the period-end rollovers. For each environment with lead days set, it lists active standalone and parent subscriptions whose period ends within the lead window and bills their usual `SUBSCRIPTION_CYCLE` invoice early through `CreateSubscriptionInvoice` with the current period and the period-end reference point, the same call the rollover makes, which finalizes and collects when `auto_finalize` is on. Only subscriptions with no usage charges in the current period qualify. A parent also needs every active grouped child to have no usage charges, and is skipped with an info log otherwise. A subscription cancelling or ending at the period end keeps normal timing. One run raises at most 50 early invoices across all environments and skips subscriptions that already have a cycle invoice for the period, so the next run picks up the rest. The rollover at period end creates the cycle with the same idempotency key, so it skips a finalized early cycle or processes an early draft.

Temporal workflows encapsulate risky multi-step arcs (billing runs, integrations sync) invoked from deeper service methods (`GetGlobalTemporalService` hotspots remain).

## Plan price resolution

For `pricing_mode=latest`, subscription and charge reads project the plan’s published price history into the existing domain model. The repository scopes reads by tenant and environment and batches by plan. It reads historical rates for a requested period, including rates superseded during an already prepaid period. A subscription must match the rate currency and recurring period and count. A one-time fee is selected separately. Monthly fixed charges in advance and monthly usage in arrears can coexist. A quarterly rate on that plan is an alternative for a quarterly subscription. Choosing specific prices across periods requires Manual pricing.

Latest uses the subscription creation timestamp under the plan lock to decide which prices published within the first second belong to the opening. Billing period edges remain whole seconds.

| Charge | How the rate is chosen |
| --- | --- |
| Fixed in advance | Use the rate and plan quantity in effect at the opening. A replacement, addition or removal takes effect at the next opening. |
| Fixed in arrears | Split service at the effective instant when proration is enabled. Otherwise use the opening rate. |
| One-time fixed | Bill the fee eligible at signup once. A later fee creates no obligation on an existing subscription. |
| Recurring usage in arrears | Assign events to half-open rate intervals. An event at the switch belongs to the new rate. Each version uses the same tier calculations, package rounding and bucket aggregation as a stored line. A switch within a bucket splits that bucket at the effective instant. |

A recurring $100 advance replaced by $160 on April 16 still covers an April 1 subscriber through April 30. The May 1 opening costs $160. If an early renewal already billed $100 for May before a replacement took effect, cancellation prorates the $100 rate. It looks up all versions of the active prepaid price by root and uses the billed line for that service window. Discounts and earlier credits cap the refund. Missing billing evidence cannot create a credit from a list price.

Invoice lines retain the concrete price ID and a stable subscription line reference. A derived reference encodes the subscription and concrete price ULIDs under `slp1_`. A lookup rechecks ownership and reconstructs the matching line. The price history endpoint groups versions by the root in `prices.parent_price_id`. A line’s history uses that same root, orders versions by their service dates and skips versions that never took effect for the subscriber. The separate `overridden_price_id` identifies the exact rate used for a marked-up copy. Replaying an opening checks the previous closing invoice for prepaid service on the same price lineage.

For tenants with usage rollups enabled, a current-period wallet read can use daily checkpoints and recent Redis hours. Manual and Latest subscriptions share a cached customer eligibility decision. Plan entitlement edits clear it for both modes. Latest also checks the prices and meters already resolved for the wallet read, so publishing a price skips Latest-only customers. A metered allowance on Latest requires full billing even before its meter is priced, since a price can take effect without clearing the flag. A price change inside a Redis hour sends that hour to ClickHouse for an exact split. Each rate prices its own quantity, including tiered and package rates.

Backdated periods without checkpoint coverage, unsupported aggregations, bucketed or running meters, grants and metered allowances that affect the charge use full billing. A failed rollup read also falls back to full billing. The wallet prices the quantities on the path that produced them. Invoices always use the full calculation.

Each subscription has one source of charges. A direct Latest read resolves the schedule from prices. During rollout, sync may also write usage rows for a Latest subscription. Stored line lookups and searches exclude these rows before combining pricing modes. For a mixed search, PostgreSQL applies the same filters and ordering to projected charges and stored rows before pagination. The page and its count share one schedule resolution.

Line search narrows candidate subscriptions by scope, plan, currency and recurring cadence. Before enforcing the search limit, price and meter searches match the rate currency case-insensitively and require the same recurring period and count. Counts below one mean one. One-time fees match any cadence in the same currency. List and count reject searches matching more than 500 Latest subscriptions before loading price schedules, even with explicit subscription or line IDs. Split larger searches by subscription. Stored Manual charges and the number of lines per subscription do not count toward this limit.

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
