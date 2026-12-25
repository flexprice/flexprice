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

Latest supports direct signup and the existing pay-first checkout for subscriptions starting now without a fixed end date. Checkout creates an internal draft while payment is pending. Only checkout can activate it. If there is nothing to collect, the subscription activates immediately. Use Manual for explicit drafts, scheduled or fixed-term checkout, and prepayment before service starts.

Plan entitlements, credits and usage rollups remain available. Use Manual for subscription-wide monetary entitlement grants, commitments, trials, phases, add-ons, grouped billing, pauses, invoice thresholds and changes to individual charges. Cancellation clips service at the subscription end and keeps invoice references readable.

The v2 plan change endpoints support Latest. The v1 endpoints still require Manual. The change locks both plans in ID order, the same lock price publication takes, and then writes three things in one transaction:

- The old plan's charges, ended at the change, as line items that keep the derived `slp1_` IDs their invoices refer to. They bill usage before the change at the rates in effect then, whatever happens to the old plan later.
- `plan_id` and `plan_started_at`. The new plan's charges stay derived from its prices and start at `plan_started_at`.
- Stored copies of the new plan's charges, replacing the copies kept for the old plan. Latest reads ignore them.

Settlement is the one Manual uses: proration, credits, the setup fee, billing anchor resets and changes at period end follow the same rules. A Latest change restarts every charge, including one both plans price the same. Manual carries that charge over, so the totals can differ when it has tiers or free units, which start again on Latest. A Latest change rejects `include_price_ids`, because the subscription always follows the whole plan. It also rejects a change that would take effect at or before the start of the current plan.

Deploy the schema and compatible API, consumer and worker versions before allowing latest signups. Stop new enrollments to pause rollout. Keep compatible readers running while any latest subscriptions exist. The down migration refuses to drop the mode while those rows remain. `plan_started_at` follows the same order: migrate, deploy every version that reads it, then change plans on Latest subscriptions. Its down migration refuses while a Latest subscription has changed plan.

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
