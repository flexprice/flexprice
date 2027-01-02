# Where usage becomes money

Last checked against `ac525f9e7` on 2026-12-30.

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
- **Coupons** are calculated in `internal/ee/service/coupon_application.go:prepareCouponApplications` for invoices, previews, the wallet balance and proration, which (except proration) pick them in `internal/ee/service/coupon_selection.go:selectInvoiceCoupons`. A line coupon discounts each charge of its line whose own period it covers; a whole-subscription coupon follows the billing cycle. The wallet balance counts percentage coupons only, because a fixed amount waits for the invoice. The customer portal's page for one wallet uses the older `internal/ee/service/wallet.go:GetWalletBalance`, which takes no coupons off. Usage analytics has its own in `internal/ee/service/analytics_discount.go:ApplyAnalyticsDiscounts`, and ARR has its own in `internal/ee/service/arr_pricing.go`. All of these take the amount off through `internal/domain/coupon/model.go:ApplyDiscount`. The usage breakdown does not: when discounts are asked for, it multiplies the unit price by `internal/ee/service/usage_analytics.go:couponFactor`, which covers recurring percentage coupons only.
- **Meter filters** are checked at two different times. `internal/ee/service/meter_usage_tracking.go:countsTowardsMeter` checks them once, when the event is counted, so a filter changed later does not affect usage already counted. The older path and the subscription usage endpoint read raw events and apply today's filters to all of them, through `internal/domain/meter/model.go:UsageQueryFilters`. That returns only the filters an event has to match. `internal/ee/service/event.go:GetUsageByMeter` adds the filters that leave events out, from `internal/domain/meter/model.go:ExclusionFilters`. A new raw-event query needs both. A meter that uses an expression is the exception there: its usage was filtered when it was counted.
