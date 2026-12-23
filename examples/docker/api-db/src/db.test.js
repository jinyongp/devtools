import assert from "node:assert/strict";
import { after, test } from "node:test";
import { pool } from "./db.js";

after(() => pool.end());

test("the migrated table counts visits", async () => {
  const { rows } = await pool.query("SELECT count(*)::int AS visits FROM visits");
  assert.ok(rows[0].visits >= 0);
});
