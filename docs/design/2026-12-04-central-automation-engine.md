# Central Automation Engine

The `/v1/automations` APIs configure normalized automation definitions, revisions,
triggers, typed conditions, reusable actions and email configuration. Published
components are immutable. Invoice Playbooks are the first registered consumer;
other resource/action types fail validation rather than pretending to work.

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

- Resource: finalized unpaid invoices with a due date and positive balance.
- Conditions: status, currency, customer.segment (eq), remaining_balance (eq/gt).
- Action: billing-contact email with invoice variables and human review or
  tenant-permitted automatic sending.
- Timing: daily evaluation in an IANA timezone; invoice due-date offsets 0..365.
- Unsupported: before-due actions, arbitrary recipients, other resources, tasks,
  subscription mutations, OR expressions, recurrence and explicit replay.
- Late enrolment schedules today/future checkpoints, not historical backlog.
- Archive cancels pending work; pause holds it. History remains available.
- API pagination uses cursor/limit for history and definitions. Preview currently
  evaluates a bounded candidate page; its cursor is a candidate cursor.

## Legacy compatibility and rollout

The legacy collection tables remain intact and readable. Legacy definition
mutations/manual runs are retired; the old global schedule is paused on worker
startup. Running onboarding workflows remain unchanged.

Existing legacy definitions/runs are not automatically converted: audience,
unsupported action kinds and already-sent history require a reviewed migration.
Do not enable new automations for legacy-enrolled invoices without reconciling
that history. A scoped candidate exclusion protects those invoices meanwhile.

The central migration is additive and forward-only. Apply with the standard
migration runner; do not use an Ent reset on an existing database. Verify schema,
PostgreSQL concurrency/rollback tests, Temporal timers and service regressions
before rollout. Provider uncertainty still requires provider-specific
idempotency/reconciliation; the engine does not promise exactly-once delivery.
