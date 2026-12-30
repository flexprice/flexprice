# Invoice

The bill for one customer and, usually, one billing period. As a draft it is a calculation that can be repeated. Once finalized it is a document.

Last checked against `e76989e96` on 2026-12-30. Struct: `internal/domain/invoice/model.go:Invoice`. Flow: [invoice lifecycle](../../FLOWS/invoice-lifecycle.md), which has the state table.

## Why it is shaped this way

- **Created empty, then computed.** `internal/ee/service/invoice.go:CreateDraftInvoiceForSubscription` writes a zero-amount row, and `internal/ee/service/invoice.go:ComputeInvoice` fills it. Compute reads ClickHouse before it takes the row lock, then checks the state again under the lock.
- **One invoice per subscription, period and billing reason.** The idempotency key and `GetForPeriod` both enforce it in `internal/ee/service/invoice.go:CreateEmptyDraftInvoice`. A caller that passes its own key takes over that responsibility.
- **Wallet credits wait for finalize.** For a subscription invoice, compute applies coupons only. Credits and tax are applied in `internal/ee/service/invoice.go:performFinalizeInvoiceActions`, so computing a draft does not spend a customer's balance. The exception is credit about to expire, which is applied to the open draft and kept when it is computed again. One-off and credit invoices apply both at compute.
- **Two statuses.** `InvoiceStatus` is the document and `PaymentStatus` is the money. A subscription invoice with nothing to bill becomes `SKIPPED`, which can still be computed again. The invoice that opens a trial is the exception.

## Connected to

| Link | Object |
|---|---|
| Owns | `InvoiceLineItem`, applied taxes, applied coupons |
| Owned by | Customer, and a [subscription](subscription.md) when it has one |
| Pointed to by | Payment, refund, credit note, wallet transaction, checkout session, billing instalment |

## If you change this

**Hits**

- **What an invoice charges.** Compute, recalculate, preview and revenue facts share `internal/ee/service/billing.go:PrepareSubscriptionInvoiceRequest`, but they enter at different reference points, and each is a separate `case` in that function. Check every one.
- **A new kind of billed row.** Computing a draft again matches old rows to new ones by the key in `internal/ee/service/invoice.go:reconcileLineItems`. If two rows can share a key, one of them is added again on every recompute, so extend the key.
- **What finalize does.** There are two paths. `internal/ee/service/invoice.go:performFinalizeInvoiceActions` is the usual one. `internal/ee/service/payment_processor.go:handleInvoicePostProcessing` finalizes a draft that a payment has just settled, without calling the first, so a new step has to be added to both. After the transaction commits:

  | Reaction | Where |
  |---|---|
  | Webhook and revenue facts | `internal/ee/service/revenue_hooks.go:notifyInvoiceFinalized` |
  | Push to vendors | `internal/integration/events/handler.go:NewHandler`. The sync step in the invoice workflow is commented out on purpose |
  | Journal entries | `internal/ee/service/accounting_events.go:handleInvoice` |
  | Customer email | `internal/ee/service/email_events.go` |
  | Subscription activation, when nothing is left to pay | `internal/ee/service/invoice.go:HandleIncompleteSubscriptionPayment` |

- **What void does.** `internal/ee/service/invoice.go:VoidInvoice` also returns what the customer paid, credits included and earlier refunds deducted, to the wallet, reschedules instalments, closes payment links, voids the invoice at each vendor, fails a pending credit purchase and reverses filed tax. Vendor voids are direct calls, not reactions to the event.
- **A new way to void or fully pay an invoice.** It has to call `internal/ee/service/payment.go:VoidOpenPaymentLinks`, or the customer can still pay through an old link. It skips links owned by a checkout session. Checkout closes those itself when the session ends unpaid, but only for Stripe (`internal/types/checkout.go:ClosesLinkOnSessionEnd`), and a failed close is only logged.
- **Totals.** Compute, finalize, line-item edits, credit notes, refunds, payments and expiring credits each write them. `Total`, `AmountDue` and `AmountRemaining` move together.
- **A new field.** Search for `dto.CreateInvoiceRequest{` to find the code that builds an invoice. The empty draft gets only some of its fields. `internal/api/dto/invoice.go:ToDraftRequest` copies them, and `internal/ee/service/invoice.go:CreateDraftInvoiceForSubscription` sets them for a subscription. Add the field there if the draft needs it. Then set it in `internal/api/dto/invoice.go:ToDraftInvoice` and `internal/api/dto/invoice.go:ToInvoice`, save it in the create and update lists of `internal/repository/ent/invoice.go`, and load it in `internal/domain/invoice/model.go:FromEnt`. Customers see it only if it is also in `internal/webhook/dto/invoice.go:NewInvoice` or the PDF data in `internal/ee/service/invoice.go:getInvoiceDataForPDFGen`.
- **Who can touch it.** An open checkout or an event deletion blocks changes, in `internal/ee/service/invoice_checkout.go:isInvoiceGatedOnCheckout` and `internal/ee/service/invoice_event_deletion.go:isInvoiceGatedOnEventDeletion`. A new write path has to ask as well.

**Does not hit**

- **A manually edited invoice.** Compute refuses it. `IsManuallyEdited` can be set but never cleared, because `internal/repository/ent/invoice.go:Update` only writes `true`.
- **The subscription's period.** Finalizing or voiding does not move it. Renewal does.
- **Vendors, on a draft change.** `invoice.update` reaches Tabs only.
- **The original, when a finalized invoice is edited.** `internal/ee/service/invoice_line_item_edit.go:voidAndRecreateDraftForEdit` voids it and starts a new draft.

## Who writes it

| Writer | What |
|---|---|
| `internal/ee/service/invoice.go:ComputeInvoice`, `internal/ee/service/invoice.go:FinalizeInvoice`, `internal/ee/service/invoice.go:VoidInvoice` | The lifecycle |
| `internal/ee/service/payment_processor.go:handleInvoicePostProcessing` and `internal/ee/service/invoice.go:ReconcilePaymentStatus` | Payment results |
| `internal/ee/service/credit_adjustment.go:ApplyExpiringCreditToInvoice` | Expiring wallet credits applied to an open draft |
| `internal/ee/service/creditnote.go:RecalculateInvoiceAmountsForCreditNote` | Credit notes |
| `internal/ee/service/invoice_line_item_edit.go:UpdateLineItem` | Manual edits |
| `internal/integration/chargebee/invoice.go`, `internal/integration/stripe/invoice_sync.go`, `internal/integration/zoho/invoice.go` and other vendors | Vendor ids, links and sometimes tax, **straight to the repository** |

A starting point for finding the others:

```bash
git grep -niE 'invoice(lineitem)?repo\.(create|update|delete|add|remove|assign|set)|\.invoice(lineitem)?\.(create|update|delete)[a-z]*\(|update +invoices( |$)' -- 'internal/**/*.go' 'scripts/**/*.go' ':!*_test.go' ':!internal/testutil'
```
