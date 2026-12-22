const http = require("http");

if (process.env.ECHO_SECRET) {
  console.log(`secret=${process.env.ECHO_SECRET}`);
}

http
  .createServer((req, res) => {
    res.end(`version=${process.env.VERSION}`);
  })
  .listen(process.env.PORT || 3000);
