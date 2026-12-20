# Flow: Subscription lifecycle

## Trigger

- Customer onboarding & plan checkout flows through API endpoints (`SubscriptionHandler`).
- Modifications: upgrades/downgrades captured by subscription change/modification/scheduling handlers referenced in Fx (`SubscriptionChange`, `Modification`, `Schedule`).
- Temporal cron workflows enforcing renewals/cancellations (see workflows under `internal/temporal/workflows/cron`).

## Execution path

1. **Provisioning** stores the subscription and its pricing mode. Manual subscriptions also store their line items and any phases.
2. **Entitlement derivation** aligns feature access snapshots against plan + addon overlays (`EntitlementService` synergy).
3. **Trial / paused / resumed** nuances encoded in specialized types (`types/pause_mode.go`, subscription schema mixins).
4. **Renewal ticks** orchestrated primarily through Temporal workflows & schedules — HTTP cron endpoints exist but are secondary helpers.
5. **Amendments** route through layered services (change vs modification vs schedules) emphasizing non-breaking migration of billing anchors.
6. **Cancellation & dunning semantics** interplay with alerting (`alert_logs`) and wallets where credits applied.

Dominant hotspot: **`internal/ee/service/subscription.go`** (multi-thousand-line orchestrator—see hotspots doc).

## Pricing mode

Omitting `pricing_mode` on creation selects `manual`. This is also the database default for existing subscriptions. Use this mode for purchased seat counts, negotiated prices, line coupons, selected price lists, add-ons, commitments, phases and trials. During rollout both versions of plan price sync still maintain usage rows for both pricing modes. Latest reads ignore these stored copies.

Set `pricing_mode` to `latest` for a subscription that follows its plan. Creation takes a shared lock on the scoped plan, verifies the eligible charges and writes no subscription line items. Single and bulk price publication take exclusive locks in plan ID order. When a published Latest subscription matches the currency and recurring period and count, new prices without an effective date start at publication, and backdating is rejected. A one-time fee matches by currency alone. The billing rules are in [Billing](billing.md#plan-price-resolution).

The mode is immutable. Line changes and unsupported lifecycle operations return validation errors. A status update cannot take a Latest subscription out of draft. Explicit activation derives the opening period from the locked subscription so a concurrent edit to the cancellation date survives. It checks prices and grants inside the same transaction.

Latest checks for a live term at creation. A skipped or fully covered opening, including a zero-dollar fixed fee, activates immediately. Only a positive invoice balance requires a payment window. A payable Latest checkout can open only once service starts. For a future start with nothing to collect, activation reloads the prices under the plan lock. If a new advance fee now applies at the start, activation fails before service begins. If the term is too short, checkout returns any prepaid credits before discarding the draft invoice. A failed credit return leaves the invoice published for recovery and surfaces the error.

For Latest, checkout locks the draft and checks that the term covers the hosted link, the grace period and the longest applicable settlement window. Term edits use the same check. Razorpay can require seven days for eNACH if the caller leaves the method open. While the session is pending, edits use the actual session expiry.

For Latest, the Razorpay saved-method attempt has a deadline at link expiry. Customer lookup, token selection and the gateway request share that deadline, leaving the grace period for in-flight notifications. A timely response gets the full settlement window for the selected method. A late response cannot extend the deadline beyond the term checked at session creation.

If the Razorpay recurring debit response is lost, checkout keeps the payment and order ID pending. It checks the order once after saving the session. A later checkout read or capture webhook can complete the same payment. Checkout never resubmits the debit. A confirmed rejection follows the failure path.

The subscription service supplies the immutable pricing mode for new pay-first checkouts. Manual opens a session without locking the subscription and records payment before locking it for activation. Latest and older pay-first sessions without a recorded mode read the locked draft before finalization. An ended Latest term expires checkout. Otherwise activation uses the same instant even if finalization takes longer. In both modes, activation locks the current subscription to preserve cancellation edits.

If a wallet top-up session cannot be created, checkout tries to fail the pending credit purchase even when invoice cleanup fails. This cleanup is best effort. If it fails, the caller receives the original session error and the pending purchase can block automatic top-ups. Operators should check the cleanup error log for the wallet transaction ID and reconcile the purchase before retrying.

If cleanup archives the draft during completion, checkout checks the session on the writer. Only a confirmed expired or failed session turns a missing record into the late-capture outcome. The provider still owns reconciliation. A delayed success can require a separate refund attempt.

Latest cannot prepay a future opening, because a replacement before service starts could invalidate the billed reference. Keep a draft until service starts or use manual pricing for early invoicing. Use manual pricing for auto-invoice thresholds and both sides of grouped invoicing. A later plan edit can add fixed fees to a usage-only schedule. Cancellation clips service at the subscription end and keeps historical references readable.

Feature entitlements work in both modes. A subscription-wide monetary grant requires compatible usage lines, including scheduled ones. On Latest subscriptions, grant creation, draft activation and changes to the cancellation date take the shared plan lock before locking the subscription row. Grant creation also takes an advisory lock for that subscription. Clearing or postponing a cancellation can bring new rates into coverage. Direct updates and the schedule API check those rates before extending service. If a rate conflicts with a grant, the previous end date and any pending schedule stay in place. If the subscription has renewed since cancellation was scheduled, reversal preserves the renewed period and restores any time cut from that cycle on the subscription and its open invoice.

For multi-day and multi-week charges, the first renewal sets subsequent boundaries for grants, advance prices and usage reports. A two-day calendar subscription starting March 1 at noon renews March 3 at midnight. If a daylight saving transition skips the usual local renewal time, later renewals return to that time.

A fixed window must be shorter than every covered billing period, including a shortened first or last cycle. A seven-day grant starting March 1 can follow a two-day February opening. A 30-day grant fits March alone but cannot cover April. Use `subscription_period` when the allowance should follow the cycle length.

The price check includes every billing period the grant overlaps, excluding rates ending at its first period boundary or starting at its last boundary. A backdated start can bring an expired tiered rate back into that period. An incompatible schedule leaves the draft unchanged. Single and bulk publication check the incoming rate against affected grant holders under the exclusive lock. A Latest usage rate must match the currency and cadence and overlap a covered billing period to conflict with a grant. The same boundaries apply in either publication order. Commitment creation and preview require Manual. Loading billing context remains available in both modes.

Deploy the schema and compatible API, consumer and worker versions before allowing latest signups. Stop new enrollments to pause rollout. Keep compatible readers running while any latest subscriptions exist. The down migration refuses to drop the mode while those rows remain.

## Modules touched

- `internal/ee/service/subscription*.go`
- Related: `billing.go`, `entitlement.go`, `wallet_payment.go`
- Temporal: `internal/temporal/workflows/subscription/**`, correlated activities (`activities/subscription`)
- API: `internal/api/v1/subscription*.go`
- Persistence: subscription + phase + schedule + pause Ent schemas under `ent/schema/subscription*.go`

## Database operations

- PostgreSQL dominates (authoritative lifecycle state transitions).
- ClickHouse ancillary for usage-driven decisions during renewals/proration overlays.

## External systems

- PSP subscription mirrors (Stripe subscription sync workflows in temporal registration).
- Webhook notifications on lifecycle transitions outbound via webhook pipeline.

## Async operations

Heavy reliance on Temporal for multi-step provisioning and PSP alignment.

Kafka less central to core subscription OLTP mutations except indirect usage flows.

## Failure points

Incomplete integration sync leaving external subscription misaligned vs internal entitlement.

Concurrency on overlapping modifications (risk window during schedule application).

Historical global Temporal calls deep in service risking partial initialization in tests or mis-mode deployments.

## Retry behavior

Temporal-driven operations retried at activity granularity; PSP-specific logic may implement additional retry layers.

HTTP-level subscription endpoints remain single-shot requiring client retry semantics.

## State transitions

Approximate arcs (consult domain enums for authoritative wording):

```
pending_activation → active
active → paused
active → cancelled (immediate / end_of_period semantics)
trial → converted / expired
scheduled changes materialize affecting future phases
```

## Related flows

- [billing.md](billing.md)
- [invoice-lifecycle.md](invoice-lifecycle.md)
