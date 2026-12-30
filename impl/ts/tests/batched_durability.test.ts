// Batched durability under synchronous = off (spec/design/validated-cow.md §4): host-API and byte-level
// assertions the corpus cannot express — barrier counts, meta-slot placement, the batch cap, close's
// flush, the floor-only reuse rule, and the page-service mirror of the batch state. Crash recovery
// under relaxed mode is the simulator's (spec/design/simulation-testing.md, the relaxed profile).
// TypeScript always runs the cap flush inline, so the background-flush byte-identity test of the Go
// and Rust cores becomes a run-to-run byte-identity check here.

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";

import { type BlockStore, ClosedBlockStore } from "../src/blockstore.ts";
import { manifestInlineCapacity } from "../src/commit_manifest.ts";
import { Environment } from "../src/environment.ts";
import { EngineError, engineError } from "../src/errors.ts";
import type { Engine } from "../src/executor.ts";
import { createDatabase, createMemoryDatabase, openDatabase } from "../src/file.ts";
import { BatchDeadline } from "../src/idle_flush.ts";
import { setDurability } from "../src/persist.ts";
import { type ManualClock, manualClock } from "../src/seam.ts";
import type { SharedPaging } from "../src/paging.ts";
import { ServiceState } from "../src/pageservice/shared_state.ts";
import { attachFile, attachMemory, Database } from "../src/shared.ts";
import { specPath } from "./tomlmini.ts";
import { errCode } from "./util.ts";

const dir = mkdtempSync(join(tmpdir(), "jed-relaxed-"));
after(() => rmSync(dir, { recursive: true, force: true }));

// Op is one recorded store operation.
type Op =
  | { kind: "write"; offset: number; bytes: Uint8Array }
  | { kind: "size"; n: number }
  | {
      kind: "sync";
    };

// RecordingStore wraps a store, counting barriers and recording writes and size changes. failSync
// makes every barrier fail, as a dying device would.
class RecordingStore implements BlockStore {
  readonly base: BlockStore;
  ops: Op[] = [];
  syncs = 0;
  failSync = false;
  constructor(base: BlockStore) {
    this.base = base;
  }
  readAt(offset: number, len: number): Uint8Array {
    return this.base.readAt(offset, len);
  }
  writeAt(offset: number, bytes: Uint8Array): void {
    this.ops.push({ kind: "write", offset, bytes: bytes.slice() });
    this.base.writeAt(offset, bytes);
  }
  sync(): void {
    if (this.failSync) throw engineError("io_error", "injected sync failure");
    this.syncs++;
    this.ops.push({ kind: "sync" });
    this.base.sync();
  }
  size(): number {
    return this.base.size();
  }
  setSize(bytes: number): void {
    this.ops.push({ kind: "size", n: bytes });
    this.base.setSize(bytes);
  }
  close(): void {
    this.base.close();
  }
}

function storage(db: Database): Engine {
  return (db as unknown as { core: { storage: Engine } }).core.storage;
}

// record wraps db's main store in a RecordingStore.
function record(db: Database): RecordingStore {
  const paging: SharedPaging = storage(db).paging!;
  const rec = new RecordingStore(paging.swapStore(new ClosedBlockStore()));
  paging.swapStore(rec);
  return rec;
}

// relaxedDb is a relaxed database with no time-based flush, so wall time never moves a flush.
function relaxedDb(name: string, pageSize?: number): { db: Database; path: string } {
  return relaxedDbTimed(name, pageSize, 0, new Environment());
}

// relaxedDbTimed is a relaxed database whose batches end intervalMs after they start on env's clock.
function relaxedDbTimed(
  name: string,
  pageSize: number | undefined,
  intervalMs: number,
  environment: Environment,
): { db: Database; path: string } {
  const path = join(dir, name);
  const db = createDatabase(path, {
    pageSize,
    synchronous: "off",
    flushIntervalMs: intervalMs,
    environment,
    locking: "none",
  });
  return { db, path };
}

function metaTxidAt(path: string, slot: number): bigint {
  const img = readFileSync(path);
  const dv = new DataView(img.buffer, img.byteOffset, img.byteLength);
  const ps = dv.getUint32(8, false);
  return dv.getBigUint64(slot * ps + 12, false);
}

test("relaxed commits defer the barrier to close", () => {
  const { db, path } = relaxedDb("defer.jed");
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
  const rec = record(db);
  for (let i = 1; i <= 10; i++) db.execute(`INSERT INTO t VALUES (${i}, 'x')`);
  assert.equal(rec.syncs, 0, "relaxed commits issued barriers below the batch cap");
  // Every pending commit writes the slot that does not hold the floor (create's txid 1 in slot 1).
  assert.equal(metaTxidAt(path, 0), db.version);
  assert.equal(metaTxidAt(path, 1), 1n);
  db.close();
  assert.equal(rec.syncs, 1, "close issues the one flush");
  const reopened = openDatabase(path, { locking: "none" });
  try {
    assert.equal(reopened.get("SELECT count(*) AS n FROM t")?.n, 10n);
  } finally {
    reopened.close();
  }
});

test("the batch cap flushes inline, and relaxed runs are byte-identical", () => {
  const images: Uint8Array[] = [];
  const barriers: number[] = [];
  for (const run of [0, 1]) {
    const { db, path } = relaxedDb(`cap${run}.jed`, 256);
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
    db.execute("CREATE INDEX t_v ON t (v)");
    const rec = record(db);
    for (let i = 1; i <= 120; i++) {
      db.execute(`INSERT INTO t VALUES (${i}, repeat('v', ${i % 40}))`);
      if (i % 7 === 0) db.execute(`DELETE FROM t WHERE id = ${i - 3}`);
    }
    barriers.push(rec.syncs);
    db.close();
    images.push(readFileSync(path));
  }
  assert.ok(barriers[0]! > 0, "the batch cap never flushed");
  assert.equal(barriers[0], barriers[1]);
  assert.deepEqual(images[0], images[1]);
});

// A commit inside a batch may reuse only pages free at the floor, never one freed during the batch, and
// no free list may hold a pending page (validated-cow.md §4 rules 3 and 4). The file must also stop
// growing: each batch's orphans become reusable once a flush moves the floor past them.
test("a relaxed batch reuses only the floor's free pages", () => {
  const { db } = relaxedDb("reuse.jed", 256);
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
    for (let i = 1; i <= 40; i++) db.execute(`INSERT INTO t VALUES (${i}, repeat('v', 30))`);
    const st = storage(db);
    const state = () => ({
      pending: new Set(st.paging!.pendingEntries().map((e) => e.index)),
      free: st.freePages.slice(),
      floorFree: st.floorFree,
      pageCount: st.pageCount,
    });
    let midway = 0;
    for (let i = 0; i < 400; i++) {
      const before = state();
      const letter = String.fromCharCode(97 + (i % 26));
      db.execute(`UPDATE t SET v = repeat('${letter}', 30) WHERE id = ${1 + (i % 40)}`);
      const after = state();
      for (const f of after.free) {
        assert.ok(!after.pending.has(f), `update ${i}: the free list holds pending page ${f}`);
      }
      // The batch's first commit plans as under synchronous = on; or a cap flush followed.
      if (before.pending.size > 0 && after.pending.size > 0) {
        for (const pg of after.pending) {
          if (before.pending.has(pg) || pg >= before.pageCount) continue;
          assert.ok(
            before.floorFree?.has(pg) === true,
            `update ${i} reused page ${pg}, which was not free at the floor`,
          );
        }
      }
      if (i === 200) midway = st.pageCount;
    }
    assert.ok(
      st.pageCount <= midway + manifestInlineCapacity(256) * 2,
      `the file kept growing under relaxed churn: ${midway} pages at update 200, ${st.pageCount} at 400`,
    );
  } finally {
    db.close();
  }
});

// A two-commit batch crashes so that only the second commit's writes (its body pages and meta) land:
// the first commit's pages, which the second commit's tree still references, are missing. The second
// meta's cumulative manifest lists them, so recovery must reject it and fall back to the floor — never
// accept a root whose dependencies did not land (validated-cow.md §4 rule 2).
test("the newest meta vouches for the whole batch", () => {
  const { db, path } = relaxedDb("vouch.jed", 256);
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
  db.execute("INSERT INTO t SELECT g, repeat('a', 20) FROM generate_series(1, 60) g");
  db.close(); // the floor: every row 'a'
  const prior = readFileSync(path);
  const reopened = openDatabase(path, { synchronous: "off", flushIntervalMs: 0, locking: "none" });
  try {
    // The first commit after an open stabilizes the adopted generation with a barrier
    // (validated-cow.md §3); it then starts the batch.
    reopened.execute("UPDATE t SET v = repeat('w', 20) WHERE id = 30");
    const rec = record(reopened);
    reopened.execute("UPDATE t SET v = repeat('b', 20) WHERE id = 1"); // leaf A
    const first = rec.ops.length;
    reopened.execute("UPDATE t SET v = repeat('c', 20) WHERE id = 60"); // leaf B
    assert.ok(
      rec.ops.every((op) => op.kind !== "sync"),
      "the two-commit batch reached a barrier; the test needs it pending",
    );
    // Power loss: the floor, plus every op of the second commit, and none of the first commit's.
    let img = new Uint8Array(prior);
    const grow = (n: number): void => {
      if (n <= img.length) return;
      const bigger = new Uint8Array(n);
      bigger.set(img);
      img = bigger;
    };
    for (const op of rec.ops.slice(first)) {
      if (op.kind === "write") {
        grow(op.offset + op.bytes.length);
        img.set(op.bytes, op.offset);
      } else if (op.kind === "size") grow(op.n);
    }
    const recovered = Database.fromImage(img);
    const rows = recovered.all("SELECT v FROM t WHERE id IN (1, 60) ORDER BY id");
    assert.deepEqual(
      rows.map((r) => r.v),
      ["a".repeat(20), "a".repeat(20)],
    );
  } finally {
    reopened.close();
  }
});

test("close reports a failed flush", () => {
  const { db } = relaxedDb("flushfail.jed");
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  db.execute("INSERT INTO t VALUES (1)");
  record(db).failSync = true;
  assert.equal(
    errCode(() => db.close()),
    "58030",
  );
});

test("synchronous = on keeps txid-parity slots", () => {
  const path = join(dir, "on.jed");
  const db = createDatabase(path, { skipFsync: true, locking: "none" });
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    for (let i = 1; i <= 5; i++) {
      db.execute(`INSERT INTO t VALUES (${i})`);
      const v = db.version;
      assert.equal(metaTxidAt(path, Number(v & 1n)), v);
    }
  } finally {
    db.close();
  }
});

// A page-service owner mirrors its batch state into the service's shared state: the service's flush
// before a client begin_write empties the pending set and moves the floor, which the engine thread
// adopts at its next commit (page-service.md §6). The mirror is driven directly here, as the worker
// would.
test("the engine adopts a service flush through the shared batch state", () => {
  const { db, path } = relaxedDb("mirror.jed");
  try {
    const paging = storage(db).paging!;
    const state = new ServiceState();
    paging.setBatchMirror(state);
    assert.equal(state.floorSlot(), 1);
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    db.execute("INSERT INTO t VALUES (1)");
    assert.ok(state.batchPending());
    assert.equal(metaTxidAt(path, 0), 3n); // both pending commits wrote slot 0
    // The service flushes (its own barrier on the file) and records the newest meta as the floor.
    paging.sync();
    state.batchFlushed();
    assert.equal(state.floorSlot(), 0);
    db.execute("INSERT INTO t VALUES (2)");
    // The next commit starts a new batch in the other slot, its manifest listing only its own pages.
    assert.equal(metaTxidAt(path, 1), 4n);
    assert.equal(metaTxidAt(path, 0), 3n);
    assert.ok(state.batchPending());
    assert.ok(paging.pendingEntries().length <= manifestInlineCapacity(4096));
  } finally {
    db.close();
  }
});

// Trailing truncation under synchronous = off (validated-cow.md §4, format.md *Trailing truncation*):
// only a commit that begins with nothing pending lowers the high-water, and the file is shortened only
// at the barrier that makes the lowering generation durable — the batch's cap flush or close — never
// while the batch is pending. A table dropped at the top of the file leaves a long free run there once
// a flush lets reclamation list its pages; until then the relaxed churn grows the file past it.
// Mirrors the Go TestTrailingTruncationWaitsForTheFlushUnderSynchronousOff.
test("relaxed trailing truncation waits for the flush", () => {
  const PAGE = 4096;
  const growthStep = (pages: number) =>
    Math.min((1024 * 1024) / PAGE, Math.max((16 * 1024) / PAGE, pages));
  const path = join(dir, "truncate.jed");
  const seed = createDatabase(path, { pageSize: PAGE, skipFsync: true, locking: "none" });
  seed.execute("CREATE TABLE t (id i64 PRIMARY KEY, pad text, n i64)");
  seed.execute(
    "INSERT INTO t SELECT g, lpad(g::text, 300, 'x'), g % 7 FROM generate_series(1, 100) g",
  );
  seed.execute("CREATE TABLE big (id i64 PRIMARY KEY, pad text)");
  seed.execute(
    "INSERT INTO big SELECT g, lpad(g::text, 300, 'z') FROM generate_series(1, 20000) g",
  );
  seed.close();
  const db = openDatabase(path, {
    synchronous: "off",
    flushIntervalMs: 0,
    skipFsync: true,
    locking: "none",
  });
  const length = () => statSync(path).size;
  const state = () => {
    const st = storage(db);
    return { pc: st.pageCount, pending: st.paging!.hasPending() };
  };
  let peak = state().pc;
  db.execute("DROP TABLE big");
  let deferred = false;
  for (let k = 0; k < 1500; k++) {
    const before = length();
    const { pc: high, pending: pendingBefore } = state();
    db.execute(
      `UPDATE t SET pad = 'r${k}' || repeat('y', 200), n = n + 7 WHERE id = ${1 + (k % 100)}`,
    );
    const now = length();
    const { pc, pending } = state();
    peak = Math.max(peak, pc);
    assert.ok(
      !(pendingBefore && pc < high),
      `commit ${k} lowered the high-water from ${high} to ${pc} inside a pending batch`,
    );
    assert.ok(
      !(pending && now < before),
      `commit ${k} shortened the file from ${before} to ${now} bytes while its batch is pending`,
    );
    if (pending && pc < high && now > (pc + growthStep(pc)) * PAGE) deferred = true;
  }
  const pc = state().pc;
  // The dropped table is about two thirds of the peak (the file holds its live pages plus the last
  // commit's writes: incremental-reclaim.md).
  assert.ok(
    pc * 2 <= peak,
    `the dropped table's pages are returned: ${peak} pages at the peak, ${pc} after churn`,
  );
  assert.ok(deferred, "no relaxed commit lowered the high-water with its shrink left to the flush");
  db.close();
  const limit = (pc + growthStep(pc)) * PAGE;
  assert.ok(length() <= limit, `close left the file ${length()} bytes (at most ${limit})`);
  const re = openDatabase(path, { locking: "none" });
  try {
    assert.equal(re.pageCount, pc);
    assert.equal(re.get("SELECT count(*) AS n FROM t")?.n, 100n);
  } finally {
    re.close();
  }
});

// manualEnv is a manual clock and an environment that reads it.
function manualEnv(): { clock: ManualClock; env: Environment } {
  const clock = manualClock(0n);
  return { clock, env: Environment.builder().clockSource(clock).build() };
}

function pending(db: Database): boolean {
  return storage(db).paging!.hasPending();
}

// eventually waits up to five seconds for cond, on the event loop.
async function eventually(cond: () => boolean): Promise<boolean> {
  const start = Date.now();
  while (Date.now() - start < 5000) {
    if (cond()) return true;
    await sleep(5);
  }
  return cond();
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

// A commit that reads the clock at or past its batch's deadline flushes the batch before it plans
// (validated-cow.md §4.1 rule 3), and starts the next batch itself.
test("a relaxed deadline flushes before the next commit", () => {
  const { clock, env } = manualEnv();
  const { db, path } = relaxedDbTimed("deadline.jed", undefined, 1000, env);
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const rec = record(db);
    db.execute("INSERT INTO t VALUES (1)");
    clock.advance(999_999n);
    db.execute("INSERT INTO t VALUES (2)");
    assert.equal(rec.syncs, 0, "a commit before the deadline flushed");
    clock.advance(1n);
    const before = db.version;
    db.execute("INSERT INTO t VALUES (3)");
    assert.equal(rec.syncs, 1, "the commit at the deadline did not flush first");
    // The flush made `before` the floor, so the new commit wrote the other slot and is pending.
    assert.equal(metaTxidAt(path, Number(before & 1n)), before);
    assert.equal(metaTxidAt(path, Number((before & 1n) ^ 1n)), db.version);
    assert.ok(pending(db), "the commit after the flush is not pending");
    // Its batch started at the reading of the flushing commit: the next deadline is a whole interval on.
    clock.advance(999_999n);
    db.execute("INSERT INTO t VALUES (4)");
    assert.equal(rec.syncs, 1, "the new batch ended early");
  } finally {
    db.close();
  }
});

// The idle flusher flushes a batch no commit follows once the clock passes its deadline, and never
// before (validated-cow.md §4.1 rule 5).
test("the idle flusher waits for the clock", async () => {
  const { clock, env } = manualEnv();
  const { db } = relaxedDbTimed("idle.jed", undefined, 20, env);
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const rec = record(db);
    db.execute("INSERT INTO t VALUES (1)");
    await sleep(150);
    assert.equal(rec.syncs, 0, "the flusher flushed before the clock passed the deadline");
    assert.ok(pending(db));
    clock.advance(20_000n);
    assert.ok(await eventually(() => !pending(db)), "the idle flusher never flushed the batch");
    assert.equal(rec.syncs, 1);
  } finally {
    db.close();
  }
});

// The same commits and clock readings write the same file whether the idle flusher ran each flush or
// the next commit did (validated-cow.md §4.1).
test("the idle flusher writes the same bytes", async () => {
  const images: Uint8Array[] = [];
  for (const background of [true, false]) {
    const { clock, env } = manualEnv();
    const { db, path } = relaxedDbTimed(`idle${background}.jed`, 256, 10, env);
    if (!background) {
      setDurability(storage(db), { relaxed: true, flushIntervalMs: 10, idleFlush: false });
    }
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
    for (let i = 1; i <= 40; i++) {
      db.execute(`INSERT INTO t VALUES (${i}, repeat('v', ${i % 30}))`);
      if (i % 6 === 0) db.execute(`DELETE FROM t WHERE id = ${i - 2}`);
      if (i % 5 === 0) {
        clock.advance(10_000n);
        if (background) {
          assert.ok(
            await eventually(() => !pending(db)),
            `the idle flusher never flushed after commit ${i}`,
          );
        }
      }
    }
    db.close();
    images.push(readFileSync(path));
  }
  assert.deepEqual(images[0], images[1], "the idle flusher changed the file's bytes");
});

// A batch's deadline is per database: an attachment follows its handle's interval and clock but keeps
// its own batch.
test("a relaxed deadline is per database", () => {
  const { clock, env } = manualEnv();
  const { db } = relaxedDbTimed("deadline-main.jed", undefined, 1000, env);
  try {
    const other = join(dir, "deadline-other.jed");
    createDatabase(other, { environment: env, locking: "none" }).close();
    db.attach("o", { file: true, path: other, locking: "none" });
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    clock.advance(500_000n);
    db.execute("CREATE TABLE o.u (id i32 PRIMARY KEY)");
    clock.advance(500_000n);
    // Main's deadline has passed; the attachment's has not.
    db.execute("INSERT INTO o.u VALUES (1)");
    const attachedPending = () =>
      (
        db as unknown as { core: { attachments: Map<string, { storage: Engine }> } }
      ).core.attachments
        .get("o")!
        .storage.paging!.hasPending();
    assert.ok(attachedPending(), "the attachment's batch ended at main's deadline");
    assert.ok(pending(db), "main flushed without a commit of its own");
    db.execute("INSERT INTO t VALUES (1)");
    assert.ok(attachedPending());
  } finally {
    db.close();
  }
});

// The idle flusher never flushes while one of the domain's commits runs, even when the commit awaits
// across the deadline (validated-cow.md §4.1 rule 4, ts-runtime.md §11): it waits for the commit to end.
test("the idle flusher waits for an awaiting commit", async () => {
  const clock = manualClock(0n);
  const deadline = new BatchDeadline(5);
  let batch = true;
  let flushes = 0;
  const target = {
    pending: () => batch,
    flush: () => {
      flushes++;
      batch = false;
      return true;
    },
  };
  deadline.enter();
  deadline.afterCommit(true, true, clock.nowMicros(), target, clock);
  clock.advance(5_000n);
  await sleep(50);
  assert.equal(flushes, 0, "the idle flusher flushed inside a commit");
  deadline.leave();
  assert.ok(
    await eventually(() => flushes === 1),
    "the idle flusher never flushed after the commit",
  );
  deadline.stop();
});

// The maxStorageBytes precheck of a commit that also writes an in-memory attachment plans a pending
// batch's reuse restriction, while the commit itself may first flush the batch at its deadline
// (validated-cow.md §4.1) and plan without it. The answer cannot differ: the file form limits live
// pages (memory.md §8.7), which do not depend on which page ids a commit takes. Run the same
// transactions with no batching, with batches, and with a deadline flush before every commit: every
// 54P06 lands on the same transaction. Mirrors the Rust test.
test("the storage precheck ignores the deadline", () => {
  const runs: string[][] = [];
  for (const [k, mode] of ["on", "batched", "deadline"].entries()) {
    const { clock, env } = manualEnv();
    const db =
      mode === "on"
        ? createDatabase(join(dir, `precheck${k}.jed`), {
            pageSize: 512,
            environment: env,
            locking: "none",
          })
        : relaxedDbTimed(`precheck${k}.jed`, 512, mode === "deadline" ? 1 : 0, env).db;
    try {
      db.attach("m", attachMemory(), false);
      db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)");
      db.execute("CREATE TABLE m.log (id i64 PRIMARY KEY)");
      db.setMaxStorageBytes("main", 40n * 512n);
      const outcomes: string[] = [];
      for (let i = 0; i < 120; i++) {
        let sql: string;
        if (i % 4 < 2) {
          sql = `INSERT INTO t SELECT g, md5(g::text) || md5((g + 1)::text) FROM generate_series(${i * 10}, ${i * 10 + 9}) g`;
        } else if (i % 4 === 2) {
          sql = `DELETE FROM t WHERE id % 50 = ${i % 50}`;
        } else {
          sql = `UPDATE t SET v = left(md5(v), ${1 + (i % 20)}) || v WHERE id % 5 = 0`;
        }
        const s = db.session();
        let code = "";
        try {
          s.begin(true);
          s.execute(sql);
          s.execute(`INSERT INTO m.log VALUES (${i})`);
          s.commit();
        } catch (e) {
          if (!(e instanceof EngineError)) throw e;
          code = e.code();
        } finally {
          s.close();
        }
        outcomes.push(code);
        clock.advance(1_000n);
      }
      assert.ok(outcomes.includes("54P06"), `${mode}: the limit never tripped`);
      assert.ok(outcomes.includes(""), `${mode}: every commit failed`);
      runs.push(outcomes);
    } finally {
      db.close();
    }
  }
  assert.deepEqual(runs[1], runs[0], "batching moved a 54P06");
  assert.deepEqual(runs[2], runs[0], "the deadline flush moved a 54P06");
});

// ---- The durable floor and waiting for it (validated-cow.md §4.2) ----

test("durableVersion trails relaxed commits until a flush", () => {
  const { db } = relaxedDb("floor.jed");
  try {
    // create made its image durable before it returned.
    assert.equal(db.durableVersion("main"), db.dataVersion("main"));
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    db.execute("INSERT INTO t VALUES (1)");
    const committed = db.dataVersion("main");
    assert.equal(db.durableVersion("main"), committed - 2n);

    const rec = record(db);
    db.flush("main");
    assert.equal(db.durableVersion("main"), committed);
    assert.equal(rec.syncs, 1);
    // Nothing pending: no barrier.
    db.flush("main");
    assert.equal(db.waitDurable("main", committed), true);
    assert.equal(rec.syncs, 1);

    assert.equal(
      errCode(() => db.waitDurable("main", committed + 1n)),
      "22023",
    );
    assert.equal(
      errCode(() => db.durableVersion("temp")),
      "42704",
    );
    assert.equal(
      errCode(() => db.durableVersion("nope")),
      "42704",
    );
    assert.equal(
      errCode(() => db.flush("nope")),
      "42704",
    );
  } finally {
    db.close();
  }
});

test("waitDurable runs the flush", () => {
  const { db } = relaxedDb("wait.jed");
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const rec = record(db);
    db.execute("INSERT INTO t VALUES (1)");
    const first = db.dataVersion("main");
    db.execute("INSERT INTO t VALUES (2)");
    assert.equal(rec.syncs, 0);
    // One barrier covers both commits, so the later one needs none.
    assert.equal(db.waitDurable("main", first), true);
    assert.equal(rec.syncs, 1);
    assert.equal(db.waitDurable("main", first + 1n), true);
    assert.equal(rec.syncs, 1);
    assert.equal(db.durableVersion("main"), first + 1n);
  } finally {
    db.close();
  }
});

test("a local commit returns durable", () => {
  const { db } = relaxedDb("local.jed");
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const rec = record(db);
    const s = db.session({ commitDurability: "local" });
    try {
      assert.equal(s.commitDurability, "local");
      // Autocommit, an explicit block, and a closure all wait, each for exactly one barrier: the
      // engine has one thread, so no other commit shares it.
      s.execute("INSERT INTO t VALUES (1)");
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
      assert.equal(rec.syncs, 1);
      s.execute("BEGIN");
      s.execute("INSERT INTO t VALUES (2)");
      assert.equal(rec.syncs, 1);
      s.execute("COMMIT");
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
      assert.equal(rec.syncs, 2);
      s.update((tx) => {
        tx.execute("INSERT INTO t VALUES (3)");
      });
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
      assert.equal(rec.syncs, 3);
      // A commit that changes nothing has nothing to wait for; a rollback neither.
      s.execute("BEGIN");
      s.execute("ROLLBACK");
      s.execute("DELETE FROM t WHERE id = 99");
      assert.equal(rec.syncs, 3);
      // The setting is per session: another session's commit stays pending.
      db.execute("INSERT INTO t VALUES (4)");
      assert.equal(rec.syncs, 3);
      assert.ok(db.durableVersion("main") < db.dataVersion("main"));
      s.commitDurability = "visible";
      s.execute("INSERT INTO t VALUES (5)");
      assert.equal(rec.syncs, 3);
      assert.equal(
        errCode(() => {
          s.commitDurability = "eventually" as "local";
        }),
        "22023",
      );
      assert.equal(
        errCode(() => db.session({ commitDurability: "eventually" as "local" })),
        "22023",
      );
    } finally {
      s.close();
    }
  } finally {
    db.close();
  }
});

test("a local session's host operations that commit wait too", () => {
  const environment = Environment.builder()
    .loadUnicodeData(readFileSync(specPath("collation/fixtures/unicode.jucd")))
    .build();
  const { db } = relaxedDbTimed("local-host.jed", undefined, 0, environment);
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const rec = record(db);
    const s = db.session({ commitDurability: "local" });
    try {
      const before = db.dataVersion("main");
      s.setDefaultCollation("unicode");
      assert.equal(db.dataVersion("main"), before + 1n);
      assert.equal(db.durableVersion("main"), before + 1n);
      assert.equal(rec.syncs, 1);
      // Nothing is skewed, so the upgrade commits nothing and waits for nothing.
      assert.equal(s.upgradeCollations(), 0);
      assert.equal(rec.syncs, 1);
    } finally {
      s.close();
    }
  } finally {
    db.close();
  }
});

test("a local commit waits for the file attachment it changed", () => {
  const { db } = relaxedDb("local-main.jed");
  const other = relaxedDb("local-att.jed");
  other.db.execute("CREATE TABLE u (id i32 PRIMARY KEY)");
  other.db.close();
  try {
    db.attach("att", attachFile(other.path, { locking: "none" }), false);
    const att = (
      db as unknown as { core: { attachments: Map<string, { storage: Engine }> } }
    ).core.attachments.get("att")!.storage.paging!;
    const rec = new RecordingStore(att.swapStore(new ClosedBlockStore()));
    att.swapStore(rec);
    // The attachment was opened, not created: its floor is unknown until a barrier.
    assert.equal(db.durableVersion("att"), 0n);
    const s = db.session({ commitDurability: "local" });
    try {
      s.execute("INSERT INTO att.u VALUES (1)");
    } finally {
      s.close();
    }
    assert.equal(db.durableVersion("att"), db.dataVersion("att"));
    // The stabilizing barrier of the adopted generation, then the flush.
    assert.equal(rec.syncs, 2);
    db.execute("INSERT INTO att.u VALUES (2)");
    assert.ok(db.durableVersion("att") < db.dataVersion("att"));
    db.flush("att");
    assert.equal(db.durableVersion("att"), db.dataVersion("att"));
    assert.equal(rec.syncs, 3);
  } finally {
    db.close();
  }
});

test("local changes nothing in memory or under synchronous = on", () => {
  const mem = createMemoryDatabase();
  try {
    const s = mem.session({ commitDurability: "local" });
    try {
      s.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
      s.execute("INSERT INTO t VALUES (1)");
    } finally {
      s.close();
    }
    assert.equal(mem.durableVersion("main"), mem.dataVersion("main"));
    assert.equal(mem.waitDurable("main", mem.dataVersion("main")), true);
    mem.flush("main");
    // An in-memory attachment reports its committed txid too.
    mem.attach("m", attachMemory(), false);
    mem.execute("CREATE TABLE m.t (id i32 PRIMARY KEY)");
    assert.equal(mem.durableVersion("m"), mem.dataVersion("m"));
    mem.flush("m");
  } finally {
    mem.close();
  }

  const db = createDatabase(join(dir, "sync-on.jed"), { locking: "none" });
  try {
    const s = db.session({ commitDurability: "local" });
    try {
      s.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
      const rec = record(db);
      s.execute("INSERT INTO t VALUES (1)");
      const barriers = rec.syncs;
      assert.equal(barriers, 1);
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
      db.flush("main");
      assert.equal(rec.syncs, barriers);
    } finally {
      s.close();
    }
  } finally {
    db.close();
  }
});

test("the floor is unknown after open until a barrier", () => {
  const { db: created, path } = relaxedDb("reopen-floor.jed");
  created.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  created.close();
  const db = openDatabase(path, { synchronous: "off", flushIntervalMs: 0, locking: "none" });
  try {
    const committed = db.dataVersion("main");
    // The opener cannot tell a clean close from a crashed process whose writes sit in the OS cache.
    assert.equal(db.durableVersion("main"), 0n);
    db.flush("main");
    assert.equal(db.durableVersion("main"), committed);
  } finally {
    db.close();
  }
});

// A read-only handle runs no barrier: its floor stays unknown, its flush does nothing, and a wait for
// a commit it cannot prove durable fails at once. Mirrors the Rust test.
test("a read-only handle cannot move the floor", () => {
  const { db: created, path } = relaxedDb("ro-floor.jed");
  created.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  created.close();
  const db = openDatabase(path, { readOnly: true, locking: "none" });
  try {
    const committed = db.dataVersion("main");
    assert.equal(db.durableVersion("main"), 0n);
    db.flush("main");
    assert.equal(db.durableVersion("main"), 0n);
    assert.equal(db.waitDurable("main", 0n), true);
    assert.throws(
      () => db.waitDurable("main", committed),
      (e: unknown) =>
        e instanceof EngineError &&
        e.message === `25006: cannot make commit ${committed} of read-only database "main" durable`,
    );
  } finally {
    db.close();
  }
});

// A waiter flush always ends with the adopted generation as the floor (validated-cow.md §4.2): a
// handle that has run no barrier since its open runs one, with nothing pending and nothing to
// stabilize. Mirrors the Rust test.
test("a flush covers an opened image with nothing pending", () => {
  const { db: created, path } = relaxedDb("reopen-bootstrap.jed");
  created.close();
  const open = (): Database =>
    openDatabase(path, { synchronous: "off", flushIntervalMs: 0, locking: "none" });
  let db = open();
  let committed: bigint;
  try {
    committed = db.dataVersion("main");
    assert.equal(db.durableVersion("main"), 0n);
    const rec = record(db);
    db.flush("main");
    assert.equal(db.durableVersion("main"), committed);
    assert.equal(rec.syncs, 1);
    // The floor is there now: a second flush runs no barrier.
    db.flush("main");
    assert.equal(rec.syncs, 1);
  } finally {
    db.close();
  }
  db = open();
  try {
    assert.equal(db.durableVersion("main"), 0n);
    assert.equal(db.waitDurable("main", committed), true);
    assert.equal(db.durableVersion("main"), committed);
  } finally {
    db.close();
  }
});

test("the floor never moves back across compaction", () => {
  const { db } = relaxedDb("compact-floor.jed");
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    db.execute("INSERT INTO t VALUES (1)");
    db.flush("main");
    const floor = db.durableVersion("main");
    db.compact("main");
    assert.ok(db.durableVersion("main") >= floor);
    db.execute("INSERT INTO t VALUES (2)");
    db.flush("main");
    assert.equal(db.durableVersion("main"), db.dataVersion("main"));
  } finally {
    db.close();
  }
});

test("a failed waiter flush reports the commit as published", () => {
  const { db } = relaxedDb("fail-local.jed");
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  db.flush("main");
  const rec = record(db);
  rec.failSync = true;
  const s = db.session({ commitDurability: "local" });
  try {
    assert.throws(
      () => s.execute("INSERT INTO t VALUES (1)"),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "58030" &&
        e.message.startsWith("58030: the commit was published, but it may not be durable: "),
    );
    // The storage is revoked: reads, probes and waits fail until the database is reopened.
    assert.equal(
      errCode(() => db.durableVersion("main")),
      "58030",
    );
    assert.equal(
      errCode(() => db.flush("main")),
      "58030",
    );
    assert.equal(
      errCode(() => s.execute("INSERT INTO t VALUES (2)")),
      "58030",
    );
  } finally {
    s.close();
    assert.throws(() => db.close());
  }
});

test("a failed explicit flush revokes the storage", () => {
  const { db } = relaxedDb("fail-flush.jed");
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  const rec = record(db);
  rec.failSync = true;
  assert.equal(
    errCode(() => db.flush("main")),
    "58030",
  );
  assert.equal(
    errCode(() => db.execute("INSERT INTO t VALUES (1)")),
    "58030",
  );
  assert.throws(() => db.close());
});

// A page-service owner's waiter flush runs under the writer gate, which the engine thread takes
// without waiting (validated-cow.md §4.2): while another holder has it (here the gate is taken
// directly, as a page client's begin_write would), flush is 55P03 and waitDurable reports the floor
// not reached; a local commit, whose session holds the gate itself, flushes all the same.
test("a serving owner's flush never waits for the writer gate", () => {
  const path = join(dir, "owner-gate.jed");
  createDatabase(path, { synchronous: "off", flushIntervalMs: 0, locking: "none" }).close();
  const db = openDatabase(path, { synchronous: "off", flushIntervalMs: 0 });
  try {
    const core = (
      db as unknown as {
        core: { service: { tryGate(): boolean; releaseGate(): void } | null; storage: Engine };
      }
    ).core;
    const service = core.service;
    assert.ok(service !== null, "the handle is not a serving owner");
    // The role opened with the handle has its idle flusher's gate too.
    assert.ok(core.storage.flushGate !== null);
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    const committed = db.dataVersion("main");
    assert.equal(db.durableVersion("main"), 0n);

    assert.ok(service.tryGate());
    try {
      assert.equal(
        errCode(() => db.flush("main")),
        "55P03",
      );
      assert.equal(db.waitDurable("main", committed), false);
      assert.equal(db.durableVersion("main"), 0n);
    } finally {
      service.releaseGate();
    }
    assert.equal(db.waitDurable("main", committed), true);
    assert.equal(db.durableVersion("main"), committed);

    const s = db.session({ commitDurability: "local" });
    try {
      s.execute("INSERT INTO t VALUES (1)");
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
      s.execute("BEGIN");
      s.execute("INSERT INTO t VALUES (2)");
      s.execute("COMMIT");
      assert.equal(db.durableVersion("main"), db.dataVersion("main"));
    } finally {
      s.close();
    }
    db.execute("INSERT INTO t VALUES (3)");
    assert.ok(db.durableVersion("main") < db.dataVersion("main"));
    db.flush("main");
    assert.equal(db.durableVersion("main"), db.dataVersion("main"));
  } finally {
    db.close();
  }
});

// A file attachment under the page service is its own handle, with its own floor and writer gate
// (page-service.md §5.5): the three host calls and a local commit reach it by the attachment's name.
test("a page-service attachment has its own floor", () => {
  const { db: created, path } = relaxedDb("svc-main.jed");
  created.close();
  const other = relaxedDb("svc-att.jed");
  other.db.execute("CREATE TABLE u (id i32 PRIMARY KEY)");
  other.db.close();
  const db = openDatabase(path, { synchronous: "off", flushIntervalMs: 0 });
  try {
    db.attach("att", attachFile(other.path), false);
    const core = (db as unknown as { core: { attachments: Map<string, { svc: unknown }> } }).core;
    assert.ok(core.attachments.get("att")!.svc !== null, "the attachment is not under the service");
    assert.equal(db.durableVersion("att"), 0n);
    const s = db.session({ commitDurability: "local" });
    try {
      s.execute("INSERT INTO att.u VALUES (1)");
      assert.equal(db.durableVersion("att"), db.dataVersion("att"));
      // Main did not change, so the commit ran no barrier there.
      assert.equal(db.durableVersion("main"), 0n);
    } finally {
      s.close();
    }
    db.execute("INSERT INTO att.u VALUES (2)");
    assert.ok(db.durableVersion("att") < db.dataVersion("att"));
    assert.equal(db.waitDurable("att", db.dataVersion("att")), true);
    assert.equal(db.durableVersion("att"), db.dataVersion("att"));
    db.execute("INSERT INTO att.u VALUES (3)");
    db.flush("att");
    assert.equal(db.durableVersion("att"), db.dataVersion("att"));
  } finally {
    db.close();
  }
});
