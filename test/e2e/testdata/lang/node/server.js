require("node:http").createServer((_, res) => res.end("hello node")).listen(process.env.PORT);
