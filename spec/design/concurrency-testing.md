# Concurrency & parallelism testing — design

> How the engine's concurrency model (CLAUDE.md §3, [transactions.md](transactions.md)
> §8/§10) is brought *inside* the cross-core conformance contract. The sqllogictest corpus
> (§7) is single-handle and sequential, so until now concurrency was tested only by
> hand-mirrored per-core suites (`impl/go/shared_test.go`, `impl/rust/tests/shared.rs`,
> `impl/ts/tests/shared.test.ts`) — coverage that can silently drift. This doc defines a
> language-neutral concurrency script format so the concurrency contract is authored once
> and verified everywhere, the same way [conformance.md](conformance.md) handles the
> sequential surface. When a decision here changes, update [conformance.md](conformance.md)
> and CLAUDE.md §7 in the same edit.

## 1. The gap this closes

CLAUDE.md §2's honesty mechanism is *divergence under a shared contract*: every spec
ambiguity becomes a failing test the day it is written, enforced by the **shared** corpus.
The sqllogictest format the corpus uses (`statement ok`, `query …`, run in order against
**one** `Database` handle — [conformance.md](conformance.md) §1) structurally cannot express
two transactions interleaving, a reader pinned while a writer commits, the reader-liveness
watermark, or write-gate blocking. So the concurrency model — the part of the engine that is
*hardest* to get right and most divergence-prone across a `Send`/`Sync` Rust core, a
goroutine Go core, and a single-threaded TS core — sits **outside** the differential net,
checked only by three per-core suites that mirror each other by hand. A divergence in, say,
when the watermark advances would not be caught by the corpus; only a human noticing the
mirror suites drifted would catch it.

This doc pulls concurrency back inside the net.

## 2. The enabling property: results depend only on logical order

The reason this is tractable — and the reason the format can be **deterministic** without
real threads — is specific to jed's model (transactions.md §2/§5):

- a read transaction sees an immutable snapshot pinned at `read()` and is never disturbed by
  any later commit;
- there is at most one writer, and a writer publishes atomically;
- so the **observable result of every operation is a pure function of the logical order of
  commits and the version each reader pinned** — never of wall-clock timing, thread
  scheduling, or interleaving *within* an uncontended step.

Therefore a *deterministic* concurrency test does not need threads at all. It needs an
**explicit schedule**: a total order over multi-session operations. Executing that order on a
single thread yields the canonical result, and that result is exactly what any real
multi-threaded run consistent with the order must also produce. True CPU parallelism is a
*separate*, non-deterministic concern handled by a stress layer that checks invariants rather
than exact transcripts.

## 3. Four layers

| Layer | Tests | Deterministic? | In `mise run ci`? | Single-thread core (TS) |
|---|---|---|---|---|
| **1. Schedule** | snapshot isolation, cross-handle visibility, the watermark | yes — explicit total order | yes (conformance) | runs identically (sequential) |
| **2. Await** | write-gate blocking | yes — equivalent serial order | yes | modeled (no real block) |
| **3. Stress** | races, commit atomicity, reclamation-under-load | no — random schedule | no (bench-family) | seeded sequential interleave, or skip |
| **4. Process** | multi-process access (OS locks, the page service, handoff), cross-core interoperability, crash release | barrier-directed; timing outcomes bounded | yes (`file.page_service`) | Node participates through the native adapter |

Layers 1–2 join the differential contract. Layer 3 belongs to the benchmarks family
([benchmarks.md](benchmarks.md)): nondeterministic schedule, deterministic *checked answer*.
**The first three layers have landed.** Layers 1–2 run on all three cores (stepped-sequential everywhere;
the stepped-threaded mode on Go and Rust). **Layer 3** (§6) lands as `stress/*.stress.toml` + `mise run
stress`, **outside `mise run ci`** (bench-family), with real-threads workers on Go (under the race
detector) and Rust and a seeded-sequential interleaver on TS. **Layer 4** (§10) is the landed,
release-blocking real-process contract for [locking.md](locking.md) and [page-service.md](page-service.md).

## 4. Layer 1 — the deterministic schedule format

A suite under `spec/conformance/suites/concurrency/`. Files use the `.test` extension and the
existing `# requires:` gate, plus one new header that routes them to the concurrency runner:

```
# format: concurrency
```

A file without that header is an ordinary sqllogictest file. The runner reuses the corpus
result grammar verbatim (`statement ok` / `statement error <code>`, `query <coltypes>
<sortmode>` + `----` + expected rows, with `rowsort`/`valuesort` and the `R` float tag), so
all row rendering, sorting and comparison code is shared with the sequential harness.

A concurrency file may also carry the file-level **`# attach: <name>`** directive (the same one
the sequential harness reads — [attached-databases.md](attached-databases.md) §6): before the
schedule runs, the runner attaches a fresh empty read-write in-memory database under `<name>` to the
shared handle. Attaching is a host-API act, never SQL (attached-databases.md §2), so it happens when
the shared `Database` is built — not as a schedule step — and, because attachments are
Database-scoped, every session the schedule opens sees them. This is what lets a schedule exercise
concurrent readers and a writer over an *attached* database: a reader pins the whole roots — main
plus the attachment snapshots — in one lock-free `Load`, so cross-database snapshot isolation and the
watermark are asserted over an attachment exactly as over main (Slice 1b-3). Gated by
`harness.attach` + `attach.in_memory`, so a core that has not wired the directive into its
concurrency runner skips the file before parsing (§4.4).

A concurrency file may likewise carry **`# max_storage_bytes: N [database]`** (memory.md §8.1),
applied to the shared handle when it is built, after the `# attach:` directives and in file order. It
is how a schedule pins the reader watermark's hold on the pages a commit may reuse under the
committed-storage limit (`storage_watermark.test`, `storage_generations.test`). Gated by `resource.storage_memory`.

### 4.1 Directives

Operations are scoped to a named **session**; control and assertion directives are new.

```
open  <sid> read | write     # read → db.read_session() pins the committed version; write → db.write_session()
open  <sid> autocommit       # db.session() keeps session-local state across separately committed statements
on    <sid> <record>          # run a sqllogictest record (statement|query) against session <sid>
commit   <sid>                # session.commit() — publish + release the gate
rollback <sid>                # session.rollback() — discard + release the gate
close    <sid>                # session.close() — deregister, advancing the watermark
expect version     <n>        # db.version() — the published committed version
expect oldest_live <n>        # db.oldest_live_txid() — the reclamation watermark
```

The text after `on <sid>` is parsed by the existing record parser. A `read` session may only
read (a write is `25006`, never poisoning the handle); a `write` session must end with
`commit`/`rollback`. Both `read` and `autocommit` sessions end with `close`. Each record in an
`autocommit` session runs as a separate statement with its own snapshot, so a session may keep a
temporary table while another commits DDL. Run these records with the writer gate free, since a
statement waiting for the gate would stall the schedule before the releasing step.

### 4.2 Example (the canonical scenario, today only in the three per-core suites)

```
# format: concurrency
# requires: txn.shared, txn.read_handle, txn.watermark, ddl.create_table, ddl.primary_key, dml.insert, query.select, query.order_by, types.i32

open w write
on w statement ok
CREATE TABLE t (id i32 PRIMARY KEY)
on w statement ok
INSERT INTO t VALUES (1)
commit w
expect version 1

open r read                 # pins version 1 (one row)
expect oldest_live 1

open w2 write
on w2 statement ok
INSERT INTO t VALUES (2)
commit w2
expect version 2
expect oldest_live 1        # r still pins v1 → watermark held at 1

on r query I rowsort        # the pinned reader still sees only its snapshot
SELECT id FROM t
----
1

open r2 read                # a fresh reader sees both rows
on r2 query I rowsort
SELECT id FROM t
----
1
2

close r
expect oldest_live 2        # r gone → watermark advances
close r2
```

Every line of output is determined by the listed order. The `expect version` / `expect
oldest_live` directives promote the watermark — currently asserted only in per-core code —
to a cross-core contract.

### 4.3 Execution modes

The same file runs two ways:

- **stepped-sequential** (default, *every* core including single-threaded TS): walk the steps
  in order on one thread. This **defines** the canonical output.
- **stepped-threaded** (opt-in, Rust/Go — **landed**, run by `mise run concurrency:race`): give each
  session its own thread/goroutine and enforce the listed order with a turn token (the driver sends
  a step to its session, waits for the reply — and, for an end step, joins the thread — then
  advances; each session creates and ends its handle on its own thread). Same schedule, same
  deterministic result — but it drives the **real concurrent code paths under the race detector**
  (`go test -race`; Rust's `Send`/`Sync`, proven by moving the `Database` into each worker, + the
  threaded run, with a TSan run optional), catching memory races that sequential stepping cannot.

Layer 1 thus yields a deterministic cross-core result *and*, on the threaded cores, optional
race-detector coverage of the actual concurrency implementation.

### 4.4 Cross-core gating

A concurrency file `requires` `txn.shared` (and friends). A core that has not implemented the
shared handle does not declare those capabilities, so its harness **skips** the file before
parsing any record — the standard capability gate ([conformance.md](conformance.md) §3),
verified to skip-before-parse in all three harnesses. This is what let Layer 1 land Go-first
without breaking Rust/TS: each skipped until its runner existed. All three cores now declare these
capabilities and run the schedule, so none skip today; the gate remains the mechanism by which any
*future* core (or a core mid-port) skips — before parsing — until its runner exists. No silent pass
— a skip is always reported.

## 5. Layer 2 — the write-gate `await` extension (landed)

The only blocking operation in the current model is `open <sid> write` while another writer
holds the gate. One annotation expresses it:

```
open w2 write blocks          # asserts the gate is currently held
...
commit w1                     # the releasing step — w2's open now logically completes
on w2 statement ok
INSERT INTO t VALUES (9)
commit w2
```

**Canonical semantics:** `blocks` denotes the *equivalent serial order* — `w2` opens
immediately after the gate-releasing step. Results stay deterministic and identical on every
core (a single-threaded core simply queues `w2` until release; it never needs to truly
block). A **threaded** harness MAY additionally verify real blocking (spawn the open, confirm
it has not returned before the releasing step, then join) as a stronger check — confining all
timing-sensitivity to that optional verification while the *result* contract stays timing-free.

**How it lands.** A `blocks` open is **not run when it is seen** — calling `write()` then would
block the runner forever on the held gate (Go/Rust), or throw `25001` (the TS core, which cannot
block one thread). It is **recorded and run at the gate-releasing step**, the instant the holder
commits/rolls back — so on every core the deferred `write()` finally executes against a *free* gate
and succeeds uniformly, capturing the version the holder just published (read-your-writes across the
hand-off). The single-writer model bounds this to **at most one blocked writer at a time** (a second
`blocks` is a schedule error). The **stepped-threaded** cores (Go/Rust) do *not* defer: the queued
writer's thread parks inside the real `write()` on the held gate (its open ack withheld) until the
holder releases it — driving the actual blocking acquire/condvar-wakeup under the race detector (the
one concurrency path the sequential walk never exercises), and the driver verifies the open had **not**
returned before the release (the optional stronger check above). First file:
`suites/concurrency/gate_blocking.test`.

Forward-compatible: if the model ever grows row-level locks or multiple writers, `blocks` /
release generalizes (the one-blocked-writer bound lifts), and a release that never arrives becomes a
deadlock assertion. Gated by the `txn.gate_blocking` capability.

## 6. Layer 3 — the parallelism stress format (landed)

Non-deterministic schedule, real threads on Rust/Go, **invariants** instead of exact
transcripts. Belongs to the benchmarks family ([benchmarks.md](benchmarks.md)): **outside `mise run
ci`** (registered as timing-nondeterministic, like `bench/` — §8), but its answers are still
checked, loudly. TOML fits its programmatic shape; files live in `stress/*.stress.toml`:

```toml
[meta]
name        = "balance-transfer-sum-invariant"
description = "Concurrent transfers keep total balance constant on every snapshot"
parallel    = "optional"   # optional → seeded-sequential fallback on single-thread cores; required → skip
seed        = 1234         # drives the fallback scheduler and any workload randomness

[setup]                    # run once, deterministically (whole-image autocommit, before any worker)
sql = [
  "CREATE TABLE acct (id i32 PRIMARY KEY, bal i64)",
  "INSERT INTO acct VALUES (1, 1000), (2, 0)",
]

[[worker]]                 # writers contend on the single-writer gate
kind = "writer"
count = 4
iterations = 250
op = "BEGIN; UPDATE acct SET bal = bal - 1 WHERE id = 1; UPDATE acct SET bal = bal + 1 WHERE id = 2; COMMIT;"

[[worker]]                 # readers assert an invariant on every snapshot
kind = "reader"
count = 8
iterations = 500
invariant_query  = "SELECT sum(bal) FROM acct"
invariant_expect = "1000"   # must hold on every snapshot — proves commit atomicity across handles

[final]                    # confluent workload → schedule-independent final state
query = "SELECT id, bal FROM acct ORDER BY id"
expect = [[1, 0], [2, 1000]]
cross_core_checksum = true  # final committed image byte-identical across cores
```

A **writer** worker runs `iterations` transactions; each takes the single-writer gate
(`db.write_session()` — which **blocks** on a held gate in Go/Rust, real contention), runs `op`,
and commits. `op`'s `BEGIN`/`COMMIT` are the transaction *markers*: the runner maps them onto the
session's open/commit (it strips bare `BEGIN`/`COMMIT`/`ROLLBACK` and runs the inner statements in
the one write transaction). A **reader** worker runs `iterations` snapshots; each opens a read-only
session (`db.read_session()` — never blocks), runs `invariant_query`, asserts it renders
`invariant_expect`, and closes (advancing the watermark). Both kinds render integer columns
(the value/checksum surface Layer 3 needs today; the bench FNV-1a answer checksum, benchmarks.md
§6, folds them).

Three checks, increasing in strength:

1. **Per-snapshot invariant** — an answer known by construction (SQLancer-style, no oracle).
   `sum(bal) == 1000` on every reader snapshot catches torn reads and isolation violations —
   including the scariest one, a page reclaimed while a reader still pins it (the watermark
   bug), which would surface here as a wrong sum.
2. **Confluent final state** — when the author designs the workload so the result is
   order-independent (disjoint-id inserts, uniform increments), assert exact final rows *and*
   cross-core byte-identity via the answer checksum (the §10 benchmarks mechanism). Because the
   workload is confluent, **every core agrees on the final checksum regardless of mode** (real
   threads or the seeded interleaver) — `mise run stress` cross-checks it and fails on any
   disagreement. The exact `[final].expect` rows also encode the **lost-update** check: 1000
   transfers must have moved 1000 from acct 1 to acct 2. Non-confluent workloads drop to
   invariant-only (`final.expect` omitted).
3. **In-process under the race detector** — Go runs it under `-race` (one goroutine per worker
   over the shared handle), Rust over real OS threads (proving `Send`/`Sync`; TSan optional);
   the harness flags any worker that deadlocks via a per-run **timeout watchdog**.

### Execution modes

Each core runs a stress file one of two ways, both driving the *same* worker definitions:

- **threaded** (Go/Rust, `parallel != "skip"`) — spawn `count` real threads/goroutines per
  worker block, all running concurrently; writers contend on the gate for real, readers pin
  snapshots for real. The OS schedules the interleaving; the seed is unused (a fixed-`op`
  workload has no per-iteration randomness yet). A watchdog times the whole fan-out out.
- **seeded-sequential** (TS always; any core, on request) — a **deterministic interleaver**: the
  workers are flattened to a fixed index order, each modeled as a program of atomic ops (writer:
  `acquire · exec… · commit`; reader: `open · check · close`), and at each step the
  shared splitmix64(`seed`) stream picks the next *runnable* worker (an `acquire` is runnable only
  while the gate is free — single-writer — so the interleaver never needs to block, the property
  that lets the single-threaded TS core run it at all). It reproduces the logical interleavings
  (so it still catches isolation/atomicity/visibility bugs) while honestly **not** exercising CPU
  parallelism or memory races (which a single-threaded Worker cannot have). It is deterministic
  given `seed`, so a sequential run is reproducible. `parallel = "required"` **skips** on a
  single-thread core, reported as skipped (no silent cap — CLAUDE.md §8).

### Where it lives

Layer 3 is bench-family, so its runner reuses the bench modules' machinery rather than the
conformance harness: one stress binary per core (`bench/go/cmd/stress`,
`bench/rust/src/bin/stress.rs`, `bench/ts/src/stress.ts`) over the shared splitmix64 PRNG, the
FNV-1a answer checksum, and the TOML parser those modules already carry (no new dependency, no
new module, no core-manifest change — benchmarks.md §7). Each binary parses `stress/*.stress.toml`,
runs every file in its native mode, and emits one JSONL result line per file (name, lang, mode,
status, invariant-check count, final-ok, checksum). `mise run stress` builds + runs all three
(Go under `-race`) and aggregates: any `fail` fails the task, and for a `cross_core_checksum`
file the passing cores' checksums must all match.

Layer 3's real payoff arrives once **file-backed sharing** lands (transactions.md §8 / the
shared-handle persist wiring): today, in-memory, the free-list-reuse-vs-live-reader path does
not run, and that contended path is exactly where a stress harness earns its keep. Until then it
already exercises commit atomicity across handles, snapshot isolation under contention, and the
watermark — the in-memory subset — across the real concurrent code paths.

## 7. The per-core harness interface

Both formats drive one small driver per core — a 1:1 mapping onto each core's shared handle
(`shared.go` / `shared.rs` / the TS core), consistent with §6's "thin harness":

```
open(sid, mode)            # read pins committed / write takes the gate
exec(sid, sql)  -> ok | error(code)
query(sid, sql) -> rows    # compared via the sqllogictest rules
commit(sid) / rollback(sid) / close(sid)
version()       -> int
oldest_live()   -> int
# threaded mode adds a turn-token barrier (L1); stress adds worker spawn (L3)
```

Everything else is shared, language-neutral data — which is the point: Layers 1–2 live inside
the "spec is the contract" net, Layer 3 inside the "checked-answer benchmarks" net.

## 8. Placement, capabilities, CI

- `spec/conformance/suites/concurrency/*.test` — Layers 1 and 2. Capabilities in
  `manifest.toml`: `txn.shared`, `txn.read_handle`, `txn.watermark`, `txn.gate_blocking`.
  Validated by `mise run verify`; **in `mise run ci`** for any core declaring them.
- `stress/*.stress.toml` + a `mise run stress` task — Layer 3; **outside `mise run ci`**, registered
  alongside the determinism ledger as timing-nondeterministic (like `bench/`).
- `spec/conformance/process/*.process.toml` + `mise run concurrency:process` — Layer 4; one shared
  language-neutral scenario is driven against same-core and Rust↔Go↔Node actor combinations. It runs in
  `mise run ci` for cores declaring `file.page_service`; Windows/macOS run the same corpus in their platform lanes.

### Capabilities (Layers 1–2)

| id | meaning |
|---|---|
| `txn.shared` | the goroutine/thread-safe `Database` core — concurrent reader/writer **sessions** (transactions.md §10; flag name retained from the pre-convergence `SharedDb`) |
| `txn.read_handle` | a read-only session pins a consistent committed snapshot for its life; a write through it is `25006`; `close` deregisters it (flag name retained from the pre-convergence `ReadHandle`) |
| `txn.watermark` | `oldest_live_txid` tracks the minimum version any live reader pins (the Phase-6 reclamation gate, transactions.md §8) |
| `txn.gate_blocking` | the Layer 2 `open <sid> write blocks` annotation — a writer-open on the held single-writer gate, queued until the holder releases it (the equivalent serial order, §5) |

## 9. Status

- **Layer 1 — landed (all three cores).** The format, the `concurrency/` suite, the `# format:
  concurrency` dispatch, and the three capabilities. **All three cores run the schedule
  stepped-sequentially** inside their conformance harness (`impl/{go,rust,ts}` — the binary's
  default; this *defines* the canonical, timing-free result). **Go and Rust additionally run the
  stepped-threaded mode** — one goroutine/OS-thread per session under a turn token — driven under
  the race detector by `mise run concurrency:race` (`go test -race`; Rust `cargo test` proving
  `Send`/`Sync` + the threaded run, a TSan run optional). TS is sequential-only (JS has no
  shared-memory threads for live objects, §4.3). Four schedules so far: `snapshot_isolation.test`
  (cross-handle visibility + the watermark), `watermark_refcount.test` (reader refcounting + a
  rolled-back writer), `gate_blocking.test` (the Layer 2 write-gate block + hand-off), and
  `attach_snapshot_isolation.test` (cross-database snapshot isolation + the watermark over a
  host-attached in-memory database via the `# attach:` directive, §4 — Slice 1b-3, which pulled
  attachments inside this net; the threaded cores drive a reader pinning `roots.attached` on its own
  goroutine/thread while a writer publishes a fresh attached map, under the race detector).
- **Layer 2 — landed (all three cores).** The `open <sid> write blocks` annotation and the
  `txn.gate_blocking` capability (§5). All three cores defer the queued open to the gate-releasing
  step (the canonical, timing-free result); Go and Rust additionally park the queued writer's thread
  inside the real `write()` on the held gate under the race detector (`mise run concurrency:race`),
  verifying the open had not returned before the release. First file: `gate_blocking.test`.
- **Layer 3 — landed (bench-family, outside `mise run ci`).** The `stress/*.stress.toml` format, a
  stress binary per core (`bench/{go,rust,ts}` — reusing the bench splitmix64 PRNG + FNV-1a answer
  checksum + TOML parser, §6), and the `mise run stress` task that cross-checks the confluent final
  checksum across cores. Go runs under `-race` (one goroutine per worker), Rust over real OS
  threads, TS via the seeded-sequential interleaver. First file:
  `stress/balance_transfer.stress.toml` (the balance-transfer sum invariant + confluent final
  state). Most valuable once file-backed sharing is wired (§6), but already exercises commit
  atomicity, snapshot isolation under contention, and the watermark over the real concurrent paths.
- **Layer 4 — landed.** It is release-blocking for multi-process file access and
  owns the `file.page_service` capability (shared mode's `file.shared_process` was retired with it). The feature is not represented by three mirrored unit
  suites: the one process corpus below drives every supported core pairing over the same file.

## 10. Layer 4 — real-process multi-process access

Layer 4 exists because Layers 1–3 cannot exercise kernel lock lifetime, process death, or two native
cores interpreting one bundle. A `.process.toml` scenario declares named actors (`rust`, `go`, or
`node`), one temporary database path, and an explicit sequence of commands and barriers. Each core
supplies a small test-only actor binary that is started with an action (`create`, `open`,
`open-read-only`, or `open-exclusive` — the last a non-serving `locking = exclusive` owner; the others
use the default `locking = auto`, so the first opener owns the file and later openers are its page
clients), accepts begin/query/commit/rollback/close and named fault-hook commands over stdin and returns framed results over stdout. The shared Ruby driver
owns scheduling, deadlines, process kill, and transcript comparison. Each (scenario, pairing) run
uses its own temporary directory, so the driver runs pairings concurrently (`JED_PROCESS_JOBS`,
default 8, or the per-host `JED_JOBS` if lower) and reports them in corpus order; ordering *within* a scenario is unchanged.

A scenario may specify `fixture = "fileformat/fixtures/<name>.jed"` to seed the shared
file from an independently authored recovery image before actors open it. With
`byte_identical = true`, the driver compares the final incremental image across all nine
Rust/Go/Node pairings, excluding unreferenced physical preallocation. Every commit is allocated by
the owner, whose page reuse is gated by its reader watermark (counting client pins), so a scenario
that requests byte equality fixes reuse through the pins it holds, or uses `open-exclusive`.
`max_page_count` additionally bounds logical file growth. `cow_overflow` and `cow_stale_orphan`
cover validated-COW manifest recovery, pinned readers, a killed and replaced writer, foreign-root
adoption, and continued commits. `cow_reuse` updates 400 rows repeatedly across exclusive
writer handoffs, exercising multi-page manifests, free-list planning, and bounded page reuse.
`cow_serialization_error` rejects oversized catalogs without poisoning exclusive writers,
page-service owners and clients, or file attachments, including explicit commits that encoded dirty rows before failing.
`storage_limit` pins the file form of `max_storage_bytes` (memory.md §8.7): actors set the limit
(`max_storage_bytes`) and read the gauge (`storage_bytes`), and one process alone and an owner
and a page client alternating commits trip at the same batch with the same live count; the owner's
maintenance commits keep the shared file as small as the lone one. A client's delete lowers the
count every process commits against. File attachments under the service (spec/pageservice/README.md
§6.6): `attachment_service` elects the first attacher owner and the second a page client that reads
and commits through it, checks that every writable transaction of either process takes the
attachment's writer gate (`55P03`), that a writer killed holding it releases it, and that ownership
hands off when the owner detaches or dies; `attachment_gate_order` has two processes each own one file
and attach the other's, so writers crossing owners queue in real-path order instead of deadlocking;
`attachment_read_only` has a read-only attachment own its file and yield it to another process's
writer. `change_notifications` has an owner and its page client each report their own commits
and the other's with exact tables: the owner as it publishes a client commit, the client from its
owner's commit notices while it is idle (`commit_events_wait` waits for the asynchronous delivery),
and never again at a later begin ([change-notifications.md](change-notifications.md) §2.2). `compact` refuses compaction while a page client or a local
reader pins a snapshot and succeeds after; a connected client continues on the compacted image.

The page service's read path (page-service.md phase 2): `service_reads` elects the creator
owner and the second opener a page client, then checks fresh reads after the owner's commits, a pinned
read session, correct reads after the owner reuses freed pages (the client's invalidation list),
compaction refused while a client pins and allowed after, and `25006` for a write through a client
opened `read_only`.
The write path (phase 3): `service_writes` commits through clients of both cores (autocommit, explicit
commit and rollback, DDL both ways, churn under the reuse grant, compaction after client commits, a
client's compaction refused); `service_gate` shares the writer gate between owner and client writers
(`55P03` at the lock timeout while readers keep reading) and kills a client holding it;
`service_idle_timeout` revokes an idle client write transaction (`25P03` at its COMMIT, the gate freed
for the owner); `service_commit_resolution` drops a commit's acknowledgement with the test hook and
checks the client resolves it as committed over a new connection, and
`service_commit_resolution_maintenance` does the same to a commit the owner follows with a maintenance
commit, which the client must resume past (README.md §3.1); `service_client_churn` repeats a
client UPDATE and bounds the owner's page count, which only the owner's maintenance commits keep down.
Handoff (phase 4, spec/pageservice/README.md §6.5): `service_owner_exit` kills the owner, so the client
promotes itself and carries on — its open read transaction fails `08006`, autocommit statements succeed,
and a later opener is its client; `service_commit_crash` makes the owner exit instead of acknowledging a
client commit, and the client, promoted, resolves the commit as committed from its own resolution
window; `service_shutdown_drain` closes the owner while a client reads, so the owner drains (the
client's transaction keeps reading) and the client promotes once it is gone; `service_yield` hands
ownership from a `yield` owner to a `prefer` opener, the former owner continuing as its client;
`service_yield_read_only` hands ownership from a read-only owner to the first client that writes;
`service_never` checks that an `ownership = never` opener fails `55006` with no owner and never
promotes; `service_limits` refuses a connection over `max_connections` (`53300`) and reconnects a client
transparently after the idle-session timeout closed its connection. The driver adds a `sleep` step, a
step `repeat` count, `expect_max` for an upper bound, and extra actor arguments after the action word
(the open timeout and the owner's idle-in-transaction timeout positionally, handoff options as
`key=value`). A step's `retry_ms` bounds an outcome that holds only eventually, such as an owner
observing a client's asynchronous `end_read` or a handoff completing. An `async` step sends its
command without waiting; a later `await` step on the same actor checks its reply (or, after an async
`close`, waits for the actor to exit). A `start` step may `expect_error` a failed open, and every actor
must exit with status 0 after `close`. A `start` step's `core` pins its actor to one core; its
`cores` limits the actor to the cores that implement its role, falling back to the first listed when
the pairing's core is not among them (a stream client, whose `open-remote` every differential core
implements and whose transport is always the Rust actor serving `pages`, named to every actor by
`JED_PAGES_ACTOR`). A step's `sql` may write `{{repeat <char> <count>}}` for a run of
one character, which the driver expands, so a statement too long to spell out fits in the file.

The corpus, not per-core copies, covers:

- election, open/writer timeout, and ownership handoff (promotion, yield, graceful close);
- Rust↔Go, Rust↔Node, Go↔Node, and same-core owner/client pairings;
- a client read pinned across the owner's commits, page reuse under client pins, and cache
  invalidation after another process's commit;
- owner and client kills, including after commit hooks; the survivor must select a valid old/new
  meta and the kernel must release every dead actor's locks;
- compaction lock continuity, symlink identity, hard-link rejection, and bundle-entry replacement
  failure; and
- a confluent multi-writer checksum plus a file-format verifier pass after every crash scenario.

Timing is never an expected value. The driver uses barriers to establish happens-before facts and only
asserts “still blocked before release,” “completed before the documented deadline,” or the specified
SQLSTATE. No sleep establishes correctness. Platform lanes may use generous outer watchdogs, but the
protocol's own timeout uses each core's monotonic clock.
