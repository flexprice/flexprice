# Subscription markup — Design ERD

Status: Draft · Owner: Paras Aghija · Last updated: 2026-12-17
Links: FLE-2501 · PRs #3653, #3654, #3655, #3656

## 1. Requirement
<!-- erd:draft -->

**Today.** A tenant can give one subscription its own rate for a charge by overriding that charge: when the subscription is created, in a later phase, when an add-on is attached, or on a live subscription. The overridden charge then keeps that rate. When the tenant changes a plan price and runs price sync, subscriptions on the plan price move to the new price and overridden charges are left as they are.

**The gap.** Tenants who sell through resellers bill a reseller's customers at the standard rate plus a percentage. The only way to do that is to work out and enter an override for every usage charge on every such subscription, and to redo it by hand each time a standard rate changes, because an override does not follow the plan. Until someone does, the customer is billed below the agreed markup: with SMS at $0.010 and a 25% markup the subscription pays $0.0125; when the standard rate becomes $0.012 it still pays $0.0125 where $0.015 is owed.

**The outcome.** A tenant states the percentage once on the subscription. Usage charges from the plan and its add-ons bill at the standard rate plus that percentage, and keep doing so when a standard rate changes and when the subscription moves to another plan. On a live subscription, the tenant can add, change or remove markup immediately or at the end of the current billing period.

## 2. Use cases
<!-- erd:pending -->

## 3. Scope
<!-- erd:pending -->
<!-- note: decided 2026-12-05, all go to Out: fixed charges are not marked up; a charge with an override (with or without a typed rate, decided 2026-12-15) keeps its own pricing and there is no option to replace overrides with the markup; commitment rates are not marked up; a markup cannot be used on a subscription with phases; negative values are not allowed; no option on a plan change request to set a different markup. From the PRD, also Out: a default markup on the customer, plan or tenant; a switch to leave add-on usage at list price (extend later if a customer needs it); a different markup per charge; arbitrary future dates and backdated markup changes. -->

## 4. Functional requirements
<!-- erd:pending -->

## 5. Non-functional requirements
<!-- erd:pending -->

## 6. Constraints
<!-- erd:pending -->
<!-- note: price sync is started by the tenant and back-dates a new rate to the price change date; it does not adjust a finalized invoice. Plan sync adds usage prices only and ends a changed fixed charge's line item without adding the new one (existing gap, not addressed here). Plan sync double-bills subscriptions with phases (existing bug, own ticket). All four were confirmed on the local stack on 2026-12-05. -->

## 7. Current state – what we reuse
<!-- erd:pending -->

## 8. Solution overview
<!-- erd:pending -->

## 9. Detailed design
<!-- erd:draft -->
<!-- note: only 9.1 is written. 9.2 to 9.5 follow once sections 1 to 8 are locked. -->

### 9.1 Data model

```mermaid
erDiagram
    SUBSCRIPTION ||--o{ LINE_ITEM : has
    LINE_ITEM }o--|| PRICE : "bills (price_id)"
    SUBSCRIPTION ||--o{ PRICE : "owns its marked-up prices and overrides"
    PRICE }o--o| PRICE : "parent_price_id: the charge (first version)"
    PRICE }o--o| PRICE : "overridden_price_id: version the amounts came from"
    SUBSCRIPTION {
        decimal markup_percent "new, nullable"
    }
    PRICE {
        string parent_price_id "existing"
        string overridden_price_id "new, nullable"
        string override_source "new, nullable: MANUAL | MARKUP"
    }
```

| Table | Column | Type | Null | Default | Why |
|---|---|---|---|---|---|
| `subscriptions` | `markup_percent` | `decimal(10,2)` | yes | none | The percentage added to the plan's and add-ons' usage prices, at most 1000. Fixed charges and overridden charges (with or without a typed rate) are not marked up. Null means the subscription has no markup. |
| `prices` | `overridden_price_id` | `varchar(50)` | yes | none | The exact plan or add-on price version a `MARKUP` override's amounts were computed from. Null on every other price, including `MANUAL` overrides. |
| `prices` | `override_source` | `varchar(50)`, enum `types.PriceOverrideSource` | yes | none | How a subscription's override was made. `MANUAL`: pricing set by hand (not derived, so no `overridden_price_id`). `MARKUP`: every amount of `overridden_price_id` × (1 + markup). Null on plan and add-on prices, and on overrides made before this column (not backfilled). |

Line items get no new column. A marked-up charge is a line item that points at a price owned by the subscription, the same shape an override has today.

**How the columns differ**

| Column | Question | Value on a marked-up price |
|---|---|---|
| `parent_price_id` (existing) | Which charge is this a price of? | The first version of the charge, as on every version and every override |
| `overridden_price_id` (new) | Which version were the amounts computed from? | That exact version |
| `override_source` (new) | How was the override made? | `MARKUP` (a hand-typed override is `MANUAL`) |

A hand-typed override sets its own pricing, so it is not derived from a version: it records `override_source = MANUAL` and no `overridden_price_id`, and is found as today through `parent_price_id`. Overrides made before this column keep both null; they are not backfilled, so readers tell a markup copy apart with `override_source = 'MARKUP'` and treat everything else as an override. A later kind of derived price (for example a currency conversion) adds an enum value, not a column.

Example: the SMS charge after one reprice, with two subscriptions on the plan. Subscription A has a 25% markup. Subscription B negotiated its own rate.

| Price | Owner | Amount | `parent_price_id` | `overridden_price_id` | `override_source` |
|---|---|---|---|---|---|
| v1 | Plan | $0.010, ended | none | none | none |
| v2 | Plan | $0.012 | v1 | none | none |
| P1 | Subscription A | $0.0125 | v1 | v1 | MARKUP |
| P2 | Subscription A | $0.015 | v1 | v2 | MARKUP |
| O1 | Subscription B | $0.011 | v1 | none | MANUAL |

What reads each column:

| Column | Reader | What it does with it |
|---|---|---|
| `parent_price_id` | Plan and add-on price sync | "B has its own SMS price, O1, so skip SMS for B" |
| `parent_price_id` | Price version history, Stripe price mapping, Zoho tax code fallback, usage reporting | The charge a price belongs to |
| `override_source` | Price sync, finding work | "P1 is a MARKUP price, not an override: do not skip A" (`override_source IS DISTINCT FROM 'MARKUP'` marks an override) |
| `overridden_price_id` + `override_source` | Price sync, ending the old line item | "v1 has ended and P1 is a MARKUP of v1: end the line item on P1" |
| `overridden_price_id` + `override_source` | Price sync, on a re-run | "A MARKUP of v2 exists, P2: write nothing" |
| `overridden_price_id` | Markup change | "Rebuild the rate from v2 at the new percentage, not from P2" |

Why `parent_price_id` cannot carry the version: from the second version of a charge onward the two values differ on the same row (v1 and v2 on P2), and `parent_price_id` must stay the charge, because Stripe products, version history and the override check read it that way. A type alone (without the version) cannot end the right line item, keep a re-run idempotent, or rebuild a line already on a scheduled later version.

Both new columns are written once, when a marked-up price is created, and never updated. A line item can be ended, replaced or copied any number of times and the link holds, because it lives on the price the line item points at.

**Migration notes.** All three columns are nullable with no default, so existing rows need no backfill. No CHECK constraint ties the two price columns together (the repo has none and the ent sync gate does not model one); the service sets `override_source` on every override it builds (`MANUAL`, or `MARKUP` with `overridden_price_id`), and neither is accepted from the API. A partial index on `prices` (tenant, environment, owning subscription, `overridden_price_id`), limited to published subscription-owned rows that have it set, serves the price sync lookups and is built concurrently in its own migration.

## 10. Cross-cutting concerns
<!-- erd:pending -->

## 11. Risks & open questions
<!-- erd:draft -->

### 11.1 Mid-cycle pricing changes

Adding, changing or removing markup on a running subscription ends each affected usage line and starts a replacement at the effective time. A manual override or a plan price sync can cause the same split when it replaces a rate mid-cycle. Setting markup at subscription creation creates no split.

Billing can evaluate the two line versions separately within one usage window. Tier thresholds can restart, package rounding can apply twice, and a line-level commitment can be evaluated against each version. For example, if a package covers 100 messages, sending 40 messages before the change and 60 after it can cost two packages even though the total fits in one.

For these charges, prefer `change_at: "end_of_period"` when the usage or commitment window resets at renewal. A window that spans the renewal can still be split. Immediate changes remain available and do not reprice earlier usage.

Preserving usage, package rounding and commitment calculations across line versions is a separate billing-engine change for all three pricing flows. It is outside FLE-2501.

### 11.2 Large subscriptions

In a local Docker test with 1,500 synthetic flat-rate usage lines, scheduling a change from 25% to 30% took 0.72 seconds. Applying it at renewal and replaying the handler took 3.86 seconds including container startup. All 1,500 lines changed once. The renewal run issued 36,019 SQL calls, including 27,014 SELECTs.

The test covered one subscription. Many large subscriptions renewing together could increase database load and lock waits. Benchmark concurrent renewals and batch reads and writes separately from FLE-2501.
