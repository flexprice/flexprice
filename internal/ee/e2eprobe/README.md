# e2eprobe

A long-running synthetic monitor that exercises one Flexprice region the way a
customer does and pages Slack only when something has been wrong for a while.
It owns a set of **personas** (long-lived customers with declared traits), sends
them a **deterministic event schedule**, and runs **scenarios** that compare what
the API reports against what the schedule predicts: usage, wallet balances,
invoices, entitlements, alerts, webhooks and checkouts.

Design: [`docs/design/2026-11-19-e2eprobe-redesign.md`](../../../../docs/design/2026-11-19-e2eprobe-redesign.md).
Contributor guide: [`AGENTS.md`](AGENTS.md).

## Quick start

```bash
export E2EPROBE_API_HOST=https://api.cloud.flexprice.io/v1
export E2EPROBE_API_KEY=<key for the probe tenant>
export E2EPROBE_SLACK_WEBHOOK_URL=<optional>
make run-e2eprobe              # runs the embedded default suite

go run -C internal/ee/e2eprobe ./cmd/e2eprobe describe    # coverage matrix: personas × scenarios, event budget
go run -C internal/ee/e2eprobe ./cmd/e2eprobe validate    # exit 1 with every problem in the suite
go run -C internal/ee/e2eprobe ./cmd/e2eprobe describe --suite region.yaml

# developing or confirming one scenario: one run, result on stdout, exit 1 on failure
go run -C internal/ee/e2eprobe ./cmd/e2eprobe once --scenario usage --persona taxed
go run -C internal/ee/e2eprobe ./cmd/e2eprobe once --scenario preflight --json
go run -C internal/ee/e2eprobe ./cmd/e2eprobe run --only ingest,usage   # a subset of the suite, everything else left out
make test-e2eprobe                              # unit tests for the module
```

The probe listens on `E2EPROBE_LISTENER_PORT` (default 8765):

| Path | Purpose |
| --- | --- |
| `GET /` | built-in dashboard: health cards, open incidents, every binding's last result, 24h pass rate and recent-run sparkline |
| `POST /webhook` | inbox for the tenant's outbound webhooks |
| `GET /status` | live view as JSON: every binding's last result and next run, open incidents, inbox and ledger stats |
| `GET /history` | recent runs per binding as JSON (two days at a 10-minute cadence, a day for anything more frequent), the data behind the dashboard |
| `GET /healthz` | liveness |
| `GET /bundle` | support bundle: build version, rendered suite and its hash, live status, tracker state with the recent runs and the ids each failure touched, last 500 log lines |
| `GET /inbox/stats` | webhook counts by type |

## Where to look

- **What is configured and covered:** the suite file is the single source of
  what runs where, and `describe` is its readable form. Its Coverage section
  lists every scenario with the one-line statement of what it checks (declared
  with `checks(...)` at registration) and the personas, with their customer
  ids, it runs on. The old "commitment overage is covered via customer X" reads
  here as `commitment-preview … committed (e2eprobe-committed)`. Its Areas
  section groups the same scenarios by product area (usage, subscriptions,
  invoicing, tax, coupons, commitments, entitlements, wallets, alerts, webhooks,
  payments, proration, operations) and names each area the suite leaves
  uncovered with the reason, for example `payments  not covered: not in the
  suite and no persona has trait payment (auto-charge, checkout-link,
  payment-methods)`. That line is the gap list.
- **How it is doing:** the dashboard at `/` (port-forward the service), or
  `/status` and `/history` for the same data as JSON. Incidents reach Slack
  and the structured log. The incident tracker's state, including the
  recent-run history, is a JSON file (`E2EPROBE_STATE_FILE`) that survives container restarts, so no
  database is needed for a single-replica probe. Failed and skipped runs keep
  the ids they touched, including the server's `X-Request-ID`, so a failure can
  be matched with the server's own log line.

```bash
kubectl port-forward -n <namespace> svc/flexprice-e2eprobe 8765:8765
open http://localhost:8765/
```

## Restarts

Provisioning is read-then-write everywhere: customers are looked up by
external id, subscriptions by their cohort and persona tags, the plan, meters,
features, coupon and tax rate by lookup key or code, wallets by customer. A
restart recreates nothing that exists. What a restart does lose is in memory
on purpose: the ledger of sent ticks, so `usage` skips with "partial hour"
until a full hour of batches has been sent again, and the registry of clones,
which the janitor finds anyway by their external-id prefix or cohort tag.
A restart never resends a tick: with an empty ledger the next `ingest` run
sends only the current one. Within a process a batch whose request failed is
retried with the same tick-derived ids; the usage store keys rows by event id
and collapses a repeat when its parts merge, so a retry is counted once after
the merge, and a read in between can still see both copies.

## Configuration

Required and secret settings stay in env; everything about *what runs* lives in
the **suite file**.

| Env | Purpose | Default |
| --- | --- | --- |
| `E2EPROBE_API_HOST` | API base URL including `/v1` | required |
| `E2EPROBE_API_KEY` | key for the probe tenant | required unless bootstrapping |
| `E2EPROBE_EMAIL`, `E2EPROBE_PASSWORD`, `E2EPROBE_BOOTSTRAP_SECRET_NAME`, `E2EPROBE_BOOTSTRAP_SECRET_KEY`, `POD_NAMESPACE` | airgapped signup bootstrap (unchanged, see below) | empty |
| `E2EPROBE_SUITE_FILE` | suite file path | empty: embedded default |
| `E2EPROBE_STATE_FILE` | incident snapshot kept across restarts | `$TMPDIR/e2eprobe-state.json` |
| `E2EPROBE_WEBHOOK_TOKEN` | shared secret the inbox requires in `X-E2EProbe-Token` | empty: no check |
| `E2EPROBE_SLACK_WEBHOOK_URL`, `E2EPROBE_SLACK_BOT_TOKEN`, `E2EPROBE_SLACK_CHANNEL` | Slack delivery; bot token wins and needs a channel | empty: Slack off |
| `E2EPROBE_REGION` | label on every alert, `/status` and the bundle | empty: the API host |
| `E2EPROBE_TENANT_ID`, `E2EPROBE_ENVIRONMENT_ID` | tenant and environment on every alert until the API names them | empty: read off the first customer response, which wins over a configured value |
| `E2EPROBE_ENABLED`, `E2EPROBE_DRY_RUN`, `E2EPROBE_LOG_LEVEL`, `E2EPROBE_LISTENER_PORT` | process knobs | `true`, `false`, `info`, `8765` |

Removed: `E2EPROBE_CHECK_*`, `E2EPROBE_PAYMENTS_*`, `E2EPROBE_BILLING_MATRIX_*`,
`E2EPROBE_EVENT_INGEST_*`, `E2EPROBE_HEARTBEAT_INTERVAL`, `E2EPROBE_JANITOR_MAX_AGE`.
Each still set logs a warning naming the suite key that replaces it.

### The suite file

[`internal/ee/e2eprobe/cmd/e2eprobe/suite.example.yaml`](../../../../internal/ee/e2eprobe/cmd/e2eprobe/suite.example.yaml) is
a superset of the embedded default with every key explained: it adds a Stripe
payer persona and shows `external_id` adopting the previous probe's
customers. In short:

```yaml
defaults:   tick, concurrency, alert {after_failures, after_duration, renotify_every, skip_after, slow_call}, load.max_events_per_day, janitor.max_age, digest.every
tenant:     connections (providers preflight expects), settings (JSON subsets preflight expects), webhooks.silence_after
personas:   name, external_id (adopt an existing customer), traits, events (profile), wallet, commitment, payment
scenarios:  name, every, enabled, personas (explicit list), alert (override), families, per_run, assert_known_issues
```

A scenario runs on every persona carrying its required traits unless it names
personas. The loader rejects unknown scenarios, traits or profiles, a persona
missing a required trait, a trait-bound scenario with no persona, and a schedule
above `max_events_per_day`. In Kubernetes set `e2eprobe.suite` in the chart
values; it renders into a ConfigMap mounted at `/etc/e2eprobe/suite.yaml`.

## Personas and traits

Provisioning (`provision` scenario, at start and every 6h) makes the tenant
match the suite and records a **gap** for anything it cannot retrofit; scenarios
skip on a gap with that reason instead of failing.

| Trait | Guarantees |
| --- | --- |
| `subscription` | customer + active monthly anniversary subscription on `e2eprobe_plan` |
| `tax` | shared 10% rate attached by a subscription-scoped association; activation time recorded |
| `coupon` | shared 10% once coupon attached at subscription create (gap on an adopted subscription) |
| `commitment` | subscription created with the declared commitment and overage factor (gap on an adopted subscription) |
| `wallet` | one USD wallet topped to the declared balance when created |
| `alerts` | wallet thresholds as declared (gap when an adopted wallet differs) |
| `soft_limit` / `additive_grant` | plan-level entitlements exist |
| `bucketed` | subscription carries the bucketed prices (plan price sync repairs drift) |
| `multi_cadence` | quarterly subscription with monthly items |
| `payment` | gateway connection expected; optional fixed customer with hand-saved cards |
| `usage_rollup` | subscription on `e2eprobe_rollup_plan` instead: one $0.01 `sum_commit` usage price, nothing else, so the server can serve its wallet reads from the usage rollup once the tenant is in `usage_rollup.enabled_tenants`. The price is never edited: an edit after the subscription starts takes it off the rollup |

Default personas: `baseline-a`, `baseline-b`, `taxed` (tax + multi_cadence),
`couponed`, `committed`, `wallet-a`, `wallet-rollup` (wallet + usage_rollup),
`pulse` (the same traits, kept for the pulse scenarios), `alert-canary`,
`entitled`, `granted`, `bucketed`; each is a fresh customer named `e2eprobe-<name>`. The example suite
adds `payer-stripe` and shows `external_id` adopting the previous probe's
customers, which keeps their invoice history feeding the invariants.

## Event schedule and oracle

Every persona with an `events` profile sends one bulk batch per tick
(`POST /events/bulk`, default every 10 minutes). Event ids and timestamps derive
from the tick, so a retry or restart re-sending a tick is idempotent on the
server. The `standard` profile is 27 events across every unbucketed meter plus
the hour-bucketed ones; `bucketed` is 6 events on the 15MIN, HOUR and DAY meters.
Default budget: profile batches from seven standard personas and one bucketed
persona come to about 28k events a day; the flows that drive their own usage
(wallet-debit, the previews, enforcement, grants) add about 37k, so the default
suite sends about 66k a day against a 100k cap, versus about 430k for the
previous random driver. Every flow declares its ingest at registration
(`ingests(n)`), `describe` prints the split and `validate` refuses a suite over
its cap.

The ledger records which ticks were sent; the oracle computes the exact
aggregate each meter must show for any window. A window with a missing batch
(probe downtime) is reported as partial and skipped, never asserted.

## Scenarios

| Scenario | Kind | Binds to | Checks | Reads |
| --- | --- | --- | --- | --- |
| provision | maintenance | tenant | world provisioning | Postgres |
| preflight | preflight | tenant | expected connections, settings, fixtures; persona gaps as attributes | connections, settings |
| pulse | pulse (1m) | pulse | a subscription read and the real-time wallet balance each answer within 2s, and the balance is computed, not the cache fallback | subscription, wallet balance |
| pulse-write | pulse (5m) | pulse | a one-field customer update commits and is readable within 30s | customer |
| event-freshness | pulse (5m) | pulse | one event shows up as usage within 2m; `visible_after` records how long it took | `events/analytics`, one minute |
| ingest | probe (every tick) | events | one bulk batch per tick | ingest |
| usage | probe | events | exact totals for every meter over the last full hour | `events/analytics` |
| analytics-hourly | probe | events | every hourly window over the last three closed hours equals the oracle for each unbucketed meter | `events/analytics` with `window_size=HOUR` |
| wallet-debit | probe | wallet-a, wallet-rollup | top-up read-after-write; a 500-unit `sum_commit` ingest debits exactly $5.00 (on wallet-rollup, through the usage rollup read) | wallet balance |
| low-balance-alert | probe | alerts | drives the canary below critical, awaits `wallet.ongoing_balance.dropped`; a miss is attributed to the alert pipeline or to delivery via alert logs | wallet balance, inbox, `alerts/search` |
| invoice-freshness | probe | subscription | latest cycle invoice within 2 cycles | invoices |
| invoice-tax, -coupon, -commitment, -multi-cadence | probe | tax, coupon, commitment, multi_cadence | shared rate on the latest finalized invoice after activation; coupon on the oldest invoice; true-up math; monthly fan-out | invoices |
| entitlement-usage | probe | soft_limit + events | soft limit of 100 and usage ≥ what the ledger sent this period | usage summary |
| webhook-wiring | probe | tenant | no webhook of any kind for `silence_after` while clones were created | inbox |
| lifecycle, cancel, line-item-change | flow | baseline-a | clone + ingest + usage; cancel and delete the oldest clone; add a line item | subscriptions, usage |
| tax-preview, coupon-preview, commitment-preview | flow | taxed, couponed, committed | preview math on a clone | preview |
| entitlement-enforcement, grant-inheritance | flow | entitled, granted | 150 events past the soft limit; grant echoed and inherited by a clone | usage summary, entitlements |
| checkout-link, payment-methods, auto-charge | flow | payment (regions that declare a payer persona) | hosted links, saved methods, auto-charge legs per gateway | payments |
| billing-matrix-\<family\> | flow | tenant (off by default) | proration and cadence oracle | invoices, preview |
| janitor | maintenance | tenant | removes the probe's ephemerals (`e2eprobe-eph-` prefix or cohort tag) older than `janitor.max_age`; the previous generation's customers are listed as legacy, never deleted | customers |

Read discipline: nothing reads the raw `events` table (`/events/query`,
`/events/lookup`, `/events/usage` and `/events/usage/meter` are not even on the
client). The one ClickHouse read is `/events/analytics`, served from
`meter_usage`, bounded to one customer and one hour.

## Incidents

Every run reports pass, fail or skip. A binding (scenario × persona) opens an
incident when it has failed `after_failures` times in a row **and** for
`after_duration`. A failing binding re-runs early until it has
`after_failures`, spaced so that an hourly scenario meets both in 20 minutes
rather than two hours. Bindings on the tick keep the tick.

A run whose answers are right but slow fails too: one API call over `slow_call`
(5s by default) is what a customer would have waited for. Slow calls count as
infrastructure errors, with 5xx, timeouts and refused connections. Three or more
bindings seeing any of them within 15 minutes open one region-level incident
that says what each one hit; a binding failing on its own pages by its own
thresholds.

The pulse scenarios are there to notice an outage while it is young. They run
every one to five minutes outside the concurrency limit, so scenarios hung on a
struggling API cannot hold them up, and page after 90 seconds to 6 minutes of
failures. Everything else on an interval gets its own phase after its first run,
so the hourly scenarios spread over the hour instead of sharing one minute.

A result a scenario marks as a setup need (a connection, a tenant
setting the probe may not write, webhooks that never reach the probe) opens a
setup incident on first sight, and a binding that skips for `skip_after` a
coverage incident; neither pages. They are an operator's to-do, not an alert,
so the startup report and the daily digest list them, each setup need with its
fix, and nothing else repeats them. Provisioning first writes the settings the
suite declares itself (a bootstrapped key belongs to a super-admin user, which
the settings API accepts) and judges each by the write's own response; a read
of that key within three minutes is not held against it, since reads come from
a replica and each API pod caches a setting for two minutes. Only a refused
write, or one the API accepts but does not hold, becomes a need. A scenario whose last step waits on setup another
scenario reports skips without ever becoming a coverage incident; an incident
it had open keeps its verdict, shows the wait in the digest and stays quiet
until a pass resolves it or a judgement of the other class reclassifies it.

A 404 answered within three seconds of one of the probe's own writes is
retried until the read succeeds or the grace ends: the replica serving reads
may trail the writer, and a monitor that fails on that moment measures the
replica, not the product. The digest counts the reads it retried and the ones
still missing when the grace ended; a 404 past the grace fails the run.

Only a failure and the API-errors rollup send a message when they open, and
only they send a recovery. Every Slack message reads the same way: the
severity, the binding and where the probe runs; what is wrong, one bullet per
line; the numbers and ids behind it; and the tenant and environment last.

| Message | When |
| --- | --- |
| `:rotating_light: FAILING · usage · taxed · staging-mumbai` | the product answered wrong past the thresholds; needs engineering |
| `:fire: API ERRORS · staging-mumbai` | the region-level rollup: the API is erroring, slow or unreachable, with what each binding hit |
| `:white_check_mark: RECOVERED · usage · taxed · staging-mumbai · after 1h35m` | the next pass of a binding that paged |
| `:clipboard: STARTED · staging-mumbai · 2026-12-08 04:10 UTC` | once every binding has run after a start: totals, setup needs with their fix, and how many bindings skip per scenario (reasons are on the dashboard) |
| `:clipboard: DIGEST · staging-mumbai · 2026-12-09 04:10 UTC` | every `digest.every` after the startup report: the same, plus open incidents by severity |
| `:hourglass_flowing_sand: STILL OPEN · staging-mumbai · 3 incidents` | only with `renotify_every` set: one reminder per window listing every open failure |

The place is `E2EPROBE_REGION`, else the API host; the tenant and environment
are what the API answers for the probe's key, read off the first customer it
provisions, with `E2EPROBE_TENANT_ID` and `E2EPROBE_ENVIRONMENT_ID` standing
in until then. State is snapshotted to `E2EPROBE_STATE_FILE` so
a restart keeps open incidents; a rescheduled pod without the chart's
`state.persistence` starts clean and announces still-failing bindings again.

## Webhooks

Point the tenant's webhook delivery at `http://<probe-service>:8765/webhook`
(`webhook.tenants.<tenant_id>.endpoint` in the server config, or a Svix
endpoint). Optionally send `X-E2EProbe-Token` and set `E2EPROBE_WEBHOOK_TOKEN`.
The inbox keeps the last 10k deliveries for 48h; scenarios await the one they
caused. When nothing arrives for `tenant.webhooks.silence_after` after clones
were created, `webhook-wiring` opens one setup incident, which the startup
report and the digest list with the fix (no page), and `low-balance-alert`
skips its delivery check (the alert itself is still verified) until the first
webhook lands.

## Airgapped bootstrap

Unchanged from the previous probe: supply `E2EPROBE_EMAIL` and
`E2EPROBE_PASSWORD` instead of a key; every command that talks to the API
(`run`, `once`) signs up (or logs in on 409), mints a private key and uses it
for every call. In Kubernetes the key is patched into
`E2EPROBE_BOOTSTRAP_SECRET_NAME`; anywhere else it is kept in
`E2EPROBE_BOOTSTRAP_FILE` (default: `e2eprobe-bootstrap.json` beside the state
file) and printed once on stderr. A stored key always wins, so restarts and
repeated `once` runs never mint a second one. Requires the flexprice-native
auth provider.

## Deployment

The chart (`internal/ee/infrastructure/helm/flexprice`, `e2eprobe.*` values,
`templates/probe`) runs one replica, mounts the API key, Slack webhook and
inbox token from `e2eprobe.existingSecret`, exposes the listener as a
ClusterIP service with liveness and readiness probes on `/healthz`, keeps the
incident snapshot in the pod's `tmp` volume and renders `e2eprobe.suite` into
a ConfigMap whose checksum rolls the pod when the suite changes. The pod runs
`./e2eprobe` from the main app image (`image.*`), so the probe rolls with the
app; `image.tag` or `image.digest` must be a build that contains
`/app/e2eprobe`.

The chart sets no API host: pass it through `e2eprobe.env`, and create the
secret before enabling the component. To cover payments, give the region's
`e2eprobe.suite` a payer persona and `tenant.connections` as
`suite.example.yaml` shows; the payer adopts the card-holding customer by
`external_id`, so the saved test cards carry over.

```bash
kubectl create secret generic e2eprobe-secrets -n <namespace> \
  --from-literal=api-key=sk_... \
  --from-literal=slack-webhook-url=https://hooks.slack.com/... \
  --from-literal=webhook-token=<random string>
helm upgrade flexprice internal/ee/infrastructure/helm/flexprice -n <namespace> --reuse-values \
  --set e2eprobe.enabled=true \
  --set image.tag=<running app tag> \
  --set e2eprobe.env.E2EPROBE_API_HOST=https://<region api>/v1
```

The probe runs the release's app image (`image.tag`, or `image.digest`, which
wins), so that image must contain `/app/e2eprobe`. The chart refuses to render
when neither is set; pin the app build already running, which leaves the app
unchanged. If the release pins an older `image.digest`, upgrade the app first;
any new tag or digest rolls every app workload.

## Self-hosted tenants

The probe needs nothing but the API. Run the app image with `./e2eprobe` as the
entrypoint, `E2EPROBE_API_HOST`
and `E2EPROBE_API_KEY`; for the two webhook scenarios, point a webhook endpoint
on the tenant at `/webhook` with the `X-E2EProbe-Token` header. Slack
stays off unless configured; the dashboard at `/` is the view.

```bash
docker run --rm -p 8765:8765 --workdir /app --entrypoint ./e2eprobe \
  -e E2EPROBE_API_HOST=https://<their api>/v1 -e E2EPROBE_API_KEY=sk_... \
  -e E2EPROBE_STATE_FILE=/var/lib/e2eprobe/state.json -v e2eprobe-state:/var/lib/e2eprobe \
  ghcr.io/flexprice/flexprice:<tag>
```

When something fails, ask for the support bundle: `GET /bundle` on the running
probe, or `e2eprobe bundle --out bundle.json` next to it (it fetches
`http://127.0.0.1:8765/bundle`; in Kubernetes
`kubectl exec deploy/flexprice-e2eprobe -- ./e2eprobe bundle > bundle.json`).
It is one JSON file: the build version, the rendered suite and its hash, the
live status, the tracker state (open incidents and the recent runs per binding
with step, reason and the ids each failure touched, including the server's
`X-Request-ID`) and the last 500 log lines. It holds ids and reasons, never
credentials. In Kubernetes `e2eprobe.state.persistence.enabled=true` keeps the
history behind the bundle across pod reschedules.

## Module boundary

The probe is its own Go module (`internal/ee/e2eprobe/go.mod`). It depends on
the public SDK and not on the server, so the server's `make test`, coverage
and lint targets never run it, and its image builds from this directory alone.
`make test-e2eprobe` (or `go test -C internal/ee/e2eprobe -race ./...`) runs
its tests; CI runs them in their own job. Keep it that way: when a scenario
needs a server constant, copy the string and name its origin in a comment.

## Replacing the previous probe

This module replaced the check-based probe in place: same image name, chart
component (`e2eprobe.*`), Secret and bootstrap contract, so a region switches
by rolling the image tag. On a tenant the previous probe used:

- Fixtures are looked up before they are created (plan and features by lookup
  key, coupon and tax rate by code, meters by event name); whatever matches is
  adopted and the rest is created.
- Every persona is a customer of its own (`e2eprobe-<name>`). The previous
  probe's customers are listed under `legacy` in the sweep report and digest
  and never deleted; set `external_id` on a persona to adopt one (the payer
  persona in `suite.example.yaml` adopts the cards customer this way).
- `E2EPROBE_CHECK_*`, `E2EPROBE_PAYMENTS_*`, `E2EPROBE_BILLING_MATRIX_*` and the
  other per-check env vars are no longer read; startup logs each one still set
  with the suite key that replaces it.

## Live checks

From the repository root, start `make local-backend` and run `make local-verify` in another terminal. The launcher creates a fresh tenant, passes its credentials to the tests and revokes the temporary key afterward. Use `LOCAL_SUITE=auth`, `events`, `temporal` or `billing` to select one suite.

For a dedicated test tenant with an existing key, the following commands run the probe directly. The Temporal check requires a running price sync worker.

```bash
# provisions the default suite against a live API and prints persona readiness
E2EPROBE_API_HOST=http://localhost:8080/v1 E2EPROBE_API_KEY=sk_... \
  go test -C internal/ee/e2eprobe -tags e2eprobe_integration ./cmd/e2eprobe/

# runs the wallet and Temporal checks against the configured tenant
E2EPROBE_API_HOST=http://localhost:8080/v1 E2EPROBE_API_KEY=sk_... \
  go test -C internal/ee/e2eprobe -tags e2eprobe_integration ./integration -run 'TestE2EProbe_Local(Smoke|Temporal)$' -count=1 -v

# runs every billing-matrix scenario once
E2EPROBE_API_HOST=http://localhost:8080/v1 E2EPROBE_API_KEY=sk_... \
  go test -C internal/ee/e2eprobe -tags e2eprobe_integration ./billingmatrix -run TestLiveMatrix -v -timeout 2h
```
