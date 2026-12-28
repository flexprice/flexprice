# internal/activity

The activity log. An ent hook on the writer client records every write to a registered entity and publishes it to ClickHouse after commit; `entities.go` is the registry. Read the root `AGENTS.md` first; this file is the procedure for putting an entity, a field or a state change into the log.

## Registering an entity

1. **Entity type.** Add `SystemEntityType<Name>` in `internal/types/entity.go` if missing.
2. **Converter.** Expose `FromEnt(*ent.<Name>) *<Name>` in `internal/domain/<name>/model.go`.
3. **Snapshot tags.** Every untagged field of the domain struct is stored. Tag `activity:"redact"` for secrets and gateway data (tokens, provider payloads, payment details), stored as `"[redacted]"`; `activity:"drop"` for bookkeeping (`version`, sequences) and personal data (names, emails, phones, addresses, free-form metadata).
4. **Registration** in `entities.go`: `EntityType`, `EntName` (the ent type name), `Snapshot: snapshotOf(<name>.FromEnt)`, `Label` (snapshot keys that name the entity, first non-empty wins), `Actions`.
5. **Declared actions** (optional). Add `<entity>.<past-tense verb>` constants in `actions.go`, list them in `Actions` highest priority first, and declare before the write: `ctx = activity.WithAction(ctx, id, activity.<Name>Voided)`. Undeclared writes log as `.created`, `.updated` or `.deleted`. `SkipUpdate` leaves out undeclared updates of rows in a state nobody follows, as contracts do while they are drafts.
6. **Customer.** An entry takes `customer_id` from the snapshot. If the entity has none, add `GetLinkedCustomerID(ctx, id)` to its repository (reading rows in any status) and register it in `NewLinkedCustomers` (`linked_customer.go`).
7. **Tests.** Add the entity to `entColumns` and `bareRow` in `registry_test.go`; the registry tests skip entities missing there.

## Writes the hook can see

The hook only sees rows: `Create…Save`, `UpdateOne…Save`, `CreateBulk…Save`, and for bulk `Update()…SaveReturning(ctx)` / `Delete()…ExecReturning(ctx)`. A count-only `Update()…Save/Exec` or `Delete()…Exec` on a registered entity is missing from the log and only bumps `activity.uncaptured`. Convert any you find on an entity you register.

## A new field or state on a registered entity

- A new domain field is stored in the snapshot unless tagged as above; decide the tag in the same PR.
- A new state change that users act on gets a declared action, or the log says `.updated` and nobody can tell what happened.

## Actors

`types.Actor` holds a type and an id, never a name or email; the read API resolves labels from Postgres. A new system actor whose id is not readable gets its label in `fixedActorLabel` (`internal/ee/service/activity.go`).
