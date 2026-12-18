# Advance Invoices: Implementation Plan

- **Author:** Tsage
- **PRD:** [Advance Invoices](https://github.com/flexprice/flexprice/blob/871519b279b002bd739b00113d1edd00d06ad160/docs/design/2026-11-19-advance-invoices-prd.md)
- **Status:** Phase-one scope

## 1. What we build

One tenant and environment setting, `renewal_invoice_lead_days` in `subscription_config`.

- **Setting is `0` or missing.** Standard billing continues. At renewal, the cycle invoice bills the closing period’s arrears and usage plus the next period’s advance charges.
- **Setting is `>= 1`, and the subscription is eligible** (section 2). The existing two-minute billing run issues one `SUBSCRIPTION_RENEWAL` invoice for the next period’s advance charges. At rollover, the cycle invoice bills the closing period’s arrears and usage. An empty cycle invoice is skipped.

The setting is an integer and defaults to zero. Only the renewal activity reads it. Rollover and payment checks use the invoice for the period, even if the setting changes after issuance.

## 2. Eligibility and schedule

Let `[W, X)` be the closing period and `[X, Y)` the next period.

- Eligible subscriptions are active, renew into the next period, and have only advance charges on their own applicable line items in `[X, Y)`. Lead days must be shorter than both billing periods.
- Standalone subscriptions and parents can receive renewal invoices. Use the existing grouping rules to include each grouped child’s applicable advance charges on the parent’s renewal. Charges in arrears stay on the usual cycle invoice. A child that has ended by `X` contributes no advance charges for `[X, Y)`.
- After dispatching the usual rollovers, the existing two-minute billing run raises renewals while `X - lead days <= now < X`. It reads settings and does invoice work within each tenant and environment. Bound renewal work on the shared schedule. A later tick can pick up missed work within the window.
- The subscription and period identify one renewal. Repeat ticks use the same invoice. A voided renewal is final for that period.

## 3. Issue and collect the renewal

1. Bill applicable advance charges from saved line items, including future-dated ones. A recurring line overlaps `[X, Y)` when `start < Y` and its end is unset or `end > X`. If the old line ends at `X` and its replacement starts at `X`, only the replacement applies. The existing billing rules determine amounts within that window.
2. Use the existing invoice flow for creation, finalization, sync and collection. Keep manual finalization where configured. If creation is interrupted, a later tick can resume the same draft within the lead window.
3. Keep the same due date and grace period the normal renewal would have had. For a June 1 renewal with five lead days, the first eligible date is May 27. NET 0 is still due June 1.
4. A payment or failed charge before `X` leaves the closing period’s subscription status and grants alone.

## 4. Roll over at X

1. Roll the subscription to `[X, Y)` through the existing billing workflow, paid or unpaid.
2. When computing or recomputing the closing cycle invoice for `[W, X)`, use the renewal for `[X, Y)` to decide who bills the advance charges. Grouped children use their parent’s renewal. A renewal with computed charges, including a draft awaiting manual finalization or a renewal that was issued and later voided, excludes those advance charges from the cycle. An empty cycle is skipped.
3. If the window was missed, the renewal was empty, or its charges were never computed by `X`, the cycle bills the applicable advance charges. Once the cycle takes over at the boundary, an unfinished renewal cannot later bill for that period.
4. If a renewal remains unpaid after its due date plus the configured grace period, the existing overdue-invoice sweep can mark the payment-gated subscription incomplete. Any separate payable cycle balance follows the existing payment rules.

## 5. Subscription changes

- A change is reflected at issuance when its line items are already saved and apply to `[X, Y)`. Pending plan changes apply on schedule. The renewal has no separate pricing step for a pending plan change.
- After issuance, the renewal keeps its charges. Immediate changes use the existing current-period proration rules.
- The tenant handles any correction for the upcoming period. Use a credit note or void to correct the renewal, or issue a supplemental invoice when more is owed. A void leaves no replacement renewal for that period.

## 6. Future scope

- Manual trigger and preview.
- Pricing pending plan changes before their line items exist, and automatically settling differences after issuance.
- Customer and subscription overrides, payment terms based on the issue date, multiple advance periods, arrear charges on early invoices, and requesting payment before creating an invoice.
- Automatic recreation of a renewal after subscription changes.

## 7. Verification

- Check zero and missing settings, eligibility, the lead window, and one invoice across repeated ticks.
- Check standalone and grouped renewals, including a grouped child that ends by `X`.
- Check saved line items starting and ending at the boundary and a pending plan change that has yet to write its line items.
- Check an existing cycle draft, an interrupted renewal at `X`, an empty renewal, a voided issued renewal, and an invoice awaiting manual finalization.
- Check payment before and after `X`, an outstanding cycle balance alongside a renewal, and the existing due-date and grace rules.
- Check upgrades and downgrades after issuance follow the usual subscription change flow while the renewal keeps its charges.

## 8. Decisions

- **Payment gating.** For a payment-gated subscription, a renewal invoice with computed advance charges is the only invoice used to gate access and recurring wallet credits for that period. Paying the renewal can restore access and release those credits while the closing cycle's usage balance is still outstanding. The cycle balance remains payable. When the cycle bills the advance charges, its existing payment rules apply.
- **Open cycle drafts.** The cycle draft calculation also reads the lead-days setting. While the period is open, positive lead days keep the next period's advance charges out of the draft, including when an existing draft is recomputed. At rollover, the fallback in section 4 applies.
