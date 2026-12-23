import { createServer } from "node:http";
import { connect, enqueue } from "./queue.js";

const client = await connect();

const routes = {
  "GET /healthz": async () => ({ redis: await client.ping() }),
  "GET /": async () => ({ processed: Number(await client.get("processed")) }),
  "POST /jobs": async () => ({ queued: await enqueue(client, "api") }),
};

const server = createServer(async (request, response) => {
  const route = routes[`${request.method} ${request.url}`];
  try {
    const body = route ? await route() : { error: "not found" };
    response.writeHead(route ? 200 : 404, { "Content-Type": "application/json" }).end(JSON.stringify(body));
  } catch (error) {
    console.error(error.message);
    response.writeHead(500, { "Content-Type": "application/json" }).end(JSON.stringify({ error: error.message }));
  }
});
server.listen(3000, "0.0.0.0", () => console.log("listening"));
process.on("SIGTERM", () => process.exit(0));
