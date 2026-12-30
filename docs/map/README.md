# Billing map

What a change to a billing object reaches. Read this page, then open the card for the object you are changing.

This is a pilot that covers four objects. It does not describe how a flow runs; [docs/FLOWS](../FLOWS/README.md) does that, and the cards link there. When a card and the code disagree, the code is right and the card is a bug: fix it in the same PR.

| Card | The object in one line |
|---|---|
| [subscription](billing/subscription.md) | A customer's running agreement to a plan, and the clock its billing periods run on |
| [line item](billing/line-item.md) | One charge on a subscription: which price, from when, until when |
| [price](billing/price.md) | A rate, and the version history of that rate |
| [invoice](billing/invoice.md) | The bill for one period, first as a recomputable draft and then as a document |
| [usage to money](billing/usage-to-money.md) | Not an object: every place that turns usage into an amount |

## If you are changing…

| Change | Open | Do not miss |
|---|---|---|
| How usage is priced, or a new consumer of usage | [usage to money](billing/usage-to-money.md), [price](billing/price.md) | Four results do their own pricing instead of using the invoice engine, and two still use an older path |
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

## Keeping it true

- Cite code as `<path>.go:Symbol` in backticks, never by line number. `make check-agent-docs` fails when the file no longer declares the symbol.
- That check proves a name exists, not that a claim is right. When you change what a card describes, re-read its **Hits** and **Does not hit** lists.
- A card holds what you cannot see from the struct: who else writes it, what copies it, what a change reaches. Do not list fields or explain a flow. About 60 lines is enough.
- The writer tables name the writers worth knowing about, not all of them. The search under each table finds the rest.
- Each card names the commit it was last checked against. Move that forward only after re-reading the claims.
