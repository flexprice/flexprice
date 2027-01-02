# Developing Flexprice locally

Commands and environment notes for running the backend. The rules for writing code are in [AGENTS.md](../../AGENTS.md); this page is only about operating the stack.

## Toolchain

Go version from `go.mod`. `make test` installs `typst` into `~/.local/bin` through `scripts/install-typst.sh` (needs network). Add `$HOME/.local/bin` to `PATH`.

## Three ways to run

1. **`make local-backend`** (start here). One command starts the containers, applies the versioned migrations to its own database, `flexprice_local`, creates the topics and runs the API, consumers and Temporal workers in the foreground. In a second terminal, `make local-verify` signs up a new test tenant and checks auth, usage events, wallet, Temporal and billing. Run it before a PR that changes one of those. The [README](../../README.md#run-and-verify-the-local-backend) lists its suites and says how to stop it.
2. **Local Docker, step by step.** The committed `.env.local` points every dependency at local containers. No secrets needed. Use this when you want the seeded tenant and its API key, or the API and the consumer in separate processes. The steps are [below](#bring-up-the-local-stack).
3. **Against shared staging infra** ([REMOTE_DEV_INSTANCE_SETUP.md](../REMOTE_DEV_INSTANCE_SETUP.md)). A `./.env` (chmod 600, never committed) holds staging credentials and `make run-server` uses it.

The targets differ in which env file they load, and that decides which database you touch:

| Target | Loads | Use for |
|---|---|---|
| `make run-server`, `make migrate-ent` | `.env` only | staging or whatever `.env` points at |
| `make run-local*`, `make migrate-local` | `.env`, then `.env.local` on top | local Docker |

**Always `make migrate-local` for local Ent migrations.** `make migrate-ent` reads `.env`, which can point at production.

## Bring up the local stack

```bash
docker compose up -d postgres kafka clickhouse temporal temporal-ui
make migrate-postgres        # extensions
make migrate-clickhouse      # migrations/clickhouse/*
make migrate-local           # Ent schema, from .env.local
make seed-db                 # default tenant and environment
make init-kafka              # topics
make run-local               # API + consumer + workers in one process
curl http://localhost:8080/health   # {"status":"ok"}
```

To run the API and the consumer separately, as production does, replace `make run-local` with `make run-local-api` in one terminal and `make run-local-consumer` in another.

Auth for `/v1/*` locally: `-H "x-api-key: sk_local_flexprice_test_key" -H "x-environment-id: 00000000-0000-0000-0000-000000000000"`.

`make up` / `make down` start and stop everything through Compose, and `make restart-flexprice` restarts only the Flexprice services. `make dev-setup`, `make setup-local` and `make clean-start` build the whole stack in containers and migrate only the local database. `make clean-start` deletes the Compose volumes first, so it starts from an empty Postgres volume; see the caveat below.

### Caveats

- Temporal is off by default locally (`FLEXPRICE_TEMPORAL_ENABLED="false"` in `.env.local`). Turn it on, and start the container, only when testing workflows.
- `make init-kafka` misses some topics, and Compose turns automatic topic creation off. Without `flexprice_system_events` the server logs a reconnect loop, and billing events post no journal entries and sync no contracts. Without `raw_events`, raw events are never consumed. The rest are dead-letter topics. Create them once; `make local-backend` already does:

  ```bash
  for topic in flexprice_system_events raw_events event_processing_dlq event_processing_lazy_dlq \
               meter_usage_tracking_service_dlq meter_usage_tracking_service_lazy_dlq; do
    docker compose exec -T kafka kafka-topics --bootstrap-server kafka:9092 \
      --create --if-not-exists --topic "$topic" --partitions 1 --replication-factor 1
  done
  ```

- Tests need no infrastructure: `internal/testutil` provides in-memory stores.
- Fresh Postgres volume trap: Compose mounts `migrations/postgres/` as the container init directory, and `V5__settings_unique_published_only.up.sql` indexes `settings` before Ent has created it, so initialisation fails on an empty volume. Until that file is moved out of the init mount, reuse an existing volume or start the container with that file temporarily removed, then run the sequence above. A volume that predates V5 still has the old `settings_tenant_id_environment_id_status_key` index, which Ent never drops; apply that file by hand after `make migrate-local`.

### Common problems

| Problem | Cause and fix |
|---|---|
| `address already in use :8080` | Another server is running. `lsof -i:8080` shows which one; stop it |
| The consumer logs that a topic does not exist | Create the missing topics with the loop above |
| `Invalid API key` with the local key | The key comes from `.env.local`, so the server has to be started with a `make run-local*` target. `make run-server` does not load it |
| The key works but the request is refused over its environment | The `x-environment-id` header is missing, or the database was not seeded. Run `make seed-db`. With `make local-backend`, sign up instead: `flexprice_local` is never seeded |
| The ClickHouse table `raw_events` is empty | This server only reads that table. Raw events sent to the API go through Kafka and land in `events` |

### Postman

Import `docs/swagger/swagger-3-0.json`. Set the base URL to `http://localhost:8080/v1` and send the two headers above. They work on a seeded database.

### Try the ingestion filter

The `event_ingestion_filter` setting drops raw events (`POST /v1/events/raw/bulk`) from customers that are not on a list. Events sent to `/v1/events` are not affected. Changing any setting needs a super admin, which the local API key is not, so use the token from a [signup](#integration-sanity-suite):

```bash
curl -s -X PUT localhost:8080/v1/settings/event_ingestion_filter \
  -H "Authorization: Bearer <token>" -H "X-Environment-ID: <env>" -H 'Content-Type: application/json' \
  -d '{"value": {"enabled": true, "allowed_external_customer_ids": ["customer-1"]}}'
```

Turning it on with an empty list is refused, because that would drop everything.

## Deployment modes

`FLEXPRICE_DEPLOYMENT_MODE` decides what a process runs:

| Mode | HTTP API | Kafka handlers | Temporal worker |
|---|---|---|---|
| `local` (default) | Yes | Yes | Yes |
| `api` | Yes | No | No |
| `consumer` | No | Yes | No |
| `temporal_worker` | No | No | Yes |
| `admin` (`make run-local-admin`) | Admin portal only; `/v1` needs `FLEXPRICE_ADMIN_SECRET` | No | No |

Only `local` and `consumer` register Kafka handlers. `api` and `temporal_worker` start the message router with none, so an event that an API request or a Temporal activity publishes waits for a `consumer` process. Docker Compose runs `flexprice-api`, `flexprice-consumer` and `flexprice-worker` separately.

## Configuration

Viper reads `internal/config/config.yaml`, then the environment: `FLEXPRICE_POSTGRES_HOST` sets `postgres.host`. `godotenv.Load()` fills the environment from `.env` without overwriting variables that are already exported, so an exported `FLEXPRICE_*` beats `.env`, and `.env` beats `config.yaml`. To know which database a command will use, check the exported variables first. Two targets are the exception because they source env files into the shell before starting Go, so those values win even over an exported variable: `make run-local` sources `.env` then `.env.local`; `make migrate-local` sources only `.env.local`, and Go still reads `.env` for anything it leaves unset.

## Everyday commands

Set `LINT_BASE` to the actual PR target, for example `make check-changed LINT_BASE=upstream/develop` on a fork or `make check-changed LINT_BASE=origin/feature-base` for a stacked PR. CI uses the target commit from the PR event and skips changed-line checks on PRs into `main`.

| Task | Command |
|---|---|
| Run one suite | `go test -race ./internal/ee/service -run TestWalletServiceSuite` |
| Agent docs name real paths and symbols | `make check-agent-docs` |
| Full test suite | `make test`, `make test-coverage` |
| Branch-scoped pre-push checks: gofmt and goimports on changed files, codelint and golangci-lint on changed lines, loglint, agent docs, `go test -race` on changed packages | `make check-changed` and, for migrations, `make migrate-check` |
| Logging lint, whole repo | `make lint-ci` |
| Codelint on changed lines only | `make lint-changed` ([tools/lint/README.md](../../tools/lint/README.md)) |
| golangci-lint on changed lines only | `make lint-go` (`.golangci.yml`; first run downloads the linter) |
| Ent code from schema | `make generate-ent` |
| Draft a migration from a schema change, then verify | `make migrate-generate name=<change>`, edit, `make migrate-check` ([migrations/versioned/README.md](../../migrations/versioned/README.md)) |
| Swagger 2.0 and OpenAPI 3.0 into `docs/swagger/` | `make swagger` |
| SDKs and MCP from the spec | `make swagger && make sdk-all` ([api/README.md](../../api/README.md)) |
| PostgreSQL shell | `docker compose exec postgres psql -U flexprice -d flexprice` |
| ClickHouse shell | `docker compose exec clickhouse clickhouse-client --user=flexprice --password=flexprice123 --database=flexprice` |
| Service logs | `docker compose logs -f flexprice-api` (or `-consumer`, `-worker`) |

Local URLs: API `http://localhost:8080`, Temporal UI `http://localhost:8088`, Kafka UI `http://localhost:8084` (`docker compose --profile dev up -d kafka-ui`), ClickHouse HTTP `http://localhost:8123`. SDK base URLs include `/v1`.

From your machine, PostgreSQL is on `localhost:5432` and ClickHouse on `localhost:9000`, both with user `flexprice` and password `flexprice123`. Kafka is on `localhost:29092`.

To store invoice PDFs in S3, set `s3.enabled: true` and the `s3` values in `internal/config/config.yaml`. The permissions it needs are in [AWS-IAM.md](../../internal/ee/infrastructure/helm/docs/AWS-IAM.md).

Every ClickHouse query is bounded by a hardcoded `max_memory_usage` of 90 GB.

## Integration sanity suite

`integration-testing-suite/go` runs an end-to-end billing lifecycle against a running server (`make test-suite`). Mint a DB-backed key first; it embeds the environment:

```bash
curl -s -X POST localhost:8080/v1/auth/signup -H 'Content-Type: application/json' \
  -d '{"email":"dev@example.com","password":"password12345","tenant_name":"Dev"}'
# GET /v1/environments with the JWT -> env id, then:
curl -s -X POST localhost:8080/v1/secrets/api/keys -H "Authorization: Bearer <token>" \
  -H "X-Environment-ID: <env>" -H 'Content-Type: application/json' \
  -d '{"name":"suite","type":"private_key"}'
FLEXPRICE_API_KEY=<sk_...> FLEXPRICE_API_HOST=localhost:8080/v1 make test-suite
```

The suite fails only on core (Phase 1–5) failures. Phase 7 cleanup failures are reported but non-fatal; the Phase 4 usage wait may time out on a cold consumer. The suite pins the latest Go SDK, whose Go requirement may be newer than the local toolchain; let Go download it (do not force `GOTOOLCHAIN=local`).

## Cursor Cloud VM

Docker is installed but no service manager runs it. Once per session:

```bash
sudo dockerd > /tmp/dockerd.log 2>&1 &   # wait ~5s
sudo chmod 666 /var/run/docker.sock
```

The daemon uses `fuse-overlayfs` with the containerd snapshotter off (`/etc/docker/daemon.json`); the VM kernel lacks overlay2, so leave that alone. Then follow [Bring up the local stack](#bring-up-the-local-stack). `make lint` is non-blocking there; `make lint-ci` is the gate.

## Knowledge graph

When `graphify-out/graph.json` exists, `graphify query "<question>"`, `graphify path "<A>" "<B>"` and `graphify explain "<concept>"` answer codebase questions faster than browsing; `graphify update .` refreshes it after structural changes. Without it, start from [AGENTS.md](../../AGENTS.md), [ARCHITECTURE.md](../ARCHITECTURE.md) and [FLOWS](../FLOWS/README.md).

## Agent workflows

The optional [Harness](https://github.com/flexprice/harness) backend profile provides architecture discovery, local setup, API testing, contract generation, verification and PR review. Run `./tools/install-skills.py --profile backend` from a Harness checkout and start a new session. The commands in this guide work independently.

For context maintenance, run `python3 .context/sync/sync.py --check` with PyYAML installed. The check compares each recorded `synced_sha` with `HEAD` and sees only committed changes. Commit changes first or review staged, unstaged and untracked files separately.

Use `--sync` only when updating the manifest. Inspect each scoped diff, correct stale instructions, and use `--advance --file <path>` only for reviewed files. Finish with `make check-agent-docs`.
