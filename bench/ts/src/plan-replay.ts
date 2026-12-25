// One diagnostic variant for mise run bench:plans. All fixtures return integers.
import {
  createDatabase,
  openDatabase,
  type PreparedStatement,
  type Session,
} from "../../../impl/ts/src/lib.ts";
import { Checksum } from "./lib.ts";

const [path, ms, sql, nsetup, ...args] = process.argv.slice(2);
const target = BigInt(ms) * 1_000_000n;
const setup = args.slice(0, Number(nsetup));
const request = args.slice(Number(nsetup));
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
const db = setup.length ? createDatabase(path, {}) : openDatabase(path, {});
function prepare(s: Session) {
  return request.length ? s.prepareStatementWithPlan(sql, request) : s.prepareStatement(sql);
}

type Answer = { rows: number; cost: bigint };
function run(s: Session, stmt: PreparedStatement, expected?: Answer): Answer {
  const rows = s.queryPrepared(stmt, []);
  const sum = expected ? null : new Checksum();
  try {
    let n = 0;
    for (const row of rows) {
      n++;
      if (sum) {
        for (const v of row) {
          if (v.kind !== "int") throw new Error("expected integer results");
          sum.int(v.int);
        }
        sum.endRow();
      }
    }
    if (sum) {
      const st = rows.stats;
      if (!st.complete || st.actualRows !== n || st.actualCost !== rows.cost)
        throw new Error("incomplete profile");
      console.log(["answer", n, sum.hex(), st.actualCost, ...st.planChoices].join("\t"));
      for (const p of st.plan) {
        console.log(
          [
            "node",
            p.depth,
            p.estimatedRows,
            p.estimatedCost,
            p.actualCost,
            p.node,
            p.detail,
            p.actualRows,
            p.inputRows,
            p.rowsRemoved,
            p.loops,
            p.hashBuildRows,
            p.hashProbeRows,
          ].join("\t"),
        );
      }
    } else if (!expected || n !== expected.rows || rows.cost !== expected.cost) {
      throw new Error("timing result differs");
    }
    return { rows: n, cost: rows.cost };
  } finally {
    rows.close();
  }
}

const profile = db.session({ ...limits, capturePlan: true });
for (const q of setup) profile.execute(q, []);
const answer = run(profile, prepare(profile));
profile.close();

const cap = Number((limits.lifetimeMaxCost - 1n) / answer.cost) - 1;
for (let phase = 0; target > 0n && phase < 8; phase++) {
  const fresh = phase % 4 === 0 || phase % 4 === 3;
  const s = db.session(limits);
  const reuse = prepare(s);
  run(s, reuse, answer);
  let parse = 0n;
  let count = 0;
  const start = process.hrtime.bigint();
  while (count === 0 || (process.hrtime.bigint() - start < target && count < cap)) {
    let stmt = reuse;
    if (fresh) {
      const t = process.hrtime.bigint();
      stmt = prepare(s);
      parse += process.hrtime.bigint() - t;
    }
    run(s, stmt, answer);
    count++;
  }
  const elapsed = process.hrtime.bigint() - start;
  s.close();
  if (phase >= 2) console.log(["time", fresh, count, elapsed, parse].join("\t"));
}
db.close();
