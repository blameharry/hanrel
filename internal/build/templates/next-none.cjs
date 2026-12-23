"use strict";
// A cacheHandler that caches nothing, for the edge runtime (no file system).
module.exports = class {
  async get() {
    return null;
  }
  async set() {}
  async revalidateTag() {}
  resetRequestCache() {}
};
