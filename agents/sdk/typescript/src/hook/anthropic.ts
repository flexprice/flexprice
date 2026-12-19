import type { Core } from "../core.js";
import { providerFromBaseUrl } from "../detect/hosts.js";
import { type HookSettings, mergeSettings } from "../labels.js";
import { createAnthropicStreamReader, readAnthropicMessage } from "../readers/anthropic.js";
import type { CallInfo, Labels, ReadResult } from "../types.js";
import { watchStream } from "./stream.js";

/*
 * The hook for the @anthropic-ai/sdk client, through the client's own middleware.
 *
 * The client calls each function in its `middleware` list for every HTTP
 * request it makes, and reads the list on every request, so adding to it works
 * on a client that already exists. The client is described here by its shape:
 * this file never loads @anthropic-ai/sdk.
 */

/** The parts of the client's request options the hook reads. */
type RequestOptions = { method?: unknown; path?: unknown; body?: unknown; stream?: unknown };

/** What the client hands each middleware next to the request. */
type MiddlewareContext = {
  options?: RequestOptions;
  /** Parses a copy of the response. The response itself stays readable. */
  parse: (response: Response) => Promise<unknown>;
};

type Middleware = (
  request: unknown,
  next: (request: unknown) => Promise<Response>,
  ctx: MiddlewareContext,
) => Promise<Response>;

/** An @anthropic-ai/sdk client, as far as the hook needs to know it. */
export type AnthropicLikeClient = {
  baseURL?: unknown;
  messages: { create: unknown };
  middleware?: unknown;
  withOptions?: unknown;
};

/** What an event says about where its call went. */
type Destination = {
  provider: string;
  gateway: string | undefined;
};

/**
 * Marks a middleware function with the meter that added it. Shared through the
 * global symbol registry, so two copies of this package loaded side by side
 * still recognize each other's middleware.
 */
const METER = Symbol.for("flexprice.agent-sdk.meter");

type MeterMiddleware = Middleware & { [METER]: { core: Core; settings: HookSettings } };

export function isAnthropicClient(client: unknown): client is AnthropicLikeClient {
  if (typeof client !== "object" || client === null) return false;
  const messages = (client as { messages?: unknown }).messages;
  return (
    typeof messages === "object" &&
    messages !== null &&
    typeof (messages as { create?: unknown }).create === "function"
  );
}

/**
 * Installs the meter's middleware or updates its settings on this client.
 * Returns true when the client is metered by this meter afterwards.
 */
export function attachToAnthropic(client: AnthropicLikeClient, core: Core, settings: HookSettings): boolean {
  const list: unknown = client.middleware;
  if (!Array.isArray(list) || typeof client.withOptions !== "function") {
    core.report(
      new Error(
        "This Anthropic client has no middleware or withOptions(), so its calls are not metered. " +
          "Upgrade @anthropic-ai/sdk to 0.101.0 or newer.",
      ),
      "wrap",
    );
    return false;
  }

  const middlewares: unknown[] = list;
  const existing = middlewares.find(isMeterMiddleware);
  if (existing && existing[METER].core !== core) {
    core.report(new Error("This client is already metered by another meter, so it was not wrapped again."), "wrap");
    return false;
  }

  const merged = mergeSettings(existing?.[METER].settings, settings);
  const middleware = createMiddleware(core, merged);
  // withOptions() copies the list but shares its middleware functions.
  client.middleware = existing
    ? middlewares.map((entry) => (entry === existing ? middleware : entry))
    : [...middlewares, middleware];
  return true;
}

/**
 * A copy of a metered client, made with the client's own withOptions(), whose
 * middleware carries these settings merged over the client's.
 */
export function copyAnthropic(
  client: AnthropicLikeClient,
  core: Core,
  options: Record<string, unknown>,
  settings: HookSettings,
): AnthropicLikeClient {
  // The prototype's withOptions, since the instance's own one is the meter's override.
  const withOptions = (Object.getPrototypeOf(client) as { withOptions: (options: unknown) => AnthropicLikeClient })
    .withOptions;
  const copy = withOptions.call(client, options);
  // From the parent, since options with a middleware key replace the list the copy inherits.
  const parent = Array.isArray(client.middleware)
    ? (client.middleware as unknown[]).find((entry) => isMeterMiddleware(entry) && entry[METER].core === core)
    : undefined;
  attachToAnthropic(copy, core, mergeSettings(isMeterMiddleware(parent) ? parent[METER].settings : undefined, settings));
  return copy;
}

function createMiddleware(core: Core, settings: HookSettings): Middleware {
  const { clientLabels, provider, gateway, customerRefused } = settings;
  const middleware: Middleware = async (request, next, ctx) => {
    // The client's own call. What it throws belongs to the app, so it is not caught here.
    const response = await next(request);
    if (!response.ok || !isCreateMessage(ctx?.options)) return response;

    if (customerRefused) {
      core.report(
        new Error("A call went through withCustomer() with no usable customer id, so it was not metered."),
        "labels",
      );
      return response;
    }

    // From the URL this call went to, since the client's host can change after it was wrapped.
    const destination: Destination = { provider: provider ?? providerFromBaseUrl(urlOf(request)) ?? "unknown", gateway };
    try {
      return await observe(response, ctx, core, destination, clientLabels);
    } catch (error) {
      // Nothing above has touched the response's body, so it is handed back as it was.
      core.report(error, "reader");
      return response;
    }
  };

  Object.defineProperty(middleware, METER, { value: { core, settings } });
  return middleware;
}

/**
 * Meters one successful call. Returns the response the client should read: the
 * same one for a call that was not streamed, and a pass-through for a stream.
 */
async function observe(
  response: Response,
  ctx: MiddlewareContext,
  core: Core,
  destination: Destination,
  clientLabels: Partial<Labels>,
): Promise<Response> {
  // Read per call, so each call without a customer is reported.
  const labels = core.labelsForCall(clientLabels);
  if (!labels) return response;

  const options = ctx.options;
  const recordRead = (read: ReadResult, streamed: boolean) =>
    core.record({
      labels,
      info: callInfo(destination, read, options, streamed),
      usage: read.usage,
      raw: read.raw,
      sequence: 0,
      final: true,
      outcome: read.outcome,
      endedAt: new Date(),
    });

  if (options?.stream === true) {
    return watchStream(response, core, {
      reader: createAnthropicStreamReader(),
      name: "Anthropic",
      isFinal: (event) => event.type === "message_stop",
      onEnd: (read) => {
        if (read) recordRead(read, true);
      },
    });
  }

  // Waiting for the parsed copy means the event is queued before the app's await returns.
  const read = readAnthropicMessage(await ctx.parse(response));
  if (read) recordRead(read, false);
  else {
    core.report(
      new Error(
        "A message from Anthropic had no usage, so the call was not metered. Its response format may have changed.",
      ),
      "reader",
    );
  }
  return response;
}

function callInfo(
  destination: Destination,
  read: ReadResult,
  options: RequestOptions | undefined,
  streamed: boolean,
): CallInfo {
  return {
    provider: destination.provider,
    gateway: destination.gateway,
    api: "anthropic.messages",
    type: "chat",
    model: read.model,
    requestedModel: requestedModelOf(options?.body),
    responseId: read.responseId,
    streamed,
  };
}

/**
 * Both messages.create and beta.messages.create post to /v1/messages. Older
 * clients put ?beta=true in the path of the beta one, so the query is ignored.
 */
function isCreateMessage(options: RequestOptions | undefined): boolean {
  if (typeof options?.method !== "string" || typeof options.path !== "string") return false;
  return options.method.toLowerCase() === "post" && options.path.split("?")[0] === "/v1/messages";
}

function requestedModelOf(body: unknown): string | undefined {
  if (!isObject(body)) return undefined;
  return typeof body.model === "string" ? body.model : undefined;
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isMeterMiddleware(middleware: unknown): middleware is MeterMiddleware {
  return typeof middleware === "function" && METER in middleware;
}

/** The URL of a request the client is about to send. */
function urlOf(request: unknown): string | undefined {
  return isObject(request) && typeof request.url === "string" ? request.url : undefined;
}
