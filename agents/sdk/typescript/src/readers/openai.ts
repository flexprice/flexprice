import type { StreamReader } from "../hook/stream.js";
import type { Outcome, ReadResult, Usage } from "../types.js";

/*
 * Reads what OpenAI's Chat Completions and Responses APIs report about a call.
 * OpenRouter answers in the same formats, and adds its cost and cache writes.
 *
 * OpenAI counts cached tokens inside the input, so they are taken out of it:
 * each token then sits in exactly one count. Reasoning tokens are already part
 * of the output.
 */

/** Turns a Chat Completions usage block into our counts. */
function usageFromChat(usage: Record<string, unknown>): Usage {
  const details = isObject(usage.prompt_tokens_details) ? usage.prompt_tokens_details : {};
  const cacheReadTokens = count(details.cached_tokens);
  const cacheWriteTokens = count(details.cache_write_tokens);

  return {
    inputTokens: without(count(usage.prompt_tokens), cacheReadTokens, cacheWriteTokens),
    cacheReadTokens,
    cacheWriteTokens,
    outputTokens: count(usage.completion_tokens),
    costUsd: costOf(usage.cost),
  };
}

/** Turns a Responses usage block into our counts. */
function usageFromResponse(usage: Record<string, unknown>): Usage {
  const details = isObject(usage.input_tokens_details) ? usage.input_tokens_details : {};
  const cacheReadTokens = count(details.cached_tokens);
  const cacheWriteTokens = count(details.cache_write_tokens);

  return {
    inputTokens: without(count(usage.input_tokens), cacheReadTokens, cacheWriteTokens),
    cacheReadTokens,
    cacheWriteTokens,
    outputTokens: count(usage.output_tokens),
    costUsd: costOf(usage.cost),
  };
}

/** Reads a complete chat completion. Undefined when it carries no usage block. */
export function readChatCompletion(completion: unknown): ReadResult | undefined {
  if (!isObject(completion) || !isObject(completion.usage)) return undefined;

  return {
    usage: usageFromChat(completion.usage),
    raw: { ...completion.usage },
    model: text(completion.model),
    responseId: text(completion.id),
    outcome: outcomeFromFinishReason(firstFinishReason(completion.choices)),
  };
}

/** Reads a complete response. Undefined when it carries no usage block yet. */
export function readResponse(response: unknown): ReadResult | undefined {
  if (!isObject(response) || !isObject(response.usage)) return undefined;

  return {
    usage: usageFromResponse(response.usage),
    raw: { ...response.usage },
    model: text(response.model),
    responseId: text(response.id),
    outcome: outcomeFromResponse(response),
  };
}

/**
 * Reads the chunks of one chat stream. Usage arrives once, in the last chunk,
 * and only when the request asked for it with stream_options.include_usage.
 */
export function createChatStreamReader(): StreamReader {
  let usage: Record<string, unknown> | undefined;
  let model: string | undefined;
  let responseId: string | undefined;
  let finishReason: unknown;
  let sawError = false;

  return {
    onEvent(chunk) {
      if (!isObject(chunk)) return;

      if (chunk.error !== undefined && chunk.error !== null) sawError = true;
      model = text(chunk.model) ?? model;
      responseId = text(chunk.id) ?? responseId;
      finishReason = firstFinishReason(chunk.choices) ?? finishReason;
      if (isObject(chunk.usage)) usage = chunk.usage;
    },

    finish(failed) {
      if (!usage) return undefined;

      let outcome: Outcome;
      if (failed || sawError) outcome = "error";
      else if (finishReason !== undefined) outcome = outcomeFromFinishReason(finishReason);
      else outcome = "cut_short";

      return { usage: usageFromChat(usage), raw: { ...usage }, model, responseId, outcome };
    },
  };
}

/** Reads the events of one Responses stream. The usage arrives in the event that ends it. */
export function createResponsesStreamReader(): StreamReader {
  let final: Record<string, unknown> | undefined;
  let sawError = false;

  return {
    onEvent(event) {
      if (!isObject(event)) return;

      if (event.type === "error") sawError = true;
      if (isResponseEnd(event) && isObject(event.response)) final = event.response;
    },

    finish(failed) {
      const read = readResponse(final);
      if (!read) return undefined;
      return failed || sawError ? { ...read, outcome: "error" } : read;
    },
  };
}

/** True for the chunk OpenAI adds when a stream asks for usage: no choices, only the usage. */
export function isUsageOnlyChunk(chunk: unknown): boolean {
  return isObject(chunk) && Array.isArray(chunk.choices) && chunk.choices.length === 0 && isObject(chunk.usage);
}

/** True for the event that ends a Responses stream. */
export function isResponseEnd(event: Record<string, unknown>): boolean {
  return event.type === "response.completed" || event.type === "response.incomplete" || event.type === "response.failed";
}

/** How a chat call ended, from its finish reason. */
function outcomeFromFinishReason(finishReason: unknown): Outcome {
  switch (finishReason) {
    case "length":
      return "max_tokens";
    case "content_filter":
      return "refused";
    case "error":
      return "error";
    default:
      // stop, tool_calls, function_call, and any reason added later: the model finished.
      return "completed";
  }
}

/** How a response ended, from its status. */
function outcomeFromResponse(response: Record<string, unknown>): Outcome {
  if (response.status === "failed") return "error";

  const reason = isObject(response.incomplete_details) ? response.incomplete_details.reason : undefined;
  if (reason === "max_output_tokens") return "max_tokens";
  if (reason === "content_filter") return "refused";
  return "completed";
}

/** The first finish reason any choice states. */
function firstFinishReason(choices: unknown): unknown {
  if (!Array.isArray(choices)) return undefined;

  for (const choice of choices) {
    if (isObject(choice) && choice.finish_reason !== undefined && choice.finish_reason !== null) {
      return choice.finish_reason;
    }
  }
  return undefined;
}

/** `total` less the parts counted inside it. Undefined when the total was not reported. */
function without(total: number | undefined, ...parts: (number | undefined)[]): number | undefined {
  if (total === undefined) return undefined;

  let rest = total;
  for (const part of parts) rest -= part ?? 0;
  return rest;
}

/**
 * The cost as plain decimal text, as FlexPrice meters add it up. JavaScript
 * writes small numbers such as 1.2e-7 with an exponent, so those are spelled out.
 */
function costOf(value: unknown): string | undefined {
  if (value === undefined || value === null) return undefined;
  if (typeof value === "string") return value;
  // Anything else is passed on as written, so the event builder reports it.
  if (typeof value !== "number") return JSON.stringify(value);

  const written = String(value);
  const exponent = /^(\d)(?:\.(\d+))?e-(\d+)$/.exec(written);
  if (!exponent) return written;

  const [, lead = "", rest = "", power = "0"] = exponent;
  return `0.${"0".repeat(Number(power) - 1)}${lead}${rest}`;
}

/**
 * A count as the provider sent it. A missing one is undefined. Anything that is
 * not a number becomes NaN, so the event builder reports it instead of it being
 * dropped in silence.
 */
function count(value: unknown): number | undefined {
  if (value === undefined || value === null) return undefined;
  return typeof value === "number" ? value : Number.NaN;
}

function text(value: unknown): string | undefined {
  return typeof value === "string" && value !== "" ? value : undefined;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
