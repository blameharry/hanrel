"use strict";
// The app's handler for "use cache", which the edge runtime does not have.
if (process.env.NEXT_RUNTIME === "edge") {
  module.exports = {};
} else {
  module.exports = require("./next-cache.cjs").use();
}
