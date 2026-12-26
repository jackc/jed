// Compare direct queries with an exact-SQL prepared statement cache in one session.
import { readFileSync } from "node:fs";
import { createDatabase, type PreparedStatement, type Session } from "../../../impl/ts/src/lib.ts";
import { intValue } from "../../../impl/ts/src/value.ts";

const [path, trace, mode, capacityArg, bytesArg] = process.argv.slice(2);
const capacity = Number(capacityArg);
const sqlBytes = Number(bytesArg);
if (
  (mode !== "auto" && mode !== "direct") ||
  ![capacity, sqlBytes].every((n) => Number.isSafeInteger(n) && n > 0)
)
  throw new Error("expected mode, entry limit and SQL byte limit");

function limit(name: string) {
  const n = BigInt(process.env[name] ?? "");
  if (n <= 0n) throw new Error(`invalid ${name}`);
  return n;
}

const lines = readFileSync(trace!, "utf8").split("\n");
if (lines.at(-1) === "") lines.pop();
const steps = lines.map((line) => {
  const [op, arg, sql, extra] = line.split("\t");
  if (!sql || extra !== undefined || !arg) throw new Error("malformed trace");
  return { op, param: BigInt(arg), sql };
});
const cache = new Map<string, { stmt: PreparedStatement; bytes: number }>();
let retained = 0;
let peakEntries = 0;
let peakBytes = 0;
let hits = 0;

function cached(session: Session, sql: string): PreparedStatement {
  const entry = cache.get(sql);
  if (entry) {
    hits++;
    cache.delete(sql);
    cache.set(sql, entry);
    return entry.stmt;
  }
  const stmt = session.prepareStatement(sql);
  const bytes = Buffer.byteLength(sql);
  if (bytes > sqlBytes) return stmt;
  // Map iteration follows insertion order. A hit reinserts its entry last.
  while (cache.size >= capacity || retained + bytes > sqlBytes) {
    const oldest = cache.keys().next().value!;
    retained -= cache.get(oldest)!.bytes;
    cache.delete(oldest);
  }
  cache.set(sql, { stmt, bytes });
  retained += bytes;
  peakEntries = Math.max(peakEntries, cache.size);
  peakBytes = Math.max(peakBytes, retained);
  return stmt;
}

const db = createDatabase(path!, {});
const session = db.session({
  maxCost: limit("MAX_COST"),
  lifetimeMaxCost: limit("LIFETIME_MAX_COST"),
  maxQueryMemoryBytes: limit("MAX_QUERY_MEMORY_BYTES"),
});
const answers: [bigint, bigint][] = [];
try {
  let i = 0;
  while (steps[i]?.op === "setup") session.execute(steps[i++]!.sql, []);
  const start = process.hrtime.bigint();
  for (; i < steps.length; i++) {
    const { op, param, sql } = steps[i]!;
    if (op === "exec") {
      session.execute(sql, []);
      continue;
    }
    if (op !== "query") throw new Error("unexpected trace operation");
    const params = [intValue(param)];
    const rows =
      mode === "direct"
        ? session.query(sql, params)
        : session.queryPrepared(cached(session, sql), params);
    try {
      let value: bigint | undefined;
      for (const row of rows) {
        if (value !== undefined || row.length !== 1 || row[0]?.kind !== "int")
          throw new Error("expected one integer");
        value = row[0].int;
      }
      if (value === undefined) throw new Error("expected one row");
      answers.push([value, rows.cost]);
    } finally {
      rows.close();
    }
  }
  const elapsed = process.hrtime.bigint() - start;
  console.log(["run", elapsed, hits, peakEntries, peakBytes].join("\t"));
  for (const answer of answers) console.log(answer.join("\t"));
} finally {
  session.close();
  db.close();
}
