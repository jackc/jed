// First-answer API timings for mise run bench:first_use.
import { openDatabase, type PreparedStatement, type Session } from "../../../impl/ts/src/lib.ts";
import { Checksum } from "./lib.ts";

const [path, sql, count] = process.argv.slice(2);
const limits = {
  maxCost: BigInt(process.env.MAX_COST!),
  lifetimeMaxCost: BigInt(process.env.LIFETIME_MAX_COST!),
  maxQueryMemoryBytes: BigInt(process.env.MAX_QUERY_MEMORY_BYTES!),
};
const now = process.hrtime.bigint;

function run(s: Session, times: (string | bigint | number)[], reuse?: PreparedStatement) {
  const start = now();
  const stmt = reuse ?? s.prepareStatement(sql);
  const prepared = now();
  const rows = s.queryPrepared(stmt, []);
  const cursor = now();
  let n = 0;
  const sum = new Checksum();
  try {
    for (const row of rows) {
      n++;
      for (const v of row) {
        switch (v.kind) {
          case "null":
            sum.null();
            break;
          case "int":
            sum.int(v.int);
            break;
          case "text":
            sum.text(v.text);
            break;
          default:
            throw new Error("unexpected result type");
        }
      }
      sum.endRow();
    }
    times.push(prepared - start, cursor - prepared, now() - cursor, n, sum.hex(), rows.cost);
  } finally {
    rows.close();
  }
  return stmt;
}

for (let pass = 0; pass < Number(count); pass++) {
  const start = now();
  const db = openDatabase(path, {});
  const opened = now();
  try {
    const s = db.session(limits);
    const times: (string | bigint | number)[] = [opened - start, now() - opened];
    try {
      const stmt = run(s, times);
      run(s, times, stmt);
      run(s, times);
      console.log(times.join("\t"));
    } finally {
      s.close();
    }
  } finally {
    db.close();
  }
}
