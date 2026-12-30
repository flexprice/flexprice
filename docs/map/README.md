# Billing map

What a change to a billing object reaches. Read this page, then open the card for the object you are changing.

This is a pilot that covers four objects. It does not describe how a flow runs; [docs/FLOWS](../FLOWS/README.md) does that, and the cards link there. When a card and the code disagree, the code is right and the card is a bug: fix it in the same PR.

| Card | The object in one line |
|---|---|
| [subscription](billing/subscription.md) | A customer's running agreement to a plan, and the clock its billing periods run on |
| [line item](billing/line-item.md) | One charge on a subscription: which price, from when, until when |
| [price](billing/price.md) | A rate, and the version history of that rate |
| [invoice](billing/invoice.md) | The bill for one period, first as a recomputable draft and then as a document |

## Where usage becomes money

Every row turns usage into an amount, so a change to one path is easy to miss in another.

| Result | Enters through | Pricing code |
|---|---|---|
| Invoice, recalculated draft, customer preview, revenue facts, cut-short period on a plan change | `internal/ee/service/billing.go:PrepareSubscriptionInvoiceRequest` | `internal/ee/service/billing_meter_usage.go:CalculateMeterUsageCharges`, called once per billing window by `internal/ee/service/billing.go:calculateMeterUsageCharges` |
| Wallet balance | `internal/ee/service/wallet.go:computeRealtimeBalanceDefault` | the same, with a shortcut for simple subscriptions in `internal/ee/service/billing_meter_usage.go:usageRollupCharges` |
| Spend alerts | `internal/ee/service/alert_evaluation.go:evaluateSpendAlertsForSubscriptions` | the same |
| Marketplace usage reports | `internal/temporal/activities/marketplace/snapshot_activities.go:priceAndStoreSnapshot` and `internal/temporal/activities/marketplace/final_usage_flush_activities.go:finalUsageRecord` | the same |
| Usage analytics | `internal/ee/service/meter_usage.go:calculateCosts` | **its own** |
| Usage breakdown | `internal/ee/service/usage_analytics.go:GetBreakdown` | billing picks the lines it can show, then **its own** |
| Subscription usage endpoint | `internal/ee/service/subscription.go:GetUsageBySubscription` | **its own** |
| Internal preview, and the wallet balance in the customer portal | `internal/ee/service/invoice.go:GetInternalPreviewInvoice`, `internal/ee/service/wallet.go:GetWalletBalance` | **the older path**, `internal/ee/service/billing.go:CalculateUsageCharges` |
| Daily revenue curves | `internal/ee/service/revenue/rollup.go:rollupSubscriptionForPeriod` | **its own**, checked against the invoice engine and logged when it differs |

How far a change travels depends on its layer:

- **Tier, package and flat-rate math** lives in `internal/ee/service/price.go:CalculateCost` and is shared by every row except the usage breakdown, which shows flat prices only and multiplies quantity by unit price in SQL.
- **Line-item commitment math** lives in `internal/ee/service/billing_commitment.go:newCommitmentCalculator`. `CalculateMeterUsageCharges`, the older path and usage analytics share it. The revenue curves reach it through `internal/ee/service/billing_commitment.go:WindowCommitmentBreakdown`.
- **Free allowances** are applied separately in `CalculateMeterUsageCharges`, the older path and the revenue curves. Change all three. Usage analytics and the subscription usage endpoint do not apply them, so their cost can be higher than the invoice. The usage breakdown leaves such lines out: a new rule that changes a line's money needs a check in `internal/ee/service/usage_analytics.go:flatExclusion`.

## If you are changing…

| Change | Open | Do not miss |
|---|---|---|
| How usage is priced | [price](billing/price.md) | The table above |
| A field on a price | [price](billing/price.md) | The copy list in the card: a missed copy loses the field when a price is edited or a plan is cloned |
| What happens when a plan price is edited | [price](billing/price.md), [line item](billing/line-item.md) | `latest` and `manual` subscriptions react differently |
| A field on a line item | [line item](billing/line-item.md) | Three constructors, the projection, and SQL that updates rows directly |
| A mid-period change to a charge | [line item](billing/line-item.md), [invoice](billing/invoice.md) | An invoice recognises a billed charge by price id, not by line item id |
| A subscription status or type | [subscription](billing/subscription.md) | The renewal job picks subscriptions by both |
| Renewal, or period dates | [subscription](billing/subscription.md), [invoice](billing/invoice.md) | The live path is the Temporal workflow, not `processSubscriptionPeriod` |
| What finalize or void does | [invoice](billing/invoice.md) | A payment can finalize a draft through a second path, which repeats only some of the usual steps |
| Invoice totals, credits or tax | [invoice](billing/invoice.md) | Subscription invoices take credits and tax at finalize, one-off and credit invoices at compute |

## Names that collide

| Name | Means | Do not confuse with |
|---|---|---|
| line item | `SubscriptionLineItem`, a charge that runs over time | `InvoiceLineItem`, one billed row on one invoice. It points back through `SubscriptionLineItemID` |
| price version | A new `Price` row, linked by `ParentPriceID` | A line item version, linked by `PredecessorLineItemID` and `SuccessorLineItemID` |
| preview | `GetPreviewInvoice`, the invoice engine | `GetInternalPreviewInvoice`, the older usage path |
| recalculate | `RecalculateInvoice` voids and replaces | `RecalculateInvoiceV2` recomputes a draft in place and can finalize it |
| status | `InvoiceStatus`, the document's state | `PaymentStatus`, the money's state; and `Status` on every row, which is the archive flag |
| billing | `internal/ee/service/billing.go`, which computes charges | `internal/ee/service/billing/billing.go`, which reads finished documents for accounting |
| plan change | v2 keeps the subscription | v1 cancels it and creates another. v1 is deprecated, but still the only way to change the billing interval or a parent |

## Live, leftover, ghost

Live code runs. Leftover code is still in the tree but nothing starts it. A ghost is a name with nothing behind it.

| What | State | Evidence |
|---|---|---|
| Renewal by `internal/temporal/workflows/subscription/process_subscription_billing_workflow.go:ProcessSubscriptionBillingWorkflow` | live | A schedule in `internal/temporal/service/schedules.go` runs every two minutes and starts one per due subscription |
| Renewal by `internal/ee/service/subscription.go:processSubscriptionPeriod` | leftover | Its workflow is registered but has no schedule, and the cron route its comments name is not in the router. **Many tests still call it**, so a passing renewal test may not cover the live path |
| Plan price sync by `internal/ee/service/plan.go:SyncPlanPricesV2` | live | Both sync routes use it |
| Plan price sync by `internal/ee/service/plan.go:SyncPlanPrices` | leftover | Its handler is not routed |
| Subscription type `delegated_invoicing` | ghost | In the enum, but no code assigns it. A subscription billed to another customer is `standalone` with `InvoicingCustomerID` set |

A leftover workflow can still be started by hand from Temporal, so check with a maintainer before deleting one.

## Keeping it true

- Cite code as `<path>.go:Symbol` in backticks, never by line number. `make check-agent-docs` fails when the file no longer declares the symbol.
- That check proves a name exists, not that a claim is right. When you change what a card describes, re-read its **Hits** and **Does not hit** lists.
- A card holds what you cannot see from the struct: who else writes it, what copies it, what a change reaches. Do not list fields or explain a flow.
- Each card names the commit it was last checked against. Move that forward only after re-reading the claims.
