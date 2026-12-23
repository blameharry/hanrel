import { after, test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer, request } from "node:http";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { handler } from "./functions.mjs";

// Stands in for esbuild: copies each entry to its output. The tests' functions
// are ES modules, so the project is one, unless the test needs esbuild. Set
// ESBUILD to run everything with the real one.
const tmp = () => mkdtempSync(join(tmpdir(), "functions-"));
let esbuild = process.env.ESBUILD;
if (!esbuild) {
  esbuild = join(tmp(), "esbuild");
  writeFileSync(esbuild, `#!${process.execPath}
const fs = require("fs");
const to = process.argv.find((a) => a.startsWith("--out-extension")).split("=")[1];
for (const f of process.argv.slice(2)) if (f.startsWith("./")) fs.copyFileSync(f, f.replace(/\\.[cm]?[jt]sx?$/, to));
`);
  chmodSync(esbuild, 0o755);
}

function build(files, { built = false, links = {} } = {}) {
  files = { "package.json": '{"type":"module"}', ...files };
  const app = tmp();
  const out = join(tmp(), "out");
  for (const [name, body] of Object.entries(files)) {
    mkdirSync(dirname(join(app, name)), { recursive: true });
    writeFileSync(join(app, name), body);
  }
  for (const [name, to] of Object.entries(links)) symlinkSync(to, join(app, name));
  const r = spawnSync(process.execPath, [join(import.meta.dirname, "functions-build.mjs"), app, out, esbuild, ...(built ? ["built"] : [])], { encoding: "utf8" });
  return { app, out, status: r.status, log: r.stdout + r.stderr };
}

const servers = [];
after(() => servers.forEach((s) => (s.closeAllConnections(), s.close())));

async function serve(files, opts) {
  const b = build(files, opts);
  assert.equal(b.status, 0, b.log);
  const server = createServer(handler(b.app, b.out));
  servers.push(server);
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  const { port } = server.address();
  // node:http, not fetch: fetch would normalize the paths under test.
  return (path, { method = "GET", headers = {}, body } = {}) =>
    new Promise((ok, fail) => {
      const req = request({ port, path, method, headers: { host: "app.test", ...headers } }, (res) => {
        let text = "";
        res.setEncoding("utf8").on("data", (d) => (text += d)).on("end", () => ok({ status: res.statusCode, headers: res.headers, text }));
      });
      req.on("error", fail).end(body);
    });
}

const echo = (name) => `export default (req, res) => res.json({ file: ${JSON.stringify(name)}, query: req.query });`;

test("routes by file path, the most specific first", async () => {
  const names = ["api/index.js", "api/users/index.js", "api/users/[id].js", "api/users/me.js", "api/users/[id]/posts/[post].js", "api/docs/[...path].js", "api/docs/intro.js"];
  const get = await serve(Object.fromEntries(names.map((n) => [n, echo(n)])));
  for (const [path, file, query] of [
    ["/api", "api/index.js", {}],
    ["/api/", "api/index.js", {}],
    ["/api/users", "api/users/index.js", {}],
    ["/api/users/me", "api/users/me.js", {}],
    ["/api/users/42?x=1&x=2&id=spoofed", "api/users/[id].js", { x: ["1", "2"], id: "42" }],
    ["/api/users/a%20b%2Fc", "api/users/[id].js", { id: "a b/c" }],
    ["/api/users/7/posts/9", "api/users/[id]/posts/[post].js", { id: "7", post: "9" }],
    ["/api/docs/intro", "api/docs/intro.js", {}],
    ["/api/docs/a/b", "api/docs/[...path].js", { path: ["a", "b"] }],
  ]) {
    const r = await get(path);
    assert.equal(r.status, 200, `${path}: ${r.text}`);
    assert.deepEqual(JSON.parse(r.text), { file, query }, path);
  }
  for (const path of ["/api/nope", "/api/docs", "/api/users/7/posts", "/api/index.js", "/api//users", "/api/users/7/"]) {
    assert.equal((await get(path)).status, path === "/api/users/7/" ? 200 : 404, path);
  }
});

test("nothing outside api/ can run or be read", async () => {
  const secret = 'export default (req, res) => res.end("ESCAPED");';
  const get = await serve(
    { "api/ok.js": echo("ok"), "api/_lib.js": secret, "api/.hidden.js": secret, "api/x.test.js": secret, "secret.js": secret, "lib/db.js": secret, ".env": "ESCAPED", "public/index.html": "home" },
    { links: { "api/link.js": "../secret.js", "api/dir": "../lib", "public/env.txt": "../.env" } },
  );
  for (const path of [
    "/api/../secret", "/api/%2e%2e/secret", "/api/..%2fsecret", "/api/..%2Fsecret.js", "/api/%2e%2e%2fsecret", "/api/..\\secret", "/api/ok/../../secret",
    "/api/_lib", "/api/.hidden", "/api/x.test", "/api/link", "/api/dir/db", "/api/ok.hanrel.mjs", "/api/ok.hanrel.cjs", "/api/ok.hanrel", "/api/constructor", "/api/__proto__",
    "/secret.js", "/../.env", "/%2e%2e/.env", "/.env", "/env.txt", "/..%2f..%2f.env", "/routes.json", "/__proto__",
  ]) {
    const r = await get(path);
    assert.ok(!r.text.includes("ESCAPED"), `${path}: ${r.status} ${r.text}`);
    assert.ok(path.startsWith("/api") ? r.status === (/\.\.|%2e%2e/.test(path) ? 400 : 404) : r.text === "home", `${path}: ${r.status} ${r.text}`);
  }
  assert.equal((await get("/api/%zz")).status, 400);
  assert.equal((await get("/%zz")).status, 400);
});

test("no .. reaches a function's parameters", async () => {
  const get = await serve({ "api/files/[...path].js": echo("files"), "api/one/[id].js": echo("one") });
  for (const p of ["..", "%2e%2e", ".%2E", "a/../b", "a/%2e%2e/b", "..%2fetc", "a%2f..%2fb", "..%5cetc", "a/.."]) {
    assert.equal((await get(`/api/files/${p}`)).status, 400, p);
  }
  assert.equal((await get("/api/one/..%2fx")).status, 400);
  const r = await get("/api/files/v1..v2/a%2Fb/.well-known/...");
  assert.deepEqual(JSON.parse(r.text).query.path, ["v1..v2", "a/b", ".well-known", "..."]);
});

test("a symlinked api/ is not api/", () => {
  const b = build({ "real/x.js": echo("x"), "index.html": "" }, { links: { api: "real" } });
  assert.equal(b.status, 1);
  assert.match(b.log, /no functions/);
});

test("web handlers", async () => {
  const get = await serve({
    "api/web/[id].js": `
      export async function GET(request, { params }) {
        const url = new URL(request.url);
        return Response.json({ url: url.href, params, h: request.headers.get("x-a") }, { headers: [["set-cookie", "a=1"], ["set-cookie", "b=2"]] });
      }
      export const POST = async (request) => new Response("got " + (await request.text()), { status: 201 });`,
    "api/fetch.js": `export default { word: "hi", async fetch(request) { return new Response(this.word + " " + request.method); } };`,
    "api/edge.js": `export const config = { runtime: "edge" }; export default (request) => new Response(new URL(request.url).pathname);`,
    "api/stream.js": `export const GET = () => new Response(new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode("a")); setTimeout(() => { c.enqueue(new TextEncoder().encode("b")); c.close(); }, 20); } }));`,
    "api/bad.js": `export const GET = () => "text";`,
  });
  let r = await get("/api/web/5?id=9&q=1", { headers: { "x-a": "b", "x-forwarded-proto": "https" } });
  assert.deepEqual(JSON.parse(r.text), { url: "https://app.test/api/web/5?q=1&id=5", params: { id: "5" }, h: "b" });
  assert.deepEqual(r.headers["set-cookie"], ["a=1", "b=2"]);
  r = await get("/api/web/5", { method: "POST", body: "body" });
  assert.deepEqual([r.status, r.text], [201, "got body"]);
  r = await get("/api/web/5", { method: "HEAD" });
  assert.deepEqual([r.status, r.text], [200, ""]);
  r = await get("/api/web/5", { method: "DELETE" });
  assert.deepEqual([r.status, r.headers.allow], [405, "GET, POST"]);
  assert.equal((await get("/api/fetch", { method: "PUT" })).text, "hi PUT");
  assert.equal((await get("/api/edge")).text, "/api/edge");
  assert.equal((await get("/api/stream")).text, "ab");
  assert.equal((await get("/api/bad")).status, 500);
});

test("(req, res) handlers", async () => {
  const get = await serve({
    "api/echo.js": `export default async (req, res) => res.status(202).json({ method: req.method, body: req.body, cookies: req.cookies });`,
    "api/raw.js": `export default async (req, res) => { let n = 0; for await (const c of req) n += c.length; res.send("raw " + n); };`,
    "api/go.js": `export default (req, res) => res.redirect(301, "/there");`,
    "api/go2.js": `export default (req, res) => res.redirect("/there");`,
    "api/buf.js": `export default (req, res) => res.send(Buffer.from("x"));`,
    "api/plain.js": `export default function (req, res) { res.writeHead(200, { "x-b": "c" }); res.end("plain"); }`,
    "api/throws.js": `export default async () => { throw new Error("db password is hunter2"); };`,
    "api/broken.js": `throw new Error("at import");`,
    "api/none.js": `export const x = 1;`,
  });
  const post = (type, body) => get("/api/echo", { method: "POST", headers: { "content-type": type, cookie: 'a=1; b="x%20y"; a=2; bad=%zz' }, body });
  let r = await post("application/json; charset=utf-8", '{"a":[1]}');
  assert.equal(r.status, 202);
  assert.deepEqual(JSON.parse(r.text), { method: "POST", body: { a: [1] }, cookies: { a: "1", b: "x y", bad: "%zz" } });
  assert.deepEqual(JSON.parse((await post("application/x-www-form-urlencoded", "a=1&a=2&b=3")).text).body, { a: ["1", "2"], b: "3" });
  assert.equal(JSON.parse((await post("text/plain", "hi")).text).body, "hi");
  assert.equal((await post("application/json", "{")).status, 400);
  assert.equal((await get("/api/raw", { method: "POST", body: "12345" })).text, "raw 5");
  assert.equal((await get("/api/raw", { method: "POST", body: "x".repeat(5 << 20) })).status, 413);
  assert.deepEqual([(await get("/api/go")).status, (await get("/api/go2")).status, (await get("/api/go")).headers.location], [301, 307, "/there"]);
  assert.equal((await get("/api/buf")).headers["content-type"], "application/octet-stream");
  assert.equal((await get("/api/plain")).headers["x-b"], "c");
  for (const p of ["throws", "broken", "none"]) {
    r = await get(`/api/${p}`);
    assert.equal(r.status, 500);
    assert.ok(!r.text.includes("hunter2"));
  }
  assert.equal((await get("/api/plain")).text, "plain", "one function's failure ended the others");
});

test("static files", async () => {
  const site = { "api/x.js": echo("x"), "dist/index.html": "home", "dist/a/index.html": "a", "dist/s.css": "body{}", "dist/.secret": "ESCAPED", "public/index.html": "not built" };
  const get = await serve(site, { built: true });
  let r = await get("/s.css");
  assert.deepEqual([r.text, r.headers["content-type"], r.headers["content-length"]], ["body{}", "text/css; charset=utf-8", "6"]);
  assert.equal((await get("/s.css", { headers: { "if-none-match": r.headers.etag } })).status, 304);
  assert.equal((await get("/client/route?x=1")).text, "home");
  r = await get("/a?q=1");
  assert.deepEqual([r.status, r.headers.location, (await get("/a/")).text], [308, "/a/?q=1", "a"]);
  assert.equal((await get("/.secret")).text, "home");
  assert.equal((await get("/", { method: "POST" })).status, 405);
  assert.equal((await get("//evil.test/%2e%2e")).status, 200);

  const pub = build({ "api/x.js": echo("x"), "public/index.html": "home", "public/a.js": "1", "lib/db.js": "", ".env": "" });
  assert.deepEqual(Object.keys(JSON.parse(readFileSync(join(pub.out, "routes.json"))).statics), ["/a.js", "/index.html"]);
  const none = await serve({ "api/x.js": echo("x") });
  assert.equal((await none("/")).status, 404);
});

test("a source directory called build is not the site", async () => {
  const get = await serve({ "api/x.js": echo("x"), "build/webpack.prod.js": "source", "dist/notes.txt": "source", "public/index.html": "home" }, { built: true });
  for (const p of ["/", "/webpack.prod.js", "/notes.txt"]) assert.equal((await get(p)).text, "home", p);
  const b = build({ "api/x.js": echo("x"), "build/webpack.prod.js": "source" }, { built: true });
  assert.equal(b.status, 1);
  assert.match(b.log, /with an index.html/);
});

test("the repo root is never published", () => {
  const source = { "api/x.js": echo("x"), "lib/db.js": "secret" };
  for (const [files, opts, want] of [
    [{ ...source, "index.html": "home" }, {}, /Move index.html and its assets to public\/; api\/ stays where it is/],
    [{ ...source, "index.html": "home", "_site/index.html": "built" }, { built: true }, /made no out, dist or build/],
    [source, { built: true }, /made no out, dist or build/],
  ]) {
    const b = build(files, opts);
    assert.equal(b.status, 1);
    assert.match(b.log, want);
  }
  assert.equal(build(source).status, 0, "functions alone need no site");
});

test("ambiguous or invalid paths fail the build", () => {
  for (const [files, want] of [
    [["api/a.js", "api/a.ts"], /serve the same path/],
    [["api/[a].js", "api/[b].js"], /serve the same path/],
    [["api/[...a]/b.js"], /must be the last/],
    [["api/a b.js"], /not a valid part/],
    [["api/[a]x.js"], /not a valid part/],
    [["api/types.d.ts"], /no functions/],
  ]) {
    const b = build(Object.fromEntries(files.map((f) => [f, "export default () => {}"])));
    assert.equal(b.status, 1, files.join());
    assert.match(b.log, want);
  }
});

test("TypeScript, imports and CommonJS as Vercel accepts them", { skip: !process.env.ESBUILD }, async () => {
  const get = await serve({
    "package.json": "{}",
    "tsconfig.json": '{"compilerOptions":{"paths":{"@/*":["./lib/*"]}}}',
    "lib/greet.ts": "export enum Word { Hi = 'hi' }\nexport interface Who { name: string }\nexport const greet = (w: Who) => Word.Hi + ' ' + w.name;",
    "data.json": '{"n":7}',
    "node_modules/dep/package.json": '{"name":"dep","main":"i.js"}',
    "node_modules/dep/i.js": "module.exports = { dep: 'dep' };",
    // The type imports have no "type" keyword, and @vercel/node is not installed.
    "api/ts/[name].ts": "import { VercelRequest, VercelResponse } from '@vercel/node';\nimport { greet, Who } from '../../lib/greet';\nimport data from '../../data.json';\nimport { dep } from 'dep';\nexport default (req: VercelRequest, res: VercelResponse) => { const w: Who = { name: req.query.name as string }; res.send(greet(w) + data.n + dep); };",
    "api/alias.ts": "import { Word } from '@/greet';\nexport const GET = () => new Response(Word.Hi);",
    "api/cjs.js": "const { dep } = require('dep'); const path = require('path');\nmodule.exports = (req, res) => res.send(dep + path.basename(__dirname));",
    "api/esm.mts": "import { basename } from 'node:path';\nexport const GET = () => new Response(basename(import.meta.dirname) + (require('dep') as { dep: string }).dep);",
    "api/cjsmethods.cjs": "exports.GET = () => new Response('cjs get');",
  });
  for (const [path, want] of [["/api/ts/ann", "hi ann7dep"], ["/api/alias", "hi"], ["/api/cjs", "depapi"], ["/api/esm", "apidep"], ["/api/cjsmethods", "cjs get"]]) {
    const r = await get(path);
    assert.equal(r.text, want, path);
  }
});
