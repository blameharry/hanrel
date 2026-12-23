"use strict";
// hanrel's cache for a Next.js app, copied into the app's image as
// .hanrel/next-cache.cjs. It keeps what Next caches in a directory that
// outlives the container and that the old and the new container of a deploy
// share: rendered pages and fetch data (the cacheHandler option) and "use
// cache" entries (cacheHandlers). Every failure is a cache miss: a broken or
// full disk slows the app down but never fails a request.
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
// stale from at on and expired from expireAt on (0 is never).
class Tags {
  constructor(dir, { maxFile = MB, keep = 8, onChange = () => {} } = {}) {
    Object.assign(this, { dir, maxFile, keep, onChange });
    fs.mkdirSync(dir, { recursive: true });
    this.load();
  }

  file(n) {
    return path.join(this.dir, `tags-${n}.log`);
  }

  load() {
    const ns = fs.readdirSync(this.dir).flatMap((f) => /^tags-(\d+)\.log$/.exec(f)?.[1] ?? []).map(Number).sort((a, b) => a - b);
    this.map = new Map();
    this.floor = 0; // what was invalidated before this is no longer known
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
      if (this.n - this.first >= this.keep) return this.load(); // forgets the oldest file, in memory too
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
          const l = JSON.parse(line);
          if (pos === 0 && n === this.first && n > 0 && this.floor === 0) this.floor = l[1];
          this.apply(l);
        } catch {
          this.floor = now(); // a damaged line may have named any tag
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
    if (tag === "") return; // the first line of a file, which only carries its time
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
    const at = now();
    const lines = tags.map((t) => [t, at, durations ? 1 : 0, durations?.expire !== undefined ? at + durations.expire * 1000 : 0]);
    try {
      this.sync();
      let size = 0;
      try {
        ({ size } = fs.statSync(this.file(this.n)));
      } catch {}
      if (size >= this.maxFile) {
        try {
          fs.writeFileSync(this.file(this.n + 1), JSON.stringify(["", at, 0, 0]) + "\n", { flag: "wx" });
        } catch (err) {
          if (err.code !== "EEXIST") throw err;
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

  // expiredAt is when the latest expiry of any of tags was, 0 for never.
  expiredAt(tags) {
    const t0 = now();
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

// Store keeps entries as files, at most maxBytes of them, dropping the ones
// not read for longest. An entry is written aside and renamed, so a reader
// sees a whole one or none.
class Store {
  constructor(root, { maxBytes = 512 * MB } = {}) {
    this.dir = path.join(root, "entries");
    this.maxBytes = maxBytes;
    this.written = 0;
    this.seq = 0;
    fs.mkdirSync(this.dir, { recursive: true });
    fs.accessSync(this.dir, fs.constants.W_OK);
    setTimeout(() => this.sweep(), 30_000).unref();
  }

  file(ns, key) {
    const h = crypto.createHash("sha256").update(`${ns}\0${key}`).digest("hex");
    return path.join(this.dir, h.slice(0, 2), h);
  }

  async get(ns, key) {
    const file = this.file(ns, key);
    let f;
    try {
      f = await fs.promises.open(file);
      const { mtimeMs } = await f.stat();
      const e = v8.deserialize(await f.readFile());
      if (e.ns !== ns || e.key !== key) return null;
      if (Date.now() - mtimeMs > 3_600_000) await fs.promises.utimes(file, new Date(), new Date()).catch(() => {}); // in use: swept last
      return e.data;
    } catch (err) {
      if (err.code !== "ENOENT") warn("read", err);
      return null;
    } finally {
      await f?.close().catch(() => {});
    }
  }

  async set(ns, key, data) {
    const file = this.file(ns, key);
    const tmp = `${file}.${process.pid}-${crypto.randomBytes(4).toString("hex")}.tmp`;
    try {
      const buf = v8.serialize({ ns, key, data });
      if (buf.length > this.maxBytes / 16) return await fs.promises.rm(file, { force: true });
      await fs.promises.mkdir(path.dirname(file), { recursive: true });
      await fs.promises.writeFile(tmp, buf);
      await fs.promises.rename(tmp, file);
      this.written += Math.max(buf.length, 4096);
      if (this.written > this.maxBytes / 20) await this.sweep();
    } catch (err) {
      warn("write", err);
      await fs.promises.rm(tmp, { force: true }).catch(() => {});
    }
  }

  // sweep brings the store back under maxBytes. A small file counts as a
  // block, so the number of files is bounded too.
  // ponytail: lists every entry each time; keep an index if stores get large.
  async sweep() {
    if (this.sweeping) return;
    this.sweeping = true;
    this.written = 0;
    try {
      const files = [];
      let total = 0;
      for (const d of await fs.promises.readdir(this.dir)) {
        for (const name of await fs.promises.readdir(path.join(this.dir, d))) {
          const file = path.join(this.dir, d, name);
          const st = await fs.promises.stat(file).catch(() => null); // the other container may sweep as well
          if (!st) continue;
          if (name.endsWith(".tmp") && Date.now() - st.mtimeMs > 3_600_000) {
            await fs.promises.rm(file, { force: true });
            continue;
          }
          const size = Math.max(st.size, 4096);
          total += size;
          files.push({ file, size, at: st.mtimeMs });
        }
      }
      if (total <= this.maxBytes) return;
      files.sort((a, b) => a.at - b.at);
      for (const f of files) {
        if (total <= this.maxBytes * 0.8) break;
        await fs.promises.rm(f.file, { force: true });
        total -= f.size;
      }
    } catch (err) {
      warn("sweep", err);
    } finally {
      this.sweeping = false;
    }
  }
}

// incrementalCache makes the class for Next's cacheHandler option. Fetch data
// is shared by every build; pages belong to one build, since their HTML names
// its files. A page not stored yet is read from the build's own output by
// Next, through NextCache.
function incrementalCache({ store, tags, build, NextCache }) {
  return class HanrelIncrementalCache {
    constructor(ctx) {
      this.next = NextCache && new NextCache({ ...ctx, flushToDisk: false });
      this.onDemand = ctx._requestHeaders?.["x-prerender-revalidate"] !== undefined;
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

const pageTag = (key) => `_HANREL_${key}`;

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
    return { store: new Store(root), tags: new Tags(path.join(root, "tags"), { onChange }), build: require("./build.cjs").id };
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
  incrementalCache,
  useCache,
  isr() {
    const NextCache = nextIncrementalCache();
    const s = shared();
    if (s) return incrementalCache({ ...s, NextCache });
    return NextCache ?? require("./next-none.cjs");
  },
  use() {
    const s = shared();
    return s ? useCache(s) : nextUseCache();
  },
};
