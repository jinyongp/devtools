import { createServer } from "node:http";
import { pool } from "./db.js";

const routes = {
  "/healthz": async () => {
    await pool.query("SELECT 1");
    return { ok: true };
  },
  "/": async () => {
    await pool.query("INSERT INTO visits DEFAULT VALUES");
    const { rows } = await pool.query("SELECT count(*)::int AS visits FROM visits");
    return rows[0];
  },
};

const server = createServer(async (request, response) => {
  const route = routes[request.url];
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
