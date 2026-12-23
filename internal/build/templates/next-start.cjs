"use strict";
// Starts the app's standalone server. First it adds the browser files of
// earlier builds to this one's: a tab opened before the deploy still asks for
// them, and their names are content hashes, so they never clash.
const fs = require("node:fs");
const path = require("node:path");

const KEEP = 5;
const MAX_BYTES = 128 << 20;

// files lists the regular files below dir, relative to it, with their sizes.
function files(dir) {
  return fs
    .readdirSync(dir, { recursive: true, withFileTypes: true })
    .filter((e) => e.isFile())
    .map((e) => {
      const file = path.join(e.parentPath, e.name);
      return { rel: path.relative(dir, file), size: fs.statSync(file).size };
    });
}

function copy(from, to, list, mode) {
  for (const { rel } of list) {
    const dest = path.join(to, rel);
    fs.mkdirSync(path.dirname(dest), { recursive: true });
    try {
      fs.copyFileSync(path.join(from, rel), dest, mode);
    } catch (err) {
      if (err.code !== "EEXIST") throw err;
    }
  }
}

function keepStatic(own, kept, id, { keep = KEEP, maxBytes = MAX_BYTES } = {}) {
  fs.mkdirSync(kept, { recursive: true });
  const mine = files(own);
  let total = mine.reduce((n, f) => n + f.size, 0);
  const saved = path.join(kept, id);
  if (!fs.existsSync(saved) && total <= maxBytes) {
    const tmp = path.join(kept, `${id}.tmp`);
    fs.rmSync(tmp, { recursive: true, force: true });
    fs.mkdirSync(tmp);
    copy(own, tmp, mine, 0);
    fs.renameSync(tmp, saved);
  }
  if (fs.existsSync(saved)) fs.utimesSync(saved, new Date(), new Date()); // a rollback makes it the newest again
  const others = fs
    .readdirSync(kept)
    .filter((n) => n !== id)
    .map((n) => ({ dir: path.join(kept, n), at: fs.statSync(path.join(kept, n)).mtimeMs, tmp: n.endsWith(".tmp") }))
    .sort((a, b) => b.at - a.at);
  let n = 0;
  for (const o of others) {
    const list = o.tmp ? [] : files(o.dir);
    const size = list.reduce((s, f) => s + f.size, 0);
    if (o.tmp || n >= keep || total + size > maxBytes) {
      fs.rmSync(o.dir, { recursive: true, force: true });
      continue;
    }
    n++;
    total += size;
    copy(o.dir, own, list, fs.constants.COPYFILE_EXCL);
  }
}

module.exports = { keepStatic };

if (require.main === module) {
  const app = path.dirname(__dirname);
  const root = process.env.HANREL_NEXT_CACHE;
  if (root) {
    try {
      keepStatic(path.join(app, ".next", "static"), path.join(root, "static"), require("./build.cjs").id);
    } catch (err) {
      console.warn(`hanrel: files of earlier builds are not served: ${err.message}`);
    }
  }
  try {
    process.env.NEXT_SERVER_ACTIONS_ENCRYPTION_KEY ||= fs.readFileSync(path.join(__dirname, "action-key"), "utf8");
  } catch {} // Next 15 and later have it in the build
  import(require("node:url").pathToFileURL(path.join(app, "server.js")).href).catch((err) => {
    console.error(err);
    process.exit(1);
  });
}
