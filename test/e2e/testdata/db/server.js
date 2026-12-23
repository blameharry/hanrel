// Answers "redis=<visits> postgres=<reachable>" using only the linked env.
// hanrel's health check asks for the container's own address: not a visit.
const http = require("http");
const net = require("net");

const redis = new URL(process.env.REDIS_URL);
const pg = new URL(process.env.DATABASE_URL);

function talk(url, message, done) {
  const s = net.connect(Number(url.port), url.hostname);
  let got = "";
  s.setTimeout(3000, () => s.destroy(new Error("timeout")));
  s.on("data", (b) => {
    got += b.toString("latin1");
    const answer = done(got);
    if (answer !== undefined) {
      s.end();
      s.resolve(answer);
    }
  });
  return new Promise((resolve) => {
    s.resolve = resolve;
    s.on("error", (e) => resolve(e.message));
    s.write(message);
  });
}

http
  .createServer(async (req, res) => {
    if (req.headers.host !== "app.localtest") return res.end();
    const visits = await talk(redis, `AUTH ${redis.username} ${redis.password}\r\nINCR visits\r\n`, (got) => {
      const m = got.match(/^\+OK\r\n:(\d+)\r\n$/);
      return m ? m[1] : got.startsWith("-") ? got : undefined;
    });
    // An SSLRequest: any Postgres server answers it with one byte, N or S.
    const answer = await talk(pg, Buffer.from([0, 0, 0, 8, 4, 210, 22, 47]), (got) => got[0]);
    res.end(`redis=${visits} postgres=${answer === "N" || answer === "S"}`);
  })
  .listen(process.env.PORT || 3000);
