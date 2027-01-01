# Plan Versions, Publish to New Contracts or Everyone (Design ERD)

Status: **Proposed**
Date: 2026-12-22
Author: tsage
Ticket: [FLE-1805](https://linear.app/flexprice/issue/FLE-1805)
PRD: [Plan versions](https://linear.app/flexprice/document/prd-plan-versions-publish-and-sync-to-new-contracts-or-everyone-7403e3280a9f)
Prototype: [slashdocs](https://tryslashdocs.razorpay.com/app/d/doc_t7d2spiehhjtxcyc)

---

## 1. Problem statement

Plan price sync is all or nothing. Every change saved since the last sync goes to every contract on the
plan, with no review of what changes for whom.

A tenant cannot give new prices to new contracts only and leave existing contracts on the terms they signed.
Nobody can tell which version of a plan a contract is on either, because `prices.sequence` is a global
counter and means nothing to a person.

We want every plan price change to become a numbered version, published to an audience (New contracts or
Everyone), and to show how many contracts are on each version.

## 2. How it works today

- Saving a plan price makes it live for new subscriptions immediately. Existing subscriptions only change
  when someone calls `POST /plans/{id}/sync/subscriptions`.
- Every price write that subscriptions must react to takes the next value of a global counter into
  `prices.sequence`: create, end (delete), and a critical edit, which ends the old price and creates a
  successor. Name, description and metadata edits do not move it.
- Each subscription stores `synced_price_sequence`. A new subscription starts at the plan's current
  sequence, `MAX(sequence)` over its published usage prices.
- `PriceSyncV2Workflow` pages the subscriptions behind the plan's sequence. Per page it creates missing line
  items for prices with `sequence > synced_price_sequence`, ends open line items whose price ended, then
  stamps the page.
- Only usage prices are synced. Fixed prices, add-ons and entitlements are not.

## 3. Proposed solution

A plan price change creates version N. **Publish** applies version N to the plan's existing subscriptions
based on its audience. Publish is an async job. By default it starts as soon as the version is created.
It can also be scheduled (section 7). There is no unpublished state: a change always belongs to a version
that is published or scheduled to publish.

New: one table, `plan_versions`, and one column, `subscriptions.plan_version`. The sequence counter and
`PriceSyncV2Workflow`, which becomes the publish job, stay. Publish covers usage prices only, as today.

### 3.1 What a version is

- `plan_versions` row: `plan_id`, `version` (counted per plan), `audience`, `price_sequence` (the plan's
  sequence after the change), `published_at`, `published_by`. Nothing else beyond the id, tenant,
  environment and base columns every table carries.
- **Its range** is `(previous version's price_sequence, this version's price_sequence]`. Every price the
  version created or ended has its sequence in that range.
- **Added by N**: a plan usage price in N's range with `created_at` after the previous version's
  `published_at`. On a plan's first version, every price in the range.
- **Ended by N**: a plan usage price in N's range with `end_date` set and `created_at` at or before the
  previous version's `published_at`.

Both come from columns `prices` already has. The range alone is not enough, because creating and ending a
price both put it in the range, and a price can be created with an end date (a time-limited price).
`created_at` is safe to compare because a version's price operations are built after its transaction takes
the plan lock (3.2), so they are always created after the previous version's `published_at`. A clock
difference between pods could only matter if two versions of one plan were created within the same few
milliseconds. The publish guard in 3.2 normally makes the gap seconds or more.

The Versions tab lists each version's added and ended prices from these two rules. An ended price whose end
date is changed again (`effective_from` on a simple update) moves to the later version's range, so it is
listed under the version that last changed its end.
- `subscriptions.plan_version` is the version the subscription is on. `synced_price_sequence` is stamped
  with that version's `price_sequence`.

### 3.2 Creating and publishing a version

`POST /plans/{id}/versions` with `{ audience, prices: { create, update, delete } }`. The price operations
are the existing price service calls.

In one transaction, under an exclusive per-plan lock (`LockWithWait`, key `plan_prices:{plan_id}`):

1. If any target subscription (3.4) has `plan_version` below the latest version, return 409. The previous
   publish is still running, or it failed.
2. Build and apply the price operations, so their `created_at` is taken after the lock.
3. Read the plan's new sequence. Insert version N with it, the audience, `published_at` and `published_by`.

After commit, start the publish job for the plan. Its workflow id is the plan id, so a second publish job
cannot start while one runs, and step 1 stops a second version before it gets that far.

Plan creation is unchanged. A plan's first version is v1.

### 3.3 Subscription creation

Subscription creation takes the same lock in shared mode (`LockSharedWithWait`). Creations do not block
each other, only a new version does. A subscription is created either wholly before version N (it is on
N-1 and N's publish handles it) or wholly after (it is on N with N's prices).

It stores `plan_version` = latest version and `synced_price_sequence` = that version's `price_sequence`.

### 3.4 Publish job

**Target subscriptions** are every subscription on the plan with status active, trialing, draft or
incomplete and `plan_version < N`, of every type: standalone, parent, inherited, grouped invoicing and
delegated invoicing. Each is handled on its own. A child is not handled through its parent. Paused and
cancelled subscriptions are not targets (paused: open question 9.1).

Draft subscriptions are handled exactly like active ones, as the sync does today: publish adds and ends
their line items and bumps their version in the same step.

Because a new version waits for the previous publish, every target is exactly one version behind.

**Everyone**

- **Add.** Each price added by N (3.1) is added to target subscriptions that have no line item for
  it. Every existing add check stays: subscription type owns line items (inherited does not), cadence,
  currency, subscription override and the commitment lock.
- **End.** The existing end query, unchanged. Sequence picks the prices
  (`p.end_date IS NOT NULL AND p.sequence > s.synced_price_sequence`, which is N's range). The line item
  join picks the subscriptions (`li.price_id = p.id AND li.end_date IS NULL`). A subscription without that
  line item matches nothing. Marked-up copies end with their plan price, as today.

**New contracts**

No line item changes. Subscriptions created after the version already have N's prices.

**Both audiences**

Stamp `plan_version = N` and `synced_price_sequence = N.price_sequence` on every target, drafts and
inherited children included.

Overrides stay as today. A subscription that overrode a plan price keeps its override, and publish applies
only the plan's own changes.

The add uses "added by N", not `end_date IS NULL`, because a price can be created with an end date.

### 3.5 Why skipped changes never come back

A subscription that skipped a New contracts version never got that version's line items. Later Everyone
versions only add the prices they added themselves and only end line items that exist. Nothing re-adds the
skipped price, and no history per subscription is needed.

### 3.6 Every place a subscription gets its version

- **Create**: 3.3.
- **Plan change and re-anchor** (`subscription_change_v2.go`) and **inherited child creation**: set
  `plan_version` wherever `synced_price_sequence` is set.
- **Publish status** on the plan and `PlanPricesOutOfSync` on the subscription compare `plan_version` with
  the latest version.

### 3.7 Reads and existing endpoints

- `GET /plans/{id}/versions`: versions newest first, each with its audience, its added and ended prices (3.1) and its
  contract count, grouped on `subscriptions.plan_version` over the target statuses. A version is still
  publishing while any target subscription is below it.

### 3.8 Rollout

- Backfill v1 per plan that has usage prices: audience Everyone, `price_sequence` = the plan's current
  sequence, `published_at` = the backfill time.
- Subscriptions with `synced_price_sequence >= v1.price_sequence` get `plan_version = 1`. The rest stay at
  0. The first publish adds every price they are missing, as the sync does today, and then they follow 3.4
  like every other subscription.

## 4. Use cases

The tenant's example, extended with a deletion-only version for each audience.

```
plan v1 (everyone)              add p1
  s1|v1  p1
---------------------------------------------------------------
plan v2 (new contracts)         add p2
  s1|v2  p1                     skipped, stamped only
  s2|v2  p1, p2                 created after v2
---------------------------------------------------------------
plan v3 (everyone)              add p3
  s1|v3  p1, p3
  s2|v3  p1, p2, p3
  s3|v3  p1, p2, p3             created after v3
---------------------------------------------------------------
plan v4 (everyone)              end p2, add p2.1
  s1|v4  p1, p3, p2.1           no p2 line item, so nothing to end
  s2|v4  p1, p2 (ended), p3, p2.1
  s3|v4  p1, p2 (ended), p3, p2.1
  s4|v4  p1, p3, p2.1           created after v4, p2 already ended
---------------------------------------------------------------
plan v5 (everyone)              end p3
  s1|v5  p1, p3 (ended), p2.1
  s2|v5  p1, p2 (ended), p3 (ended), p2.1
  s3|v5  p1, p2 (ended), p3 (ended), p2.1
  s4|v5  p1, p3 (ended), p2.1
  s5|v5  p1, p2.1               created after v5
---------------------------------------------------------------
plan v6 (new contracts)         end p1
  s1..s5|v6                     keep p1, stamped only
  s6|v6  p2.1                   created after v6
```

| Version | Change | Sequences | Range |
| -- | -- | -- | -- |
| v1 Everyone | add p1 | p1 = 1 | (0, 1] |
| v2 New contracts | add p2 | p2 = 2 | (1, 2] |
| v3 Everyone | add p3 | p3 = 3 | (2, 3] |
| v4 Everyone | end p2, add p2.1 | p2 moves to 4, p2.1 = 5 | (3, 5] |
| v5 Everyone | end p3 | p3 moves to 6 | (5, 6] |
| v6 New contracts | end p1 | p1 moves to 7 | (6, 7] |

- **Creation only (v2, v3).** v3 added p3, so every target gets it. v2 is New contracts,
  so s1 is only stamped.
- **Deletion and creation (v4).** v4 added p2.1, so every target gets it. The end query finds p2
  by sequence and ends the open p2 line items of s2 and s3. s1 never had p2, so nothing happens to it.
- **Deletion only, Everyone (v5).** v5 added nothing. The end query finds p3 and ends the open p3
  line item on every subscription that has one. If only a few subscriptions held the price, the job still
  pages every target to stamp it, and the end query touches only those few line items, through the
  `(tenant_id, environment_id, price_id, status)` line item index.
- **Deletion only, New contracts (v6).** Nothing is ended. Existing subscriptions keep p1. Only
  subscriptions created after v6 start without it.

## 5. UX

Built on ReUI, as in the PRD. Clickable prototype:
[slashdocs](https://tryslashdocs.razorpay.com/app/d/doc_t7d2spiehhjtxcyc). "Sync to contracts" becomes
**Publish**, and the Price sync tab becomes Versions.

The mock shows an unpublished changes banner and an Everyone option that "also get every change since
their version". Both change under this design, see below.

| Where | What | Component |
| -- | -- | -- |
| Plan pricing edit | Saving price edits opens **Publish**. Nothing is saved until it is submitted. | `PublishDialog`: kit `FormDialog`, `SimpleTable`, `ChoiceCards` |
| Publish dialog | The changes being made, **Publish v8 to** New contracts (default) or Everyone, with the contract count for Everyone, and when: now (default) or scheduled (section 7). Submits `POST /plans/{id}/versions`. | same |
| Versions tab | "97 of 1,325 contracts on the latest version, v7", then one row per version with date, audience, added and ended prices, and contracts. From `GET /plans/{id}/versions`. | `PlanVersionHistory`: kit `Section`, `SimpleTable`, `Pill` |
| Plan header, contract page | "v8 · Latest", or "v6 · Latest is v8", from `subscriptions.plan_version`. | `PlanVersionTag`: kit `Pill` |
| States | Loading, error, publishing, scheduled, previous publish still running (409), publish failed. | `TableSkeleton`, `SectionEmpty`, ReUI `Alert` |

What this design changes in the PRD's copy:

- No unpublished changes banner. A change is published when it is saved.
- The Everyone option applies only this version's changes. It does not bring earlier New contracts changes
  to older contracts.
- "v8 · Latest" means the contract has been processed through v8. A contract that skipped a New contracts
  version is on v8 without that version's prices.

## 6. Schema change (ERD) and sequence

### 6.1 ERD

```mermaid
erDiagram
    PLANS ||--o{ PLAN_VERSIONS : "published as"
    PLANS ||--o{ PRICES : "has usage prices"
    PLANS ||--o{ SUBSCRIPTIONS : "billed on"
    SUBSCRIPTIONS ||--o{ SUBSCRIPTION_LINE_ITEMS : "has"
    PRICES ||--o{ SUBSCRIPTION_LINE_ITEMS : "priced by"

    PLAN_VERSIONS {
        string id PK "NEW table"
        string tenant_id
        string environment_id
        string plan_id FK
        int version "counted per plan, unique with plan_id"
        string audience "new_contracts or everyone"
        int64 price_sequence "plan sequence after the change"
        timestamp published_at
        string published_by "user id"
    }
    SUBSCRIPTIONS {
        string id PK
        string plan_id FK
        int plan_version "NEW, default 0"
        int64 synced_price_sequence "existing, = plan_version's price_sequence"
    }
    PRICES {
        string id PK
        string entity_id "plan id"
        string type "USAGE"
        int64 sequence "existing global counter, places the change in a version range"
        timestamp created_at "after the previous publish means added by this version"
        timestamp end_date
    }
```

- `plan_versions` has a unique index on `(tenant_id, environment_id, plan_id, version)`.
- `subscriptions.plan_version int NOT NULL DEFAULT 0`, plus a partial index
  `(tenant_id, environment_id, plan_id, plan_version, id)`, created `CONCURRENTLY`, for the "who is behind"
  scan and the guard in 3.2.
- `audience` is a `types.PlanVersionAudience` enum. Plan
  versions are registered in the activity log as a new entity with a published action.

### 6.2 Sequence

```mermaid
sequenceDiagram
    actor T as Tenant
    participant API as PlanHandler
    participant Svc as PlanService
    participant DB as Postgres
    participant W as Temporal

    T->>API: POST /plans/{id}/versions {audience, prices}
    API->>Svc: CreateVersion
    Svc->>DB: begin, exclusive lock plan_prices:{id}
    Svc->>DB: any target sub with plan_version < latest?
    alt previous publish still running
        Svc-->>T: 409
    else
        Svc->>DB: apply price create, update, delete
        Svc->>DB: insert version N (price_sequence, published_at), commit
        Svc->>W: start publish job (PriceSyncV2Workflow)
        Svc-->>T: version N, workflow id
    end
    W->>Svc: Publish(plan, N)
    loop page, target subscriptions with plan_version < N
        opt audience is everyone
            Svc->>DB: add N's added prices where missing
            Svc->>DB: end open line items of prices ended in N
        end
        Svc->>DB: stamp plan_version = N, synced_price_sequence
    end
    Svc->>DB: version N published
```

## 7. Scheduled publish

The tenant may want to publish a version at a later time, for example on billing period end. Publish takes
an option: now, which is the default and starts the publish job right away (section 3), or a scheduled
time.

- A scheduled publish uses subscription schedules, with a new schedule type, `scheduled_at`.
- Each target subscription gets a pending schedule at the chosen time, for example its billing period end.
  When it runs, the version is applied to that subscription as in 3.4 and the subscription is stamped.
- Line items are ended and created at the dates the plan's prices carry, not at the time the schedule runs.
- A contract created after the version and before the schedule runs uses the new prices in the plan.
- Today, period processing runs due plan change schedules at the period boundary
  (`ProcessPendingPlanChangesActivity`).

Open questions for this section are 9.2 and 9.3.

## 8. Line item predecessor and successor

A critical edit ends price p2 and creates p2.1. On a subscription that had p2, publish ends the p2 line
item (L1) and creates a p2.1 line item (L2). Those two must be linked: `L2.predecessor_line_item_id = L1`
and `L1.successor_line_item_id = L2`.

**Today the sync links neither side.** `createPlanLineItem` builds L2 with no predecessor, and the end query
only sets `end_date`. Every other path that replaces a line item links both sides in one transaction:
critical line item update and markup change (`versionLineItemFrom`), backdated replace, quantity change and
line item modification. Plan change V2 and the add-on price sync do not link either.

What reads the links:

- `GET /subscriptions/lineitems/:id/history` (`ListLineage`). Unlinked, L1 and L2 show as two chains.
- The version guard (`findPublishedSuccessor`), which blocks edits and deletes on a line item that has a
  successor. Unlinked, L1 is not protected.
- Cancelling a future version (`cancelScheduledLineItem`) reopens the predecessor. Unlinked, cancelling L2
  reopens nothing.
- Backdated replace (`retireLineItemVersionsFrom`) walks predecessors to cut the version active at the
  replace date. Unlinked, a backdated replace of L2 never cuts L1, and both bill the same meter over the
  overlap. This is the money risk.

**With versions the pair is known exactly.** The successor price carries the old price's root
(`createReq.ParentPriceID = existingPrice.GetRootPriceID()` in the critical edit), and 3.1 gives the
version's added and ended prices. For each price P added by N with a root, publish looks for the target
subscription's open plan line item whose price has the same root and was ended by N.

- **Found** (s2 and s3 at v4): create L2 with `predecessor_line_item_id = L1`, end L1 with
  `successor_line_item_id = L2`.
- **Not found** (s1 at v4, which never had p2, or a subscription with an override): L2 has no predecessor.

The links are set in the same transaction as the end and the create.

## 9. Open questions

### 9.1 Paused subscriptions

A paused subscription is not a target, so its line items are neither added nor ended, and resuming does no
catch-up today (`ResumeSubscription`). It can be several versions behind when it resumes.

**Proposed solution.** On resume, read the latest version from `plan_versions` and apply every pending
version to the subscription, from its `plan_version` to the latest, in the same transaction as the resume.
Then stamp the latest version and its `price_sequence`.

What applying several versions at once means:

- **End.** Works unchanged. The sequence range `(synced_price_sequence, latest.price_sequence]` covers
  every pending version.
- **Add.** Uses the prices added by every pending Everyone version, not only the latest. A price added
  by a pending New contracts version is skipped, as in 3.4.
- The publish guard in 3.2 does not count paused subscriptions, so a paused subscription never blocks a
  new version.

### 9.2 Plan changes while a scheduled publish is pending

If the plan changes before the scheduled date, for example a new version is published immediately or a
price ends, the pending scheduled publish can conflict with it or fail when it runs.

**Proposed solution.** While a scheduled publish is pending on a plan, a new version cannot be created.

Line items ended or created in the meantime are not a problem. When the scheduled publish runs, it reads
the plan and ends or starts line items at the dates the plan's prices carry.

### 9.3 Cancelling a scheduled publish

Cancelling the pending `scheduled_at` schedules leaves the version's prices live for new contracts while
existing contracts never get them. In effect the version becomes New
contracts. Is that the intended result of a cancel, or should cancelling also revert the price operations?

### 9.4 Cancelling a successor line item reopens its predecessor

Once publish links L1 (p2) and L2 (p2.1), cancelling L2 before it starts (`cancelScheduledLineItem`)
reopens L1 and clears its successor. But p2 has ended on the plan and every other subscription has moved
off it. The reopened L1 bills on a price that no longer exists on the plan, which is wrong. No later
publish fixes it either, because the subscription is already stamped past the version that ended p2.

**Proposed solution.** Before reopening the predecessor, check whether its price is still active on the
plan.

- **Still active**: reopen it, as today.
- **Ended**: do not reopen it. L1 stays ended at its price's end date.

When L1 is not reopened, the subscription has no line item for that charge from L2's start onward. That is
the result of cancelling L2, but it should be confirmed as the intended behaviour.

## 10. Not in v1

Drafts of versions, previewing an older version's full price list, moving a single contract to the latest
version, and fixed charges, entitlements and add-ons. These match the PRD.

## 11. Test cases

### Version creation

| Case | Expected |
| -- | -- |
| Create a version when no target is behind | Version N inserted with the plan's new sequence, publish job started |
| Create a version while the previous publish is running | 409, no price operation applied |
| Price created in version N | Its `created_at` is after version N-1's `published_at` |

### Everyone

| Case | Expected |
| -- | -- |
| v3 adds p3 | s1, s2 and s3 get p3. All targets stamped v3 |
| v4 ends p2 and adds p2.1 | s2 and s3 have p2 ended and p2.1 added. s1 gets p2.1 only |
| v5 ends p3 only | Only line items on p3 are ended. All targets stamped v5 |
| A price created with an end date | Added to targets |
| Inherited child | No line item added, stamped |
| Subscription with an override on the changed price | Override unchanged, stamped |

### New contracts

| Case | Expected |
| -- | -- |
| v2 adds p2 | No existing line item changes. All targets, drafts and inherited children included, stamped v2 |
| v6 ends p1 | Existing subscriptions keep p1. A subscription created after v6 has no p1 |
| s1 skipped v2, then Everyone v4 ends p2 | p2 is not added to s1 |

### Subscription creation

| Case | Expected |
| -- | -- |
| Subscription created while a version is being created | Lands wholly before (on N-1 with N-1's prices) or wholly after (on N with N's prices) |
| New subscription | `plan_version` = latest version, `synced_price_sequence` = its `price_sequence` |

### Scheduled publish

| Case | Expected |
| -- | -- |
| Schedule runs at period end | Line items ended and created at the dates the plan's prices carry, subscription stamped |
| Contract created after the version, before the schedule runs | Uses the new prices in the plan |

### Predecessor and successor

| Case | Expected |
| -- | -- |
| s2 at v4 | The p2.1 line item has the p2 line item as predecessor, and the p2 line item has the p2.1 line item as successor |
| s1 at v4 | The p2.1 line item has no predecessor |

## 12. Revisions after review (2026-12-28)

Sections 1 to 11 are the design as first proposed. Review changed how a version is created and
published. Where this section and an earlier one disagree, this section wins.

### 12.1 What changed

| Area | Sections 1 to 11 | Now |
| -- | -- | -- |
| Where prices change | Inside `POST /plans/{id}/versions`, `{ audience, prices }` (3.2) | The existing price endpoints, unchanged. Saving a price does not publish it |
| Unpublished state | None (3, 5) | A plan has unpublished changes while its price sequence is above the latest version's `price_sequence` |
| `plans.version` | Not in the design | New column, default 0. Every plan usage price write sets it to the latest version + 1 under the plan lock, so it stays there until the next publish. Fixed price writes leave it |
| Subscription creation (3.3) | `plan_version` = latest version | `plan_version` = `plans.version`, read under the shared plan lock |
| Publish API | `POST /plans/{id}/versions` creates and publishes | `POST /plans/{id}/versions/publish` with `{ audience }` inserts version N (latest + 1) with the plan's current sequence, then starts the publish run. `POST /plans/{id}/versions` is removed. With nothing unpublished it starts the latest version's run again, as the deprecated sync endpoint does, so a failed or rejected run can be retried. 400 only when the plan has no version yet |
| Publish while the previous one is unfinished | 409 (3.2 step 1) | Unpublished changes publish version N + 1 even if N has not reached every target, because the run catches each subscription up from its own synced sequence. 409 only while a run for the plan is open |
| Targets (3.4) | `plan_version < N`, both audiences | Both audiences: `plan_version < N`, or `plan_version = N` with `synced_price_sequence < N.price_sequence`. Statuses and subscription types as in the sync: active, trialing, draft and incomplete, inherited excluded |
| Everyone publish | N's range (3.1) | From each subscription's own `synced_price_sequence` up to `N.price_sequence`, as the sync does. Adds a missing price only if it is active at the publish: no end date, or an end date after now that is not before the subscription's start. Ends the open line items of prices ended in that range. A price that has already ended is never added to a subscription that did not have it |
| New contracts publish | Skipped, stamped only | Stamped only. No line item is added or ended, including on a subscription created on N while its changes were unpublished |
| Paused subscriptions (9.1) | Open question | As in the sync. A paused subscription is not a target and is not stamped. Once it resumes it is behind the latest version and the next run picks it up from its synced sequence |
| Overrides and markup copies | The sync's checks | The same `NOT EXISTS` checks as the sync, copied unchanged. An override blocks its plan price and that price's replacement, never an unrelated new price. An overridden line item is never ended by the plan. Line items on marked-up copies of an ended plan price are ended with it |
| Queries | `PriceSyncV2Workflow` queries | New queries in `internal/repository/ent/plan_version_publish.go`, copies of the V2 sync queries with the target filter, the `price_sequence` upper bound, the active price rule on add, and the `plan_version` stamp. The V2 sync queries are unchanged |
| Plan swap | Not covered | A new `ReanchorSubPlanVersion` sets `plan_version` to the target plan's `plans.version` and `synced_price_sequence` to its current sequence. The existing `ReanchorSubSyncedSequence` is unchanged |
| Price `created_at` | After the lock because version creation applied the prices (3.1) | Every plan price write sets `created_at` after it takes the plan lock. `GET /plans/{id}/versions` counts a price as added by the first version published after its `created_at` |
| Publish status | Latest version and contracts below it (3.6) | `version_status`: `plans.version`, the latest version, whether there are unpublished changes, and the contracts the latest version still targets. The count is 0 once a run completes. It is above 0 while a run is in progress, after a failed run (logged and retried by Temporal), or for a subscription that resumed from a pause |
| Sync endpoints | `PriceSyncV2Workflow` becomes the publish job | `POST /plans/{id}/sync/subscriptions` and `/v2` are deprecated. They publish to Everyone and keep their response. With nothing unpublished they still start a run of the latest version |
| Workflow | `PriceSyncV2Workflow` becomes the publish job | New `PlanVersionPublishWorkflow` with the `PublishPlanVersion` activity, which runs `ApplyPlanVersion`. `PriceSyncV2Workflow` and `SyncPlanPricesV2` stay unchanged and registered for runs started before the deploy. Both use the workflow ID `wf_price_sync_plan_<plan>` |
| Rollout (3.8) | Backfill before use | Schema migration first. A separate backfill once no old pods remain: v1 for every plan without a version, Everyone, at the plan's current sequence, `plans.version = 1`, subscriptions with `synced_price_sequence` at or above v1's `price_sequence` moved to 1 and the rest left on 0 for the first publish to catch up. Correctness does not depend on it |

### 12.2 What did not change

- The `plan_versions` table and its columns (3.1, 6.1), and `subscriptions.plan_version`.
- The add checks: subscription type, cadence, currency, overrides, markup copies and the commitment lock.
  Inherited children own no line items. Drafts are handled like active subscriptions (3.4).
- Stamping runs last and is the cursor. Every step is idempotent.
- Skipped changes do not come back (3.5). A price published to New contracts does not reach a subscription
  that existed before it. Ending it later does not add it either, because an ended price is never added.
- `GET /plans/{id}/versions` (3.7).
- Scheduled publish, and predecessor and successor, stay out of this change (7, 8).

### 12.3 Flow

1. A plan price write (create, bulk create, critical update, delete) takes the plan lock and sets the new
   price's `created_at`. A usage price write also sets `plans.version` to the latest version + 1. A fixed
   price write leaves it, because only usage prices are published, as in the price sync.
2. A new subscription takes `plans.version` and the plan's current prices.
3. Publish takes the plan lock. If the plan's sequence is above the latest version's, it inserts version
   N with the audience and the plan's sequence, and sets `plans.version = N`. Otherwise it returns the
   latest version, so its run starts again. It returns 400 only when the plan has no version yet.
4. After commit the handler starts `PlanVersionPublishWorkflow`. A run already open for the plan rejects it
   with 409.
5. The run pages the latest version's targets. For an Everyone version it adds the missing prices that are
   active and have a sequence above the subscription's synced sequence, and ends the open line items of
   prices ended in the same range. That includes a line still on an older price of the same charge, kept
   through a New contracts version. For a New contracts version it does neither. Either way it then stamps
   `plan_version = N` and `synced_price_sequence = N.price_sequence`.

```mermaid
sequenceDiagram
    actor T as Tenant
    participant API as PlanHandler
    participant Svc as PlanService
    participant DB as Postgres
    participant W as Temporal

    T->>API: POST /plans/{id}/versions/publish {audience}
    API->>Svc: PublishPlanVersion
    Svc->>DB: begin, exclusive plan lock
    alt unpublished changes
        Svc->>DB: insert version N, plans.version = N, commit
        Svc-->>API: version N
    else nothing unpublished, a version exists
        Svc-->>API: latest version, run starts again
    else no version yet
        Svc-->>T: 400
    end
    API->>W: start PlanVersionPublishWorkflow (409 if a run is open)
    W->>Svc: ApplyPlanVersion(plan)
    loop page of the latest version's targets
        opt audience is everyone
            Svc->>DB: add active prices above the sub's synced sequence where missing
            Svc->>DB: end open line items of prices ended in the same range
        end
        Svc->>DB: stamp plan_version = N, synced_price_sequence
    end
```

### 12.4 Use cases, revised

Section 4 with the New contracts rows changed:

```
plan v1 (everyone)              add p1
  s1|v1  p1
---------------------------------------------------------------
plan v2 (new contracts)         add p2
  s1|v2  p1                     stamped, line items untouched
  s2|v2  p1, p2                 created after v2
---------------------------------------------------------------
plan v3 (everyone)              add p3
  s1|v3  p1, p3                 v3's change only, p2 never comes
  s2|v3  p1, p2, p3
  s3|v3  p1, p2, p3             created after v3
---------------------------------------------------------------
plan v4 (everyone)              end p2, add p2.1
  s1|v4  p1, p2.1, p3           never had p2, so nothing to end and p2 is not added
  s2|v4  p1, p2 (ended), p2.1, p3
  s3|v4  p1, p2 (ended), p2.1, p3
  s4|v4  p1, p2.1, p3           created after v4
---------------------------------------------------------------
v5 as in section 4
---------------------------------------------------------------
plan v6 (new contracts)         end p1
  s1..s5|v6                     stamped, keep p1
  s6|v6  p2.1                   created after v6
```

A contract created while changes are unpublished:

| Step | What happens | s7 |
| -- | -- | -- |
| 1 | v6 is published. `plans.version` is 6 | |
| 2 | p4 is added. `plans.version` becomes 7, unpublished | |
| 3 | s7 is created | v7, has p4 |
| 4 | p4 is ended and p5 is added. Still v7 | v7, has p4 |
| 5 | v7 is published to New contracts | v7, stamped, keeps p4, no p5 |

In step 5 s1 to s6 are stamped to v7 and their line items are not touched. The same holds when the first
unpublished change is an end: a contract created after it is stamped and gets no later addition.

A subscription paused across publishes:

| Step | What happens | sp |
| -- | -- | -- |
| 1 | v1 (Everyone) adds p1. sp is created, then paused | v1, p1 |
| 2 | v2 (Everyone) adds p2, v3 (Everyone) adds p3 | v1, not a target |
| 3 | sp resumes. `version_status` counts it behind v3 | v1 |
| 4 | v4 (Everyone) adds p4 and is published | v4, p1, p2, p3, p4 |

Accepted edges:

- A subscription that resumes and whose next publish is New contracts is stamped without line item
  changes, so it misses the Everyone changes published while it was paused.
- A price added and ended while a subscription was paused, or before a failed run reached it, is not added
  to that subscription, because it is no longer active at the publish.
- A price given a future end date by an Everyone version reaches every target that does not have it, with
  that end date. This includes a subscription that skipped the price through a New contracts version.

### 12.5 Test cases, revised

| Case | Expected |
| -- | -- |
| Plan usage price write | `plans.version` = latest + 1. A second write before the next publish leaves it there |
| Plan fixed price write | `plans.version` unchanged, nothing unpublished |
| Publish with unpublished changes | Version N inserted with the plan's sequence and the audience, `plans.version = N` |
| Publish with nothing unpublished | No version inserted. The latest version's run starts again, 400 only when the plan has no version yet |
| Publish with unpublished changes while the latest version still has targets | Version N + 1 inserted. Its run brings those subscriptions up from their own synced sequence |
| New contracts publish | Every target is stamped to N. No line item is added or ended, including on subscriptions created on N |
| Everyone after a New contracts version | Subscriptions get the Everyone version's changes only |
| Everyone changes a charge a New contracts version changed | The line kept on the older price ends where the new price starts, so one line bills the charge |
| Everyone ends a price a subscription never had | No line item is added for it and nothing is ended |
| Everyone adds a price created with a future end date | Every target gets it with that end date |
| Paused, then resumed | Not a target while paused. The next Everyone run catches it up from its synced sequence |
| Override of an ended price | The override stays and blocks the replacement price. A new unrelated price is still added |
| Inherited child | Not a target, stays on its version |
| Price ended while N's publish runs | Not ended by N |
| A plan's first version | Each subscription is caught up from its own synced sequence, up to v1's |
| Price created while a publish held the plan lock | `created_at` after that version's `published_at`, listed as added by the next version |
| Plan swap | The subscription is on the target plan's `plans.version`, synced to its current sequence |
| Deprecated sync endpoint | Publishes to Everyone, same response. With nothing unpublished it runs the latest version again |
| Run of `PriceSyncV2Workflow` started before the deploy | Runs `SyncPlanPricesV2` unchanged |
