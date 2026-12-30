# Subscription

A customer's running agreement to a plan. It holds the clock (anchor, current period, timezone), the state, and who pays. The charges are its [line items](line-item.md).

Last checked against `e76989e96` on 2026-12-30. Struct: `internal/domain/subscription/model.go:Subscription`. Flow: [subscription lifecycle](../../FLOWS/subscription-lifecycle.md).

## Why it is shaped this way

- **It has one current period, not a history.** Past periods exist only on invoices. Anything that bills an old period reloads line items by the invoice's own period start, because the subscription has already moved on.
- **Type decides who bills.** `standalone` and `parent` bill themselves. `inherited` has no line items and never bills. `grouped_invoicing` has its own line items but bills inside its parent's invoice. `delegated_invoicing` is in the enum but no code assigns it: a subscription billed to another customer has `InvoicingCustomerID` set and keeps its own type, so a `parent` can have one too.
- **Pricing mode decides where line items come from.** `manual` stores them. `latest` derives them from the plan's price history on every read. See [plan price resolution](../../FLOWS/billing.md#plan-price-resolution).

## Connected to

| Link | Object |
|---|---|
| Owns | [Line items](line-item.md), pauses, phases, schedules, add-on associations, credit grants |
| Owned by | Customer (`CustomerID`), plan (`PlanID`), parent subscription (`ParentSubscriptionID`) |
| Joined by | [Invoice](invoice.md) through `SubscriptionID`. `InvoicingCustomerID` decides whose name is on it |

## If you change this

**Hits**

- **A status.** The live renewal job selects `active` and `paused` only, in `internal/temporal/activities/subscription/schedule_subscription_billing_activities.go:ScheduleBillingActivity`. Plan price sync has its own list (active, trialing, draft, incomplete) in `internal/repository/ent/plan_price_sync_v2.go:ListPlanLineItemsToCreateV2` and again in `internal/repository/ent/plan_price_sync_v2.go:CountUnsyncedSubscriptions`. Customer and plan deletion treat everything except cancelled as in use.
- **A type.** The renewal job selects `standalone` and `parent` only. Compute skips `inherited` and `grouped_invoicing` in `internal/ee/service/invoice.go:ComputeInvoice`. `internal/types/subscription.go:SubscriptionTypesWithLineItems` feeds plan price sync.
- **Period dates.** Children do not follow by themselves: `internal/temporal/activities/subscription/update_billing_period_activities.go:UpdateCurrentPeriodActivity` writes grouped children explicitly. The invoice for a period is found by its exact dates, so moving an end date also has to move the open draft with `internal/ee/service/invoice.go:MoveCycleDraft`.
- **Renewal.** The live path is `internal/temporal/workflows/subscription/process_subscription_billing_workflow.go:ProcessSubscriptionBillingWorkflow`; a schedule in `internal/temporal/service/schedules.go` runs every two minutes and starts one for each due subscription. One run starts at most `temporal.max_workflows_per_cron_run` of them (500 when it is unset or 0), and the rest wait for the next run. `internal/ee/service/subscription.go:processSubscriptionPeriod` is left over and has no schedule. **Many tests still call it**, so a passing renewal test may not cover the live path. Its workflow can still be started by hand from Temporal, so check with a maintainer before deleting it.
- **Cancel, pause or trial end on a parent.** Each has its own cascade to children, for example `internal/ee/service/subscription.go:CascadeCancelToInheritedSubscriptions` and `internal/ee/service/subscription.go:CascadeCancelToGroupedInvoicingSubscriptions`.
- **Any subscription event you publish or drop.** ARR recomputes from `internal/types/webhook.go:ARRTriggerWebhookEvents` and accounting from `internal/types/webhook.go:AccountingTriggerWebhookEvents`. A state change that publishes nothing leaves both stale.

**Does not hit**

- **Finalized invoices.** Changing a subscription never rewrites one.
- **Fields that `Update` does not save.** `internal/repository/ent/subscription.go:Update` ignores a changed plan, pricing mode, currency or billing period without an error. A plan change goes through `internal/repository/ent/subscription.go:UpdatePlan`.
- **Vendor subscriptions.** The integration consumer reacts to `subscription.created` only, in `internal/integration/events/handler.go:NewHandler`.

## Who writes it

| Writer | What |
|---|---|
| `internal/ee/service/subscription.go:CreateSubscription` | Creation, with its line items |
| `internal/temporal/activities/subscription/update_billing_period_activities.go:UpdateCurrentPeriodActivity` | Renewal |
| `internal/ee/service/subscription_change_v2.go:ExecutePlanChange` | Plan change on the same subscription |
| `internal/ee/service/subscription_change.go:ExecuteSubscriptionChangeInternal` | v1 plan change, which creates a new subscription |
| `internal/ee/service/subscription.go:HandleSubscriptionActivatingInvoicePaid` | Activation when an invoice is paid |
| `internal/repository/ent/subscription.go:MarkOverdueGatedSubscriptionsIncomplete` | A bulk SQL update to `incomplete` that bypasses the service |

A starting point for finding the others:

```bash
git grep -niE '(sub|subscription)repo\.(create|update|delete|activate|mark)|\.subscription\.(create|update|delete)[a-z]*\(|update +subscriptions( |$)' -- 'internal/**/*.go' 'scripts/**/*.go' ':!*_test.go' ':!internal/testutil'
```
