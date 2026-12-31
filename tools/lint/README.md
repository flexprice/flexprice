# tools/lint

Flexprice's own `go/analysis` checks. Prose in `AGENTS.md` says what a rule is for;
the analyzer here is what makes it stick.

| Binary | Analyzers | Scope | Make target |
|---|---|---|---|
| `tools/bin/loglint` | `loglint` | whole repo, must stay clean | `make lint-ci` |
| `tools/bin/flexlint` | `loglint`, `codelint`, wsl `after-block` | loglint on all of `internal/`, codelint and block spacing on lines changed since `LINT_BASE` | `make lint-changed` |
| `tools/bin/changedlines` | filter | keeps blocking `LL` findings under `internal/`, `CL`, spacing and `cmd/` findings on changed lines, and every compiler error | used by `lint-changed` |
| golangci-lint (`.golangci.yml`, not in this module) | forbidigo, funlen, gocognit, nestif, revive, nolintlint, wsl_v5, gofmt, goimports, golines | lines changed since `LINT_BASE` | `make lint-go` |

`codelint` runs on changed lines only because the code it judges predates the rules.
`LINT_BASE` defaults to `origin/develop`. For a stack, use the immediate parent branch.
CI uses the PR base SHA for both linters on every PR targeting a branch other than `main`.

The advisory codes in `checker.reportRange` emit `warning: CL...`. The filter prints
them on changed lines without counting them as failures. LL008 stays silent.
The Ent pilots suggest edits to handwritten code and never edit generated files.

Silence a finding that is right to keep with a reasoned directive on the line above or
at the end of the line: `//lint:ignore CL007 the Stripe payload calls this field priceMap`.
A directive with no reason is itself a finding (`CL000`).

Where a finding lands decides whether the filter keeps it. A finding about one line (a
divider, an unlinked TODO) is reported on that line. A finding about a whole comment group
(too long, commented-out code, repeats the name) is anchored on its first line and ends with
`(lines N-M)`; `changedlines` keeps it when any line in that span changed, so editing one line
of an over-long comment asks you to cut the comment. The test-length rule is anchored on the
test name on purpose: it judges tests that are new or re-signed, and leaves a legacy test that
grew by one assertion to review.

## Spacing and wrapping

Both checks cover handwritten Go in the root module's `internal/` and `cmd/` packages.
`make lint-go` uses `wsl_v5` to keep an error check next to the call. It flags the
blank line itself, so editing only the `if err != nil` guard can leave an old gap unreported.

`make lint-changed` runs wsl's `after-block` check. It reports a missing blank line
on the closing brace when you change either adjacent line or delete the space between them.

Use judgment between straight-line steps. For example, keep related filter assignments
together and leave space between preparing a query and reading its results.
For a multiline call, keep `if err != nil` visible on a line of its own.

```go
query, err := r.keysetQuery(ctx, filter, afterID, limit)
if err != nil {
	return nil, err
}

externalIDs, err := query.
	Select(customer.FieldExternalID).
	Strings(ctx)
if err != nil {
	SetSpanError(span, err)
	return nil, ierr.WithError(err).
		WithHint("Failed to list customers").
		Mark(ierr.ErrDatabase)
}

return externalIDs, nil
```

`golines` targets 120 columns. It wraps long signatures, calls and composite literals
and breaks chains after the dot. Short expressions can stay together. It leaves
comments and struct tags alone. Split grouped declarations by hand when needed.

The lint run shows at most one `golines` finding per file. The changed-line filter
can miss a wrap if the formatter groups it with an earlier, unchanged line.
Preview the full diff with the version pinned in the Makefile and apply only the
relevant changes.
`run --fix` can reformat the entire file even with `--new-from-merge-base`.

```sh
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 fmt --diff internal/repository/ent/customer.go
```

## codelint rules

| Rule | Fires on | Why |
|---|---|---|
| CL001 | A comment over 4 prose lines, a section divider, commented-out code, a comment that only repeats the name below it, a TODO/FIXME with no `FLE-`/issue/URL link, or a ticket reference in an ordinary comment. Tool directives (`//go:`, `//nolint`) and Swagger `@` annotations are not prose. | A comment states a constraint or a quirk the code cannot show. Background, history and tickets go in the PR or the design doc. |
| CL002 | `internal/api/**` importing `internal/repository` or `ent`; `internal/domain/**` importing service, repository or api; a gateway SDK (`stripe-go`, `razorpay-go`, `chargebee-go`) imported outside `internal/integration`. `_test.go` files are not checked, and `internal/testutil` may import gateway SDKs for fakes. | Handlers delegate, domain depends on nothing above it, provider types stay behind the provider interface. |
| CL003 | In `_test.go`: `time.Sleep`; `Skip()` with no reason; an unconditional skip without `// quarantine: FLE-1234 <why>` on the line above; a `Test*` body over 100 lines that is not table-driven (no range over an anonymous-struct table, and no loop that runs each case as a subtest through `testing.T`, `testing.B` or a testify suite's `Run`) | Tests are short, deterministic, and either run or are tracked. |
| CL004 | In non-test code, `Update()…Save`/`Exec` or `Delete()…Exec` on an ent entity the activity log registers | The activity hook only sees rows; use `SaveReturning` / `ExecReturning`. `TestTrackedEntities` keeps the list equal to `internal/activity/entities.go`; `internal/activity/returning_test.go` exercises the raw writes on purpose, which is why tests are exempt. |
| CL005 | In non-test code, `.Truncate(time.Microsecond)` on a `time.Time` anywhere but the four boundaries in AGENTS.md "Time precision" (`internal/clock`, the Gin bindings, the Temporal interceptor, the ent hook); a `time.Duration` is fine | One precision contract, held at the boundaries, never per entity. Tests truncate expected values to compare with stored rows and are exempt. |
| CL006 | A non-test file in a package named `utils`, `util`, `helpers`, `helper`, `common`, `misc` or `shared` | A package is named for what it provides. Put the function with the feature that uses it. |
| CL007 | A variable, field or parameter named after its type: `priceMap`, `metersSlice`, `amountStr` | Name the contents: `pricesByID`, `meters`, `amount`. |
| CL008 | Outside `internal/types`: a free function whose only parameter is an `internal/types` enum and whose result is `bool`; a package-level `[]types.X{…}` or `map[types.X]bool{…}`; an inline `[]types.X{…}` passed to `lo.Contains`/`slices.Contains` | Knowledge about an enum value (`IsEditable()`, the set of editable statuses) lives on the type, once, so every layer shares it instead of each package redeclaring it. A `[]types.X` passed as a query filter is not a set and is not flagged. |
| CL009 | A `lo` call whose function literal has more than one statement or any `if`/`for`/`switch`/`select`, or that takes another `lo` call as an argument or inside its literal. `lo.ToPtr`, `FromPtr`, `FromPtrOr`, `EmptyableToPtr`, `CoalesceOrEmpty`, `ValueOr`, `Must` and `Contains` are value adapters and never count; `Uniq`, `Compact`, `Keys`, `Values`, `Flatten` and `Keyify` take no literal and only reshape, so `lo.Uniq(lo.Map(items, idOf))` is one step. | A single-statement `lo.Map` reads as one step. For more complex work, a loop with a named intermediate makes each decision visible. |
| CL010 | `context.Background()` or `context.TODO()` inside a function, or a literal inside one, that has a named `context.Context` parameter, anywhere in the repository; a `context.Context` struct field in the business layers (`internal/ee/service`, `internal/api`, `internal/repository`, `internal/domain`, `internal/temporal`, `internal/webhook`, `internal/integration`). Tests exempt. | The ctx carries the tenant, the environment and cancellation; a fresh one drops all three, and a stored one outlives the request it belongs to. Work that must outlive a cancelled request takes `context.WithoutCancel(ctx)`. A constructor with no ctx to pass is not flagged, and neither is the nil guard `if ctx == nil { ctx = context.Background() }` as the only statement of that `if`, on the parameter itself; an unguarded `ctx = context.Background()`, a guard that defaults to `context.TODO()`, or a guard on a shadowing local is flagged. |
| CL011 | In the business layers, a `return` in an exported function or method (or a literal inside one) whose result is a direct `fmt.Errorf(...)` or `errors.New(...)`; in `internal/api/**`, a zero-argument `.Error()` on a value of type `error`. Tests exempt. | Callers map `ierr` sentinels, not strings: `ierr.WithError(err).WithHint(...).Mark(ierr.Err…)` keeps the cause and gives the customer a hint. Error text in a response, or a `switch` on it, is a contract nobody declared. An unexported helper may return a plain error for its exported caller to wrap; a package-level sentinel `var ErrX = errors.New(...)` is a declaration, not a return; a plain error already wrapped by `ierr.WithError` is not flagged. |
| CL012 (advisory) | An exported field tagged `expand` or `include` in an exported `*Request` or `*Filter` in `internal/api/dto` or `internal/types` uses a local string enum with package constants. | Check `types.ExpandableField` or the existing query filter before adding a second vocabulary. See [#3410](https://github.com/flexprice/flexprice/pull/3410#discussion_r4564977390) and [#3779](https://github.com/flexprice/flexprice/pull/3779#discussion_r4924265536). |
| CL013 (advisory) | A domain or repository `*FromEnt` function converts a plain string field on a generated Ent row directly to an `internal/types` string enum with constants. The shared `Status` conversion is exempt. | Declare the field with `GoType` and regenerate Ent. See [#3300](https://github.com/flexprice/flexprice/pull/3300#discussion_r4823925995). |
| CL014 (advisory) | An Ent string or enum field has a nonempty literal default matching a unique exported enum constant. An explicit `GoType` controls the match. Otherwise the enum name must start with the entity and end with the column name, ignoring underscores and case in the column. | Use the named constant to keep defaults aligned with the application. See [#3621](https://github.com/flexprice/flexprice/pull/3621#discussion_r4839963671). |
| CL015 (advisory) | Two keyed fields or entries share a line in a multiline struct or map literal. Single-line literals, positional values and indexed arrays or slices are exempt. | Once a literal wraps, one entry per line makes individual changes easy to spot even below 120 columns. See [#3974](https://github.com/flexprice/flexprice/pull/3974#discussion_r5076565300) and [#4075](https://github.com/flexprice/flexprice/pull/4075#discussion_r5089774708). |

## loglint rules

See `internal/logger/README.md`. In short: ctx-first logger API, `"error"` key on every
`Error`, `Warn` only in bootstrap, no `fmt.Print*`, `clock.Now()` not `time.Now()` in
business layers.

## Adding a rule

1. Use [the enforcement criteria](../../AGENTS.md#enforcement) to check the evidence. Prefer an
   existing linter when one covers the pattern.
2. For a custom check, add `checkX` under `codelint/` with a `CL0NN` code and a diagnostic
   that suggests the fix. Start pilots as advisories in `checker.reportRange`.
3. Add fixtures under `codelint/testdata/src/` with `// want` for each finding. Leave a
   realistic exception unmarked so an unexpected diagnostic fails `TestAnalyzer`.
4. Link the review threads in the table above and add their fixes to [replay.sh](replay.sh).

## Replaying reviews

Run `make lint-replay` with `jq` and the relevant Git history available locally.
It builds today's analyzer, checks temporary archives of each fix's parent and the fix
itself, then runs the fixtures. The replay is opt-in. CI runs the fixtures without
needing old commits.

Each `replay` row gives the PR, rule, fix commit, file and sorted line numbers on the
parent. If the fix moved the code, append its new file path. Verify the parent still
contains the reviewed mistake. The rule must flag exactly those lines before the
fix and none in the destination file afterward. Other files can
have unrelated findings. This tests the analyzer directly, before changed-line filtering.

CL012 and CL015 each have two replays. CL013 and CL014 each have one.
These examples helped design the checks. Use separate PRs to measure how often reviewers
still request the change and how often the check is wrong or misses a case.
