import { describe, expect, it } from "vitest";
import { resolveLabels } from "../src/labels.js";
import type { Labels } from "../src/types.js";


describe("labels", () => {
  it("resolves to nothing when no customer is set anywhere", () => {
    expect(resolveLabels()).toBeUndefined();
    expect(resolveLabels({ agentId: "a" }, { tags: { team: "x" } })).toBeUndefined();
    expect(resolveLabels({ customerId: "" })).toBeUndefined();
    expect(resolveLabels(undefined, { customerId: "" })).toBeUndefined();
  });

  it("turns a numeric customer or agent id into text", () => {
    const numeric = { customerId: 42, agentId: 7 } as unknown as Partial<Labels>;
    const broken = { customerId: { id: 1 } } as unknown as Partial<Labels>;

    expect(resolveLabels(numeric)).toStrictEqual({ customerId: "42", agentId: "7" });
    expect(resolveLabels(undefined, numeric)).toStrictEqual({ customerId: "42", agentId: "7" });
    expect(resolveLabels(broken)).toBeUndefined();
  });

  it("uses the defaults when nothing else is set", () => {
    expect(resolveLabels(undefined, { customerId: "cust_default" })).toStrictEqual({
      customerId: "cust_default",
    });
  });

  it("lets the client's labels win over the defaults, key by key", () => {
    expect(
      resolveLabels(
        { customerId: "cust_client", tags: { team: "support" } },
        { customerId: "cust_default", agentId: "default-agent", tags: { team: "x", region: "eu" } },
      ),
    ).toStrictEqual({
      customerId: "cust_client",
      agentId: "default-agent",
      tags: { team: "support", region: "eu" },
    });
  });

  it("gives each call its own copy of the tags", () => {
    const defaults = { customerId: "cust_42", tags: { team: "support" } };
    const labels = resolveLabels(undefined, defaults);

    defaults.tags.team = "sales";

    expect(labels?.tags).toStrictEqual({ team: "support" });
  });
});
