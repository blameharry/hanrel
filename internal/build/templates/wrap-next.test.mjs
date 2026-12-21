import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const wrap = join(import.meta.dirname, "wrap-next.mjs");

// load writes files into a fresh dir, runs the wrapper there like the
// Dockerfile does, and resolves the config the way Next would.
async function load(files) {
  const dir = mkdtempSync(join(tmpdir(), "wrap-next-"));
  for (const [name, body] of Object.entries(files)) writeFileSync(join(dir, name), body);
  execFileSync(process.execPath, [wrap], { cwd: dir });
  const name = existsSync(join(dir, "next.config.ts")) ? "next.config.ts" : "next.config.mjs";
  const mod = await import(pathToFileURL(join(dir, name)).href);
  const cfg = mod.default;
  return typeof cfg === "function" ? cfg("phase-production-build", { defaultConfig: {} }) : cfg;
}

const want = { poweredByHeader: false, output: "standalone" };

test("no config gets output standalone", async () => {
  assert.deepEqual(await load({}), { output: "standalone" });
});

test("object .mjs", async () => {
  assert.deepEqual(await load({ "next.config.mjs": "export default { poweredByHeader: false };" }), want);
});

test("CJS .js", async () => {
  assert.deepEqual(await load({ "next.config.js": "module.exports = { poweredByHeader: false };" }), want);
});

test("function config", async () => {
  const cfg = await load({ "next.config.mjs": "export default (phase) => ({ poweredByHeader: false, env: { P: phase } });" });
  assert.deepEqual(cfg, { ...want, env: { P: "phase-production-build" } });
});

test("async function config", async () => {
  assert.deepEqual(await load({ "next.config.mjs": "export default async () => ({ poweredByHeader: false });" }), want);
});

test(".ts config", async () => {
  const ts = 'type C = { poweredByHeader: boolean };\nconst config: C = { poweredByHeader: false };\nexport default config;\n';
  assert.deepEqual(await load({ "next.config.ts": ts }), want);
});

test("output export throws", async () => {
  await assert.rejects(load({ "next.config.mjs": 'export default { output: "export" };' }), {
    message: 'hanrel: output "export" is a static export; remove it or add a Dockerfile',
  });
});
