// The shared driver supplies the SQL, checks the images and compares timings.
import { writeFileSync } from "node:fs";
import { registerLayouts } from "../../../impl/ts/src/hostext/layouts.ts";
import {
  createMemoryDatabase,
  Environment,
  openDatabase,
  render,
} from "../../../impl/ts/src/tooling.ts";

const [
  path,
  rounds,
  probe,
  unrelated,
  edit,
  verify,
  insert,
  remove,
  orderedInsert,
  orderedCheck,
  extension,
  ...setup
] = process.argv.slice(2);
const second = path + ".mutations";
const third = path + ".ordered";
const environment =
  extension === "layouts" ? registerLayouts(Environment.builder()).build() : undefined;
const seed = createMemoryDatabase({ environment });
for (const sql of setup) seed.execute(sql);
const image = seed.serialize("main");
seed.close();
const open = (source = path) =>
  openDatabase(source, { environment, skipFsync: true, locking: "none" });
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
  writeFileSync(second, image);
  const commit = (target: string, sql: string) => {
    const d = open(target);
    const start = now();
    d.execute(sql);
    const duration = now() - start;
    d.close();
    return duration;
  };
  const added = commit(second, insert);
  const deleted = commit(second, remove);
  db = open(second);
  read(probe);
  db.close();
  writeFileSync(third, image);
  const ordered = commit(third, orderedInsert);
  db = open(third);
  read(orderedCheck);
  db.close();
  console.log(
    [opened, elapsed, write, reopen, update, added, deleted, ordered, result.join(",")].join(" "),
  );
}
