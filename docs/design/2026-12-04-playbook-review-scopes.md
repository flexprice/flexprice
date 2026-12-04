# Automation Engine — scoped PR review

One implementation direction. Review each PR against its immediate parent. The
former integration bundle is redistributed into its owning scopes; no separate
runtime follow-up stack is required.

[ERD](https://linear.app/flexprice/document/erd-playbooks-fe0d29ef97a4)

| Scope / PR | Base | Review responsibility |
| -- | -- | -- |
| [A #3630](https://github.com/flexprice/flexprice/pull/3630) | original develop base | Domain/tenant policy contracts, shared action command/result, typed configuration and resource registry interfaces |
| [B #3631](https://github.com/flexprice/flexprice/pull/3631) | A | Historical compatibility storage and reminder links; no independent execution engine |
| [C #3632](https://github.com/flexprice/flexprice/pull/3632) | B | Six definition tables, typed action JSONB/config migration, schema and matching generated Ent |
| [D #3633](https://github.com/flexprice/flexprice/pull/3633) | C | Five execution/history/outbox/claim tables and generated Ent |
| [E #3634](https://github.com/flexprice/flexprice/pull/3634) | D | Scoped invoice/customer facts, normalized configuration persistence, publisher identity and PostgreSQL tests |
| [F #3635](https://github.com/flexprice/flexprice/pull/3635) | E | Shared customer/wallet/subscription executor, onboarding activity delegation, reminder/email adapter, shared calendar policy and DI; no legacy runner |
| [G #3637](https://github.com/flexprice/flexprice/pull/3637) | F | Central engine, invoice/customer registration and permission checks, API/email-preview/CORS, idempotent scheduler and Temporal wiring; no legacy cron executor |
| [I #3640](https://github.com/flexprice/flexprice/pull/3640) | G | Immutable revisions, full owner FKs, required scope and publication guards with PostgreSQL regression checks |
| [J #3641](https://github.com/flexprice/flexprice/pull/3641) | I | Published priority, explicit lifecycle/sequence/readiness and API tests |
| [H #3638](https://github.com/flexprice/flexprice/pull/3638) | J | Final ERD/HLD/LLD/schema/API/scopes, verification and generated Swagger/OpenAPI; documentation only |

```mermaid
flowchart LR
 A[A contracts] --> B[B compatibility storage]
 B --> C[C definition storage] --> D[D execution storage]
 D --> E[E repositories] --> F[F reusable actions and delivery]
 F --> G[G engine APIs and Temporal]
 G --> I[I integrity] --> J[J lifecycle]
 J --> H[H final documentation and contracts]
```

H is intentionally last, so generated API contracts describe the final runtime.
I and J retain focused corrective reviews. K #3642 and integration #3644 are
superseded by the scoped PRs above and closed. #3646–#3648 were previously absorbed
into the former integration branch; #3649 is closed. No merge into develop or
deployment is performed by this redistribution. Existing working trees and
uncommitted user changes are untouched.

## Review size

Changed lines below mean additions plus deletions, not source-file length.
Generated Ent is shown separately and should be collapsed during review; schema,
SQL, templates, handwritten code and tests remain the review focus.

| Scope | Files | Handwritten changed lines | Generated changed lines |
| -- | --: | --: | --: |
| A | 16 | 1251 | 0 |
| B | 51 | 516 | 23369 |
| C | 62 | 196 | 26577 |
| D | 53 | 161 | 26411 |
| E | 10 | 2301 | 0 |
| F | 25 | 3268 | 0 |
| G | 21 | 2538 | 0 |
| I | 69 | 186 | 2314 |
| J | 6 | 383 | 0 |
| H | 7 | 654 | 14603 |

## Verification and rollout boundaries

The rebuilt final runtime tree is identical to the tested shared implementation:
`internal/`, `cmd/`, `ent/` and `migrations/` have no differences. Moving commits
changes review packaging, not behavior. Intermediate-scope checks are recorded
below as they complete.

- Normal-compiler final regression suites passed for service, onboarding activities,
  Temporal workflows/cron, API and server. PostgreSQL integration, lint-ci,
  migration checksums and generated API validation previously passed on that
  identical runtime tree.
- Definition storage includes nullable typed action JSONB; publication guards
  and the assertions that depend on them belong to I. Earlier repository tests
  do not assert unintroduced I guards.
- Onboarding typed activity names, arguments/results and workflow command order
  remain unchanged. Both triggers use existing owning business services.
- New effect identities reconcile committed wallet/subscription resources. Drain
  or reconcile pre-change in-flight onboarding effects before rollout. No deployed
  Temporal-history replay or live-provider E2E certification was performed.
- Legacy storage/history stays for compatibility; no duplicate legacy runner or
  cron implementation is introduced in the rebuilt F/G diffs.
- Full financial-policy assignments, approvals/exceptions and contract/payment/
  accounting adapters remain separately designed future scopes in the same
  architecture. The full product PRD is not reduced to invoice scope.


### Independent boundary checks after redistribution

- E: all 84 forward migrations available at that scope replayed into a disposable PostgreSQL 17 database; E-only PostgreSQL repository tests passed (2.862s), without I's later publication guards.
- F: shared-action/retirement/owning-service retry service tests passed (3.602s); onboarding activity SDK tests passed (2.137s), before any G engine code is present.
- Final I/J tree: scoped PostgreSQL integrity tests passed again (1.526s); final normal-compiler package suite including CORS middleware passed. The exact-runtime tree comparison is clean.
- G: independently compiled/tested before I/J; focused engine service tests passed (1.888s), API/server packages compiled and Temporal cron tests passed. Preview fixtures are available in G; readiness assertions are introduced in J.
