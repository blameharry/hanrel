import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, realpathSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const wrap = join(import.meta.dirname, "wrap-next.mjs");

// load writes files into a fresh dir, runs the wrapper there like the
// Dockerfile does, and resolves the config the way Next would. next is the
// version of the next package the app has.
async function load(files, next = "16.5.3") {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "wrap-next-")));
  mkdirSync(join(dir, "node_modules/next"), { recursive: true });
  writeFileSync(join(dir, "node_modules/next/package.json"), JSON.stringify({ version: next }));
  for (const [name, body] of Object.entries(files)) writeFileSync(join(dir, name), body);
  execFileSync(process.execPath, [wrap, dir], { cwd: dir });
  const name = existsSync(join(dir, "next.config.ts")) ? "next.config.ts" : "next.config.mjs";
  const mod = await import(pathToFileURL(join(dir, name)).href);
  const cfg = await (typeof mod.default === "function" ? mod.default("phase-production-build", { defaultConfig: {} }) : mod.default);
  // Paths inside the app dir, so results compare.
  return JSON.parse(JSON.stringify(cfg).replaceAll(dir + "/", "").replaceAll(dir, "/repo"));
}

const isr = ".hanrel/next-isr.cjs";
const uc = ".hanrel/next-use-cache.cjs";
const base = { output: "standalone", distDir: ".next", outputFileTracingRoot: "/repo", cacheHandler: isr, cacheHandlers: { default: uc, remote: uc } };
const want = { poweredByHeader: false, ...base };

test("no config", async () => {
  assert.deepEqual(await load({}), base);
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

test("the app's own cache handlers and dist dir", async () => {
  const cfg = await load({ "next.config.mjs": 'export default { distDir: "out", cacheHandler: "/own.js", cacheHandlers: { default: "/d.js", sessions: "/s.js" } };' });
  assert.deepEqual(cfg, { ...base, cacheHandler: "/own.js", cacheHandlers: { default: "/d.js", remote: uc, sessions: "/s.js" } });
});

test("Next 15 has cacheHandlers under experimental, for apps that use them", async () => {
  const { cacheHandlers, ...rest } = base;
  assert.deepEqual(await load({}, "15.5.31"), rest);
  const cfg = await load({ "next.config.mjs": 'export default { experimental: { useCache: true, cacheHandlers: { remote: "/r.js" } } };' }, "15.5.31");
  assert.deepEqual(cfg, { ...rest, experimental: { useCache: true, cacheHandlers: { default: uc, remote: "/r.js" } } });
});

test("Next 14 has no cacheHandlers", async () => {
  const { cacheHandlers, outputFileTracingRoot, ...rest } = base;
  assert.deepEqual(await load({}, "14.2.35"), { ...rest, experimental: { outputFileTracingRoot } });
});
