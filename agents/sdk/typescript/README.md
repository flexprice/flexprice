# @flexprice/agent-sdk

Meters calls to LLM providers and sends one usage event per call to FlexPrice, so each customer's model usage can be tracked and billed. You wrap the LLM client you already use, and your app's code stays the same.

**Status:** in development. Not released yet. The Anthropic client is supported so far.

## Requirements

- Node 22 or newer.
- The package is ESM only. A CommonJS app can `require` it on Node 22.12 or newer. Before that, load it with `await import("@flexprice/agent-sdk")`.
- A TypeScript project that compiles to CommonJS needs `module` set to `nodenext`. With `node16` or `node18`, TypeScript refuses to `require` an ESM-only package.
- For Anthropic: `@anthropic-ai/sdk` 0.101.0 or newer. The SDK hooks in through the client's middleware, which older versions do not have.

## Quick start with Anthropic

```ts
import Anthropic from "@anthropic-ai/sdk";
import { createAgentMeter } from "@flexprice/agent-sdk";

// One meter per app. It reads FLEXPRICE_API_KEY and FLEXPRICE_BASE_URL.
const meter = createAgentMeter();

// The same client, now metered.
const claude = meter.wrap(new Anthropic());

// The call is billed to this customer: your own id for them in FlexPrice.
const message = await claude.withCustomer("acme-corp").messages.create({
  model: "claude-sonnet-5-5",
  max_tokens: 1024,
  messages: [{ role: "user", content: "Hello" }],
});
```

Set `FLEXPRICE_API_KEY` to your FlexPrice API key and `FLEXPRICE_BASE_URL` to your region's API URL: `https://us.api.flexprice.io/v1`, or `https://api.cloud.flexprice.io/v1` for India. There is no default region. Passing `apiKey` or `baseUrl` to `createAgentMeter` wins over the variable, and a missing one throws when the app starts.

Events are sent in batches in the background. In a serverless function, or before the process exits, call `await meter.flush()` to send what is waiting. It waits up to 10 seconds, or the timeout you pass, such as `meter.flush(5000)`. Events it could not send by then are reported as a problem, and are lost if the process exits. `await meter.shutdown()` does the same and then stops metering. Neither sends while FlexPrice has asked the SDK to wait before retrying, such as after a refused API key or a `Retry-After`: they wait for that only until their timeout.

## What is metered

Every successful call that creates a message: `messages.create`, streamed or not, `messages.stream()`, `beta.messages.create`, and each call the tool runner makes. A call that fails is not metered, and a call the client retries counts once.

A stream is metered when it ends, with the tokens that had arrived by then. That includes a stream the app stops reading early, marked `cut_short`, and one whose connection breaks, marked `error`.

## Who is billed

Each call needs a customer: your own id for them, which FlexPrice keeps as the customer's external id. The SDK looks for one in this order:

1. The client the call was made on: `claude.withCustomer(id)`, and the options given to `meter.wrap(client, { customerId })`.
2. The meter's defaults: `createAgentMeter({ defaults: { customerId } })`.

`withCustomer(id)`, `withAgent(id)` and `withTags(tags)` each return a copy of the client with that label added, and leave the client itself as it was. `withAgent` sets `agent_id` on the event, and each tag is sent as a property of its own. The copy is a full client, so an app that calls the model in many places can name the customer once per request and pass the copy down:

```ts
const claude = llm.withCustomer(user.id).withAgent("support-bot");
const summary = await summarize(claude, history); // the helper's own code does not change
```

A call with no customer is not metered, and is reported as a problem. So is a call through `withCustomer()` with an empty or missing id, such as a `user.id` that is not set: it is never billed to another customer in its place.

## The event

One `model.usage` event per call. Its properties include:

| Property | What it holds |
|---|---|
| `input_tokens`, `output_tokens` | Input and output tokens |
| `cache_read_tokens` | Input tokens read from the prompt cache |
| `cache_write_tokens`, `cache_write_1h_tokens` | Input tokens written to the prompt cache. Writes kept for 1 hour are counted apart, since they cost more |
| `provider`, `model`, `streamed` | Where the call went, and whether it was streamed |
| `response_id` | The provider's id for the response, such as Anthropic's `msg_...`, to trace a call back to the provider. The event's own id is always a new one the SDK makes |
| `outcome` | How it ended: `completed`, `max_tokens`, `refused`, `cut_short` or `error` |
| `raw_*` | The provider's usage block, as it arrived |

The counts never overlap: each token is in exactly one of them, so a meter can add any of them together. There is no `total_tokens`. Every value is text. That is what FlexPrice's meter filters compare, and FlexPrice reads the counts back as numbers when a meter adds them up.

A count that is zero or was not reported is left out, never sent as `"0"`. `requested_model` is sent only when it differs from `model`. The timestamp is UTC, in whole seconds. A tag can't replace a property the SDK sets, or use the `raw_` prefix.

The property names are fixed for `schema_version` 1 and are the same for every provider. Only how a provider's response maps onto them differs (see below).

### Outcomes

The same for every provider:

- `error`: a stream broke or reported an error, even if the model had already finished.
- `cut_short`: a stream ended before the model finished, because the app stopped reading or aborted the request. The tokens were still used, so normally bill them.
- A call that is not streamed is never `cut_short` or `error`. A call that fails is not metered at all.

Otherwise, the provider's stop reason decides the outcome. A stop reason the SDK doesn't know yet counts as `completed`.

### `raw_*`

The provider's usage block only. It is flattened to one nested level (`cache_creation.ephemeral_1h_input_tokens` becomes `raw_cache_creation_ephemeral_1h_input_tokens`), and it keeps at most 32 fields: numbers, `true`/`false`, and strings of up to 64 characters. In a stream, a later value replaces an earlier one. It is meant for debugging and for fields the SDK doesn't map yet: build meters on the fixed counts.

### Provider mapping

**Anthropic** (`anthropic.messages`)

| Property | From |
|---|---|
| `input_tokens` | `input_tokens` |
| `cache_read_tokens` | `cache_read_input_tokens` |
| `cache_write_tokens`, `cache_write_1h_tokens` | `cache_creation_input_tokens`, split by `cache_creation.ephemeral_1h_input_tokens`. The two always add up to the total |
| `output_tokens` | `output_tokens`, thinking included |
| `outcome` | `stop_reason`: `max_tokens` and `model_context_window_exceeded` give `max_tokens`, `refusal` gives `refused`, anything else gives `completed` |

A stream takes the input counts from `message_start` and the output counts from `message_delta`.

### Example

A stream that the app stopped reading early (most properties left out):

```json
{
  "event_name": "model.usage",
  "external_customer_id": "acme-corp",
  "properties": {
    "provider": "anthropic", "api": "anthropic.messages", "model": "claude-sonnet-5-5",
    "streamed": "true", "outcome": "cut_short",
    "input_tokens": "1200", "cache_read_tokens": "50000", "output_tokens": "1",
    "raw_input_tokens": "1200", "raw_cache_read_input_tokens": "50000", "raw_output_tokens": "1"
  }
}
```

A meter for output tokens: event `model.usage`, filter `model = claude-sonnet-5-5`, sum of `output_tokens`. Price each count with its own meter, since cache reads and writes cost differently from input.

## Problems

A metering problem never fails your app's call, and the SDK never throws into it. Pass `onError` to see each problem. Without it, the first problem of each kind is logged.

```ts
const meter = createAgentMeter({
  onError: (error, where) => console.error(`[metering, ${where}] ${error.message}`),
});
```

The one exception is setup. `createAgentMeter` throws a `TypeError` for a bad option, such as a missing API key, so the mistake shows up when the app starts.

## Trying it with real keys

[`examples/anthropic.mjs`](examples/anthropic.mjs) makes two real calls through a metered client, one streamed, and sends their events to FlexPrice. The top of the file says which keys to put in `.env`, which git ignores. Use a FlexPrice sandbox environment. Pass `debug: true` to `createAgentMeter` to log each event as it is built.

## Working on it

Run these from `agents/sdk/typescript`:

| Command | What it does |
|---|---|
| `npm install` | Installs the development tools |
| `npm test` | Runs the tests |
| `npm run typecheck` | Checks types in the source and the tests |
| `npm run lint` | Lints the source and the tests |
| `npm run build` | Compiles `src/` into `dist/` |
