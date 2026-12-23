import { readFileSync } from "node:fs";
import pg from "pg";

export const pool = new pg.Pool({
  host: "db",
  user: "app",
  database: "app",
  // PostgreSQL reads its password file without the final newline.
  password: () => readFileSync("/run/secrets/db_password", "utf8").trimEnd(),
});
// A replaced database drops idle connections; the next query opens a new one.
pool.on("error", () => {});
