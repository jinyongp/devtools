import { connect } from "./queue.js";

process.on("SIGTERM", () => process.exit(0));
const client = await connect();
console.log("waiting for jobs");
for (;;) {
  const item = await client.brPop("jobs", 5).catch(() => null);
  if (!item) continue;
  const { id, name } = JSON.parse(item.element);
  const answer = `${process.env.GREETING}, ${name}`;
  await client.multi().lPush(`done:${id}`, answer).expire(`done:${id}`, 60).incr("processed").exec();
  console.log(`processed ${id}`);
}
