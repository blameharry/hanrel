import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { appendFileSync, chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, utimesSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

const require = createRequire(import.meta.url);
const impl = join(import.meta.dirname, "next-cache.cjs");
const { Store, Tags, trim, incrementalCache, useCache } = require(impl);
const { boundImages, keepStatic, nextBoundsImages } = require("./next-start.cjs");

const SECRET = "revalidation-secret-of-the-fixture";

const fresh = () => mkdtempSync(join(tmpdir(), "next-cache-"));

// slot is one container of build on the volume root.
function slot(root, build = "b1", NextCache) {
  const s = { store: new Store(root), tags: new Tags(join(root, "tags")), build, NextCache };
  // A build's server dir, with the secret its server revalidates with.
  const serverDistDir = join(import.meta.dirname, "..", "testdata", "next-server", "server");
  const ISR = incrementalCache(s);
  return { ...s, isr: (headers) => new ISR({ _requestHeaders: headers, serverDistDir }), use: useCache(s) };
}

const page = (html, tags) => ({ kind: "APP_PAGE", html, rscData: Buffer.from(html), segmentData: new Map([["/a", Buffer.from("s")]]), headers: { "x-next-cache-tags": tags } });
const fetched = (body) => ({ kind: "FETCH", data: { body }, revalidate: 60 });

test("a page survives a restart with its buffers and maps, but not a new build", async () => {
  const root = fresh();
  await slot(root).isr().set("/p", page("one", "t"), { cacheControl: { revalidate: 5 } });
  const e = await slot(root).isr().get("/p", { kind: "APP_PAGE" });
  assert.equal(e.value.html, "one");
  assert.ok(Buffer.isBuffer(e.value.rscData));
  assert.equal(e.value.segmentData.get("/a").toString(), "s");
  assert.deepEqual(e.cacheControl, { revalidate: 5 });
  assert.equal(await slot(root, "b2").isr().get("/p", { kind: "APP_PAGE" }), null);
});

test("fetch data survives a new build", async () => {
  const root = fresh();
  await slot(root).isr().set("k", fetched("one"), { fetchCache: true, tags: ["t"] });
  const e = await slot(root, "b2").isr().get("k", { kind: "FETCH", tags: ["t"] });
  assert.equal(e.value.data.body, "one");
});

test("an invalidation reaches the other container, for pages, data and the build's own pages", async () => {
  const root = fresh();
  const seeded = { lastModified: Date.now(), value: page("seed", "t,_N_T_/s") };
  class NextCache {
    async get(key) {
      return key === "/seed" ? seeded : null;
    }
  }
  const [a, b] = [slot(root, "b1", NextCache), slot(root, "b2", NextCache)];
  await b.isr().set("/p", page("one", "t"));
  await b.isr().set("k", fetched("one"), { fetchCache: true, tags: ["t"] });
  assert.ok(await b.isr().get("/seed", { kind: "APP_PAGE" }));
  await sleep(2);
  await a.isr().revalidateTag("t");
  assert.equal(await b.isr().get("/p", { kind: "APP_PAGE" }), null);
  assert.equal(await b.isr().get("k", { kind: "FETCH", tags: ["t"] }), null);
  assert.equal(await b.isr().get("/seed", { kind: "APP_PAGE" }), null);
  await b.isr().set("/p", page("two", "t"));
  assert.equal((await b.isr().get("/p", { kind: "APP_PAGE" })).value.html, "two");
});

test("soft tags invalidate fetch data (revalidatePath)", async () => {
  const s = slot(fresh());
  await s.isr().set("k", fetched("one"), { fetchCache: true, tags: [] });
  await sleep(2);
  await s.isr().revalidateTag(["_N_T_/x"]);
  assert.equal(await s.isr().get("k", { kind: "FETCH", softTags: ["_N_T_/x"] }), null);
  assert.ok(await s.isr().get("k", { kind: "FETCH", softTags: ["_N_T_/y"] }));
});

test("Next 14's arguments", async () => {
  const s = slot(fresh());
  await s.isr().set("k", fetched("one"), { fetchCache: true, tags: ["t"] });
  assert.ok(await s.isr().get("k", { kindHint: "fetch", tags: ["t"] }));
});

test("res.revalidate on one container outdates the other build's copy", async () => {
  const root = fresh();
  const [a, b] = [slot(root, "b1"), slot(root, "b2")];
  await b.isr().set("/p", { kind: "PAGES", html: "old", pageData: {} });
  await sleep(2);
  await a.isr({ "x-prerender-revalidate": SECRET }).set("/p", { kind: "PAGES", html: "new", pageData: {} });
  assert.equal(await b.isr().get("/p", { kind: "PAGES" }), null);
  assert.equal((await a.isr().get("/p", { kind: "PAGES" })).value.html, "new");
});

const entry = (body, over) => Promise.resolve({ value: new Response(body).body, tags: ["t"], stale: 0, timestamp: performance.timeOrigin + performance.now(), expire: 1000, revalidate: 100, ...over });
const text = (e) => new Response(e.value).text();

test("use cache entries: read twice, shared by the build only, invalidated by tag and path", async () => {
  const root = fresh();
  const [a, b, next] = [slot(root).use, slot(root).use, slot(root, "b2").use];
  await a.set("k", entry("one"));
  assert.equal(await text(await b.get("k", [])), "one");
  assert.equal(await text(await b.get("k", [])), "one");
  assert.equal(await next.get("k", []), undefined);
  await sleep(2);
  await a.updateTags(["_N_T_/x"]);
  assert.equal(await b.get("k", ["_N_T_/x"]), undefined);
  assert.ok((await b.getExpiration(["_N_T_/x"])) > 0);
  assert.equal(await b.getExpiration("other", "tags"), 0);
  assert.ok(await b.get("k", []));
  await a.expireTags("t");
  assert.equal(await b.get("k", []), undefined);
});

test("a profile serves stale first and expires later", async () => {
  let ahead = 0;
  const root = fresh();
  const tags = new Tags(join(root, "tags"), { clock: () => performance.timeOrigin + performance.now() + ahead });
  const use = useCache({ store: new Store(root), tags, build: "b" });
  await use.set("k", entry("one"));
  ahead = 1000;
  await use.updateTags(["t"], { expire: 3600 });
  assert.equal((await use.get("k", [])).revalidate, -1);
  ahead += 3_599_000 - 60_000; // a minute before, for a slow machine
  assert.equal((await use.get("k", [])).revalidate, -1);
  ahead += 61_000;
  assert.equal(await use.get("k", []), undefined);
});

test("a use cache render that fails half way is not kept, and get waits for a set", async () => {
  const s = slot(fresh());
  const bad = new ReadableStream({ pull: (c) => c.error(new Error("x")) });
  await s.use.set("k", entry("", { value: bad }));
  assert.equal(await s.use.get("k", []), undefined);
  const set = s.use.set("k", sleep(20).then(() => entry("late")));
  assert.equal(await text(await s.use.get("k", [])), "late");
  await set;
});

const count = (dir) => readdirSync(dir, { recursive: true, withFileTypes: true }).filter((e) => e.isFile()).length;

test("the store stays under its bound and drops what was not read for longest", async () => {
  const st = new Store(fresh(), { maxBytes: 400 * 4096, probation: 0 });
  for (let i = 0; i < 400; i++) {
    await st.set("n", `k${i}`, "x");
    await st.get("n", `k${i}`); // asked for again: kept
    const at = new Date(Date.now() - 3_000_000 + i * 1000);
    const f = st.file("kept", "n", `k${i}`);
    if (existsSync(f)) utimesSync(f, at, at);
  }
  await st.sweep();
  const n = count(st.dir);
  assert.ok(n <= 300 && n > 200, `${n} files`);
  assert.equal(await st.get("n", "k0"), null);
  assert.equal(await st.get("n", "k399"), "x");
  await st.set("n", "k399", "y".repeat(100 * 4096)); // too large: the old value goes too
  assert.equal(await st.get("n", "k399"), null);
});

test("a flood of new entries only displaces itself", async () => {
  const st = new Store(fresh(), { maxBytes: 200 * 4096, probation: 50 });
  await st.set("n", "useful", "u");
  await st.set("n", "renewed", "r1");
  await sleep(60);
  await st.set("n", "renewed", "r2"); // ISR made it again
  assert.equal(await st.get("n", "useful"), "u");
  await st.get("n", "renewed");
  for (let i = 0; i < 300; i++) await st.set("n", `flood${i}`, "x");
  await st.sweep();
  assert.equal(await st.get("n", "useful"), "u");
  assert.equal(await st.get("n", "renewed"), "r2");
  assert.ok(count(st.dir) <= 52, `${count(st.dir)} files`);
});

test("trimming keeps up while the server is busy", async () => {
  const st = new Store(fresh(), { maxBytes: 800 * 4096 }); // 200 on probation
  let busy = true;
  const spin = () => {
    for (const end = performance.now() + 10; performance.now() < end; );
    if (busy) setImmediate(spin); // every turn of the event loop takes 10 ms, as when rendering
  };
  spin();
  let most = 0;
  await Promise.all(
    Array.from({ length: 16 }, async (_, w) => {
      for (let i = w; i < 1200; i += 16) {
        await st.set("n", `flood${i}`, "x");
        if (i % 50 === 0) most = Math.max(most, count(st.dir));
      }
    }),
  );
  busy = false;
  assert.ok(most <= 400, `${most} files at once`);
});

test("pictures are trimmed with their directories", async () => {
  const dir = fresh();
  for (let i = 0; i < 20; i++) {
    mkdirSync(join(dir, `p${i}`));
    writeFileSync(join(dir, `p${i}`, "x.webp"), "x");
    utimesSync(join(dir, `p${i}`, "x.webp"), i, i);
  }
  await trim(dir, 10 * 4096, { dropDirs: true });
  assert.deepEqual(readdirSync(dir).sort(), ["p12", "p13", "p14", "p15", "p16", "p17", "p18", "p19"]);
});

test("pictures are left to Next when it has a limit, and trimmed when not", async () => {
  const app = fresh();
  mkdirSync(join(app, ".next"));
  const config = (images) => writeFileSync(join(app, ".next/required-server-files.json"), JSON.stringify({ config: { images } }));
  assert.equal(nextBoundsImages(app), false);
  config({ deviceSizes: [] });
  assert.equal(nextBoundsImages(app), false);
  config({ maximumDiskCacheSize: 0 }); // the app stores none
  assert.equal(nextBoundsImages(app), true);

  const dir = join(app, "images");
  for (let i = 0; i < 20; i++) {
    mkdirSync(join(dir, `p${i}`), { recursive: true });
    writeFileSync(join(dir, `p${i}`, "x.webp"), "x");
  }
  boundImages(dir, 10 * 4096, 20);
  const { setTimeout: wait } = await import("node:timers/promises");
  while (readdirSync(dir).length > 10) await wait(20); // the test runner ends it if it never happens
  assert.equal(readdirSync(dir).length, 8);
});

test("a handler made without a server dir says nothing and does not spoil the next", () => {
  const js = `
    const { Tags, Store, incrementalCache } = require(${JSON.stringify(impl)});
    const root = ${JSON.stringify(fresh())}, path = require("node:path");
    const tags = new Tags(path.join(root, "tags"));
    const C = incrementalCache({ store: new Store(root), tags, build: "b" });
    const h = { "x-prerender-revalidate": ${JSON.stringify(SECRET)} };
    new C({ _requestHeaders: {} });
    console.log(new C({ _requestHeaders: h }).onDemand, new C({ _requestHeaders: h, serverDistDir: ${JSON.stringify(join(import.meta.dirname, "..", "testdata", "next-server", "server"))} }).onDemand);`;
  assert.equal(execFileSync("sh", ["-c", 'exec "$0" -e "$1" 2>&1', process.execPath, js], { encoding: "utf8" }).trim(), "false true");
});

test("a made up x-prerender-revalidate invalidates nothing and leaves no line", async () => {
  const root = fresh();
  const [a, b] = [slot(root, "b1"), slot(root, "b2")];
  await b.isr().set("/p", { kind: "PAGES", html: "old", pageData: {} });
  await sleep(2);
  const log = () => readdirSync(join(root, "tags")).map((f) => readFileSync(join(root, "tags", f), "utf8")).join("");
  for (const v of ["x", "", SECRET.slice(1), SECRET + "x", SECRET.toUpperCase(), [SECRET], undefined]) {
    await a.isr({ "x-prerender-revalidate": v }).set("/p", { kind: "PAGES", html: "new", pageData: {} });
  }
  assert.equal(log(), "");
  assert.equal((await b.isr().get("/p", { kind: "PAGES" })).value.html, "old");
  await a.isr({ "x-prerender-revalidate": SECRET }).set("/" + "long".repeat(2000), { kind: "PAGES", html: "new", pageData: {} });
  assert.ok(log().length < 200, "a line's length must not depend on the path");
});

test("a corrupt entry, a wrong key and a read only store are misses, not errors", async () => {
  const s = slot(fresh());
  await s.store.set("n", "k", "v");
  writeFileSync(s.store.file("new", "n", "k"), "garbage");
  assert.equal(await s.store.get("n", "k"), null);
  await s.store.set("n", "k", "v");
  mkdirSync(join(s.store.file("new", "n", "other"), ".."), { recursive: true });
  writeFileSync(s.store.file("new", "n", "other"), readFileSync(s.store.file("new", "n", "k")));
  assert.equal(await s.store.get("n", "other"), null);
  const seg = join(s.store.dir, "new");
  for (const d of readdirSync(seg)) chmodSync(join(seg, d), 0o500);
  chmodSync(seg, 0o500);
  await s.store.set("n", "new", "v");
  assert.equal(await s.store.get("n", "new"), null);
  chmodSync(seg, 0o700);
});

test("invalidating a few tags for ever forgets nothing", () => {
  const dir = join(fresh(), "tags");
  const opts = { maxFile: 2000 };
  const [a, b] = [new Tags(dir, opts), new Tags(dir, opts)];
  a.update(["once"]);
  a.update(["soft"], { expire: 1000 });
  const once = a.expiredAt(["once"]);
  for (let i = 0; i < 1000; i++) (i % 2 ? a : b).update([`busy-${i % 5}`]);
  for (const t of [a, b, new Tags(dir, opts)]) {
    t.sync();
    assert.equal(t.expiredAt([]), 0, "entries without an invalidated tag stay valid");
    assert.equal(t.expiredAt(["once"]), once);
    assert.ok(t.stale(["soft"], 1) && t.expiredAt(["soft"]) === 0);
    assert.ok(t.expiredAt(["busy-4"]) > once);
  }
  assert.ok(readdirSync(dir).length <= 3, readdirSync(dir).join());
});

test("too many different tags: bounded, and what was given up counts as invalidated", () => {
  const dir = join(fresh(), "tags");
  const opts = { maxFile: 2000 };
  const [a, b] = [new Tags(dir, opts), new Tags(dir, opts)];
  a.update(["first"]);
  const first = a.expiredAt(["first"]);
  for (let i = 0; i < 300; i++) (i % 2 ? a : b).update([`tag-${i}`]);
  a.sync();
  b.sync();
  assert.ok(readdirSync(dir).length <= 3 && a.map.size < 300);
  for (const t of [a, b, new Tags(dir, opts)]) {
    assert.ok(t.expiredAt([]) >= first);
    assert.ok(t.expiredAt(["tag-299"]) > t.expiredAt([]));
  }
});

test("a line still being written waits, a damaged one invalidates everything", () => {
  const dir = join(fresh(), "tags");
  const t = new Tags(dir);
  appendFileSync(join(dir, "tags-0.log"), '["x",5,0,');
  t.sync();
  assert.equal(t.expiredAt(["x"]), 0);
  appendFileSync(join(dir, "tags-0.log"), "0]\n");
  t.sync();
  assert.equal(t.expiredAt(["x"]), 5);
  appendFileSync(join(dir, "tags-0.log"), "}{\n");
  t.sync();
  assert.ok(t.expiredAt([]) > 5);
});

test("two processes that invalidate at once lose nothing", async () => {
  const dir = join(fresh(), "tags");
  const run = (p) => `const {Tags}=require(${JSON.stringify(impl)});const t=new Tags(${JSON.stringify(dir)},{maxFile:20000});for(let i=0;i<500;i++)t.update(["${p}"+i])`;
  const { spawn } = await import("node:child_process");
  const codes = await Promise.all(["a", "b"].map((p) => new Promise((r) => spawn(process.execPath, ["-e", run(p)]).on("exit", r))));
  assert.deepEqual(codes, [0, 0]);
  const t = new Tags(dir, { maxFile: 200000 });
  for (const p of ["a", "b"]) for (let i = 0; i < 500; i++) assert.ok(t.map.has(p + i), p + i);
});

test("without a cache directory, or with one it cannot use, Next's own handler is used", () => {
  const dir = fresh();
  for (const [f, body] of [
    ["node_modules/next/dist/server/lib/incremental-cache/file-system-cache.js", 'exports.default = class Own {};'],
    ["node_modules/next/dist/server/lib/cache-handlers/default.js", "exports.default = (n) => ({ own: n });"],
    [".hanrel/build.cjs", 'module.exports = { id: "b" };'],
    [".hanrel/file", ""],
  ]) {
    mkdirSync(join(dir, f, ".."), { recursive: true });
    writeFileSync(join(dir, f), body);
  }
  for (const f of ["next-cache.cjs", "next-isr.cjs", "next-use-cache.cjs", "next-none.cjs"]) writeFileSync(join(dir, ".hanrel", f), readFileSync(join(import.meta.dirname, f)));
  const run = (env) => execFileSync(process.execPath, ["-e", 'console.log(require("./.hanrel/next-isr.cjs").name || "", require("./.hanrel/next-use-cache.cjs").own)'], { cwd: dir, env: { ...process.env, ...env }, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
  assert.equal(run({ NEXT_PHASE: "phase-production-build" }), "Own 52428800");
  assert.equal(run({}), "HanrelMemoryCache 52428800");
  assert.equal(run({ HANREL_NEXT_CACHE: join(dir, ".hanrel/file") }), "HanrelMemoryCache 52428800");
  assert.equal(run({ HANREL_NEXT_CACHE: join(dir, "cache") }), "HanrelIncrementalCache undefined");
  assert.equal(run({ NEXT_RUNTIME: "edge" }), "undefined");
});

test("files of earlier builds are served next to the new ones, within bounds", async () => {
  const kept = join(fresh(), "static");
  const deploy = (id, name, body = id, opts) => {
    const own = join(fresh(), "static");
    mkdirSync(join(own, "chunks"), { recursive: true });
    writeFileSync(join(own, "chunks", name), body);
    writeFileSync(join(own, "chunks", "same.js"), id);
    keepStatic(own, kept, id, opts);
    return { own, has: readdirSync(join(own, "chunks")).sort() };
  };
  deploy("b1", "one.js");
  await sleep(10);
  const two = deploy("b2", "two.js");
  assert.deepEqual(two.has, ["one.js", "same.js", "two.js"]);
  assert.equal(readFileSync(join(two.own, "chunks/same.js"), "utf8"), "b2", "an old file never replaces a new one");
  await sleep(10);
  assert.deepEqual(deploy("b3", "three.js", "x", { keep: 1 }).has, ["same.js", "three.js", "two.js"]);
  assert.deepEqual(readdirSync(kept).sort(), ["b2", "b3"]);
  await sleep(10);
  assert.deepEqual(deploy("b4", "four.js", "x".repeat(100), { maxBytes: 50 }).has, ["four.js", "same.js"]);
});
