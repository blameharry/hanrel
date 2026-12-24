// Lets in the browsers of one site, the way the usual CORS middleware does.
const { WEB_ORIGIN: site, HANREL_SERVICE_URL: self, HANREL_ENV: env, PORT } = process.env;
require("http")
  .createServer((req, res) => {
    if (req.headers.origin === undefined) return res.end("up");
    if (req.headers.origin !== site) {
      res.statusCode = 403;
      return res.end("origin refused");
    }
    res.setHeader("Access-Control-Allow-Origin", site);
    res.end(JSON.stringify({ self, env }));
  })
  .listen(PORT);
