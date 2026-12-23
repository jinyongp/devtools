import { pool } from "./db.js";

await pool.query("CREATE TABLE IF NOT EXISTS visits (id serial PRIMARY KEY, at timestamptz NOT NULL DEFAULT now())");
console.log("migrated");
await pool.end();
