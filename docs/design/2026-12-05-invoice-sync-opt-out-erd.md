# Invoice sync opt-out per customer and subscription — Design ERD

Status: Draft · Owner: Paras Aghija · Last updated: 2026-12-05
Links: FLE-2288 · Scoped settings ERD (`docs/design/2026-11-06-scoped-settings-erd.md`)

## 1. Requirement
<!-- erd:draft -->

When an invoice is finalized, Flexprice pushes it to every connected provider whose connection has
invoice sync turned on: Stripe, Razorpay, Chargebee, QuickBooks, HubSpot, Moyasar, Nomod, Paddle,
Zoho Books, Whop and Tabs. The switch lives on the connection, so it applies to every customer the
connection serves.

Some customers and subscriptions must not reach some providers. A subscription billed through a
marketplace is the common case: the marketplace collects payment, so pushing the invoice to a payment
provider charges the buyer a second time. The only exception today is a built-in skip for
marketplace subscriptions on Stripe; a tenant cannot choose it for anything else.

After this change a tenant can name, per customer and per subscription, the providers that do not
receive its invoices. Every other provider keeps syncing as before. Further customer and subscription
level settings can be added later without new save or update logic.

## 2. Use cases
<!-- erd:draft -->

**UC1 — Tenant admin turns off invoice sync to some providers for a customer.**
1. The admin updates the customer with the providers to skip, for example Stripe and Razorpay.
2. The customer's invoices, from any subscription or one-off, finalize as usual.
3. They reach every other connected provider and not the skipped ones.

Variation: a provider name that has no invoice sync is rejected with a message listing the allowed ones.

**UC2 — Tenant admin turns off invoice sync to some providers for one subscription.**
1. The admin creates or updates the subscription with the providers to skip.
2. That subscription's invoices skip those providers; the customer's other subscriptions keep syncing.

Variation: the customer also skips providers, so the subscription's invoices skip both sets.

**UC3 — Tenant admin turns invoice sync back on.**
1. The admin sends an empty provider list for the customer or subscription.
2. Invoices finalized from then on reach every connected provider again.

Variation: invoices skipped earlier are pushed with a manual sync.

**UC4 — Tenant admin manually syncs an invoice.**
1. The admin asks to sync the invoice with one connection.
2. If the invoice's customer or subscription skips that provider, the request is refused with a
   message saying why.

Variation: a manual sync with no connection named reaches every provider except the skipped ones.

**UC5 — API client changes one setting without losing the others.**
1. The client updates the grace period of a customer that also skips providers.
2. The grace period changes and the provider list stays.

## 3. Scope
<!-- erd:draft -->

**In**
- A per-customer and per-subscription list of providers that do not receive invoices
- The list applied to automatic and manual invoice sync for every provider with invoice sync
- Generic save and update of customer and subscription setting overrides

**Out**
- Turning sync off automatically when a marketplace agreement is created (the existing Stripe
  marketplace skip stays as it is)
- Sync opt-out for customers, payments or credit notes; only invoices
- Stopping Flexprice's own payment collection
- Billing-entity level overrides
- A generic way to resolve effective setting values; grace period and auto-cancellation keep their
  current resolution

## 4. Functional requirements
<!-- erd:draft -->

| ID | Requirement | UC | Acceptance criteria |
|---|---|---|---|
| FR-1 | Customer and subscription create and update accept a list of providers that do not receive invoices, and return it | UC1, UC2 | Create a customer with `["stripe","razorpay"]`; the response and a later GET return the same list |
| FR-2 | Only providers with invoice sync are accepted | UC1 | A list containing `s3` is rejected with 400 and a message naming the allowed providers |
| FR-3 | A finalized invoice is not pushed to a provider listed on its subscription or on its customer | UC1, UC2 | With Stripe and Zoho Books connected and Stripe listed on the customer, finalizing an invoice creates a Zoho Books invoice and no Stripe invoice |
| FR-4 | The customer whose list applies is the invoice's customer, the one billed and pushed to the provider, also when a subscription bills a different customer than its owner; a deleted subscription has no list | UC1, UC2 | A subscription owned by A and billed to B, with Stripe listed only on B: its invoice is not pushed to Stripe |
| FR-5 | The customer's and the subscription's lists combine: a provider is skipped if either lists it | UC2 | Customer lists Stripe, subscription lists Razorpay; the subscription's invoice reaches neither |
| FR-6 | A skipped Razorpay sync does not auto-charge the customer's saved mandate | UC1, UC2 | With Razorpay listed, finalizing a charge-automatically invoice creates no Razorpay payment |
| FR-7 | A skipped provider sends no invoice sync success or failure webhook, also when the invoice reached that provider before it was turned off | UC1, UC2 | No `invoice.sync.*` webhook for the skipped provider after finalize or after a resync |
| FR-8 | A manual sync naming a connection whose provider is skipped is refused | UC4 | 400 with a message saying invoice sync to that provider is turned off for the customer or subscription |
| FR-9 | A manual sync naming no connection skips listed providers and syncs the rest | UC4 | Only unlisted providers receive the invoice |
| FR-10 | An update merges into stored overrides: a sent field replaces the stored one, an empty list clears the list, an object sent with nothing set (or a key sent as null) clears that object, `{}` clears only `subscription_config` (the console's reset-grace button sends it), and an omitted `settings` changes nothing | UC3, UC5 | Each rule shown on a customer and a subscription by GET after PUT |
| FR-11 | Overrides that end up empty are stored as nothing, as today | UC3 | After clearing the only list, the customer's `settings` is absent from the response |
| FR-12 | An unknown key inside `settings` is rejected instead of being read as an empty update | UC5 | `{"integration_syncs": {...}}` returns 400 naming the key; stored overrides are unchanged |

## 5. Non-functional requirements
<!-- erd:draft -->

| ID | Category | Requirement (measurable) | How we verify |
|---|---|---|---|
| NFR-1 | Compatibility | Overrides saved before this change read, update and resolve exactly as before | Existing grace period and auto-cancellation tests pass unchanged; e2e updates on production-shaped overrides |
| NFR-2 | Performance | The opt-out check adds at most three reads by id (invoice, subscription, customer) per provider sync, and none on the event consumer | Code review |
| NFR-3 | Reliability | The check runs only after the invoice is committed; when it cannot read its data the sync step fails and retries instead of syncing | Unit test on the error path; code review |
| NFR-4 | Security | Customers cannot change these settings from the customer portal | Existing portal behaviour, which drops `settings` on portal updates |

## 6. Constraints
<!-- erd:draft -->

| Constraint | Source | Impact on the design |
|---|---|---|
| The event consumer that starts invoice syncs reads nothing from the database; the finalize event can arrive before the invoice is committed, and missing data is dropped without retry | Existing invoice sync dispatch | The check runs in each provider's sync step, after its wait, not on the consumer (FR-3, NFR-3) |
| Each provider has its own sync workflow; eleven providers have invoice sync | Existing integrations | One shared check is called from all eleven sync steps (FR-3, FR-6) |
| Customer and subscription overrides are already stored as typed JSON on their rows | Scoped settings ERD | No schema change or migration |
| A JSON field marked to omit empty values drops an empty list before an update can see it | Go JSON encoding | The provider list is always written, so an empty list can clear it (FR-10) |
| A field cannot be reset to inherit on its own; a sent value replaces, an absent or null one keeps | Existing update behaviour | Unchanged for fields; an object (such as a whole key) can now be cleared on its own (FR-10) |
| JSON decoding drops unknown keys, so a misspelt key would read as an empty update that clears everything | Go JSON decoding | Unknown keys are recorded while decoding and rejected on create and update (FR-12); stored rows still read |
| A deleted subscription is archived and reads as not found | Existing subscription reads | Treated as having no list, so its invoices still sync (FR-4) |

## 7. Current state – what we reuse
<!-- erd:draft -->

| Piece | What it gives us | Reuse as-is / extend / replace |
|---|---|---|
| Customer and subscription setting overrides | A `settings` object on customers and subscriptions, accepted on create and update, returned in responses, dropped on customer portal updates | Extend with the new key |
| Override save and update logic | Clean-up of empty overrides and merge on update, written for the grace period key only | Replace with logic that works for every key |
| Grace period and auto-cancellation resolution | Effective values resolved from environment, customer and subscription, in the auto-cancellation and overdue jobs | Reuse as-is |
| Invoice sync dispatch | Starts one sync workflow per connected provider when an invoice is finalized, gated by the connection's invoice sync settings | Reuse as-is |
| Provider sync workflows | Wait for the invoice to commit, retry on failure, send the sync outcome webhook only when the invoice reached the provider | Extend each sync step with the opt-out check |
| Manual invoice sync API | Pushes an invoice to every connected provider or to one named connection | Extend with the refusal in FR-8 |
| Marketplace skip on Stripe | Skips Stripe for subscriptions linked to a marketplace | Reuse as-is |

## 8. Solution overview
<!-- erd:draft -->

```mermaid
flowchart LR
    Admin[Tenant admin / API client] -->|settings on create/update| API[Customer & subscription API]
    API -->|merge overrides| PG[(Customers & subscriptions<br/>settings)]
    Fin[Invoice finalized] --> Consumer[Integration event consumer]
    Consumer -->|one workflow per provider| WF[Provider sync workflow]
    WF --> Check{{NEW: invoice sync opt-out check}}
    Check -->|reads invoice, subscription, customer| PG
    Check -->|provider not listed| Provider[External provider]
    Check -->|provider listed| Skip[Skip, log]
    Admin -->|manual sync| Manual[Manual sync API]
    Manual -->|NEW: refuse if connection's provider listed| Check
```

1. The admin saves a provider list on a customer or subscription; the update merges it into the
   stored overrides.
2. An invoice is finalized and the event consumer starts a sync workflow for each connected provider,
   as today.
3. Each workflow waits for the invoice to commit, then runs the opt-out check for its provider.
4. The check reads the invoice, its subscription and the customer, and skips the provider when either
   list names it.
5. Otherwise the provider sync runs unchanged.
6. A manual sync naming a skipped provider's connection is refused before anything starts.

## 9. Detailed design
<!-- erd:draft -->

### 9.1 Data model

No schema change. The existing `settings` JSON on customers and subscriptions gains one key.

```mermaid
erDiagram
    CUSTOMER     ||--o{ SUBSCRIPTION : has
    SUBSCRIPTION ||--o{ INVOICE : bills
    CUSTOMER     ||--o{ INVOICE : "one-off"
    CUSTOMER {
        jsonb settings "nullable; subscription_config, integration_sync"
    }
    SUBSCRIPTION {
        jsonb settings "nullable; subscription_config, integration_sync"
    }
```

| Key | Type | Null | Default | Why |
|---|---|---|---|---|
| `settings.integration_sync.invoice.disabled_providers` | list of provider names | absent when unset | absent (sync to every connected provider) | Providers that do not receive this customer's or subscription's invoices |

Allowed providers: `stripe`, `razorpay`, `chargebee`, `quickbooks`, `hubspot`, `moyasar`, `nomod`,
`paddle`, `zoho_books`, `whop`, `tabs`.

### 9.2 API contracts

`settings` keeps its shape and endpoints: `POST /customers`, `PUT /customers`, `PUT /customers/{id}`,
`POST /subscriptions`, `PUT /subscriptions/{id}`, and the customer and subscription responses.

```json
"settings": {
  "subscription_config": { "grace_period_days": 10 },
  "integration_sync": {
    "invoice": { "disabled_providers": ["stripe", "razorpay"] }
  }
}
```

Update rules (FR-10), shown for a stored `grace_period_days: 10` and `disabled_providers: ["stripe"]`:

| `PUT` body `settings` | Stored after |
|---|---|
| omitted | unchanged |
| `{"subscription_config":{"grace_period_days":5}}` | grace 5, `["stripe"]` |
| `{"integration_sync":{"invoice":{"disabled_providers":["razorpay","stripe"]}}}` | grace 10, `["razorpay","stripe"]` (a list is replaced whole) |
| `{"integration_sync":{"invoice":{"disabled_providers":[]}}}` | grace 10 |
| `{"integration_sync":{}}` | grace 10 |
| `{"integration_sync":{"invoice":{}}}` or `{"integration_sync":null}` | grace 10 |
| `{"subscription_config":{}}` | `["stripe"]` |
| `{}` | `["stripe"]` (only `subscription_config` is cleared; clear the lists with `{"integration_sync":{}}`) |
| `{"integration_syncs":{...}}` (unknown key) | 400, unchanged |

Errors:
- A provider outside the allowed list: 400, `Invoice sync can be turned off only for stripe, razorpay, chargebee, quickbooks, hubspot, moyasar, nomod, paddle, zoho_books, whop, tabs`.
- An unknown key inside `settings`: 400, `Settings accept only subscription_config, integration_sync`.
- `POST /integrations/sync` for an invoice with `connection_id` whose provider is listed: 400,
  `Invoice sync to <provider> is turned off for this invoice's customer or subscription`.

### 9.3 Flows

**Automatic sync**

```mermaid
sequenceDiagram
    participant C as Event consumer
    participant W as Provider sync workflow
    participant K as Opt-out check
    participant DB as Postgres
    participant P as Provider
    C->>W: start (invoice id)
    W->>W: wait for the invoice to commit
    W->>K: is sync to this provider turned off?
    K->>DB: read invoice, subscription, customer
    alt provider listed on subscription or customer
        K-->>W: yes
        W->>W: log and finish (no webhook, no mandate charge)
    else not listed
        K-->>W: no
        W->>P: sync as today
    end
```

**Paddle** runs the check before its subscription setup step, so a turned-off invoice never starts
Paddle subscription sync; its customer pre-check, which runs first, is unchanged.

**Sync outcome webhook**: a success webhook is sent only when the provider is not turned off, so a
skipped resync of an invoice synced earlier does not report success (FR-7).

**Manual sync**: when `connection_id` is given, the same check runs for that connection's provider
before the sync is dispatched and refuses as in 9.2. Without `connection_id` the dispatch runs as
today and each provider's sync step applies the check.

## 10. Cross-cutting concerns
<!-- erd:draft -->

| Concern | How the design handles it | NFR |
|---|---|---|
| Backward compatibility | Stored overrides keep their shape; the generic merge reproduces today's results for the grace period key, including `{}` and `{"subscription_config":{}}` clearing it; `{}` leaves `integration_sync` alone, so a client resetting the grace period does not turn invoice sync back on | NFR-1 |
| Failure modes | Reading the invoice or customer fails → the sync step returns the error and the workflow's retries apply; nothing is pushed until the check succeeds. A deleted subscription is read as having no list | NFR-3 |
| Idempotency | The check only reads; a retried step decides the same way unless the lists changed in between | — |
| Observability | One info log per skipped provider with the invoice, customer, subscription and provider | — |
| Performance | Three reads by id inside the sync step, which already reads the invoice; nothing added to the consumer | NFR-2 |
| Multi-tenancy | All reads go through the tenant- and environment-scoped repositories | — |
| Security | Portal updates keep dropping `settings` | NFR-4 |

## 11. Risks & open questions
<!-- erd:draft -->

| Risk | Likelihood / Impact | Mitigation |
|---|---|---|
| A provider gains invoice sync later but is missing from the allowed list, or its sync step lacks the check | Low / Medium | A unit test fails when the dispatch's providers and the allowed list differ; the per-step check is a review item |
| Skipped workflows still start and finish empty, adding entries in Temporal | High / Low | Each finishes in one short step; same as the existing marketplace skip |
| The Paddle customer pre-check still runs for a turned-off invoice and can create the customer in Paddle | Low / Low | Customer sync is out of scope; customers are normally created in Paddle on customer creation already |
| A settings update read back from a lagging replica (and cached) can apply the old list for a sync started right after the update | Low / Medium | Same for every customer and subscription read today; not changed here |

| Question | Owner | Blocks |
|---|---|---|
| Console UI for customer and subscription settings | Paras Aghija | Frontend work, not this PR |
| Should marketplace agreements set the opt-out automatically, replacing the Stripe-only skip? | Harshit Gupta | Follow-up |
| A separate setting to stop Flexprice's own payment collection | Harshit Gupta | Follow-up |
