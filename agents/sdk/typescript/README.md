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

The counts never overlap: each token is in exactly one of them, so a meter can add any of them together. Every value is text. That is what FlexPrice's meter filters compare, and FlexPrice reads the counts back as numbers when a meter adds them up.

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
