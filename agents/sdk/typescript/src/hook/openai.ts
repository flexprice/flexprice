import type { Core } from "../core.js";
import { providerFromBaseUrl } from "../detect/hosts.js";
import { type HookSettings, mergeSettings } from "../labels.js";
import {
  createChatStreamReader,
  createResponsesStreamReader,
  isResponseEnd,
  isUsageOnlyChunk,
  readChatCompletion,
  readResponse,
} from "../readers/openai.js";
import type { CallInfo, ReadResult } from "../types.js";
import { watchStream, withoutEvents } from "./stream.js";

/*
 * The hook for the openai client, through its fetch.
 *
 * The client sends every HTTP request through `client.fetch`, and withOptions()
 * hands it on to the copies it makes, so replacing it meters a client that
 * already exists. This file never loads openai.
 */

type Fetch = (input: string | URL | Request, init?: RequestInit) => Promise<Response>;

/** An openai client, as far as the hook needs to know it. */
export type OpenAILikeClient = {
  chat: { completions: { create: unknown } };
  fetch?: unknown;
  withOptions?: unknown;
  _options?: unknown;
};

/** A call in the OpenAI format, from either client that sends one. */
export type OpenAICall = {
  api: "openai.chat" | "openai.responses";
  requestedModel: string | undefined;
  /** True when the request asked for a stream. Undefined when the hook cannot see the request. */
  stream: boolean | undefined;
  /** The client's name, for problem messages. */
  client: string;
};

/** What a metered fetch carries. Copies share `refusing`. */
type MeterState = {
  core: Core;
  settings: HookSettings;
  /** The fetch it wraps. */
  base: Fetch;
  /** Origins that rejected the added usage flag. */
  refusing: Set<string>;
};

const REFUSED_FLAG_STATUSES: ReadonlySet<number> = new Set([400, 403, 422]);

/** Marks a fetch with its meter. Shared through the global symbol registry, like the Anthropic hook's. */
const METER = Symbol.for("flexprice.agent-sdk.openai-meter");

type MeteredFetch = Fetch & { [METER]: MeterState };

export function isOpenAIClient(client: unknown): client is OpenAILikeClient {
  if (typeof client !== "object" || client === null) return false;
  const chat = (client as { chat?: unknown }).chat;
  if (typeof chat !== "object" || chat === null) return false;
  const completions = (chat as { completions?: unknown }).completions;
  return (
    typeof completions === "object" &&
    completions !== null &&
    typeof (completions as { create?: unknown }).create === "function"
  );
}

/**
 * Puts the meter's fetch on this client, or updates its settings.
 * Returns true when the client is metered by this meter afterwards.
 */
export function attachToOpenAI(client: OpenAILikeClient, core: Core, settings: HookSettings): boolean {
  if (typeof client.fetch !== "function" || typeof client.withOptions !== "function") {
    core.report(
      new Error(
        "This OpenAI client has no fetch or withOptions(), so its calls are not metered. " +
          "Upgrade openai to 5.0.0 or newer.",
      ),
      "wrap",
    );
    return false;
  }
  if (isObject(client._options) && client._options.x509Transport != null) {
    core.report(
      new Error("This OpenAI client uses X.509 workload identity, which sends requests without its fetch, so its calls are not metered."),
      "wrap",
    );
    return false;
  }

  const existing = isMeteredFetch(client.fetch) ? client.fetch[METER] : undefined;
  if (existing && existing.core !== core) {
    core.report(new Error("This client is already metered by another meter, so it was not wrapped again."), "wrap");
    return false;
  }

  client.fetch = createMeteredFetch({
    core,
    settings: mergeSettings(existing?.settings, settings),
    base: existing?.base ?? (client.fetch as Fetch),
    refusing: existing?.refusing ?? new Set(),
  });
  return true;
}

/**
 * A copy of a metered client, made with the client's own withOptions(), whose
 * fetch carries these settings merged over the client's.
 */
export function copyOpenAI(
  client: OpenAILikeClient,
  core: Core,
  options: Record<string, unknown>,
  settings: HookSettings,
): OpenAILikeClient {
  // The prototype's withOptions, since the instance's own one is the meter's override.
  const withOptions = (Object.getPrototypeOf(client) as { withOptions: (options: unknown) => OpenAILikeClient })
    .withOptions;
  const parent = isMeteredFetch(client.fetch) && client.fetch[METER].core === core ? client.fetch[METER] : undefined;
  // A fetch the app passes to withOptions() is the one the copy sends through.
  const ownFetch = typeof options.fetch === "function" ? (options.fetch as Fetch) : undefined;

  const fetch = createMeteredFetch({
    core,
    settings: mergeSettings(parent?.settings, settings),
    base: ownFetch ?? parent?.base ?? (client.fetch as Fetch),
    refusing: parent?.refusing ?? new Set(),
  });
  return withOptions.call(client, { ...options, fetch });
}

function createMeteredFetch(state: MeterState): MeteredFetch {
  // Called with no `this`, as the client calls it: the native fetch of browsers, Workers and Deno requires that.
  const base = state.base;

  const metered = async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const url = urlOf(input);
    const api = apiOf(url, init?.method ?? (input instanceof Request ? input.method : undefined));
    if (!api) return base(input, init);

    const body = jsonBody(init?.body);
    const call: OpenAICall = {
      api,
      requestedModel: typeof body?.model === "string" ? body.model : undefined,
      stream: body?.stream === true,
      client: "OpenAI",
    };

    let response: Response;
    let addedFlag = false;
    if (body && shouldAskForUsage(api, body, init, url, state)) {
      response = await base(input, { ...init, body: JSON.stringify(withUsageFlag(body)) });
      addedFlag = true;

      if (await refusedUsageFlag(response)) {
        // The host may not accept the flag. The app's own request is sent as it was.
        await response.body?.cancel().catch(() => undefined);
        response = await base(input, init);
        addedFlag = false;
        if (response.ok) state.refusing.add(originOf(url));
      }
    } else {
      response = await base(input, init);
    }

    const observed = await observeOpenAI(response, call, state.core, state.settings, url);
    // The app did not ask for the usage chunk, so it does not see it.
    return addedFlag && isStreamed(observed, call) ? withoutEvents(observed, isUsageOnlyChunk) : observed;
  };

  Object.defineProperty(metered, METER, { value: state });
  return metered as MeteredFetch;
}

/**
 * Meters one call in the OpenAI format, once its response is in. Returns the
 * response the client should read: the same one for a call that was not
 * streamed, and a pass-through for a stream. Never throws.
 */
export async function observeOpenAI(
  response: Response,
  call: OpenAICall,
  core: Core,
  settings: HookSettings,
  url: string | undefined,
): Promise<Response> {
  if (!response.ok) return response;

  if (settings.customerRefused) {
    core.report(
      new Error("A call went through withCustomer() with no usable customer id, so it was not metered."),
      "labels",
    );
    return response;
  }

  // Read per call, so each call without a customer is reported.
  const labels = core.labelsForCall(settings.clientLabels);
  if (!labels) return response;

  const record = (read: ReadResult, streamed: boolean) =>
    core.record({
      labels,
      info: callInfo(call, settings, url, read, streamed),
      usage: read.usage,
      raw: read.raw,
      sequence: 0,
      final: true,
      outcome: read.outcome,
      endedAt: new Date(),
    });

  try {
    if (isStreamed(response, call)) {
      return watchStream(response, core, {
        reader: call.api === "openai.chat" ? createChatStreamReader() : createResponsesStreamReader(),
        name: call.client,
        isFinal: call.api === "openai.responses" ? isResponseEnd : () => false,
        onEnd: (read) => {
          if (read) record(read, true);
          else {
            core.report(
              new Error(
                `A stream from ${call.client} ended without usage, so the call was not metered. ` +
                  "Usage arrives only at the end of a stream, so a stream stopped early has none.",
              ),
              "reader",
            );
          }
        },
      });
    }

    // Waiting for the parsed copy means the event is queued before the app's await returns.
    const parsed: unknown = await response.clone().json();
    const read = call.api === "openai.chat" ? readChatCompletion(parsed) : readResponse(parsed);
    if (read) record(read, false);
    else core.report(new Error(`A response from ${call.client} had no usage, so the call was not metered.`), "reader");
    return response;
  } catch (error) {
    // Nothing above has touched the response's body, so it is handed back as it was.
    core.report(error, "reader");
    return response;
  }
}

function callInfo(
  call: OpenAICall,
  settings: HookSettings,
  url: string | undefined,
  read: ReadResult,
  streamed: boolean,
): CallInfo {
  return {
    // From the URL this call went to, since the client's host can change after it was wrapped.
    provider: settings.provider ?? providerFromBaseUrl(url) ?? "unknown",
    gateway: settings.gateway,
    api: call.api,
    type: "chat",
    model: read.model,
    requestedModel: call.requestedModel,
    responseId: read.responseId,
    streamed,
  };
}

/**
 * A chat stream carries usage only when the request asks for it. The flag is
 * added unless the app set it, the provider always sends usage, the body is
 * signed, or the host refused the flag before.
 */
function shouldAskForUsage(
  api: OpenAICall["api"],
  body: Record<string, unknown>,
  init: RequestInit | undefined,
  url: string | undefined,
  state: MeterState,
): boolean {
  if (api !== "openai.chat" || body.stream !== true) return false;
  if (isObject(body.stream_options) && body.stream_options.include_usage === true) return false;
  if ((state.settings.provider ?? providerFromBaseUrl(url)) === "openrouter") return false;
  if (hasSignedBody(init?.headers)) return false;
  return !state.refusing.has(originOf(url));
}

async function refusedUsageFlag(response: Response): Promise<boolean> {
  if (!REFUSED_FLAG_STATUSES.has(response.status)) return false;

  try {
    const body: unknown = await response.clone().json();
    if (!isObject(body) || !isObject(body.error)) return false;

    const { param, message } = body.error;
    const flag = /\b(?:stream_options|include_usage)\b/i;
    if (typeof param === "string" && flag.test(param)) return true;
    return (
      typeof message === "string" &&
      flag.test(message) &&
      /\b(?:unknown|unsupported|unrecognized|unexpected|invalid|not supported|not allowed)\b/i.test(message)
    );
  } catch {
    return false;
  }
}

/** True when the headers sign the body, as AWS SigV4 does, so changing the body would break the signature. */
function hasSignedBody(headers: RequestInit["headers"]): boolean {
  let read: Headers;
  try {
    read = new Headers(headers);
  } catch {
    return false;
  }
  return read.has("x-amz-content-sha256") || read.get("authorization")?.startsWith("AWS4-HMAC-SHA256") === true;
}

function withUsageFlag(body: Record<string, unknown>): Record<string, unknown> {
  const streamOptions = isObject(body.stream_options) ? body.stream_options : {};
  return { ...body, stream_options: { ...streamOptions, include_usage: true } };
}

/** The API a request calls, for the requests the hook meters. */
function apiOf(url: string | undefined, method: string | undefined): OpenAICall["api"] | undefined {
  if (method?.toUpperCase() !== "POST" || url === undefined) return undefined;

  let path: string;
  try {
    path = new URL(url).pathname.replace(/\/+$/, "");
  } catch {
    return undefined;
  }
  if (path.endsWith("/chat/completions")) return "openai.chat";
  if (path.endsWith("/responses")) return "openai.responses";
  return undefined;
}

function urlOf(input: string | URL | Request): string | undefined {
  if (typeof input === "string") return input;
  if (input instanceof URL) return input.href;
  return typeof input?.url === "string" ? input.url : undefined;
}

function originOf(url: string | undefined): string {
  try {
    return new URL(url ?? "").origin;
  } catch {
    return url ?? "";
  }
}

function jsonBody(body: unknown): Record<string, unknown> | undefined {
  if (typeof body !== "string") return undefined;
  try {
    const parsed: unknown = JSON.parse(body);
    return isObject(parsed) ? parsed : undefined;
  } catch {
    return undefined;
  }
}

/** True for a streamed answer: labelled as one, or asked for and not labelled as JSON. */
function isStreamed(response: Response, call: OpenAICall): boolean {
  const contentType = response.headers.get("content-type") ?? "";
  if (contentType.includes("text/event-stream")) return true;
  return call.stream === true && !contentType.includes("application/json");
}

function isMeteredFetch(fetch: unknown): fetch is MeteredFetch {
  return typeof fetch === "function" && METER in fetch;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
