# Flow: Event processing (metering pipeline)

## Trigger

1. Authenticated ingestion via **`POST /v1/events`** (+ bulk/query variants gated by RBAC `'event':'write'` in router grouping).
2. Internal republish/transform jobs (staging-oriented topics referenced in [`internal/config/config.yaml`](../../internal/config/config.yaml)).

## Execution path — produce

1. `EventsHandler` (see `internal/api/v1/events*.go`) calls **`EventService`**.
2. Service validates metering payload and persists or stages according to architectural branch.
3. **`publisher.EventPublisher.Publish`** (see [`internal/publisher/event_publisher.go`](../../internal/publisher/event_publisher.go)):
   - `PublishToKafka` path → `kafka.EventPublisher`.
   - Optional Dynamo publication when configured (`PublishToDynamoDB` / ALL mode—both must succeed-ish policy encoded in publisher).

## Execution path — consume

Controlled by **`FLEXPRICE_DEPLOYMENT_MODE`** registrations in `cmd/server/main.go`:

- **`EventConsumptionService.RegisterHandler|Lazy|Replay`** attach subscribers with distinct **consumer groups** from config (`EventProcessing*` sections vs lazy/replay).
- Routing via **`internal/pubsub/router.Router`**, whose middleware runs in this order:
  1. Recover panics → correlation IDs, for every handler.
  2. Per handler: dead-letter topic → Retry (limits coded in the router).
  3. Per handler, innermost: **`middleware.NewThrottle`** limits how fast messages are processed.
4. Consumers transform incoming messages and persist through **`events.Repository`** ClickHouse-backed implementation (`internal/ee/service/event_consumption.go`).
5. The `events_post_processing` topics still in the config are left over. Nothing consumes them.

### Additional trackers (parallel registrations)

Registered alongside ingestion in **`registerRouterHandlers`** when `includeProcessingHandlers` true:

- `wallet_balance_alert`
- `raw_event_consumption`
- `meter_usage_tracking`
- `usage_benchmark`

### Workflows started after a meter usage insert

`internal/ee/service/meter_usage_tracking_post_insert.go` can start two Temporal workflows once the rows are written. An error in either is logged and does not retry the message.

- **Customer onboarding**, when the event names a customer that does not exist and the tenant has an onboarding workflow configured. The consumer waits for it to finish.
- **Usage alerts**, when `usage_alerts.enabled` is on. It is off by default. Runs are debounced per customer.

## Modules touched

- API: `internal/api/v1/events*.go`
- Services: `internal/ee/service/event.go`, `event_consumption.go`, `meter_usage_tracking.go`, `raw_event_consumption.go`, `wallet_balance_alert.go`
- Messaging: `internal/pubsub/**`, `internal/kafka/**`
- Storage: ClickHouse repos under `internal/repository/clickhouse`

## Database operations

- ClickHouse inserts/merges depending on repositories (heavy write path vs PostgreSQL sparingly for ingestion metadata scenarios—verify caller).
- Operational metrics may query processed/lag monitors (`internal/kafka/monitoring.go`).

## External systems

- Kafka cluster (producer + consumer-side Watermill adapters).
- Optional Dynamo ingestion destination when enabled.

## Async operations

Whole pipeline asynchronous beyond initial HTTP acknowledgement semantics (consult handler/service for transactional guarantees vs fire-and-forward).

## Failure points

| Stage | Symptoms | Mitigations |
| ----- | --------- | ----------- |
| Publish | API error / backlog | Inspect producer config |
| Consume | Repeated retries → DLQ | Router logs and the error recorded on the trace |
| Throttle too low | Consumer lag grows; nothing is dropped | Tune `cfg.EventProcessing.RateLimit` |
| Schema incompatibility | poison messages | Version events + migrations |

## Retry behavior

- Watermill Retry middleware exponential backoff capped (`internal/pubsub/router/router.go`).
- After the retries, the message goes to the handler's dead-letter topic. Without one it is redelivered until it succeeds. An event held back because its customer's events are being deleted is also redelivered, never dead-lettered. See [retry-handling.md](retry-handling.md).

## State transitions

- Raw events progressing to **`processed`/aggregates** tracked in ClickHouse tables (see migrations `migrations/clickhouse`).
- Replay handlers re-drive historical partitions when configured separately.

## Related flows

- [billing.md](billing.md) — consumption drives rating windows
- [retry-handling.md](retry-handling.md)
