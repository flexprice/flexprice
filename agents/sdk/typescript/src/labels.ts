import type { Labels } from "./types.js";

/**
 * The labels for a call, or undefined when no customer is set. The client's
 * labels win over the defaults, key by key.
 */
export function resolveLabels(clientLabels?: Partial<Labels>, defaults?: Partial<Labels>): Labels | undefined {
  const merged = merge(defaults, clientLabels);
  if (merged.customerId === undefined) return undefined;

  const labels: Labels = { customerId: merged.customerId };
  if (merged.agentId !== undefined) labels.agentId = merged.agentId;
  if (merged.tags && Object.keys(merged.tags).length > 0) labels.tags = merged.tags;
  return labels;
}

/** How a client's calls are labelled and described. */
export type HookSettings = {
  clientLabels: Partial<Labels>;
  /** Named by the app, when the client's URL does not show it. */
  provider: string | undefined;
  gateway: string | undefined;
  /** Set by withCustomer() with an unusable id, so no other customer is billed in its place. */
  customerRefused?: boolean;
};

/** `settings` over `inherited`, key by key. */
export function mergeSettings(inherited: HookSettings | undefined, settings: HookSettings): HookSettings {
  // A customer named here ends a refusal inherited from withCustomer().
  const namesCustomer = merge(undefined, settings.clientLabels).customerId !== undefined;
  return {
    clientLabels: merge(inherited?.clientLabels, settings.clientLabels),
    provider: settings.provider ?? inherited?.provider,
    gateway: settings.gateway ?? inherited?.gateway,
    customerRefused: settings.customerRefused ?? (namesCustomer ? false : inherited?.customerRefused),
  };
}

/**
 * `over` wins over `base`, key by key. Tags are merged key by key too. Both are
 * checked the same way, and the result shares no object with either.
 */
export function merge(
  base: Partial<Labels> | undefined,
  over: Partial<Labels> | undefined,
): Partial<Labels> {
  return apply(apply({}, base), over);
}

/** A copy of `labels` with the usable values of `over` put on top. */
function apply(labels: Partial<Labels>, over: Partial<Labels> | undefined): Partial<Labels> {
  const merged: Partial<Labels> = { ...labels };
  if (typeof over !== "object" || over === null) return merged;

  const customerId = asId(over.customerId);
  if (customerId !== undefined) merged.customerId = customerId;

  const agentId = asId(over.agentId);
  if (agentId !== undefined) merged.agentId = agentId;

  if (typeof over.tags === "object" && over.tags !== null) {
    merged.tags = { ...labels.tags, ...over.tags };
  }

  return merged;
}

/**
 * An id as text. Apps often have numeric ids, and FlexPrice accepts only text,
 * so a number is converted. An empty string, or any other kind of value, counts
 * as not set.
 */
export function asId(value: unknown): string | undefined {
  if (typeof value === "string" && value !== "") return value;
  if (typeof value === "number" && Number.isFinite(value)) return String(value);
  return undefined;
}
