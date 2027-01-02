# Subscription markup design

**Owner** Paras Aghija · **Updated** 2026-12-18 · **Backend** [#3901](https://github.com/flexprice/flexprice/pull/3901), merged into `develop`
[Issue FLE-2501](https://linear.app/flexprice/issue/FLE-2501) · [Console PR](https://github.com/flexprice/portal/pull/531)

## 1. What markup does

A reseller can add one percentage to the usage rates on a subscription. If SMS costs $0.010 per message, a 25% markup bills $0.0125. When the catalog rate rises to $0.012 and the tenant runs price sync, the billed rate becomes $0.015. A negotiated rate of $0.011 stays at $0.011.

Before this feature, a reseller had to enter an override for every charge and recalculate it after each catalog change. Flexprice now stores the percentage on the subscription and creates the prices that its line items bill. The invoice engine reads those prices directly.

## 2. Which charges change

| Charge or subscription | Behavior |
|---|---|
| Plan and add-on usage | Apply the subscription percentage at creation, later attachment and catalog sync. |
| Flat and package rates | Multiply the rate by `1 + markup_percent / 100`. Keep package size and quantity rounding unchanged. |
| Tiered usage | Scale each tier’s unit and flat amounts. Keep thresholds, tier mode and quantity transforms. |
| Custom units | Scale the custom-unit amounts before conversion. Round scaled amounts to 15 decimal places. |
| Fixed charges and manual overrides | Keep their pricing, including an override that changes only quantity or tier settings. |
| Commitments | Keep the agreed amounts and rates. An edit that breaks a binding price-specific commitment is refused. |
| Phased subscriptions | Reject markup at creation and on later edits. |
| Grouped invoicing | Each child uses its own percentage. A parent’s markup does not propagate. |
| Plan change | Both the replacement subscription and in-place change flows carry the percentage to eligible target-plan usage. |

## 3. Data model

The schema adds three nullable columns. Existing subscriptions and prices need no backfill. A line item still points to one billable price.

```mermaid
erDiagram
    SUBSCRIPTION ||--o{ LINE_ITEM : has
    LINE_ITEM }o--|| PRICE : bills
    SUBSCRIPTION |o--o{ PRICE : "owns subscription prices"
    PRICE }o--o| PRICE : "root charge"
    PRICE }o--o| PRICE : "source version"
    SUBSCRIPTION {
        string id PK
        decimal markup_percent "New, decimal(10,2). Null means no markup"
    }
    LINE_ITEM {
        string subscription_id FK
        string price_id FK
        datetime start_date
        datetime end_date
    }
    PRICE {
        string id PK
        string parent_price_id "First version of this charge"
        string overridden_price_id "New, exact version used for markup"
        string override_source "New, MANUAL or MARKUP"
    }
```

### 3.1 Why a marked-up price has two references

`parent_price_id` groups every version of a charge under its first price. Price history, integrations and manual override detection depend on that grouping. `overridden_price_id` identifies the exact catalog version whose amounts were multiplied. After a reprice, these IDs can differ.

| Price | Owner | Amount | `parent_price_id` | `overridden_price_id` | `override_source` |
|---|---|---|---|---|---|
| v1 | Plan | $0.010, ended | none | none | none |
| v2 | Plan | $0.012 | v1 | none | none |
| P1 | Subscription A | $0.0125 | v1 | v1 | MARKUP |
| P2 | Subscription A | $0.015 | v1 | v2 | MARKUP |
| O1 | Subscription B | $0.011 | v1 | none | MANUAL |

When v1 ends, sync can find P1 and end its line. A repeat sync can recognize P2 as the existing copy of v2. Changing A’s markup to 30% then uses v2, giving $0.012 × 1.30 = $0.0156. Applying 30% to P2 would compound the earlier markup.

### 3.2 Compatibility and lookup

The service writes `MANUAL` for new hand-entered overrides and leaves their source version null. Legacy overrides retain null in both new fields. Sync treats them as manual overrides. A marked-up copy must have `MARKUP` and a source version. Clients cannot supply either provenance field.

A partial index on `prices (tenant_id, environment_id, entity_id, overridden_price_id)` covers published subscription prices with a source version. The migration builds it concurrently. Here, `entity_id` is the owning subscription.

## 4. Creating and changing markup

| API | Contract |
|---|---|
| `POST /v1/subscriptions` | Omit `markup_percent` or supply a value greater than 0 and at most 1000, with up to two decimal places. |
| `POST /v1/subscriptions/{id}/modify/preview` | Show the affected line versions and effective time without writing them. |
| `POST /v1/subscriptions/{id}/modify/execute` | Use the same request as preview. Set or replace the percentage with `set`. Use `remove` without a percentage to restore the source rates. |
| `GET /v1/subscriptions/{id}/schedules` | Inspect pending changes. |
| `POST /v1/subscriptions/schedules/{schedule_id}/cancel` | Cancel a pending change before it takes effect. |

To change a subscription to 30% at its next renewal, send this body to preview and then execute.

```json
{
  "type": "markup",
  "markup_params": {
    "action": "set",
    "markup_percent": "30",
    "change_at": "end_of_period"
  }
}
```

Omitting `change_at` applies the edit immediately. Removing absent markup or setting the current value returns a validation error. An edit requires current plan and add-on prices. If sync is behind, run it first. An existing scheduled line successor can also block an edit.

### 4.1 Immediate and scheduled execution

```mermaid
sequenceDiagram
    autonumber
    actor Operator
    participant API as Subscription API
    participant DB as Subscription storage
    participant Worker as Renewal worker
    Operator->>API: Execute a markup change
    API->>DB: Lock subscription and check eligibility
    alt Immediate
        API->>DB: Save percentage and replace eligible lines together
        API-->>Operator: Return changed lines
    else End of period
        API->>DB: Save pending markup_change at current period end
        API-->>Operator: Return schedule ID and effective time
        Worker->>DB: Lock subscription and recheck pending change
        alt Subscription ends at the boundary
            Worker->>DB: Cancel the schedule
        else Change remains valid
            Worker->>DB: Save percentage, replace lines and mark executed together
        else Validation fails
            Worker->>DB: Roll back pricing and mark the pending change failed
        end
    end
```

The existing line-item update flow ends each affected line and starts its replacement at the same instant. A future line retains its own start date. Removal restores the source price ID. A delayed worker uses the scheduled boundary. Only pending schedules are eligible for execution.

Scheduling requires an upcoming renewal. Inherited subscriptions cannot schedule markup changes. Pending markup and period-end plan changes cannot coexist. Cancel the pending request before scheduling a conflicting change.

## 5. Catalog sync and commitments

A tenant starts price sync after changing a plan or add-on. Sync checks for a manual override by root charge, identifies existing markup copies by source version and creates missing rates using the subscription’s current percentage. It then ends superseded lines and records the processed catalog sequence. A finalized invoice stays unchanged.

At creation, a commitment scoped to an eligible price follows its marked-up copy. Subscription, group and meter scopes keep their matching identifiers. Preview and execution check whether replacing a line would remove binding price coverage. A non-binding commitment tied to the former price ID can stop matching its replacement. Catalog sync does not perform the same binding coverage check as a markup edit.
