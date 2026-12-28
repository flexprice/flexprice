// Tests for the CustomerPortal dashboard totals. Run by `make ts-sdk-check` against the compiled esm/ output.
import assert from "node:assert/strict";
import { test } from "node:test";

import { CustomerPortal, HTTPClient } from "../esm/index.js";

const json = (status, body) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

// Answers the two searches with the given responses and every other request with a customer.
function dashboard({ subscriptions, invoices }) {
  const httpClient = new HTTPClient({
    fetcher: async (request) => {
      const { pathname } = new URL(request.url);
      if (pathname.endsWith("/subscriptions/search")) return subscriptions;
      if (pathname.endsWith("/invoices/search")) return invoices;
      if (pathname.endsWith("/customers/wallets")) return json(200, []);
      return json(200, { id: "cust_1" });
    },
  });
  return new CustomerPortal({ serverURL: "https://api.test/v1", apiKeyAuth: "sk_test", httpClient })
    .getDashboardData("ext_1");
}

const items = (count) => Array.from({ length: count }, (_, i) => ({ id: `item_${i}` }));

const cases = {
  "more matches than the page holds": [{ items: items(2), pagination: { total: 25 } }, 25],
  "no matches": [{ items: [], pagination: { total: 0 } }, 0],
  "an empty page of a list that has matches": [{ items: [], pagination: { total: 3 } }, 3],
  "a total without items": [{ pagination: { total: 3 } }, 3],
  "no pagination": [{ items: items(2) }, 2],
  "pagination without a total": [{ items: items(2), pagination: { limit: 10, offset: 0 } }, 2],
  "a null total": [{ items: items(2), pagination: { total: null } }, 2],
};
for (const [name, [body, total]] of Object.entries(cases)) {
  test(`totals with ${name}`, async () => {
    const data = await dashboard({ subscriptions: json(200, body), invoices: json(200, body) });

    assert.equal(data.metadata.errors, undefined);
    assert.equal(data.metadata.totalSubscriptions, total);
    assert.equal(data.metadata.totalInvoices, total);
    assert.equal(data.activeSubscriptions?.length ?? 0, body.items?.length ?? 0);
    assert.equal(data.invoices?.length ?? 0, body.items?.length ?? 0);
  });
}

test("a failed invoice search leaves the subscription total correct", async () => {
  const data = await dashboard({
    subscriptions: json(200, { items: items(2), pagination: { total: 14 } }),
    invoices: json(500, { message: "unavailable" }),
  });

  assert.equal(data.metadata.totalSubscriptions, 14);
  assert.equal(data.metadata.totalInvoices, 0);
  assert.equal(data.metadata.errors?.length, 1);
});
