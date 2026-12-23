// hanrel runs this in the image, in the standalone server's root, with the
// app's directory as argument. Next optimizes images with sharp, and
// an app can come without one that loads: Next 14 does not depend on it, and a
// lockfile made on a Mac can lack the Linux build. Then hanrel's own goes where
// Next looks: a pinned version, checked against the hashes in its lockfile.
import { execFileSync } from "node:child_process";
import { cpSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, realpathSync, renameSync, rmSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";

const root = resolve(".");
const app = resolve(process.argv[2]);
// From inside next, as next requires it.
const optimizer = join(realpathSync(dirname(createRequire(join(app, "server.js")).resolve("next/package.json"))), "dist/server/image-optimizer.js");

// loads makes a picture, in a process of its own: a broken native module can
// crash the one that loads it, and Node remembers what it did not find.
function loads() {
  try {
    const js = "require('module').createRequire(process.argv[1])('sharp')({create:{width:1,height:1,channels:3,background:'red'}}).webp().toBuffer().catch(()=>process.exit(1))";
    execFileSync(process.execPath, ["-e", js, optimizer], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
}

if (!loads()) {
  let dest = join(root, "node_modules/sharp");
  try {
    dest = dirname(createRequire(optimizer).resolve("sharp/package.json")); // there, but broken
  } catch {}
  const tmp = mkdtempSync(join(tmpdir(), "sharp-"));
  for (const f of ["package.json", "package-lock.json"]) copyFileSync(join(import.meta.dirname, `sharp-${f}`), join(tmp, f));
  execFileSync("npm", ["ci", "--ignore-scripts", "--no-audit", "--no-fund"], { cwd: tmp, stdio: "inherit" });
  // What sharp needs goes inside it, clear of the app's own versions.
  const mods = join(tmp, "node_modules");
  mkdirSync(join(mods, "sharp/node_modules"), { recursive: true });
  for (const m of readdirSync(mods)) {
    if (m !== "sharp" && !m.startsWith(".")) renameSync(join(mods, m), join(mods, "sharp/node_modules", m));
  }
  if (existsSync(dest)) dest = realpathSync(dest);
  rmSync(dest, { recursive: true, force: true });
  cpSync(join(mods, "sharp"), dest, { recursive: true });
  rmSync(tmp, { recursive: true, force: true });
  if (!loads()) throw new Error("hanrel: sharp does not load, so next/image would fail");
  console.log("hanrel: added sharp for next/image");
}
