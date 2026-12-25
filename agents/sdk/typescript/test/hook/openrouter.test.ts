import { HTTPClient, OpenRouter } from "@openrouter/sdk";
import { describe, expect, it, vi } from "vitest";
import { createAgentMeter } from "../../src/meter.js";
import {
  CHAT_USAGE,
  type OpenAIStep,
  chatCompletion,
  fakeOpenAI,
  openAIResponse,
} from "../helpers/fake-openai.js";
import { UUID_PATTERN, scriptedSend } from "../helpers/scripted-send.js";

const chatRequest = {
  model: "anthropic/claude-sonnet-5-5",
  messages: [{ role: "user" as const, content: "Hi" }],
};

const usageWithCost = { ...CHAT_USAGE, cost: 0.00042 };

/** A chat completion with the fields OpenRouter's client requires. */
const routerChat = (overrides: Record<string, unknown> = {}) =>
  chatCompletion({ system_fingerprint: "fp_01", ...overrides });

/** A response with the fields OpenRouter's client requires. */
const routerResponse = () =>
  openAIResponse({
    completed_at: 1765000001,
    error: null,
    frequency_penalty: 0,
    instructions: null,
    metadata: {},
    parallel_tool_calls: true,
    presence_penalty: 0,
    temperature: 1,
    tool_choice: "auto",
    tools: [],
    top_p: 1,
  });

function setup(steps: OpenAIStep[]) {
  const fake = fakeOpenAI(steps);
  const scripted = scriptedSend();
  const onError = vi.fn();
  const meter = createAgentMeter({ sendEvents: scripted.send, onError });
  const client = new OpenRouter({
    apiKey: "sk-or-test",
    httpClient: new HTTPClient({ fetcher: fake.fetch }),
    retryConfig: { strategy: "none" },
  });
  return { meter, client, onError, sent: scripted.sent, fake };
}

/** The client's hook list, where an app registers its own hooks. */
function hooksOf(client: OpenRouter) {
  return (client as unknown as { _options: { hooks: { registerAfterSuccessHook: (hook: unknown) => void } } })._options
    .hooks;
}

async function readAll<T>(stream: AsyncIterable<T>): Promise<T[]> {
  const items: T[] = [];
  for await (const item of stream) items.push(item);
  return items;
}

describe("wrapping the OpenRouter client", () => {
  it("meters chat.send and gives the app the same result", async () => {
    const { meter, client, sent } = setup([
      { json: routerChat({ usage: usageWithCost }) },
      { json: routerChat({ usage: usageWithCost }) },
    ]);
    const unwrapped = await client.chat.send({ chatRequest });

    const router = meter.wrap(client);
    const result = await router.withCustomer("cust_42").chat.send({ chatRequest });
    await meter.flush();

    expect(result).toEqual(unwrapped);
    expect(sent.flat()).toHaveLength(1);
    expect(sent[0]?.[0]).toMatchObject({
      event_id: expect.stringMatching(UUID_PATTERN) as unknown,
      external_customer_id: "cust_42",
      properties: {
        provider: "openrouter",
        api: "openai.chat",
        model: "gpt-5-2026-08-07",
        response_id: "chatcmpl-01",
        streamed: "false",
        outcome: "completed",
        input_tokens: "800",
        cache_read_tokens: "200",
        output_tokens: "50",
        cost_usd: "0.00042",
      },
    });
  });

  it("meters a streamed chat.send without changing the request, and leaves the usage chunk to the app", async () => {
    const { meter, client, sent, fake } = setup([{ chat: { alwaysUsage: true, usage: usageWithCost } }]);
    const router = meter.wrap(client, { customerId: "cust_42" });

    const chunks = await readAll(await router.chat.send({ chatRequest: { ...chatRequest, stream: true } }));
    await meter.flush();

    expect(fake.requests[0]).not.toHaveProperty("stream_options");
    expect(chunks.at(-1)).toMatchObject({ choices: [] });
    expect(sent.flat()).toMatchObject([
      { properties: { streamed: "true", outcome: "completed", output_tokens: "50", cost_usd: "0.00042" } },
    ]);
  });

  it("meters responses.send", async () => {
    const { meter, client, sent } = setup([{ json: routerResponse() }]);
    const router = meter.wrap(client, { customerId: "cust_42" });

    await router.responses.send({ responsesRequest: { model: "openai/gpt-5", input: "Hi" } });
    await meter.flush();

    expect(sent.flat()).toMatchObject([
      { properties: { api: "openai.responses", response_id: "resp_01", input_tokens: "800", output_tokens: "50" } },
    ]);
  });

  it("returns the same client object", () => {
    const { meter, client } = setup([]);

    expect(meter.wrap(client)).toBe(client);
  });

  it("meters a sub-client the app read before wrapping", async () => {
    const { meter, client, sent } = setup([{ json: routerChat() }]);
    const chat = client.chat;

    meter.wrap(client, { customerId: "cust_42" });
    await chat.send({ chatRequest });
    await meter.flush();

    expect(sent.flat()).toHaveLength(1);
  });

  it("does not meter a call with no customer, and reports it", async () => {
    const { meter, client, onError, sent } = setup([{ json: routerChat() }]);

    await meter.wrap(client).chat.send({ chatRequest });
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "labels");
  });

  it("passes the client's own errors through and meters nothing", async () => {
    const { meter, client, onError, sent } = setup([{ status: 401 }]);
    const router = meter.wrap(client, { customerId: "cust_42" });

    await expect(router.chat.send({ chatRequest })).rejects.toThrow();
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).not.toHaveBeenCalled();
  });
});

describe("withCustomer, withAgent and withTags on the OpenRouter client", () => {
  it("bills a chained copy to its labels, and keeps the original's", async () => {
    const { meter, client, sent } = setup([{ json: routerChat() }, { json: routerChat() }]);
    const router = meter.wrap(client, { customerId: "cust_original", tags: { team: "core" } });

    const copy = router.withCustomer("acme-corp").withAgent("support-bot").withTags({ region: "eu" });
    await copy.chat.send({ chatRequest });
    await router.chat.send({ chatRequest });
    await meter.flush();

    expect(copy).toBeInstanceOf(OpenRouter);
    expect(copy).not.toBe(router);
    expect(sent.flat()).toMatchObject([
      { external_customer_id: "acme-corp", properties: { agent_id: "support-bot", team: "core", region: "eu" } },
      { external_customer_id: "cust_original", properties: { team: "core" } },
    ]);
    expect(sent.flat()[1]?.properties).not.toHaveProperty("region");
  });

  it("keeps running the app's own hooks on the client and its copies", async () => {
    const { meter, client, sent } = setup([{ json: routerChat() }, { json: routerChat() }]);
    const seen: string[] = [];
    hooksOf(client).registerAfterSuccessHook({
      afterSuccess: (ctx: { operationID: string }, response: Response) => {
        seen.push(ctx.operationID);
        return response;
      },
    });
    const router = meter.wrap(client, { customerId: "cust_original" });

    await router.withCustomer("acme-corp").chat.send({ chatRequest });
    await router.chat.send({ chatRequest });
    await meter.flush();

    expect(seen).toEqual(["sendChatCompletionRequest", "sendChatCompletionRequest"]);
    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["acme-corp", "cust_original"]);
  });

  it("is not metered twice when a second meter wraps it", async () => {
    const { meter, client, sent } = setup([{ json: routerChat() }]);
    const other = createAgentMeter({ sendEvents: scriptedSend().send, onError: vi.fn() });
    const router = meter.wrap(client, { customerId: "cust_42" });

    other.wrap(router, { customerId: "cust_other" });
    await router.chat.send({ chatRequest });
    await meter.flush();

    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["cust_42"]);
  });
});
