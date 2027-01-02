# Architecture

What the backend is built on and why, for people new to the project. Other questions have their own page:

- The rules for writing code, and where each kind of code lives: [AGENTS.md](../AGENTS.md)
- How one path works end to end: [FLOWS](FLOWS/README.md)
- What a change to a billing object reaches: [the billing map](map/README.md)
- Running it: [operations/development.md](operations/development.md)
- Changing the database: [migrations/versioned/README.md](../migrations/versioned/README.md)

## One binary, several processes

There is one Go binary. `FLEXPRICE_DEPLOYMENT_MODE` decides what a process does, and the [table of modes](operations/development.md#deployment-modes) says what each one runs. They are split so that:

- a Kafka backlog in the consumers does not slow down API requests
- the CPU that Temporal activities use is kept away from HTTP
- the admin portal has its own router and is never mounted on the public API. It can act on any tenant on purpose. The shared secret only shows that the caller is an operator: permissions per operator and a log of their actions are not built yet, so keep it off the public internet

## What we use and why

| Concern | Choice | Why, and what to know |
| --- | --- | --- |
| Billing state | PostgreSQL through Ent | Invoices, wallets and subscriptions need transactions and row locks |
| Usage | ClickHouse | High-volume inserts and aggregates over time windows |
| Messaging | Kafka through Watermill | Usage events and system events. The retry policy is set once, in `internal/pubsub/router/router.go`. Each handler names its own dead-letter topic when it registers |
| Long-running work | Temporal | Billing runs, provider syncs, exports and schedules survive a restart and retry one step at a time |
| Wiring | Uber Fx | Every provider is registered in `cmd/server/main.go` |
| Sign-in | JWT or API key | An API key is looked up in the config first, then in the database |
| Permissions | `internal/rbac` | Checked by middleware on the route |
| Tracing and errors | OpenTelemetry, sent over OTLP | `internal/tracing` |

## Couplings that are easy to miss

- **The Temporal worker builds its own services.** `internal/temporal/registration.go` calls the service constructors itself instead of taking the instances Fx built. A new dependency or a changed constructor has to be wired in both places.
- **Temporal is also reachable through a global.** `GetGlobalTemporalService` lets a service start a workflow without declaring that it depends on Temporal. Inject `TemporalService` in new code.
- **`ServiceParams` gives every service every repository.** A constructor that takes it does not show what the service really uses.
