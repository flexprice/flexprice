// Tests event_id and timestamp defaults. Run by `make ts-sdk-check` against the compiled esm/ output.
import assert from "node:assert/strict";
import { test } from "node:test";

import * as esm from "../esm/index.js";

const { HTTPClient } = esm;
const SDK = esm[process.env.WL_SDK_CLASS_NAME || "Flexprice"];

function client(statuses = []) {
  const requests = [];
  const httpClient = new HTTPClient({
    fetcher: async (input, init) => {
      const req = input instanceof Request ? input : new Request(input, init);
      requests.push({ url: req.url, body: await req.clone().text() });
      return new Response("{}", {
        status: statuses.shift() ?? 202,
        headers: { "content-type": "application/json" },
      });
    },
  });
  return { sdk: new SDK({ serverURL: "https://api.test/v1", httpClient }), requests };
}

const retryOn503 = {
  retries: {
    strategy: "backoff",
    backoff: { initialInterval: 1, maxInterval: 5, exponent: 1, maxElapsedTime: 5000 },
  },
  retryCodes: ["503"],
};

test("missing event_id and timestamp are filled once and reused on retry", async () => {
  const { sdk, requests } = client([503, 503]);
  await sdk.events.ingestEvent({ eventName: "a", externalCustomerId: "c" }, retryOn503);

  assert.equal(requests.length, 3);
  const sent = JSON.parse(requests[0].body);
  assert.ok(sent.event_id);
  assert.match(sent.timestamp, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/);
  assert.equal(requests[1].body, requests[0].body);
  assert.equal(requests[2].body, requests[0].body);
});

test("caller values are unchanged", async () => {
  const { sdk, requests } = client();
  const event = { eventName: "a", externalCustomerId: "c", eventId: "mine", timestamp: "2020-01-01T00:00:00Z" };
  await sdk.events.ingestEvent(event);

  const sent = JSON.parse(requests[0].body);
  assert.equal(sent.event_id, "mine");
  assert.equal(sent.timestamp, "2020-01-01T00:00:00Z");
});

test("bulk fills each item and keeps retries identical", async () => {
  const { sdk, requests } = client([503]);
  const item = { eventName: "a", externalCustomerId: "c" };
  await sdk.events.ingestEventsBulk({ events: [{ ...item, eventId: "mine" }, item] }, retryOn503);

  assert.equal(requests.length, 2);
  const [first, second] = JSON.parse(requests[0].body).events;
  assert.equal(first.event_id, "mine");
  assert.ok(first.timestamp && second.event_id && second.timestamp);
  assert.equal(requests[1].body, requests[0].body);
});

test("other endpoints are untouched", async () => {
  const { sdk, requests } = client([202]);
  await sdk.customers.createCustomer({ externalId: "x", name: "X" }).catch(() => {});

  assert.equal(JSON.parse(requests[0].body).event_id, undefined);
});
