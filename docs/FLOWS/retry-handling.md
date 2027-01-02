# Flow: Retry handling (async messaging)

FlexPrice centralizes **consumer-side** retry semantics in the Watermill-based message router—not in Gin HTTP.

## Primary mechanism

Configured in [`internal/pubsub/router/router.go`](../../internal/pubsub/router/router.go):

1. **Router-wide middleware** starts the consumer span, turns a handler panic into an error, and sets the correlation ID.
2. **Dead-letter middleware**, added to each handler and outermost there, so it sees a failure only after the retries are used up.
   - It publishes to the topic the handler was registered with. Usage events and activity logs have their own `topic_dlq`; the rest use `kafka.topic_dlq`.
   - A handler registered with an empty topic has no dead-letter queue, and the failed message is redelivered until it succeeds. Only the two bulk consumers fall back to `kafka.topic_dlq` when their own topic is empty.
   - Two failures are redelivered instead of dead-lettered: a message the consumer lost to a rebalance or a shutdown, and an event held back because its customer's events are being deleted (`ErrEventDeletionInProgress`).
3. **Retry middleware** (`middleware.Retry`)
   - `MaxRetries: 3` (hard-coded)
   - Exponential backoff with jitter, from 1 second up to 10 seconds, within a total of 5 minutes. One attempt times out after 4 minutes.
   - OnRetry hooks log structured attempts via FlexPrice logger.

## Handler-specific throttles

Most handlers add **`middleware.NewThrottle`** when they register. Each message waits its turn, so a low limit slows consumption and never drops anything.

## What this does NOT cover

| Concern | Where handled |
| ------- | ------------- |
| HTTP request retries | Client responsibility |
| Kafka producer acknowledgment failures | Producer config & caller error propagation |
| Temporal activity retries | Activity options in workflow registrations |
| Database transaction retries (serialization failures) | Service-level bespoke handling (pattern varies) |

## Failure points after retries exhausted

- The message goes to the handler's dead-letter topic, except for the two failures above. `cmd/dlq` replays it.
- The router records the handler's error on the trace and logs it.

## Observable signals

Structured logs emitting `retrying message` increments.

DLQ lag monitoring should mirror general Kafka lag checks (`kafka/monitoring` utilities).

## Related flows

- [event-processing.md](event-processing.md)
- [webhook-processing.md](webhook-processing.md)
