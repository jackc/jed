// Durable mutation worker. The controller replaces the closed file between requests.
import { createInterface } from "node:readline";
import { openDatabase } from "../../../impl/ts/src/lib.ts";
import { intValue } from "../../../impl/ts/src/value.ts";

function limit(name: string) {
  const n = BigInt(process.env[name] ?? "");
  if (n <= 0n) throw new Error(`invalid ${name}`);
  return n;
}

const limits = {
  maxCost: limit("MAX_COST"),
  lifetimeMaxCost: limit("LIFETIME_MAX_COST"),
  maxQueryMemoryBytes: limit("MAX_QUERY_MEMORY_BYTES"),
};
const path = process.argv[2];
if (!path) throw new Error("missing database path");
const now = process.hrtime.bigint;
for await (const line of createInterface({ input: process.stdin })) {
  const [arg, sql] = line.split("\t");
  if (!sql) throw new Error("missing SQL");
  const args = arg ? [intValue(BigInt(arg))] : [];
  const db = openDatabase(path, { synchronous: "on" });
  const s = db.session(limits);
  let output: string;
  try {
    s.execute("UPDATE maintenance_marker SET v = 1 WHERE id = 1");
    const stmt = s.prepareStatement(sql);
    s.execute("BEGIN");
    s.executePrepared(stmt, args);
    s.execute("ROLLBACK");

    const start = now();
    s.execute("BEGIN");
    const begun = now();
    const { changes, cost } = s.executePrepared(stmt, args);
    const executed = now();
    s.execute("COMMIT");
    const committed = now();
    output = [begun - start, executed - begun, committed - executed, changes, cost].join(" ");
  } finally {
    s.close();
    db.close();
  }
  console.log(output);
}
