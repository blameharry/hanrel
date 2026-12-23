"use strict";
// hanrel's cache for a Next.js app, copied into the app's image as
// .hanrel/next-cache.cjs. It keeps what Next caches in a directory that
// outlives the container and that the old and the new container of a deploy
// share: rendered pages and fetch data (the cacheHandler option) and "use
// cache" entries (cacheHandlers). Every failure is a cache miss: a broken or
// full disk slows the app down but never fails a request.
//
// Visitors choose paths, queries and headers, so none of that may decide what
// others get from the cache: a flood of new entries cannot displace the ones in
// use (Store), and only the app can invalidate (Tags, isRevalidation).
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const v8 = require("node:v8");

const MB = 1 << 20;

// now is the clock Next stamps its own entries with.
const now = () => performance.timeOrigin + performance.now();

let warned = 0;
function warn(what, err) {
  if (Date.now() - warned < 60_000) return;
  warned = Date.now();
  console.warn(`hanrel cache: ${what}: ${err?.message ?? err}`);
}

// Tags is the record of which tags were invalidated and when, shared through
// numbered append only files: a writer never touches what another one wrote.
// A line is [tag, at, stale, expireAt]: at once expired when stale is 0, else
// stale from at on and expired from expireAt on (0 is never). A new file starts
// with everything still known, so dropping the oldest forgets nothing. Only
// when that is too much are the oldest invalidations given up: then what was
// stored before them counts as invalidated (floor).
class Tags {
  constructor(dir, { maxFile = 2 * MB, keep = 3, onChange = () => {}, clock = now } = {}) {
    Object.assign(this, { dir, maxFile, keep, onChange, clock });
    fs.mkdirSync(dir, { recursive: true });
    this.load();
  }

  file(n) {
    return path.join(this.dir, `tags-${n}.log`);
  }

  load() {
    const ns = fs.readdirSync(this.dir).flatMap((f) => /^tags-(\d+)\.log$/.exec(f)?.[1] ?? []).map(Number).sort((a, b) => a - b);
    this.map = new Map();
    this.floor = 0;
    this.first = Math.max(ns[0] ?? 0, (ns.at(-1) ?? 0) - this.keep + 1);
    this.n = this.first;
    this.pos = new Map();
    this.sync();
  }

  // sync reads what was appended since the last call. A writer may still be
  // appending to the file before the newest, so that one is read as well.
  sync() {
    for (;;) {
      this.read(this.n - 1);
      this.read(this.n);
      if (!fs.existsSync(this.file(this.n + 1))) return;
      this.n++;
      if (this.n - this.first >= this.keep) return this.load(); // from the newer files, so memory stays bounded too
    }
  }

  read(n) {
    if (n < this.first) return;
    const pos = this.pos.get(n) ?? 0;
    let fd;
    try {
      const { size } = fs.statSync(this.file(n));
      if (size <= pos) return;
      const buf = Buffer.alloc(size - pos);
      fd = fs.openSync(this.file(n), "r");
      const got = fs.readSync(fd, buf, 0, buf.length, pos);
      const end = buf.subarray(0, got).lastIndexOf(10) + 1; // a line still being written waits
      for (const line of buf.toString("utf8", 0, end).split("\n")) {
        if (line === "") continue;
        try {
          this.apply(JSON.parse(line));
        } catch {
          this.floor = this.clock(); // a damaged line may have named any tag
        }
      }
      this.pos.set(n, pos + end);
    } catch (err) {
      if (err.code !== "ENOENT") throw err;
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }
  }

  apply([tag, at, stale, expireAt]) {
    if (tag === "") {
      this.floor = Math.max(this.floor, at);
      return;
    }
    const t = this.map.get(tag) ?? { stale: 0, expired: 0, expireAt: 0 };
    if (stale) {
      if (t.expireAt && t.expireAt <= at) t.expired = Math.max(t.expired, t.expireAt);
      t.stale = Math.max(t.stale, at);
      t.expireAt = expireAt;
    } else {
      t.expired = Math.max(t.expired, at);
    }
    this.map.set(tag, t);
    this.onChange(tag, t);
  }

  // update invalidates tags at once, or with durations the way
  // revalidateTag(tag, profile) does: served stale until expire seconds passed.
  update(tags, durations) {
    if (tags.length === 0) return;
    const at = this.clock();
    const lines = tags.map((t) => [t, at, durations ? 1 : 0, durations?.expire !== undefined ? at + durations.expire * 1000 : 0]);
    try {
      this.sync();
      let size = 0;
      try {
        ({ size } = fs.statSync(this.file(this.n)));
      } catch {}
      if (size >= this.maxFile) {
        const tmp = path.join(this.dir, `${process.pid}-${crypto.randomBytes(4).toString("hex")}.tmp`);
        try {
          fs.writeFileSync(tmp, this.snapshot());
          fs.linkSync(tmp, this.file(this.n + 1)); // whole or not at all, and the first of two wins
        } catch (err) {
          if (err.code !== "EEXIST") throw err;
        } finally {
          fs.rmSync(tmp, { force: true });
        }
        fs.rmSync(this.file(this.n + 1 - this.keep), { force: true });
        this.sync();
      }
      fs.appendFileSync(this.file(this.n), lines.map((l) => JSON.stringify(l) + "\n").join(""));
      this.sync();
    } catch (err) {
      warn("an invalidation is known to this container only", err);
      for (const l of lines) this.apply(l);
    }
  }

  // snapshot is what is known as lines, the newest invalidations first to fit
  // into half a file. A line another container appends meanwhile is not lost:
  // it is in a file that is kept, and in the next snapshot.
  snapshot() {
    const last = (t) => Math.max(t.expired, t.stale);
    let floor = this.floor;
    let size = 0;
    const lines = [];
    for (const [tag, t] of [...this.map].sort((a, b) => last(b[1]) - last(a[1]))) {
      let l = "";
      if (t.expired) l += JSON.stringify([tag, t.expired, 0, 0]) + "\n";
      if (t.stale) l += JSON.stringify([tag, t.stale, 1, t.expireAt]) + "\n";
      size += Buffer.byteLength(l);
      if (size > this.maxFile / 2) {
        floor = Math.max(floor, last(t));
        break;
      }
      lines.push(l);
    }
    return JSON.stringify(["", floor, 0, 0]) + "\n" + lines.join("");
  }

  // expiredAt is when the latest expiry of any of tags was, 0 for never.
  expiredAt(tags) {
    const t0 = this.clock();
    let max = this.floor;
    for (const tag of tags) {
      const t = this.map.get(tag);
      if (t) max = Math.max(max, t.expired, t.expireAt <= t0 ? t.expireAt : 0);
    }
    return max;
  }

  stale(tags, since) {
    return tags.some((tag) => (this.map.get(tag)?.stale ?? 0) >= since);
  }
}

// trim deletes the files in the directories of dir that were not used for
// longest, once they are over maxBytes together, down to 80% of it. A small
// file counts as a block, so their number is bounded too. It works in slices of
// a few milliseconds: with one file for each turn of the event loop it would
// stand still in a flood, when it matters most.
// ponytail: lists every file each time; keep an index if caches get large.
async function trim(dir, maxBytes, { dropDirs = false } = {}) {
  let slice = performance.now();
  let n = 0;
  const pause = async () => {
    if (++n % 200 !== 0 || performance.now() - slice < 5) return; // at least 200 files a turn, however slow the machine
    await new Promise(setImmediate);
    slice = performance.now();
  };
  // Another container may trim at the same time: what is gone is gone.
  const quiet = (f, none) => {
    try {
      return f();
    } catch {
      return none;
    }
  };
  const files = [];
  let total = 0;
  for (const d of quiet(() => fs.readdirSync(dir), [])) {
    for (const name of quiet(() => fs.readdirSync(path.join(dir, d)), [])) {
      await pause();
      const file = path.join(dir, d, name);
      const st = quiet(() => fs.statSync(file));
      if (!st) continue;
      if (name.endsWith(".tmp") && Date.now() - st.mtimeMs > 3_600_000) {
        quiet(() => fs.rmSync(file, { force: true }));
        continue;
      }
      const size = Math.max(st.size, 4096);
      total += size;
      files.push({ file, size, at: st.mtimeMs });
    }
  }
  if (total <= maxBytes) return;
  files.sort((a, b) => a.at - b.at);
  for (const f of files) {
    if (total <= maxBytes * 0.8) break;
    await pause();
    if (quiet(() => fs.rmSync(f.file, { force: true }) === undefined, false)) total -= f.size;
    if (dropDirs) quiet(() => fs.rmdirSync(path.dirname(f.file)));
  }
}

// Store keeps entries as files, at most maxBytes of them. An entry is written
// aside and renamed, so a reader sees a whole one or none.
//
// Visitors can make entries: one for each path of an open dynamic route, or
// each query an app caches by. So a new entry is on probation in "new", which
// has a quarter of the room, and moves to "kept" once it is still asked for a
// while after it was made. A flood of paths asked for once only replaces itself.
class Store {
  constructor(root, { maxBytes = 512 * MB, probation = 60_000 } = {}) {
    Object.assign(this, { dir: path.join(root, "entries"), maxBytes, probation, written: 0 });
    for (const seg of ["new", "kept"]) {
      fs.mkdirSync(path.join(this.dir, seg), { recursive: true });
      fs.accessSync(path.join(this.dir, seg), fs.constants.W_OK);
    }
    setTimeout(() => this.sweep(), 30_000).unref();
  }

  file(seg, ns, key) {
    const h = crypto.createHash("sha256").update(`${ns}\0${key}`).digest("hex");
    return path.join(this.dir, seg, h.slice(0, 2), h);
  }

  async read(seg, ns, key) {
    const file = this.file(seg, ns, key);
    let f;
    try {
      f = await fs.promises.open(file);
      const { mtimeMs } = await f.stat();
      const e = v8.deserialize(await f.readFile());
      if (e.ns !== ns || e.key !== key) return null;
      if (Date.now() - mtimeMs > 60_000) await fs.promises.utimes(file, new Date(), new Date()).catch(() => {}); // in use: trimmed last
      return e;
    } catch (err) {
      if (err.code !== "ENOENT") warn("read", err);
      return null;
    } finally {
      await f?.close().catch(() => {});
    }
  }

  async get(ns, key) {
    const kept = await this.read("kept", ns, key);
    if (kept) return kept.data;
    const e = await this.read("new", ns, key);
    if (!e) return null;
    if (Date.now() - e.born >= this.probation && (await this.keep(e))) await this.forget("new", e);
    return e.data;
  }

  async set(ns, key, data) {
    const e = { ns, key, born: Date.now(), data };
    if (await this.isKept(ns, key)) {
      await this.keep(e);
      return;
    }
    // Made again because someone asked for it again.
    e.born = (await this.read("new", ns, key))?.born ?? e.born;
    await this.write("new", e);
  }

  async isKept(ns, key) {
    return fs.existsSync(this.file("kept", ns, key));
  }

  // keep stores an entry that passed probation, and reports whether it did.
  keep(e) {
    return this.write("kept", e);
  }

  async forget(seg, e) {
    await fs.promises.rm(this.file(seg, e.ns, e.key), { force: true }).catch((err) => warn("remove", err));
  }

  async write(seg, e) {
    const file = this.file(seg, e.ns, e.key);
    const tmp = `${file}.${process.pid}-${crypto.randomBytes(4).toString("hex")}.tmp`;
    try {
      const buf = v8.serialize(e);
      if (buf.length > this.maxBytes / 32) {
        await fs.promises.rm(file, { force: true });
        return false;
      }
      await fs.promises.mkdir(path.dirname(file), { recursive: true });
      await fs.promises.writeFile(tmp, buf);
      await fs.promises.rename(tmp, file);
      this.written += Math.max(buf.length, 4096);
      if (this.written > this.maxBytes / 20) await this.sweep();
      return true;
    } catch (err) {
      warn("write", err);
      await fs.promises.rm(tmp, { force: true }).catch(() => {});
      return false;
    }
  }

  async sweep() {
    if (this.sweeping) return;
    this.sweeping = true;
    try {
      do {
        this.written = 0;
        await trim(path.join(this.dir, "new"), this.maxBytes / 4);
        await trim(path.join(this.dir, "kept"), (this.maxBytes * 3) / 4);
      } while (this.written > this.maxBytes / 20); // more came meanwhile
    } catch (err) {
      warn("sweep", err);
    } finally {
      this.sweeping = false;
    }
  }
}

// revalidateSecret reads what this build's server puts into the
// x-prerender-revalidate header of its own res.revalidate() requests.
let secret;
function revalidateSecret(serverDistDir) {
  if (secret === undefined && serverDistDir) { // Next 16 also makes a handler for proxy.js, without one
    try {
      secret = JSON.parse(fs.readFileSync(path.join(serverDistDir, "..", "prerender-manifest.json"), "utf8")).preview.previewModeId;
    } catch (err) {
      warn("no revalidation secret", err);
    }
  }
  return secret;
}

// isRevalidation reports whether a request is the app's own res.revalidate().
// Next leaves the header on a visitor's request, whatever its value.
function isRevalidation(headers, want) {
  const got = headers?.["x-prerender-revalidate"];
  if (typeof got !== "string" || typeof want !== "string" || want === "") return false;
  const sha = (v) => crypto.createHash("sha256").update(v).digest();
  return crypto.timingSafeEqual(sha(got), sha(want));
}

// incrementalCache makes the class for Next's cacheHandler option. Fetch data
// is shared by every build; pages belong to one build, since their HTML names
// its files. A page not stored yet is read from the build's own output by
// Next, through NextCache.
function incrementalCache({ store, tags, build, NextCache }) {
  return class HanrelIncrementalCache {
    constructor(ctx) {
      this.next = NextCache && new NextCache({ ...ctx, flushToDisk: false });
      this.onDemand = ctx._requestHeaders?.["x-prerender-revalidate"] !== undefined && isRevalidation(ctx._requestHeaders, revalidateSecret(ctx.serverDistDir));
    }

    async get(key, ctx = {}) {
      const isFetch = ctx.kind === "FETCH" || ctx.kindHint === "fetch"; // kindHint: Next 14
      try {
        tags.sync();
      } catch (err) {
        warn("read invalidations", err);
        return null;
      }
      let e = await store.get(isFetch ? "data" : `page:${build}`, key);
      if (!e && !isFetch) e = await this.next?.get(key, ctx);
      if (!e) return null;
      const header = e.value?.headers?.["x-next-cache-tags"];
      const own = isFetch ? [...(ctx.tags ?? []), ...(ctx.softTags ?? [])] : [pageTag(key), ...(typeof header === "string" ? header.split(",") : [])];
      return tags.expiredAt(own) >= e.lastModified ? null : e;
    }

    async set(key, value, ctx = {}) {
      if (ctx.fetchCache || value?.kind === "FETCH") {
        return store.set("data", key, { value: { ...value, tags: ctx.tags ?? [] }, lastModified: now() });
      }
      // res.revalidate() of the Pages Router names no tag. This one tells the
      // other container of a deploy that its own copy is out of date.
      if (this.onDemand) tags.update([pageTag(key)]);
      return store.set(`page:${build}`, key, { value, lastModified: now(), cacheControl: ctx.cacheControl });
    }

    async revalidateTag(t, durations) {
      tags.update([t].flat(), durations);
    }

    resetRequestCache() {}
  };
}

// pageTag is hashed: a key holds a path, whose length a visitor chooses.
const pageTag = (key) => `_HANREL_${crypto.createHash("sha256").update(key).digest("base64url")}`;

// useCache makes the handler for Next's cacheHandlers option.
function useCache({ store, tags, build }) {
  const ns = `use-cache:${build}`;
  const pending = new Map();
  return {
    async get(key, softTags = []) {
      await pending.get(key);
      try {
        tags.sync();
      } catch (err) {
        warn("read invalidations", err);
        return undefined;
      }
      const e = await store.get(ns, key);
      if (!e) return undefined;
      const all = [...e.tags, ...softTags];
      if (tags.expiredAt(all) >= e.timestamp) return undefined;
      const { bytes, ...entry } = e;
      if (tags.stale(all, e.timestamp)) entry.revalidate = -1; // served once more while Next renders a new one
      entry.value = new ReadableStream({
        start(c) {
          c.enqueue(new Uint8Array(bytes));
          c.close();
        },
      });
      return entry;
    },
    async set(key, pendingEntry) {
      let done;
      const p = new Promise((r) => (done = r));
      pending.set(key, p);
      try {
        const { value, tags: t, stale, timestamp, expire, revalidate } = await pendingEntry;
        if (expire === 0) return; // Next renders it on every read
        const bytes = Buffer.from(await new Response(value).arrayBuffer());
        await store.set(ns, key, { bytes, tags: t, stale, timestamp, expire, revalidate });
      } catch (err) {
        warn("use cache entry", err); // a render that failed half way is not kept
      } finally {
        done();
        if (pending.get(key) === p) pending.delete(key);
      }
    },
    async refreshTags() {
      try {
        tags.sync();
      } catch (err) {
        warn("read invalidations", err);
      }
    },
    async getExpiration(...t) {
      return tags.expiredAt(t.flat()); // Next 15 spreads the tags
    },
    async updateTags(t, durations) {
      tags.update([t].flat(), durations);
    },
    async expireTags(...t) {
      tags.update(t.flat()); // Next 15
    },
  };
}

// openStore uses the project's Redis for the entries when hanrel passes one. The
// invalidations stay in root: every container of the service has it, and they
// must not be lost when Redis is.
function openStore(root, opts) {
  const url = process.env.HANREL_NEXT_REDIS;
  if (/^redis:\/\//.test(url ?? "")) {
    try {
      const { Redis, RedisStore } = require("./next-redis.cjs");
      return new RedisStore(root, opts, new Redis(url), new URL(url).hash.slice(1), warn);
    } catch (err) {
      warn("Redis, using files", err);
    }
  }
  return new Store(root, opts);
}

// open returns the store in root, or null when there is none to use.
function open(root) {
  if (!root) return null; // next build, and images run outside hanrel
  try {
    // Next 16 looks itself whether a page's tag went stale, in this map.
    let manifest;
    try {
      ({ tagsManifest: manifest } = require("next/dist/server/lib/incremental-cache/tags-manifest.external"));
    } catch {}
    const onChange = (tag, { stale, expired }) => manifest?.set(tag, { stale, expired });
    const mb = Number(process.env.HANREL_NEXT_CACHE_MB); // for tests, and a box short of disk
    const opts = mb >= 1 ? { maxBytes: mb * MB } : {};
    return { store: openStore(root, opts), tags: new Tags(path.join(root, "tags"), { onChange }), build: require("./build.cjs").id };
  } catch (err) {
    warn("not usable, using Next's own cache", err);
    return null;
  }
}

let opened;
const shared = () => (opened ??= { it: open(process.env.HANREL_NEXT_CACHE) }).it;

// nextIncrementalCache is Next's own handler, null if this release moved it.
function nextIncrementalCache() {
  try {
    const m = require("next/dist/server/lib/incremental-cache/file-system-cache");
    return m.default ?? m;
  } catch (err) {
    warn("Next's own cache handler", err);
    return null;
  }
}

function nextUseCache() {
  try {
    return require("next/dist/server/lib/cache-handlers/default").default(50 * MB); // Next 16
  } catch {
    return require("next/dist/server/lib/cache-handlers/default.external").default; // Next 15
  }
}

module.exports = {
  Tags,
  Store,
  trim,
  incrementalCache,
  useCache,
  isr() {
    const NextCache = nextIncrementalCache();
    const s = shared();
    if (s) return incrementalCache({ ...s, NextCache });
    if (!NextCache) return require("./next-none.cjs");
    if (process.env.NEXT_PHASE === "phase-production-build") return NextCache;
    // In memory only, which Next bounds: on disk it would keep every page and
    // fetch result for ever, in the container.
    return class HanrelMemoryCache extends NextCache {
      constructor(ctx) {
        super({ ...ctx, flushToDisk: false });
      }
    };
  },
  use() {
    const s = shared();
    return s ? useCache(s) : nextUseCache();
  },
};
