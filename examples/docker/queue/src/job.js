import { connect, enqueue } from "./queue.js";

const client = await connect();
const id = await enqueue(client, "job");
const done = await client.brPop(`done:${id}`, 10);
console.log(done ? done.element : "no worker answered; start it with: project up worker");
client.destroy();
process.exitCode = done ? 0 : 1;
