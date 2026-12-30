// Shared plumbing for the TS benchmark harness binaries (spec/design/benchmarks.md).
// Mirrors bench/go/internal/bench: the splitmix64 param stream (over BigInt, masked to
// 64 bits), the FNV-1a answer checksum, corpus/dataset parsing, fingerprint checks, and
// the engine-agnostic run loop. Each src/bench-*.ts contributes only its driver. The
// runner is async because the PG driver is; the jed and SQLite engines are sync inside.

import { createHash } from "node:crypto";
import { closeSync, openSync, readFileSync, writeFileSync } from "node:fs";
import { parse as parseToml } from "smol-toml";

const MASK = 0xffffffffffffffffn;

// --- splitmix64 (benchmarks.md §4; vectors pinned in tests/prng.test.ts) ---

export class Prng {
  private z: bigint;

  constructor(seed: bigint) {
    this.z = seed & MASK;
  }

  next(): bigint {
    this.z = (this.z + 0x9e3779b97f4a7c15n) & MASK;
    let x = this.z;
    x = ((x ^ (x >> 30n)) * 0xbf58476d1ce4e5b9n) & MASK;
    x = ((x ^ (x >> 27n)) * 0x94d049bb133111ebn) & MASK;
    return x ^ (x >> 31n);
  }

  // Bounded draw in [lo, hi] — modulo bias accepted, identical everywhere.
  intUniform(lo: bigint, hi: bigint): bigint {
    const span = hi - lo + 1n;
    return lo + (this.next() % span);
  }

  // Lowercase ASCII string, length in [minLen, maxLen].
  text(minLen: bigint, maxLen: bigint): string {
    const n = Number(this.intUniform(minLen, maxLen));
    let s = "";
    for (let i = 0; i < n; i++) {
      s += String.fromCharCode(97 + Number(this.next() % 26n));
    }
    return s;
  }
}

// --- FNV-1a 64 answer checksum (benchmarks.md §6) ---

const FNV_OFFSET = 0xcbf29ce484222325n;
const FNV_PRIME = 0x100000001b3n;
const encoder = new TextEncoder();

export class Checksum {
  private h = FNV_OFFSET;
  private total = 0n;
  private readonly unordered: boolean;
  private readonly real: DataView | null;
  private readonly realText: number;

  constructor(options: { unorderedRows?: boolean; realText?: number } = {}) {
    this.unordered = options.unorderedRows === true;
    this.realText = options.realText ?? 0;
    this.real = this.realText > 0 ? new DataView(new ArrayBuffer(4)) : null;
  }

  private bytes(s: string): void {
    let h = this.h;
    for (const b of encoder.encode(s)) {
      h = ((h ^ BigInt(b)) * FNV_PRIME) & MASK;
    }
    this.h = h;
  }

  private sep(b: bigint): void {
    this.h = ((this.h ^ b) * FNV_PRIME) & MASK;
  }

  null(): void {
    this.bytes("NULL");
    this.sep(0x1fn);
  }

  int(n: bigint): void {
    this.bytes(n.toString());
    this.sep(0x1fn);
  }

  // intLike renders an integer that a driver delivered as number/string/bigint —
  // String() of each is the same canonical decimal form.
  intLike(v: number | string | bigint): void {
    this.bytes(String(v));
    this.sep(0x1fn);
  }

  text(s: string): void {
    if (this.real) {
      if (!/^[+-]?(?:\d+(?:\.\d+)?|\.\d+)(?:[eE][+-]?\d+)?$/.test(s)) {
        throw new Error("expected finite real text");
      }
      this.real.setFloat32(0, Number(s));
      if (!Number.isFinite(this.real.getFloat32(0))) throw new Error("expected finite real text");
      s = this.real.getUint32(0).toString();
    }
    this.bytes(s);
    this.sep(0x1fn);
  }

  // WASM returns rendered strings without type tags. Only the trailing
  // real_text fields are real results. Preserve all preceding fields.
  renderedRow(row: (string | null)[]): void {
    const firstReal = row.length - this.realText;
    if (firstReal < 0) throw new Error("real_text exceeds result width");
    for (const [i, value] of row.entries()) {
      if (value === null) this.null();
      else if (i < firstReal) this.intLike(value);
      else this.text(value);
    }
    this.endRow();
  }

  endRow(): void {
    this.sep(0x1en);
    if (this.unordered) {
      this.total = (this.total + this.h) & MASK;
      this.h = FNV_OFFSET;
    }
  }

  hex(): string {
    return (this.unordered ? this.total : this.h).toString(16).padStart(16, "0");
  }
}

// --- corpus (benchmarks.toml — benchmarks.md §3) ---

export interface Param {
  gen: string;
  min: bigint;
  max: bigint;
  start: bigint;
  minLen: bigint;
  maxLen: bigint;
  // int_window: base is the 0-based index of an EARLIER param; the value is that param's value +
  // intUniform(offMin, offMax). Lets a bench express a selective fixed-width range around a base
  // param (both endpoints const-sources).
  base: bigint;
  offMin: bigint;
  offMax: bigint;
  // int_array: a one-dimensional bigint array bound as one parameter — its length drawn from
  // intUniform(minLen, maxLen), then each element from intUniform(elemMin, elemMax).
  elemMin: bigint;
  elemMax: bigint;
}

interface Step {
  sql: string;
  args: number[];
  query: boolean;
}

export interface Bench {
  steps: Step[];
  verifySql: string;
  observerSql: string;
  name: string;
  dataset: string;
  kind: string;
  sql: string;
  warmup: number;
  iterations: number;
  timeMs: number;
  checkIterations: number;
  unorderedRows: boolean;
  realText: number;
  seed: bigint;
  expectRowsPerIter: number; // 0 = unchecked
  engines: string[];
  batch: number;
  readers: number; // concurrent_read: reader Sessions
  hostFunctions: boolean; // calls the bench host functions (benchmarks.md §8.2)
  relaxed: boolean; // write_durable under each engine's relaxed-durability mode (benchmarks.md §8)
  cacheBytes: number; // the jed page-cache budget for this bench; 0 = default (benchmarks.md §8.1)
  setupSql: string[];
  sqlOverride: Record<string, string>;
  setupSqlOverride: Record<string, string[]>;
  params: Param[];
}

export function sqlFor(b: Bench, engine: string): string {
  return b.sqlOverride[engine] ?? b.sql;
}

export function setupSqlFor(b: Bench, engine: string): string[] {
  return b.setupSqlOverride[engine] ?? b.setupSql;
}

export function runsOn(b: Bench, engine: string): boolean {
  return b.engines.length === 0 || b.engines.includes(engine);
}

// smol-toml parses integers as number (or bigint when large); normalize.
function big(v: unknown): bigint {
  if (typeof v === "bigint") return v;
  if (typeof v === "number") return BigInt(v);
  return 0n;
}

function num(v: unknown): number {
  if (typeof v === "number") return v;
  if (typeof v === "bigint") return Number(v);
  return 0;
}

function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function strList(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
}

export function loadCorpus(corpusDir: string): Bench[] {
  const doc = parseToml(readFileSync(`${corpusDir}/benchmarks.toml`, "utf8")) as Record<
    string,
    unknown
  >;
  if (num(doc.schema_version) !== 1) {
    throw new Error("benchmarks.toml: unsupported schema_version");
  }
  const benches: Bench[] = [];
  for (const raw of doc.bench as Record<string, unknown>[]) {
    const params: Param[] = [];
    for (const p of (raw.param as Record<string, unknown>[] | undefined) ?? []) {
      params.push({
        gen: str(p.gen),
        min: big(p.min),
        max: big(p.max),
        start: big(p.start),
        minLen: big(p.min_len),
        maxLen: big(p.max_len),
        base: big(p.base),
        offMin: big(p.off_min),
        offMax: big(p.off_max),
        elemMin: big(p.elem_min),
        elemMax: big(p.elem_max),
      });
    }
    const steps: Step[] = [];
    for (const step of (raw.step as Step[] | undefined) ?? []) {
      if (step.args.some((n) => !Number.isInteger(n) || n < 1 || n > params.length)) {
        throw new Error("step arg out of range");
      }
      steps.push(step);
    }
    benches.push({
      steps,
      verifySql: str(raw.verify_sql),
      observerSql: str(raw.observer_sql),
      name: str(raw.name),
      dataset: str(raw.dataset),
      kind: str(raw.kind),
      sql: str(raw.sql),
      warmup: num(raw.warmup),
      iterations: num(raw.iterations),
      timeMs: num(raw.time_ms),
      checkIterations: num(raw.check_iterations),
      unorderedRows: raw.unordered_rows === true,
      realText: num(raw.real_text),
      seed: big(raw.seed),
      expectRowsPerIter: num(raw.expect_rows_per_iter),
      engines: strList(raw.engines),
      batch: num(raw.batch),
      readers: num(raw.readers),
      hostFunctions: raw.host_functions === true,
      relaxed: raw.relaxed === true,
      cacheBytes: num(raw.cache_bytes),
      setupSql: strList(raw.setup_sql),
      sqlOverride: (raw.sql_override as Record<string, string> | undefined) ?? {},
      setupSqlOverride: (raw.setup_sql_override as Record<string, string[]> | undefined) ?? {},
      params,
    });
  }
  return benches;
}

// --- datasets (datasets.toml — only the committed row counts the harness needs) ---

export function datasetTableRows(corpusDir: string, dataset: string, table: string): bigint {
  const doc = parseToml(readFileSync(`${corpusDir}/datasets.toml`, "utf8")) as Record<
    string,
    unknown
  >;
  for (const ds of doc.dataset as Record<string, unknown>[]) {
    if (str(ds.name) !== dataset) continue;
    for (const t of (ds.table as Record<string, unknown>[] | undefined) ?? []) {
      if (str(t.name) === table) return big(t.rows);
    }
  }
  throw new Error(`datasets.toml: no table ${table} in dataset ${dataset}`);
}

// --- fingerprint (benchmarks.md §5) ---

export function corpusFingerprint(corpusDir: string): string {
  return createHash("sha256")
    .update(readFileSync(`${corpusDir}/datasets.toml`))
    .digest("hex");
}

export function readSidecar(dataDir: string, dataset: string, engine: string): string {
  try {
    return readFileSync(`${dataDir}/${dataset}.${engine}.fingerprint`, "utf8").trim();
  } catch {
    return "";
  }
}

export function staleErr(dataset: string, engine: string): Error {
  return new Error(`stale benchmark data for ${dataset}/${engine}: run 'mise run bench:setup'`);
}

// --- param stream (benchmarks.md §3: one stream across warmup + measured) ---

export type Arg = bigint | string | bigint[];

// scalarArgs is the args of a driver without arrayParams, whose runner skips every bench with an
// int_array parameter: an array here is a harness bug.
export function scalarArgs(args: Arg[]): (bigint | string)[] {
  return args.map((a) => {
    if (Array.isArray(a)) throw new Error("this driver binds no array parameters");
    return a;
  });
}

export class ParamStream {
  private readonly params: Param[];
  private readonly prng: Prng;
  private readonly serials: bigint[];

  constructor(b: Bench) {
    this.params = b.params;
    this.prng = new Prng(b.seed);
    this.serials = b.params.map((p) => p.start);
  }

  next(): Arg[] {
    // Sequential (not .map) so int_window can reference an EARLIER arg in the same row.
    const args: Arg[] = [];
    this.params.forEach((p, i) => {
      switch (p.gen) {
        case "serial":
          args.push(this.serials[i]++);
          break;
        case "int_uniform":
          args.push(this.prng.intUniform(p.min, p.max));
          break;
        case "int_window": {
          const base = args[Number(p.base)];
          if (typeof base !== "bigint") throw new Error("int_window base must be an int param");
          args.push(base + this.prng.intUniform(p.offMin, p.offMax));
          break;
        }
        case "text":
          args.push(this.prng.text(p.minLen, p.maxLen));
          break;
        case "int_array": {
          const n = this.prng.intUniform(p.minLen, p.maxLen);
          const arr: bigint[] = [];
          for (let j = 0n; j < n; j++) arr.push(this.prng.intUniform(p.elemMin, p.elemMax));
          args.push(arr);
          break;
        }
        default:
          throw new Error(`unknown param gen ${p.gen}`);
      }
    });
    return args;
  }
}

// --- the engine contract ---

export type CostNode = [number, bigint, bigint, bigint, string, string, bigint[]];
// One untimed read's delivered rows, metered cost and physical path counters.
export type Observation = [number, bigint, [string, bigint, bigint, bigint, bigint][]];

// One open handle onto one dataset's database. prepare() takes the corpus's $N SQL as
// authored (a driver that needs ?N rewrites it itself) and stores the statement
// internally. Native drivers assign consecutive slots starting at zero.
export interface Engine {
  costProbe?(slot: number, sql: string, args: Arg[], observations: Observation[]): CostNode[];
  exec(sql: string): Promise<void>;
  prepare(sql: string): Promise<void>;
  queryPrepared(args: Arg[], sum: Checksum | null, slot?: number): Promise<number>;
  execPrepared(args: Arg[], slot?: number): Promise<void>;
  queryInt(sql: string): Promise<bigint>;
  observeInt?(sql: string): Promise<bigint>;
  storedFingerprint(): Promise<string>;
  close(): Promise<void>;
  // OPTIONAL concurrent_read support (spec/design/benchmarks.md §8.1): open one reader per
  // block over the same committed data and run the blocks (parallel on a threaded core; the
  // single-threaded TS core runs them sequentially). warm/meas are pre-partitioned into
  // `readers` contiguous blocks. A driver that omits it (the wasm wrap) is skipped.
  concurrentRead?(
    sql: string,
    warm: Arg[][][],
    meas: Arg[][][],
    expectRows: number,
  ): Promise<ConcurrentOutcome>;
  // OPTIONAL: true when the driver registered the bench host functions (bench_mix_row /
  // bench_mix_batch / bench_mix_lane, benchmarks.md §8.2). A driver without it skips a host_functions
  // bench.
  hostFunctions?: boolean;
  // OPTIONAL: true when the driver binds an int_array parameter as an array (benchmarks.md §3). A
  // driver without it skips a bench with one.
  arrayParams?: boolean;
}

// ConcurrentOutcome is what a driver's concurrentRead returns (benchmarks.md §8.1):
// blockHexes are the per-reader-block FNV checksums in reader-index order (the runner folds
// them in that order into the one partition-invariant answer checksum), elapsed the merged
// per-query latencies, wallNs the wall clock of the timed phase.
export interface ConcurrentOutcome {
  blockHexes: string[];
  elapsed: bigint[];
  rowsTotal: number;
  wallNs: bigint;
}

export interface Config {
  engine: string; // jed | postgres | sqlite
  lang: string; // ts
  variant: string; // core | porsager | node-sqlite
  // dataset is "small" | "large" | "scratch"; "scratch" must yield a fresh, empty database.
  open(dataDir: string, dataset: string): Promise<Engine>;
  // OPTIONAL: a fresh scratch database under jed's synchronous = off, for a `relaxed` bench
  // (benchmarks.md §8). A jed driver without it skips such a bench; PostgreSQL and SQLite switch
  // modes through the bench's setup_sql_override instead.
  openRelaxed?(dataDir: string): Promise<Engine>;
  // OPTIONAL: open a dataset with a jed page-cache budget, for a bench that sets `cache_bytes` (the
  // larger-than-pool lanes, benchmarks.md §8.1). A jed driver without it skips such a bench; the
  // other engines ignore the field.
  openCache?(dataDir: string, dataset: string, cacheBytes: number): Promise<Engine>;
}

// --- $N → ?N for SQLite (benchmarks.md §3) ---

export function rewritePlaceholders(sql: string): string {
  return sql.replace(/\$(\d+)/g, "?$1");
}

// --- the run loop (mirrors bench/go/internal/bench/runner.go) ---

interface ResultLine {
  schema: number;
  bench: string;
  dataset: string;
  engine: string;
  lang: string;
  variant: string;
  iterations: number;
  warmup: number;
  readers: number;
  total_ns: number;
  ns_per_op: number;
  min_ns: number;
  p50_ns: number;
  p90_ns: number;
  p99_ns: number;
  rows_total: number;
  checksum: string;
  fingerprint: string;
  started_at: string;
}

// partition tiles items into n contiguous blocks (the first len%n get one extra) — the
// deterministic per-reader split the concurrent_read checksum folds over (benchmarks.md §6).
function partition<T>(items: T[], n: number): T[][] {
  const blocks: T[][] = [];
  const base = Math.floor(items.length / n);
  const extra = items.length % n;
  let idx = 0;
  for (let r = 0; r < n; r++) {
    const size = base + (r < extra ? 1 : 0);
    blocks.push(items.slice(idx, idx + size));
    idx += size;
  }
  return blocks;
}

async function run(
  cfg: Config,
  corpusDir: string,
  dataDir: string,
  filter: string,
  done: Set<string>,
  out: number,
): Promise<void> {
  const benches = loadCorpus(corpusDir);
  const want = corpusFingerprint(corpusDir);
  for (const b of benches) {
    if (filter !== "" && !b.name.includes(filter)) continue;
    if (done.has(b.name) || !runsOn(b, cfg.engine)) continue;
    process.stderr.write(
      `${cfg.engine}/${cfg.lang}/${cfg.variant}: ${b.name} (${b.dataset}) ...\n`,
    );
    try {
      const line = await runOne(cfg, b, corpusDir, dataDir, want);
      if (line !== null) writeFileSync(out, JSON.stringify(line) + "\n");
    } catch (e) {
      throw new Error(`bench ${b.name}: ${e instanceof Error ? e.message : e}`);
    }
  }
}

async function runOne(
  cfg: Config,
  b: Bench,
  corpusDir: string,
  dataDir: string,
  want: string,
): Promise<ResultLine | null> {
  const startedAt = new Date().toISOString().replace(/\.\d{3}Z$/, "Z");
  let eng: Engine;
  if (b.relaxed && cfg.engine === "jed") {
    if (cfg.openRelaxed === undefined) {
      process.stderr.write(
        `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} has no relaxed durability mode\n`,
      );
      return null;
    }
    eng = await cfg.openRelaxed(dataDir);
  } else if (b.cacheBytes > 0 && cfg.engine === "jed") {
    if (cfg.openCache === undefined) {
      process.stderr.write(
        `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} cannot set a page-cache budget\n`,
      );
      return null;
    }
    eng = await cfg.openCache(dataDir, b.dataset, b.cacheBytes);
  } else {
    eng = await cfg.open(dataDir, b.dataset);
  }
  if (b.kind === "cold_open") {
    // The fingerprint handle is closed before measuring, so every iteration opens a file no handle
    // in this process holds (benchmarks.md §8.3).
    try {
      const stored = await eng.storedFingerprint();
      if (stored !== want) throw staleErr(b.dataset, cfg.engine);
    } finally {
      await eng.close();
    }
    return runColdOpen(cfg, b, dataDir, want, startedAt);
  }
  try {
    if (b.dataset !== "scratch") {
      const stored = await eng.storedFingerprint();
      if (stored !== want) throw staleErr(b.dataset, cfg.engine);
    }
    for (const sql of setupSqlFor(b, cfg.engine)) {
      await eng.exec(sql);
    }
    // Diagnostic runs have their own manifest and stdout, separate from timed JSONL.
    if (b.kind === "cost") {
      if (!eng.costProbe) throw new Error("cost profiling requires Jed");
      const stream = new ParamStream(b);
      for (let i = 0; i < b.warmup; i++) stream.next();
      for (const step of b.steps) await eng.prepare(step.sql);
      const nodes: string[] = [];
      const observations: Observation[] = [];
      for (let i = 0; i < b.iterations; i++) {
        const params = stream.next();
        for (const [slot, step] of b.steps.entries()) {
          const args = step.args.map((j) => params[j - 1]);
          for (const [depth, n, est, cost, name, detail, counts] of eng.costProbe(
            slot,
            step.sql,
            args,
            observations,
          )) {
            nodes.push(
              `[${depth},${n},${est},${cost},${JSON.stringify(name)},${JSON.stringify(detail)},[${counts.join(",")}]]`,
            );
          }
        }
      }
      const samples = observations.map(([rows, cost, paths]) => {
        const entries = paths.map(
          ([path, ...counts]) => `[${JSON.stringify(path)},${counts.join(",")}]`,
        );
        return `[${rows},${cost},[${entries.join(",")}]]`;
      });
      const extra = samples.length ? `,[${samples.join(",")}]` : "";
      process.stdout.write(`[${JSON.stringify(b.name)},[${nodes.join(",")}]${extra}]\n`);
      return null;
    }
    // A scratch write table is built by setup_sql, so its expected post-run count starts from the
    // count observed now rather than a dataset spec row count (benchmarks.md §8).
    const scratchRows =
      (b.kind === "write_rollback" || b.kind === "write_durable") && b.dataset === "scratch"
        ? await eng.queryInt(`SELECT count(*) FROM ${writeTable(b.sql)}`)
        : 0n;

    if (b.kind === "concurrent_write") {
      // One engine thread: sessions never queue on the writer gate, so there is nothing to
      // measure (benchmarks.md §8.1.1).
      process.stderr.write(
        `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} has no concurrent_write support\n`,
      );
      return null;
    }
    if (b.kind === "concurrent_read") {
      if (eng.concurrentRead === undefined) {
        process.stderr.write(
          `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} has no concurrent_read support\n`,
        );
        return null;
      }
      const cstream = new ParamStream(b);
      const warm: Arg[][] = [];
      for (let i = 0; i < b.warmup; i++) warm.push(cstream.next());
      const meas: Arg[][] = [];
      for (let i = 0; i < b.iterations; i++) meas.push(cstream.next());
      const out = await eng.concurrentRead(
        sqlFor(b, cfg.engine),
        partition(warm, b.readers),
        partition(meas, b.readers),
        b.expectRowsPerIter,
      );
      const combined = new Checksum();
      for (const h of out.blockHexes) combined.text(h);
      const cel = out.elapsed.slice().sort((a, z) => (a < z ? -1 : a > z ? 1 : 0));
      return {
        schema: 2,
        bench: b.name,
        dataset: b.dataset,
        engine: cfg.engine,
        lang: cfg.lang,
        variant: cfg.variant,
        iterations: b.iterations,
        warmup: b.warmup,
        readers: b.readers,
        total_ns: Number(out.wallNs),
        ns_per_op: Number(out.wallNs / BigInt(b.iterations)),
        min_ns: Number(cel[0]),
        p50_ns: Number(percentile(cel, 50)),
        p90_ns: Number(percentile(cel, 90)),
        p99_ns: Number(percentile(cel, 99)),
        rows_total: out.rowsTotal,
        checksum: combined.hex(),
        fingerprint: want,
        started_at: startedAt,
      };
    }

    if (b.hostFunctions && eng.hostFunctions !== true) {
      process.stderr.write(
        `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} has no bench host functions\n`,
      );
      return null;
    }
    if (b.params.some((p) => p.gen === "int_array") && eng.arrayParams !== true) {
      process.stderr.write(
        `  skip: ${cfg.engine}/${cfg.lang}/${cfg.variant} binds no array parameters\n`,
      );
      return null;
    }

    if (b.kind === "transaction") {
      if (cfg.variant === "wrap" || cfg.variant === "rust-wrap")
        throw new Error("transaction requires a native driver");
      if (b.dataset !== "scratch" || !b.steps.length || !b.verifySql) {
        throw new Error("transaction requires scratch, steps and verify_sql");
      }
      for (const step of b.steps) await eng.prepare(step.sql);
    } else {
      await eng.prepare(sqlFor(b, cfg.engine));
    }

    const stream = new ParamStream(b);
    const sum = new Checksum(b);
    const elapsed: bigint[] = [];
    let rowsTotal = 0;
    let totalNs = 0n;
    const budget = BigInt(b.timeMs) * 1_000_000n;
    let checked: string | undefined;

    for (let i = 0; i < b.warmup + b.iterations; i++) {
      const measured = i >= b.warmup;
      switch (b.kind) {
        case "transaction": {
          const params = stream.next();
          const start = process.hrtime.bigint();
          await eng.exec("BEGIN");
          let n = 0;
          for (const [slot, step] of b.steps.entries()) {
            const args = step.args.map((j) => params[j - 1]);
            if (step.query) n += await eng.queryPrepared(args, measured ? sum : null, slot);
            else await eng.execPrepared(args, slot);
          }
          if (b.observerSql) {
            if (!eng.observeInt) throw new Error("no independent observer");
            const seen = await eng.observeInt(b.observerSql);
            if (seen !== BigInt(i)) throw new Error(`observer got ${seen}, expected ${i}`);
          }
          await eng.exec("COMMIT");
          if (measured) {
            elapsed.push(process.hrtime.bigint() - start);
            rowsTotal += n;
          }
          if (n !== b.expectRowsPerIter) throw new Error(`transaction returned ${n} rows`);
          break;
        }
        case "query": {
          const args = stream.next();
          const start = process.hrtime.bigint();
          const n = await eng.queryPrepared(args, measured ? sum : null);
          const d = process.hrtime.bigint() - start;
          if (measured) {
            elapsed.push(d);
            rowsTotal += n;
            if (b.expectRowsPerIter > 0 && n !== b.expectRowsPerIter) {
              throw new Error(`expected ${b.expectRowsPerIter} rows per iteration, got ${n}`);
            }
          }
          break;
        }
        case "write_rollback": {
          const start = process.hrtime.bigint();
          await eng.exec("BEGIN");
          for (let j = 0; j < b.batch; j++) {
            await eng.execPrepared(stream.next());
          }
          await eng.exec("ROLLBACK");
          if (measured) elapsed.push(process.hrtime.bigint() - start);
          break;
        }
        case "write_durable": {
          // batch > 1 commits that many statements as one durable transaction (the batch-size
          // sweep, benchmarks.md §8); otherwise each statement is its own autocommit.
          if (b.batch > 1) {
            const start = process.hrtime.bigint();
            await eng.exec("BEGIN");
            for (let j = 0; j < b.batch; j++) {
              await eng.execPrepared(stream.next());
            }
            await eng.exec("COMMIT");
            if (measured) elapsed.push(process.hrtime.bigint() - start);
            break;
          }
          const args = stream.next();
          const start = process.hrtime.bigint();
          await eng.execPrepared(args);
          if (measured) elapsed.push(process.hrtime.bigint() - start);
          break;
        }
        default:
          throw new Error(`unknown bench kind ${b.kind}`);
      }
      if (measured) {
        totalNs += elapsed[elapsed.length - 1]!;
        if (budget > 0n) {
          if (b.kind === "query" && elapsed.length === b.checkIterations) checked = sum.hex();
          if (elapsed.length >= b.checkIterations && totalNs >= budget) break;
        }
      }
    }

    // Write kinds: the checksum is the post-run sanity count(*) (benchmarks.md §6).
    if (b.kind === "transaction") {
      if ((await eng.queryInt(b.verifySql)) !== 1n)
        throw new Error("transaction verification failed");
    } else if (b.kind !== "query") {
      const table = writeTable(b.sql);
      const n = await eng.queryInt(`SELECT count(*) FROM ${table}`);
      const expect =
        b.kind !== "write_rollback"
          ? scratchRows +
            (isInsert(b.sql) ? BigInt((b.warmup + b.iterations) * Math.max(b.batch, 1)) : 0n)
          : b.dataset === "scratch"
            ? scratchRows
            : datasetTableRows(corpusDir, b.dataset, table);
      if (n !== expect) {
        throw new Error(`post-run count(*) of ${table}: got ${n}, want ${expect}`);
      }
      sum.int(n);
      sum.endRow();
    }

    elapsed.sort((a, z) => (a < z ? -1 : a > z ? 1 : 0));
    return {
      schema: 2,
      bench: b.name,
      dataset: b.dataset,
      engine: cfg.engine,
      lang: cfg.lang,
      variant: cfg.variant,
      iterations: elapsed.length,
      warmup: b.warmup,
      readers: 0,
      total_ns: Number(totalNs),
      ns_per_op: Number(totalNs / BigInt(elapsed.length)),
      min_ns: Number(elapsed[0]),
      p50_ns: Number(percentile(elapsed, 50)),
      p90_ns: Number(percentile(elapsed, 90)),
      p99_ns: Number(percentile(elapsed, 99)),
      rows_total: rowsTotal,
      checksum: checked ?? sum.hex(),
      fingerprint: want,
      started_at: startedAt,
    };
  } finally {
    await eng.close();
  }
}

// runColdOpen runs a cold_open bench (benchmarks.md §8.3): every iteration opens a fresh handle onto
// the dataset through the driver's own open, prepares the bench SQL, and runs it once — the time to
// a first answer. The handle is closed after the timed span, so close cost is not measured and no
// two handles are ever open at once.
async function runColdOpen(
  cfg: Config,
  b: Bench,
  dataDir: string,
  want: string,
  startedAt: string,
): Promise<ResultLine> {
  const stream = new ParamStream(b);
  const sum = new Checksum(b);
  const elapsed: bigint[] = [];
  let rowsTotal = 0;
  const sql = sqlFor(b, cfg.engine);

  for (let i = 0; i < b.warmup + b.iterations; i++) {
    const measured = i >= b.warmup;
    const args = stream.next();
    const start = process.hrtime.bigint();
    const eng = await cfg.open(dataDir, b.dataset);
    let n: number;
    let d: bigint;
    try {
      await eng.prepare(sql);
      n = await eng.queryPrepared(args, measured ? sum : null);
      d = process.hrtime.bigint() - start;
    } finally {
      await eng.close();
    }
    if (measured) {
      elapsed.push(d);
      rowsTotal += n;
      if (b.expectRowsPerIter > 0 && n !== b.expectRowsPerIter) {
        throw new Error(`expected ${b.expectRowsPerIter} rows per iteration, got ${n}`);
      }
    }
  }

  elapsed.sort((a, z) => (a < z ? -1 : a > z ? 1 : 0));
  let totalNs = 0n;
  for (const d of elapsed) totalNs += d;
  return {
    schema: 2,
    bench: b.name,
    dataset: b.dataset,
    engine: cfg.engine,
    lang: cfg.lang,
    variant: cfg.variant,
    iterations: b.iterations,
    warmup: b.warmup,
    readers: 0,
    total_ns: Number(totalNs),
    ns_per_op: Number(totalNs / BigInt(b.iterations)),
    min_ns: Number(elapsed[0]),
    p50_ns: Number(percentile(elapsed, 50)),
    p90_ns: Number(percentile(elapsed, 90)),
    p99_ns: Number(percentile(elapsed, 99)),
    rows_total: rowsTotal,
    checksum: sum.hex(),
    fingerprint: want,
    started_at: startedAt,
  };
}

// Lower sample percentile from an already-sorted, non-empty distribution. This
// preserves the historical lower-median definition for p50.
export function percentile(sorted: bigint[], pct: number): bigint {
  return sorted[Math.floor(((sorted.length - 1) * pct) / 100)];
}

// isInsert reports whether a write bench's statement adds one row per iteration (an INSERT) rather
// than changing rows in place (an UPDATE).
export function isInsert(sql: string): boolean {
  return /^\s*INSERT\b/i.test(sql);
}

// The target table of a write statement — the word after INTO (INSERT), UPDATE, FROM (DELETE), or
// TABLE (ALTER TABLE) — for the post-run count.
export function writeTable(sql: string): string {
  const fields = sql.split(/\s+/);
  for (let i = 0; i < fields.length - 1; i++) {
    const kw = fields[i].toUpperCase();
    if (kw === "INTO" || kw === "UPDATE" || kw === "FROM" || kw === "TABLE") {
      return fields[i + 1].split("(")[0];
    }
  }
  throw new Error(
    `write bench SQL has no INSERT / UPDATE / DELETE / ALTER TABLE target table: ${sql}`,
  );
}

// Uniform binary entrypoint: bench-<engine> <corpus_dir> <data_dir> <out_path> [filter].
export async function mainWith(cfg: Config): Promise<void> {
  const args = process.argv.slice(2);
  if (args.length < 3 || args.length > 4) {
    process.stderr.write(
      `usage: bench-${cfg.engine} <corpus_dir> <data_dir> <out_path> [name_filter]\n`,
    );
    process.exit(2);
  }
  try {
    const done = process.env.JED_BENCH_DONE ?? "";
    const out = openSync(args[2], done ? "a" : "w");
    try {
      await run(cfg, args[0], args[1], args[3] ?? "", new Set(done.split(",")), out);
    } finally {
      closeSync(out);
    }
  } catch (e) {
    process.stderr.write(`error: ${e instanceof Error ? e.message : e}\n`);
    process.exit(1);
  }
}
