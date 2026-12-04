# Automation Engine — scoped PR review

[ERD, HLD and LLD](https://linear.app/flexprice/document/hld-lld-and-erd-automation-engine-and-invoice-playbooks-fe0d29ef97a4)

## Review scopes and pull requests — 4 December 2026

The original foundation is split into **eight stacked PRs**, followed by focused integrity, lifecycle and centralization changes. Review each against its immediate parent branch; the original aggregate [PR #3585](https://github.com/flexprice/flexprice/pull/3585) is retained as a superseded reference. The detailed schema and API models remain in the linked ERD.

| Scope | PR | Depends on | What to review |
| -- | -- | -- | -- |
| **A** | [contracts and tenant policy](https://github.com/flexprice/flexprice/pull/3630) | develop | Domain contracts, typed conditions/actions and tenant timezone/send-time/review policy. No new API or execution. |
| **B** | [legacy compatibility storage](https://github.com/flexprice/flexprice/pull/3631) | A | Four legacy compatibility tables and reminder linkage. Review schema + SQL; generated Ent is collapsed. |
| **C** | [automation definition storage](https://github.com/flexprice/flexprice/pull/3632) | B | Six definition tables: automations, revisions, triggers, conditions, actions and email config. Review ownership and immutable revisions. |
| **D** | [execution ledger and outbox storage](https://github.com/flexprice/flexprice/pull/3633) | C | Five execution tables: executions, action progress, events, outbox and resource claims. Review uniqueness, scoped FKs and pending-work indexes. |
| **E** | [scoped repositories and persistence tests](https://github.com/flexprice/flexprice/pull/3634) | D | SQL repositories, candidate facts and persistence fixtures/tests. Review transactions, locking, pagination and duplicate claims. |
| **F** | [reminder approval and delivery integration](https://github.com/flexprice/flexprice/pull/3635) | E | Reminder approval/email integration, stable retry identities, delivery guardrails and compatibility services. New engine still has no routes or workers. |
| **G** | [central engine, APIs and Temporal wiring](https://github.com/flexprice/flexprice/pull/3637) | F | Shared engine, 11 API operations and Temporal scanning/execution. Registers adapters; performs the runtime cutover and retires legacy writes/schedule. |
| **H** | [API documentation and review scope map](https://github.com/flexprice/flexprice/pull/3638) | G | Generated Swagger/OpenAPI and human-authored implementation/review documentation. No runtime change. |

```mermaid
flowchart TD
 A["A · Contracts and tenant policy"] --> B["B · Legacy compatibility storage"]
 B --> C["C · Automation definition storage"]
 C --> D["D · Execution ledger and outbox"]
 D --> E["E · Repositories and persistence tests"]
 E --> F["F · Approval and email delivery integration"]
 F --> G["G · Engine, APIs and Temporal cutover"]
 G --> H["H · API documentation and review map"]
```

**Merge order:** A → B → C → D → E → F → G → H. After a parent merges, retarget the next PR to `develop`. If the parent is squash-merged, rebase the remaining stack before retargeting so earlier changes do not reappear in review. These PRs have been opened for review; none is merged by this task.

**Generated code:** B–D carry Ent output next to the schema changes that generate it. H carries generated API specifications. GitHub collapses those generated paths by default; schemas, SQL migrations, generator templates, tests and implementation remain visible. Generated code is included for reproducible builds and should not be hand-edited.

**Activation boundary:** A–F establish contracts/storage/adapters; G exposes the new engine and changes scheduling. Legacy definition/run conversion and client API adoption remain rollout prerequisites. B retains compatibility storage; C and D add the 11 central engine tables in separate migrations. The split changes packaging, not the intended final database schema or runtime behaviour.

### Scope checks

- **A:** Type/domain and setting tests.
- **B:** Generated Ent/schema/type compilation and migration checksum checks.
- **C:** Schema/migration-model compilation; fresh migration replay through configuration scope.
- **D:** Schema compilation; full split migration replay and final-schema equivalence to the original.
- **E:** Repository/fixture tests and real PostgreSQL concurrency, isolation, revision, rollback and lifecycle checks.
- **F:** Service, reminder/email, DTO and server tests; lint.
- **G:** Service/API/server/Temporal tests; lint; execution regression coverage.
- **H:** Generated API model checks and full final-stack/source equivalence checks.



## Current review path — one implementation direction

The existing A–J foundation PRs remain unchanged. Runtime corrections are folded
into the existing integration PR #3644. Existing K #3642 follows integration and
contains specifications and generated contracts. No L–O review stack is needed.

| Existing scope | PR | Base | Responsibility |
| -- | -- | -- | -- |
| I | [#3640](https://github.com/flexprice/flexprice/pull/3640) | H | Immutable revisions, scoped ownership and integrity guards |
| J | [#3641](https://github.com/flexprice/flexprice/pull/3641) | I | Published priority, lifecycle, readiness and sequence validation |
| Integration | [#3644](https://github.com/flexprice/flexprice/pull/3644) | J | DI/activation, email preview, shared onboarding actions, customer capability/configuration/authorization, additive migration, removal of the duplicate legacy runner |
| K | [#3642](https://github.com/flexprice/flexprice/pull/3642) | Integration #3644 | ERD/HLD/LLD/schema/API/scope documentation and regenerated Swagger/OpenAPI; no runtime changes |

```mermaid
flowchart LR
 A[A] --> B[B] --> C[C] --> D[D] --> E[E] --> F[F] --> G[G] --> H[H]
 H --> I[I integrity] --> J[J lifecycle]
 J --> S0[Integration 3644: shared capabilities and cutover]
 S0 --> K[K 3642: final specifications and API contracts]
```

PRs #3646–#3648 are absorbed into integration #3644 (GitHub marks them merged
into that branch); #3649 is closed as superseded. Their code is retained in
integration and K. No integration merge into develop was performed. B retains legacy history storage. The
redundant runner introduced earlier in F is removed by integration; existing
reminder approval and delivery services are reused. Full financial-policy rules,
assignments, exceptions and contract/payment/accounting adapters remain separate
future scopes within the same central architecture.

Rollout still requires reconciliation of legacy invoice occurrences and pre-change
in-flight onboarding effects. No merge, deployment or production migration.

### Verified final-stack checks

- Normal compiler: `GOGC=80 GOMAXPROCS=2 go test -p 1 ./internal/ee/service ./internal/temporal/activities/customer ./internal/temporal/workflows ./internal/temporal/workflows/cron ./internal/api/v1 ./cmd/server` passed (service 23.440s; server 2.673s).
- The initial functional run also passed with service-only `-N -l` compiler flags; the normal run above supersedes that compile limitation.
- Disposable PostgreSQL 17 integration: `go test -p 1 -tags pgintegration ./internal/repository/ent -run TestAutomationPostgres -count=1` passed (2.037s). All 85 migrations replayed; business JSON roundtrip/immutability, scope, claims, rollback and actor persistence verified.
- `make lint-ci`, `make migrate-check-checksum`, `make generate-ent`, Swagger 2/3 generation and generated JSON checks passed. The migration dry-run after replay emitted an empty delta.
- Generated contracts contain 14 automation operations (13 canonical plus deprecated DELETE), preserving S0 email preview and adding typed config/server publisher fields.
- No deployed-history replay or live-provider E2E was run. Owning-service wallet/subscription retry fixtures are in-memory; they do not establish exactly-once external effects. Reconcile pre-change in-flight onboarding effects before rollout.
- Linear ERD/HLD/LLD/schema/API/delivery/test/ADR pages updated; saved JSON blocks parsed successfully. Full product PRD scope is unchanged.
