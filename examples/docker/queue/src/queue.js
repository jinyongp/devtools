import { randomUUID } from "node:crypto";
import { createClient } from "redis";

export async function connect() {
  // The client reconnects by itself when redis is replaced.
  const client = createClient({ url: "redis://redis:6379" });
  client.on("error", () => {});
  return client.connect();
}

export async function enqueue(client, name) {
  const id = randomUUID();
  await client.lPush("jobs", JSON.stringify({ id, name }));
  return id;
}
