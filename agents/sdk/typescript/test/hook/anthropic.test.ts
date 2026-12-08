import Anthropic, { type ClientOptions, type Middleware } from "@anthropic-ai/sdk";
import { betaTool } from "@anthropic-ai/sdk/helpers/beta/json-schema";
import { describe, expect, it, vi } from "vitest";
import { createAgentMeter } from "../../src/meter.js";
import { type AnthropicStep, anthropicMessage, fakeAnthropic } from "../helpers/fake-anthropic.js";
import { UUID_PATTERN, rawProperties, scriptedSend } from "../helpers/scripted-send.js";
import type { Labels } from "../../src/types.js";

const params = {
  model: "claude-sonnet-5-5",
  max_tokens: 100,
  messages: [{ role: "user" as const, content: "Hi" }],
};

function setup(
  steps: AnthropicStep[],
  options: { maxRetries?: number; baseURL?: string; enabled?: boolean; defaults?: Partial<Labels> } = {},
) {
  const fake = fakeAnthropic(steps);
  const scripted = scriptedSend();
  const onError = vi.fn();
  const meter = createAgentMeter({
    sendEvents: scripted.send,
    onError,
    enabled: options.enabled,
    defaults: options.defaults,
  });
  const client = new Anthropic({
    apiKey: "sk-ant-test",
    fetch: fake.fetch,
    maxRetries: options.maxRetries ?? 0,
    ...(options.baseURL ? { baseURL: options.baseURL } : {}),
  });
  return { meter, client, onError, sent: scripted.sent, fake };
}

describe("wrapping the Anthropic client", () => {
  it("meters a call and gives the app the same message", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }, { message: anthropicMessage() }]);
    const unwrapped = await client.messages.create(params);

    const claude = meter.wrap(client);
    const message = await claude.withCustomer("cust_42").messages.create(params);
    await meter.flush();

    expect(message).toEqual(unwrapped);
    expect(sent.flat()).toHaveLength(1);
    expect(sent[0]?.[0]).toMatchObject({
      event_id: expect.stringMatching(UUID_PATTERN) as unknown,
      external_customer_id: "cust_42",
      properties: {
        provider: "anthropic",
        api: "anthropic.messages",
        model: "claude-sonnet-5-5",
        response_id: "msg_01",
        streamed: "false",
        outcome: "completed",
        input_tokens: "1200",
        output_tokens: "300",
      },
    });
  });

  it("keeps Anthropic's whole usage block in raw_ properties", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.messages.create(params);
    await meter.flush();

    expect(rawProperties(sent[0]?.[0])).toStrictEqual({
      raw_input_tokens: "1200",
      raw_cache_creation_input_tokens: "0",
      raw_cache_read_input_tokens: "0",
      raw_cache_creation_ephemeral_5m_input_tokens: "0",
      raw_cache_creation_ephemeral_1h_input_tokens: "0",
      raw_output_tokens: "300",
      raw_output_tokens_details_thinking_tokens: "0",
      raw_service_tier: "standard",
      raw_inference_geo: "global",
      raw_speed: "standard",
    });
  });

  it("returns the same client object", () => {
    const { meter, client } = setup([]);

    expect(meter.wrap(client)).toBe(client);
  });

  it("keeps withResponse() and asResponse() working", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }, { message: anthropicMessage() }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    const { data } = await claude.messages.create(params).withResponse();
    const raw = await claude.messages.create(params).asResponse();
    const body = (await raw.json()) as { id: string };
    await meter.flush();

    expect(data.id).toBe("msg_01");
    expect(body.id).toBe("msg_01");
    expect(sent.flat()).toHaveLength(2);
  });

  it("does not meter a call with no customer, and reports it", async () => {
    const { meter, client, onError, sent } = setup([{ message: anthropicMessage() }]);
    const claude = meter.wrap(client);

    await claude.messages.create(params);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "labels");
  });

  it("passes the client's own errors through and meters nothing", async () => {
    const { meter, client, onError, sent } = setup([{ status: 401 }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await expect(claude.messages.create(params)).rejects.toBeInstanceOf(Anthropic.AuthenticationError);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).not.toHaveBeenCalled();
  });

  it("counts a retried call once", async () => {
    const { meter, client, sent, fake } = setup(
      [{ status: 529, headers: { "retry-after-ms": "1" } }, { message: anthropicMessage() }],
      { maxRetries: 1 },
    );
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.messages.create(params);
    await meter.flush();

    expect(fake.requests).toHaveLength(2);
    expect(sent.flat()).toHaveLength(1);
  });

  it("leaves calls that do not create a message alone", async () => {
    const { meter, client, onError, sent } = setup([{ message: { input_tokens: 12 } }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.messages.countTokens(params);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).not.toHaveBeenCalled();
  });

  it("meters beta.messages.create too", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.beta.messages.create(params);
    await meter.flush();

    expect(sent.flat()).toHaveLength(1);
  });

  it("meters every call the tool runner makes, and bills them all to the copy's customer", async () => {
    const askForTool = anthropicMessage({
      id: "msg_01",
      stop_reason: "tool_use",
      content: [{ type: "tool_use", id: "toolu_01", name: "get_weather", input: { city: "Paris" } }],
    });
    const { meter, client, sent, fake } = setup([
      { message: askForTool },
      { message: anthropicMessage({ id: "msg_02" }) },
    ]);
    const claude = meter.wrap(client);
    const getWeather = betaTool({
      name: "get_weather",
      description: "Gets the weather in a city.",
      inputSchema: { type: "object", properties: { city: { type: "string" } }, required: ["city"] },
      run: ({ city }) => `Sunny in ${city}`,
    });

    const final = await claude
      .withCustomer("cust_block")
      .beta.messages.toolRunner({ ...params, tools: [getWeather] })
      .runUntilDone();
    await meter.flush();

    expect(final.id).toBe("msg_02");
    expect(JSON.stringify(fake.requests[1])).toContain("Sunny in Paris");
    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["cust_block", "cust_block"]);
    expect(new Set(sent.flat().map((event) => event.event_id)).size).toBe(2);
  });

  it.each([
    {
      name: "inherits the labels",
      copyOptions: { timeout: 30_000 },
      options: undefined,
      customerId: "cust_original",
      team: "original",
      provider: "anthropic",
    },
    {
      name: "overrides the labels",
      copyOptions: { timeout: 30_000 },
      options: { customerId: "cust_copy", tags: { team: "copy" } },
      customerId: "cust_copy",
      team: "copy",
      provider: "anthropic",
    },
    {
      name: "points at another host",
      copyOptions: { baseURL: "https://llm-proxy.example.com" },
      options: undefined,
      customerId: "cust_original",
      team: "original",
      provider: "unknown",
    },
  ])(
    "meters a withOptions copy once when it $name",
    async ({ copyOptions, options, customerId, team, provider }) => {
      const { meter, client, sent } = setup([
        { message: anthropicMessage({ id: "msg_original" }) },
        { message: anthropicMessage({ id: "msg_copy" }) },
      ]);
      const claude = meter.wrap(client, {
        customerId: "cust_original",
        agentId: "agent_shared",
        gateway: "gateway_shared",
        tags: { team: "original", region: "eu" },
      });
      meter.wrap(claude);
      const copy = meter.wrap(claude.withOptions(copyOptions), options);

      await claude.messages.create(params);
      await copy.messages.create(params);
      await meter.flush();

      expect(sent.flat()).toMatchObject([
        {
          external_customer_id: "cust_original",
          properties: { agent_id: "agent_shared", gateway: "gateway_shared", team: "original" },
        },
        {
          external_customer_id: customerId,
          properties: { agent_id: "agent_shared", gateway: "gateway_shared", provider, team, region: "eu" },
        },
      ]);
    },
  );

  it("does nothing when metering is off", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }], { enabled: false });
    const before = client.middleware;

    meter.wrap(client, { customerId: "cust_42" });
    await client.messages.create(params);
    await meter.flush();

    expect(client.middleware).toBe(before);
    expect(sent).toEqual([]);
  });

  it("gives each call its own event id, even when a gateway repeats response ids", async () => {
    const repeated: AnthropicStep[] = [
      { message: anthropicMessage({ id: "msg_dup" }) },
      { message: anthropicMessage({ id: "msg_dup" }) },
    ];
    const { meter, client, sent } = setup(repeated, { baseURL: "https://llm-proxy.example.com" });
    const claude = meter.wrap(client, { customerId: "cust_42", provider: "anthropic" });

    await claude.messages.create(params);
    await claude.messages.create(params);
    await meter.flush();

    const ids = sent.flat().map((event) => event.event_id);
    expect(ids).toHaveLength(2);
    expect(new Set(ids).size).toBe(2);
    for (const id of ids) expect(id).toMatch(UUID_PATTERN);
    expect(sent.flat().map((event) => event.properties.provider)).toEqual(["anthropic", "anthropic"]);
    expect(sent.flat().map((event) => event.properties.response_id)).toEqual(["msg_dup", "msg_dup"]);
  });

  it("detects the provider from the URL each call goes to, not the one the client had when wrapped", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }, { message: anthropicMessage() }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.messages.create(params);
    // The client's host can change after wrap(), as when it is read from a profile on the first call.
    client.baseURL = "https://llm-proxy.example.com";
    await claude.messages.create(params);
    await meter.flush();

    expect(sent.flat().map((event) => event.properties.provider)).toEqual(["anthropic", "unknown"]);
  });

  it("reports a client too old to have middleware, and leaves it alone", () => {
    const { meter, onError } = setup([]);
    const old = { baseURL: "https://api.anthropic.com", messages: { create: () => undefined } };

    expect(meter.wrap(old)).toBe(old);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "wrap");
    const [error] = onError.mock.calls[0] as [Error];
    expect(error.message).toContain("0.101.0");
  });

  it("reports a client it cannot meter yet", () => {
    const { meter, onError } = setup([]);
    const other = { chat: {} };

    expect(meter.wrap(other)).toBe(other);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "wrap");
  });
});

describe("withCustomer, withAgent and withTags", () => {
  it("bills a chained copy to its labels, and keeps the original's", async () => {
    const { meter, client, sent } = setup([
      { message: anthropicMessage({ id: "msg_copy" }) },
      { message: anthropicMessage({ id: "msg_original" }) },
    ]);
    const claude = meter.wrap(client, { customerId: "cust_original", agentId: "agent_original", tags: { team: "core" } });

    await claude.withCustomer("acme-corp").withAgent("support-bot").withTags({ region: "eu" }).messages.create(params);
    await claude.messages.create(params);
    await meter.flush();

    const [copied, original] = sent.flat();
    expect(copied).toMatchObject({
      external_customer_id: "acme-corp",
      properties: { agent_id: "support-bot", team: "core", region: "eu" },
    });
    expect(original).toMatchObject({
      external_customer_id: "cust_original",
      properties: { agent_id: "agent_original", team: "core" },
    });
    expect(original?.properties).not.toHaveProperty("region");
  });

  it("bills two calls running at the same time to their own customers", async () => {
    const { meter, client, sent } = setup([
      { message: anthropicMessage({ usage: { input_tokens: 111, output_tokens: 1 } }) },
      { message: anthropicMessage({ usage: { input_tokens: 222, output_tokens: 1 } }) },
    ]);
    const claude = meter.wrap(client);

    const [a, b] = await Promise.all([
      claude.withCustomer("cust_a").messages.create(params),
      claude.withCustomer("cust_b").messages.create(params),
    ]);
    await meter.flush();

    // Either call may reach the fake first, so each event is matched by the usage its caller received.
    const customerOf = (inputTokens: number) =>
      sent.flat().find((event) => event.properties.input_tokens === String(inputTokens))?.external_customer_id;
    expect(customerOf(a.usage.input_tokens)).toBe("cust_a");
    expect(customerOf(b.usage.input_tokens)).toBe("cust_b");
  });

  it("returns a real client copy, and hides the methods from Object.keys", () => {
    const { meter, client } = setup([]);
    const claude = meter.wrap(client);
    const copy = claude.withCustomer("acme-corp");

    expect(copy).not.toBe(claude);
    expect(copy).toBeInstanceOf(Anthropic);
    for (const name of ["withCustomer", "withAgent", "withTags"]) {
      expect(Object.keys(claude)).not.toContain(name);
      expect(Object.keys(copy)).not.toContain(name);
    }
  });

  it.each([
    ["an empty id", "", undefined],
    ["no id", undefined as unknown as string, undefined],
    ["an empty id, on a withOptions copy that replaces the middleware", "", { middleware: [] }],
  ])("never bills a fallback customer when withCustomer gets %s", async (_case, badId, copyOptions?: ClientOptions) => {
    const { meter, client, onError, sent } = setup(
      [{ message: anthropicMessage({ id: "msg_refused" }) }, { message: anthropicMessage({ id: "msg_original" }) }],
      { defaults: { customerId: "cust_default" } },
    );
    const claude = meter.wrap(client, { customerId: "cust_original" });

    const refused = claude.withCustomer(badId);
    await (copyOptions ? refused.withOptions(copyOptions) : refused).withAgent("support-bot").messages.create(params);
    await claude.messages.create(params);
    await meter.flush();

    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["cust_original"]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "labels");
    const [error] = onError.mock.calls[0] as [Error];
    expect(error.message).toContain("withCustomer()");
  });

  const ownMiddleware: Middleware = (request, next) => next(request);

  it.each([
    ["a timeout", { timeout: 30_000 }],
    ["its own middleware", { middleware: [ownMiddleware] }],
    ["a middleware key left unset, as from a spread", { middleware: undefined }],
  ])("keeps the methods and the labels on a withOptions copy with %s", async (_case, copyOptions: ClientOptions) => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }], { defaults: { customerId: "cust_default" } });
    const claude = meter.wrap(client, { customerId: "cust_wrap" });

    await claude.withCustomer("acme-corp").withOptions(copyOptions).withAgent("agent_x").messages.create(params);
    await meter.flush();

    expect(sent.flat()).toMatchObject([{ external_customer_id: "acme-corp", properties: { agent_id: "agent_x" } }]);
  });

  it("detects the provider again for a withOptions copy on another host", async () => {
    const { meter, client, sent } = setup([{ message: anthropicMessage() }]);
    const claude = meter.wrap(client, { customerId: "cust_42" });

    await claude.withOptions({ baseURL: "https://llm-proxy.example.com" }).messages.create(params);
    await meter.flush();

    expect(sent[0]?.[0]?.properties.provider).toBe("unknown");
  });

  it("uses the enabled meter's copies on a client a disabled meter wrapped first", async () => {
    const off = createAgentMeter({ sendEvents: scriptedSend().send, enabled: false });
    const { meter, client, sent } = setup([{ message: anthropicMessage() }]);
    off.wrap(client);
    const claude = meter.wrap(client, { customerId: "cust_wrap" });

    await claude.withCustomer("acme-corp").messages.create(params);
    await meter.flush();

    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["acme-corp"]);
  });

  it("gives working methods on a client it cannot meter", async () => {
    const { meter } = setup([]);
    const unknown = meter.wrap({ chat: {} });
    const old = meter.wrap({ baseURL: "https://api.anthropic.com", messages: { create: () => undefined } });
    for (const client of [unknown, old]) {
      expect(client.withCustomer("acme-corp").withAgent("a").withTags({})).toBe(client);
    }

    const off = setup([{ message: anthropicMessage() }], { enabled: false });
    const claude = off.meter.wrap(off.client);
    expect(claude.withCustomer("acme-corp")).toBe(claude);
    await claude.withOptions({ timeout: 1000 }).withCustomer("acme-corp").messages.create(params);
    await off.meter.flush();

    expect(off.sent).toEqual([]);
  });
});
