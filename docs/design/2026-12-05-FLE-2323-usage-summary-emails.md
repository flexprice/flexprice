# Usage Summary Emails Design

Status: **Proposed**
Date: 2026-12-05
Author: Paras Aghija
Ticket: [FLE-2323](https://linear.app/flexprice/issue/FLE-2323/explore-weekly-usage-update-emails-for-flexprice-customers)

---

## 1. Summary

A tenant turns on **usage summaries** in its email settings and picks a frequency (weekly, every 2 weeks, monthly
or quarterly) and a first send date and time. On every send, each paying customer with usage gets an email showing
their current billing cycle so far, as of the scheduled time:

- **One subscription:** the ten largest usage charges, one "Other usage" line, a comparison with the previous cycle
  at the same point, the credits the invoice will apply, and the estimated total.
- **Several subscriptions:** one section per subscription with its billing cycle and usage subtotal. The five
  largest are shown, then a count of the rest. No combined total and no credits.

The email runs on the pipeline that already sends invoice emails. An hourly Temporal job finds the environments
whose send time has passed and starts one workflow per due customer on a rate-limited task queue. The workflow
calculates the numbers and writes an email log row; the existing dispatcher renders and sends it. A send endpoint
sends one customer's summary on demand, and the settings screen previews the email with sample numbers.

## 2. Problem statement

Customers on usage-based plans learn what they owe only when the invoice arrives:

- Usage can run well past what a customer expects for weeks, and the first sign is the invoice.
- A tenant who wants to warn customers has to build its own emails from the usage API or webhooks.
- The customer portal shows usage, but only to a customer who thinks to open it.

## 3. ERD and sequence

### 3.1 ERD

No new tables. The schedule is a new block in the existing email settings, the recipients use one new contact
person tag, and every email (sent or skipped) is a row in the existing email log. Only the fields this feature
reads or writes are shown.

```mermaid
erDiagram
    SETTINGS ||--o{ EMAIL_LOGS : "schedules"
    CUSTOMERS ||--o{ SUBSCRIPTIONS : "pays for"
    CUSTOMERS ||--o{ EMAIL_LOGS : "receives"
    CUSTOMERS ||--o{ WALLETS : "owns"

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
        string invoicing_customer_id "who pays, gets the email"
        string subscription_status "active only"
        time current_period_start
        time current_period_end
    }
    WALLETS {
        string id PK
        string wallet_type "PRE_PAID counts as credits"
        decimal balance
    }
    EMAIL_LOGS {
        string entity_type "NEW usage_summary"
        string entity_id "customer_id:send time"
        string template_key "NEW usage_summary"
        string trigger "auto, or manual for the send endpoint"
        string delivery_status "queued, sent, delivered, skipped, ..."
        string status_reason "why it was skipped"
        json metadata "the calculated numbers"
    }
```

### 3.2 Scheduled send

```mermaid
sequenceDiagram
    autonumber
    participant SCH as Hourly schedule
    participant JOB as Usage summary job
    participant WF as Customer workflow (usage_summary queue)
    participant US as Usage calculation
    participant DB as Email log
    participant DSP as Email dispatcher (every minute)
    participant R as Resend

    SCH->>JOB: Run
    JOB->>JOB: Environments with usage summaries on whose latest send time has passed
    JOB->>JOB: Start the send once per environment and send time
    loop Each paying customer with an active subscription that has usage charges
        JOB->>WF: Start (id carries customer and send time)
    end
    WF->>DB: Row for this customer and send time exists? Stop
    WF->>WF: Resolve recipients (none: skipped row, stop)
    loop Each subscription
        WF->>US: Usage, period start to send time
        opt Customer has one subscription
            WF->>US: Usage, same stretch of the previous period
        end
    end
    WF->>WF: Credits (one subscription only)
    WF->>DB: Write row: queued with the numbers, or skipped (no usage)
    DSP->>DB: Take queued rows
    DSP->>DSP: Render template from the saved numbers, mint 7-day portal link
    DSP->>R: Send
    R-->>DB: Delivery status (webhook)
```

### 3.3 Send endpoint

```mermaid
sequenceDiagram
    autonumber
    participant API as Tenant (API)
    participant SVC as Usage summary service
    participant US as Usage calculation
    participant DB as Email log
    participant DSP as Email dispatcher

    API->>SVC: POST /v1/customers/{id}/usage-summary/email
    SVC->>SVC: Emails on? Customer has usage charges? (no: 400)
    SVC->>US: Usage as of now
    SVC->>DB: Write row, trigger manual
    SVC-->>API: Email log row (queued)
    DSP->>DB: Take queued row and send, as in 3.2
```

## 4. How it works today

### 4.1 Customer emails

- Customer emails are switched on per environment in the `email_notification_config` setting (`enabled`,
  `attach_invoice_pdf`, `auto_send`).
- Every email is a row in `email_logs`. The row is the queue: it is written as `queued`, and the `email-dispatch`
  Temporal schedule sends queued rows every minute, up to 400 per run, through Resend. A row still queued after
  24 hours is marked failed. Resend's delivery webhooks update the same row.
- Automatic emails (`trigger = auto`) are sent once per entity and template: a unique index on
  `(tenant, environment, entity_id, template_key)` for automatic rows. Manual sends dedupe on an optional
  `idempotency_key`. `entity_id` is free text up to 50 characters, with no foreign key, so it can name something
  that is not a stored record.
- An automatic email with no recipient is written as `skipped` with the reason, so the tenant can see why nothing
  was sent.
- Emails go from `invoices+{tenant}@mail.flexprice.io` with the merchant's name and reply-to address.
- `POST /v1/invoices/{id}/email` sends an invoice email on demand, with optional `to`, `cc` and `idempotency_key`.

### 4.2 Recipients

A customer's contact persons are tagged with the kinds of email they receive (`invoice`,
`invoice_payment_reminder`). An email goes to every contact person tagged for its kind; if none is tagged, it goes
to the customer's own email address.

### 4.3 Usage and credits

- `GetMeterUsageBySubscription` returns a subscription's usage charges, with quantity and amount, for any time
  window. Invoices and the usage API use the same calculation. When usage later comes from Postgres snapshots,
  this is where it changes.
- When a subscription invoice is finalized, prepaid wallets in the invoice's currency are applied to its usage
  charges, counting only credits not expired by the end of the invoice period.

### 4.4 Scheduled jobs and the portal

- The daily draft job lists every environment with its setting turned on, lists their active subscriptions, and
  starts one workflow per subscription.
- The customer portal is opened with a session token for one customer. Tokens last 1 hour by default
  (`customer_portal.token_timeout_hours`).

## 5. Proposed solution

### 5.1 Setting

A `usage_summary` block inside `email_notification_config`:

```json
{
  "enabled": true,
  "auto_send": { "enabled": true, "entities": ["invoice"] },
  "usage_summary": {
    "enabled": true,
    "period": "MONTHLY",
    "period_count": 1,
    "first_send_at": "2026-12-15T12:00:00Z"
  }
}
```

| Frequency in the console | `period` | `period_count` |
|---|---|---|
| Weekly | `WEEKLY` | 1 |
| Every 2 weeks | `WEEKLY` | 2 |
| Monthly | `MONTHLY` | 1 |
| Quarterly | `MONTHLY` | 3 |

- Usage summaries need `enabled` (Send emails) on, the same rule `auto_send` follows.
- `first_send_at` is on the hour. When it is set or changed it must be in the future, so turning the feature on
  never sends at once for a time that has already passed.
- Later sends repeat from `first_send_at`. Monthly and quarterly keep its day of the month, falling back to the last
  day of shorter months.

### 5.2 Hourly job

- A new Temporal schedule `usage-summary` runs every hour on the cron task queue.
- It lists the environments whose `email_notification_config` has `usage_summary.enabled`, and for each one works
  out the latest send time that has passed.
- For each environment and send time it lists the customers to email once. The listing is started under an id that
  carries the environment and the send time, so the next hourly run does not list the same send again.
- If several send times have passed (the job was down for longer than one interval), only the latest is sent. Both
  would show the same billing cycle.
- A customer is due when they pay for at least one active subscription that has usage charges. Subscriptions are
  grouped by the customer that pays for them (`invoicing_customer_id`), so a parent paying for child customers gets
  one summary covering them. Child customers are not emailed.
- For each due customer the job starts the customer workflow (5.3) with an id that carries the customer and the send
  time.

### 5.3 Customer workflow

One workflow per due customer, on a new `usage_summary` task queue with a rate limit across all workers. The limit
is the ceiling on ClickHouse load from this feature (5.10).

1. If an email log row already exists for this customer and send time, stop.
2. Resolve recipients: contact persons tagged `usage_summary`, otherwise the customer's email. With none, write a
   `skipped` row ("Customer has no email address") and stop.
3. For each subscription, calculate usage from the start of its current period to the send time, through
   `GetMeterUsageBySubscription`. For a customer with one subscription, also calculate the same stretch of the
   previous period, for the comparison.
4. If no subscription has usage this cycle, write a `skipped` row ("No usage this billing cycle") and stop.
5. For a customer with one subscription, work out credits (5.4).
6. Write the row as `queued`, with the numbers in its metadata.

Recipients are resolved before usage, so no calculation is spent on a customer who cannot be emailed.

### 5.4 What the email shows

**One subscription**

| Part | Rule |
|---|---|
| Headline | The estimated total, how far through the billing cycle, and the days left |
| Rows | Usage charges with usage this cycle, the ten largest by amount |
| Other usage | Everything past the ten largest, as one line with its count and amount |
| Comparison | Each row against the same charge in the previous period at the same point. Left out when there is no previous period |
| Credits | Prepaid wallets in the subscription's currency, counting credits not expired by the period end, capped at the usage subtotal. Wallets are read, never debited |
| Estimated total | Usage subtotal minus credits |

**Several subscriptions**

| Part | Rule |
|---|---|
| Headline | The number of subscriptions |
| Each section | Plan name, start date, billing cycle, how far through it, days left, usage subtotal |
| Many subscriptions | The five with the largest subtotals, then "N more subscriptions" with a pointer to the portal and no amount |
| Not shown | Charge rows, comparison, credits, a combined total. Subscriptions can sit on different cycles, and a sum across them matches no invoice |

**Every email**

- Fixed charges, taxes and coupons are left out. The footer says the numbers are an estimate before taxes (or, for
  several subscriptions, subtotals before credits and taxes), as of the send time.
- A "View usage" button opens the hosted customer portal on its Usage view.
- Subject: "Usage summary for {customer name}".

### 5.5 Email log row

| Field | Scheduled send | Send endpoint |
|---|---|---|
| `entity_type` | `usage_summary` | `usage_summary` |
| `entity_id` | `{customer_id}:{send time}`, send time as `YYYYMMDDTHH` UTC | `{customer_id}:{as of}`, to the minute |
| `template_key` | `usage_summary` | `usage_summary` |
| `trigger` | `auto` | `manual` |
| Dedupe | The existing once-per-entity index | The caller's `idempotency_key`, if given |
| `metadata` | The numbers, as one JSON value | Same |

`entity_id` stays within the column's 50 characters: a customer id is 31, plus 12 for the send time. No schema
change is needed. The entity is the thing the email is about, this customer's summary for this send time; it is not
a stored record, which the column allows.

The numbers are saved so the dispatcher never calculates, and a late or retried send shows exactly what was
calculated:

```json
{
  "as_of": "2026-12-15T12:00:00Z",
  "subscriptions": [{
    "subscription_id": "subs_…", "plan": "Scale", "currency": "usd",
    "period_start": "2026-12-01T00:00:00Z", "period_end": "2027-01-01T00:00:00Z",
    "charges": [
      { "name": "LLM tokens", "unit_price": "$0.10 per 1K",
        "quantity": "1840000", "amount": "184.00",
        "previous_quantity": "1510000", "previous_amount": "151.00" }
    ],
    "other": { "count": 0, "amount": "0" },
    "subtotal": "184.00", "credits": "20.00", "estimated_total": "164.00"
  }],
  "other_subscriptions": { "count": 0 }
}
```

`charges`, `credits` and `estimated_total` are filled only for a customer with one subscription.

### 5.6 Dispatch

- The dispatcher gains a `usage_summary` case. It renders the template from the saved numbers in the shared email
  layout, the same look as the invoice email.
- The portal link is minted when the email is sent, with a 7-day life, and is never stored on the row. Opening it
  after 7 days shows the portal's expired-session page.
- The sender address takes its local part from the email kind: summaries come from
  `usage+{tenant}@mail.flexprice.io`, beside `invoices+{tenant}@…`, on the same domain and with the merchant's name
  and reply-to address.

### 5.7 Send endpoint

`POST /v1/customers/{customer_id}/usage-summary/email`, mirroring the invoice email call:

```json
{ "to": ["finance@globex.com"], "cc": [], "idempotency_key": "…" }
```

- All fields are optional. Without `to`, the email goes to the customer's usual recipients (5.3, step 2).
- It needs Send emails on, not the usage summary schedule, so a tenant can send one before turning the schedule on.
- The numbers are as of the moment of the call.
- A customer with no active subscription that has usage charges gets a 400: "This customer has no usage charges to
  summarize."
- The console has no button for it in this version.

### 5.8 Preview

The Emails settings panel has a **Preview email** button. It shows the real template filled with sample numbers
and the tenant's own merchant name and sender address. The backend renders it, so it cannot drift from what is
sent; nothing is calculated and nothing is sent. It works before usage summaries are turned on. The console shows
it in a dialog, the same way the hosted invoice preview shows its PDF.

### 5.9 Retries and failures

- Starting a customer workflow twice for the same send time is a no-op: the workflow id repeats, and step 1 of 5.3
  finds the row.
- Writing the row is protected by the once-per-entity index; a conflict means another run wrote it, and the
  workflow ends.
- A usage calculation that fails is retried by Temporal. When the retries run out, the workflow writes a `failed`
  row with the reason, so the tenant can see the summary was not sent.
- A queued row that the dispatcher cannot send within 24 hours is marked failed, as for invoices.

### 5.10 ClickHouse load and scale

- A customer with one subscription costs two usage calculations; a customer with several costs one per subscription.
- The rate limit on the `usage_summary` task queue caps how many calculations run per second across all workers,
  whatever the number of tenants sending at once. Invoice work runs on its own queues and is not slowed.
- On the largest tenant sampled (about 54,000 customers, about 11,000 with usage charges in a month), one send
  takes hours at the rate limit and writes about 43,000 skipped rows. A cheap "any usage?" check to rule idle
  customers out before the full calculation is a later optimization.

### 5.11 Console

- Settings → Alerts & emails → Emails gains a **Usage summaries** group: the on/off switch, frequency, first send,
  the next send times, and Preview email.
- A contact person's "Receives" checkboxes gain **Usage summaries**.

### 5.12 Configuration

| Key | Default | Purpose |
|---|---|---|
| `temporal.usage_summary.activities_per_second` | to be set from a staging run | Rate limit on the `usage_summary` task queue |
| `email.usage_summary_local_part` | `usage` | Local part of the summary sender address |
| `customer_portal.email_link_timeout_hours` | 168 | Life of the portal link in the email |

New keys get code defaults as well as YAML defaults, since deployed configs do not carry new YAML keys.

## 6. Not in this version

| Left out | Why, or what it would take |
|---|---|
| Unsubscribe | No billing platform checked (Stripe, Chargebee, Lago, Orb) offers one. When added: an opt-out table in Flexprice, a footer link, the one-click headers, a page that also offers resubscribe, and one email per recipient (the address joins `entity_id`). Until then Resend stops mailing anyone who reports spam, and the tenant can untick the contact person |
| Credits and an estimated total for several subscriptions | Needs one wallet split across subscriptions; the likely rule is credits to the subscription whose cycle ends first |
| A webhook with the same numbers | For tenants who send their own email |
| Emailing child customers | Widen the due-customer rule in 5.2 |
| Fixed charges, taxes and coupons in the estimate | |
| Preview with a real customer's numbers, a send button in the console, an Emails section on the customer page | |
| A portal session minted on each click, a separate sending subdomain | Revisit when summaries reach tens of thousands a month |
| Tenants bringing their own email domain or provider | Planned separately |

## 7. Testing scenarios

All scenarios use a monthly schedule with the first send on 15 Dec 2026 at 12:00 UTC and a customer on a $0.10 per
1K tokens plan whose cycle runs 1 Dec to 1 Jan.

1. **One subscription, with credits.** The customer used 1.84M tokens by 15 Dec 12:00 and 1.51M by the same point
   of November, and has a $20 prepaid wallet. At 12:00 the job writes one `auto` row, queued; the dispatcher sends
   it within a minute. The email shows LLM tokens $184.00, previous $151.00 (+22%), credits −$20.00, estimated
   total $164.00, and a View usage link that opens the portal.
2. **No usage.** A second customer on the same plan has no events this cycle. A `skipped` row says "No usage this
   billing cycle", and nothing is sent.
3. **No recipient.** A customer with no email address and no tagged contact gets a `skipped` row, "Customer has no
   email address".
4. **Recipient routing.** A contact person tagged Usage summaries receives the email; untag them and the next send
   goes to the customer's own address.
5. **Several subscriptions.** A customer with a monthly subscription (1 Dec to 1 Jan) and a quarterly one (1 Nov to
   1 Feb) gets two sections, each with its own cycle and subtotal, no credits and no combined total.
6. **Runs twice.** The hourly job runs again at 13:00 and the customer workflow is started again for the same send
   time. No second row and no second email.
7. **Late send.** With the worker stopped from 11:00 to 15:00, the email goes out after 15:00 and shows usage as of
   12:00.
8. **Send endpoint.** `POST /v1/customers/{id}/usage-summary/email` with `to: ["me@acme.ai"]` queues a `manual`
   row and the email arrives at that address. For a customer with only fixed charges it returns 400, "This customer
   has no usage charges to summarize."
9. **Preview.** With usage summaries off, Preview email shows the sample email with the tenant's name and sends
   nothing.

## 8. References

- [Solution walkthrough (slashdocs)](https://tryslashdocs.razorpay.com/app/d/doc_fh6meizbgd3wxk7g): screens, the
  email, and production data behind these choices
- Invoice email design: `docs/design/2026-11-06-invoice-email-erd.md`
- [Resend: unsubscribe in transactional emails](https://resend.com/docs/dashboard/emails/add-unsubscribe-to-transactional-emails)
