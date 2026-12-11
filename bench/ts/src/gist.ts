// The shared driver supplies the SQL, checks the images and compares timings.
import { writeFileSync } from "node:fs";
import { createMemoryDatabase, openDatabase, render } from "../../../impl/ts/src/tooling.ts";

const [path, rounds, probe, ...setup] = process.argv.slice(2);
const seed = createMemoryDatabase();
for (const sql of setup) seed.execute(sql);
const image = seed.serialize("main");
seed.close();
for (let i = 0; i < Number(rounds); i++) {
  writeFileSync(path, image);
  const start = process.hrtime.bigint();
  const db = openDatabase(path, { skipFsync: true, locking: "none" });
  const opened = process.hrtime.bigint() - start;
  const rows = db.query(probe);
  const result = [];
  for (const row of rows) result.push(render(row[0]));
  const elapsed = process.hrtime.bigint() - start;
  rows.close();
  db.close();
  console.log(opened.toString(), elapsed.toString(), result.join(","));
}
