"use strict";
// A Redis of the project as a place for cache entries, for a service that asks
// for it (nextCacheRedis). It may hold the app's own data, so the cache only
// names keys below its prefix, all with a TTL, and takes at most a quarter of the
// memory. When Redis is full that quarter still costs the app keys of its own,
// which is why this is off by default. It is never needed: an entry that cannot
// be there is a file, as without Redis.
const crypto = require("node:crypto");
const net = require("node:net");
const v8 = require("node:v8");
const { Store } = require("./next-cache.cjs");

const PREFIX = "hanrel:next:";
const TTL = 86_400; // seconds, from the last read

// PUT stores an entry and drops the ones not read for longest once the entries
// of all services on this Redis are over the budget. The index has a TTL too.
// KEYS: entry, index by last use, sizes. ARGV: value, name, now, budget, ttl.
const PUT = `
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[5])
local size = #ARGV[1] + 256
local total = redis.call('HINCRBY', KEYS[3], '', size - tonumber(redis.call('HGET', KEYS[3], ARGV[2]) or 0))
redis.call('HSET', KEYS[3], ARGV[2], size)
redis.call('ZADD', KEYS[2], ARGV[3], ARGV[2])
while total > tonumber(ARGV[4]) do
  local old = redis.call('ZPOPMIN', KEYS[2])[1]
  if not old then redis.call('DEL', KEYS[3]) break end
  redis.call('DEL', '${PREFIX}e:' .. old)
  total = redis.call('HINCRBY', KEYS[3], '', -tonumber(redis.call('HGET', KEYS[3], old) or 0))
  redis.call('HDEL', KEYS[3], old)
end
redis.call('EXPIRE', KEYS[2], ARGV[5])
redis.call('EXPIRE', KEYS[3], ARGV[5])
return total`;

// TOUCH notes that an entry was read, and lists it again if Redis evicted the
// index: otherwise it would live on uncounted.
// KEYS: entry, index by last use, sizes. ARGV: name, now, ttl.
const TOUCH = `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
if redis.call('HEXISTS', KEYS[3], ARGV[1]) == 0 then
  local size = redis.call('STRLEN', KEYS[1]) + 256
  redis.call('HSET', KEYS[3], ARGV[1], size)
  redis.call('HINCRBY', KEYS[3], '', size)
end
redis.call('ZADD', KEYS[2], ARGV[2], ARGV[1])
redis.call('EXPIRE', KEYS[2], ARGV[3])
redis.call('EXPIRE', KEYS[3], ARGV[3])
return 1`;

// parse reads one RESP2 reply at pos: [value, end], or null while it is not
// whole. An error reply is returned as an Error.
function parse(buf, pos) {
  const eol = buf.indexOf("\r\n", pos);
  if (eol < 0) return null;
  const line = buf.toString("latin1", pos + 1, eol);
  const next = eol + 2;
  switch (buf[pos]) {
    case 43: // +
      return [line, next];
    case 45: // -
      return [new Error(line), next];
    case 58: // :
      return [Number(line), next];
    case 36: { // $
      const n = Number(line);
      if (n < 0) return [null, next];
      return buf.length < next + n + 2 ? null : [buf.subarray(next, next + n), next + n + 2];
    }
    case 42: { // *
      const list = [];
      let at = next;
      for (let i = 0; i < Number(line); i++) {
        const r = parse(buf, at);
        if (!r) return null;
        list.push(r[0]);
        at = r[1];
      }
      return [list, at];
    }
  }
  throw new Error("not a Redis reply");
}

// Redis is a client for one connection. A command fails when Redis is slow; then
// the connection is given up, since a late reply would answer the next command,
// and every command fails at once for a while, so a dead Redis costs the app one
// timeout and not one for each request.
class Redis {
  constructor(url, { timeout = 250, rest = 5000 } = {}) {
    const u = new URL(url);
    Object.assign(this, { timeout, rest, restUntil: 0, pending: [], host: u.hostname, port: Number(u.port) || 6379 });
    this.hello = [];
    if (u.password) this.hello.push(["AUTH", decodeURIComponent(u.username) || "default", decodeURIComponent(u.password)]);
    const db = u.pathname.slice(1);
    if (db && db !== "0") this.hello.push(["SELECT", db]);
  }

  connect() {
    const socket = net.connect({ host: this.host, port: this.port, noDelay: true });
    socket.unref();
    this.socket = socket;
    let chunks = [];
    socket.on("data", (d) => {
      if (socket !== this.socket) return;
      chunks.push(d);
      try {
        const buf = chunks.length === 1 ? d : Buffer.concat(chunks);
        let pos = 0;
        for (let r; pos < buf.length && (r = parse(buf, pos)); pos = r[1]) {
          const p = this.pending.shift();
          if (!p) throw new Error("a reply nobody asked for");
          p.done(r[0]);
        }
        chunks = pos < buf.length ? [buf.subarray(pos)] : [];
      } catch (err) {
        this.drop(err);
      }
    });
    socket.on("error", (err) => socket === this.socket && this.drop(err));
    socket.on("close", () => socket === this.socket && this.drop(new Error("connection closed")));
    // A refused login fails every later command by itself.
    for (const c of this.hello) this.send(c).catch(() => {});
  }

  drop(err) {
    const { pending, socket } = this;
    this.pending = [];
    this.socket = null;
    this.restUntil = Date.now() + this.rest;
    socket?.destroy();
    for (const p of pending) p.done(err);
  }

  send(args) {
    return new Promise((resolve, reject) => {
      let timer;
      const done = (v) => {
        clearTimeout(timer);
        if (v instanceof Error) reject(v);
        else resolve(v);
      };
      const entry = { done };
      // A timer that fires late means that rendering held up this process, not
      // Redis: the command gets its time again, a few times at most.
      const wait = (again) => {
        const due = performance.now() + this.timeout;
        timer = setTimeout(() => {
          if (again > 0 && performance.now() - due > this.timeout / 5) return wait(again - 1);
          setImmediate(() => this.pending.includes(entry) && this.drop(new Error("Redis is slow")));
        }, this.timeout);
        timer.unref();
      };
      wait(4);
      this.pending.push(entry);
      const parts = [`*${args.length}\r\n`];
      for (const a of args) {
        const b = Buffer.isBuffer(a) ? a : Buffer.from(String(a));
        parts.push(`$${b.length}\r\n`, b, "\r\n");
      }
      this.socket.write(Buffer.concat(parts.map((p) => (Buffer.isBuffer(p) ? p : Buffer.from(p)))));
    });
  }

  async command(...args) {
    if (Date.now() < this.restUntil) throw new Error("Redis is resting");
    if (this.pending.length > 1000) throw new Error("too many commands wait for Redis");
    if (!this.socket) this.connect();
    return this.send(args);
  }
}

// RedisStore is Store with the entries that passed probation in Redis: what a
// flood of made up paths brings in never gets there. An entry is in one place;
// it is a file while Redis cannot take it, and moves when it is stored again.
class RedisStore extends Store {
  constructor(root, opts, redis, id, warn = () => {}) {
    super(root, opts);
    Object.assign(this, { redis, id, warn, touched: new Map() });
  }

  name(ns, key) {
    return crypto.createHash("sha256").update(`${this.id}\0${ns}\0${key}`).digest("base64url");
  }

  // ask is a command whose failure is no answer.
  async ask(...args) {
    try {
      return await this.redis.command(...args);
    } catch (err) {
      this.warn("Redis, using files", err);
      return undefined;
    }
  }

  async read(seg, ns, key) {
    if (seg === "kept") {
      const buf = await this.ask("GETEX", `${PREFIX}e:${this.name(ns, key)}`, "EX", TTL);
      if (buf) {
        try {
          const e = v8.deserialize(buf);
          if (e.id === this.id && e.ns === ns && e.key === key) {
            this.touch(this.name(ns, key));
            return e;
          }
        } catch (err) {
          this.warn("Redis entry", err);
        }
      }
    }
    return super.read(seg, ns, key);
  }

  // touch runs at most once a minute for an entry.
  touch(name) {
    const at = Date.now();
    if (at - (this.touched.get(name) ?? 0) < 60_000) return;
    if (this.touched.size > 10_000) this.touched.clear();
    this.touched.set(name, at);
    void this.ask("EVAL", TOUCH, 3, `${PREFIX}e:${name}`, `${PREFIX}lru`, `${PREFIX}size`, name, at, TTL);
  }

  // budget is a quarter of what Redis may use, and 64 MB when it has no limit.
  // It is asked again now and then, since a Redis can be resized; the next entry
  // stored brings the rest down to it. Eviction is not relied on: it would take
  // the app's keys as gladly as the cache's.
  async budget() {
    if (this.max === undefined || Date.now() - this.maxAt > 300_000) {
      const r = await this.redis.command("CONFIG", "GET", "maxmemory");
      this.max = Math.floor((Number(r?.[1]) || 256 << 20) / 4);
      this.maxAt = Date.now();
    }
    return this.max;
  }

  async keep(e) {
    const name = this.name(e.ns, e.key);
    const entry = `${PREFIX}e:${name}`;
    const buf = v8.serialize({ ...e, id: this.id });
    try {
      const max = await this.budget();
      if (buf.length <= Math.min(1 << 20, max / 16)) {
        await this.redis.command("EVAL", PUT, 3, entry, `${PREFIX}lru`, `${PREFIX}size`, buf, name, Date.now(), max, TTL);
        await this.forget("kept", e);
        return true;
      }
      await this.redis.command("DEL", entry); // too large now: a file
    } catch (err) {
      this.warn("Redis, using files", err); // down, slow, or full of what it may not evict
    }
    return super.keep(e);
  }

  async isKept(ns, key) {
    return (await this.ask("EXISTS", `${PREFIX}e:${this.name(ns, key)}`)) === 1 || super.isKept(ns, key);
  }
}

module.exports = { Redis, RedisStore, parse, PREFIX };
