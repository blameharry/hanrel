// Answers with what the private service says, reached by its name.
const http = require("http");

http
  .createServer(async (req, res) => {
    try {
      const r = await fetch("http://api:4000/");
      res.end(`web got: ${await r.text()}`);
    } catch (err) {
      res.statusCode = 404; // healthy on its own: the test asks for the body
      res.end(`no api: ${err.cause ?? err}`);
    }
  })
  .listen(process.env.PORT);
