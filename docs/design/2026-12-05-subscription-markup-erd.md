# Subscription markup — Design ERD

Status: Draft · Owner: Paras Aghija · Last updated: 2026-12-05
Links: FLE-2501 · PRs #3653, #3654, #3655, #3656

## 1. Requirement
<!-- erd:draft -->

**Today.** A tenant can give one subscription its own rate for a charge by overriding that charge: when the subscription is created, in a later phase, when an add-on is attached, or on a live subscription. The overridden charge then keeps that rate. When the tenant changes a plan price and runs price sync, subscriptions on the plan price move to the new price and overridden charges are left as they are.

**The gap.** Tenants who sell through resellers bill a reseller's customers at the standard rate plus a percentage. The only way to do that is to work out and enter an override for every usage charge on every such subscription, and to redo it by hand each time a standard rate changes, because an override does not follow the plan. Until someone does, the customer is billed below the agreed markup: with SMS at $0.010 and a 25% markup the subscription pays $0.0125; when the standard rate becomes $0.012 it still pays $0.0125 where $0.015 is owed.

**The outcome.** A tenant states the percentage once on the subscription. Usage charges from the plan and its add-ons bill at the standard rate plus that percentage, and keep doing so when a standard rate changes and when the subscription moves to another plan. The tenant can change or remove the percentage on a live subscription.

## 2. Use cases
<!-- erd:pending -->

## 3. Scope
<!-- erd:pending -->
<!-- note: decided 2026-12-05, all go to Out: fixed charges are not marked up; a charge with a hand-typed override keeps its rate and there is no option to replace overrides with the markup; commitment rates are not marked up; a markup cannot be used on a subscription with phases; negative values are not allowed; no option on a plan change request to set a different markup. From the PRD, also Out: a default markup on the customer, plan or tenant; a different markup per charge; scheduled or back-dated markup changes. -->

## 4. Functional requirements
<!-- erd:pending -->

## 5. Non-functional requirements
<!-- erd:pending -->

## 6. Constraints
<!-- erd:pending -->
<!-- note: price sync is started by the tenant and back-dates a new rate to the price change date; it does not adjust a finalized invoice. Tier counting restarts when a usage line item is split mid-period. Plan sync adds usage prices only and ends a changed fixed charge's line item without adding the new one (existing gap, not addressed here). Plan sync double-bills subscriptions with phases (existing bug, own ticket). All four were confirmed on the local stack on 2026-12-05. -->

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
    PRICE }o--o| PRICE : "parent_price_id: first version of the charge"
    PRICE }o--o| PRICE : "markup_source_price_id: version it was built from"
    SUBSCRIPTION {
        decimal markup_percent "new, nullable"
    }
    PRICE {
        string parent_price_id "existing"
        string markup_source_price_id "new, nullable"
    }
```

| Table | Column | Type | Null | Default | Why |
|---|---|---|---|---|---|
| `subscriptions` | `markup_percent` | `decimal(10,2)` | yes | none | The percentage added to the standard rate of the subscription's plan usage charges, at most 1000. A usage charge with a hand-typed override keeps its override rate, and fixed charges are not marked up. Null means the subscription has no markup. |
| `prices` | `markup_source_price_id` | `varchar(50)` | yes | none | The plan or add-on price version a subscription's marked-up price was built from. Set only on marked-up prices; null on every other price. |

Line items get no new column. A marked-up charge is a line item that points at a price owned by the subscription, the same shape an override has today.

**Why `markup_source_price_id` is needed, and how it differs from `parent_price_id`**

The two columns answer different questions:

| Column | Question | Value |
|---|---|---|
| `parent_price_id` (existing) | Which charge is this a price of? | Always the first version of the charge, on every later version and on every subscription price |
| `markup_source_price_id` (new) | Which version was this marked-up price built from? | That exact version; present only on marked-up prices |

Example: the SMS charge after one reprice, with two subscriptions on the plan. Subscription A has a 25% markup. Subscription B negotiated its own rate.

| Price | Owner | Amount | `parent_price_id` | `markup_source_price_id` |
|---|---|---|---|---|
| v1 | Plan | $0.010, ended | none | none |
| v2 | Plan | $0.012 | v1 | none |
| P1 | Subscription A | $0.0125 | v1 | v1 |
| P2 | Subscription A | $0.015 | v1 | v2 |
| O1 | Subscription B | $0.011 | v1 | none |

What reads each column:

| Column | Reader | What it does with it |
|---|---|---|
| `parent_price_id` | Plan and add-on price sync | "B has its own SMS price, O1, so skip SMS for B" |
| `parent_price_id` | Price version history | Lists v1 and v2 as versions of one charge |
| `parent_price_id` | Stripe price mapping | Finds the Stripe item for P1, P2 or O1 through v1 |
| `parent_price_id` | Tax code on Zoho invoices | Uses v1's tax code when the subscription price has none |
| `parent_price_id` | Usage reporting | Works out which plan or add-on a subscription price belongs to |
| `markup_source_price_id` | Price sync, finding work | "P1 has a source, so it is a marked-up price and not an override: do not skip A" |
| `markup_source_price_id` | Price sync, ending the old line item | "v1 has ended and P1 was built from v1: end the line item on P1" |
| `markup_source_price_id` | Price sync, on a re-run | "A price built from v2 exists, P2: write nothing" |
| `markup_source_price_id` | Markup change | "Rebuild the rate from P2's source, v2, at the new percentage, not from P2" |

Why both columns stay:

| With only | What breaks |
|---|---|
| `parent_price_id` | P1, P2 and O1 all point at v1. Price sync cannot tell A's two prices apart, or tell them from B's override, so A either stays on $0.0125 or gets a second line item. |
| `markup_source_price_id` on marked-up prices, no `parent_price_id` | The existing readers lose marked-up prices: no Stripe item, no tax code fallback, no plan in usage reports. |
| `parent_price_id` holding the version on marked-up prices | P2 would point at v2. Stripe product sync takes `parent_price_id` as the charge, so it would create a second Stripe product for SMS. The rule that every price of a charge points at the first version would stop holding for marked-up prices. A flag is still needed: P1, built from v1, looks the same as an override built from v1. So this adds a column too, and `parent_price_id` would mean two things. |

From the second version of a charge onward the two columns hold different values on the same row (v1 and v2 on P2), which is why one column cannot carry both.

`markup_source_price_id` is written once, when a marked-up price is created, and never updated. A line item can be ended, replaced or copied any number of times and the link holds, because it lives on the price the line item points at.

**Migration notes.** Both columns are nullable with no default, so existing rows need no backfill. A partial index on `prices` (tenant, environment, owning subscription, `markup_source_price_id`), limited to published subscription-owned rows that have a source, serves the price sync lookups and is built concurrently in its own migration.

## 10. Cross-cutting concerns
<!-- erd:pending -->

## 11. Risks & open questions
<!-- erd:pending -->
