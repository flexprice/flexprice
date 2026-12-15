import type { BeforeCreateRequestHook } from "./types.js";

type Event = Record<string, unknown>;

function isMissing(value: unknown): boolean {
  return value === undefined || value === null || value === "";
}

function newEventId(): string {
  const webCrypto = (globalThis as { crypto?: { randomUUID?: () => string } }).crypto;
  if (typeof webCrypto?.randomUUID === "function") {
    return webCrypto.randomUUID();
  }
  // ponytail: Node 18 lacks global crypto; Math.random fallback.
  return "xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx".replace(/[xy]/g, (c) => {
    const r = (Math.random() * 16) | 0;
    return (c === "x" ? r : (r & 0x3) | 0x8).toString(16);
  });
}

function fillEvent(event: unknown): boolean {
  if (typeof event !== "object" || event === null || Array.isArray(event)) {
    return false;
  }
  const e = event as Event;
  let changed = false;
  if (isMissing(e["event_id"])) {
    e["event_id"] = newEventId();
    changed = true;
  }
  if (isMissing(e["timestamp"])) {
    e["timestamp"] = new Date().toISOString();
    changed = true;
  }
  return changed;
}

/** Fills event_id and timestamp once per call, before any retry attempt. */
export const eventDefaultsHook: BeforeCreateRequestHook = {
  beforeCreateRequest(_hookCtx, input) {
    const path = input.url.pathname.replace(/\/+$/, "");
    const bulk = path.endsWith("/events/bulk");
    const body = input.options?.body;
    if (
      input.options?.method !== "POST" ||
      !(bulk || path.endsWith("/events")) ||
      typeof body !== "string"
    ) {
      return input;
    }

    let data: unknown;
    try {
      data = JSON.parse(body);
    } catch {
      return input;
    }

    let changed = false;
    if (bulk) {
      const events = (data as { events?: unknown } | null)?.events;
      if (!Array.isArray(events)) {
        return input;
      }
      for (const event of events) {
        changed = fillEvent(event) || changed;
      }
    } else {
      changed = fillEvent(data);
    }
    if (!changed) {
      return input;
    }

    return { ...input, options: { ...input.options, body: JSON.stringify(data) } };
  },
};
