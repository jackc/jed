import { readFileSync } from "node:fs";
import {
  openDatabase,
  queryMemoryPeak,
  queryMemoryUnderflows,
  render,
} from "../../impl/ts/src/tooling.ts";

const [path, plan, costLimit, memoryLimit] = process.argv.slice(2);
const db = openDatabase(path, { cacheBytes: 64 << 20, locking: "none" });
const session = db.session();
session.setMaxCost(BigInt(costLimit));
session.setMaxQueryMemoryBytes(BigInt(memoryLimit));
if (session.maxCost <= 0n || session.maxQueryMemoryBytes <= 0n) throw new Error("limits disabled");
try {
  for (const line of readFileSync(plan, "utf8").trimEnd().split("\n")) {
    const [name, mem, warmup, iterations, sql] = line.split("\t");
    const warm = Number(warmup);
    const end = warm + Number(iterations);
    session.setWorkMem(Number(mem));
    const stmt = session.prepareStatement(sql);
    const samples: number[] = [];
    let answer = "";
    let stats: string | undefined;
    for (let i = 0; i <= end; i++) {
      queryMemoryPeak.value = 0;
      let count = 0;
      const start = process.hrtime.bigint();
      const rows = session.queryPrepared(stmt);
      try {
        for (const row of rows) {
          count++;
          if (i === end) {
            for (const value of row) {
              const s = render(value);
              answer += Buffer.byteLength(s) + ":" + s;
            }
            answer += "|";
          }
        }
        const elapsed = Number(process.hrtime.bigint() - start);
        if (i >= warm && i < end) samples.push(elapsed);
        const current = [count, rows.cost, queryMemoryPeak.value].join("\t");
        stats ??= current;
        if (stats !== current || queryMemoryUnderflows.count) throw new Error(name);
      } finally {
        rows.close();
      }
    }
    console.log([name, stats, samples.join(","), answer].join("\t"));
  }
} finally {
  session.close();
  db.close();
}
