import type { Core } from "../core.js";
import { type HookSettings, mergeSettings } from "../labels.js";
import { type OpenAICall, observeOpenAI } from "./openai.js";

/*
 * The hook for the @openrouter/sdk client, through its hook list.
 *
 * The client and every sub-client it makes (client.chat, client.responses)
 * share one hook list, and its afterSuccess hooks get each successful response
 * and may hand back another. This file never loads @openrouter/sdk.
 */

/** An @openrouter/sdk client, as far as the hook needs to know it. */
export type OpenRouterLikeClient = {
  chat: { send: unknown };
  _options?: unknown;
};

/** The client's hook list, as far as the hook needs to know it. */
type HookList = Record<(typeof HOOK_LISTS)[number], unknown[]> & {
  registerAfterSuccessHook: (hook: unknown) => void;
};

/** What the client hands each afterSuccess hook next to the response. */
type HookContext = { operationID?: unknown; baseURL?: unknown };

/** Marks the meter's hook. Shared through the global symbol registry, like the Anthropic hook's. */
const METER = Symbol.for("flexprice.agent-sdk.openrouter-meter");

type MeterHook = {
  [METER]: { core: Core; settings: HookSettings };
  afterSuccess: (ctx: HookContext, response: Response) => Promise<Response>;
};

const HOOK_LISTS = [
  "sdkInitHooks",
  "beforeCreateRequestHooks",
  "beforeRequestHooks",
  "afterSuccessHooks",
  "afterErrorHooks",
] as const;

/** The client's operations in the OpenAI format, and the API each one calls. */
const APIS: ReadonlyMap<string, OpenAICall["api"]> = new Map([
  ["sendChatCompletionRequest", "openai.chat"],
  ["createPresetsChatCompletions", "openai.chat"],
  ["createResponses", "openai.responses"],
  ["createPresetsResponses", "openai.responses"],
]);

export function isOpenRouterClient(client: unknown): client is OpenRouterLikeClient {
  if (typeof client !== "object" || client === null) return false;
  const chat = (client as { chat?: unknown }).chat;
  return typeof chat === "object" && chat !== null && typeof (chat as { send?: unknown }).send === "function";
}

/**
 * Adds the meter's hook to this client's hook list, or updates its settings.
 * Returns true when the client is metered by this meter afterwards.
 */
export function attachToOpenRouter(client: OpenRouterLikeClient, core: Core, settings: HookSettings): boolean {
  const hooks = hooksOf(client);
  if (!hooks) {
    core.report(new Error("This OpenRouter client has no hook list, so its calls are not metered."), "wrap");
    return false;
  }

  const existing = hooks.afterSuccessHooks.find(isMeterHook);
  if (existing && existing[METER].core !== core) {
    core.report(new Error("This client is already metered by another meter, so it was not wrapped again."), "wrap");
    return false;
  }

  if (existing) existing[METER] = { core, settings: mergeSettings(existing[METER].settings, settings) };
  else hooks.registerAfterSuccessHook(createMeterHook(core, mergeSettings(undefined, settings)));
  return true;
}

/**
 * A copy of a metered client with these settings merged over the client's.
 * Its hook list holds the same hooks as the client's, the app's own included,
 * with a meter hook of its own.
 */
export function copyOpenRouter(
  client: OpenRouterLikeClient,
  core: Core,
  options: Record<string, unknown>,
  settings: HookSettings,
): OpenRouterLikeClient {
  const parentHooks = hooksOf(client);
  if (!parentHooks) return client;

  const parentMeter = parentHooks.afterSuccessHooks.find(isMeterHook);
  const merged = mergeSettings(parentMeter?.[METER].core === core ? parentMeter[METER].settings : undefined, settings);

  // The client accepts a hook list only of its own class.
  const HookListClass = parentHooks.constructor as new () => HookList;
  const hooks = new HookListClass();
  for (const list of HOOK_LISTS) {
    if (Array.isArray(parentHooks[list])) hooks[list] = [...parentHooks[list]];
  }
  hooks.afterSuccessHooks = hooks.afterSuccessHooks.map((hook) => (isMeterHook(hook) ? createMeterHook(core, merged) : hook));

  const Client = client.constructor as new (options: unknown) => OpenRouterLikeClient;
  return new Client({ ...(client._options as object), ...options, hooks });
}

function createMeterHook(core: Core, settings: HookSettings): MeterHook {
  const hook = {
    async afterSuccess(ctx: HookContext, response: Response): Promise<Response> {
      const api = typeof ctx?.operationID === "string" ? APIS.get(ctx.operationID) : undefined;
      if (!api) return response;

      const { core: meterCore, settings: current } = (hook as MeterHook)[METER];
      const call: OpenAICall = { api, requestedModel: undefined, stream: undefined, client: "OpenRouter" };
      const url = response.url !== "" ? response.url : baseUrlOf(ctx);
      return observeOpenAI(response, call, meterCore, current, url);
    },
  };

  Object.defineProperty(hook, METER, { value: { core, settings }, writable: true });
  return hook as MeterHook;
}

/** The base URL the client was set to send this call to. */
function baseUrlOf(ctx: HookContext): string | undefined {
  if (ctx?.baseURL instanceof URL) return ctx.baseURL.href;
  return typeof ctx?.baseURL === "string" ? ctx.baseURL : undefined;
}

/** The client's hook list, when it has one this hook can use. */
function hooksOf(client: OpenRouterLikeClient): HookList | undefined {
  const options = client._options;
  if (typeof options !== "object" || options === null) return undefined;

  const hooks = (options as { hooks?: unknown }).hooks;
  if (typeof hooks !== "object" || hooks === null) return undefined;

  const list = hooks as Partial<HookList>;
  return typeof list.registerAfterSuccessHook === "function" && Array.isArray(list.afterSuccessHooks)
    ? (hooks as HookList)
    : undefined;
}

function isMeterHook(hook: unknown): hook is MeterHook {
  return typeof hook === "object" && hook !== null && METER in hook;
}
