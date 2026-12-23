// Server of an api/ functions image: Vercel style functions plus the static
// site of the repo, on $PORT. No dependencies.
//
//   node functions.mjs <app dir> <out dir>
//
// Requests are only ever looked up in routes.json, which functions-build.mjs
// wrote. No request path is joined to a file path, so nothing outside the
// table can be run or read.
import { createReadStream, readFileSync } from "node:fs";
import { createServer, IncomingMessage } from "node:http";
import { extname, join } from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { pathToFileURL } from "node:url";

const maxBody = 4.5 * 1024 * 1024; // of a (req, res) function, which gets it whole; like Vercel
const methods = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"];

class HTTPError extends Error {
  constructor(status, message) {
    super(message);
    this.statusCode = status;
  }
}

// match returns the first function whose segments fit parts, and its path
// parameters. functions is sorted, the most specific first.
export function match(functions, parts) {
  next: for (const f of functions) {
    const params = {};
    let i = 0;
    for (const s of f.segments) {
      if (i >= parts.length) continue next;
      if (typeof s === "string") {
        if (parts[i++] !== s) continue next;
      } else if (s.rest) {
        params[s.param] = parts.slice(i);
        i = parts.length;
      } else {
        params[s.param] = parts[i++];
      }
    }
    if (i === parts.length) return { file: f.file, params };
  }
  return null;
}

function decode(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    throw new HTTPError(400, "malformed path");
  }
}

// apiParts splits a function's path into decoded segments. One that is, or
// contains once decoded, a ".." is refused: a function may well join its
// parameters into a file path or an upstream URL.
function apiParts(path) {
  const parts = path.replace(/(.)\/$/, "$1").slice(1).split("/").map(decode);
  if (parts.some((p) => p.split(/[\\/]/).includes(".."))) throw new HTTPError(400, "malformed path");
  return parts;
}

function sendText(res, status, text, headers = {}) {
  res.writeHead(status, { "content-type": "text/plain; charset=utf-8", "x-content-type-options": "nosniff", ...headers });
  res.end(text);
}

// callWeb runs a function that takes a Request and returns a Response. Path
// parameters are in its URL's query, as on Vercel, and in the second argument.
async function callWeb(fn, self, req, res, params) {
  if (!methods.includes(req.method)) throw new HTTPError(405, "method not allowed");
  const proto = req.headers["x-forwarded-proto"] === "https" ? "https" : "http";
  let url;
  try {
    url = new URL(`${proto}://${req.headers.host}${req.url}`);
  } catch {
    throw new HTTPError(400, "malformed request");
  }
  for (const [k, v] of Object.entries(params)) {
    url.searchParams.delete(k);
    for (const x of [v].flat()) url.searchParams.append(k, x);
  }
  const headers = new Headers();
  for (let i = 0; i < req.rawHeaders.length; i += 2) headers.append(req.rawHeaders[i], req.rawHeaders[i + 1]);
  const gone = new AbortController();
  res.on("close", () => res.writableFinished || gone.abort());
  const body = req.method === "GET" || req.method === "HEAD" ? undefined : Readable.toWeb(req);
  const request = new Request(url, { method: req.method, headers, body, duplex: "half", signal: gone.signal });
  const waitUntil = (p) => void Promise.resolve(p).catch((err) => console.error(err));
  await sendResponse(await fn.call(self, request, { params, waitUntil }), req, res);
}

async function sendResponse(r, req, res) {
  if (!(r instanceof Response)) throw new TypeError("the function did not return a Response");
  res.statusCode = r.status;
  if (r.statusText) res.statusMessage = r.statusText;
  for (const [k, v] of r.headers) if (k !== "set-cookie") res.setHeader(k, v);
  const cookies = r.headers.getSetCookie();
  if (cookies.length) res.setHeader("set-cookie", cookies);
  if (!r.body || req.method === "HEAD") {
    await r.body?.cancel();
    res.end();
    return;
  }
  await pipeline(Readable.fromWeb(r.body), res);
}

// readBody reads a whole body. Past maxBody it fails at once and the rest is
// read and dropped: ending the stream early would close the connection before
// the answer is sent.
function readBody(req) {
  return new Promise((resolve, reject) => {
    let chunks = [];
    let size = 0;
    req.on("data", (c) => {
      if ((size += c.length) <= maxBody) return void chunks.push(c);
      chunks = [];
      reject(new HTTPError(413, "request body too large"));
    });
    req.on("end", () => resolve(Buffer.concat(chunks)));
    req.on("error", reject);
  });
}

// callNode runs a function that takes Node's (req, res), with the helpers
// Vercel adds to both.
async function callNode(fn, req, res, params) {
  const raw = await readBody(req);
  // A fresh request, so that code reading the stream itself still can.
  const r = new IncomingMessage(req.socket);
  r._read = () => {};
  for (const k of ["method", "url", "headers", "rawHeaders", "httpVersion", "httpVersionMajor", "httpVersionMinor"]) r[k] = req[k];
  if (raw.length) r.push(raw);
  r.push(null);
  r.complete = true;

  const query = new Map();
  for (const [k, v] of new URLSearchParams(req.url.split("?").slice(1).join("?"))) {
    query.set(k, query.has(k) ? [query.get(k), v].flat() : v);
  }
  for (const [k, v] of Object.entries(params)) query.set(k, v);
  r.query = Object.fromEntries(query);
  r.cookies = parseCookies(req.headers.cookie);
  let body, parsed;
  Object.defineProperty(r, "body", {
    configurable: true,
    get: () => (parsed ? body : ((parsed = true), (body = parseBody(req.headers["content-type"], raw)))),
    set: (v) => ((parsed = true), (body = v)),
  });

  res.status = (code) => ((res.statusCode = code), res);
  res.json = (v) => {
    if (!res.hasHeader("content-type")) res.setHeader("content-type", "application/json; charset=utf-8");
    res.end(JSON.stringify(v));
    return res;
  };
  res.send = (v) => {
    if (v !== null && typeof v === "object" && !(v instanceof Uint8Array)) return res.json(v);
    const type = typeof v === "string" ? "text/html; charset=utf-8" : "application/octet-stream";
    if (v != null && !res.hasHeader("content-type")) res.setHeader("content-type", type);
    res.end(v == null ? undefined : v instanceof Uint8Array ? v : String(v));
    return res;
  };
  res.redirect = (code, to) => {
    if (to === undefined) [code, to] = [307, code];
    res.writeHead(code, { location: to }).end();
    return res;
  };
  const out = await fn(r, res);
  if (out instanceof Response && !res.headersSent) await sendResponse(out, req, res);
}

function parseCookies(header = "") {
  const out = new Map();
  for (const part of header.split(";")) {
    const i = part.indexOf("=");
    if (i < 1) continue;
    const k = part.slice(0, i).trim();
    let v = part.slice(i + 1).trim().replace(/^"(.*)"$/, "$1");
    try {
      v = decodeURIComponent(v);
    } catch {} // not encoded: as it is
    if (!out.has(k)) out.set(k, v);
  }
  return Object.fromEntries(out);
}

function parseBody(type = "", raw) {
  switch (type.split(";")[0].trim().toLowerCase()) {
    case "application/json":
      if (!raw.length) return {};
      try {
        return JSON.parse(raw.toString());
      } catch {
        throw new HTTPError(400, "invalid JSON");
      }
    case "application/x-www-form-urlencoded": {
      const out = new Map();
      for (const [k, v] of new URLSearchParams(raw.toString())) out.set(k, out.has(k) ? [out.get(k), v].flat() : v);
      return Object.fromEntries(out);
    }
    case "text/plain":
      return raw.toString();
    case "application/octet-stream":
      return raw;
  }
  return undefined;
}

// call picks the form a function file is written in.
async function call(mod, req, res, params) {
  let def = mod.default;
  if (def?.__esModule && def.default !== undefined) def = def.default; // CommonJS made from ESM
  const exported = (m) => [mod[m], def?.[m]].find((f) => typeof f === "function");
  const byMethod = exported(req.method) ?? (req.method === "HEAD" ? exported("GET") : undefined);
  if (byMethod) return callWeb(byMethod, undefined, req, res, params);
  if (typeof def?.fetch === "function") return callWeb(def.fetch, def, req, res, params);
  if (typeof def === "function") {
    return (mod.config?.runtime ?? mod.runtime) === "edge" ? callWeb(def, undefined, req, res, params) : callNode(def, req, res, params);
  }
  const allow = methods.filter(exported);
  if (allow.length) return sendText(res, 405, "method not allowed", { allow: allow.join(", ") });
  throw new TypeError("the file exports no function: export default, a method such as GET, or { fetch }");
}

const types = {
  ".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8",
  ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8", ".json": "application/json; charset=utf-8",
  ".map": "application/json; charset=utf-8", ".txt": "text/plain; charset=utf-8", ".md": "text/markdown; charset=utf-8",
  ".xml": "application/xml", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
  ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".ico": "image/x-icon", ".woff": "font/woff",
  ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf", ".wasm": "application/wasm", ".pdf": "application/pdf",
  ".mp3": "audio/mpeg", ".mp4": "video/mp4", ".webm": "video/webm", ".webmanifest": "application/manifest+json",
};

// serveStatic serves like hanrel's static sites: the file, a directory's
// index.html, else /index.html for client side routes.
// ponytail: no Range and no compression; a video heavy site wants the static
// service type (nginx).
async function serveStatic(statics, dir, path, req, res) {
  if (req.method !== "GET" && req.method !== "HEAD") return sendText(res, 405, "method not allowed", { allow: "GET, HEAD" });
  let name = decode(path);
  if (name.endsWith("/")) name += "index.html";
  else if (!statics.has(name) && statics.has(`${name}/index.html`)) {
    const query = req.url.indexOf("?");
    res.writeHead(308, { location: `${path}/${query < 0 ? "" : req.url.slice(query)}` }).end();
    return;
  }
  if (!statics.has(name)) name = "/index.html";
  const f = statics.get(name);
  if (!f) return sendText(res, 404, "not found");
  const headers = { etag: f.etag, "content-type": types[extname(name).toLowerCase()] ?? "application/octet-stream" };
  if (req.headers["if-none-match"]?.split(",").some((t) => t.trim().replace(/^W\//, "") === f.etag)) {
    res.writeHead(304, headers).end();
    return;
  }
  res.writeHead(200, { ...headers, "content-length": f.size });
  if (req.method === "HEAD") return res.end();
  await pipeline(createReadStream(join(dir, name)), res); // name is a key of statics
}

export function handler(app, out) {
  const { functions, statics } = JSON.parse(readFileSync(join(out, "routes.json"), "utf8"));
  const files = new Map(Object.entries(statics));
  return async (req, res) => {
    try {
      const path = req.url.split("?")[0];
      if (path !== "/api" && !path.startsWith("/api/")) return await serveStatic(files, join(out, "public"), path, req, res);
      const f = match(functions, apiParts(path));
      if (!f) return sendText(res, 404, "no such function");
      await call(await import(pathToFileURL(join(app, f.file)).href), req, res, f.params);
    } catch (err) {
      if (req.destroyed && !req.complete) return; // the client left
      if (!err?.statusCode) console.error(err);
      if (res.headersSent) return void res.destroy();
      const status = err instanceof HTTPError ? err.statusCode : 500;
      sendText(res, status, status === 500 ? "the function failed; its log says why" : err.message);
    }
  };
}

if (import.meta.main) {
  const [app, out] = process.argv.slice(2);
  // Longer than the 90 s the proxy keeps an idle connection, so it is never
  // the one to find it closed.
  const server = createServer({ keepAliveTimeout: 95_000 }, handler(app, out));
  process.on("SIGTERM", () => {
    server.close(() => process.exit(0));
    server.closeIdleConnections();
  });
  process.on("unhandledRejection", (err) => console.error(err)); // one function's mistake does not end the others
  server.listen(Number(process.env.PORT) || 3000, () => console.log("hanrel: functions ready"));
}
