// bench-jed benchmarks the TS jed core (spec/design/benchmarks.md §6/§7). The core is
// imported relatively — Node's native type-stripping runs it with no build step, and
// this package's dependencies never touch impl/ts.
//
// It drives the public Database/Session API (createDatabase/openDatabase + one persistent
// Session), mirroring the Go and Rust harnesses, so a commit takes the same path an embedder's
// does — including the post-commit residency flip (spec/design/bplus-reshape.md B4).

import { mkdtempSync, rmSync } from "node:fs";
import { join } from "node:path";

import {
  type Database,
  type PreparedStatement,
  type Rows,
  type Session,
  SessionKey,
  createDatabase,
  hostValue,
  openDatabase,
} from "../../../impl/ts/src/lib.ts";
import { Environment } from "../../../impl/ts/src/environment.ts";
import { registerInet } from "../../../impl/ts/src/hostext/inet.ts";
import { registerLayouts } from "../../../impl/ts/src/hostext/layouts.ts";
import { arrayValue, intValue, render, textValue, type Value } from "../../../impl/ts/src/value.ts";

import {
  type Arg,
  Checksum,
  type ConcurrentOutcome,
  type CostNode,
  type Engine,
  type Observation,
  mainWith,
  readSidecar,
} from "./lib.ts";

function benchLimit(key: string): bigint {
  const raw = process.env[`JED_BENCH_${key}`];
  if (!raw) return 0n;
  const value = BigInt(raw);
  if (value <= 0n) throw new Error(`invalid benchmark limit ${key}`);
  return value;
}

const instrumentation = process.env.JED_BENCH_INSTRUMENTATION;
const limits = {
  capturePlan: instrumentation === "plan" || instrumentation === "plan_paths",
  capturePaths: instrumentation === "paths" || instrumentation === "plan_paths",
  maxCost: benchLimit("MAX_COST"),
  lifetimeMaxCost: benchLimit("LIFETIME_MAX_COST"),
  maxQueryMemoryBytes: benchLimit("MAX_QUERY_MEMORY_BYTES"),
};

class JedEngine implements Engine {
  readonly hostFunctions = true; // every handle carries benchExtensions() (benchmarks.md §8.2)
  readonly arrayParams = true; // an int_array parameter binds as a bigint array (benchmarks.md §3)
  private readonly db: Database;
  // The persistent connection the bench drives (BEGIN/COMMIT/ROLLBACK span calls).
  private readonly sess: Session;
  private stmts: PreparedStatement[] = [];
  private readonly dataDir: string;
  private readonly dataset: string;
  private readonly scratch: string | null;

  constructor(db: Database, dataDir: string, dataset: string, scratch: string | null) {
    this.db = db;
    this.sess = db.session(limits);
    this.dataDir = dataDir;
    this.dataset = dataset;
    this.scratch = scratch;
  }

  async exec(sql: string): Promise<void> {
    this.sess.execute(sql, []);
  }

  async prepare(sql: string): Promise<void> {
    this.stmts.push(this.sess.prepareStatement(sql));
  }

  async queryPrepared(args: Arg[], sum: Checksum | null, slot = 0): Promise<number> {
    return drainRows(this.sess.queryPrepared(this.stmts[slot], bindArgs(args)), sum);
  }

  async execPrepared(args: Arg[], slot = 0): Promise<void> {
    this.sess.executePrepared(this.stmts[slot], bindArgs(args));
  }

  async observeInt(sql: string): Promise<bigint> {
    const reader = this.db.readSession(limits);
    try {
      const rows = reader.query(sql, []);
      try {
        for (const row of rows) if (row[0].kind === "int") return row[0].int;
      } finally {
        rows.close();
      }
      throw new Error("invalid observer result");
    } finally {
      reader.close();
    }
  }

  costProbe(slot: number, sql: string, args: Arg[], observations: Observation[]): CostNode[] {
    const rows = this.sess.queryPrepared(this.stmts[slot], bindArgs(args));
    try {
      const nodes: CostNode[] = [];
      const dml = sql.startsWith("EXPLAIN (ANALYZE, VERBOSE) ");
      for (const row of rows) {
        if (!dml) continue;
        const [depth, node, detail, n, est, actual, ...counts] = row;
        if (
          depth.kind !== "int" ||
          node.kind !== "text" ||
          detail.kind !== "text" ||
          n.kind !== "int" ||
          est.kind !== "int" ||
          actual.kind !== "int" ||
          counts.length !== 6
        ) {
          throw new Error("unexpected EXPLAIN ANALYZE row");
        }
        if (depth.int > 0n)
          nodes.push([
            Number(depth.int) - 1,
            n.int,
            est.int,
            actual.int,
            node.text,
            detail.text,
            counts.map((v) => {
              if (v.kind !== "int") throw new Error("invalid cardinality");
              return v.int;
            }),
          ]);
      }
      if (dml) return nodes;
      const stats = rows.stats;
      if (sql.startsWith("ALTER "))
        return [[0, -1n, -1n, stats.actualCost, "Alter", "", Array(6).fill(-1n)]];
      if (
        !stats.complete ||
        (limits.capturePlan &&
          (stats.plan[0]?.actualCost !== stats.actualCost ||
            stats.plan[0].actualRows !== BigInt(stats.actualRows)))
      ) {
        throw new Error(`missing or inconsistent native profile for ${sql}`);
      }
      if (limits.capturePaths || instrumentation === "stats") {
        observations.push([
          stats.actualRows,
          stats.actualCost,
          stats.paths.map((p) => [p.path, p.calls, p.rows, p.materializedRows, p.decodedBytes]),
        ]);
      }
      return stats.plan.map((p) => [
        p.depth,
        p.estimatedRows,
        p.estimatedCost,
        p.actualCost,
        p.node,
        p.detail,
        [p.actualRows, p.inputRows, p.rowsRemoved, p.loops, p.hashBuildRows, p.hashProbeRows],
      ]);
    } finally {
      rows.close();
    }
  }

  async queryInt(sql: string): Promise<bigint> {
    const rows = this.sess.query(sql, []);
    try {
      for (const row of rows) {
        const v = row[0];
        if (v.kind === "int") return v.int;
      }
    } finally {
      rows.close();
    }
    throw new Error(`expected one integer from ${sql}`);
  }

  async storedFingerprint(): Promise<string> {
    return readSidecar(this.dataDir, this.dataset, "jed");
  }

  async close(): Promise<void> {
    // Release the file descriptor and buffer pool: the cold_open kind opens a fresh handle per
    // iteration (benchmarks.md §8.3), so a handle must not outlive its bench.
    this.sess.close();
    this.db.close();
    if (this.scratch !== null) {
      rmSync(this.scratch, { recursive: true, force: true });
    }
  }

  // concurrentRead mints a reader Session per block from the Database already opened for this run
  // (the slice-7 convergence, session.md §2.4/§10) — every Session shares the one Database's
  // committed snapshot + buffer pool. The single-threaded TS core runs the blocks SEQUENTIALLY (no
  // parallel speedup, documented), but the per-block partition + fold makes the answer checksum
  // identical to the threaded Go/Rust cores (benchmarks.md §8.1).
  async concurrentRead(
    sql: string,
    warm: Arg[][][],
    meas: Arg[][][],
    expectRows: number,
  ): Promise<ConcurrentOutcome> {
    const readers = meas.length;
    const sessions: Session[] = Array.from({ length: readers }, () => this.db.readSession(limits));
    try {
      // Pass 1 — warmup, untimed: populate the shared buffer pool.
      for (let r = 0; r < readers; r++) {
        for (const args of warm[r]) runReaderQuery(sessions[r], sql, args, null);
      }
      // Pass 2 — measured (wall-clock).
      const blockHexes: string[] = [];
      const elapsed: bigint[] = [];
      let rowsTotal = 0;
      const start = process.hrtime.bigint();
      for (let r = 0; r < readers; r++) {
        const sum = new Checksum();
        for (const args of meas[r]) {
          const t0 = process.hrtime.bigint();
          const n = runReaderQuery(sessions[r], sql, args, sum);
          elapsed.push(process.hrtime.bigint() - t0);
          rowsTotal += n;
          if (expectRows > 0 && n !== expectRows) {
            throw new Error(`expected ${expectRows} rows per iteration, got ${n}`);
          }
        }
        blockHexes.push(sum.hex());
      }
      const wallNs = process.hrtime.bigint() - start;
      return { blockHexes, elapsed, rowsTotal, wallNs };
    } finally {
      for (const s of sessions) s.close();
    }
  }
}

// benchMix is the bench host functions' arithmetic (benchmarks.md §8.2) — cheap on purpose, so the
// timings expose per-call overhead.
function benchMix(v: Value): Value {
  return intValue(((v as { kind: "int"; int: bigint }).int * 2654435761n) % 1000003n);
}

// The bench host type bench_value (benchmarks.md §8.2): its body is a signed 64-bit integer, 8 bytes
// big-endian, and its text form that integer in decimal.
function benchValueBody(n: bigint): Uint8Array {
  const body = new Uint8Array(8);
  new DataView(body.buffer).setBigInt64(0, n);
  return body;
}

function benchValueInput(text: string): Uint8Array {
  if (!/^[+-]?[0-9]+$/.test(text)) throw new Error(`invalid bench_value: ${text}`);
  const n = BigInt(text);
  if (BigInt.asIntN(64, n) !== n) throw new Error(`bench_value out of range: ${text}`);
  return benchValueBody(n);
}

function benchValueOutput(body: Uint8Array): string {
  return new DataView(body.buffer, body.byteOffset, body.byteLength).getBigInt64(0).toString();
}

// benchValue is benchMix's result as a bench_value. TypeScript builds a host value by name
// (hostValue); the engine binds it to the declared result type in place (host-types.md §3).
function benchValue(v: Value): Value {
  const n = ((v as { kind: "int"; int: bigint }).int * 2654435761n) % 1000003n;
  return hostValue("bench_value", benchValueBody(n));
}

// benchEnvironment registers the same arithmetic as row, session, batch and lane kernels,
// plus variants returning the bench host type.
function benchEnvironment(): Environment {
  const multiplier = new SessionKey(() => 2654435761n);
  const builder = Environment.builder();
  if (process.env.JED_BENCH_KEY_EXTENSIONS === "1") registerLayouts(registerInet(builder));
  return builder
    .registerType({
      name: "bench_value",
      componentId: "jed.bench/bench_value",
      version: 0,
      input: benchValueInput,
      output: benchValueOutput,
    })
    .registerFunction({
      name: "bench_mix_row",
      argTypes: ["i32"],
      result: "i64",
      volatility: "immutable",
      kernel: (_ctx, args) => benchMix(args[0]),
    })
    .registerFunction({
      name: "bench_mix_session",
      argTypes: ["i32"],
      result: "i64",
      volatility: "stable",
      kernel: (ctx, args) => {
        const x = (args[0] as { kind: "int"; int: bigint }).int;
        return intValue((x * multiplier.get(ctx)!) % 1000003n);
      },
    })
    .registerFunction({
      name: "bench_mix_batch",
      argTypes: ["i32"],
      result: "i64",
      volatility: "immutable",
      batchKernel: (_ctx, args, out) => {
        for (const v of args[0]) out.push(benchMix(v));
      },
    })
    .registerFunction({
      name: "bench_mix_lane",
      argTypes: ["i32"],
      result: "i64",
      volatility: "immutable",
      laneKernel: (_ctx, args, out) => {
        const xs = args[0] as Int32Array;
        const o = out as BigInt64Array;
        for (let i = 0; i < xs.length; i++) o[i] = (BigInt(xs[i]!) * 2654435761n) % 1000003n;
      },
    })
    .registerFunction({
      name: "bench_value_row",
      argTypes: ["i32"],
      result: "bench_value",
      volatility: "immutable",
      kernel: (_ctx, args) => benchValue(args[0]),
    })
    .registerFunction({
      name: "bench_value_batch",
      argTypes: ["i32"],
      result: "bench_value",
      volatility: "immutable",
      batchKernel: (_ctx, args, out) => {
        for (const v of args[0]) out.push(benchValue(v));
      },
    })
    .build();
}

function bindArgs(args: Arg[]): Value[] {
  return args.map((a) =>
    typeof a === "bigint"
      ? intValue(a)
      : typeof a === "string"
        ? textValue(a)
        : arrayValue(a.map((n) => intValue(n))),
  );
}

// drainRows pulls a cursor to exhaustion, folding each row into sum (when non-null), and returns the
// row count. The cursor is closed after the drain — on a mid-drain error too — releasing its
// reader-liveness pin (JS has no destructor to release it later).
function drainRows(rows: Rows, sum: Checksum | null): number {
  try {
    let n = 0;
    for (const row of rows) {
      n++;
      if (sum === null) continue;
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
          case "host":
            // A host value (the bench_value results) hashes as its type's output text.
            sum.text(render(v));
            break;
          default:
            throw new Error(`unexpected result kind ${v.kind}`);
        }
      }
      sum.endRow();
    }
    if (instrumentation) {
      const stats = rows.stats;
      if (
        !stats.complete ||
        stats.actualRows !== n ||
        stats.actualCost !== rows.cost ||
        (limits.capturePlan &&
          (stats.plan[0]?.actualCost !== stats.actualCost ||
            stats.plan[0].actualRows !== BigInt(stats.actualRows)))
      )
        throw new Error("invalid execution stats");
    }
    return n;
  } finally {
    rows.close();
  }
}

// runReaderQuery runs one query through a reader Session, re-parsing the SQL each call — deliberate
// (benchmarks.md §8.1): a constant per-query parse cost is included, uniform across the jed cores.
function runReaderQuery(sess: Session, sql: string, args: Arg[], sum: Checksum | null): number {
  return drainRows(sess.query(sql, bindArgs(args)), sum);
}

function openScratch(dataDir: string, synchronous: "on" | "off"): Engine {
  const dir = mkdtempSync(join(dataDir, "scratch-"));
  const db = createDatabase(join(dir, "scratch.jed"), {
    environment: benchEnvironment(),
    synchronous,
  });
  return new JedEngine(db, dataDir, "scratch", dir);
}

await mainWith({
  engine: "jed",
  lang: "ts",
  variant: "core",
  async open(dataDir: string, dataset: string): Promise<Engine> {
    if (dataset === "scratch") {
      return openScratch(dataDir, "on");
    }
    const db = openDatabase(join(dataDir, `${dataset}.jed`), { environment: benchEnvironment() });
    return new JedEngine(db, dataDir, dataset, null);
  },
  // A fresh scratch database under synchronous = off (spec/design/validated-cow.md §4): commits
  // batch their durable barrier.
  async openRelaxed(dataDir: string): Promise<Engine> {
    return openScratch(dataDir, "off");
  },
  async openCache(dataDir: string, dataset: string, cacheBytes: number): Promise<Engine> {
    const db = openDatabase(join(dataDir, `${dataset}.jed`), {
      environment: benchEnvironment(),
      cacheBytes,
    });
    return new JedEngine(db, dataDir, dataset, null);
  },
});
