import type { OnError } from "./errors.js";
import { EVENT_NAME } from "./event/schema.js";
import { MAX_TIMER_MS, QUEUE_DEFAULTS } from "./pipeline/queue.js";
import { type SendEvents, createHttpSender } from "./pipeline/sender.js";
import type { Labels } from "./types.js";

/** How long one request to FlexPrice may take, by default. */
export const REQUEST_TIMEOUT_MS = 10_000;

const BASE_URL_EXAMPLE = "https://us.api.flexprice.io/v1";

export type AgentMeterConfig = {
  /** Your FlexPrice API key. Defaults to FLEXPRICE_API_KEY. Required unless sendEvents is given. */
  apiKey?: string;
  /** Your region's API URL, ending in /v1. Defaults to FLEXPRICE_BASE_URL. Required unless sendEvents is given. */
  baseUrl?: string;
  /** Sends a batch of events, in place of the built-in sender. */
  sendEvents?: SendEvents;
  /** Labels for every call. */
  defaults?: Partial<Labels>;
  /** Called for every metering problem. Without it, the first problem of each kind is logged. */
  onError?: OnError;
  /** Send what is waiting at least this often, in milliseconds. Default 1000. */
  flushIntervalMs?: number;
  /** Send at once when this many events wait. Default 100. */
  flushAt?: number;
  /** The most events held in memory. Default 10,000. */
  maxQueueSize?: number;
  /** How long one request to FlexPrice may take, in milliseconds. Default 10,000. */
  requestTimeoutMs?: number;
  /** The event name. Change it only if the app already sends its own events under model.usage. */
  eventName?: string;
  /** false turns metering off: wrap() returns the client untouched. Default true. */
  enabled?: boolean;
  /** Logs each event as it is built. Default false. */
  debug?: boolean;
};

/**
 * The options after they were checked and filled in.
 *
 * It holds no API key: the key lives only inside `send`, so logging or
 * printing this object can never leak it.
 */
export type ResolvedConfig = {
  send: SendEvents;
  defaults: Partial<Labels> | undefined;
  onError: OnError | undefined;
  flushIntervalMs: number;
  flushAt: number;
  maxQueueSize: number;
  eventName: string;
  enabled: boolean;
  debug: boolean;
};

/**
 * Checks the app's options and fills in the defaults.
 *
 * It runs once, when the meter is created, and throws a TypeError for a bad
 * option. A setup mistake is then found when the app starts, never during a
 * model call. It makes no network request.
 */
export function resolveConfig(config: AgentMeterConfig = {}, env?: Environment): ResolvedConfig {
  if (typeof config !== "object" || config === null) fail("the config must be an object.");

  // A longer timeout would fire after 1 ms, so every request would be cut off at once.
  const requestTimeoutMs = positiveWholeNumber(config.requestTimeoutMs, "requestTimeoutMs", REQUEST_TIMEOUT_MS, MAX_TIMER_MS);

  return {
    send: resolveSender(config, env, requestTimeoutMs),
    defaults: config.defaults,
    onError: optionalFunction(config.onError, "onError"),
    flushIntervalMs: positiveWholeNumber(config.flushIntervalMs, "flushIntervalMs", QUEUE_DEFAULTS.flushIntervalMs),
    flushAt: positiveWholeNumber(config.flushAt, "flushAt", QUEUE_DEFAULTS.flushAt),
    maxQueueSize: positiveWholeNumber(config.maxQueueSize, "maxQueueSize", QUEUE_DEFAULTS.maxQueueSize),
    eventName: config.eventName === undefined ? EVENT_NAME : nonEmptyText(config.eventName, "eventName"),
    enabled: config.enabled !== false,
    debug: config.debug === true,
  };
}

/** The app's own send function, or the built-in sender made from the key and URL. */
function resolveSender(config: AgentMeterConfig, env: Environment | undefined, timeoutMs: number): SendEvents {
  if (config.sendEvents !== undefined) {
    if (typeof config.sendEvents !== "function") fail("sendEvents must be a function.");
    return config.sendEvents;
  }

  // A passed value always wins, so an empty apiKey fails instead of falling back.
  const rawKey: unknown = config.apiKey ?? fromEnv(env, "FLEXPRICE_API_KEY");
  // Trimmed, so a key made only of spaces or a newline counts as missing and
  // fails at startup.
  const apiKey = typeof rawKey === "string" ? rawKey.trim() : "";
  if (apiKey === "") {
    fail("apiKey is required. Pass your FlexPrice API key, set FLEXPRICE_API_KEY, or pass a sendEvents function.");
  }

  const baseUrl = checkBaseUrl(config.baseUrl ?? fromEnv(env, "FLEXPRICE_BASE_URL"));
  return createHttpSender({ apiKey, baseUrl, timeoutMs });
}

/** The process environment, as far as the config reads it. */
export type Environment = Readonly<Record<string, string | undefined>>;

/** A variable's value, or undefined when it is unset or empty. */
function fromEnv(env: Environment | undefined, name: string): string | undefined {
  const value = env?.[name];
  return value === undefined || value === "" ? undefined : value;
}

/**
 * Every FlexPrice API path starts with /v1, so a URL that does not end in it
 * would get a 404 for every batch. Returns the URL without trailing slashes,
 * ready for a path to be added. The bad value is never repeated in the
 * message, in case the key was passed in the wrong place.
 */
function checkBaseUrl(value: unknown): string {
  if (typeof value !== "string") {
    fail(`baseUrl is required. Pass your region's API URL or set FLEXPRICE_BASE_URL, for example ${BASE_URL_EXAMPLE}.`);
  }

  let url: URL;
  try {
    url = new URL(value);
  } catch {
    fail(`baseUrl is not a URL. Use your region's API URL, for example ${BASE_URL_EXAMPLE}.`);
  }

  if (url.protocol !== "https:" && url.protocol !== "http:") {
    fail(`baseUrl must start with https:// or http://, for example ${BASE_URL_EXAMPLE}.`);
  }
  if (url.search !== "" || url.hash !== "") {
    fail(`baseUrl must not have a query or a fragment, for example ${BASE_URL_EXAMPLE}.`);
  }

  const path = url.pathname.replace(/\/+$/, "");
  if (!path.endsWith("/v1")) {
    fail(`baseUrl must end with /v1, for example ${BASE_URL_EXAMPLE}.`);
  }

  return `${url.origin}${path}`;
}

function positiveWholeNumber(value: unknown, name: string, fallback: number, max = Number.MAX_SAFE_INTEGER): number {
  if (value === undefined) return fallback;
  if (typeof value === "number" && Number.isSafeInteger(value) && value > 0 && value <= max) return value;
  fail(max === Number.MAX_SAFE_INTEGER ? `${name} must be a positive whole number.` : `${name} must be a positive whole number, at most ${max}.`);
}

function nonEmptyText(value: unknown, name: string): string {
  if (typeof value === "string" && value.trim() !== "") return value.trim();
  fail(`${name} must be a non-empty string.`);
}

function optionalFunction<T>(value: T | undefined, name: string): T | undefined {
  if (value === undefined || typeof value === "function") return value;
  fail(`${name} must be a function.`);
}

function fail(message: string): never {
  throw new TypeError(`[flexprice-agent-sdk] ${message}`);
}
