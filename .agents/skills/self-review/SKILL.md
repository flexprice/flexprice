---
name: self-review
description: Use before opening a pull request and again before every push to one, or when asked to review your own diff. Mandatory for every PR. Walks the six angles the reviewers walk (security, infra, product, billing, practices, correctness) against the branch using the rules in AGENTS.md, so the bots and the maintainer only see what a person needs to judge.
---

# Self-review before the PR

Every PR gets this before it is opened and before every later push. The rules live in the root `AGENTS.md` and the `AGENTS.md` of each directory you touched; this skill is the order to read them in and the questions only the author can answer. The harness reviewer (`flexprice/harness`) reads the same files at the head commit, so what it finds is what you could have found.

## Read before you judge

1. Diff the working tree from where the branch left its base: `git diff $(git merge-base <remote>/<base> HEAD) --stat`, then the full diff, so uncommitted work is included and changes that landed on the base since are not, plus `git ls-files --others --exclude-standard` for files not yet added, each of which you read in full since no hunk shows them; before a push, commit first, so the diff is what the push will send. The base is `develop` for a feature PR and `main` for a release PR, and the remote is the one that tracks `flexprice/flexprice` (`flexprice/develop` on a fork, `origin/develop` on a clone). List the changed paths and what the PR claims to do.
2. For each hunk, read the whole function and every caller of a changed signature, response shape, table or column. A finding you cannot tie to a line and a concrete trigger is not a finding; fix it or drop it.
3. Read the directory `AGENTS.md` for every changed path, and the root `AGENTS.md` sections named below.

## Walk the angles

Each line names the `AGENTS.md` section that holds the rule and the question to ask of the diff.

- **Security** · Hard invariants › Multi-tenancy; What review will check › Security. Does every new or changed query, raw SQL and ClickHouse included, filter both tenant ids from ctx? Is an id from the request loaded inside the caller's tenant before use? Do new routes carry auth and the right `@x-scope`? Could a secret or personal field reach a log, a hint, a response or the activity snapshot? Is a webhook signature compared in constant time and never skipped on error? Is a user-supplied URL fetched only through an allow-list?
- **Infra** · What review will check › Infra; `ent/schema/AGENTS.md`. Is the migration additive and guarded, with `CONCURRENTLY` and a real down? Can the running version and this one serve traffic side by side? Does a new config key have a default and a new dependency its FX provider for the right deployment modes? Are consumers and activities idempotent?
- **Product** · What we never compromise on › 3; What review will check › Product. Is every API change additive and optional, with `make swagger` run and the spec in the diff? Do rows created before the change still read, render and bill the same? Does the PR do what its title says, and is partial delivery stated?
- **Billing** · What we never compromise on › 1; Hard invariants › Time precision, Event processing; What review will check › Billing. Is money `decimal.Decimal` end to end, rounded once at the documented step, never mixed across currencies? Are periods half-open? Does every path that finalizes or pays an invoice go through the gate you added? Do duplicates and retries count or charge once? Does changed money logic have table rows for zero, negative, nil, boundary and empty-aggregate inputs?
- **Practices** · Code shape; Tests; What review will check › Practices. Did you reuse the helper, builder, service method or in-memory store that already exists? Is anything here a wrapper with one caller, a flag that makes one function two, a query in a loop, or a near-copy? Is the test a row in the existing suite? `make check-changed` covers the mechanical half (codelint, funlen, revive, forbidigo); the judgment half is yours.
- **Correctness** · What review will check › Correctness. For every write path you added or changed: does everything that must succeed together run in one transaction, with side effects after commit? Are guards read on the locked row, in the same lock order every other path uses? Can a retry, a redelivery or a double click apply twice? Would a second pod or a restart run in-memory work twice or lose it?

## Say which surfaces applied

Walk Hit every surface in the root `AGENTS.md` and name the entries that applied: both entry points, preview and real, the way back out, billing entities on and off, activity log, webhooks, backfill, the in-memory store, docs.

## Output

Fix what you found. For anything you decide not to fix, write the one-line reason for the PR body's Follow-ups, with a ticket when it is real work. Run the checks under Verifying in the root `AGENTS.md`. The PR body's Verification section states that this skill ran and what it found; a PR without that line is not ready. Open or update the PR only when the developer asked for one; otherwise report what you found and fixed.
