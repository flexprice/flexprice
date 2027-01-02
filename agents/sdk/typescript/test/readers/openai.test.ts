import { describe, expect, it } from "vitest";
import {
  createChatStreamReader,
  createResponsesStreamReader,
  isResponseEnd,
  isUsageOnlyChunk,
  readChatCompletion,
  readResponse,
} from "../../src/readers/openai.js";

const chatUsage = {
  prompt_tokens: 1000,
  completion_tokens: 50,
  total_tokens: 1050,
  prompt_tokens_details: { cached_tokens: 200, audio_tokens: 0 },
  completion_tokens_details: { reasoning_tokens: 20 },
};

function chatCompletion(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "chatcmpl-01",
    object: "chat.completion",
    model: "gpt-5-2026-08-07",
    choices: [{ index: 0, message: { role: "assistant", content: "Hello" }, finish_reason: "stop" }],
    usage: chatUsage,
    ...overrides,
  };
}

const responseUsage = {
  input_tokens: 1000,
  input_tokens_details: { cached_tokens: 200 },
  output_tokens: 50,
  output_tokens_details: { reasoning_tokens: 20 },
  total_tokens: 1050,
};

function openAIResponse(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "resp_01",
    object: "response",
    model: "gpt-5-2026-08-07",
    status: "completed",
    incomplete_details: null,
    usage: responseUsage,
    ...overrides,
  };
}

describe("readChatCompletion", () => {
  it("takes cached tokens out of the input, so no token is counted twice", () => {
    expect(readChatCompletion(chatCompletion())).toStrictEqual({
      usage: { inputTokens: 800, cacheReadTokens: 200, cacheWriteTokens: undefined, outputTokens: 50, costUsd: undefined },
      raw: chatUsage,
      model: "gpt-5-2026-08-07",
      responseId: "chatcmpl-01",
      outcome: "completed",
    });
  });

  it("reads OpenRouter's cache writes and cost", () => {
    const usage = {
      prompt_tokens: 1000,
      completion_tokens: 50,
      prompt_tokens_details: { cached_tokens: 200, cache_write_tokens: 100 },
      cost: 0.0000012,
    };

    expect(readChatCompletion(chatCompletion({ usage }))?.usage).toStrictEqual({
      inputTokens: 700,
      cacheReadTokens: 200,
      cacheWriteTokens: 100,
      outputTokens: 50,
      costUsd: "0.0000012",
    });
  });

  it.each([
    [0.000000123, "0.000000123"],
    [0.0123, "0.0123"],
    [2, "2"],
  ])("writes the cost %s as plain decimal text", (cost, text) => {
    const usage = { prompt_tokens: 10, completion_tokens: 5, cost };

    expect(readChatCompletion(chatCompletion({ usage }))?.usage.costUsd).toBe(text);
  });

  it.each([
    ["length", "max_tokens"],
    ["content_filter", "refused"],
    ["error", "error"],
    ["tool_calls", "completed"],
    ["stop", "completed"],
  ])("gives the finish reason %s the outcome %s", (finishReason, outcome) => {
    const completion = chatCompletion({ choices: [{ index: 0, message: {}, finish_reason: finishReason }] });

    expect(readChatCompletion(completion)?.outcome).toBe(outcome);
  });

  it("is undefined for a completion with no usage", () => {
    expect(readChatCompletion(chatCompletion({ usage: undefined }))).toBeUndefined();
    expect(readChatCompletion("not json")).toBeUndefined();
  });
});

describe("readResponse", () => {
  it("takes cached tokens out of the input", () => {
    expect(readResponse(openAIResponse())).toStrictEqual({
      usage: { inputTokens: 800, cacheReadTokens: 200, cacheWriteTokens: undefined, outputTokens: 50, costUsd: undefined },
      raw: responseUsage,
      model: "gpt-5-2026-08-07",
      responseId: "resp_01",
      outcome: "completed",
    });
  });

  it.each([
    [{ status: "incomplete", incomplete_details: { reason: "max_output_tokens" } }, "max_tokens"],
    [{ status: "incomplete", incomplete_details: { reason: "content_filter" } }, "refused"],
    [{ status: "failed" }, "error"],
    [{ status: "completed" }, "completed"],
  ])("gives %o the outcome %s", (fields, outcome) => {
    expect(readResponse(openAIResponse(fields))?.outcome).toBe(outcome);
  });

  it("is undefined for a response with no usage yet, such as one queued in the background", () => {
    expect(readResponse(openAIResponse({ status: "queued", usage: null }))).toBeUndefined();
  });
});

describe("createChatStreamReader", () => {
  const chunk = (fields: Record<string, unknown>) => ({
    id: "chatcmpl-01",
    object: "chat.completion.chunk",
    model: "gpt-5-2026-08-07",
    ...fields,
  });

  it("takes the usage from the last chunk", () => {
    const reader = createChatStreamReader();
    reader.onEvent(chunk({ choices: [{ index: 0, delta: { content: "Hel" }, finish_reason: null }], usage: null }));
    reader.onEvent(chunk({ choices: [{ index: 0, delta: {}, finish_reason: "length" }], usage: null }));
    reader.onEvent(chunk({ choices: [], usage: chatUsage }));

    expect(reader.finish(false)).toStrictEqual({
      usage: { inputTokens: 800, cacheReadTokens: 200, cacheWriteTokens: undefined, outputTokens: 50, costUsd: undefined },
      raw: chatUsage,
      model: "gpt-5-2026-08-07",
      responseId: "chatcmpl-01",
      outcome: "max_tokens",
    });
  });

  it("is undefined when no usage arrived, as in a stream stopped early", () => {
    const reader = createChatStreamReader();
    reader.onEvent(chunk({ choices: [{ index: 0, delta: { content: "Hel" }, finish_reason: null }] }));

    expect(reader.finish(false)).toBeUndefined();
  });

  it("marks a stream that failed, or carried an error, as error", () => {
    const failed = createChatStreamReader();
    failed.onEvent(chunk({ choices: [], usage: chatUsage }));
    const carried = createChatStreamReader();
    carried.onEvent(chunk({ choices: [], usage: chatUsage }));
    carried.onEvent({ error: { message: "upstream failed" } });

    expect(failed.finish(true)?.outcome).toBe("error");
    expect(carried.finish(false)?.outcome).toBe("error");
  });

  it("marks usage with no finish reason as cut_short", () => {
    const reader = createChatStreamReader();
    reader.onEvent(chunk({ choices: [], usage: chatUsage }));

    expect(reader.finish(false)?.outcome).toBe("cut_short");
  });
});

describe("createResponsesStreamReader", () => {
  it("takes the usage from response.completed", () => {
    const reader = createResponsesStreamReader();
    reader.onEvent({ type: "response.created", response: openAIResponse({ status: "in_progress", usage: null }) });
    reader.onEvent({ type: "response.output_text.delta", delta: "Hel" });
    reader.onEvent({ type: "response.completed", response: openAIResponse() });

    expect(reader.finish(false)).toMatchObject({
      usage: { inputTokens: 800, cacheReadTokens: 200, outputTokens: 50 },
      model: "gpt-5-2026-08-07",
      responseId: "resp_01",
      outcome: "completed",
    });
  });

  it("reads response.incomplete and response.failed", () => {
    const incomplete = createResponsesStreamReader();
    incomplete.onEvent({
      type: "response.incomplete",
      response: openAIResponse({ status: "incomplete", incomplete_details: { reason: "max_output_tokens" } }),
    });
    const failed = createResponsesStreamReader();
    failed.onEvent({ type: "response.failed", response: openAIResponse({ status: "failed" }) });

    expect(incomplete.finish(false)?.outcome).toBe("max_tokens");
    expect(failed.finish(false)?.outcome).toBe("error");
  });

  it("is undefined when the stream ended before the response did", () => {
    const reader = createResponsesStreamReader();
    reader.onEvent({ type: "response.created", response: openAIResponse({ status: "in_progress", usage: null }) });

    expect(reader.finish(false)).toBeUndefined();
  });
});

describe("isUsageOnlyChunk and isResponseEnd", () => {
  it("knows the chunk OpenAI adds for include_usage", () => {
    expect(isUsageOnlyChunk({ choices: [], usage: chatUsage })).toBe(true);
    expect(isUsageOnlyChunk({ choices: [], usage: null })).toBe(false);
    expect(isUsageOnlyChunk({ choices: [{ index: 0, delta: {} }], usage: chatUsage })).toBe(false);
  });

  it("knows the events that end a response", () => {
    for (const type of ["response.completed", "response.incomplete", "response.failed"]) {
      expect(isResponseEnd({ type })).toBe(true);
    }
    expect(isResponseEnd({ type: "response.output_text.delta" })).toBe(false);
  });
});
