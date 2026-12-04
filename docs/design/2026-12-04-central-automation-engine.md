# Central Automation Engine

The `/v1/automations` APIs configure normalized automation definitions, revisions,
triggers, typed conditions, reusable actions and email configuration. Published
components are immutable. Invoice and customer Playbooks use the same engine;
unsupported resource/action combinations fail validation.

Creation and execution are separate. Configuration writes are atomic and use an
expected version. Activation ensures a tenant/environment Temporal coordinator
schedule before publishing. The coordinator wakes every minute, but a definition
is evaluated only when its daily local-time schedule is due. Failed scans retry
without advancing the definition's next evaluation time.

The invoice provider pages indexed invoice IDs and supplies current facts. The
engine checks higher-priority definitions before claiming an invoice, regardless
of their current scan page. Scoped occurrence uniqueness and resource claims
prevent concurrent duplicate enrolment. Completed occurrences do not restart
merely because a revision changes.

Enrolment atomically writes an execution, action progress and an outbox command.
The coordinator starts a stable Temporal workflow ID and reconciles incomplete
starts. Failed workflows can resume the same business execution. Each execution
uses durable timers and periodically checks durable approval/delivery state;
it does not require an approval signal to remain reliable.

The send_email adapter reuses reminder rendering, human review and email queueing.
Queued is intermediate; the action completes only after a sent/delivered email
record is observed. Step execution IDs remain the queue idempotency identity
across retries. Customer-contact spacing is based on actual sent emails. Tenant
review policy cannot be weakened by an automatic action preference. Intentional
policy holds do not consume the provider retry window.

Scope locks serialize effects with configuration lifecycle changes. Every query
and reference is tenant/environment scoped. PostgreSQL enforces scoped parent
references, immutable occurrence identity, action identity and invoice claims.

## Current supported contract

- Invoice resource: finalized unpaid invoices with a due date and positive balance.
- Customer resource: published customers; facts include segment, status and external ID.
- Conditions: status, currency, customer.segment (eq), remaining_balance (eq/gt).
- Action: billing-contact email with invoice variables and human review or
  tenant-permitted automatic sending.
- Timing: daily evaluation in an IANA timezone; invoice due-date offsets 0..365.
- Customer actions: ensure/create customer, create wallet and create subscription,
  through the same business-action executor used by onboarding activities.
- Customer timing: customer_created_at offsets 0..365; equality conditions on
  status, customer.segment and external_id.
- Unsupported: before-due emails, arbitrary recipients, payment/contract/accounting
  adapters, tasks, OR expressions, recurrence and explicit replay.
- Late enrolment schedules today/future checkpoints, not historical backlog.
- Archive cancels pending work; pause holds it. History remains available.
- API pagination uses cursor/limit for history and definitions. Preview currently
  evaluates a bounded candidate page; its cursor is a candidate cursor.

## Legacy compatibility and rollout

The legacy collection tables remain intact and readable. Legacy definition
mutations/manual runs are retired; the old global schedule is paused on worker
startup. The duplicate legacy runner and cron activities are removed in N.
Onboarding workflow commands and typed activity contracts remain unchanged;
activity implementations delegate to the shared business-action executor.

Existing legacy definitions/runs are not automatically converted: audience,
unsupported action kinds and already-sent history require a reviewed migration.
Do not enable new automations for legacy-enrolled invoices without reconciling
that history. A scoped candidate exclusion protects those invoices meanwhile.

The central migration is additive and forward-only. Apply with the standard
migration runner; do not use an Ent reset on an existing database. Verify schema,
PostgreSQL concurrency/rollback tests, Temporal timers and service regressions
before rollout. Provider uncertainty still requires provider-specific
idempotency/reconciliation; the engine does not promise exactly-once delivery.

## Read-only email delivery preview

`POST /v1/automations/{id}/email-preview` accepts `{ "subject": "…", "body": "…" }` from the unsaved editor and returns `{ "subject": "…", "html": "…", "text": "…" }`. Collections read permission, tenant/environment scope and access to the automation are required. Subject is limited to 255 Unicode characters, body to 100,000 bytes, and the request to 128 KiB.

The endpoint reuses `render.PaymentReminder`, the actual dispatch HTML/text renderer. Known variables are filled with an explicitly illustrative invoice, using tenant branding/contact details. Invoice-specific billing-entity overrides, recipients and PDF availability are resolved at send time. Preview does not save revisions, change execution state, mint invoice tokens, queue emails or call a provider. The console displays HTML in a sandbox with no scripts, forms or top-navigation privileges. SlashDocs uses a mock-only fixture generated by the same renderer.


## Shared capability boundary (L–O)

```mermaid
flowchart TD
 ON[CustomerOnboardingWorkflow] --> T[Existing typed customer activities]
 API[Automation API] --> REV[Immutable configuration revision]
 REV --> SCAN[Shared scan / claim / outbox]
 SCAN --> EXEC[AutomationExecutionWorkflow]
 EXEC --> REG[Allowlisted action adapter]
 T --> COMMON[AutomationActions]
 REG --> COMMON
 COMMON --> OWN[Existing customer / wallet / subscription services]
 EXEC --> MAIL[Existing reminder / approval / email delivery]
```

Triggers and workflow histories remain separate. Business actions, configuration
conversion and owning financial services are reused. Customer resources do not
require the collections feature flag; route-level collections permissions remain,
and business actions additionally require the current publisher's owning-service
write and customer-read permissions. The publisher is derived from authenticated
revision authorship, never a client-supplied actor. Inactive users, revoked roles
and suspended tenants fail closed at execution.

```json
{
  "kind": "customer_playbook",
  "resource_type": "customer",
  "actions": [{
    "action_key": "wallet",
    "type": "create_wallet",
    "position": 1,
    "timing": {"anchor": "customer_created_at", "offset_days": 0},
    "config": {"currency": "usd", "wallet_type": "PRE_PAID"}
  }]
}
```

This is a configuration fragment; create also requires name and a daily schedule.
Action config is nullable JSONB on automation_actions, validated using the existing
onboarding typed models. Email retains its separate typed component. No new action
runner or duplicate resource table is introduced.

Scoped action locks serialize retries. New wallet effects record action key and
configuration fingerprint in existing metadata. New subscriptions use a stable
scoped resource ID plus configuration fingerprint. This reconciles committed
resources; it does not guarantee exactly-once external effects. Pre-change in-flight
onboarding effects need draining/reconciliation because they lack these identities.
No historical data is dropped. Full policy approvals, exception cases, payments
and accounting remain the full product design, with separate implementation scopes.
