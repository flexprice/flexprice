# Line item

One charge on a [subscription](subscription.md): a pointer to a [price](price.md), a quantity, and the dates it applies. "Line item" here always means `SubscriptionLineItem`. The billed row on an invoice is `InvoiceLineItem`; see [invoice](invoice.md).

Last checked against `e76989e96` on 2026-12-30. Struct: `internal/domain/subscription/line_item.go:SubscriptionLineItem`.

## Why it is shaped this way

- **It copies from the price.** Price type, meter, billing period and invoice cadence are copied when the line item is created, so billing can classify a charge without loading the price. The amount is not copied; it is read from the price at billing time.
- **A priced change makes a new row.** `internal/ee/service/subscription_line_item.go:versionLineItemFrom` ends the old row, starts a new one at the same instant and links the two. Metadata and commitment fields can be edited in place.
- **On a `latest` subscription there are no real rows.** They are derived in `internal/domain/subscription/line_item_projection.go:LineItemsFromPlanPrices`, with ids that start `slp1_`. Those ids cannot be edited or stored as a foreign key.

## Connected to

| Link | Object |
|---|---|
| Owned by | Subscription, and the plan, add-on or subscription it came from (`EntityType`, `EntityID`) |
| Points to | [Price](price.md), meter, add-on association, phase |
| Pointed to by | `InvoiceLineItem.SubscriptionLineItemID`, line-item coupons |

## If you change this

**Hits**

- **A new field.** Set it in every constructor:
  - `internal/api/dto/subscription_line_item.go:ToSubscriptionLineItem`, twice in that file: once for creation, once for a new version
  - `internal/ee/service/subscription.go:createLineItemFromPrice` for add-ons attached to a subscription
  - `internal/domain/subscription/line_item_projection.go:lineItemFromPlanPrice` for `latest`

  The method of the same name in `internal/api/dto/subscription.go` has no callers. `internal/domain/subscription/line_item_builder.go:NewSubscriptionLineItemBuilder` copies the whole row, but a new slice or map needs its own copy there.

  Then save and load it in `internal/repository/ent/subscription_line_item.go`, `internal/repository/ent/subscription.go:CreateWithLineItems`, which has its own field list, and `internal/domain/subscription/line_item.go:SubscriptionLineItemFromEnt`.
- **`PriceID`, in the middle of a period.** `internal/ee/service/billing.go:checkIfChargeInvoiced` decides whether a charge was already billed by price id and overlapping dates. Give a line item a new price and the already-billed advance is no longer recognised, so the caller has to settle the difference itself.
- **`StartDate` or `EndDate`.** These decide which invoices include the line, in `internal/ee/service/billing.go:listActiveLineItems` and `internal/ee/service/billing.go:ClassifyLineItems`. A line that ended mid-period still bills its usage for that period.
- **Commitment fields.** Validated against the whole subscription in `internal/ee/service/commitment_guards.go`, under a lock. See [commitments](../../FLOWS/commitments.md).

**Does not hit**

- **The activity log.** Line items are not registered in `internal/activity/entities.go`, so their changes leave no history there.
- **Invoices already computed.** A draft keeps its old rows until it is computed again.
- **Fields that `Update` does not save.** `internal/repository/ent/subscription_line_item.go:Update` ignores a changed meter, invoice cadence or predecessor without an error.

## Who writes it

| Writer | What |
|---|---|
| `internal/ee/service/subscription_line_item.go:AddSubscriptionLineItem` and `internal/ee/service/subscription_line_item.go:UpdateSubscriptionLineItem` | The line item API |
| `internal/ee/service/subscription_modification_quantity.go:applyQuantityChange` and `internal/ee/service/subscription_modification_line_item.go:applyLineItemChange` | The modify API |
| `internal/ee/service/subscription_change_v2.go:applyPlanChangeLineItems` | Plan change |
| `internal/ee/service/plan.go:SyncPlanPricesV2` and `internal/ee/service/addon.go:createAddonSyncLineItems` | New lines after a plan or add-on price is published |
| `internal/ee/service/subscription.go:cancelAllLineItemsForSubscription` | Cancellation |
| `internal/repository/ent/plan_price_sync_v2.go:TerminatePlanPricesLineItemsV2` and `internal/repository/ent/addon_price_sync.go:TerminateEndedAddonLineItems` | **Raw SQL** that ends lines when their price ends |
| `internal/repository/ent/markup_line_end.go:endLinesOnMarkedUpCopies` | Ends lines on a marked-up copy when the price it was made from ends. Both syncs above call it |
| `internal/repository/ent/plan_price_sync.go:TerminateExpiredPlanPricesLineItems` | **Raw SQL**, left over with the old plan price sync |

A starting point for finding the others. Its last pattern finds SQL where `UPDATE` is on a line of its own:

```bash
git grep -niE '(\.|subscription)lineitemrepo\.(create|update|delete|bulk)|\.subscriptionlineitem\.(create|update|delete)[a-z]*\(|update +subscription_line_items( |$)|^[[:space:]]*update$' -- 'internal/**/*.go' 'scripts/**/*.go' ':!*_test.go' ':!internal/testutil'
```
