import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

test('MCP tool names preserve acronyms in operation IDs', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'filter-mcp-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const cases = [
    ['getCustomerByExternalId', 'get-customer-by-external-id'],
    ['getCustomerDeletionRequestByExternalID', 'get-customer-deletion-request-by-external-id'],
    ['getCustomerEntitlementsByExternalID', 'get-customer-entitlements-by-external-id'],
    ['queryFXRates', 'query-fx-rates'],
  ];
  const paths = Object.fromEntries(cases.map(([operationId]) => [
    '/' + operationId, { get: { operationId, tags: ['customers'] } },
  ]));
  const spec = join(dir, 'spec.json');
  const allowed = join(dir, 'allowed.yaml');
  const out = join(dir, 'out.json');
  writeFileSync(spec, JSON.stringify({ paths }));
  writeFileSync(allowed, 'allowedTags:\n  - customers\n');
  execFileSync(process.execPath, [
    fileURLToPath(new URL('./filter-openapi-by-tags.mjs', import.meta.url)),
    '--spec', spec, '--allowed', allowed, '--out', out,
  ]);
  const result = JSON.parse(readFileSync(out, 'utf8'));
  for (const [operationId, name] of cases) {
    assert.equal(result.paths['/' + operationId].get['x-speakeasy-mcp'].name, name, operationId);
  }
});
