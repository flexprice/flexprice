# Advance Invoices: Implementation Plan

- **Author:** Tsage
- **PRD:** `docs/design/2026-11-19-advance-invoices-prd.md` (PR #3506)
- **Base:** `origin/develop`
- **Status:** Implemented, with tests. In review.

---

## 1. What we build

One tenant x environment setting, `renewal_invoice_lead_days` in `subscription_config`, applies to every subscription in that environment.

- **Setting is `0` or missing.** Nothing changes. At `X` the `SUBSCRIPTION_CYCLE` invoice for `[W, X)` carries the current period's arrear and usage charges plus the next period's advance charges, as today.
- **Setting is above `0`, and the subscription is eligible** (section 4). The next period's advance charges go on their own invoice, with billing reason `SUBSCRIPTION_RENEWAL`, for `[X, Y)`. The existing 2-minute subscription billing run raises it once `X - lead days` is reached. It is finalized, synced and charged straight away through the existing invoice paths. The `SUBSCRIPTION_CYCLE` invoice at `X` then carries only the current period's arrear and usage charges. If it has none, it is skipped.

The invoice is available to pay earlier, but the grace period doesn't move. The due date still counts from the renewal date `X`, so grace and auto-cancellation fall exactly where they would without the setting.

Every check that today confirms a renewal through the cycle invoice uses the renewal invoice when one exists for the period. The checks' logic doesn't change.

Only the renewal invoice activity reads the setting. Everything after creation (the cycle invoice, plan change settlement, payment checks) only checks whether a `SUBSCRIPTION_RENEWAL` invoice exists for the period. Only this flow creates that billing reason.

---

## 2. End-to-end flow

`W` = current period start, `X` = renewal date (current period end, stored as the next period's start), `Y` = next period end.

Example: a May 1 to June 1 period with 5 lead days. The renewal invoice for June is raised from May 27 00:00, and with NET 0 it is due June 1, the same as today.

1. **Daily, during `[W, X)`.** The draft-and-compute job keeps the cycle draft for `[W, X)` up to date, as today. Once a renewal invoice exists, the next recompute drops the advance charges from it (section 6).
2. **From `X - lead days`. 2-minute billing run** (section 4). `RaiseRenewalInvoicesActivity` raises the `SUBSCRIPTION_RENEWAL` invoice for `[X, Y)` from the current subscription line items, even if a plan change is pending. The invoice is finalized, numbered, synced and charged (section 5).
3. **`[X - lead days, X)`. Payment window.** Payments are recorded against the renewal invoice. The subscription doesn't change. The customer is still in a paid period, so a failed charge here doesn't mark the subscription incomplete.
4. **`X`. Billing workflow** (`ProcessSubscriptionBillingWorkflow`).
   - Step 3 creates the cycle draft for `[W, X)`, as today.
   - Step 4 rolls the period to `[X, Y)`, as today, paid or not.
   - Step 6 applies any pending plan change. If a renewal invoice for `[X, Y)` exists and isn't voided, the difference between the new plan and what the renewal invoice charged is billed on a new invoice or credited on the renewal invoice (section 7).
   - Step 7 computes and finalizes the cycle invoice with arrear and usage charges only. It is skipped if empty.
5. **From `X`. Payment gating** (payment-gated subscriptions only, section 8). An unpaid renewal invoice holds the new period's credit grants and marks the subscription incomplete under the existing rules. Paying it releases the grants and reactivates the subscription.
6. **`due date + grace days`. Auto-cancellation**, unchanged. The due date counts from `X`, so the grace period never ends inside the period the customer already paid for.

---

## 3. Setting

`RenewalInvoiceLeadDays int` (`renewal_invoice_lead_days`), added as the last field of `SubscriptionConfig` in `internal/types/settings.go`. `0` or missing means off. Validation is `omitempty,min=0`.

`GracePeriodDays` and `AutoCancellationEnabled` stay as they are. There are no customer or subscription overrides, because the PRD's scope doesn't include them.

---

## 4. Raising renewal invoices

There is no new workflow or schedule. The existing `ScheduleSubscriptionBillingWorkflow`, which runs every 2 minutes, gets one more activity after `ScheduleBillingActivity`:

1. `ScheduleBillingActivity` runs unchanged. It dispatches `ProcessSubscriptionBillingWorkflow` for subscriptions past period end.
2. `RaiseRenewalInvoicesActivity` (end of `schedule_subscription_billing_activities.go`) raises the renewal invoices that are due. If it fails, the error is logged and the workflow still returns the rollover result.

**`RaiseRenewalInvoicesActivity`:**

1. Calls `SubscriptionService.ListRenewalInvoiceDueSubscriptions`:
   - Reads every environment's `subscription_config` (`SettingsRepo.ListAllTenantEnvSettingsByKey`) and skips environments where `renewal_invoice_lead_days` is `0` or missing. `0` is the default, so nothing changes for anyone who hasn't turned it on.
   - For each remaining environment, lists active, published subscriptions with the existing `SubRepo.ListAll` and `TimeRangeFilter.EndTime = now + lead days`, which the repo applies as `current_period_end <= now + lead days`.
   - Skips a subscription whose `current_period_end` is not after `now`. The period rollover bills a renewal date that has passed. Together this is `now < current_period_end <= now + lead days`.
   - Drops a subscription that already has a renewal invoice for `X` (`findRenewalInvoice`).
2. For each subscription returned, builds a context with its tenant, environment and user and calls `SubscriptionService.RaiseRenewalInvoice`, recording a heartbeat after each one. A failure is logged and doesn't stop the next subscription. The subscription is picked up again on the next run.

`RaiseRenewalInvoice` reads the setting again, checks for an existing invoice, runs the eligibility check, and only then creates the invoice. An ineligible subscription is logged at Info and skipped. Subscriptions with arrear charges stay in the listing during the lead window, so they are checked and skipped on every run until `X`.

**Missed subscriptions are safe.** If a subscription gets no renewal invoice before `X`, the listing stops returning it, and the cycle invoice at `X` bills its advance charges as today.

**Already raised.** `findRenewalInvoice` looks for a `SUBSCRIPTION_RENEWAL` invoice with `period_start = X` in **any** status, voided included. The existing duplicate check ignores voided invoices (`GetByIdempotencyKey`, `ExistsForPeriod` and the partial unique index all exclude `VOIDED`). Without this, the run would recreate a renewal invoice the tenant just voided.

**Eligibility** (`renewalInvoiceIneligibility`). An ineligible subscription bills at `X` through its cycle invoice.

| Check | Why |
|---|---|
| Subscription is active, not cancelling at period end, and doesn't end at or before `X` | It must renew into the next period. |
| Every published line item active in `[X, Y)` has invoice cadence `ADVANCE` | PRD scope, "advance charges only". An arrear item ending at `X` doesn't count. |
| `X - lead days` is after the current period start, and `X + lead days` is before `Y` | PRD rule: lead days shorter than the current and the next period. A first period shorter than lead days isn't invoiced early. |

The next period `[X, Y)` comes from `renewalInvoicePeriod`, which runs `NextBillingDate` from `X` with the subscription's anchor, period, end date and timezone.

A pending plan change doesn't make a subscription ineligible. The renewal invoice bills the current plan, and the change settles at `X` (section 7). Scheduled changes never take plan change v2's reset path (`anchorAtEffect` is false for a deferred request), so a change of billing period settles the same way.

---

## 5. Creating the renewal invoice

`RaiseRenewalInvoice` calls `CreateSubscriptionInvoice` with:

| Field | Value |
|---|---|
| `PeriodStart`, `PeriodEnd` | `X`, `Y` (`renewalInvoicePeriod`) |
| `ReferencePoint` | `ReferencePointPeriodStart`, which bills only the advance charges for the given period. It's the same path `SUBSCRIPTION_CREATE` uses. |
| `BillingReason` | `SUBSCRIPTION_RENEWAL` |
| flow type | `InvoiceFlowRenewal`. A failed charge doesn't block the flow. |

The invoice is built from the subscription's current line items, so every invoice line links to a real subscription line item. That one call runs draft, compute, finalize (credits, tax, number, `invoice.update.finalized`, which triggers integration sync) and payment. Billing entity scoping happens inside the invoice paths (`ScopeToInvoice`).

**Code changes:**

1. **New billing reason.** `InvoiceBillingReasonSubscriptionRenewal` added at the end of the reason const block in `internal/types/invoice.go`, and at the end of the `Validate()` and `IsPaymentGatingAllowedInvoiceReason()` lists. `billing_reason` is a plain string column, so there's no migration.
2. **Reference point from the reason.** `subscriptionReferencePoint` maps `SUBSCRIPTION_RENEWAL` to `ReferencePointPeriodStart`, so a recompute bills advance charges only.
3. **Issue date and due date.** `IssueDateFor` returns nothing for the new reason, so the issue date is the creation time (`X - lead days` or later). At finalize, `issueSubscriptionInvoice` counts a renewal invoice's payment terms from its `period_start` (`X`) instead of the issue date. So the due date is `X + payment terms`, the same date the cycle invoice would have had, and the grace period stays where it was.

**No duplicates.** The period check `GetForPeriod` and the idempotency key both include the billing reason. So the renewal invoice for `[X, Y)` doesn't collide with the cycle invoice for `[W, X)`, or with the cycle invoice for `[X, Y)` created at `Y`.

---

## 6. Cycle invoice at `X`

In `PrepareSubscriptionInvoiceRequest`, case `ReferencePointPeriodEnd`, the cycle invoice excludes next-period advance lines covered by the renewal invoice or a scheduled plan change settlement. Grouped child lines use the parent renewal invoice. The cycle invoice bills `CurrentPeriodArrear` and any uncovered advance charges. This applies to daily draft recomputes and final computation at rollover.

Coverage is based on the invoice and its computed lines. If renewal computation never finishes before rollover, the cycle invoice bills the advance charges.

**Voided renewal invoice.** Per the PRD, "a void is final. No new invoice is created for that period."
- The cycle invoice excludes the advance charges covered by the voided renewal, and the billing run doesn't raise another renewal invoice.
- Voiding already refunds `AmountPaid + TotalPrepaidCreditsApplied`, less anything already refunded, to the customer's wallet. No credit note is issued on top of that.
- Recalculate is unchanged and isn't used to replace a renewal invoice.

---

## 7. Scheduled plan change at `X`

The renewal invoice always bills the current plan, and it is never voided or recreated for a plan change. When a scheduled change runs at `X`, the difference between the new plan and what the renewal invoice charged is settled against it.

The change itself runs as before, with `ProrationBehaviorNone`. After it commits its line items, `executePlanChangeAt` calls `settleRenewalInvoiceForPlanChange` (end of `subscription_change_v2.go`). It does nothing unless the change runs from a schedule, at the subscription's current period start (the period has already rolled to `[X, Y)`), and a renewal invoice for `X` exists that isn't voided.

1. **What was charged.** The renewal invoice's line items, at the old plan's prices.
2. **What the new plan costs.** `PrepareSubscriptionInvoiceRequest` on the updated subscription for `[X, Y)` with `ReferencePointPeriodStart` and `ExcludeInvoiceID` set to the renewal invoice, so the duplicate filter doesn't drop charges the renewal invoice already holds.
3. **Unchanged charges cancel.** A charge with the same price and amount on both sides (an add-on the change didn't touch, for example) is left out. Only replaced lines are compared.
4. **Settle the difference** (new charges minus the replaced charges, after discounts and before tax, in the renewal invoice's currency):
   - **New plan costs more.** `raiseRenewalDifferenceInvoice` creates a one-off invoice (`SUBSCRIPTION_UPDATE`) for `[X, Y)`, shaped like today's proration invoice: charge lines for the new plan and credit lines for what the renewal invoice charged, netting to the difference. It is added to the plan change's changed invoices, so `attemptPlanChangePayment` charges it. Tax and discounts are computed as on any invoice.
   - **New plan costs less.** `creditRenewalInvoice` issues an `ORDER_CHANGE` credit note on the renewal invoice for the overcharge, spread over the replaced lines and capped at each line's amount. The credit note service picks the type from the payment status. A paid invoice gets a refund credit note (to the wallet by default), an unpaid one an adjustment that lowers the amount due. It runs `ValidateCreditNoteCreation` first. If the invoice can't take the credit (partly paid, or still a draft), it logs an Error with the IDs and leaves it to the tenant instead of failing the plan change.
   - **Same price.** Nothing.

Both use the idempotency key `renewal_plan_change_<invoice>_<schedule>`, so a retried schedule doesn't settle twice.

**No void guard.** A later void refunds only `AmountPaid + TotalPrepaidCreditsApplied - RefundedAmount`, which already accounts for a refund credit note, so voiding after a settlement doesn't double-count the credit.

**Departure from the PRD.** The PRD says "Scheduled changes that start at `X` ... are included when the invoice is created". Here the renewal invoice shows the current plan and the difference settles at `X`. The amount collected is the same.

---

## 8. Payment-gating checks

These apply only to payment-gated subscriptions, meaning `payment_behavior` is `allow_incomplete`, `default_incomplete` or `error_if_incomplete`. Each check answers "is this period's renewal paid?". Before, it read the cycle invoice. With a renewal invoice, the cycle invoice for an advance-only subscription is empty and skipped, and the code counts skipped as paid.

Rule for every check: **use the `SUBSCRIPTION_RENEWAL` invoice for the period if one exists, otherwise the `SUBSCRIPTION_CYCLE` invoice as before.** The checks don't read the setting. If they did, turning the setting off after a renewal invoice was raised would send them back to the skipped cycle invoice while the renewal invoice is still unpaid.

| # | Check | What it does | Change |
|---|---|---|---|
| 1 | Grant gate, `ShouldGateApplicationOnPayment` (`creditgrant.go`) | Holds a recurring grant for a new period until the latest cycle invoice ending at or before the grant's period start is paid or skipped. | First looks for a non-voided renewal invoice with `period_start` = grant period start. If found, it decides on its own (paid when skipped, succeeded or overpaid). Otherwise the existing query runs. |
| 2 | Paid handler, `HandleSubscriptionActivatingInvoicePaid` (`subscription.go`) | For a paid renewal-type invoice on a gated subscription, reactivates an incomplete subscription or releases held grants. Non-gated subscriptions return early. | The existing cycle early return is unchanged. A separate early return covers a renewal invoice on a non-gated subscription. A cycle invoice whose next period has a non-voided renewal invoice decides nothing and returns. If the renewal invoice is paid before `X`, the grants for `[X, Y)` aren't due yet. The grant cron applies them at `X` through check 1. |
| 3 | Failed charge, `MarkSubscriptionIncomplete` (`subscription.go`), called from `subscription_payment_processor.go` and the Stripe `invoice.payment_failed` webhook | A failed charge on a cycle invoice marks a gated subscription incomplete right away. | Accepts both reasons. The payment processor keeps its cycle check and adds a separate one for a renewal invoice. For a renewal invoice it does nothing while `now < period_start`, because the customer is still in a paid period. A failure reported after `X` marks it right away. The skipped-invoice release in `ComputeInvoice` is unchanged and stays cycle-only. A skipped renewal invoice needs no release, because check 1 already treats it as paid. A skipped cycle invoice whose next period has a renewal invoice reaches check 2 and returns there. |
| 4 | Overdue sweep, `markOverdueGatedIncompleteQuery` (`repository/ent/subscription.go`) and its in-memory version | Marks a gated subscription incomplete when a finalized, unpaid cycle invoice is past its due date and inside the grace window. | Matches `billing_reason IN ('SUBSCRIPTION_CYCLE', 'SUBSCRIPTION_RENEWAL')`. Nothing else changes. A renewal invoice's due date is `X + payment terms`, never before `X`, so it can't count while the customer is still in a paid period. This is what marks a renewal charge that failed before `X` (check 3's deferral), once it is past due. With payment terms above 0, that is later than a failed cycle charge, which is marked at failure. |
| 5 | Auto-cancellation, `ProcessAutoCancellationSubscriptions` | Cancels a subscription when any finalized, unpaid subscription invoice is past `due_date + grace days`. | No change. It has no billing reason filter, so renewal invoices are included. The due date counts from `X`, so it can't cancel before `X`. |

**The period roll is not gated.** `UpdateCurrentPeriodActivity` rolls to `[X, Y)` whether or not the renewal invoice is paid, as it does with the cycle invoice. "Not paid" means checks 1, 3 and 4 apply.

---

## 9. Not in this build

- **Manual trigger and preview** from the PRD. Renewal invoices are raised only by the billing run.
- **Payment terms counted from the issue date.** A renewal invoice's due date always counts from the renewal date.
- **Draft due date.** While a renewal invoice is still a draft, its provisional due date counts from `Y`. Finalize sets the correct one, and renewal invoices are finalized at once, so this only shows when `auto_finalize` is off.
- **Cancellation after the renewal invoice exists.** Nothing voids or credits an invoice for a future period automatically. `CalculateSubscriptionCancellationProration` runs only for immediate cancellations inside the current period. So cancelling during `[X - lead days, X)` leaves the renewal invoice as is, and the tenant voids it (which refunds to the wallet) or issues a credit note. After `X`, an immediate cancellation credits unused time from what each line item was billed, which includes the renewal invoice's lines.
- **New advance charges after the renewal invoice exists.** Advance line items added after renewal are collected on the cycle invoice if the renewal or a scheduled plan change did not cover them.
- **Credit notes in later prorations.** `GetBilledAmountsBySubscriptionLineItem` doesn't subtract credit notes. A second plan change inside `[X, Y)` after a downgrade credit note credits the full amount the renewal invoice billed. The same gap exists today for any credit note.
- **Swagger.** `make swagger` hasn't been run for the new billing reason and setting field.

---

## 10. Tests

New tests cover code no test exercised before. Existing tables are extended where the code under test already had one. All 83 cases pass, and the full `go test -race ./internal/...` run, `go vet` and `make lint-ci` pass.

| Test | Scenarios |
|---|---|
| `TestRenewalInvoiceIneligibility` (new, `subscription_test.go`) | Eligible advance-only subscription. Trialing, paused, incomplete. Cancelling at period end. Ending at `X` versus ending inside the next period. Arrear charge, arrear charge ending at `X`, deleted arrear charge. Lead days not shorter than the current or the next period. |
| `TestListRenewalInvoiceDueSubscriptions` (new) | Inside the lead window, at its edge, after it. Renewal date passed. Paused. Renewal invoice already raised. Voided renewal invoice is final. |
| `TestListRenewalInvoiceDueSubscriptionsWithoutLeadDays` (new) | Setting at `0` lists nothing. |
| `TestRaiseRenewalInvoice` (new) | One `SUBSCRIPTION_RENEWAL` invoice for `[X, Y)` with only the advance charge, total $10, issue date now (before `X`), due date `X + 7 days`. A second call raises nothing. Lead `0`, an arrear charge, an existing invoice and a voided invoice raise nothing. |
| `TestRaiseRenewalInvoicesActivity` (new, `already_started_test.go`) | A failed raise doesn't stop the next, and each runs in its own tenant and environment. |
| `TestScheduleSubscriptionBillingWorkflow_RaisesRenewalInvoices` (new) | The activity runs after the rollover dispatch. Its failure doesn't fail the workflow or change the rollover result. |
| `TestMarkSubscriptionIncomplete` (extended) | Renewal invoice charge fails before `X`: stays active. After `X`: incomplete. Past due: incomplete. |
| `TestProcessOverdueSubscriptionInvoices` (extended) | Renewal invoice within grace, not yet due, past grace. |
| `TestShouldGateApplicationOnPayment` (extended, `creditgrant_test.go`) | Unpaid renewal invoice defers over a skipped cycle invoice. Paid renewal invoice applies, also over an unpaid cycle invoice. Skipped renewal invoice applies. Voided renewal invoice falls back to the cycle invoice. Renewal invoice for another period is ignored. |
| `TestPrepareSubscriptionInvoiceRequest` (extended, `billing_test.go`) | With a renewal invoice for the next period, voided or not, the cycle invoice bills only the arrear charges ($15, 2 lines). The case without one still bills $25 with 3 lines. |
| `TestHandleSubscriptionActivatingInvoicePaidWithAdvanceRenewalInvoice` (new) | Paid cycle or renewal invoice reactivates a gated subscription. A cycle invoice leaves the period to its renewal invoice. A voided renewal invoice leaves the cycle invoice deciding. A non-gated subscription is untouched. |
| `TestExecuteScheduledV2_SettlesAgainstAdvanceRenewalInvoice` (new, `subscription_change_v2_scheduled_test.go`) | Upgrade from $20 to $50, paid or unpaid: one $30 difference invoice for `[X, Y)`. Downgrade to $5, paid: $15 refund credit note, invoice partly refunded. Downgrade, unpaid: $15 adjustment, $5 left to pay. Same price, voided renewal invoice, or no renewal invoice (plan change without the feature): nothing settled. |

---

## 11. Files changed

| File | Change |
|---|---|
| `internal/types/invoice.go` | New billing reason, list entries |
| `internal/types/settings.go` | `RenewalInvoiceLeadDays` on `SubscriptionConfig` |
| `internal/interfaces/service.go` | `ListRenewalInvoiceDueSubscriptions` and `RaiseRenewalInvoice` on `SubscriptionService` |
| `internal/temporal/workflows/subscription/schedule_subscription_billing_workflow.go` | Runs `RaiseRenewalInvoicesActivity` after `ScheduleBillingActivity` |
| `internal/temporal/activities/subscription/schedule_subscription_billing_activities.go` | `RaiseRenewalInvoicesActivity` appended at the end |
| `internal/temporal/registration.go` | Registers `RaiseRenewalInvoicesActivity` |
| `internal/repository/ent/subscription.go` | Overdue sweep matches both billing reasons |
| `internal/ee/service/billing.go` | Cycle invoice drops advance charges a renewal invoice holds |
| `internal/ee/service/invoice.go` | Reference point mapping, due date base. `findRenewalInvoice` appended at the end |
| `internal/ee/service/subscription.go` | Paid handler and `MarkSubscriptionIncomplete`. `renewalInvoicePeriod`, `renewalInvoiceIneligibility`, `ListRenewalInvoiceDueSubscriptions` and `RaiseRenewalInvoice` appended at the end |
| `internal/ee/service/subscription_payment_processor.go` | Separate failed-charge check for a renewal invoice |
| `internal/ee/service/creditgrant.go` | Grant gate reads the renewal invoice |
| `internal/ee/service/subscription_change_v2.go` | `settleRenewalInvoiceForPlanChange`, `raiseRenewalDifferenceInvoice` and `creditRenewalInvoice` appended at the end, called from `executePlanChangeAt` |
| `internal/testutil/inmemory_subscription_store.go` | Overdue sweep matches both billing reasons. The time range filter uses the current period, matching the ent repository, instead of `CreatedAt` |
| `internal/ee/service/subscription_test.go`, `creditgrant_test.go`, `billing_test.go`, `subscription_change_v2_scheduled_test.go` | Tests and fixtures from section 10 |
| `internal/ee/service/subscription_change_v2_test.go` | Plan change suite's service params get the credit note and refund repositories |
| `internal/temporal/workflows/subscription/schedule_subscription_billing_workflow_test.go` (new) | Workflow test for the new activity |
| `internal/temporal/activities/subscription/already_started_test.go` | Stub gets `ListRenewalInvoiceDueSubscriptions`, plus a recording stub and the activity test |
| `internal/integration/paddle/sync_service_test.go` | Mock gets the two new interface methods |
