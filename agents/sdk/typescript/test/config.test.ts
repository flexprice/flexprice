import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { resolveConfig } from "../src/config.js";
import type { OnError } from "../src/errors.js";
import type { SendEvents } from "../src/pipeline/sender.js";
import { type FakeFlexprice, startFakeFlexprice } from "./helpers/fake-flexprice.js";
import { makeEvent } from "./helpers/scripted-send.js";

const BASE_URL = "https://us.api.flexprice.io/v1";
const sendEvents: SendEvents = () => Promise.resolve();

describe("resolveConfig", () => {
  it("fills in the defaults", () => {
    const config = resolveConfig({ apiKey: "sk_test_123", baseUrl: BASE_URL });

    expect(config).toMatchObject({
      flushIntervalMs: 1000,
      flushAt: 100,
      maxQueueSize: 10_000,
      eventName: "model.usage",
      enabled: true,
      debug: false,
    });
    expect(typeof config.send).toBe("function");
  });

  it("keeps the API key out of the resolved config", () => {
    const config = resolveConfig({ apiKey: "sk_secret_123", baseUrl: BASE_URL });

    expect(JSON.stringify(config)).not.toContain("sk_secret_123");
  });

  it("uses sendEvents in place of the built-in sender, and needs no key then", () => {
    expect(resolveConfig({ sendEvents }).send).toBe(sendEvents);
  });

  it("refuses a missing or empty API key", () => {
    for (const apiKey of [undefined, "", "   "]) {
      expect(() => resolveConfig({ apiKey, baseUrl: BASE_URL })).toThrow(/apiKey/);
    }
  });

  it("refuses a passed empty key even when the environment has one", () => {
    expect(() => resolveConfig({ apiKey: "", baseUrl: BASE_URL }, { FLEXPRICE_API_KEY: "sk_env" })).toThrow(/apiKey/);
  });

  it("names the environment variable when a value is missing", () => {
    expect(() => resolveConfig({}, {})).toThrow(/FLEXPRICE_API_KEY/);
    expect(() => resolveConfig({ apiKey: "sk_test_123" }, {})).toThrow(/FLEXPRICE_BASE_URL/);
  });

  it("treats an empty variable as missing", () => {
    expect(() => resolveConfig({}, { FLEXPRICE_API_KEY: "", FLEXPRICE_BASE_URL: BASE_URL })).toThrow(/apiKey/);
    expect(() => resolveConfig({}, { FLEXPRICE_API_KEY: "sk_env", FLEXPRICE_BASE_URL: "" })).toThrow(/baseUrl/);
  });

  it("works where there is no process object", () => {
    expect(() => resolveConfig({}, undefined)).toThrow(TypeError);
  });

  it("refuses a base URL that is not http or https, has a query or fragment, or does not end in /v1", () => {
    const bad = [
      undefined,
      "us.api.flexprice.io/v1",
      "ftp://us.api.flexprice.io/v1",
      "https://us.api.flexprice.io",
      "https://us.api.flexprice.io/v2",
      "https://us.api.flexprice.io/v1?region=us",
      "https://us.api.flexprice.io/v1#region",
    ];
    for (const baseUrl of bad) {
      expect(() => resolveConfig({ apiKey: "sk_test_123", baseUrl })).toThrow(/baseUrl/);
    }
    expect(() => resolveConfig({ apiKey: "sk_test_123", baseUrl: "ftp://us.api.flexprice.io/v1" })).toThrow(
      /https:\/\/ or http:\/\//,
    );
  });

  it("accepts a base URL with or without a trailing slash, over https or http", () => {
    for (const baseUrl of [BASE_URL, `${BASE_URL}/`, "http://localhost:8080/v1", "http://flexprice-api:8080/v1"]) {
      expect(() => resolveConfig({ apiKey: "sk_test_123", baseUrl })).not.toThrow();
    }
  });

  it("never puts the API key in an error message", () => {
    let message = "";
    try {
      resolveConfig({ apiKey: "sk_secret_123", baseUrl: "not a url" });
    } catch (error) {
      message = (error as Error).message;
    }

    expect(message).toMatch(/^\[flexprice-agent-sdk\].*baseUrl/);
    expect(message).not.toContain("sk_secret_123");
  });

  it.each(["flushIntervalMs", "flushAt", "maxQueueSize", "requestTimeoutMs"] as const)(
    "refuses a %s that is not a positive whole number",
    (option) => {
      for (const value of [0, -1, 1.5, Number.NaN]) {
        expect(() => resolveConfig({ sendEvents, [option]: value })).toThrow(option);
      }
    },
  );

  it("refuses a requestTimeoutMs longer than Node's timers can wait", () => {
    expect(() => resolveConfig({ sendEvents, requestTimeoutMs: 2_147_483_648 })).toThrow(/requestTimeoutMs/);
    expect(() => resolveConfig({ sendEvents, requestTimeoutMs: 2_147_483_647 })).not.toThrow();
  });

  it("refuses an empty event name", () => {
    expect(() => resolveConfig({ sendEvents, eventName: " " })).toThrow(/eventName/);
  });

  it("refuses a sendEvents or onError that is not a function", () => {
    expect(() => resolveConfig({ sendEvents: "nope" as unknown as SendEvents })).toThrow(/sendEvents/);
    expect(() => resolveConfig({ sendEvents, onError: 42 as unknown as OnError })).toThrow(/onError/);
  });
});

describe("the built-in sender", () => {
  let server: FakeFlexprice;

  beforeEach(async () => {
    server = await startFakeFlexprice();
  });

  afterEach(async () => {
    await server.close();
  });

  it("accepts a key copied with spaces or a newline around it", async () => {
    const config = resolveConfig({ apiKey: "  sk_test_123\n", baseUrl: server.baseUrl });

    await config.send([makeEvent("a")]);

    expect(server.requests[0]?.headers["x-api-key"]).toBe("sk_test_123");
  });

  it("posts to /v1/events/bulk however many slashes end the base URL", async () => {
    const config = resolveConfig({ apiKey: "sk_test_123", baseUrl: `${server.baseUrl}//` });

    await config.send([makeEvent("a")]);

    expect(server.requests[0]?.path).toBe("/v1/events/bulk");
  });

  it("reads the key and URL from the environment", async () => {
    const config = resolveConfig({}, { FLEXPRICE_API_KEY: "sk_env", FLEXPRICE_BASE_URL: server.baseUrl });

    await config.send([makeEvent("a")]);

    expect(server.requests[0]?.headers["x-api-key"]).toBe("sk_env");
  });

  it("lets a passed key and URL win over the environment", async () => {
    const env = { FLEXPRICE_API_KEY: "sk_env", FLEXPRICE_BASE_URL: "https://other.example.com/v1" };
    const config = resolveConfig({ apiKey: "sk_option", baseUrl: server.baseUrl }, env);

    await config.send([makeEvent("a")]);

    expect(server.requests[0]?.headers["x-api-key"]).toBe("sk_option");
  });
});
