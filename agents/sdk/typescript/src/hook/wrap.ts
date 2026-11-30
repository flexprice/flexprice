import type { Core } from "../core.js";
import { asId } from "../labels.js";
import type { Labels } from "../types.js";
import { type AnthropicLikeClient, attachToAnthropic, copyAnthropic, isAnthropicClient } from "./anthropic.js";

export type WrapOptions = {
  /** Labels for every call through this client. withCustomer(), withAgent() and withTags() copies win over them. */
  customerId?: string;
  agentId?: string;
  tags?: Record<string, string>;
  /** Names the provider, when the client's URL does not show it. */
  provider?: string;
  /** Names the gateway the client goes through. */
  gateway?: string;
};

/** The client wrap() returns: the same client, plus methods that make labelled copies of it. */
export type MeteredClient<T> = T & {
  /** A copy whose calls are billed to this customer. */
  withCustomer(customerId: string): MeteredClient<T>;
  /** A copy whose calls carry this agent id. */
  withAgent(agentId: string): MeteredClient<T>;
  /** A copy whose calls carry these tags too, over the client's own. */
  withTags(tags: Record<string, string>): MeteredClient<T>;
};

/** Makes a copy of a metered client, with these labels merged over its own. */
type Copier = (client: object, options: Record<string, unknown>, labels: Partial<Labels>, refused?: boolean) => object;

/** Marks a client whose methods were added, so they are added once. */
const DECORATED = Symbol.for("flexprice.agent-sdk.decorated");

/**
 * Hooks the meter into a client and returns the same client, with
 * withCustomer(), withAgent() and withTags() added.
 *
 * A client the SDK cannot meter is returned unmetered, with a "wrap" problem
 * reported, and its methods return it unchanged. Wrapping never throws into the app.
 */
export function wrapClient<T>(client: T, core: Core, enabled: boolean, options: WrapOptions = {}): MeteredClient<T> {
  try {
    if (!enabled) {
      decorate(client, undefined);
    } else if (isAnthropicClient(client)) {
      const metered = attachToAnthropic(client, core, {
        clientLabels: { customerId: options.customerId, agentId: options.agentId, tags: options.tags },
        provider: options.provider,
        gateway: options.gateway,
      });
      decorate(client, metered ? anthropicCopier(core) : undefined);
    } else {
      core.report(new Error("This client is not one the SDK can meter yet, so its calls are not metered."), "wrap");
      decorate(client, undefined);
    }
  } catch (error) {
    core.report(error, "wrap");
  }

  return client as MeteredClient<T>;
}

function anthropicCopier(core: Core): Copier {
  return (client, options, labels, refused) =>
    copyAnthropic(client as AnthropicLikeClient, core, options, {
      clientLabels: labels,
      provider: undefined,
      gateway: undefined,
      customerRefused: refused,
    });
}

/**
 * Adds the label methods, and a withOptions() whose copies keep them, as
 * methods that do not show up when the client is spread or printed.
 */
function decorate(client: unknown, copier: Copier | undefined): void {
  if (typeof client !== "object" || client === null || DECORATED in client) return;
  const target = client;

  const relabel = (labels: Partial<Labels>, refused?: boolean): object => {
    if (!copier) return target;
    const copy = copier(target, {}, labels, refused);
    decorate(copy, copier);
    return copy;
  };

  const methods: Record<string, (value: unknown) => object> = {
    withCustomer: (customerId: unknown) => {
      const id = asId(customerId);
      return id === undefined ? relabel({}, true) : relabel({ customerId: id }, false);
    },
    withAgent: (agentId: unknown) => relabel({ agentId: agentId as string }),
    withTags: (tags: unknown) => relabel({ tags: tags as Record<string, string> }),
  };

  const ownWithOptions: unknown = (target as { withOptions?: unknown }).withOptions;
  if (typeof ownWithOptions === "function") {
    methods.withOptions = (options: unknown) => {
      const copy: unknown = copier
        ? copier(target, options as Record<string, unknown>, {})
        : (ownWithOptions as (options: unknown) => unknown).call(target, options);
      decorate(copy, copier);
      return copy as object;
    };
  }

  for (const [name, method] of Object.entries(methods)) {
    Object.defineProperty(target, name, { value: method, enumerable: false, configurable: true, writable: true });
  }
  Object.defineProperty(target, DECORATED, { value: true });
}
