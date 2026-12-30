// The shared driver supplies the SQL and compares timings and storage across cores.
import { createMemoryDatabase, render } from "../../../impl/ts/src/tooling.ts";

const [rounds, commits, verify, kindCount, ...rest] = process.argv.slice(2);
const kinds = Number(kindCount);
const churn = rest.slice(0, kinds);
const setup = rest.slice(kinds);
const now = process.hrtime.bigint;
for (let round = 0; round < Number(rounds); round++) {
  const db = createMemoryDatabase({});
  for (const sql of setup) db.execute(sql);
  const loaded = db.storageBytes("main");
  const statements: string[] = [];
  for (let i = 0; i < Number(commits); i++) {
    statements.push(churn[i % kinds].replaceAll("{i}", String(i)));
  }
  const start = now();
  for (const sql of statements) db.execute(sql);
  const elapsed = now() - start;
  const churned = db.storageBytes("main");
  let result = "";
  const rows = db.query(verify);
  for (const row of rows) result = render(row[0]);
  rows.close();
  db.close();
  console.log(`${elapsed} ${loaded} ${churned} ${result}`);
}
