import OpenAI from "openai";
import { describe, expect, it, vi } from "vitest";
import { createAgentMeter } from "../../src/meter.js";
import {
  CHAT_USAGE,
  type OpenAIStep,
  chatCompletion,
  fakeOpenAI,
  openAIResponse,
  responseStreamEvents,
} from "../helpers/fake-openai.js";
import { UUID_PATTERN, rawProperties, scriptedSend } from "../helpers/scripted-send.js";

const chatParams = {
  model: "gpt-5",
  messages: [{ role: "user" as const, content: "Hi" }],
};

function setup(steps: OpenAIStep[], options: { maxRetries?: number; baseURL?: string } = {}) {
  const fake = fakeOpenAI(steps);
  const scripted = scriptedSend();
  const onError = vi.fn();
  const meter = createAgentMeter({ sendEvents: scripted.send, onError });
  const client = new OpenAI({
    apiKey: "sk-test",
    fetch: fake.fetch,
    maxRetries: options.maxRetries ?? 0,
    ...(options.baseURL ? { baseURL: options.baseURL } : {}),
  });
  return { meter, client, onError, sent: scripted.sent, fake };
}

/** Reads a stream to the end, the way an app's for await loop does. */
async function readAll<T>(stream: AsyncIterable<T>): Promise<T[]> {
  const items: T[] = [];
  for await (const item of stream) items.push(item);
  return items;
}

describe("wrapping the OpenAI client", () => {
  it("meters a chat call and gives the app the same completion", async () => {
    const { meter, client, sent } = setup([{ json: chatCompletion() }, { json: chatCompletion() }]);
    const unwrapped = await client.chat.completions.create(chatParams);

    const gpt = meter.wrap(client);
    const completion = await gpt.withCustomer("cust_42").chat.completions.create(chatParams);
    await meter.flush();

    expect(completion).toEqual(unwrapped);
    expect(sent.flat()).toHaveLength(1);
    expect(sent[0]?.[0]).toMatchObject({
      event_id: expect.stringMatching(UUID_PATTERN) as unknown,
      external_customer_id: "cust_42",
      properties: {
        provider: "openai",
        api: "openai.chat",
        model: "gpt-5-2026-08-07",
        requested_model: "gpt-5",
        response_id: "chatcmpl-01",
        streamed: "false",
        outcome: "completed",
        input_tokens: "800",
        cache_read_tokens: "200",
        output_tokens: "50",
      },
    });
    expect(rawProperties(sent[0]?.[0])).toMatchObject({
      raw_prompt_tokens: "1000",
      raw_prompt_tokens_details_cached_tokens: "200",
      raw_completion_tokens_details_reasoning_tokens: "20",
    });
  });

  it("meters a Responses API call", async () => {
    const { meter, client, sent } = setup([{ json: openAIResponse() }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const response = await gpt.responses.create({ model: "gpt-5", input: "Hi" });
    await meter.flush();

    expect(response.output_text).toBe("Hello");
    expect(sent.flat()).toMatchObject([
      {
        properties: {
          api: "openai.responses",
          response_id: "resp_01",
          streamed: "false",
          input_tokens: "800",
          cache_read_tokens: "200",
          output_tokens: "50",
        },
      },
    ]);
  });

  it("returns the same client object", () => {
    const { meter, client } = setup([]);

    expect(meter.wrap(client)).toBe(client);
  });

  it("does not meter a call with no customer, and reports it", async () => {
    const { meter, client, onError, sent } = setup([{ json: chatCompletion() }]);

    await meter.wrap(client).chat.completions.create(chatParams);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "labels");
  });

  it("passes the client's own errors through and meters nothing", async () => {
    const { meter, client, onError, sent } = setup([{ status: 401 }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await expect(gpt.chat.completions.create(chatParams)).rejects.toBeInstanceOf(OpenAI.AuthenticationError);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).not.toHaveBeenCalled();
  });

  it("counts a retried call once", async () => {
    const { meter, client, sent, fake } = setup(
      [{ status: 429, headers: { "retry-after-ms": "1" } }, { json: chatCompletion() }],
      { maxRetries: 1 },
    );
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await gpt.chat.completions.create(chatParams);
    await meter.flush();

    expect(fake.requests).toHaveLength(2);
    expect(sent.flat()).toHaveLength(1);
  });

  it("leaves calls that are not chat or responses alone", async () => {
    const { meter, client, onError, sent } = setup([
      { json: { object: "list", data: [{ object: "embedding", index: 0, embedding: [0.1] }], model: "e", usage: { prompt_tokens: 2, total_tokens: 2 } } },
    ]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await gpt.embeddings.create({ model: "text-embedding-3-small", input: "Hi" });
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).not.toHaveBeenCalled();
  });

  it("calls the client's fetch with no this, as browsers, Workers and Deno require of the native fetch", async () => {
    const fake = fakeOpenAI([{ json: chatCompletion() }]);
    const meter = createAgentMeter({ sendEvents: scriptedSend().send, onError: vi.fn() });
    const strictFetch = function (this: unknown, input: string | URL | Request, init?: RequestInit) {
      if (this !== undefined) throw new TypeError("Illegal invocation");
      return fake.fetch(input, init);
    };
    const gpt = meter.wrap(new OpenAI({ apiKey: "sk-test", fetch: strictFetch, maxRetries: 0 }), { customerId: "c" });

    await expect(gpt.chat.completions.create(chatParams)).resolves.toMatchObject({ id: "chatcmpl-01" });
  });

  it("reports a client that sends through X.509 workload identity, which bypasses its fetch", () => {
    const { meter, client, onError } = setup([]);
    const internal = client as unknown as { _options: Record<string, unknown> };
    internal._options = { ...internal._options, x509Transport: {} };

    meter.wrap(client, { customerId: "cust_42" });

    expect(onError).toHaveBeenCalledWith(expect.any(Error), "wrap");
    const [error] = onError.mock.calls[0] as [Error];
    expect(error.message).toContain("X.509");
  });
});

describe("streamed chat calls on the OpenAI client", () => {
  it("asks for usage, hides the usage chunk, and gives the app the chunks it would get without the meter", async () => {
    const plain = fakeOpenAI([{ chat: {} }]);
    const unwrapped = new OpenAI({ apiKey: "sk-test", fetch: plain.fetch, maxRetries: 0 });
    const expected = await readAll(await unwrapped.chat.completions.create({ ...chatParams, stream: true }));
    const { meter, client, sent, fake } = setup([{ chat: {} }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const seen = await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(fake.requests[0]).toMatchObject({ stream: true, stream_options: { include_usage: true } });
    // With the flag on, OpenAI puts usage: null on the other chunks.
    expect(seen.map(({ usage, ...rest }) => (usage === null ? rest : { usage, ...rest }))).toEqual(expected);
    expect(seen.every((chunk) => chunk.choices.length > 0)).toBe(true);
    expect(sent.flat()).toMatchObject([
      {
        properties: {
          api: "openai.chat",
          streamed: "true",
          outcome: "completed",
          input_tokens: "800",
          cache_read_tokens: "200",
          output_tokens: "50",
        },
      },
    ]);
  });

  it("keeps the app's own include_usage, and still gives it the usage chunk", async () => {
    const { meter, client, sent, fake } = setup([{ chat: {} }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });
    const params = { ...chatParams, stream: true as const, stream_options: { include_usage: true } };

    const seen = await readAll(await gpt.chat.completions.create(params));
    await meter.flush();

    expect(fake.requests[0]).toEqual({ ...params });
    expect(seen.at(-1)).toMatchObject({ choices: [], usage: CHAT_USAGE });
    expect(sent.flat()).toHaveLength(1);
  });

  it("meters the chat.completions.stream() helper once", async () => {
    const { meter, client, sent } = setup([{ chat: {} }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const completion = await gpt.chat.completions.stream(chatParams).finalChatCompletion();
    await meter.flush();

    expect(completion.choices[0]?.message.content).toBe("Hello");
    expect(sent.flat()).toHaveLength(1);
  });

  it("sends the app's own request again when the host refuses the flag, and stops adding it there", async () => {
    const { meter, client, onError, sent, fake } = setup([
      { status: 400, error: { message: "Unsupported parameter: stream_options.include_usage" } },
      { chat: {} },
      { chat: {} },
    ]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const first = await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
    const second = await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(fake.requests[0]).toMatchObject({ stream_options: { include_usage: true } });
    expect(fake.requests[1]).toEqual({ ...chatParams, stream: true });
    expect(fake.requests[2]).toEqual({ ...chatParams, stream: true });
    expect(first.map((chunk) => chunk.choices[0]?.delta.content)).toEqual(["", "Hello", undefined]);
    expect(second).toEqual(first);
    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "reader");
  });

  it.each([403, 422])(
    "sends the app's own request again when the host answers %s and names the rejected flag",
    async (status) => {
      const { meter, client, sent, fake } = setup([
        { status, error: { message: "Invalid request parameter", param: "stream_options" } },
        { chat: {} },
      ]);
      const gpt = meter.wrap(client, { customerId: "cust_42" });

      const chunks = await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
      await meter.flush();

      expect(fake.requests[1]).toEqual({ ...chatParams, stream: true });
      expect(chunks.map((chunk) => chunk.choices[0]?.delta.content)).toEqual(["", "Hello", undefined]);
      expect(sent).toEqual([]);
    },
  );

  it.each([400, 403, 422])("does not retry an unrelated %s error", async (status) => {
    const { meter, client, fake } = setup([{ status, error: { message: "Invalid API key", param: "api_key" } }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await expect(gpt.chat.completions.create({ ...chatParams, stream: true })).rejects.toBeInstanceOf(
      OpenAI.APIError,
    );
    expect(fake.requests).toHaveLength(1);
  });

  it.each([
    ["an x-amz-content-sha256 header", { "x-amz-content-sha256": "abc123" }],
    ["an AWS SigV4 Authorization header", { Authorization: "AWS4-HMAC-SHA256 Credential=x" }],
  ])("does not touch a request whose body is signed, as with %s", async (_case, defaultHeaders) => {
    const fake = fakeOpenAI([{ chat: {} }]);
    const meter = createAgentMeter({ sendEvents: scriptedSend().send, onError: vi.fn() });
    const client = new OpenAI({ apiKey: "sk-test", fetch: fake.fetch, maxRetries: 0, defaultHeaders });
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));

    expect(fake.requests[0]).toEqual({ ...chatParams, stream: true });
  });

  it("knows a stream by the request when the host labels it with another content-type", async () => {
    const { meter, client, onError, sent } = setup([{ chat: { contentType: "text/plain" } }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const chunks = await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(chunks.every((chunk) => chunk.choices.length > 0)).toBe(true);
    expect(sent.flat()).toMatchObject([{ properties: { streamed: "true", input_tokens: "800" } }]);
    expect(onError).not.toHaveBeenCalled();
  });

  it("does not add the flag when the app names the provider as OpenRouter, which always sends usage", async () => {
    const usage = { ...CHAT_USAGE, cost: 0.00042 };
    const { meter, client, sent, fake } = setup([{ chat: { alwaysUsage: true, usage } }], {
      baseURL: "https://llm-proxy.example.com/v1",
    });
    const router = meter.wrap(client, { customerId: "cust_42", provider: "openrouter" });

    const seen = await readAll(await router.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(fake.requests[0]).toEqual({ ...chatParams, stream: true });
    expect(seen.at(-1)).toMatchObject({ choices: [], usage });
    expect(sent.flat()).toMatchObject([{ properties: { provider: "openrouter", cost_usd: "0.00042" } }]);
  });

  it("gives the app its own error when the request fails without the flag too, and keeps adding the flag", async () => {
    const { meter, client, sent, fake } = setup([
      { status: 400, error: { message: "Unknown field stream_options" } },
      { status: 400 },
      { chat: {} },
    ]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    await expect(gpt.chat.completions.create({ ...chatParams, stream: true })).rejects.toBeInstanceOf(
      OpenAI.BadRequestError,
    );
    await readAll(await gpt.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(fake.requests[1]).toEqual({ ...chatParams, stream: true });
    expect(fake.requests[2]).toMatchObject({ stream_options: { include_usage: true } });
    expect(sent.flat()).toHaveLength(1);
  });

  it("cancels a stream the app stops reading, and reports that it had no usage", async () => {
    const { meter, client, onError, sent, fake } = setup([{ chat: { holdAfter: 2 } }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const stream = await gpt.chat.completions.create({ ...chatParams, stream: true });
    for await (const chunk of stream) {
      if (chunk.choices[0]?.delta.content === "Hello") break;
    }
    await meter.flush();

    expect(fake.cancelledStreams).toBe(1);
    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "reader");
  });

  it("does not add the flag on OpenRouter, which always sends usage, and reads its cost", async () => {
    const usage = { ...CHAT_USAGE, cost: 0.00042 };
    const { meter, client, sent, fake } = setup([{ chat: { alwaysUsage: true, usage } }], {
      baseURL: "https://openrouter.ai/api/v1",
    });
    const router = meter.wrap(client, { customerId: "cust_42" });

    const seen = await readAll(await router.chat.completions.create({ ...chatParams, stream: true }));
    await meter.flush();

    expect(fake.requests[0]).toEqual({ ...chatParams, stream: true });
    expect(seen.at(-1)).toMatchObject({ choices: [], usage });
    expect(sent.flat()).toMatchObject([
      { properties: { provider: "openrouter", cost_usd: "0.00042", input_tokens: "800", output_tokens: "50" } },
    ]);
  });
});

describe("streamed Responses calls on the OpenAI client", () => {
  it("meters a streamed response without changing the request", async () => {
    const { meter, client, sent, fake } = setup([{ events: responseStreamEvents() }]);
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    const events = await readAll(await gpt.responses.create({ model: "gpt-5", input: "Hi", stream: true }));
    await meter.flush();

    expect(events.map((event) => event.type)).toEqual([
      "response.created",
      "response.output_text.delta",
      "response.completed",
    ]);
    expect(fake.requests[0]).toEqual({ model: "gpt-5", input: "Hi", stream: true });
    expect(sent.flat()).toMatchObject([
      { properties: { api: "openai.responses", streamed: "true", outcome: "completed", input_tokens: "800" } },
    ]);
  });
});

describe("withCustomer, withAgent, withTags and withOptions on the OpenAI client", () => {
  it("bills a chained copy to its labels, and keeps the original's", async () => {
    const { meter, client, sent } = setup([{ json: chatCompletion() }, { json: chatCompletion() }]);
    const gpt = meter.wrap(client, { customerId: "cust_original", tags: { team: "core" } });

    const copy = gpt.withCustomer("acme-corp").withAgent("support-bot").withTags({ region: "eu" });
    await copy.chat.completions.create(chatParams);
    await gpt.chat.completions.create(chatParams);
    await meter.flush();

    expect(copy).toBeInstanceOf(OpenAI);
    expect(copy).not.toBe(gpt);
    expect(sent.flat()).toMatchObject([
      { external_customer_id: "acme-corp", properties: { agent_id: "support-bot", team: "core", region: "eu" } },
      { external_customer_id: "cust_original", properties: { team: "core" } },
    ]);
    expect(sent.flat()[1]?.properties).not.toHaveProperty("region");
  });

  it("keeps metering and the labels on a withOptions copy", async () => {
    const { meter, client, sent } = setup([{ json: chatCompletion() }]);
    const gpt = meter.wrap(client);

    await gpt.withCustomer("acme-corp").withOptions({ timeout: 30_000 }).withAgent("a").chat.completions.create(chatParams);
    await meter.flush();

    expect(sent.flat()).toMatchObject([{ external_customer_id: "acme-corp", properties: { agent_id: "a" } }]);
  });

  it("never bills a fallback customer when withCustomer gets an empty id", async () => {
    const { meter, client, onError, sent } = setup([{ json: chatCompletion() }]);
    const gpt = meter.wrap(client, { customerId: "cust_original" });

    await gpt.withCustomer("").chat.completions.create(chatParams);
    await meter.flush();

    expect(sent).toEqual([]);
    expect(onError).toHaveBeenCalledWith(expect.any(Error), "labels");
  });

  it("is not metered twice when a second meter wraps it", async () => {
    const { meter, client, sent } = setup([{ json: chatCompletion() }]);
    const other = createAgentMeter({ sendEvents: scriptedSend().send, onError: vi.fn() });
    const gpt = meter.wrap(client, { customerId: "cust_42" });

    other.wrap(gpt, { customerId: "cust_other" });
    await gpt.chat.completions.create(chatParams);
    await meter.flush();

    expect(sent.flat().map((event) => event.external_customer_id)).toEqual(["cust_42"]);
  });
});
