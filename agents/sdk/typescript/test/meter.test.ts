import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createAgentMeter } from "../src/meter.js";
import type { SendEvents } from "../src/pipeline/sender.js";

const sendEvents: SendEvents = () => Promise.resolve();

describe("createAgentMeter", () => {
  // The FlexPrice CLI reads FLEXPRICE_API_KEY too, so a developer's shell may set it.
  beforeEach(() => {
    vi.stubEnv("FLEXPRICE_API_KEY", undefined);
    vi.stubEnv("FLEXPRICE_BASE_URL", undefined);
  });

  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("refuses a bad config when it is created", () => {
    expect(() => createAgentMeter({})).toThrow(/apiKey/);
  });

  it("reads its key and URL from the environment when created with no config", () => {
    vi.stubEnv("FLEXPRICE_API_KEY", "sk_env");
    vi.stubEnv("FLEXPRICE_BASE_URL", "https://us.api.flexprice.io/v1");

    expect(() => createAgentMeter()).not.toThrow();
  });

  it("has no withLabels", () => {
    expect("withLabels" in createAgentMeter({ sendEvents })).toBe(false);
  });

  it("flushes and shuts down", async () => {
    const meter = createAgentMeter({ sendEvents });

    await expect(meter.flush()).resolves.toBeUndefined();
    await expect(meter.shutdown()).resolves.toBeUndefined();
  });
});

describe("the package", () => {
  it("exports only the public names", async () => {
    const index = await import("../src/index.js");

    expect(Object.keys(index).sort()).toEqual(["SDK_VERSION", "createAgentMeter"]);
  });
});
