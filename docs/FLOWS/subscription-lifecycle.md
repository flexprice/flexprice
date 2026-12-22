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
5. **Amendments** route through layered services (change vs modification vs schedules) emphasizing non-breaking migration of billing anchors. A plan change may execute pay-first: a positive net charge creates a checkout session holding the frozen change before the plan swap applies. The applied checkpoint, quoted line-item identities and transition events persist with the plan swap; settlement retries remain recoverable after checkout expiry. Callers that resolve policies from a subscription read earlier than execution (for example a portal transition rule) pass the observed source plan to the pay-first path; a subscription that moved off that plan before the execution lock is rejected rather than applying rules resolved for a different source plan, and paid completion independently refuses any quote whose frozen `from_plan_id`, period or target prices no longer match. Scheduled plan-change execution and cancellation serialize on the subscription lock and re-read the schedule before changing it.
6. **Cancellation & dunning semantics** interplay with alerting (`alert_logs`) and wallets where credits applied.

Dominant hotspot: **`internal/ee/service/subscription.go`** (multi-thousand-line orchestrator—see hotspots doc).

## Pricing mode

Omitting `pricing_mode` on creation selects `manual`. This is also the database default for existing subscriptions. Use this mode for purchased seat counts, negotiated prices, line coupons, selected price lists, add-ons, commitments, phases and trials. During rollout both versions of plan price sync still maintain usage rows for both pricing modes. Latest reads ignore these stored copies.

Set `pricing_mode` to `latest` for a subscription that follows its plan. Creation takes a shared lock on the scoped plan, verifies the eligible charges and writes no subscription line items. Single and bulk price publication take exclusive locks in plan ID order. When a published Latest subscription matches the currency and recurring period and count, new prices without an effective date start at publication, and backdating is rejected. A one-time fee matches by currency alone. The billing rules are in [Billing](billing.md#plan-price-resolution).

Latest supports direct signup and the existing pay-first checkout for subscriptions starting now without a fixed end date. Checkout creates an internal draft while payment is pending. Only checkout can activate it. If there is nothing to collect, the subscription activates immediately. Use Manual for explicit drafts, scheduled or fixed-term checkout, and prepayment before service starts.

Plan entitlements, credits and usage rollups remain available. Use Manual for subscription-wide monetary entitlement grants, commitments, trials, phases, add-ons, grouped billing, pauses, plan changes, invoice thresholds and changes to individual charges. Cancellation clips service at the subscription end and keeps invoice references readable.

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
