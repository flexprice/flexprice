# Automation Engine — scoped PR review

[ERD](https://linear.app/flexprice/document/erd-automation-engine-and-invoice-playbooks-fe0d29ef97a4) · [Specification index](2026-12-04-central-automation-engine.md) · [Decisions and release gates](https://linear.app/flexprice/document/adr-playbooks-decisions-and-release-gates-25d450db3f59)

## Review scopes and pull requests — 4 December 2026

The implementation has **eight original stacked PRs (A–H)** and **three focused feedback follow-ups (I–K)**. Review each against its immediate parent branch; the original aggregate [PR #3585](https://github.com/flexprice/flexprice/pull/3585) is retained as a superseded reference. The ERD owns schemas; API models now live in their separate linked specification.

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

| **I** | [revision integrity](https://github.com/flexprice/flexprice/pull/3640) | H | Revision-owned metadata, full action/execution owner FKs, publication/update guards, required environment and unique trigger; migration and PG regression. |
| **J** | [lifecycle and published priority](https://github.com/flexprice/flexprice/pull/3641) | I | Sort published priority, explicit resume/archive, sequence date validation and shared readiness; service/handler regression tests. |
| **K** | [feedback specifications and generated contracts](https://github.com/flexprice/flexprice/pull/3642) | J | Separate PRD/ERD/HLD/LLD/API/Test/ADR, JSON examples/diagrams, traceability, honest release gates and regenerated Swagger. No runtime changes. |

```mermaid
flowchart TD
 A["A · Contracts and tenant policy"] --> B["B · Legacy compatibility storage"]
 B --> C["C · Automation definition storage"]
 C --> D["D · Execution ledger and outbox"]
 D --> E["E · Repositories and persistence tests"]
 E --> F["F · Approval and email delivery integration"]
 F --> G["G · Engine, APIs and Temporal cutover"]
 G --> H["H · API documentation and review map"]
 H --> I["I · Revision integrity"]
 I --> J["J · Lifecycle and published priority"]
 J --> K["K · Feedback specifications and generated contracts"]
```

**Merge order:** A → B → C → D → E → F → G → H → I → J → K. After a parent merges, retarget the next PR to `develop`. If the parent is squash-merged, rebase the remaining stack before retargeting so earlier changes do not reappear in review. These PRs have been opened for review; none is merged by this task.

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


## Feedback verification and migration limits

- **I:** Fresh replay of 84 migrations in disposable PostgreSQL; TestAutomationPostgres checks pinned metadata, cross-revision actions, published/draft ownership, null environment and one trigger. Service/repository/domain tests, migration checksums and lint pass. Ent dry-run reports no central automation drift; legacy partial-index formatting remains unrelated.
- **J:** API/service regression tests pass for published winner, side-effect-free preview, explicit resume/archive, lifecycle preconditions, omitted versus empty action arrays, readiness and sequence order. Full API, enterprise service, repository, domain, Temporal workflow/activity package checks and make lint-ci pass on the final stack.
- **K:** Generated Swagger/OpenAPI contains 13 operations including the deprecated DELETE alias and exposes revision_state. All JSON examples in the saved specifications parse; creation/execution/relationship diagrams and historical image references are retained.

The migration is forward-only and cannot reconstruct metadata already overwritten before I. Audit existing null/duplicate/invalid ownership rows and rehearse migration locks/recovery before rollout. No production migration, deployment or merge was performed.

Global retry budgets/failed-work intervention, complete approval-decision audit/rejection/expiry, permission revocation semantics, provider uncertainty reconciliation and capacity/authorization end-to-end evidence remain release gates. Product candidate rules still require sign-off. See the linked test plan and ADR for owners and missing evidence.

