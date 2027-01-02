# Price

A rate: how much, per what, charged how often. It belongs to a plan, add-on, subscription or cost sheet (`EntityType`, `EntityID`), and its history is a chain of rows.

Last checked against `e76989e96` on 2026-12-30. Struct: `internal/domain/price/model.go:Price`. Flow: [plan price resolution](../../FLOWS/billing.md#plan-price-resolution).

## Why it is shaped this way

- **The amount never changes.** `internal/ee/service/price.go:UpdatePrice` ends the current row and creates a new one that starts at the same instant. Old invoices and old line items keep pointing at the rate they were billed on. The exception is two import scripts, `scripts/internal/feature_import.go` and `scripts/internal/pricing_import.go`, which update the amount in place with SQL.
- **`ParentPriceID` is the root of the chain, not the previous version.** Every later version carries the same one.
- **An override is a price owned by the subscription.** `OverrideSource` says whether someone typed it (`MANUAL`) or it was computed from a markup (`MARKUP`). Only a markup copy sets `OverriddenPriceID`.
- **`Sequence` is the sync cursor.** It moves when a price is created or ended, and plan price sync compares it with the subscription's `SyncedPriceSequence`.

## Connected to

| Link | Object |
|---|---|
| Owned by | Plan, add-on, subscription or cost sheet |
| Points to | Meter, price unit, group, product |
| Pointed to by | [Line item](line-item.md), `InvoiceLineItem.PriceID`, commitment time buckets |

## If you change this

**Hits**

- **Publishing or ending a plan price.** The effect depends on the subscription's pricing mode:

  | Subscription | When the change reaches it |
  |---|---|
  | `latest` | Without a sync, because its line items are derived. Usage changes at the switch; a charge paid in advance changes at its next period. Backdating is refused by `internal/ee/service/price.go:preparePlanPublication` and `internal/ee/service/price.go:checkPlanTermination` |
  | `manual`, usage price | When someone calls the plan's sync endpoint; nothing calls it automatically. A price that breaks an active commitment's rules is skipped with only a log line, in `internal/ee/service/commitment_guards.go:createPriceSyncLine` |
  | `manual`, fixed price | Never. Sync skips fixed prices on purpose |
  | Has a manual override of that price | Never. The line points at the override, so sync does not match it |
  | Has a markup | At the next sync, which ends the marked-up copy and makes a new one |

- **A new field.** It has to survive every copy, or it disappears when a price is edited or a plan is cloned:
  - `internal/api/dto/price.go:ToPrice` for creation
  - `internal/api/dto/price.go:ToCreatePriceRequest` for a new version
  - `internal/domain/price/model.go:CopyWith` for plan clone and environment clone
  - `internal/ee/service/subscription.go:buildOverridePriceRequest` for a subscription override, and `internal/ee/service/subscription_markup.go:buildMarkupPriceRequest`, which adds to it for a marked-up copy
  - `internal/api/dto/subscription_line_item.go:ToCreatePriceRequest` for a price created with a line item
  - both create paths in `internal/repository/ent/price.go`, and `internal/domain/price/model.go:FromEnt`
- **How a cost is calculated.** Every consumer in [where usage becomes money](usage-to-money.md), and also proration in `internal/ee/service/line_item_proration.go`, ARR in `internal/ee/service/arr_pricing.go` and cost sheets in `internal/ee/service/costsheet_usage_tracking.go`.
- **Plan price sync.** The live one is `internal/ee/service/plan.go:SyncPlanPricesV2`; both sync routes use it. `internal/ee/service/plan.go:SyncPlanPrices` is left over: its handler is not routed, but its workflow can still be started by hand from Temporal, so check with a maintainer before deleting it.
- **`BucketSize`.** Read it through `internal/domain/price/model.go:ResolveBucketSize`. A direct read misses older setups where the size is on the meter.

**Does not hit**

- **Fields that `Update` does not save.** `internal/repository/ent/price.go:Update` writes names, description, metadata, group, product and end date. A changed amount or tier is ignored without an error; make a new version.
- **Invoices already finalized.** They store the amount they billed.
- **Prices in other vendors**, except Chargebee and QuickBooks. Creating or versioning a plan price sends it to both.

## Who writes it

| Writer | What |
|---|---|
| `internal/ee/service/price.go:CreatePrice` and `internal/ee/service/price.go:CreateBulkPrice` | Creation, with validation |
| `internal/ee/service/price.go:UpdatePrice` and `internal/ee/service/price.go:DeletePrice` | A new version, or an end date. Delete does not remove the row |
| `internal/ee/service/plan.go:ClonePlan` and `internal/temporal/activities/environment/environment_activities.go` | Copies written straight to the repository, **without** the validation in `CreatePrice` |

A starting point for finding the others:

```bash
git grep -niE 'pricerepo\.(create|update|delete|set|clear)|\.price\.(create|update|delete)[a-z]*\(|update +prices( |$)' -- 'internal/**/*.go' 'scripts/**/*.go' ':!*_test.go' ':!internal/testutil'
```
