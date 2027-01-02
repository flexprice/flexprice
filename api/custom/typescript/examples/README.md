# TypeScript SDK examples

1. Install the SDK: `npm i @flexprice/sdk`.
2. Copy `.env.sample` to `.env` and set **`FLEXPRICE_API_KEY`**. Optionally set **`FLEXPRICE_API_HOST`** to a full URL (default: `https://us.api.flexprice.io/v1`).
3. Run: from the package root, `npx tsx examples/quick-start.ts`; or from `examples/`, `npx tsx quick-start.ts`.

**Meter LLM calls:** `agent-metering.ts` wraps the Anthropic, OpenAI and OpenRouter clients so each call sends its token usage to FlexPrice. Install the agent SDK and clients (`npm i @flexprice/agent-sdk @anthropic-ai/sdk openai @openrouter/sdk`), set the provider keys in `.env`, then run `npx tsx examples/agent-metering.ts`. Needs Node 22 or newer.

**Integration tests:** Full API flows are in [api/tests/ts/test_sdk.ts](../../../tests/ts/test_sdk.ts). Run `npm test` from `api/tests/ts`; see [api/tests/README.md](../../../tests/README.md).
