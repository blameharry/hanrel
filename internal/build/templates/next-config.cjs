"use strict";
// What hanrel changes in an app's next.config. The app's own cache handlers
// win over hanrel's.
const fs = require("node:fs");
const path = require("node:path");

// imageOptions has a key for every images option the installed Next knows.
function imageOptions() {
  try {
    return require("next/dist/shared/lib/image-config").imageConfigDefault ?? {};
  } catch {
    return {};
  }
}

module.exports = function hanrelConfig(cfg, major = Number(require("next/package.json").version.split(".")[0])) {
  // The image's layout depends on both.
  const out = { ...cfg, output: "standalone", distDir: ".next" };
  if (!out.cacheHandler && !out.experimental?.incrementalCacheHandlerPath) {
    out.cacheHandler = path.join(__dirname, "next-isr.cjs");
  }
  // Next 14 reads the action key when the server runs, later releases put it
  // in the build themselves. next-start.cjs hands it over.
  if (major < 15 && process.env.NEXT_SERVER_ACTIONS_ENCRYPTION_KEY) {
    fs.writeFileSync(path.join(__dirname, "action-key"), process.env.NEXT_SERVER_ACTIONS_ENCRYPTION_KEY, { mode: 0o600 });
  }
  // Next bounds its stored pictures by half of the free disk, and any visitor
  // can ask for new ones. An option it does not know would fail the build.
  const images = { ...out.images };
  if ("maximumDiskCacheSize" in imageOptions()) images.maximumDiskCacheSize ??= 256 << 20;
  if (Object.keys(images).length > 0) out.images = images;
  const file = path.join(__dirname, "next-use-cache.cjs");
  const ours = { default: file, remote: file };
  const exp = out.experimental ?? {};
  if (major >= 16) {
    out.cacheHandlers = { ...ours, ...exp.cacheHandlers, ...out.cacheHandlers };
  } else if (major === 15 && (exp.useCache || exp.cacheComponents || exp.dynamicIO)) {
    out.experimental = { ...exp, cacheHandlers: { ...ours, ...exp.cacheHandlers } };
  }
  return out;
};
