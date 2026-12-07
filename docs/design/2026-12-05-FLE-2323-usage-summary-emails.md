# Usage Summary Emails Design

Status: **Proposed**
Date: 2026-12-05 · Revised 2026-12-07 after design review
Author: Paras Aghija
Ticket: [FLE-2323](https://linear.app/flexprice/issue/FLE-2323/explore-weekly-usage-update-emails-for-flexprice-customers)

---

## 1. Summary

A tenant turns on **usage summaries** in its email settings and picks a frequency (weekly, every 2 weeks, monthly
or quarterly) and a first send date and time. At every send time, each customer who receives a usage-based invoice
gets an email showing their current billing cycle so far, priced the way the invoice prices it:

- **One subscription:** the ten largest usage charges, an "Other usage" line, a comparison with the previous cycle at
  the same point, the credits the invoice will apply, and the estimated total.
- **Several subscriptions:** one section per subscription with its billing cycle and usage subtotal; the five largest,
  then a count of the rest. No combined total and no credits.

Each environment has its own Temporal schedule, kept in step with the setting. At each send time it starts one
workflow per customer on a rate-limited task queue; the workflow calculates the numbers and writes an email log row,
and the existing dispatcher sends it with a read-only portal link that works for 7 days. A send endpoint sends one
customer's summary on demand, and the settings screen previews the email with sample numbers.

The email only reads billing data. It never changes an invoice, a wallet or a subscription.

## 2. Problem statement

Customers on usage-based plans learn what they owe only when the invoice arrives:

- Usage can run well past what a customer expects for weeks, and the first sign is the invoice.
- A tenant who wants to warn customers has to build its own emails from the usage API or webhooks.
- The customer portal shows usage, but only to a customer who thinks to open it.

## 3. ERD and sequence

### 3.1 ERD

No new tables. The schedule is a new block in the existing email settings, recipients use one new contact person
tag, and every summary (sent, skipped or failed) is a row in the existing email log. Only the fields this feature
reads or writes are shown.

```mermaid
erDiagram
    SETTINGS ||--o{ EMAIL_LOGS : "schedules"
    CUSTOMERS ||--o{ SUBSCRIPTIONS : "receives the invoice for"
    SUBSCRIPTIONS ||--o{ SUBSCRIPTIONS : "parent of"
    CUSTOMERS ||--o{ WALLETS : "owns"
    CUSTOMERS ||--o{ EMAIL_LOGS : "receives"

    SETTINGS {
        string key "email_notification_config"
        json value "NEW usage_summary block"
    }
    CUSTOMERS {
        string id PK
        string email "fallback recipient"
        json contact_persons "email_types gains NEW usage_summary"
    }
    SUBSCRIPTIONS {
        string id PK
        string customer_id
        string subscription_type "decides who receives the invoice"
        string invoicing_customer_id "delegated invoicing"
        string parent_subscription_id "grouped invoicing, inherited"
        string currency "custom currency code when one is used"
        time current_period_start
        time current_period_end
    }
    WALLETS {
        string id PK
        string wallet_type "PRE_PAID counts as credits"
        string currency "matched to the subscription's currency"
        decimal balance
    }
    EMAIL_LOGS {
        string entity_type "NEW usage_summary"
        string entity_id "customer id and send time"
        string template_key "NEW usage_summary"
        string trigger "auto, or manual for the send endpoint"
        string delivery_status "queued, sent, skipped, failed, ..."
        string status_reason "why it was skipped or failed"
        json metadata "NEW usage_summary key: the numbers"
    }
```

### 3.2 Scheduled send

```mermaid
sequenceDiagram
    autonumber
    participant SCH as Environment's schedule
    participant FAN as Send workflow
    participant WF as Customer workflow (usage summary queue)
    participant BIL as Invoice preparation (preview, as of)
    participant DB as Email log
    participant DSP as Email dispatcher (every minute)
    participant R as Resend

    SCH->>FAN: Fire at the send time
    FAN->>FAN: Summaries still on, and no later send time passed?
    FAN->>FAN: Page active subscriptions, collect who receives each invoice
    loop Each invoice receiver
        FAN->>WF: Start (id carries customer and send time)
    end
    WF->>DB: Row for this customer and send time exists? Stop
    WF->>WF: Resolve recipients (none: skipped row, stop)
    loop Each subscription
        WF->>BIL: Usage lines, period start to send time
        opt Customer has one subscription
            WF->>BIL: Usage lines, same stretch of the previous period
        end
    end
    WF->>WF: Credits (one subscription only)
    WF->>DB: Write row: queued with the numbers, or skipped (no usage)
    DSP->>DB: Take queued rows by send class, oldest first
    DSP->>DSP: Summaries still on? Render, mint 7-day read-only portal link
    DSP->>R: Send
    R-->>DB: Delivery status (webhook)
```

### 3.3 Send endpoint

```mermaid
sequenceDiagram
    autonumber
    participant API as Tenant (API)
    participant SVC as Usage summary service
    participant WF as Customer workflow (usage summary queue)
    participant DB as Email log

    API->>SVC: POST /v1/customers/{id}/usage-summary/email
    SVC->>SVC: Emails on? Usage charges? A recipient? (no: 400)
    SVC->>WF: Start, as of now, trigger manual
    SVC-->>API: 202 with the email's entity id
    WF->>DB: Write row as in 3.2; the dispatcher sends it
```

## 4. How it works today

### 4.1 Customer emails

- Customer emails are switched on per environment in the `email_notification_config` setting (`enabled`,
  `attach_invoice_pdf`, `auto_send`).
- Every email is a row in `email_logs`. The row is the queue: it is written as `queued`, and the `email-dispatch`
  schedule sends queued rows every minute through Resend. One run sends up to 400 emails in total; environments take
  turns, and within an environment queued emails are taken by send class, then oldest first. A row still queued after
  24 hours is marked failed. Resend's delivery webhooks update the same row.
- Send classes: a manual send (a person or API call is waiting) is sent first, then automatic billing emails, then
  automatic informational emails. Each template declares the class of its automatic emails.
- Automatic emails (`trigger = auto`) are sent once per entity and template: a unique index on
  `(tenant, environment, entity_id, template_key)` for automatic rows. Manual sends dedupe on an optional
  `idempotency_key`. `entity_id` is free text up to 50 characters with no foreign key, so it can name something that
  is not a stored record. `metadata` is a map of strings.
- An automatic email with no recipient is written as `skipped` with the reason.
- Every email kind goes from `invoices+{tenant}@mail.flexprice.io` with the merchant's name and reply-to address.
- `POST /v1/invoices/{id}/email` sends an invoice email on demand, with optional `to`, `cc` and `idempotency_key`.

### 4.2 Recipients

A customer's contact persons are tagged with the kinds of email they receive (`invoice`,
`invoice_payment_reminder`). An email goes to every contact person tagged for its kind; if none is tagged, it goes to
the customer's own email address.

### 4.3 Usage, invoices and credits

- An invoice prices usage through invoice preparation, which reads usage and then applies free quota
  (entitlements), price tiers, billing-cadence windows, paused time and commitments. Run as a preview with an "as of"
  time, it prices usage up to that time and saves nothing. Credit expiry already runs it this way mid-cycle.
- A commitment true-up (the unused part of a minimum spend) is added as its own fixed line at the end of the period.
- When a subscription invoice is finalized, prepaid wallets of the invoice's customer in the subscription's currency
  (the custom currency when one is used) are applied to its usage lines. Only credits not expired by the end of the
  period count. Credits applied to the draft earlier, when they expired, count too.

### 4.4 Subscriptions in a hierarchy

| Type | Its invoice goes to |
|---|---|
| Standalone | Its own customer |
| Delegated invoicing | `invoicing_customer_id` |
| Parent | Its own customer; its usage already includes every inherited child |
| Inherited | Nobody; a placeholder whose usage counts on the parent |
| Grouped invoicing | Combined into the parent subscription's invoice |

### 4.5 Schedules and the portal

- Scheduled exports create one Temporal schedule per tenant task when it is saved, and pause or delete it with the
  task.
- Task queues take per-queue rate limits in `temporal.worker.queues.<queue>`.
- The customer portal opens with a signed session token for one customer, 1 hour by default. It allows writes:
  editing the customer, paying invoices, topping up the wallet, auto top-up, cancelling checkout and managing payment
  methods. Every write route passes the suspended-tenant guard.

Nothing tells a customer how their usage is tracking before the invoice.

## 5. Proposed solution

### 5.1 Setting and console

A `usage_summary` block inside `email_notification_config`:

```json
{
  "enabled": true,
  "usage_summary": {
    "enabled": true,
    "period": "MONTHLY",
    "period_count": 1,
    "first_send_at": "2026-12-15T12:00:00+05:30"
  }
}
```

| Field | Rule |
|---|---|
| `enabled` | Needs Send emails (`enabled`) on, the same rule `auto_send` follows |
| `period`, `period_count` | Weekly `WEEKLY`/1, every 2 weeks `WEEKLY`/2, monthly `MONTHLY`/1, quarterly `MONTHLY`/3 |
| `first_send_at` | Carries its UTC offset, taken from the browser; no separate time zone. Must be in the future when set or changed. For monthly and quarterly, its day of the month in UTC is the 1st to the 28th |

In regions with daylight saving the send moves by an hour for part of the year; India has none.

The console's Settings → Alerts & emails → Emails gains a **Usage summaries** group: the switch, frequency, first
send, the next send times, and Preview email (5.8). A contact person's "Receives" checkboxes gain **Usage summaries**.

### 5.2 Who receives a summary

Each subscription's numbers go to whoever receives its invoice (4.4). Child customers get no email of their own.

```mermaid
flowchart TD
    S[Active subscription with usage charges] --> T{Subscription type}
    T -->|Standalone or parent| C1[Its own customer]
    T -->|Delegated invoicing| C2[The invoicing customer]
    T -->|Grouped invoicing| C3[The parent subscription's customer, as its own section]
    T -->|Inherited| X[Skipped: its usage counts on the parent]
```

The recipients for that customer are the contact persons tagged `usage_summary`, otherwise the customer's own email.

### 5.3 When each send runs

| Case | Trigger | What happens |
|---|---|---|
| Scheduled send | The environment's schedule fires at a send time | The send workflow starts one customer workflow per invoice receiver (3.2) |
| Send endpoint | `POST /v1/customers/{id}/usage-summary/email` | One customer workflow, as of the moment of the call, `trigger = manual` (5.8) |
| Setting saved | `usage_summary` turned on or its frequency or first send changed | The schedule is created or its spec replaced; no past send time fires |
| Setting turned off | `usage_summary.enabled` set to false | The schedule is paused; workflows and the dispatcher stop the rest of a send in progress |

Each environment has one schedule, `usage-summary-{tenant}-{environment}`, on the cron task queue, following the
pattern scheduled exports use. The save and the schedule change succeed or fail together.

| Frequency | Schedule spec (UTC) |
|---|---|
| Weekly, every 2 weeks | Every 7 or 14 days, phased to `first_send_at` |
| Monthly, quarterly | Calendar: the day, hour and minute of `first_send_at`, every 1 or 3 months from its month |

```mermaid
stateDiagram-v2
    [*] --> Running: Summaries turned on
    Running --> Running: Frequency or first send changed, spec replaced
    Running --> Paused: Summaries turned off
    Paused --> Running: Turned on again with a future first send
```

The schedule skips overlapping runs. Its catch-up window is one interval, so a send missed while Temporal was down
still runs when it is back, late, with numbers as of its send time. The send workflow takes the send time from the
schedule's scheduled start time, not the clock, and first reads the setting fresh (not from the per-pod settings
cache): it stops if summaries are off or if a later send time has already passed, so with several missed sends only
the latest goes out.

### 5.4 Customer workflow

One workflow per invoice receiver, on a new `usage_summary` task queue. Each usage calculation is its own activity,
so the queue's rate limit caps ClickHouse load (5.10).

```mermaid
flowchart TD
    A[Customer workflow starts] --> B{Summaries on, and no row yet for this send time?}
    B -->|No| Z[Stop]
    B -->|Yes| C{Any recipient?}
    C -->|No| SK1[Skipped row: Customer has no email address]
    C -->|Yes| D[Price usage for each subscription]
    D --> E{Any usage this cycle?}
    E -->|No| SK2[Skipped row: No usage this billing cycle]
    E -->|Yes| F[Credits, for one subscription]
    F --> Q[Queued row with the numbers]
    D -->|Retries run out| FL[Failed row with the reason]
```

For each subscription:

1. Find the billing period that contained the send time: its current period, or the one before it if the
   subscription has renewed since the send time.
2. Price usage from that period's start to the send time through invoice preparation, as a preview as of the send
   time, and keep only the usage lines. The commitment true-up line is a fixed line, so it drops out.
3. For a customer with one subscription, also price the same stretch of the previous period: it starts one period
   earlier and runs for the same length of time.

Recipients are resolved before usage, so no calculation is spent on a customer who cannot be emailed.

### 5.5 What the email shows

All amounts are in the subscription's own currency, the custom currency when one is used.

| Known at the send time, so applied | Depends on how the cycle ends, so left out |
|---|---|
| Free quota used so far, price tiers reached, paused time so far, overage once a commitment is passed | Commitment true-up, future pauses or cancellations, whether an invoice is raised, fixed charges, taxes and coupons |

**One subscription**

| Part | Rule |
|---|---|
| Headline | The estimated total, how far through the billing cycle, and the days left |
| Rows | Usage charges with usage this cycle, the ten largest by amount |
| Other usage | Everything past the ten largest, as one line with its count and amount |
| Comparison | Each row against the same charge in the previous period at the same point. Left out when there is no previous period |
| Credits | Prepaid wallets of the invoice receiver in the subscription's currency, counting credits not expired by the period end, plus credits already applied to the period's draft when they expired; capped at the usage subtotal. Wallets are read, never debited |
| Estimated total | Usage subtotal minus credits |

**Several subscriptions**

| Part | Rule |
|---|---|
| Headline | The number of subscriptions |
| Each section | Plan name, start date, billing cycle, how far through it, days left, usage subtotal. A grouped-invoicing child subscription is its own section |
| Many subscriptions | The five with the largest subtotals, then "N more subscriptions" with a pointer to the portal and no amount |
| Not shown | Charge rows, comparison, credits, a combined total. Subscriptions can sit on different cycles, and a sum across them matches no invoice |

Every email has a "View usage" button that opens the hosted portal, read-only, on its Usage view (5.7). The footer
says the numbers are an estimate before taxes (for several subscriptions, subtotals before credits and taxes), as of
the send time. Subject: "Usage summary for {customer name}".

### 5.6 Email log row

| Field | Scheduled send | Send endpoint |
|---|---|---|
| `entity_type` | `usage_summary` | `usage_summary` |
| `entity_id` | `{customer_id}:{send time}`, send time as `YYYYMMDDTHHMM` UTC | `{customer_id}:{as of}`, same format |
| `template_key` | `usage_summary` | `usage_summary` |
| `trigger` | `auto` | `manual` |
| Dedupe | The existing once-per-entity index | The caller's `idempotency_key`, if given |
| `metadata` | Key `usage_summary`: the numbers as one versioned JSON string | Same |

`entity_id` stays within its 50 characters: a customer id is 31, plus 14 for the send time. The entity is this
customer's summary for this send time; it is not a stored record, which the column allows. `metadata` is a map of
strings, so the numbers are one JSON string, bounded at ten charges and an Other line, or five subscription sections.
The dispatcher never calculates, and a late or retried send shows exactly what was calculated:

```json
{
  "version": 1,
  "as_of": "2026-12-15T06:30:00Z",
  "subscriptions": [{
    "subscription_id": "subs_…", "plan": "Scale", "currency": "usd",
    "period_start": "2026-12-01T00:00:00Z", "period_end": "2027-01-01T00:00:00Z",
    "charges": [
      { "name": "LLM tokens", "unit_price": "$0.10 per 1K",
        "quantity": "840000", "amount": "84.00",
        "previous_quantity": "510000", "previous_amount": "51.00" }
    ],
    "other": { "count": 0, "amount": "0" },
    "subtotal": "84.00", "credits": "20.00", "estimated_total": "64.00"
  }],
  "other_subscriptions": { "count": 0 }
}
```

`charges`, `credits` and `estimated_total` are filled only for a customer with one subscription.

### 5.7 Dispatch

- The dispatcher gains a `usage_summary` composer. It checks again that summaries are on (a row queued before they
  were turned off is skipped with that reason), then renders the saved numbers in the shared email layout.
- `usage_summary` declares the **informational** send class, so a summary never delays the environment's invoice
  emails (4.1).
- Summaries come from `usage+{tenant}@mail.flexprice.io` on the same domain, with the merchant's name and reply-to.
  **Agreed deviation** from the single sender address every email kind uses today: a summary is not a bill, and
  customers' mail rules on `invoices+` would file it, or forward it to accounts payable, as one.
- The portal link is minted when the email is sent and never stored. It is a read-only session that lasts 7 days:
  - The portal session token gains a read-only flag.
  - A guard beside the suspended-tenant guard, on the same write routes, refuses a read-only session with 403: "This
    link can only view your account."
  - The portal hides its action buttons (Pay, Top up, auto top-up, Add or remove payment method, Edit details) in a
    read-only session.
  - A forwarded link shows invoices, wallet, subscriptions, usage, saved cards' last four digits and billing details,
    and changes nothing. The token is signed and not stored, so it cannot be revoked early; 7 days is its hard limit.

### 5.8 Send endpoint and preview

`POST /v1/customers/{customer_id}/usage-summary/email`, with the invoice email call's body:

```json
{ "to": ["finance@globex.com"], "cc": [], "idempotency_key": "…" }
```

| Rule | Detail |
|---|---|
| Recipients | All fields optional. Without `to`, the email goes to the customer's usual recipients (5.2) |
| Needs | Send emails on, not the usage summary schedule, so a tenant can send one before turning the schedule on |
| Refusals (400) | Emails off; no usage charges: "This customer has no usage charges to summarize."; no recipient |
| Response | `202` with the email's `entity_id`. The customer workflow runs on the same rate-limited queue, as of the moment of the call; a customer with hundreds of subscriptions would take too long inside a request |
| Console | No button in this version |

The Emails settings panel has a **Preview email** button. The backend renders the real template with sample numbers
and the tenant's own merchant name and sender address, so the preview cannot drift from what is sent. Nothing is
calculated or sent, and it works before summaries are turned on. The console shows it in a dialog, as the hosted
invoice preview shows its PDF.

### 5.9 Retries and failures

- **Already done:** an email log row for the customer and send time. A repeated customer workflow finds it and stops;
  a racing write hits the once-per-entity index and ends.
- **Retried:** each usage calculation, by Temporal. When retries run out, the workflow writes a `failed` row with the
  reason. That row holds the once-per-entity slot, so the summary for that send time is not sent again; the next send
  time is unaffected.
- **Not retried:** a queued row the dispatcher cannot send within 24 hours is marked failed, as for invoices.
- **Concurrent runs:** one schedule per environment skips overlapping runs; customer workflow ids carry the send time.
- **Turned off mid-send:** customer workflows that have not run stop at their first check; queued rows are skipped by
  the dispatcher.

### 5.10 Load, configuration and scope

- A customer with one subscription costs two usage calculations; one with several costs one per subscription. The
  `usage_summary` queue's rate limit caps calculations per second across all workers, whatever the number of tenants
  sending at once. Invoice work runs on its own queues.
- On the largest tenant sampled (about 54,000 customers, about 11,000 with usage charges in a month), one send takes
  hours at the rate limit and writes about 43,000 skipped rows, about 2.2 million a year on a weekly schedule, which
  the email log's indexes handle.

| Key | Default | Purpose |
|---|---|---|
| `temporal.worker.queues.usage_summary.task_queue_activities_per_second` | Set from a staging run | Rate limit on the `usage_summary` queue (existing per-queue setting) |
| `email.usage_summary_local_part` | `usage` | Local part of the summary sender address |
| `customer_portal.email_link_timeout_hours` | 168 | Life of the read-only portal link in the email |

New config keys get code defaults as well as YAML defaults. The setting block is JSON, so no migration is needed.

Anything this document does not describe is out of scope.

## 6. How the email matches the invoice

A plan at $0.10 per 1K tokens with 1M tokens free each cycle, a $20 prepaid wallet, cycle 1 Dec to 1 Jan. The email
shows what the invoice would read if the cycle ended at the send time.

| Step | Tokens used | Free quota applied | Usage charge | Credits | Total |
|---|---|---|---|---|---|
| Summary sent 15 Dec | 1.84M | 1M | $84.00 | −$20.00 | $64.00 estimated |
| Invoice previewed as of 15 Dec | 1.84M | 1M | $84.00 | −$20.00 | $64.00 |
| Invoice at 1 Jan, 2.5M used | 2.5M | 1M | $150.00 | −$20.00 | $130.00 |

With a $500 minimum commitment on the same plan, the 15 Dec summary still shows $84.00. The $416.00 true-up appears
only on the 1 Jan invoice, if usage stays under the commitment; the summary leaves it out because it depends on how
the cycle ends.

## 7. Testing scenarios

All scenarios use a monthly schedule with the first send on 15 Dec 2026 at 12:00 IST (06:30 UTC) and a customer on a
plan at $0.10 per 1K tokens with 1M tokens free each cycle, whose cycle runs 1 Dec to 1 Jan.

1. **One subscription, free quota and credits.** The customer used 1.84M tokens by the send time and 1.51M by the
   same point of November, and has a $20 prepaid wallet. At 12:00 IST the schedule fires and one `auto` row is queued;
   the dispatcher sends it within a minute. The email shows LLM tokens $84.00, previous $51.00, credits −$20.00,
   estimated total $64.00.
2. **Read-only link.** View usage opens the portal on Usage. Paying an invoice or adding a payment method returns 403
   "This link can only view your account." and no action buttons show. After 7 days the link shows the expired-session
   page.
3. **Commitment true-up left out.** The same subscription with a $500 minimum commitment shows $84.00, not $500.00.
4. **No usage.** A customer on the same plan with no events this cycle gets a `skipped` row, "No usage this billing
   cycle", and no email.
5. **No recipient.** A customer with no email address and no tagged contact gets a `skipped` row, "Customer has no
   email address".
6. **Recipient routing.** A contact person tagged Usage summaries receives the email; untag them and the next send goes
   to the customer's own address.
7. **Several subscriptions.** A customer with a monthly subscription (1 Dec to 1 Jan) and a quarterly one (1 Nov to
   1 Feb) gets two sections, each with its own cycle and subtotal, no credits and no combined total.
8. **Hierarchy.** A parent with a grouped-invoicing child subscription and an inherited child gets one email with two
   sections (parent and grouped child); neither child customer gets an email.
9. **Renewal during a send.** A subscription that renews between the send time and its workflow running still shows
   usage for the period that contained the send time.
10. **No repeat.** The customer workflow is started again for the same send time: no second row, no second email.
11. **Late send.** With the worker stopped from 06:00 to 09:00 UTC, the email goes out after 09:00 and shows usage as
    of 06:30 UTC.
12. **Several missed sends.** With Temporal down across two weekly send times, only the later one goes out.
13. **Settings changes.** Changing the frequency fires no past send time. Turning summaries off during a send stops the
    rest: unstarted customers get no row, and queued rows are skipped with the reason.
14. **Send order.** With invoice emails and summaries queued in one environment, the invoice emails are sent first.
15. **Send endpoint.** `POST /v1/customers/{id}/usage-summary/email` with `to: ["me@acme.ai"]` returns 202; a `manual`
    row is written and the email arrives at that address. For a customer with only fixed charges it returns 400, "This
    customer has no usage charges to summarize."
16. **Preview.** With summaries off, Preview email shows the sample email with the tenant's name and sends nothing.

## 8. References

- [Solution walkthrough (slashdocs)](https://tryslashdocs.razorpay.com/app/d/doc_fh6meizbgd3wxk7g): screens, the email,
  and the production data behind these choices
- Invoice email design: `docs/design/2026-11-06-invoice-email-erd.md`
- Custom currency design: `docs/design/2026-08-27-FLE-1201-tenant-custom-currency.md`
- [Temporal schedules](https://docs.temporal.io/schedule)
