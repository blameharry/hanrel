"use strict";
// What hanrel changes in an app's next.config. The app's own cache handlers
// win over hanrel's.
const path = require("node:path");

module.exports = function hanrelConfig(cfg, major = Number(require("next/package.json").version.split(".")[0])) {
  // The image's layout depends on both.
  const out = { ...cfg, output: "standalone", distDir: ".next" };
  if (!out.cacheHandler && !out.experimental?.incrementalCacheHandlerPath) {
    out.cacheHandler = path.join(__dirname, "next-isr.cjs");
  }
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
