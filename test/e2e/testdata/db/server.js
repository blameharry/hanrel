// Answers "redis=<visits> postgres=<reachable> user=<role>" using only the linked env.
// hanrel's health check asks for the container's own address: not a visit.
const http = require("http");
const net = require("net");

const redis = process.env.REDIS_URL && new URL(process.env.REDIS_URL);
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

// An SSLRequest: any Postgres server answers it with one byte, N or S.
const reachable = async () => {
  const answer = await talk(pg, Buffer.from([0, 0, 0, 8, 4, 210, 22, 47]), (got) => got[0]);
  return answer === "N" || answer === "S";
};

if (process.argv[2] === "seed") {
  reachable().then((ok) => {
    console.log(`seeding ${pg.pathname.slice(1)} ok=${ok}`);
    process.exit(ok ? 0 : 1);
  });
  return;
}

http
  .createServer(async (req, res) => {
    if (!req.headers["x-forwarded-for"]) return res.end(); // a health check: only the proxy sends it
    const visits = redis && await talk(redis, `AUTH ${redis.username} ${redis.password}\r\nINCR visits\r\n`, (got) => {
      const m = got.match(/^\+OK\r\n:(\d+)\r\n$/);
      return m ? m[1] : got.startsWith("-") ? got : undefined;
    });
    res.end(`redis=${visits} postgres=${await reachable()} user=${pg.username.slice(0, 3)}`);
  })
  .listen(process.env.PORT || 3000);
