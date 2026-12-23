// A small private API: a pool of 5 open Postgres connections, a table with an
// index, and a counter in Redis. Answers {"rows": n, "hits": n}.
const http = require("node:http");
const { Pool } = require("pg");
const { createClient } = require("redis");

const pool = new Pool({ connectionString: process.env.DATABASE_URL, max: 5, idleTimeoutMillis: 0 });
const redis = createClient({ url: process.env.REDIS_URL });
pool.on("error", () => {}); // the server went to sleep: the pool connects anew
redis.on("error", () => {});

async function start() {
  await redis.connect();
  await pool.query("CREATE TABLE IF NOT EXISTS items (id int PRIMARY KEY, name text NOT NULL)");
  await pool.query("INSERT INTO items SELECT i, md5(i::text) FROM generate_series(1, 20000) i ON CONFLICT DO NOTHING");
  await Promise.all(Array.from({ length: 5 }, () => pool.query("SELECT pg_sleep(0.2)")));
  http
    .createServer(async (_, res) => {
      try {
        const id = 1 + Math.floor(Math.random() * 20000);
        const [{ rows }, hits] = await Promise.all([pool.query("SELECT count(*)::int AS n FROM items WHERE id <= $1", [id]), redis.incr("hits")]);
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ rows: rows[0].n, hits }));
      } catch (e) {
        res.statusCode = 500;
        res.end(e.message);
      }
    })
    .listen(process.env.PORT || 4000);
}

start().catch((e) => {
  console.error(e.message);
  process.exit(1);
});
