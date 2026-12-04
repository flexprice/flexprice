# Automation Engine — implementation and specification index

Status: invoice candidate under review, updated 4 December 2026. Code availability is separate from product approval and production readiness.

## Read each document for one purpose

| Document | Responsibility |
| --- | --- |
| [PRD](https://linear.app/flexprice/document/prd-automation-engine-and-invoice-playbooks-73cadefef608) | Customer experience, FR-001–008, candidate business rules, scope and acceptance |
| [ERD](https://linear.app/flexprice/document/erd-automation-engine-and-invoice-playbooks-fe0d29ef97a4) | Eleven tables, JSON column dictionary, cardinalities, scoped ownership, constraints and indexes |
| [HLD](https://linear.app/flexprice/document/hld-playbooks-automation-engine-98d73bb1648d) | Components, creation/execution diagrams and consistency boundaries |
| [LLD](https://linear.app/flexprice/document/lld-playbooks-evaluation-and-execution-69cc3d5d8cad) | Actual Temporal activities, provider/action interfaces, timing, approval correlation and states |
| [API](https://linear.app/flexprice/document/api-playbooks-automation-contracts-c7e2ff6357a9) | Responsibilities and JSON request/response models for 12 operations plus deprecated archive alias |
| [Test plan](https://linear.app/flexprice/document/test-plan-playbooks-requirements-and-verification-d1645b477386) | FR/BR-to-code/test traceability, verified evidence and missing scenarios |
| [ADR / review scopes](https://linear.app/flexprice/document/adr-playbooks-decisions-and-release-gates-25d450db3f59) | Alternatives, rationale, pending decisions, rollout gates and A–K PR ownership |
| [UX references](https://linear.app/flexprice/document/ux-playbooks-screen-references-ae399ccd9d65) | Historical screen references; not evidence of implemented frontend capabilities |

The legacy collection playbook document is historical compatibility context. It does not define the current central API or launch scope.

## Current end-to-end flow

```mermaid
flowchart TD
 A["Create / PATCH draft"] --> B["Transaction: automation identity + revision + trigger / conditions / actions / email"]
 B --> C["Preview: read-only candidate projection"]
 C --> D["Activate selected ready draft"]
 D --> E["Temporal schedule preflight + atomic publication"]
 E --> F["Minute coordinator; published daily local evaluation"]
 F --> G["Scoped invoice provider + published-priority matching"]
 G --> H["Transaction: occurrence + claim + execution / actions + start outbox"]
 H --> I["Stable Temporal execution workflow"]
 I --> J["Tick: lifecycle / resource / policy checks"]
 J --> K["Existing reminder review + frozen email queue"]
 K --> L["Separate dispatcher; observe email result"]
 L --> J
```

Only invoice_playbook/invoice/send_email is registered. Conditions are AND; supported fields are status, currency, customer.segment (eq) and remaining_balance decimal-string eq/gt. Current invoice timing permits due-date offsets 0–365; before-due support is not shipped.

A published revision owns name, description, priority and all configuration. Kind/resource remain stable identity fields. New edits do not change existing executions. Resume continues the publication and never publishes an unfinished draft. Archive preserves history and cancels pending ledger work; already accepted external sends may not be retractable.

## Feedback triage and corrections

The three supplied reviews mixed documentation standards, verified defects and unresolved product choices. Treat recommendations as evidence to evaluate, not automatic requirements to rename tables or invent launch policies.

| Finding | Resolution | Scope |
| --- | --- | --- |
| PRD mixed product intent with implementation promises | Compact FR/BR product document; separate capability matrix, approval status and UX gallery | K |
| ERD mixed architecture, APIs and data; examples differed from code | Separate HLD/LLD/API/Test/ADR; actual columns and API envelopes in JSON | K |
| Draft metadata changed the interpretation of published work | Move name/description/priority into revision snapshots | I |
| FKs allowed an executed action from a different revision | Explicit revision_id on action progress; full execution/action owner FKs | I |
| Nullable environment could bypass composite ownership; duplicate triggers | Required scope columns and unique trigger per revision | I |
| Published configuration mutable through SQL updates | Database publication/update guards, with operational schedule updates allowed | I |
| Action progress sorted by date instead of explicit sequence | Query action position; validate nondecreasing dates at publication | I/J |
| Draft priority could change the active winner | Load and sort published definitions before matching | J |
| Activate implicitly resumed; archive contract unclear | Separate resume and archive POST routes; deprecated DELETE alias | J |
| Readiness did not identify missing content | Shared GET/preview field paths for name/actions/email content | J |
| Retry/audit/provider guarantees overstated | Explicit remaining release gates, without inventing unapproved policies | K |

The central migration is additive and forward-only. Apply with the standard
migration runner; do not use an Ent reset on an existing database. Verify schema,
PostgreSQL concurrency/rollback tests, Temporal timers and service regressions
before rollout. Provider uncertainty still requires provider-specific
idempotency/reconciliation; the engine does not promise exactly-once delivery.

## Read-only email delivery preview

`POST /v1/automations/{id}/email-preview` accepts `{ "subject": "…", "body": "…" }` from the unsaved editor and returns `{ "subject": "…", "html": "…", "text": "…" }`. Collections read permission, tenant/environment scope and access to the automation are required. Subject is limited to 255 Unicode characters, body to 100,000 bytes, and the request to 128 KiB.

The endpoint reuses `render.PaymentReminder`, the actual dispatch HTML/text renderer. Known variables are filled with an explicitly illustrative invoice, using tenant branding/contact details. Invoice-specific billing-entity overrides, recipients and PDF availability are resolved at send time. Preview does not save revisions, change execution state, mint invoice tokens, queue emails or call a provider. The console displays HTML in a sandbox with no scripts, forms or top-navigation privileges. SlashDocs uses a mock-only fixture generated by the same renderer.
Scope I backfills only metadata currently available in the base row; overwritten historical values cannot be recovered. Audit existing invalid rows before migration. No production migration has been executed.

## Boundaries still requiring review

- Lowest published priority wins and one initial invoice occurrence are candidate product rules. Configurable groups, recurrence and replay are not implemented.
- Coordinator cadence, definition evaluation, persisted action due time and permitted sending time are distinct. Tenant defaults do not rewrite snapshots or materialized instants.
- Approval uses durable reminder/email polling, not a new signal endpoint or complete immutable decision ledger. Rejection/expiry and permission revocation semantics remain open.
- Temporal retry counts are per run; a global budget, failed-work intervention, stuck-run alerts and fairness/load evidence remain release gates.
- Stable email keys do not prove exactly-once external delivery after uncertain provider responses. Provider reconciliation needs end-to-end evidence.
- Full monitoring aggregates, frontend product state presentation, accessibility and two-tab/zoom fixes are not included in this backend work.

See [scoped PR review](2026-12-04-playbook-review-scopes.md) for branch order and validation.
