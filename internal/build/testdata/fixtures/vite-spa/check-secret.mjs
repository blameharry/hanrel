// Proves the project env reached the build as a BuildKit secret: the marker
// file exists only when the value is right, and the build fails otherwise.
// It never prints the value.
import { writeFileSync } from "node:fs";

if (process.env.BUILD_SECRET !== "buildsecretvalue") {
  console.error("BUILD_SECRET is missing or wrong");
  process.exit(1);
}
writeFileSync("dist/secret-ok.txt", "ok\n");
