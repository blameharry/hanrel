import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, realpathSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";

const wrap = join(import.meta.dirname, "wrap-next.mjs");

// load writes files into a fresh dir, runs the wrapper there like the
// Dockerfile does, and resolves the config the way Next would. next is the
// version of the next package the app has.
async function load(files, next = "16.5.3") {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "wrap-next-")));
  mkdirSync(join(dir, "node_modules/next"), { recursive: true });
  writeFileSync(join(dir, "node_modules/next/package.json"), JSON.stringify({ version: next }));
  for (const [name, body] of Object.entries(files)) {
    mkdirSync(dirname(join(dir, name)), { recursive: true });
    writeFileSync(join(dir, name), body);
  }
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

test("a limit for stored pictures, where Next has one and the app has not", async () => {
  // The option is known by the installed Next, not by its version.
  const next = { "node_modules/next/dist/shared/lib/image-config.js": "exports.imageConfigDefault = { maximumDiskCacheSize: undefined };" };
  assert.deepEqual((await load(next, "15.5.31")).images, { maximumDiskCacheSize: 256 << 20 });
  const own = { "next.config.mjs": 'export default { images: { maximumDiskCacheSize: 5, formats: ["image/webp"] } };' };
  assert.deepEqual((await load({ ...next, ...own })).images, { maximumDiskCacheSize: 5, formats: ["image/webp"] });
  assert.equal((await load({}, "15.0.0")).images, undefined);
});

test("no redirects for pictures once private addresses are allowed", async () => {
  const next = { "node_modules/next/dist/shared/lib/image-config.js": "exports.imageConfigDefault = { maximumRedirects: 3 };" };
  const images = async (cfg, files = next) => (await load({ ...files, "next.config.mjs": `export default { images: ${JSON.stringify(cfg)} };` })).images;
  assert.deepEqual(await images({ dangerouslyAllowLocalIP: true }), { dangerouslyAllowLocalIP: true, maximumRedirects: 0 });
  assert.deepEqual(await images({ dangerouslyAllowLocalIP: true, maximumRedirects: 2 }), { dangerouslyAllowLocalIP: true, maximumRedirects: 2 });
  assert.equal((await images({ formats: ["image/webp"] })).maximumRedirects, undefined); // Next checks every hop
  assert.equal((await images({ dangerouslyAllowLocalIP: true }, {})).maximumRedirects, undefined); // unknown to this Next
});

test("Next 14 has no cacheHandlers", async () => {
  const { cacheHandlers, outputFileTracingRoot, ...rest } = base;
  assert.deepEqual(await load({}, "14.2.35"), { ...rest, experimental: { outputFileTracingRoot } });
});
