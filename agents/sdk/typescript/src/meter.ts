import { type AgentMeterConfig, type Environment, resolveConfig } from "./config.js";
import { createCore } from "./core.js";
import { type MeteredClient, type WrapOptions, wrapClient } from "./hook/wrap.js";

/**
 * What an app holds after creating a meter.
 *
 * Written as properties rather than methods: none of them uses `this`, so an
 * app can safely take one out, as in `const { flush } = meter`.
 */
export type AgentMeter = {
  /**
   * Hooks the meter into an LLM client and returns the same client, with
   * withCustomer(), withAgent() and withTags() added. Calls made through it are
   * metered from then on. A client the SDK cannot meter is returned unmetered,
   * with a "wrap" problem reported.
   */
  wrap: <T>(client: T, options?: WrapOptions) => MeteredClient<T>;
  /**
   * Sends what is waiting, for serverless functions before they return. Waits at
   * most timeoutMs, 10 seconds by default, and reports events still unsent then.
   */
  flush: (timeoutMs?: number) => Promise<void>;
  /**
   * Sends what is waiting, then stops metering. Waits at most timeoutMs, 10
   * seconds by default, also while FlexPrice has asked the SDK to wait before
   * retrying, and reports the events still unsent then.
   */
  shutdown: (timeoutMs?: number) => Promise<void>;
};

/**
 * Creates a meter. One per app is enough. Without apiKey or baseUrl, it reads
 * FLEXPRICE_API_KEY and FLEXPRICE_BASE_URL.
 *
 * Throws a TypeError for a bad option, such as a missing API key, so a setup
 * mistake is found when the app starts. Nothing it returns throws afterwards.
 */
export function createAgentMeter(config: AgentMeterConfig = {}): AgentMeter {
  // Read through globalThis, so a runtime without a process object gets the setup error, not a crash.
  const env = (globalThis as { process?: { env?: Environment } }).process?.env;
  const resolved = resolveConfig(config, env);
  const core = createCore(resolved);

  return {
    wrap: (client, options) => wrapClient(client, core, resolved.enabled, options),
    flush: (timeoutMs) => core.flush(timeoutMs),
    shutdown: (timeoutMs) => core.shutdown(timeoutMs),
  };
}
