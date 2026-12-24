// Build step of an api/ functions image. Bundles every function next to its
// source and writes routes.json: the only functions and static files that
// functions.mjs can ever serve.
//
//   node functions-build.mjs <app dir> <out dir> <esbuild> [built]
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, lstatSync, mkdirSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";

const [app, out, esbuild, built] = process.argv.slice(2);

function fail(msg) {
  console.error(`hanrel: ${msg}`);
  process.exit(1);
}

const isDir = (p) => lstatSync(p, { throwIfNoEntry: false })?.isDirectory() ?? false;

// walk yields the regular files below dir as paths relative to it, "/"
// separated. Symlinks are never followed or returned.
function* walk(dir, skip, prefix = "") {
  for (const e of readdirSync(join(dir, prefix), { withFileTypes: true }).sort((a, b) => (a.name < b.name ? -1 : 1))) {
    const rel = prefix + e.name;
    if (skip(e.name, rel)) continue;
    if (e.isDirectory()) yield* walk(dir, skip, `${rel}/`);
    else if (e.isFile()) yield rel;
  }
}

const source = /\.[cm]?[jt]sx?$/;
const hidden = (name) => name.startsWith(".") || name.startsWith("_") || name === "node_modules";
const param = /^\[(\.\.\.)?([A-Za-z_$][\w$-]*)\]$/;

// route turns api/users/[id].ts into its URL segments: a string is literal,
// {param} matches one segment and {param, rest} one or more.
function route(file) {
  const parts = file.replace(source, "").split("/");
  if (parts.at(-1) === "index") parts.pop();
  return parts.map((part, i) => {
    const m = param.exec(part);
    if (m?.[1] && i !== parts.length - 1) fail(`${file}: [...${m[2]}] must be the last part of the path`);
    if (m) return m[1] ? { param: m[2], rest: true } : { param: m[2] };
    if (!/^[\w.~@+-]+$/.test(part)) fail(`${file}: "${part}" is not a valid part of a function's path`);
    return part;
  });
}

// Like on Vercel, a function is an ES module if its extension or package.json
// says so, else CommonJS, whatever syntax it is written in: that is what makes
// a named import from a CommonJS package work.
let esm = false;
try {
  esm = JSON.parse(readFileSync(join(app, "package.json"), "utf8").replace(/^\uFEFF/, "")).type === "module";
} catch {} // none; hanrel refused one that is not JSON
const ext = (file) => (/\.m[jt]s$/.test(file) || (esm && !/\.c[jt]s$/.test(file)) ? ".hanrel.mjs" : ".hanrel.cjs");

const functions = [];
const shapes = new Map();
if (isDir(join(app, "api"))) {
  for (const rel of walk(join(app, "api"), hidden)) {
    const file = `api/${rel}`;
    if (!source.test(file) || /\.d\.[cm]?ts$/.test(file) || /\.(test|spec)\.[^.]+$/.test(file) || file.includes(".hanrel.")) continue;
    const segments = route(file);
    const shape = JSON.stringify(segments.map((s) => (typeof s === "string" ? s : s.rest ? 2 : 1)));
    if (shapes.has(shape)) fail(`${shapes.get(shape)} and ${file} serve the same path`);
    shapes.set(shape, file);
    functions.push({ segments, file: file.replace(source, "") + ext(file) });
  }
}
if (functions.length === 0) fail("no functions under api/");

// A literal beats a parameter, and that beats a rest parameter, from the left.
const rank = (s) => (s === undefined ? -1 : typeof s === "string" ? 0 : s.rest ? 2 : 1);
functions.sort((a, b) => {
  for (let i = 0; i < Math.max(a.segments.length, b.segments.length); i++) {
    const d = rank(a.segments[i]) - rank(b.segments[i]);
    if (d) return d;
  }
  return 0;
});

// CommonJS code bundled into an ES module still finds these.
const banner = 'import{createRequire as __hr}from"node:module";const require=__hr(import.meta.url),__filename=import.meta.filename,__dirname=import.meta.dirname;';
for (const [to, format] of [[".hanrel.mjs", ["--format=esm", `--banner:js=${banner}`]], [".hanrel.cjs", ["--format=cjs"]]]) {
  const entries = [...shapes.values()].filter((f) => ext(f) === to).map((f) => `./${f}`);
  if (entries.length === 0) continue;
  try {
    execFileSync(
      esbuild,
      [
        ...entries, ...format, "--bundle", "--packages=external", "--platform=node", "--target=node24", "--jsx=automatic",
        "--outdir=.", "--outbase=.", `--out-extension:.js=${to}`, "--log-level=warning",
      ],
      { cwd: app, stdio: "inherit" },
    );
  } catch {
    fail("bundling api/ failed");
  }
}

// The static part: what the build made, else public/. Never the repo root:
// next to functions it holds their source and config. A build directory counts
// only with an index.html: a repo may keep its build scripts in build/.
const statics = {};
const isFile = (p) => lstatSync(p, { throwIfNoEntry: false })?.isFile() ?? false;
const site = (built ? ["out", "dist", "build"] : []).find((d) => isDir(join(app, d)) && isFile(join(app, d, "index.html"))) ?? (isDir(join(app, "public")) ? "public" : undefined);
if (!site && built) {
  fail("the build script made no out, dist or build directory with an index.html, and there is no public directory. hanrel serves nothing else next to api/: write the site to one of them, or remove the build script if api/ is all there is");
}
if (!site && lstatSync(join(app, "index.html"), { throwIfNoEntry: false })) {
  fail("index.html is in the repo root, next to the source of the functions. hanrel does not publish the root when there is an api/. Move index.html and its assets to public/; api/ stays where it is");
}
mkdirSync(join(out, "public"), { recursive: true });
if (site) {
  for (const rel of walk(join(app, site), (name) => name.startsWith("."))) {
    const to = join(out, "public", rel);
    mkdirSync(dirname(to), { recursive: true });
    copyFileSync(join(app, site, rel), to);
    const data = readFileSync(to);
    statics[`/${rel}`] = { size: data.length, etag: `"${createHash("sha256").update(data).digest("hex").slice(0, 32)}"` };
  }
}
writeFileSync(join(out, "routes.json"), JSON.stringify({ functions, statics }));
console.log(`hanrel: ${functions.length} functions, ${Object.keys(statics).length} static files`);
for (const { segments, file } of functions) {
  console.log(`hanrel:   /${segments.map((s) => (typeof s === "string" ? s : `[${s.rest ? "..." : ""}${s.param}]`)).join("/")} (${file.replace(/\.hanrel\.[cm]js$/, "")})`);
}
