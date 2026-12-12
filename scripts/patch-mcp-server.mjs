#!/usr/bin/env node
/**
 * Passes the server instructions (api/custom/mcp/src/mcp-server/flexprice-instructions.ts) to the
 * McpServer constructor in the generated api/mcp/src/mcp-server/server.ts, or the file given as the
 * first argument. Run after merge-custom, which copies flexprice-instructions.ts next to server.ts.
 *
 * Running it again leaves a patched file as it is. A generated line that is missing, or a missing
 * flexprice-instructions.ts, fails the run and writes nothing, so a generator change stops the
 * release instead of shipping a server without its instructions.
 */
import { existsSync, readFileSync, realpathSync, writeFileSync } from 'fs';
import { dirname, join, resolve } from 'path';
import { fileURLToPath } from 'url';

const IMPORT_LINE = 'import { FLEXPRICE_INSTRUCTIONS } from "./flexprice-instructions.js";';
const OPTIONS = '{ instructions: FLEXPRICE_INSTRUCTIONS }';
// The constructor with its name and version object. The version changes with every release and
// white-label builds change the name, so neither is part of the match.
const CONSTRUCTOR = /new McpServer\(\{([^{}]*)\}\);/;

/** Returns server.ts with the instructions wired in. Throws when a generated line is missing. */
export function patchServer(text) {
  if (text.includes(IMPORT_LINE) && text.includes(OPTIONS)) {
    return text;
  }
  const matches = text.match(new RegExp(CONSTRUCTOR.source, 'g')) ?? [];
  if (matches.length !== 1) {
    throw new Error(
      `patch-mcp-server: expected one "new McpServer({ name, version });" in server.ts, found ${matches.length}`,
    );
  }
  const lines = text.split('\n');
  let lastImport = -1;
  for (let i = 0; i < lines.length; i++) {
    if (/^import\s/.test(lines[i])) lastImport = i;
  }
  if (lastImport < 0) {
    throw new Error('patch-mcp-server: no import statement found in server.ts');
  }
  // An import can span several lines: insert after the line that ends it.
  let end = lastImport;
  while (end < lines.length && !/;\s*$/.test(lines[end])) end++;
  lines.splice(end + 1, 0, IMPORT_LINE);
  return lines.join('\n').replace(CONSTRUCTOR, (_all, body) => `new McpServer({${body}}, ${OPTIONS});`);
}

function main() {
  const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..');
  const serverPath = resolve(process.argv[2] ?? join(repoRoot, 'api/mcp/src/mcp-server/server.ts'));
  const instructionsPath = join(dirname(serverPath), 'flexprice-instructions.ts');
  if (!existsSync(serverPath)) {
    console.error(`patch-mcp-server: ${serverPath} not found`);
    process.exit(1);
  }
  if (!existsSync(instructionsPath)) {
    console.error(`patch-mcp-server: ${instructionsPath} not found; run merge-custom first`);
    process.exit(1);
  }
  const before = readFileSync(serverPath, 'utf8');
  let after;
  try {
    after = patchServer(before);
  } catch (err) {
    console.error(err.message);
    process.exit(1);
  }
  if (after === before) {
    console.log('server.ts already passes the server instructions; skipping.');
    return;
  }
  writeFileSync(serverPath, after);
  console.log('Patched server.ts to pass the server instructions.');
}

if (process.argv[1] && realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main();
}
