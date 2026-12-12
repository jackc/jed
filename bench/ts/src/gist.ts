// The shared driver supplies the SQL, checks the images and compares timings.
import { writeFileSync } from "node:fs";
import { createMemoryDatabase, openDatabase, render } from "../../../impl/ts/src/tooling.ts";

const [path, rounds, probe, unrelated, edit, verify, ...setup] = process.argv.slice(2);
const seed = createMemoryDatabase();
for (const sql of setup) seed.execute(sql);
const image = seed.serialize("main");
seed.close();
const open = () => openDatabase(path, { skipFsync: true, locking: "none" });
const now = process.hrtime.bigint;
for (let i = 0; i < Number(rounds); i++) {
  writeFileSync(path, image);
  let start = now();
  let db = open();
  const opened = now() - start;
  const result: string[] = [];
  const read = (sql: string) => {
    const rows = db.query(sql);
    for (const row of rows) result.push(render(row[0]));
    rows.close();
  };
  read(probe);
  const elapsed = now() - start;
  start = now();
  db.execute(unrelated);
  const write = now() - start;
  db.close();
  start = now();
  db = open();
  const reopen = now() - start;
  start = now();
  db.execute(edit);
  const update = now() - start;
  db.close();
  db = open();
  read(verify);
  db.close();
  console.log([opened, elapsed, write, reopen, update, result.join(",")].join(" "));
}
