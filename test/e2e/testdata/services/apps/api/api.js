// Counts its own starts on the disk.
const fs = require("fs");
const http = require("http");

const file = "/data/starts";
const starts = (fs.existsSync(file) ? Number(fs.readFileSync(file, "utf8")) : 0) + 1;
fs.writeFileSync(file, String(starts));

process.on("SIGTERM", () => process.exit(0));
http.createServer((req, res) => res.end(`starts=${starts}`)).listen(process.env.PORT);
