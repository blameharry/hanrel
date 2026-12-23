// The Redis store. The tests that need a server run with HANREL_TEST_REDIS, the
// URL of one that may be emptied.
import { after, test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readdirSync } from "node:fs";
import { createRequire } from "node:module";
import net from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

const require = createRequire(import.meta.url);
const { Tags, incrementalCache } = require("./next-cache.cjs");
const { Redis, RedisStore, parse, PREFIX } = require("./next-redis.cjs");

const fresh = () => mkdtempSync(join(tmpdir(), "next-redis-"));
const files = (st, seg) => readdirSync(join(st.dir, seg), { recursive: true, withFileTypes: true }).filter((e) => e.isFile()).length;
// A real server gets time: a slow machine must not look like a slow Redis.
const store = (url, { root = fresh(), id = "s_1", probation = 0, ...client } = {}) => new RedisStore(root, { probation }, new Redis(url, { timeout: 30_000, ...client }), id);

// kept stores a value and asks for it again, which ends its probation.
async function kept(st, key, value) {
  await st.set("n", key, value);
  assert.deepEqual(await st.get("n", key), value);
}

async function server(onData) {
  const sockets = new Set();
  const s = net.createServer((c) => {
    sockets.add(c);
    c.on("error", () => {});
    c.on("data", (d) => onData(c, d));
  });
  await new Promise((r) => s.listen(0, "127.0.0.1", r));
  after(() => (sockets.forEach((c) => c.destroy()), s.close()));
  return `redis://127.0.0.1:${s.address().port}/0`;
}

test("replies are read whole, however they arrive", () => {
  const all = Buffer.from("*3\r\n$3\r\na\r\n\r\n:-5\r\n*2\r\n$-1\r\n+OK\r\n");
  for (let i = 0; i < all.length; i++) assert.equal(parse(all.subarray(0, i), 0), null, `${i} bytes`);
  const [v, end] = parse(all, 0);
  assert.equal(v[0].toString(), "a\r\n");
  assert.deepEqual([v[1], v[2], end], [-5, [null, "OK"], all.length]);
  assert.ok(parse(Buffer.from("-OOM no\r\n"), 0)[0] instanceof Error);
  assert.throws(() => parse(Buffer.from("HTTP/1.1 200\r\n"), 0));
});

test("Redis down, slow or not Redis: files are used, and it is tried once", async () => {
  for (const [what, url] of [
    ["down", "redis://127.0.0.1:1/0"],
    ["silent", await server(() => {})],
    ["garbage", await server((c) => c.write("HTTP/1.1 400 Bad Request\r\n\r\n"))],
    ["closing", await server((c) => c.destroy())],
  ]) {
    const st = store(url, { timeout: 100, rest: 3_600_000 });
    let tried = 0;
    const connect = st.redis.connect;
    st.redis.connect = function () {
      tried++;
      return connect.call(this);
    };
    await Promise.all(Array.from({ length: 50 }, (_, i) => kept(st, `k${i}`, i)));
    for (let i = 0; i < 50; i++) assert.equal(await st.get("n", `k${i}`), i, what);
    assert.equal(tried, 1, what); // so it cost one timeout, not one for each request
    assert.equal(files(st, "kept"), 50, what);
  }
});

test("a reply that waited while the process was busy is not a slow Redis", async () => {
  const r = new Redis(await server((c) => c.write("+PONG\r\n")), { timeout: 500 });
  const busy = () => {
    for (const end = performance.now() + 750; performance.now() < end; );
  };
  let p = r.command("PING");
  busy(); // before it is even connected
  assert.equal(await p, "PONG");
  p = r.command("PING");
  setImmediate(busy);
  assert.equal(await p, "PONG");
});

test("a Redis that never answers is given up even when the process is always busy", async () => {
  const r = new Redis(await server(() => {}), { timeout: 20 });
  let on = true;
  (function spin() {
    for (const end = performance.now() + 40; performance.now() < end; );
    if (on) setImmediate(spin);
  })();
  await assert.rejects(r.command("PING"), /slow/); // it ends at all
  on = false;
});

const url = process.env.HANREL_TEST_REDIS;
const real = { skip: url ? false : "needs HANREL_TEST_REDIS" };
const admin = url && new Redis(url, { timeout: 30_000 });
const cmd = async (...a) => {
  const v = await admin.command(...a);
  return Buffer.isBuffer(v) ? v.toString() : Array.isArray(v) ? v.map(String) : v;
};
async function reset(mb = 32) {
  await cmd("FLUSHALL"); // the test's own server
  await cmd("CONFIG", "SET", "maxmemory", `${mb}mb`);
  await cmd("CONFIG", "SET", "maxmemory-policy", "volatile-lru"); // as hanrel's production Redis
}

test("an entry goes to Redis after probation, below the prefix and with a TTL", real, async () => {
  await reset();
  const root = fresh();
  const a = store(url, { root });
  const value = { html: "x", buf: Buffer.from([0, 255, 13, 10]), map: new Map([["/a", Buffer.from("s")]]) };
  await a.set("n", "k", value);
  assert.deepEqual(await cmd("KEYS", "*"), [], "a new entry is a file");
  assert.deepEqual(await a.get("n", "k"), value);
  assert.equal(files(a, "new") + files(a, "kept"), 0, "and then it is only in Redis");
  for (const k of await cmd("KEYS", "*")) {
    assert.ok(k.startsWith(PREFIX), k);
    assert.ok((await cmd("TTL", k)) > 0, `${k} has no TTL`);
  }
  // Another container of the service, another service, a preview's build.
  assert.deepEqual(await store(url, { root }).get("n", "k"), value);
  assert.equal(await store(url, { id: "s_2" }).get("n", "k"), null);
  assert.equal(await store(url).get("other", "k"), null);
});

test("a flood of new entries never reaches Redis", real, async () => {
  await reset();
  const st = store(url, { probation: 60_000 });
  for (let i = 0; i < 100; i++) {
    await st.set("n", `flood${i}`, "x");
    await st.get("n", `flood${i}`);
  }
  assert.deepEqual(await cmd("KEYS", "*"), []);
});

test("the cache keeps to its quarter and leaves the app's keys alone", real, async () => {
  await reset(32);
  for (let i = 0; i < 200; i++) await cmd("SET", `session:${i}`, "s".repeat(1000), "EX", 3600);
  await cmd("SET", "forever", "f");
  const st = store(url);
  for (let i = 0; i < 300; i++) await kept(st, `k${i}`, Buffer.alloc(100_000, i)); // 30 MB
  assert.equal(await cmd("EXISTS", ...Array.from({ length: 200 }, (_, i) => `session:${i}`), "forever"), 201);
  const total = Number(await cmd("HGET", `${PREFIX}size`, ""));
  assert.ok(total <= 8 << 20 && total > 6 << 20, `${total} bytes`);
  assert.equal(await cmd("ZCARD", `${PREFIX}lru`), (await cmd("DBSIZE")) - 201 - 2);
  assert.equal(await st.get("n", "k0"), null);
  assert.ok(await st.get("n", "k299"));
});

test("a Redis made smaller gets its room back", real, async () => {
  await reset(32);
  const st = store(url);
  for (let i = 0; i < 100; i++) await kept(st, `k${i}`, Buffer.alloc(100_000, i));
  assert.ok(Number(await cmd("HGET", `${PREFIX}size`, "")) > 6 << 20);
  await cmd("CONFIG", "SET", "maxmemory", "12mb");
  st.maxAt -= 301_000; // five minutes later
  await kept(st, "last", Buffer.alloc(100_000));
  const total = Number(await cmd("HGET", `${PREFIX}size`, ""));
  assert.ok(total <= 3 << 20 && total > 2 << 20, `${total} bytes`);
});

test("a Redis full of what it may not evict: files", real, async () => {
  await reset(8);
  await assert.rejects(async () => {
    for (let i = 0; ; i++) await cmd("SET", `own:${i}`, "o".repeat(100_000));
  }, /OOM/);
  await cmd("CONFIG", "SET", "maxmemory", "4mb"); // or a small entry might still fit
  const own = await cmd("DBSIZE");
  const st = store(url);
  await kept(st, "k", "v");
  assert.equal(await st.get("n", "k"), "v");
  assert.equal(files(st, "kept"), 1);
  assert.equal(await cmd("DBSIZE"), own);
});

test("emptied, restarted or without its index, Redis is just a miss, and the count heals", real, async () => {
  await reset();
  const st = store(url, { rest: 50 });
  await kept(st, "a", "1");
  await cmd("FLUSHALL");
  assert.equal(await st.get("n", "a"), null);
  await kept(st, "a", "2");
  await cmd("DEL", `${PREFIX}lru`, `${PREFIX}size`);
  st.touched.clear();
  assert.equal(await st.get("n", "a"), "2");
  while ((await cmd("ZCARD", `${PREFIX}lru`)) !== 1) await sleep(5); // noted beside the read, not in it
  assert.ok(Number(await cmd("HGET", `${PREFIX}size`, "")) > 256);

  await cmd("CLIENT", "KILL", "TYPE", "normal", "SKIPME", "yes");
  while ((await st.get("n", "a")) !== "2") await sleep(20); // misses until it has rested
});

test("what was invalidated while Redis was away does not come back with it", real, async () => {
  await reset();
  const root = fresh();
  const tags = new Tags(join(root, "tags"));
  const st = store(url, { root });
  const Cache = incrementalCache({ store: st, tags, build: "b" });
  const page = (html) => ({ kind: "APP_PAGE", html, headers: { "x-next-cache-tags": "t" } });
  const c = new Cache({});
  await c.set("/p", page("old"));
  await c.get("/p", { kind: "APP_PAGE" });
  assert.equal(files(st, "new"), 0, "in Redis");
  await sleep(2);
  st.redis.drop(new Error("away"));
  await c.revalidateTag("t");
  assert.equal(await c.get("/p", { kind: "APP_PAGE" }), null);
  st.redis.restUntil = 0;
  assert.equal(await c.get("/p", { kind: "APP_PAGE" }), null, "back, with the old page in it");
  await c.set("/p", page("new"));
  assert.equal((await c.get("/p", { kind: "APP_PAGE" })).value.html, "new");
});
