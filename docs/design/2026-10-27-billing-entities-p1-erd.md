# Billing Entities Phase 1 — Design ERD

Status: In review · Owner: Paras Aghija · Last updated: 2026-10-27
Links: FLE-1695 · overall ERD PR #3165

## 1. Requirement
<!-- erd:locked -->

**Today.** A tenant environment bills as exactly one biller. Every invoice shows the tenant's name and
billing details as the biller, draws its number from one environment-wide sequence under one prefix,
and every new customer gets the tenant-level default tax rates. A tenant that sells through several
legal entities (for example a US company and an EU subsidiary) has no way to say which entity bills
which customer.

**Gap.** Such tenants either run a separate Flexprice tenant per legal entity, duplicating catalog and
setup, or issue invoices that name the wrong biller, carry the wrong tax defaults and share one number
series across entities.

**Outcome.** A tenant can enable billing entities in an environment and create several legal entities
inside it, all sharing the environment's catalog. Each environment is enabled on its own, so a tenant can
try entities in a sandbox before production. Each customer belongs to exactly one entity, and that
customer's invoices show that entity as the biller, use that entity's number prefix and series, and
start from that entity's default tax rates. Finalized invoices keep the biller they were issued with.
Environments that never enable the feature keep today's behaviour. A deployment switch rejects every
enable until the next phase gives each entity its own integrations; integrations keep their one connection
per environment.

## 2. Use cases
<!-- erd:locked -->

**UC1 — Tenant admin enables billing entities in an environment.**
1. Admin enables billing entities in the environment.
2. The environment shows as enabling while it gets a default entity and its existing customers are
   assigned to it.
3. The environment shows as enabled; the default entity carries the tenant's billing details, the
   environment's invoice prefix and default tax rates, and nothing an end customer sees has changed.
   The tenant's other environments are unchanged.

Variation: the admin enables again while enabling is running → the same enablement continues; enabling
an already enabled environment changes nothing. The environment uses an external tax engine, or the
deployment switch is off → enabling is rejected.

**UC2 — Tenant admin manages an entity.**
1. Admin creates an entity with a name, billing details and a distinct invoice prefix.
2. Admin links the default tax rates the entity's new customers should get.
3. Admin edits the entity later; drafts and future invoices use the new details, issued invoices do not
   change.

Variation: the prefix is another entity's current prefix → rejected. Turning on an external tax engine
in any environment → rejected.

**UC3 — API client creates a customer under an entity.**
1. Client creates a customer naming an entity, or naming none.
2. The customer belongs to the named entity, or to the default entity, and never changes entity.
3. The customer starts with the entity's default tax rates.

Variation: the environment is off → naming an entity is rejected and the customer is created as today. The
entity belongs to another environment → rejected.

**UC4 — Billing run issues an invoice for a customer.**
1. An invoice is generated for the customer as today.
2. On finalization it takes the next number in the series of the customer's entity's prefix, and freezes
   the entity's billing details.
3. The PDF and hosted invoice page show that entity as the biller, then and on every later rebuild.

**UC5 — API client reads billing records by entity.**
1. Client lists customers or invoices, optionally filtered by one entity.
2. Every returned customer and invoice, and every outbound webhook for one, shows the entity it belongs to.

Variation: the environment is off → the filter is rejected and records show no entity.

**UC6 — Environment that never enables keeps working as today.**
1. The tenant creates customers, issues invoices and collects payments in it exactly as today.

Variation: the admin changes the environment invoice prefix mid-period → from the follow-up numbering
release on, the new prefix starts its own series instead of continuing the old prefix's counter.

## 3. Scope
<!-- erd:locked -->

**In**
- Per-environment, irreversible switch to enable billing entities, with an enabling state (UC1).
- One default entity per enabled environment, created at enablement (UC1).
- Entity create, read and edit; billing details and invoice prefix per entity (UC2).
- Entity-level default tax rates (UC2, UC3).
- Customer assigned to one entity at creation; only `POST /customers/{id}/billing-entity` changes it (UC3).
- Per-prefix invoice numbering for all tenants, in two releases ahead of any enablement (§9.1 migration notes) (UC4, UC6).
- Billing entity snapshot on finalized invoices; entity biller on PDF and hosted invoice page (UC4).
- Entity filter on lists and entity on responses and outbound webhooks (UC5).
- Deployment switch that rejects enabling until per-entity integrations ship (UC1).
- Same-entity rule for delegated and grouped invoices (UC4).
- Dashboard screens for the switch, entity pages and entity choice on customer create, in the portal
  repo (UC1, UC2, UC3).

**Out**
- Per-entity integrations: own gateway, accounting and CRM connections, connection-scoped webhook
  routes, per-connection mappings, payments recording their connection, Stripe Tax per entity (next
  phase).
- Moving customers between entities, including splitting existing customers of a launch tenant.
- Changing which entity is the default.
- Disabling entities.
- Cloning from or into an environment with billing entities.
- One customer billed by several entities.
- Entity-level user permissions.
- All-entities reporting view.
- Entity filter on exports and scheduled tasks.
- Any change to usage events or metering.

## 4. Functional requirements
<!-- erd:locked -->

| ID | Requirement | UC | Acceptance criteria |
|---|---|---|---|
| FR-1 | Enabling moves an environment from `off` to `enabling` and, when done, to `enabled`; it never goes back. Other environments of the tenant keep their own mode. | UC1 | Enable in an off environment → status `enabling`, then `enabled`; no call returns it to `off`; the tenant's other environments stay `off`. |
| FR-2 | Enabling creates the environment's default entity, taking its name from the tenant, its invoice prefix and default tax rates from the environment immediately, and its billing details from the tenant's billing details when it completes. All of them can be edited afterwards. | UC1 | After enable, the environment has exactly one default entity whose name, prefix, tax rates and billing details equal those values at enable time. |
| FR-3 | Enabling assigns every existing customer of the environment to its default entity. | UC1 | After `enabled`, no customer of the environment has an empty entity. |
| FR-4 | Enabling is idempotent. | UC1 | Calling enable during `enabling` or after `enabled` starts no second run and changes no data. |
| FR-5 | A new environment starts `off`; cloning is rejected when the source or an existing target environment is `enabling` or `enabled`. | UC1 | Create an environment in a tenant with an enabled environment → it is `off` with no entities. Clone from or into an enabling or enabled environment → 400. |
| FR-6 | Entities can be created, read, listed and edited in an `enabled` environment only. | UC2 | Entity endpoints in an off or enabling environment → 400 "Billing entities are not enabled in this environment". |
| FR-7 | Every entity has a non-empty invoice prefix that differs from every other entity's current prefix in the environment. | UC2 | Create or edit with another entity's current prefix → 409; with a free prefix → accepted. |
| FR-8 | Billing entities and external tax engines exclude each other in an environment: enabling is rejected while the environment uses an external tax engine, and turning one on is rejected from `enabling` on. Turning it off is always allowed. | UC1, UC2 | Environment on Stripe Tax → enable → 400; enabled environment → set `tax_config` to an external provider → 400; set it disabled → saved. |
| FR-9 | Entities cannot be disabled or deleted in this phase. | UC2 | No disable or delete endpoint exists for entities. |
| FR-10 | Entity edits apply to drafts and future finalizations only. | UC2 | Edit billing details → finalized invoice PDF unchanged; draft PDF shows new details. |
| FR-11 | From `enabling` on, the environment invoice prefix and tenant-level tax associations cannot be changed. | UC2 | Change `invoice_config` prefix, or create, update or delete a tenant-level tax association, in an enabling or enabled environment → 400 naming the entity setting; other `invoice_config` fields still save. |
| FR-12 | Customer create accepts an optional `billing_entity_id`; absent means the default entity. | UC3 | Enabled environment: create with an entity → customer shows it; without → shows the default's ID. |
| FR-13 | A customer's entity changes only through `POST /customers/{id}/billing-entity`, which moves its draft invoices along and leaves finalized, voided and skipped invoices on the entity that issued them. A parent's grouped-invoicing and invoiced children move with it; a customer billed through a parent in another entity is rejected, as is a move that would split a child from another parent. `dry_run` previews the move. | UC3 | Update a customer with another `billing_entity_id` → rejected; change it through the endpoint → drafts and children move, issued invoices keep their entity; change a child → rejected. |
| FR-14 | A new customer gets its entity's auto-apply tax rates; a customer in an off environment gets the tenant-level rates as today. | UC3 | Create a customer of an entity linked to rate R → customer has R. |
| FR-15 | `billing_entity_id` in a request body or filter is rejected unless the environment is `enabled`, and must name an entity of the request's environment. | UC3, UC5 | Off or enabling environment → 400 "not enabled"; other environment's entity → 400. |
| FR-16 | An invoice's number comes from the counter of its prefix and period: the invoice's entity's prefix, or the environment prefix for an invoice without one. | UC4, UC6 | Two entities with prefixes INV and EU finalize in one period → `INV-…` continues the existing series, `EU-…-00001` starts its own; no two invoices share a number. |
| FR-17 | Finalizing an invoice with an entity stores a billing entity snapshot once: entity ID, name, billing details. | UC4 | Finalize → snapshot present; retry finalize → snapshot unchanged. |
| FR-18 | The PDF and hosted invoice page show the snapshot for finalized invoices, the invoice's entity for drafts, and the tenant for invoices without an entity and for invoices issued before enablement. | UC4 | Edit entity after finalize, force PDF rebuild → old biller shown; invoice issued before enable → tenant shown. |
| FR-20 | Enabling is rejected unless the deployment's `billing_entities.enabled` switch is on. | UC1 | Switch off → enable returns 400 and the mode stays `off`; switch on → enable proceeds (FR-1). |
| FR-21 | Delegated and grouped invoices only combine customers of one entity. | UC4 | Set `invoicing_customer_id` to a customer of another entity → 400; grouped invoice across entities → 400. |
| FR-22 | Lists and searches of customers and invoices accept an optional `billing_entity_id`; absent means all entities. | UC5 | Filter by entity → only that entity's records; no filter → all. |
| FR-23 | Customers and invoices carry `billing_entity_id` in Get, List and outbound webhook payloads. | UC5 | Each response and webhook shows the stored entity; off environment → null. |
| FR-24 | Get, update and delete by ID are not scoped by entity. | UC5 | Get a record of any entity by ID → returned with its entity. |
| FR-25 | An invoice stores its `billing_entity_id`: its customer's entity when created from `enabling` on, the default entity for invoices from before enablement. It never changes and needs no customer to read or filter. | UC5 | Enable → every earlier invoice, issued or draft, shows the default; new invoice shows its customer's entity. |

## 5. Non-functional requirements
<!-- erd:locked -->

| ID | Category | Requirement (measurable) | How we verify |
|---|---|---|---|
| NFR-1 | Compatibility | An environment that never enables sees identical responses, invoice numbers, PDFs and integration behaviour, except the added null `billing_entity_id` field and the `prefix` recorded on each invoice counter. | Full integration suite on an off environment before and after the change; diff of invoice numbers. |
| NFR-2 | Compatibility | API changes are additive: no field removed or renamed, every new request field optional. | OpenAPI diff shows additions only; SDK builds unchanged. |
| NFR-3 | Correctness | No two invoices in an environment share a number, under concurrent finalization and concurrent prefix edits. | Unique index on invoice number holds; concurrent finalize e2e. |
| NFR-4 | Correctness | Once an environment is `enabled`, none of its customers has an empty entity. | e2e: enable with customers created concurrently during enabling; count of empty-entity customers = 0. |
| NFR-5 | Correctness | Enabling changes no existing invoice number, amount, status, balance or issued PDF. | e2e: snapshot invoices before and after enable. |
| NFR-6 | Performance | Customer create adds at most one shared lock and two indexed reads; list responses add one batch entity lookup per page (two for payments), never one per row. | Query count in e2e traces. |
| NFR-7 | Availability | Enabling never blocks billing: finalization, payments and customer creates keep working throughout; creates wait at most for the enable step-1 transaction. | e2e: run billing while enabling an environment with 100k customers. |
| NFR-8 | Scalability | The enable backfill updates customers, then invoices, in batches of at most 1,000 rows per transaction and can resume after a crash. | Kill the worker mid-backfill; rerun completes with no duplicates or gaps. |

## 6. Constraints
<!-- erd:locked -->

| Constraint | Source | Impact on the design |
|---|---|---|
| Usage is stored per external customer and meter, with no subscription column. | Existing usage schema | Entities are assigned per customer, not per subscription, so usage is never billed by two entities. |
| Customer `external_id` is unique per environment. | Existing schema | A buyer billed by two entities is two customers with different external IDs. |
| Invoice numbers are unique per environment. | Existing unique index | Distinct prefixes per counter keep entities from colliding (FR-16, NFR-3). |
| There is no database-wide statement or transaction timeout. | Database configuration | "Wait for in-flight creates" cannot be proven; enablement uses a lock instead (FR-3, NFR-4). |
| Settings are cached in memory. | Existing settings cache | Every decision that affects stored data reads the mode from the database, never the cached setting. |
| Customers are cached. | Existing customer cache | Enablement clears the cache of each customer it assigns. |
| Every write to a recorded entity goes into the activity log. | Activity log | The enable backfill is a system update that is not recorded per customer or invoice. |
| Tenant name and billing details are also the tenant's buyer details in Flexprice's own billing. | Self-billing | They stay editable after enable; only their biller role ends. |
| External tax engines use the shared gateway account's registrations and address. | Stripe Tax | Billing entities run on native tax only in this phase (FR-8). |
| The enable job runs on Temporal, which is off by default in local setups. | Local configuration | e2e runs need Temporal enabled. |
| Assumption: one counter per prefix and period is acceptable to tenants as their invoice series. | Product | Mid-period prefix changes start a new series (UC6). |

## 7. Current state – what we reuse
<!-- erd:locked -->

| Piece | What it gives us | Reuse as-is / extend / replace |
|---|---|---|
| Environment invoice settings (`invoice_config`) | Prefix, format, separator, suffix length, timezone, start sequence | Extend: prefix locked after enable; the rest stays environment-wide |
| Invoice number counter | Atomic per-period counter inside the finalize transaction | Extend: keyed by prefix |
| Tax rates and tax associations | Shared rate catalog; links of rates to tenant, customer, subscription; copy of auto-apply links at customer create | Extend: new `billing_entity` link level |
| Tax engine setting (`tax_config`) | Native or external engine per environment | Extend: checked at enable; external engines rejected once enabling |
| Invoice PDF and hosted invoice page | Biller block with name, address, contact, tax IDs | Extend: biller from snapshot or entity |
| List filters and search | Optional filters such as `customer_id` on billing lists | Extend: `billing_entity_id` filter |
| Response builders and outbound webhook payloads | Get, List and webhook bodies per resource | Extend: `billing_entity_id` field |
| Transaction advisory lock | Transaction-scoped database lock used for wallets | Extend: shared variant for creates |
| Temporal workflows | Long-running, retried jobs with one ID per run | Reuse for the enable job |
| Tenant and customer caches | Cached reads with invalidation | Reuse; cleared at the end of enable |
| Deployment configuration | Feature switches in `config.yaml`, overridable per region by environment variable | Extend: `billing_entities.enabled`, default off |
| Delegated invoicing and grouped invoices | Combining several customers on one invoice | Extend: same-entity check |
| Activity log | Records customer writes with snapshots | Reuse: customer snapshots carry `billing_entity_id`; entities themselves are not recorded |
| Self-billing | Tenant's buyer record in Flexprice's own billing | Reuse unchanged |

## 8. Solution overview
<!-- erd:locked -->

```mermaid
flowchart LR
  Admin([Tenant admin]) --> API[Flexprice API]
  Client([API client]) --> API
  API --> Switch{"Deployment switch on? (new)"}
  Switch -- yes --> Enable["Enable job (new)"]
  API --> Entities["Billing entities (new)"]
  API --> Customers[Customers + entity]
  Enable --> Entities
  Enable --> Customers
  Customers --> Billing[Billing run / finalize]
  Billing --> Numbering["Counter per prefix (changed)"]
  Billing --> Snapshot["Billing entity snapshot (new)"]
  Snapshot --> PDF[PDF + hosted page]
  Entities --> Tax["Entity tax rates (new level)"]
  Tax --> Customers
  classDef new stroke:#3293d9,stroke-width:2px
  class Switch,Enable,Entities,Numbering,Snapshot,Tax new
```

Main flow (UC1 → UC4):
1. With the deployment switch on, admin enables an environment; the enable job creates its default entity and switches it to `enabling`.
2. The job assigns the environment's existing customers to the default entity and switches it to `enabled`.
3. Admin creates a second entity with its own prefix, billing details and tax rates.
4. Client creates a customer under the second entity; the customer gets that entity's tax rates.
5. The billing run finalizes the customer's invoice: the number comes from the entity prefix's counter and the biller is frozen into the snapshot.
6. The PDF and hosted page show the entity as biller.

## 9. Detailed design
<!-- erd:locked -->

### 9.1 Data model

```mermaid
erDiagram
  TENANT ||--o{ ENVIRONMENT : owns
  ENVIRONMENT ||--o{ BILLING_ENTITY : contains
  BILLING_ENTITY ||--o{ CUSTOMER : bills
  BILLING_ENTITY ||--o{ TAX_ASSOCIATION : "default rates"
  CUSTOMER ||--o{ INVOICE : receives
  ENVIRONMENT ||--o{ INVOICE_SEQUENCE : numbers
  ENVIRONMENT ||--o{ SETTING : configures
  SETTING {
    string key "new key: billing_entity_config"
    jsonb value "mode: off, enabling, enabled"
  }
  BILLING_ENTITY {
    string id PK "be_"
    string name
    bool is_default
    string invoice_number_prefix
    jsonb billing_details
  }
  CUSTOMER {
    string billing_entity_id "new"
  }
  INVOICE {
    jsonb billing_entity "new"
    string billing_entity_id "new"
  }
  INVOICE_SEQUENCE {
    string prefix "new, in unique key"
  }
```

New table `billing_entities` (base, environment and metadata columns as every environment-scoped table):

| Column | Type | Null | Default | Why |
|---|---|---|---|---|
| `id` | varchar(50) | no | | Prefix `be_` |
| `name` | varchar(255) | no | | Printed as the biller name on invoices |
| `is_default` | bool | no | false | One per environment: partial unique index on (tenant, environment) where default and published |
| `invoice_number_prefix` | varchar(20) | no | | Distinct current prefix per environment (FR-7) |
| `billing_details` | jsonb | no | `{}` | Email, help email, phone, address; same shape as tenant billing details |

Changed tables:

| Table | Column / change | Type | Null | Why |
|---|---|---|---|---|
| `settings` | new key `billing_entity_config`, value `{"mode": "off" \| "enabling" \| "enabled"}` | | | FR-1. No row means `off`; only enablement writes it |
| `customers` | `billing_entity_id` | varchar(50) | yes | NULL only while the environment is off or before the backfill reaches the row; immutable once set. Index (tenant, environment, `billing_entity_id`) built concurrently |
| `invoices` | `billing_entity` | jsonb | yes | Written at finalization for customers with an entity (FR-17) |
| `invoices` | `billing_entity_id` | varchar(50) | yes | FR-25. NULL only while the environment is off or before the backfill reaches the row; immutable once set. Index (tenant, environment, `billing_entity_id`) built concurrently |
| `invoice_sequences` | `prefix` | varchar(20) | see migration | Counter key becomes (tenant, environment, prefix, period) |
| `tax_associations` | new `entity_type` value `billing_entity` | | | Entity default rates; no schema change |

Migration notes:
- All additions are nullable or defaulted; `customers.billing_entity_id`, `invoices.billing_entity_id` and
  their indexes need no backfill at deploy. Off environments are never backfilled.
- Migrations run before the new code rolls out and must stay additive, because old pods keep running
  against the migrated schema. `invoice_sequences` therefore changes in two releases:
  1. **This change:** add `prefix` nullable, fill existing rows with their environment's effective
     prefix (stored setting, else the default), build the new unique index beside the old one. New code
     keeps one counter per period and records the current prefix on the row, so numbering behaves
     exactly as today. It increments with an update, then an insert that ignores conflicts, then the
     update again, naming no unique index, so it keeps working when the old index is dropped.
  2. **Follow-up release:** fill remaining empty prefixes, drop the old unique index and add the prefix
     to the counter key. Pods still on this change keep working during that rollout. Until it is
     deployed, prefixes other than the environment prefix cannot get their own row, so no environment is
     enabled before it.

### 9.2 API contracts

**Enable** — `POST /v1/billing-entities/enable` · tenant super admin · environment from the request

Request: none. Response `202 {"mode": "enabling"}`; on an enabled environment `200 {"mode": "enabled"}`.
Errors: `403` not a super admin; `400` the environment uses an external tax engine (FR-8); `400` the deployment switch is off (FR-20).

**Status** — `GET /v1/billing-entities/status` → `{"mode": "off" | "enabling" | "enabled"}` for the request's environment

**Entities** — environment-scoped, require `enabled` (else 400 "not enabled")

| Method | Path | Notes |
|---|---|---|
| `GET` | `/v1/billing-entities` | List |
| `POST` | `/v1/billing-entities` | Create (non-default) |
| `GET` | `/v1/billing-entities/:id` | Read |
| `PUT` | `/v1/billing-entities/:id` | Edit name, prefix, billing details |

```json
{
  "id": "be_01J...",
  "name": "Acme EU",
  "is_default": false,
  "invoice_number_prefix": "EU",
  "billing_details": {
    "email": "billing@acme.eu",
    "help_email": "help@acme.eu",
    "phone": "+31 20 000 0000",
    "address": {"address_line1": "Main 1", "address_city": "Amsterdam", "address_postal_code": "1011",
                "address_country": "NL"}
  },
  "metadata": {},
  "created_at": "2026-10-27T10:00:00Z",
  "updated_at": "2026-10-27T10:00:00Z"
}
```

Entity default tax rates use the existing tax association endpoints with `entity_type: "billing_entity"`
and `entity_id` set to the entity.

**Changes to existing endpoints**

| Endpoint | Change |
|---|---|
| Create customer | Optional `billing_entity_id` (FR-12, FR-15) |
| Update customer | `billing_entity_id` not accepted (FR-13) |
| Change customer billing entity | `POST /customers/{id}/billing-entity` (FR-13) |
| List / search customers and invoices | Optional `billing_entity_id` filter (FR-22) |
| Customers and invoices: Get, List, outbound webhooks | `billing_entity_id` field (FR-23) |
| Update `invoice_config` setting | Prefix change rejected from `enabling` on (FR-11) |
| Create, update or delete tenant-level tax association | Rejected from `enabling` on (FR-11) |
| Update `tax_config` setting | External provider rejected from `enabling` on (FR-8) |
| Update or delete `billing_entity_config` setting | Always rejected; only enablement changes the mode (FR-1) |

| Error | Status | When |
|---|---|---|
| Billing entities not enabled | 400 | Entity field, filter or endpoint while off or enabling; the mode is re-read from the database first |
| Entity not found in this environment | 400 | Body or filter names another environment's entity |
| Prefix in use | 409 | FR-7 |
| External tax engine | 400 | Enable with an external engine, or external engine in an enabling or enabled environment (FR-8) |
| Setting owned by entity | 400 | FR-11 |
| Cross-entity invoice | 400 | FR-21 |
| `invalid_operation` | 400 | Enable while the deployment switch is off (FR-20) |

### 9.3 Flows

**Environment mode**

```mermaid
stateDiagram-v2
  [*] --> off
  off --> enabling: admin enables (default entity created)
  enabling --> enabled: backfill done, billing details copied
  note right of off: No entities. Entity fields rejected. Today's behaviour.
  note right of enabling: Entities exist. New customers and invoices get an entity. Entity fields still rejected.
  note right of enabled: Entity fields accepted. Every customer and invoice has an entity.
```

**Enable job** (UC1; FR-1 to FR-4, NFR-4)

```mermaid
sequenceDiagram
  actor Admin
  participant API
  participant Job as Enable job
  participant DB as Database
  participant Cache
  Admin->>API: Enable
  API->>Job: Start (one run per tenant and environment)
  API-->>Admin: 202 enabling
  Note over Job,DB: Step 1 (one transaction)
  Job->>DB: Take the environment's exclusive enable lock
  Job->>DB: Create the default entity named after the tenant, with the environment prefix
  Job->>DB: Copy the environment's tenant-level tax links to it
  Job->>DB: Mode = enabling
  Note over Job,DB: Step 2 (batches of 1,000, resumable)
  loop until no customer without an entity
    Job->>DB: Assign a batch of the environment's customers to the default entity (not activity-logged)
  end
  loop until no invoice without an entity
    Job->>DB: Assign a batch of the environment's invoices to the default entity (not activity-logged)
  end
  Note over Job,DB: Step 3 (one transaction)
  Job->>DB: Copy tenant billing details into the default entity's billing details
  Job->>DB: Assign any remaining customers and invoices, mode = enabled
  Job->>Cache: Clear environment and customer caches
```

**Customer create** (UC3; FR-12, FR-14, NFR-4)

```mermaid
sequenceDiagram
  actor Client
  participant API
  participant DB as Database
  Client->>API: Create customer (optional entity)
  API->>DB: Begin, take the environment's shared enable lock
  API->>DB: Read the mode (database, not cache)
  alt off
    API->>DB: Store customer with no entity, copy tenant-level tax rates
  else enabling
    API->>DB: Reject a named entity; find the environment's default entity (create it if missing)
    API->>DB: Store customer with the default's ID, copy its auto-apply tax rates
  else enabled
    API->>DB: Find the named entity, else the environment's default (create it if missing)
    API->>DB: Store customer with that entity's ID, copy its auto-apply tax rates
  end
  API->>DB: Commit
  API-->>Client: Customer with billing_entity_id
```

Shared locks never block each other; a create waits only while step 1 of an enablement holds the
exclusive lock. A create either commits before step 1 (and is assigned in step 2) or sees `enabling`.
Once the environment is `enabled`, creates skip the lock: no enablement can follow.

**Finalize and render** (UC4; FR-16 to FR-18)

```mermaid
flowchart TD
  F[Finalize invoice] --> C{Invoice has an entity?}
  C -- no --> P0[Prefix = environment prefix]
  C -- yes --> P1[Prefix = entity's prefix]
  P0 --> N[Next value of counter for prefix + period]
  P1 --> N
  N --> S{Invoice has an entity?}
  S -- yes --> SN[Store billing entity snapshot if empty]
  S -- no --> D[Done]
  SN --> D
  D --> R[Render PDF / hosted page]
  R --> Q{Has snapshot?}
  Q -- yes --> B1[Biller from snapshot]
  Q -- no --> I{Draft?}
  I -- no --> B3[Biller from the tenant, as today]
  I -- yes --> E{Invoice has an entity?}
  E -- yes --> B2[Biller from the entity now]
  E -- no --> B3
```

During `enabling`, a customer the backfill has not reached yet belongs to its environment's default
entity: it can only predate enablement, when the default was the only entity. Every rule above treats it
that way, so its invoices number, render and tax exactly as after the backfill. Invoice create stores the
customer's entity on the invoice (FR-25), and numbering and rendering read only the invoice's entity. A
draft from before enablement that finalizes before the backfill reaches it bills as the tenant, like other
invoices issued before enablement; its number is the same, since the default entity keeps the environment prefix.

### 9.4 Jobs and events

| Job or event | Change |
|---|---|
| Enable job | New Temporal workflow, one run per tenant and environment (§9.3) |
| Outbound webhooks for customers and invoices | Payload gains `billing_entity_id` |
| Inbound gateway webhooks | Unchanged |
| Exports, scheduled tasks, usage processing | Unchanged |
| Environment create and clone | A new environment starts off; clone from or into an enabling or enabled environment is rejected |

## 10. Cross-cutting concerns
<!-- erd:locked -->

| Concern | How the design handles it | NFR |
|---|---|---|
| Backward compatibility | Off environments follow today's paths; new request fields optional, response field additive | NFR-1, NFR-2 |
| Concurrency: enable vs creates | Exclusive lock in enable step 1, shared lock in creates until `enabled`; mode read from the database | NFR-4, NFR-7 |
| Concurrency: numbering | Counter increment in the finalize transaction; unique invoice number index; prefix edits never repeat a number because a prefix always shares one counter | NFR-3 |
| Stale caches | Decisions use stored data, not the cached mode; caches cleared at the end of enable | NFR-4 |
| Idempotency | One enable run per tenant and environment; backfill only touches customers and invoices without an entity; snapshot written only if empty | NFR-5, NFR-8 |
| Failure: enable job crashes | Temporal retries the step; steps 1 and 3 are single transactions, step 2 resumes | NFR-8 |
| Failure: customer or invoice missed by backfill | Step 3 assigns any remaining customer and invoice in the same transaction that sets `enabled` | NFR-4 |
| Performance | Concurrent index build; batch entity lookup per page; backfill batches of 1,000 | NFR-6, NFR-8 |
| Multi-tenancy | Entities are tenant- and environment-scoped; body and filter entities are checked against the request's environment | — |
| Observability | Enable job logs each step with counts | — |
| Activity log | Customer snapshots carry `billing_entity_id`; the backfill and entity changes are not recorded | — |

## 11. Risks & open questions
<!-- erd:locked -->

| Risk | Likelihood / Impact | Mitigation |
|---|---|---|
| An environment is enabled before the follow-up numbering release is deployed | Low / High: non-default entities cannot number | The deployment switch stays off until that release is deployed |
| The switch is turned on before per-entity integrations ship | Low / High: non-default entities' payments and syncs reach the environment's shared accounts | Switch defaults off; turned on per region only after the next phase is deployed |
| Large tenants make the backfill slow | Low / Low: billing keeps working during `enabling` | Batches of 1,000; progress logged |
| Tenants expect the series to continue after a mid-period prefix change | Low / Low | Documented in release notes (UC6) |

| Question | Answer |
|---|---|
| Is billing entity mode set per tenant or per environment? | Per environment, like every other billing setting: a tenant can enable a sandbox first, and enable and status act on the request's environment (2026-10-28). |
