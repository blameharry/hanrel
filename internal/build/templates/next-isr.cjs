"use strict";
// The app's cacheHandler. Next also bundles it into edge functions, where the
// other branch is dropped at build time.
if (process.env.NEXT_RUNTIME === "edge") {
  module.exports = require("./next-none.cjs");
} else {
  module.exports = require("./next-cache.cjs").isr();
}
