const http = require("node:http");

http
  .createServer((req, res) => res.end("hello node\n"))
  .listen(Number(process.env.PORT || 3000));
