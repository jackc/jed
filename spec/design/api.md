# Host API — design

> The embedding surface: how a host program opens a database file, prepares and runs
> statements, binds parameters, and iterates rows. This is a *design* doc — the API is a
> **per-impl surface, NOT part of the shared conformance corpus** (the corpus fixes SQL
> *semantics*, not the binding API — see [conformance.md](conformance.md) §1.2). It is
> documented canonically here only so the three cores keep **the same shape** (CLAUDE.md
> §1/§2): each core implements it idiomatically, but the operations, lifecycle, and error
> codes match. When a decision here changes, update [CLAUDE.md](../../CLAUDE.md) §3/§9 and
> [storage.md](storage.md) §4 in the same edit.

The north star is an **embeddable library** (CLAUDE.md §1) — a host links the engine in and
drives it through this surface. Before this, the only entry point was a one-shot
`execute(db, sql)` against an in-memory database; this doc is the formal surface that adds
durable database files, prepared statements, bind parameters, and a row cursor.

The [browser/Node runtime](ts-runtime.md#10-implemented-async-host-contract) implements async-only
application entry points with worker execution, bounded typed delivery and session scheduling.
The TS signatures below describe the synchronous internal core retained for conformance/tooling;
application code uses the async lifecycle in ts-runtime.md §10. Go and Rust APIs are unchanged.

## 1. The shape (same across cores)

Six concepts. The names below are the *concept*; the idiomatic spelling per core is the
mapping table in §6.

- **`Database`** — **storage identity.** Holds the committed in-memory state plus a persistence
  identity: an optional file `path`, a monotonic commit counter `txid`, the `page_size`
  the file is serialized with, the buffer pool, and the `synchronous` durability mode. The
  *configured-handle* role this concept originally also played (cost ceilings, `read_only`, the
  entropy/clock seam) is **un-fused** onto the `Session` ([session.md](session.md)) — this doc's
  §8/§10 settings apply to the session executing the statement.
- **`Session`** — **the configured host context** ([session.md](session.md)). The stateful,
  capability-bearing context a host runs statements through: it carries the safety envelope
  (a GRANT/REVOKE-style per-table `SELECT`/`INSERT`/`UPDATE`/`DELETE` + function `EXECUTE`
  privilege model with an `allow_ddl` gate, `max_cost`, `max_sql_length`, a `lifetime_max_cost`
  budget), typed host bindings and the time zone, and the entropy/clock
  seam, over an explicit transaction state machine ([session.md §2.2](session.md)); it opens
  transactions, runs autocommit one-shots, and runs a **multi-statement script** (`execute_script`,
  built on the **library-level** `split_statements` — a top-level core function with no
  `Session`/`Database` dependency). Each bare database convenience call creates a fresh session.
- **`PreparedStatement`** — a parsed, reusable statement. Parameter count/types are fixed at
  prepare time; the same statement runs many times with different bound values.
- **`Rows`** — the **one** result type: a cursor over a query result, yielding one row at a time,
  plus the column names, the column types, the accrued cost, and — for a statement — the command
  tag (affected-row count, §4). Running a statement is **total**: `query` always returns `Rows`,
  and a **non-query statement** (CREATE / INSERT / UPDATE / DELETE without `RETURNING`,
  transaction control) is observably a `Rows` with **no output columns** that carries only its
  command tag. Which shape a statement yields follows from its SQL: a `SELECT` (or set operation),
  or a DML statement with a `RETURNING` clause ([grammar.md](grammar.md) §32), yields output
  columns; everything else is the no-column statement form. The exec-side call (`run` / `Exec` /
  `execute`) drains this cursor and returns just the command tag. (The engine's internal
  materialized statement result, `Outcome`, is **not** part of the public surface — the single
  `query -> Rows` seam replaced it; see §11.)
- **`EngineError` / `SqlState`** — the structured error surface (errors are data, not prose
  — CLAUDE.md §5). Every operation surfaces these idiomatically.

## 2. Lifecycle

### 2.1 Opening a database

Three lifecycle constructors, one per operation: **`create(path, opts)`** makes a new database
file, **`create_memory(opts)`** makes a new in-memory database, and **`open(path, opts)`** opens an
existing file. The backing is chosen by **which constructor is called**, never by an empty or
sentinel path, and each takes only the options that mean something for it (§2.1.1).

- **`create(path, opts)`** — make a **new** database file at `path`. `create` writes an initial
  empty durable image immediately (§3), so the file exists with its page size fixed. If the path
  **already exists** it is `58P02 duplicate_file` — `create` never clobbers. An **empty** path is
  `22023 invalid_parameter_value` ("database path must not be empty"): no string selects the
  in-memory backing. `opts` is the **create-time file settings** — `page_size` and the passphrase
  `kdf` parameters, both recorded in the file — plus the **open settings** (`OpenOptions`, below),
  which configure the returned handle exactly as `open` would (cache budget, `work_mem`,
  durability, locking, owner settings, environment, storage limit, credential, scratch
  encryption). `read_only` is the one open setting that contradicts creating a file: set on a
  create it is `22023`. Rust `CreateOptions { page_size, kdf, open: OpenOptions }` and Go
  `CreateOptions{PageSize, KDF, Open OpenOptions}` carry the open settings as a nested field; TS
  flattens them (`CreateOptions = OpenOptions & { pageSize?, kdf? }`), the idiomatic object form.
- **`create_memory(opts)`** — make a **new in-memory** database that never touches the
  filesystem. `opts` (`MemoryOptions`) has exactly the settings an in-memory database uses:
  `page_size`, `environment`, and `max_storage_bytes` — the same set `deserialize` takes (§2.8),
  plus the page size an empty image has no other source for. File-only settings (durability,
  locking, encryption, cache budget) are not fields, so they cannot be passed and silently
  ignored.
- **`page_size`** (both creates; default **8192**, the [storage.md](storage.md) §3 default) is
  **locked into the file's meta at creation** and cannot change thereafter; for an **in-memory**
  database it fixes the tree fan-out the database would serialize to (the page-backed B-tree's
  fan-out tracks the page size — [../fileformat/format.md](../fileformat/format.md), §9), so it is
  meaningful for both backings. It must be a **power of two** in **`[256, 65536]`** —
  `MIN_PAGE_SIZE` (256) through `MAX_PAGE_SIZE` (64 KiB; [../fileformat/format.md](../fileformat/format.md)
  *Page model*, the nine legal values); a page size below the minimum is `0A000
  feature_not_supported` "page size too small for the format", one above the maximum `0A000` "page
  size too large for the format" (the cap bounds the largest single allocation, including against a hostile file — §2.1
  *open*), and a non-power-of-two value in range `0A000` "page size must be a power of two". Both
  creates check it **before** building anything.
- **Check order (pinned, so cores agree when several checks fail).** File `create`: (1) empty path
  `22023`; (2) the open settings' own validation, as `open` does it (durations, limits — `22023`);
  (3) `read_only` `22023`; (4) `page_size` `0A000`; then the file checks (encrypted minimum page
  size `0A000`, existing path `58P02`, locking). `create_memory`: (1) `max_storage_bytes` `22023`;
  (2) `page_size` `0A000`. Every one of these fails before anything is created. Once its options
  are valid the in-memory create cannot fail in substance, but it still returns the uniform
  `Result` / `(Database, error)` signature (§2.1.1).
- **`open(path, opts?)`** — open an **existing** file: load it ([../fileformat/format.md](../fileformat/format.md)),
  adopting its recorded `page_size` and `txid`. The recorded `page_size` is validated to the same
  **power-of-two `[256, 65536]`** rule as `create` (above); a value outside the range *or* not a power
  of two is `XX001 data_corrupted`, so a corrupt or hostile file cannot force a multi-gigabyte
  allocation before its contents are even checked. If the
  path is **absent**, it is `58P01 undefined_file` — `open` never creates. A malformed file is `XX001
  data_corrupted`; an underlying read failure is `58030 io_error`. `opts` is optional open-time
  settings: the **memory budget** and the **read-only flag** below.

**Memory budget — a handle setting (P6.4c, [pager.md](pager.md) §3).** `open`'s `opts.cache_bytes`
sets the **buffer-pool budget in bytes**: the approximate maximum memory the demand-paging leaf cache
holds resident at once (the resident-set bound that lets a database far larger than RAM be served —
pager.md §1). Bytes, not a page count, because a page count silently scales with the file's `page_size`
(the same number means a 256× different footprint across page sizes) — the budget belongs to the
*caller's* memory, so it is stated in the caller's unit. The pool charges each resident leaf the
memory the core holds for it — its used payload and its structures, read in place with nothing rebuilt
— and evicts until a newly faulted leaf fits (pager.md §3). A budget smaller than one leaf still keeps
**one** leaf resident, the minimum to walk a root→leaf path. It is a
**handle** setting, **not** stored in the file (unlike `page_size`): a different host may reopen the
same file with a different budget. Default **256 MiB** (`DEFAULT_CACHE_BYTES` — sized so the dominant
RAM-sized-database case stays fully cache-resident, pager.md §3). The budget bounds only the **leaf
cache** — the
interior B-tree skeleton is always resident (pager.md §1/§4) — and it **never changes what a query
observes** (results and cost are invariant to it, pager.md §3/§5), so it is purely a memory/throughput
knob. A read-only gauge, **`resident_leaves`**, reports how many leaf pages are currently
resident — for a file, as many as the budget holds at each leaf's charge; a **real count** for an in-memory
database too (bplus-reshape.md B3 — its pool is pinned/unbounded, so the gauge tracks its
faulted set). An in-memory database ignores the
budget (it is fully resident, nothing to page). Same shape across cores (Rust `OpenOptions {
cache_bytes }` / Go `OpenOptions { CacheBytes }` / TS `{ cacheBytes }`); the bare `open(path)` form uses
the default. As with `work_mem` (below), an option value of **`0` means the default**, never a
one-leaf cache: a zero value must not silently cripple the pool. Uniform across cores.

**Read-only open — a handle setting.** `open`'s `opts.read_only` (Rust `OpenOptions {
read_only }` / Go `OpenOptions { ReadOnly }` / TS `{ readOnly }`; default off) opens the file
**read-only**. The handle then behaves like **PostgreSQL hot standby** (the §1 PG-default
applied to a read-only database): every transaction defaults to **READ ONLY** — a plain
`BEGIN` (or `begin(false)`/`view`) works and reads normally — while an explicit READ WRITE
request (`BEGIN READ WRITE`, `begin(true)`, `update`) is **`25006`** ("cannot set transaction
read-write mode on a read-only database"), and an autocommit write statement is **`25006`**
with PG's hot-standby message ("cannot execute INSERT in a read-only transaction" — the
implicit transaction *is* read-only). Because no write transaction can open, no commit ever
publishes; the file is additionally opened **without write access**, so the OS enforces what
the guards promise (a read-only handle works on a read-only filesystem). The handle exposes
`read_only()` / `ReadOnly()` / `.readOnly`. Like the memory budget it is a handle setting, not
stored in the file. Under the page service (next paragraph) a read-only handle may be a page client
of a writing owner (a read-only connection), or the owner itself, which hands ownership to the first
client that writes and continues as a client ([spec/pageservice/README.md](../pageservice/README.md)
§6.5); either way it never writes.

**File coordination — an open-time property ([locking.md](locking.md),
[page-service.md](page-service.md)).** `create`, `open`, and `AttachSource::file` use `locking =
auto` (the zero-value/default) | `exclusive` | `none`. On a host that can serve (Unix local files)
`auto` selects the **page service**: the opener that takes `presence EX` in the stable `<path>.lock/`
bundle owns the file and serves a same-user endpoint; any other opener becomes a page client of it,
reading pages through it and committing through it, and a client opened `read_only` gets a read-only
connection. The owner's foreground transaction path is identical to the uncoordinated path.
`exclusive` is a non-serving owner (a second opener waits, then fails `55006`); `auto` selects it
where serving is unavailable (Windows for now), and OPFS is inherently exclusive. A file attachment
under `auto` is elected owner or page client of its file like an open, with its own role, taking main's
ownership preference and owner limits when main is under the page service
([spec/pageservice/README.md](../pageservice/README.md) §6.6); under `exclusive` it is a non-serving
owner.
`none` is the unsafe escape hatch for an externally coordinated or static file; network filesystems
require that external coordinator. An unsupported requested mode fails closed `0A000`.

The page-service options are owner settings a client keeps for the day it becomes owner:
`idle_in_transaction_timeout_ms` (Go `IdleInTransactionTimeout`, TS `idleInTransactionTimeoutMs`;
default **60000**, `0` disables) is the owner's idle-in-transaction timeout for client write
transactions (page-service.md §11.1); `yield_grace_ms` (default 5000), `shutdown_grace_ms` (30000),
`idle_session_timeout_ms` (0, off), and `max_connections` (0, unlimited; `53300` beyond it) are the
other owner limits, spelled in each core's case like `idle_in_transaction_timeout_ms`. `ownership`
(Rust `Ownership::{Prefer, Yield, Never}`, Go `OwnershipPrefer`/`OwnershipYield`/`OwnershipNever`, TS
`"prefer" | "yield" | "never"`; default prefer) is the opener's ownership preference. Handoff
([spec/pageservice/README.md](../pageservice/README.md) §6.5): a client whose owner leaves re-elects —
it promotes itself or reconnects to the new owner — and continues; a transaction open across the
change fails `08006`.

`file_lock_timeout_ms` (default **5000**, `0` = one attempt) bounds the election, the exclusive
acquisition loop, and a page client's re-election, and returns `55006` on expiry. It is distinct from
the session `lock_timeout_ms` (`0` = no deadline), which bounds the writer gate (local or the owner's)
and returns `55P03`. Both use monotonic host time and are
unmetered. File attachments carry these fields in `AttachSource::file(path, options)`; create/open use
their idiomatic options structs (`locking`, `file_lock_timeout_ms` / `Locking`, `FileLockTimeout` /
`locking`, `fileLockTimeoutMs`). In-memory databases have no bundle and ignore file-lock options.

**Remote databases — the stream transport (Unix; [spec/pageservice/README.md](../pageservice/README.md)
§5.3).** `Database::open_remote(command, name, opts)` opens a database another machine serves: a page
client whose connection is the stdin/stdout of `command` (`["ssh", "--", "host", "jed pages
'/srv/app.jed'"]` for the CLI's `ssh://host/srv/app.jed`), run once per connection. `name` stands for
the path: it is the handle's process-local identity and what `path()` reports. The handle is an
ordinary page client — its own engine, environment, and session envelope — that never owns
(`opts.ownership` is ignored) and re-runs the command when the connection ends; `opts.read_only`
asks for a read-only connection, `opts.file_lock_timeout_ms` bounds each election, `opts.credential`
unlocks an encrypted database here and is also sent in every connection's `hello`, and an open that
reaches nothing fails `08006` with the command's stderr. `Database::serve_page_stream(path, opts,
read_only, input, output)` is the far side (`jed pages`): it relays the stream to the database's live
owner, or owns the database as a `yield` owner and serves the stream, returning when the stream ends.
When it owns, it opens with the credential from the client's `hello`; `opts.credential` is not used.
Go and TS have the client with the same contract: `OpenRemote(command, name, opts)` and
`openRemoteDatabase(command, name, opts)` (the TS async entry point of the same name returns a
`Promise<Database>`). The serving end is Rust's alone (page-service.md §14).

**Work-memory budget — a handle setting ([spill.md](spill.md) §3).** `open`'s `opts.work_mem`
(Rust `OpenOptions { work_mem }` / Go `OpenOptions { WorkMem }` / TS `{ workMem }`; default
**`DEFAULT_WORK_MEM = 256 MiB`**) bounds resident row/state buffers before **spilling to disk**:
`ORDER BY` external sorting, hash JOIN, grouping/aggregate state, and DISTINCT
([spill.md](spill.md) §4/§7). Direct table inputs and scan-cost prepasses stream;
upstream CTE/index/window materialization, final scalar values and result collectors
remain separate owners. The estimate allows a current record and fixed I/O/partition
metadata beyond the threshold; it is not a total heap cap. It is PostgreSQL's
`work_mem`, stated in the same unit (**bytes**), and like
`cache_bytes` / `max_cost` it is a **handle** setting (not stored in the file) that **never changes
what a query observes** — results and cost are invariant to it (spill.md §6), it only changes *when*
an operator spills. The handle's value is the **default of every session minted from it** (session.md §8): a session
whose own `work_mem` option is unset or `0` starts from the handle's budget, an explicit session
value wins, and the per-call sessions behind the bare `Database` conveniences use the handle's
budget. `db.set_work_mem(bytes)` / `SetWorkMem` / `setWorkMem` sets it on an open handle
(mirroring `set_max_cost`), where **`0` means unlimited** (never spill). As an **`open` / `session`
option**, however, `work_mem = 0` (or unset) means **the default** (256 MiB), *not* unlimited — the
zero value stays a safe finite budget so a bare options struct never silently disables spill; the
unbounded/never-spill budget is the deliberate **setter-only** mode. This options-`0`-is-default rule
is uniform across all three cores (it distinguishes `work_mem` from its `max_cost` / `lifetime_max_cost`
siblings, whose option default genuinely *is* `0` ⇒ unlimited). An **in-memory** database ignores it
— it has nowhere to spill, so a blocking operator stays fully resident regardless (spill.md §2,
mirroring the buffer pool's in-memory residency). Same shape across cores; the bare `open(path)`
form uses the default.

**Fsync off — a dev/testing handle setting.** `open`'s `skip_fsync`, which a file `create`
takes through its open settings (Rust `OpenOptions.skip_fsync` / Go `.SkipFsync` / TS `{ skipFsync }`; default
**off**) turns the per-commit `fdatasync` barrier into a **no-op**. A commit still writes the
**identical bytes in the same order** — the setting is byte/cost/result-neutral and **never changes
what a query observes** — only the flush-to-platter is skipped, so a steady-state commit pays no I/O
barrier (the fsync-per-commit that dominates disk-mode wall time; the conformance disk harness runs
with `skip_fsync`). **DEV/TESTING ONLY.** The data is still durable across a **process** crash — the
OS page cache survives the process and flushes lazily — but **NOT across an OS crash / power loss**:
this is the standard SQLite `PRAGMA synchronous=OFF` trade, meant for throwaway/rebuildable databases
and bulk loads, never a production store that must not lose a commit. It is a **handle** setting (not
stored in the file); an **in-memory** database ignores it (it never fsyncs). Distinct from
`synchronous` (below): `synchronous=off` *defers/batches* the fsync while keeping the file crash-safe
(never corrupts); `skip_fsync` *skips* it outright and forfeits OS-crash durability. Same shape across
cores. (The positively-oriented name `skip_fsync` reads as the action it performs, in the stdlib
`SkipVerify` tradition — the safe default is the zero value.)

**Relaxed durability — `synchronous`.** `open`'s `synchronous`, which a file `create`
takes through its open settings (Rust `OpenOptions.synchronous: Synchronous::{On, Off}` / Go `.Synchronous`
with `SynchronousOn` (the zero value) and `SynchronousOff` / TS `{ synchronous: 'on' | 'off' }`; default
**`on`**) chooses when a commit's durable barrier runs (transactions.md §9). Under `off` a commit is
visible and acknowledged once its pages and meta are written, and one later **flush** makes a run of
commits durable together: when the batch reaches its cap, once it has been pending for the handle's
**`flush_interval_ms`** (Rust `flush_interval_ms` on both options structs / Go `FlushInterval` /
TS `flushIntervalMs`; default **1000**, `0` turns the time-based flush off; measured on the
environment's clock source, [validated-cow.md](validated-cow.md) §4.1), at `close` (whose return
value then reports a failed flush), and at the other flush points of [validated-cow.md](validated-cow.md) §4. A power loss
or OS crash can lose the commits acknowledged since the last flush, never the file's integrity; a
process crash loses none. The browser OPFS entry points take the same option. It is a **handle**
setting, not stored in the file; the handle's file attachments follow it; an in-memory database ignores
it. Results, plans, cost, and file bytes are the same as without the background cap flush or the idle
flusher, in every core: file bytes are a function of the commit sequence and its clock readings.
Combined with `skip_fsync`, the deferred barrier is itself a no-op.

#### 2.1.1 Three constructors, one per operation

The interface is **three constructors** — `create` (new file), `create_memory` (new in-memory
database) and `open` (existing file) — and nothing else. The earlier surface had five overlapping
entry points; a later one folded the in-memory and file creates into a single `create(opts)`
whose absent `path` meant in-memory. That was reversed for three reasons:

- **An absent path is not an explicit choice.** `create(CreateOptions{Path: cfg.Path})` with an
  unset configuration value silently created an in-memory database, and every write was lost at
  close. The struct field hid the empty-string sentinel without removing it. A file create now
  refuses an empty path (`22023`), and in-memory is spelled at the call site.
- **The in-memory backing uses a small subset of the options.** Of the single create's ~20
  fields, an in-memory database used three (`page_size`, `environment`, `max_storage_bytes`); the
  rest were ignored or rejected at runtime (a credential was `55000`). A dedicated `MemoryOptions`
  makes those misuses unrepresentable.
- **The real drift was between create and open.** The file create copied ~13 of `open`'s fields by
  hand and had already lost `cache_bytes` and `work_mem`, so a created handle could not set its
  cache budget without closing and reopening. Carrying `OpenOptions` inside `CreateOptions` makes
  every open setting a create setting by construction.

Two earlier decisions stand:

- **No infallible in-memory convenience in the core surface.** `create_memory` returns the
  fallible `Result` / `(Database, error)` (an invalid `page_size` is `0A000`, an invalid
  `max_storage_bytes` `22023`). Wrapping it in an
  infallible helper belongs to the **caller** — the cores' own test suites are exactly that caller
  (Go an in-package `memDB()` helper; TS a `memDb()` test util; Rust an inline
  `Database::create_memory(MemoryOptions::default()).unwrap()` or a shared `tests/common` helper).
- **`open` is *not* folded into `create`.** Open-existing is a genuinely different operation — the
  file must exist (`58P01` otherwise), it adopts the file's already-locked `page_size`/`txid` and so
  takes **no** `page_size`, and its failure modes differ. A create-or-open flag would be SQLite's
  flag-soup (`SQLITE_OPEN_CREATE`). A host that reads one configuration string ("memory" or a
  path, created if missing) maps it onto these constructors in its own layer; a race-free
  open-or-create helper built from `open` and `create` (retrying on `58P01`/`58P02`) is a possible
  host-layer addition, not a mode of either constructor.

**Future create-time knobs.** `page_size` and `kdf` are the only create-time knobs today; a
handle setting that also applies to an in-memory database lands in both `OpenOptions` and
`MemoryOptions`. The neighbouring embedded engines point at what comes next, and every
candidate is either backing-agnostic or a subset of the file case — so each lands as an options
field, not a new constructor:

- **A memory ceiling** — the standout. It is the in-memory twin of the file handle's
  `open` `cache_bytes` buffer-pool budget (§2.1): `cache_bytes` bounds the resident *cache* of a
  larger-than-RAM file; a `memory_limit` would bound the resident *dataset* of an in-memory
  database (which cannot evict, so the bound is a deterministic abort — a `53200`-style
  out-of-memory error, fitting the untrusted-query resource guarantee, CLAUDE.md §13). DuckDB's
  `memory_limit` (default 80% of RAM) and SQLite's `soft_heap_limit`/`cache_size` are this knob.
- **A spill-target override** — jed already has the `work_mem` *budget* (`open` opts, §2.1) and native
  file hosts default spills to host scratch storage (the OS temp directory, independent of the
  database path; [spill.md](spill.md) §4), but callers cannot yet select another location. DuckDB's
  `temporary_directory` / SQLite's `temp_store` are this knob.
- **A thread/parallelism count** — a later lever on the near-lock-free read path (CLAUDE.md §2/§3);
  DuckDB's `threads` / SQLite's worker-thread limit.

Everything else those engines expose at construction — text encoding, default null/sort order,
collation, journal/`synchronous` mode — jed either **fixes by design** (determinism / PG semantics,
CLAUDE.md §8) or attaches to the **file/durability** side, so it never becomes an in-memory create
knob. An in-memory database never touches the filesystem.

### 2.2 Transactions, autocommit, and durability

The full transaction model is [transactions.md](transactions.md); this section fixes the API
shape. **jed autocommits by default** (PostgreSQL behavior — CLAUDE.md §1; this **supersedes**
the original "no autocommit" rule, which was an accident of the whole-image writer —
transactions.md §1). The commit boundary and durability are **decoupled** (transactions.md §9).

> **Revised by [session.md §2.2](session.md).** The transaction state lives on the **session**
> (`Idle`/`Open`/`Failed`); SQL `BEGIN`, `begin()`, and `view`/`update` are three entry points to
> **one** state machine, and the separate `Transaction` object below **collapses** into session
> state + optional per-core RAII sugar. The bullets here are the pre-session shape, re-expressed
> when the S1 session slice lands.

- **Autocommit (default).** Each statement run directly on the handle is its own transaction —
  it commits on success / rolls back on error. The engine infers the access mode from the
  statement kind (read → a snapshot, no write lock; write → the write lock). `db.execute(sql,
  params)` / `db.query(sql, params)` are the autocommit one-shots.
- **Explicit transactions.** **`db.begin(writable) -> Transaction`** opens a read
  (`writable=false`) or read-write (`writable=true`) transaction; statements run on it
  (`tx.execute`/`tx.query`); **`tx.commit()`** / **`tx.rollback()`** end it. A write on a read
  transaction is `25006`. The **closure wrappers** **`db.view(fn)`** (read) and
  **`db.update(fn)`** (read-write) open the transaction, run `fn(tx)`, and **auto-commit on
  success / auto-rollback on error or panic** — the safe default, recommended over a raw
  `begin`. SQL `BEGIN [READ ONLY|READ WRITE]` / `COMMIT` / `ROLLBACK` drive the handle's implicit
  current transaction equivalently. **Savepoints are SQL-only:** `tx.execute("SAVEPOINT a")`,
  `RELEASE a`, and `ROLLBACK TO a` run on the open transaction ([transactions.md](transactions.md)
  §11), so the host API adds no savepoint methods; a `ROLLBACK TO` that recovers a failed block
  returns the session's status to `Open`.
- **A closure may not end its own block.** The transaction's lifetime *is* `fn` (session.md §2.2),
  so inside `view`/`update` SQL `COMMIT`/`ROLLBACK` through the closure's `tx` — and `tx.commit()`
  / `tx.rollback()` themselves — are **`2D000 invalid_transaction_termination`**, PostgreSQL's code
  for `COMMIT` inside a procedure called within a transaction block. The SQL form is a statement
  error and so **aborts the block** (`25P02` thereafter, transactions.md §6); the handle methods
  only refuse. The alternative — ending the block early and running the closure's later statements
  in autocommit — would silently discard them, and ending it twice is undefined; `BEGIN` inside stays
  the nested `25001` (`25P02` once failed), and the `SAVEPOINT` family works as above. A closure
  that returns success while its block is **failed** (it swallowed a statement error) gets
  **`25P02`** from `view`/`update` rather than a success that committed nothing: a failed block
  commits as a `ROLLBACK` (PostgreSQL), and a closure API reports that instead of hiding it.
  (The TS **async** runtime's `update`/`view` drive the session's own `begin`/`commit` through the
  worker ([ts-runtime.md](ts-runtime.md)) and do not yet enforce the `2D000` gate: a `COMMIT` there
  ends the block through the session itself — its writes are published and the gate released —
  and the closure's later statements autocommit.)
- **`commit` / `rollback` are uniform across modes.** **In-memory** → commit **packs the dirty
  pages into the database's `MemoryBlockStore`** (bplus-reshape.md B3 — structurally the file
  commit minus `fsync`, whose memory-host `sync` is a no-op); the observable result is the same
  success it always was. Rollback discards the working set. **File-backed** → commit publishes +
  makes durable per the **`synchronous`** setting (below).
- **Durability — `synchronous` (default `on`) vs. `skip_fsync`.** `synchronous=on` makes a commit
  durable **before it returns** (the §3 crash-safe recipe). `synchronous=off` makes the commit visible
  immediately and **batches/defers** the fsync — faster, may lose the commits acknowledged since the
  last flush on a power loss or OS crash, **never corrupts** (the on-disk image is always a valid older
  snapshot) — by the batched-durability rules of [validated-cow.md](validated-cow.md) §4 (§2.1).
  **`skip_fsync`** (§2.1) *skips* the fsync outright: the full speedup, but **DEV/TESTING ONLY**
  (durable across a process crash, not an OS crash). Production that cannot lose a commit uses the
  default `synchronous=on`, or `synchronous=off` with sessions that wait for the shared barrier
  (`commit_durability = local`, §2.11).

The `Transaction` surface + SQL `BEGIN`/`COMMIT`/`ROLLBACK` (with `READ ONLY`/`READ WRITE` and
failed-block poisoning) have landed; their semantics
are fixed in transactions.md so this doc stays the shape-of-the-API record.

### 2.3 Close

**`close()`** releases the handle. It **rolls back any open explicit transaction** (its
in-progress work is discarded) and does **not** itself start or commit one. Under autocommit,
every prior statement is already committed and durable (per `synchronous`, §2.2), so — unlike
the original surprising rule — `close` does **not** drop committed work; durability is never
hidden in a destructor (error-prone in the GC'd Go/TS cores), it is the explicit result of each
commit. `close` is idempotent.

Since [session.md §2.3](session.md), the open transaction a `close` rolls back is a **session's**
(`session.close()`); the `Database` handle's `close` ends no session's transaction behind its back.
**It never waits for the writer gate either:** while a session holds a write transaction open (an
explicit `BEGIN` / `update` block, or a TS `writeSession`), `db.close()` — like `attach`, `detach`,
and `compact` — fails **`55006 object_in_use`** without closing anything, so the host ends the
transaction and closes again. A blocking wait would deadlock the common case, a block open on the
very thread that calls `close`, and silently ending the block would discard its work. (Rust's
`close(self)` consumes the handle even when it refuses: the backing file is released only when the
last clone of the handle drops, so the session holding the block keeps it open until the block ends;
a host that wants to retry closes a clone.)

### 2.4 Prepare / execute / query

- **`prepare(sql) -> PreparedStatement`** (on `Database` and `Session`) parses the SQL once
  (errors like `42601` and the `54000` input-size limit surface here) and returns a **standalone
  value**: the parsed AST plus a plan-cache slot, holding **no session or database reference**.
  The preparing handle only supplies the parse; the statement outlives it. (Introspecting a
  statement's inferred parameter count before binding is deferred — the count is enforced at
  execute time via the `42601` count-mismatch check.)
- **`session.prepare_with_plan(sql, request) -> PreparedStatement`** attaches a
  [strict diagnostic plan request](plan-replay.md) to a single read SELECT.
  Parsing and request validation happen at prepare. Physical legality is
  checked under the current snapshot and bindings at planning. Reuse is
  scoped to the prepared handle. Ordinary preparation ignores all requests.
- **`handle.query_prepared(stmt, params) -> Rows`** runs a prepared (possibly mutating)
  statement over the one total seam and returns a cursor (a non-query statement yields a
  no-column `Rows` carrying its command tag). **`handle.execute_prepared(stmt, params)`** is the
  exec-side sibling: it runs the same seam, drains the cursor, and returns just the command tag
  (the affected-row count — Rust `u64`, TS `RunResult`; Go's `ExecPrepared` returns a `Result`).
  `params` is empty when the statement has no placeholders. The trio sits on **`Database`** (a
  fresh autocommit session per call), **`Session`** (the durable connection), and
  **`Transaction`** (inside the open block): the statement itself carries **no query methods** —
  the handle chosen at each call is what determines the session the run observes (privilege
  envelope, pinned snapshot, temp domain, transaction state), so one statement may be prepared
  once and run from many short-lived sessions. In Go the statement is also safe to share across
  **goroutines** (the cache slot is a lock-free atomic pointer); each goroutine still runs it on
  its own handle.
- One-shot convenience: `db.execute(sql, params)` (command tag) / `db.query(sql, params)` (cursor)
  are sugar for prepare-then-run (autocommit). The internal free function `execute(db, sql)` (zero
  parameters, kept for the conformance harnesses / white-box tests) drains the same `query` seam.
- **Routing.** A prepared statement may record whether its immutable syntax
  contains a write, including sequence mutation or data-modifying WITH.
  Recheck view bodies in the executing session against the visible catalog
  after every refresh. Never memoize a privilege decision, pin, budget or
  transaction state. An ad hoc query need not construct cache signatures.
  A scalar integer already supplied as an integer and within its declared
  range can be copied directly when binding. Preserve argument order,
  range errors and the caller's ownership of the input.

- **Plan cache.** A prepared query caches its **resolved plan** (not just the parsed AST) and
  reuses it across executes, so a repeated query skips planning entirely — the dominant
  cost of a trivial-plan / high-frequency lookup (planning is ~⅔ of a point lookup's latency and
  ~88% of its allocations). The cache entry carries the shared-core identity (so a relation-free
  plan cannot cross databases) plus an exact relation signature, in source order, of
  `(database identity, catalog generation, table name, estimator revision)`. Identity and
  revision are opaque equality tokens, not hashes; they clone with a snapshot, change transactionally,
  and are never persisted or exposed. Every successful statement that mutates rows advances each
  affected persistent relation once, so a relevant statistics/structure change forces re-planning
  even when the row count returns to its previous value. An unrelated table write remains a hit.
  Attachments contribute their own identity/generation/revision rather than borrowing `main`'s, and a
  different database or detach/reattach cannot falsely hit. Catalog generation is still scoped to its
  database, so unrelated DDL in that database is a safe conservative invalidation.

  Every execution runs its **custom plan** — the plan the estimator makes with the bound values
  ([estimator.md](estimator.md) §6.1). The first planning of a statement is a probe that records
  whether any estimator read touched a parameter's value. A **value-blind** statement (a primary-key
  or unique-key lookup, a statement whose parameters reach no statistics) caches that one plan and
  reuses it, as above; a binding with a NULL the probe assumed non-NULL is planned with its values
  without replacing it. A **parameter-sensitive** statement (an MCV-skewed column, a histogram range,
  a GIN tag after `ANALYZE`) caches its parameter types and signature and memoizes up to 8
  custom plans. Reuse requires an exact binding or a proof of equivalent planning observations
  ([estimator.md §6.1](estimator.md#61-parameter-sensitive-plans)). A memo hit equals fresh
  planning, and the memo is discarded with its entry. Unlike PostgreSQL, a sensitive statement never
  switches to a generic plan after some number of executions, and there is no `plan_cache_mode`.

  On a custom-plan miss the statement may reuse immutable, resolved
  columns, types and predicates under the same signature. It still
  rewrites the predicate and chooses among all legal access paths with
  the new values. Reusing resolution never fixes an index choice or
  carries a bound or estimate over from the last execution.

  Because a statement may be filled on one session and run on another, a hit also **re-checks the
  plan's relations against the executing session's temp domain** (`plan_touches_temp`): a plan cached
  where a bare name was persistent is never served on a session whose session-local temp table shadows
  that name. To keep working statistics and rolled-back DDL out of committed entries, the cache is
  **filled only from committed state**. A pre-existing committed entry may be consulted inside a
  transaction, but a changed working signature causes a miss and never replaces the committed slot;
  rollback therefore restores the old hit. A plan is cached only when reusing it is
  result/plan/estimate/cost-**identical** to a fresh
  plan — so a plan with an uncorrelated subquery (whose per-execution constant-fold bakes in one
  execution's params), a precompiled-regex node (whose one-shot compile-cost flag mutates during
  eval), an offset-less `timestamptz` string literal folded in the resolving session's zone (so the
  next session's zone would be ignored — [timezones.md](timezones.md) §9.3), or a temp / SRF /
  arbitrary derived relation is **never** cached and re-plans each execute.

  **Correlated index probes.** A prepared SELECT over persistent base tables can
  reuse its resolved plan when every subquery is an immutable correlated probe
  in the outer WHERE. Start with parameterless queries using [indexed existence
  joins](planner.md#333-indexed-existence-joins) or a scalar exact index count.
  Account for every subquery, including ones in other expressions. Exclude
  nested subqueries, hash builds and any other execution-local state. All the
  usual exclusions above still apply. Validate the signature and name resolution
  of each inner relation too, including the optional target of an indexed join.
  Only the plan is shared. Resolve stores against the executing snapshot, bind
  each outer row anew and retain no keys, results, cursors or meter state between
  executions. A cache hit must produce the same profile as fresh planning.

  **Single-use WITH.** A prepared, parameterless, read-only statement can also reuse its
  fully resolved plan when a single nonrecursive CTE expands as the only input of a
  SELECT and its expanded SELECT passes the base-relation cache checks above.
  Validate the signature of that expansion on the executing session at cursor open.
  Pin the chosen plan to the cursor across later invalidation or replacement. Populate
  the slot from committed state on the first pull. On a miss, when the sole
  CTE has exactly one direct use as the first FROM item, resolve the
  definition for metadata and optimize its expansion once at that use. A cached plan owns no buffers,
  aggregate state, mutable folds or execution settings. The cursor still uses the
  current snapshot, session limits and cancellation token. Other WITH statements,
  including parameter-sensitive queries, retain fresh planning.
  The routing was also unified to plan a scan-shaped query **once** (streaming and buffered were
  formerly two separate plans), which speeds the ad-hoc `query()`/`Session.query` path too. The
  behavior is result/cost/byte-neutral (planning is unmetered) — no on-disk format change, no
  conformance-corpus change. Concurrent fills (Go) are last-writer-wins: both candidates are
  correct for their key, so a statement bounced between a pinned reader and current sessions (or
  between two databases) merely re-plans, never misbehaves.
  - **Rust note:** the cached plan is held behind an `Rc` (the plan is `!Sync` via a regex `Cell`,
    so `Arc` buys nothing), which makes the Rust `PreparedStatement` `!Send` (it was `Send + Sync`).
    This is a non-regression in practice — the whole Rust query/cursor path is already thread-affine
    (`Engine`/`Session`/`Rows` hold `Rc`s) — but it *is* an observable capability change: a host that
    wants a prepared statement on another thread re-prepares there (a cheap re-parse). `Database`
    stays `Send + Sync` (it mints a session per thread). TS is single-threaded; in Go the statement
    is shareable across goroutines (above) — so this is the one place the cores' host-API
    auto-traits differ — recorded in [cores.md](cores.md). The Rust cache entry holds the core
    identity as a `Weak` (the weak count keeps the allocation address alive, so the pointer-equality
    identity check cannot alias a later database).

- **Prepared INSERT cache.** A `PreparedStatement` has separate, typed SELECT and INSERT cache
  slots rather than coercing DML metadata into the SELECT-plan type. Its parsed statement kind is
  immutable, so at most the slot appropriate to that kind can ever be populated. The initial DML
  eligibility is a top-level plain `INSERT ... VALUES` with one or more VALUES candidates and a
  persistent (main or attached) target. `ON CONFLICT`, writable-CTE wrappers, `INSERT ... SELECT`,
  temporary targets, and resolved structures containing an uncorrelated subquery or a
  precompiled-regex per-execution cost flag are re-resolved on every execution (a subquery planned
  with that execution's values, [estimator.md §6.1](estimator.md)). The last exclusion
  is the same mutable-plan-state rule as SELECT; a later slice may admit it by separating that state
  from the immutable entry.

  An INSERT entry contains only immutable resolution results: the normalized target scope/name,
  target-column mapping and stored column types, primary-key ordinals/types, resolved default and
  CHECK expression structure, resolved ordered index descriptors (including expression keys and
  partial predicates), FK/exclusion descriptors, collation identities, finalized parameter types,
  and the resolved RETURNING projection/metadata. It never contains bound parameter values,
  evaluated defaults, entropy/clock/sequence results, a session or transaction, a working root,
  store/pager/cursor objects, privileges or limits, pending rows/keys/index entries, a meter, or a
  mutation token. The entry is read-only after publication; Go publishes it through a lock-free
  atomic slot and concurrent correct fills are last-writer-wins.

  INSERT validity deliberately has its own schema signature, not SELECT's estimator signature. It
  is the exact tuple `(owning core identity, target database identity, target catalog generation,
  target relation name)`. A bare target additionally misses when the executing session's
  temp domain shadows that name; an explicit `main` target does not. An attached target contributes
  the attachment snapshot's identity/generation, so detach/reattach misses even when the replacement
  has the same schema. Relevant DDL, target drop/recreate, index/constraint changes, and collation
  catalog changes move the target catalog generation. Unrelated DDL in that same target database is
  a documented conservative miss; DDL in another database is not. A host collation-set replacement
  advances the shared plan epoch and clears both typed slots before either can be consulted.
  Successful row mutation advances only estimator revisions and therefore does **not** invalidate an
  INSERT entry.

  Every execution, including a hit, still re-runs failed-block/read-only admission, privilege and
  attachment-writability checks, lifetime/cost/cancellation gates, parameter count/type binding,
  temp-shadow validation, and collation-version writability. It creates a fresh meter and statement
  entropy/clock state, evaluates defaults/CHECKs/index expressions and predicates/RETURNING anew,
  reads current sequence and transaction state, and performs the unchanged two-phase validation and
  write order. A hit changes only unmetered resolution work, so results, structured errors, cost,
  abort points, tree shape, and file bytes are identical to a miss.

  The slot is filled only after a successful execution whose visible target signature exactly
  matches the committed-base signature. That includes the first INSERT in an explicit transaction
  which has performed row writes but no catalog DDL, so the remaining repeated INSERTs in that block
  can hit; row mutation does not move the schema signature. A valid committed entry may likewise be
  consulted inside a transaction when its signature still matches. A miss against working or
  rolled-back DDL never replaces that entry, so rollback restores the old hit without cache repair.

### 2.5 Concurrent sessions: parallel readers + a single writer

[Session bindings](session.md#61-typed-host-session-bindings) let independent extensions supply
typed host values when a session opens. Keys are private to their holders. The host combines
bindings in `SessionOptions`, and callbacks read them from their execution context. A key with a
lazy initializer can be used without configuring the session. A prepared statement always reads
the bindings of the session executing it. A cursor retains those bindings through its last row.

Use `db.Session(opts)` in Go and `db.session(opts)` in Rust. Rust also accepts options for a
pinned reader or eager writer using `read_session_with(opts)` and `write_session_with(opts)`.
In TypeScript use `await db.session(opts)` or `await db.readSession(opts)`. The [worker
adapter](ts-runtime.md#10-implemented-async-host-contract) decodes extension data during open.


> **Converged by [session.md §2.4](session.md).** The first design (P5.3b) made this a *separate*
> `SharedDb` handle minting `ReadHandle`/`WriteHandle`. Those fold into `Database` + `Session`: the
> `Database` of §2.1 **is** the shared core, and an additional `Session` **is** the per-caller
> concurrency handle. The shape below is the converged surface; `SharedDb`/`ReadHandle`/`WriteHandle`
> no longer exist as types.

`Database` (returned by `create`/`open`, §2.1) is **cheap to clone and safe to share across
threads** — it holds the committed-roots cell, the single-writer gate, and the live-reader watermark
(transactions.md §8/§10). Its **default session** (§2.4) is the simple, fast single-handle path.
For **concurrent readers running alongside a writer**, a host mints **additional sessions**:

(Go has no `ReadSession` / `WriteSession`: a `Session` with `Begin(ctx, TxOptions{AccessMode:
ReadOnly})` or `Begin(ctx, TxOptions{})` is each one, §11.8.)

- **`db.read_session_with(opts) -> Session`** opens a **READ ONLY** session: it pins the committed
  snapshot *now* and serves reads from that one stable, immutable version for its life — never
  blocked by, and never blocking, the writer. A write through it is `25006`. It registers in the
  live-reader set (transactions.md §8); **`session.close()`** (Go/TS — no destructor) / dropping it
  (Rust) deregisters, advancing the watermark. `db.oldest_live_txid()` reports the oldest version
  any open reader still pins.
- **`db.session(opts) -> Session`** opens a **READ WRITE** session on a writable database. It
  does **not** hold the writer gate idle (the unified lazy-gate rule, session.md §2.4): an autocommit
  write acquires the gate, applies, publishes at the next version (the §3 commit window), and
  releases it; an explicit `BEGIN` pins one snapshot and acquires the gate on its first write,
  holding it until `commit()`/`rollback()`. At most one writer holds the gate at a time — a second
  writer **blocks** until it releases (Rust/Go) or is **rejected `25001`** (TS, which cannot block
  its one thread). Statements run with full transaction semantics (read-your-writes, failed-block
  poisoning).

All three are the **same `Session` type** (session.md §2/§3) — they differ only in access mode and
in `opts` (the `SessionOptions` envelope). The default session and these additional sessions share
the one `Database`'s committed state.

**Per-core reality** (CLAUDE.md §2 — best experience per language): Rust and Go give true OS-thread
parallelism (reader threads run while a writer commits); TS gives snapshot **isolation** across
async interleavings (no shared-memory threads), with a second writer rejected `25001`. Concurrent
sessions work for both **in-memory and file-backed** databases (the file-backed case adds a
thread-safe pager + watermark-gated reclamation, session.md §2.4); the single-handle surface
(§2.1–§2.4) is unchanged and remains the default.

### 2.6 Compaction (`compact`)

The free list ([storage.md](storage.md) §6) lets jed reuse dead pages, and an ordinary commit
shortens a file whose top pages are free (trailing truncation, format.md *Trailing truncation*), but
dead pages below the top stay in the file, so a file that grew and then shrank logically stays near
its peak size. **`compact(name)`**
gives that space back: it rewrites one database as the garbage-free **from-scratch image** of its
committed snapshot ([../fileformat/format.md](../fileformat/format.md) *From-scratch image*) and
replaces the old storage with it. This is the SQLite `VACUUM` / PostgreSQL `VACUUM FULL` flavor:
one pass reclaims every dead page and lays the trees out contiguously. A host calls it explicitly;
the engine never compacts a file on its own, and SQL cannot reach it (like `attach`, it is a
host-API act — CLAUDE.md §13).

| core | spelling |
|---|---|
| Rust | `db.compact(name: &str) -> Result<()>` |
| Go | `db.Compact(name string) error` |
| TS | `db.compact(name: string): void` (internal core); `await db.compact(name)` on the public async API |

`name` is `main` or an attached database (attached-databases.md §4), matched **exactly** — a host-API
name is verbatim, never folded ([grammar.md §3](grammar.md)). Compaction
works on both backings: a file is rewritten as described below, and an in-memory database (or
in-memory attachment) swaps its `MemoryBlockStore` for the compact image, releasing its dead pages
from RAM and lowering `storage_bytes` (memory.md §8). A file's `storage_bytes` counts only live pages
(memory.md §8.7), so compacting a file shortens it but leaves the gauge unchanged.

**Preconditions, checked in this order (nothing is written when one fails):**

1. `name` must be `main` or a current attachment — otherwise `42704` (`temp` is session-local and
   is not a compaction target).
2. The database must be writable — a read-only handle (`main`) or a read-only attachment is
   `25006`.
3. The host must support replacing the database: the file hosts rename a temp file into place, the
   browser OPFS host copies the image over the database through a journal file it recovers from
   ([hosts.md](hosts.md) §5.1). An OPFS database compacts only through the async runtime, and one
   opened without a journal (the synchronous test entry points) is `0A000`.
4. Nothing else may be using the database (`55006 object_in_use`). Compaction **never waits**:
   - the handle's writer gate must be free (no session holds an open write transaction);
   - no reader may be pinned (the reader watermark is drained — no open read session, read-only
     transaction, or streaming cursor on this handle, transactions.md §8);
   - under the page service, compaction is the owner's: no client may hold the writer gate or pin a
     snapshot, and a page client's compaction is `55006` (locking.md §6). Connected clients reload the
     compacted image at their next transaction begin; for an encrypted database the reload also
     re-reads the key block and checks it against the DEK the client holds, so a rotation or
     conversion that happened meanwhile is a credential error, not `XX001`
     ([encryption.md](encryption.md) §8).
   A host that sees `55006` closes its cursors and sessions (or waits for its clients' transactions)
   and retries.

**What it does.** Holding the writer gate and the reader-watermark lock (so no reader can pin while
the storage is swapped), compaction serializes the committed snapshot at **`txid + 1`** into a fresh
image and installs it:

- **File:** the image is streamed page by page to the sibling temp file `<path>.jedtmp` (the same
  name `create` uses) and synced. **The temp file is made by this call and has the old file's
  permission bits before a byte of the image is written**: whatever is at the name is removed first,
  the file is created exclusively (so never through a symlink, and never by truncating a file whose
  owner and bits something else chose), and the bits are set on the empty file. An image is the whole
  database, in plaintext when a rekey decrypts, so it is never readable by more users than the file
  it replaces. `create` and a backup make their temp file the same way, with the platform's default
  bits for a new file. The old file handle is
  closed, the temp file is atomically renamed over the database path, and the directory is synced
  (the `create` recipe, §3). The pager then reopens the new file with a cold buffer pool of the
  same `cache_bytes` budget. `path` is resolved through symlinks first, so a symlinked database
  stays a symlink to the compacted file. The coordination bundle (`<path>.lock/`) is untouched, so
  ownership (`presence EX`) holds while the database inode is replaced (locking.md §3.1).
- **In-memory:** the image becomes a new `MemoryBlockStore`; the old store is released.

Afterwards the database's page count is exactly its from-scratch image size, its free list is empty,
the file is exactly `page_count × page_size` bytes (no preallocation slack), and its version (for
`main`, `db.version()`) has advanced by one. The rows, catalog, sequences, statistics, and every
later query's results **and cost** are unchanged: compaction renumbers pages but keeps every tree
node as it was, so the logical page accesses a query makes are the same. It does not repack
half-empty leaves. Prepared statements stay valid and replan lazily. Compaction is a host operation:
it is not metered and no session's cost or memory account is charged.

**Crash safety.** Until the rename, the old file is intact and is what a crash leaves; a crash may
also leave a stale `<path>.jedtmp`. **A writable open removes it** (the file beside the database's
real path), before it writes anything else; a read-only open, which writes nothing, leaves it, and
the next rewrite replaces it. Only the process that owns the file opens it this way, and only that
process rewrites it, so no rewrite is in progress when the temp file is removed. The removal is best
effort and becomes durable with the directory's next sync. It matters most after a crashed decrypt,
whose temp file is the database in plaintext beside a file that is still encrypted
([encrypted.md](../fileformat/encrypted.md) §12). After
the rename the new file is complete, and once the directory sync completes its entry is durable too
(with `skip_fsync`, only across a process crash — §2.1). A process that dies between the rename and
the directory sync leaves the new file in place but its entry unsynced, so the first durable commit
of the next opener syncs the directory before writing anything ([validated-cow.md](validated-cow.md)
§3); otherwise a power failure could revert the rename and lose that opener's commits. If the rename
itself fails, the old file is reopened and the handle carries on unchanged. If
reopening the new file fails, the handle is poisoned — later statements fail and the host must close
and reopen it, exactly as after a commit I/O failure (§3).

**Limits.** The rewrite needs free disk space for a second copy of the live data. File ownership
is not preserved (only the permission bits). With `locking = none`, excluding other processes is the
host's job, as for every other write; a hard-linked file (allowed only uncoordinated) keeps its other
names pointing at the old inode. A rewrite that keeps the page size is the only form today; changing
`page_size` during compaction is a possible follow-on.

### 2.7 Integrity check (`integrity_check`)

A host may check one database's storage on a live handle — page verification, tree shape, space
accounting, index ↔ table agreement, and optionally constraints — and get structured findings back,
SQLite's `PRAGMA integrity_check`. The call, its options, its report, and the cross-core finding
contract are in [integrity-check.md](integrity-check.md).

### 2.8 Database ↔ bytes (`serialize` / `deserialize`)

A host may export a database to a byte buffer and build a database from one — SQLite's
`sqlite3_serialize` / `sqlite3_deserialize`. The uses are shipping a prebuilt database (an app bundle,
a web page), persisting a browser's in-memory database wherever the host chooses, and per-test copies
of a fixture. Both are host-API acts: not metered, not reachable from SQL.

| | Rust | Go | TS (core) | TS (async, Node and browser) |
|---|---|---|---|---|
| export | `db.serialize(name) -> Result<Vec<u8>>` | `db.Serialize(name) ([]byte, error)` | `db.serialize(name): Uint8Array` | `await db.serialize(name)` |
| import | `Database::deserialize(&bytes, DeserializeOptions)` | `Deserialize(data, DeserializeOptions)` | `Database.deserialize(bytes, options?)` | `await deserializeDatabase(bytes, options?)` |

**Export.** `serialize(name)` returns the from-scratch image (format.md) of database `name` — `main`
or an attachment, matched exactly — at its page size, with its **committed version** as the txid in
both meta slots. It is the image compaction would write (§2.6), except that compaction writes the
next version: it holds no free or orphan pages, its free list is empty, and it is byte-identical in
every core for the same committed state (the golden fixtures pin the serializer). It is also a valid
database file: a host may write it to disk and `open` it. The export pins the committed snapshot as a
read session does (its pages are protected from reuse while it reads them) and never takes the writer
gate, so it never waits: commits proceed meanwhile and are not included, and an open transaction's
uncommitted changes never are. Under the page service it pins as any reader does, on owner and page
client alike; a file attachment under the page service is exported through its own handle. Errors:
`42704` for a name that is not attached, and for `temp` (a session's temp domain is not a database
that can be exported); `0A000` for an encrypted database, because the image would be plaintext. An
encrypted export (the image sealed under the database's own keys, loadable with its credential) is a
follow-on.

**Import.** `deserialize(bytes, options)` builds a new **in-memory** database whose byte store
(hosts.md, `MemoryBlockStore`) starts as a copy of `bytes` — the caller keeps its buffer, and later
changes to it are not seen. Any image a file-backed open accepts is accepted: an export, or the raw
bytes of a database file, including its free pages, preallocated tail, and two meta generations. It
is opened through the same path as a file (validated-cow.md §3): the newer valid meta slot whose
commit validates, the persisted free list, the image's own page size. The handle's version is the
image's txid, so a round trip preserves `version()`. Commits then write into the in-memory store as
for any in-memory database (§2.1.1); nothing is persisted, and the host serializes again to get the
changed state back. `options` carries the handle's `environment` (the image's collation references
resolve against it, environment.md) and `max_storage_bytes` (memory.md §8, measured as for any
in-memory database); the page size, contents, and version come from the image. Errors: `XX001` for
bytes that are not a valid image; `55000` for an encrypted image (an in-memory database cannot be
encrypted, encryption.md §5). Rows, plans, and costs over the result equal those over the source.

**TypeScript worker transport.** The async API carries the image in one worker message each way. The
import's bytes count against `runtime.maxQueuedBytes`, as `unicodeData` does; an export larger than
`runtime.maxResultBytes` fails `RESULT_TOO_LARGE` (ts-runtime.md §10), and its buffer is transferred,
not copied. A host with larger databases raises those limits; a chunked transfer is a follow-on.

### 2.9 Change notifications (`data_version` / commit hook)

A host may ask whether anything committed since it last looked — `data_version(database)`, the
database's newest visible `txid`, SQLite's `PRAGMA data_version` — and install one post-commit hook
that receives each commit's database, `txid` and changed tables, SQLite's commit hook (after the
commit, never a veto). Both cover other processes' commits through the page service. The contract is
in [change-notifications.md](change-notifications.md).

### 2.10 Online backup (`backup`)

A host may copy a live database into a new file: **`backup(destination, form)`** (named 2026-12-29).
`form` is `page_identical` or `compacted`. The mechanism, what each form holds and the rules the copy
follows are in [page-service.md](page-service.md) §9 and
[spec/pageservice/README.md](../pageservice/README.md) §6.6; this section is the host call.

| core | spelling |
|---|---|
| Rust | `db.backup(destination: impl AsRef<Path>, form: BackupForm) -> Result<()>`; `BackupForm::PageIdentical`, `BackupForm::Compacted` |
| Go | `db.Backup(ctx, destination string, form BackupForm) error`; `BackupPageIdentical`, `BackupCompacted` |
| TS | `db.backup(destination: string, form: BackupForm): void` (internal core); `await db.backup(destination, form)` on the Node async API; `BackupForm` is `"page_identical" \| "compacted"` |

- **The form is named in every call.** The host API has no default form
  ([operational-durability.md](operational-durability.md) §8). Rust's `BackupForm` has no `Default`;
  Go's zero `BackupForm` is not a form; a value that is neither form is `22023` (Go, TS).
- **Which form.** The page-identical copy keeps the source's page numbering and `txid`, so it is the
  form that can seed a replica. The compacted copy is the from-scratch image at `txid + 1`: the
  smallest file, the one compaction (§2.6) would leave, and the only form an in-memory database has.
- **It is a reader.** The call pins the committed snapshot as a read session does and never takes the
  writer gate, so it never waits: commits proceed meanwhile and are not in the copy, and an open
  transaction's uncommitted changes never are. While it runs its pin holds back the reuse of freed
  pages and makes compaction fail `55006`, as any reader's does. It changes nothing in the source and
  works on a read-only handle.
- **Any role.** An owner, a page client (a remote one included, §2.1) and a handle outside the page
  service all back up the same way and write the same bytes.
- **The destination** is a path on this process's file system and must not exist (`58P02`, as
  `create`). The copy is written to `<destination>.jedtmp`, synced (unless the handle skips fsync),
  renamed into place, and the directory synced; a failure removes the temp file and leaves no
  destination. The temp file is made as `create`'s is (§2.6). The result is an ordinary database
  file, opened with `open`.
- **`main` only.** Attachments are not copied, and the call takes no database name; backing up a
  file attachment is a follow-on.
- **Encrypted databases** are copied encrypted, under the same data key and credential
  ([encrypted.md](../fileformat/encrypted.md) §13).
- **A host act**: not metered, no session's cost or memory account is charged, and SQL cannot reach it
  (CLAUDE.md §13).

Errors: `58P02` when the destination exists; `0A000` for a page-identical backup of an in-memory
database, and on a host with no file system to write to (the browser; an OPFS destination is a
follow-on); `22023` for a value that is not a form; `XX001` when a copied page fails its CRC-32 or
the reachable pages do not match the snapshot's live count; `08006` when the handle's role changes
during a page client's backup; `58030` for an I/O failure. Nothing is left at the destination after
an error.

Go's `Backup` takes a context first and checks it before starting (§11.8). On the TypeScript async
API the call runs in the execution worker, which does nothing else until it returns
([ts-runtime.md](ts-runtime.md) §11.1); it has no cancellation.

For the same committed history, each form is byte-identical in every core (for an encrypted
database, up to the fresh salts a compacted copy's reseal draws). The CLI command is `jed backup`
([cli.md](cli.md) §3.3).

### 2.11 Durable acknowledgement (`durable_version` / `wait_durable` / `flush`)

A `synchronous = off` handle batches its barriers (§2.2), so a commit that has returned may not be
durable yet. These let a host learn when it is, and so run many concurrent committers over one
barrier (group commit). The rules are [validated-cow.md](validated-cow.md) §4.2.

- **`commit_durability`**, a session setting ([session.md](session.md) §3): `visible` (the default)
  or `local`. A `local` session's commit returns only once it is durable in its own file. It commits
  as a relaxed commit does, releases the writer gate, then waits for a barrier it shares with the
  other waiting commits. Every commit the session makes waits: an autocommit statement, `COMMIT`,
  a closure `update`, and the host operations that commit. Under `synchronous = on`, and in an
  in-memory database, every commit already meets `local` and the setting changes nothing.
- **`durable_version(database) -> u64`**: the `txid` of the newest commit to `database` known durable
  in its file, beside `data_version` (§2.9). It is at most `data_version`, and `0` from an open
  until the handle's first barrier. An in-memory database reports its committed `txid`. `temp` and a name that is not attached are `42704`.
- **`wait_durable(database, txid)`**: wait until `durable_version(database) >= txid`, with the
  host's timeout or cancellation. It reports whether the floor was reached before that. A `txid`
  above the database's committed `txid` is `22023`. On a read-only handle, whose floor never
  moves, a `txid` above the floor is `25006`.
- **`flush(database)`**: make every commit to `database` durable now, including a page client's
  that this handle's sessions have not read yet. Afterwards `durable_version` is at least the
  committed `txid` the caller could see before the call. With nothing pending it runs a barrier
  only when the handle has run none since its open. A no-op in memory and on a read-only handle,
  whose floor never moves.

A wait or commit whose flush fails reports `58030`; the storage is then revoked until the database
is reopened. For a `local` commit that means the commit **was published and may not have
survived**, which is different from every other commit failure, where nothing was committed.

A `local` commit's wait has no timeout and is not cancellable: it is bounded by one barrier, as
the barrier inside a `synchronous = on` commit is.

On a page client these calls are `0A000` until the owner sends floor notices (validated-cow.md
§4.2).

| | Rust | Go | TS (synchronous core) |
|---|---|---|---|
| setting | `SessionOptions { commit_durability: CommitDurability::Local, .. }`, `session.set_commit_durability(..)` | `SessionOptions{CommitDurability: jed.CommitLocal}`, `session.SetCommitDurability(..)` | `{ commitDurability: "local" }`, `session.commitDurability = "local"` |
| probe | `db.durable_version("main")? -> u64` | `db.DurableVersion("main") (uint64, error)` | `db.durableVersion("main"): bigint` |
| wait | `db.wait_durable("main", txid, timeout: Option<Duration>)? -> bool` | `db.WaitDurable(ctx, "main", txid) error` (the context's error when it ends first) | `db.waitDurable("main", txid): boolean` |
| flush | `db.flush("main")?` | `db.Flush(ctx, "main") error` | `db.flush("main")` |

Not built yet, from [operational-durability.md](operational-durability.md) §5–§6: a commit that
reports its own `txid` (a host reads `data_version` after its commit, which is at or above it), a
hook event per floor advance, the begin option that flushes under the writer gate, and page
clients.

## 3. Persistence & durability

The on-disk model is the **page-backed copy-on-write B-tree** with **incremental commit**
([../fileformat/format.md](../fileformat/format.md), [storage.md](storage.md) §4): a commit
writes only the **dirty pages** a mutation introduced — the copy-on-write path from the changed
leaves up to the root, plus the catalog pages the change touched (the whole chain through v55; from
v56 the dirty nodes of the catalog tree, [catalog-tree.md](catalog-tree.md)) — and publishes the new root by
writing the **alternate meta slot** (`txid & 1`). The whole-image serializer survives only as
`create`'s initial from-scratch write and the golden generator; it is no longer the commit path.

Unchanged writable commits do not advance `txid`/`version` or issue database writes/barriers
(transactions.md §2.1). These accessors report main's generation, not a version of the entire
attachment set: attachment-only commits can change attached roots while main's generation stays
unchanged. Each attachment, durable or in-memory, advances its own recorded txid when it changes.

The recipe below is the **`synchronous=on`** durable-commit path (§2.2, transactions.md §9): it
fires at **every** durable commit — each autocommit write statement and each explicit `COMMIT`
alike. Under `synchronous=off` the commit is visible immediately and the `fsync` is **batched /
deferred** (still all-or-nothing when it does run): step 4's barrier is left to the next flush, and the
meta goes to the slot that does not hold the newest durable meta ([validated-cow.md](validated-cow.md)
§4). Because a commit writes only dirty pages, an
autocommit write touches a handful of pages, not the whole file — explicit `BEGIN…COMMIT` still
batches many statements into one commit.

**Crash-safe commit recipe** (identical across cores):

1. Write dirty tree, catalog, overflow, and free-list pages to their final locations.
2. Write any manifest overflow pages; small manifests fit inline in the existing meta page.
3. Write the alternate meta slot — the one not holding the newest durable meta, which under
   `synchronous=on` is slot `txid & 1` — containing the new root and the manifest of expected page
   identities.
4. Execute one durable `sync`, then publish the committed snapshot and acknowledge success.

On open, validate the newest meta's complete manifest and dirty-page contents before adopting
its root; an incomplete candidate falls back to the preceding valid generation. Adopted recovery
or foreign-process generations are stabilized before further writes. Growth can add an amortized
allocation barrier. A write/sync failure poisons the storage handle: close and reopen to determine
the committed outcome before continuing. The same rule applies to attachments and uncoordinated
file handles. A serialization/size error before storage work leaves the handle usable after
discarding the failed transaction; it does not require reopen. [Validated COW](validated-cow.md) specifies the recovery/reuse proof and the v33
format break. Corruption of an acknowledged dependency can also cause recovery to select the
preceding snapshot, because it cannot be distinguished from incomplete persistence.

`create` writes its initial empty image from scratch (with `txid` starting at 1), filling **both**
meta slots; every commit thereafter is incremental and alternates the slot.

## 4. Rows and result types

`Rows` iterates over the query's rows **one at a time** and exposes the column names and the
accrued `cost`. The cursor is the seam that keeps the API from hardening a full-residency
assumption (the [storage.md](storage.md) §1 binding rule): the caller-visible contract (yield
row, then row, then column metadata) is exactly what a pull/streaming executor satisfies — so
streaming lands *behind* the cursor without changing any caller. The **true streaming cursor**
is specified in [streaming.md](streaming.md) and landing in slices: `Rows` is a **pull source**
(`Cursor`) where the non-blocking single-table pipeline streams row-at-a-time and the blocking
operators buffer-then-stream their output. **Landed (S3 + S4, all three cores):** a `query()` →
`Rows` over the single-table no-blocking-operator read (the PK-ordered / LIMIT-short-circuit
shape) is a lazy `Streaming` cursor — scan → resolve → `WHERE` → project, one row per `next`
(S3); and a **blocking** read (a non-PK `ORDER BY`, `DISTINCT`, aggregate / `GROUP BY`, window,
or a join) is a lazy `Buffered` cursor (S4) that **buffers its input** (on the first pull) but
**yields the output one row at a time** — bounding peak *output* memory and letting a caller's
early exit skip the projection of the rows it never pulls. Both pull over a pinned snapshot. Two
contract notes that come with them: the cursor **pins its read snapshot for its life**
(PG-faithful — [streaming.md §5](streaming.md), [transactions.md §5/§8](transactions.md)), so it
must be drained or `close`d to release; and `cost` is **final only after the cursor is fully
drained** (it accrues as rows are pulled — [streaming.md §6](streaming.md)). A mid-drain error (a
`54P01` cost abort, a `57014` cancellation, an arithmetic trap) surfaces during iteration — Rust's
`Rows` yields each row as a `Result` and the error is its `Err` item ([streaming.md](streaming.md)),
Go sets `Rows.Err()`, TS throws out of the iterator; this is so even for the `Buffered` cursor, whose blocking part runs on the first pull
(not at `query()`). The exec-side `execute` / `run` / `Exec` **drains this same lazy cursor** for its
command tag (so a mid-drain streaming error surfaces to the exec caller too, and every `# cost:` value
is unchanged — the lazy cursor's only contract is identical rows + total cost under full drain). A
top-level set-operation / pure-query `WITH` read now streams too (a lazy **deferred** cursor,
[streaming.md §7](streaming.md) S6: it defers the whole run to the first pull and yields the result one
row at a time); and a **prepared** query streams identically to an ad-hoc one — `prepare` + `query_prepared`
routes the prepared AST through the same lazy lanes ([streaming.md §7](streaming.md) S8), so a prepared
`SELECT` pulls row-at-a-time, pins its snapshot, and gets the early-exit win. The internally-streamed
*operators* landed earlier
([spill.md](spill.md)): the `ORDER BY` external merge sort + its streaming single-table feed are
in, with the spilling hash aggregate / `DISTINCT` / hash JOIN as deferred follow-ons (CLAUDE.md
§9, Phase 6).

A statement result carries `cost` and the **affected-row count**: an INSERT, UPDATE, or
DELETE without RETURNING reports how many rows it touched — PostgreSQL's command-tag count
(`UPDATE 3`). A DML statement that matched nothing reports **0**; DDL and transaction
control report **no count** (Rust `Option<i64>` `None` / Go `HasRowsAffected == false` /
TS `null`) — mirroring PG, whose DDL tags carry no row count. `CREATE TABLE … AS` reports the
rows it filled the table with (PostgreSQL's `SELECT n` tag), and no count under `WITH NO DATA` or
when `IF NOT EXISTS` skips it ([create-table-as.md](create-table-as.md) §3). DML *with* RETURNING is a
query result; its count is the result's row length. A query result carries `column_names`,
the materialized `rows`, and `cost`.

### Native execution statistics

Every native query cursor exposes a snapshot via Go `Rows.Stats()`, Rust
`Rows::stats()`, or TypeScript `rows.stats`. `actual_cost` is the cursor's existing
deterministic meter reading. `actual_rows` counts successful row deliveries, including
RETURNING rows. Affected rows stay on the command tag. `complete` means the caller
observed clean exhaustion. Early close and terminal iteration errors leave it false,
including on subsequent pulls. Reading the snapshot never pulls or retains result rows,
releases a pin, or spends budget. It remains available after close.

Set the session option `capture_plan` (default false) for a structured plan on read
cursors. Each node carries depth, node, detail, estimated rows and cumulative estimated
cost in [EXPLAIN](explain.md) preorder. The first node gives the statement estimates.
The plan is empty when disabled or when the execution path has no captured plan,
including materialized commands. Treat plan details as sensitive like EXPLAIN output.
For supported root SELECTs, `plan_choices` supplies a complete
[request](plan-replay.md) describing the chosen access paths and join order
and methods. It is empty when unavailable. Execution never needs capture enabled
to enforce a request.
Capture uses the selected plan and bound inputs. For a SELECT it precedes
subquery folding. Deferred WITH and set operations supply their plans on the first
pull, after binding. An expanded CTE can have only metadata at the definition.
Its definition has zero estimated rows and work in native capture. Its physical
producer appears at the reference. A prepared statement may reuse the estimate
snapshot under the [same input and binding checks](estimator.md#61-parameter-sensitive-plans)
that justify its estimates. Capture can require a stricter binding match than
the selected plan. Extra reads for display must not narrow physical plan reuse.
It must preserve prepared reuse, specialization, vectorization, early exit, cancellation,
errors and all resource limits. At clean EOF each node supplies its inclusive
actual cost using the [ANALYZE attribution rules](explain.md#3-analyze-and-actual-attribution).
The root equals the cursor meter total. Each node also reports
[actual cardinalities](explain.md#31-actual-cardinalities) as signed 64-bit
counts. These include output and input rows, rows removed, loops and hash
build and probe rows. An unavailable count is −1. Before EOF or on failure,
node costs are zero and all node counts are −1. The cursor totals remain
available throughout.
Never modify a previously returned snapshot or a cached plan to publish actuals.
The plan and returned snapshots are host metadata, independent of result buffering.

TypeScript worker cursors count rows delivered to the application. Their cost is the
latest worker reading, which can include prefetched rows. The optional plan travels
with cursor metadata or the first deferred batch. Final actuals travel at EOF. Omit it if it would
exceed the transport byte budget. Never change batching or reject a query for it.

### Native execution paths

Set the independent session option `capture_paths` (default false) to collect
physical execution diagnostics. It works alone or alongside `capture_plan`.
After clean exhaustion, `ExecutionStats.paths` contains one `ExecutionPath`
per observed path, aggregated across this execution only. Disabled, unsupported,
incomplete and failed executions return an empty sequence. Preserve the snapshot
after close, across subsequent prepared executions and on detached worker results.
Worker transport may omit oversized metadata under the same rules as plans.

Each entry has a stable `path` label and nonnegative 64-bit `calls` (visits to
that kernel or dispatch boundary). Three additional signed 64-bit counters
use −1 for unavailable observations, including partial coverage within one
label. `rows` counts inputs actually processed there. `materialized_rows`
counts row tuples constructed there, including scratch rows, excluding borrowed
columns and final host delivery. `decoded_bytes` counts encoded payload bytes
consumed by a measured decoder, excluding headers, padding, cache reads
and repeated use of decoded values. Report zero only when known. No extra
decode, sizing walk, page fetch or replay is allowed for diagnostics.

Use the finite [path vocabulary](execution-paths.json). A row can pass through
multiple stages. Never add stage totals to infer statement cardinality or I/O.
Record actual dispatch, including mixed kernels and fallback to row processing.
Count work done by discarded attempts if observed, even when speculative cost
charges roll back. Keep storage bounded by the vocabulary, independent of row
count and plan size. No per-row event log, SQL text, values or host timings.
Prefer local batch counts and one merge per window or operator.

| Label family | Observation |
|---|---|
| `scan/*` | Access or delivery mechanism, including point, range, secondary index, covering index, metadata, streaming, column and row scans. |
| `filter/*`, `project/*`, `aggregate/*`, `group/*` | Consumer dispatch. `packed` operates on packed windows, `typed` uses typed batches, `column` reads columns directly and `row` uses the row evaluator. Fused kernels may report only the enclosing consumer. |
| `join/*` | Actual hash, index, nested or fused aggregate join. Where reported, rows count outer or probe inputs. |
| `sort/*` | Bounded top-k or full sorting. |
| `decode/integer` | Integer windows consumed by instrumented decoders. Shared lanes count once. Column slots count separately when reading multiple columns. |
| `fallback/*` | The named stage declined a specialization or handed off its remaining input. A generic path chosen directly need not emit a fallback. |

The sequence follows first observation order. A visit can represent a window,
a leaf or an operator invocation. Do not infer execution order or compare
call granularity across implementations. Known counts saturate at the signed
64-bit maximum. Coverage is local to observed sites.
An absent entry gives no count for that mechanism. In particular the integer
decoder does not measure bytes for text, array or spill processing.

These are implementation diagnostics like a CPU profile. Physical kernels and
their counters can differ across builds and cores. The instrumentation is
write-only during execution. It must never influence planning, prepared reuse,
kernel eligibility, cancellation, spill, charging, logical profiles or SQL
results. Keep EXPLAIN output and plan replay independent of it.

## 5. Parameters (`$N`)

A bind parameter is `$` followed by a 1-based decimal index (`$1`, `$2`, …; grammar.md §5,
[../grammar/grammar.ebnf](../grammar/grammar.ebnf)), at most `$65535` (`MAX_PARAM_INDEX`,
PostgreSQL's wire-protocol limit on the parameters of one statement; a larger index is `42601` at
the lexer — the parameter table is sized by the largest index a statement names, so the bound is a
§13 resource gate, [cost.md §7g](cost.md)). Parameters are an **API construct**:
the corpus binds them through the `# params:` directive ([conformance.md](conformance.md) §1.2),
and the parser accepts `$N` anywhere a
primary expression is accepted and as an `INSERT` value slot. DDL takes none (`42601`), except the
query of a `CREATE TABLE … AS`, which binds them as the query would
([create-table-as.md](create-table-as.md) §1).

**Typing is by context, statically, before execution.** The engine has a strict static type
system (CLAUDE.md §4); a parameter has no intrinsic type, so it adopts one from its context
— the other operand of a comparison/arithmetic, the target column of an `INSERT`/`UPDATE
SET`, or a `CAST` target. In `INSERT … SELECT`, a bare `$N` select item takes its target column's
type wherever a string literal there would ([grammar.md](grammar.md) §24), so `INSERT INTO s (u)
SELECT $1 FROM t` types `$1` as `u`'s type; noted before the query is planned, a use elsewhere
(`WHERE k = $1`) unifies with it. Inference spans every part of a statement: in a `WITH` whose parts are
data-modifying, every part is typed before any runs, then bound once ([writable-cte.md](writable-cte.md)
§3). The cast-target case covers **both** spellings — `CAST($1 AS int)`
and the postfix `$1 :: int` ([grammar.md](grammar.md) §37) — so `$1 :: int` types `$1` as int
and `$1 :: numeric(10,2)` types it decimal and re-scales the bound value to `(10,2)`. A bare
parameter in a `CASE` result arm or a `COALESCE`/`GREATEST`/`LEAST` argument adopts the
expression's unified result type when it is a scalar or an enum ([enum.md](enum.md) §2); a `NULLIF` operand adopts its sibling's type, as an `=`
operand does. A bare parameter as a scalar-function argument adopts
the family the function declares for that slot, chosen among its overloads by
[functions.md](functions.md) §9.1: `translate($1, 'a', 'b')` and `length($1)` type `$1` text,
`left($1, $2)` types `$2` i64, and an overload set that cannot decide (`abs($1)`, `round($1, 2)`)
is `42725 ambiguous_function`, so the caller writes a cast. A polymorphic slot takes the type the
other arguments fix (`array_append($1, x)` types `$1` as the array of `x`'s type), and a host
function's slot its declared type. Once an occurrence earlier in resolution order has typed a
parameter, a later function argument `$N` has that type rather than being unknown: `SELECT $1::i64,
abs($1)` calls `abs(i64)` (functions.md §9.1 gives the order). A parameter operand of `LIKE`/`ILIKE`
or a regex match (`~`, `~*`, `!~`, `!~*`) adopts `text`, the only operand type those operators
declare, so `'x%' LIKE $1` and `$1 LIKE $2` bind text. The pattern or escape of a `LIKE … ESCAPE`
is a `like_escape(text, text)` argument ([grammar.md](grammar.md) §22), so a parameter there is
`text` by the function rule. A parameter with **no derivable type** (e.g. a bare
`SELECT $1`, or a gap in `$1..$N`) is `42P18 indeterminate_datatype`. Conflicting inferences for
the same index (`i16` here, `text` there) are `42804 datatype_mismatch`. Repeated scalar
integer constraints bind at their widest width, while each occurrence retains its local
expression type. A parameter operand beside an integer literal takes the literal's PostgreSQL type
(`$1 = 5` and `$1 + 1` type `$1` `i32`; `$1 < 5000000000` `i64`), beside a decimal literal
`decimal` ([types.md](types.md) §6). Two parameters, or a parameter beside a string literal, with
no anchoring type (`$1 = $2`) default the parameter to `i64` (a documented divergence: PostgreSQL
resolves `unknown = unknown` as `text = text`).

**Container-typed parameters.** A parameter's type may be an array, a range, or a named composite
type, not only a scalar. PostgreSQL's rule carries over: an untyped operand facing a container
takes the container's own type. So:

- A bare `$N` operand of a binary operator whose other operand is an array, range, or named
  composite takes that same type: the comparisons (`=`, `<>`, `<`, `<=`, `>`, `>=`, `IS [NOT]
  DISTINCT FROM`), the containment, overlap, and positional operators (`@>`, `<@`, `&&`, `<<`, `>>`,
  `&<`, `&>`, `-|-`), the range set operators (`+`, `-`, `*`), and `||`. So `tags @> $1` types `$1`
  `text[]`, `during && $1` and `during @> $1` type it the range, `arr || $1` the array, and
  `addr = $1` the composite. An element on the other side needs a cast (`during @> $1::i32`,
  `arr || $1::i32`), as in PostgreSQL.
- `x op ANY ($N)` / `ALL ($N)` types `$N` as the array of `x`'s type, so `id = ANY($1)` binds a
  list of ids. (`$N = ANY(arr)` already takes the element type.)
- A cast to a container type, `CAST($1 AS i32[])` or `$1::i32range`, types `$1` as that type.
- An `INSERT … VALUES` slot, a bare `INSERT … SELECT` item, an `UPDATE … SET`, or an `ON CONFLICT …
  DO UPDATE SET` assigned to a container column types the parameter as the column's type.

An anonymous record (a `ROW(…)` expression) does not type a parameter (`42P18`; PostgreSQL types it
`record` and then cannot read a text value into it). Neither does a polymorphic function slot that no
other argument fixes: `array_length($1, 1)` is `42804`, as in PostgreSQL (functions.md §9.1).

**Binding is two-phase / all-or-nothing**, like `INSERT`/`UPDATE`: every supplied value is
coerced to its inferred type up front (out-of-range → `22003`, wrong family → `42804`, NULL
into a NOT NULL target → `23502`, bad `bytea`/`uuid` text → `22P02`) **before any row is
touched**, so a bad binding fails deterministically with no partial work. A supplied **text**
value is first checked as PostgreSQL checks a text-format parameter's encoding: it must be valid
UTF-8 without a NUL byte ([types.md §11](types.md)), else `22021` naming the first bad sequence
(`invalid byte sequence for encoding "UTF8": 0xff`), so no such value is ever compared, stored, or
rendered. (A `&str` / JS string cannot carry an invalid sequence, so there the check is the NUL; a
Go `string` is checked whole.) The values are checked **one parameter at a time, in order** (`$1`,
then `$2`, …), as PostgreSQL's bind step reads them: each parameter's text encoding (at any depth of
an array, range or composite), then the input of a `json`, `jsonb` or `jsonpath` value in it, then
its coercion to the parameter's type, before the next parameter is looked at. So with several bad
values the error is the first parameter's, whatever its kind, and a later parameter's bad encoding
is not reported ahead of an earlier parameter's bad value. Supplying the
wrong number of values is `42601` (a malformed invocation — PG's `08P01` is wire-protocol
only and the engine has no wire protocol).

**Checked array construction** ([array.md §4](array.md)). Hosts can build
an array with explicit dimensions, lower bounds and flat row-major elements.

| Core | Constructor |
|---|---|
| Go | `(jed.ArrayVal{Dims: dims, Lbounds: lbs, Elements: values}).Value()` returns `(jed.Value, error)` |
| Rust | `jed::ArrayVal::try_new(dims, lbs, values)` returns a result to wrap in `Value::Array` |
| TypeScript | `arrayValueWithShape(dims, lbs, values)` returns a `Value` or throws an `EngineError` |

The caller supplies one lower bound for every dimension and three empty
sequences for an empty array. As with other value constructors, treat any
shared inputs as immutable after construction. Invalid shapes raise `2202E`
and rank, size or subscript limits raise `54000`. The one-dimensional helpers
still use lower bound one and collapse zero elements to the empty array.

A container parameter accepts the matching host value or its text form. An array value has each
element coerced to the element type, keeping its shape; a range value has each bound coerced to the
element type and is then canonicalized exactly as a range constructor's result is (a discrete
`[1,3]` binds as `[1,4)`; crossed bounds are `22000`); a composite value must have the type's field
count and has each field coerced (`42804` otherwise). A text value is read by the type's input
function, as a string literal assigned to that type is (`'{1,2}'`, `'[1,5)'`, `'(1,x)'`; malformed
input is `22P02`). Any other value is `42804`.

A `json`, `jsonb` or `jsonpath` parameter accepts the matching host value or its text form, and
either is read through the type's input as a string literal assigned to that type is: `json_in`
checks a `json` value's text (`22P02`), `jsonb_in` builds a `jsonb` value from text, and
`jsonpath_in` compiles a `jsonpath` value or text and keeps its canonical text (`42601` for a
malformed path, [jsonpath.md](jsonpath.md) §1). So no malformed `json` and no non-canonical
`jsonpath` is ever evaluated or stored.

**Plans see the values.** Types never depend on values, but the plan does: each execution is planned
as if its bound values were literals of their parameters' types ([estimator.md](estimator.md) §6.1),
so statistics reach a parameterized query exactly as they reach the literal one. `EXPLAIN` given
values shows that plan (a `$N` still renders symbolically); without values it shows the plan with
the values unknown.

## 6. Idiomatic mapping

The TS column below describes the synchronous core used by the harness. Applications import the
[async API](ts-api.md#4-the-surface) from `jed-ts` or `jed-ts/browser`. Both expose `Database`,
`Session` and `Transaction` as `Queryable` handles, with `PreparedStatement` and `Rows<T>`
owned by their originating handle. The [worker contract](ts-runtime.md#10-implemented-async-host-contract)
specifies lifetimes, limits and delivery.

| Concept / op | Rust | Go | TS |
|---|---|---|---|
| create file | `Database::create(path, CreateOptions) -> Result<Database>` | `Create(path, CreateOptions) (*Database, error)` | `createDatabase(path, opts?): Database` |
| create in-memory | `Database::create_memory(MemoryOptions) -> Result<Database>` | `CreateMemory(MemoryOptions) (*Database, error)` | `createMemoryDatabase(opts?): Database` |
| open file | `Database::open(path) -> Result<Database>` | `Open(path, OpenOptions{}) (*Database, error)` | `openDatabase(path): Database` |
| open file with options | `Database::open_with_options(path, OpenOptions) -> Result<Database>` | `Open(path, OpenOptions) (*Database, error)` | `openDatabase(path, OpenOptions): Database` |
| infallible in-memory (test/host helper) | `fn mem_db()` wrapping `create_memory` | `memDB()` wrapping `CreateMemory` | `memDb()` wrapping `createMemoryDatabase` |
| commit (current tx) | `db.commit() -> Result<()>` | — (end the `Transaction`, §11.8) | `commit(db): void` |
| rollback (current tx) | `db.rollback() -> Result<()>` | — (end the `Transaction`, §11.8) | `rollback(db): void` |
| begin | `db.begin(writable) -> Result<Transaction>` | `db.Begin(ctx, TxOptions) (*Transaction, error)` (also on `Session`) | `begin(db, writable): Transaction` |
| view / update (closures) | `db.view(\|tx\| …)` / `db.update(\|tx\| …)` | `db.BeginFunc(ctx, TxOptions{AccessMode: ReadOnly}, fn)` / `db.BeginFunc(ctx, TxOptions{}, fn)` | `view(db, fn)` / `update(db, fn)` |
| tx commit / rollback | `tx.commit()` / `tx.rollback()` | `tx.Commit(ctx) error` / `tx.Rollback(ctx) error` | `tx.commit()` / `tx.rollback()` |
| close | `db.close()` + `Drop` | `db.Close() error` | `close(db): void` |
| prepare | `db.prepare(sql) -> Result<PreparedStatement>` | `db.Prepare(sql) (*PreparedStatement, error)` | `db.prepareStatement(sql): PreparedStatement` |
| stmt execute (tag) | `db.execute_prepared(&stmt, &params) -> Result<u64>` | `db.ExecPrepared(ctx, stmt, args…) (Result, error)` | `db.executePrepared(stmt, params): RunResult` |
| stmt query (cursor) | `db.query_prepared(&stmt, &params) -> Result<Rows>` | `db.QueryPrepared(ctx, stmt, args…) (*Rows, error)` | `db.queryPrepared(stmt, params): Rows` |
| one-shot execute (tag) | `db.execute(sql, &params) -> Result<u64>` | `db.Exec(ctx, sql, args…) (Result, error)` | `db.execute(sql, params): RunResult` |
| one-shot query (cursor) | `db.query(sql, &params) -> Result<Rows>` | `db.QueryValues(sql, params) (*Rows, error)` | `db.query(sql, params): Rows` |
| rows iterate | `impl Iterator<Item = Vec<Value>>` | `for rows.Next() { rows.Row() }` | `for (const row of rows)` |
| rows columns | `rows.column_names()` | `rows.ColumnNames()` | `rows.columnNames` |
| rows column types | `rows.column_types()` | `rows.ColumnTypes()` | `rows.columnTypes` |
| rows cost | `rows.cost()` | `rows.Cost()` | `rows.cost` |
| rows close ([streaming.md §5](streaming.md)) | `rows.close()` + `Drop` | `rows.Close()` | `rows.close()` |
| rows affected (§4) | `rows.rows_affected() -> Option<i64>` | `rows.RowsAffected() (int64, bool)` | `rows.rowsAffected: number \| null` |
| set cost ceiling (§8) | `db.set_max_cost(limit)` | `session.SetMaxCost(limit) error` (§11.8 limit rule) | `db.setMaxCost(limit)` |
| set input-size limit (§8) | `db.set_max_sql_length(bytes)` | `session.SetMaxSQLLength(bytes) error` | `db.setMaxSqlLength(bytes)` |
| build an environment (§10, environment.md) | `Environment::builder()…build()` | `NewEnvironmentBuilder()` … `b.Build()` | `Environment.builder()…build()` |
| install an environment | `MemoryOptions { environment, .. }` / `OpenOptions { environment, .. }` | `MemoryOptions{Environment: env}` / `OpenOptions{Environment: env}` | `createMemoryDatabase({ environment })` / `openDatabase(path, { environment })` |
| read the handle's environment | `db.environment()` | `db.Environment()` | `db.environment()` |
| load Unicode / time-zone data (collation.md §4, timezones.md §3.3) | `builder.load_unicode_data(&b)?` / `.load_time_zone_data(&b)?` | `b.LoadUnicodeData(data)` / `b.LoadTimeZoneData(data)` | `builder.loadUnicodeData(bytes)` / `.loadTimeZoneData(bytes)` |
| install random / clock source (§10) | `builder.random_source(s)` / `.clock_source(c)` | `b.SetRandomSource(s)` / `b.SetClockSource(c)` | `builder.randomSource(s)` / `.clockSource(c)` |
| upgrade collations — clear a version-skew (collation.md §12) | `db.upgrade_collations() -> usize` | `db.UpgradeCollations() (int, error)` | `db.upgradeCollations(): number` |
| attach a database (attached-databases.md §4) | `db.attach(name, source, read_only) -> Result<()>` | `db.Attach(ctx, name, source, AttachOptions{ReadOnly}) error` | `db.attach(name, source, readOnly): void` |
| detach a database | `db.detach(name) -> Result<()>` | `db.Detach(name) error` | `db.detach(name): void` |
| attach source | `AttachSource::memory()` / `AttachSource::file(path, opts)` | `AttachMemory()` / `AttachFile(path, opts)` | `attachMemory()` / `attachFile(path, opts)` |
| export / import bytes (§2.8) | `db.serialize(name)` / `Database::deserialize(&b, opts)` | `db.Serialize(ctx, name)` / `Deserialize(b, opts)` | `db.serialize(name)` / `Database.deserialize(b, opts)` |
| table lookup (catalog — doc-hidden tooling, §6) | `db.table(name) -> Option<&Table>` | `db.Table(name) (*catTable, bool)` | `db.table(name): Table \| undefined` |

**Per-language divergences, deliberate and documented:**

- **Prepared statements are handle-run in all three cores** (§2.4): the statement is a standalone
  value passed to `execute_prepared`/`query_prepared` on `Database`/`Session`/`Transaction`. Rust
  arrived at this shape via the borrow checker (a statement holding `&Database` while execution
  needs `&mut Database` cannot work); Go and TS **converged on it deliberately** — it is also the
  shape that lets one statement serve many short-lived sessions. Per-language wrinkles: Go's trio
  is `QueryPrepared`/`ExecPrepared`/`QueryRowPrepared` taking `(ctx, stmt, args…)`; TS names the
  mint `prepareStatement` because `prepare` is its better-sqlite3-style ergonomic `Statement`
  (which now parses once and rides the same plan cache internally); TS also keeps low-level free
  functions `prepare(db, sql)`/`queryPrepared(db, stmt, params)` over the bare `Engine` for the
  harness/bench tooling.
- The public prepared handle is named **`PreparedStatement`** in all three (in Go it would
  otherwise collide with the AST `Statement` the executor consumes).
- Method names avoid collisions with the kept free functions: Go `ExecuteSQL` (vs package
  `Execute`), TS `executeSql` (vs exported `execute`).
- **The TS Browser/OPFS host is async** ([hosts.md](hosts.md) §5). Because an OPFS sync access handle
  is acquired asynchronously and is usable only in a Web Worker, the browser entry points are
  `createOpfs(name, opts)` / `openOpfs(name, opts)` returning `Promise<Database>` (in the worker), and
  a main-thread `OpfsDatabase` client whose `create`/`open`/`query`/`execute`/`commit`/`close` are all
  `Promise`-returning over `postMessage`. This async surface is a deliberate per-platform divergence
  from the synchronous file `create`/`open` above — the engine itself and the storage seam stay
  synchronous; only the OPFS acquisition edge and the worker RPC are async. No Rust/Go equivalent
  (browser-only).

**Catalog reads — introspection is SQL, not the host API.** The introspection surface is the
`jed_` catalog relations reached through ordinary SQL (`SELECT * FROM jed_tables` / `jed_columns` /
`jed_indexes` / `jed_constraints` / `jed_sequences` / `jed_types` / `jed_type_fields` —
[introspection.md](introspection.md)); a host discovers schema by
querying them, and there is deliberately **no host-API introspection convenience**. The old
`table_names()` catalog read is **removed** in favor of `SELECT name FROM jed_tables`. What remains is
`table` (the last row), a **`#[doc(hidden)]` `tooling` accessor, not the embedding API**: the in-repo
CLI and white-box tests reach the full catalog definition — columns (name, type, typmod, NOT NULL, PK
membership, default), the primary key's ordinals in key order, CHECK constraints, and secondary
indexes — through it, richer than the `jed_` relations expose today (e.g. a column's identity kind
or collation). It reads the **currently-visible snapshot** (an open transaction's
working set, else the committed state) and returns the exact catalog names,
sorted ascending by **name byte order** so no hash-map iteration order leaks (CLAUDE.md §8);
secondary indexes are relations but not tables and are excluded. Per core the tooling seam differs
by necessity: Rust keeps `table`/`table_names` as `#[doc(hidden)]` handle accessors (the CLI is a
separate crate); Go drops the `TableNames` wrappers outright; TS's tools reach `Engine.tableNames()`
directly.

This catalog read lives on **both `Database` and `Session`** (a bare `Database` reads the
committed snapshot; a `Session` reads its currently-visible state). The **low-level single-threaded
core is an internal concern** — Rust `Engine` is `pub(crate)`, Go `engine` is unexported, TS `Engine`
lives only in the internal `tooling.ts` barrel, never the public `lib.ts`. Every host consumer — the
integration tests, the CLI, the conformance harness, and the C-ABI/WASM/Ruby wraps — drives
`Database`/`Session`, never the core directly; the few genuinely white-box storage/byte tests that
reach the core do so through each language's in-package/in-crate/internal-barrel seam.

## 7. Errors

`EngineError` carries a `SqlState` (the 5-char SQLSTATE, [../errors/registry.toml](../errors/registry.toml))
and a message. TypeScript reads the SQLSTATE from `error.code`. Idiomatic surfacing: Rust `Result<T,
EngineError>`, Go `(T, error)` with a `*EngineError`, TS `throw EngineError`. SQL errors keep
their existing codes; the API adds the host-filesystem class-58 codes (`58P01`/`58P02`/
`58030`, §2.1), the parameter code `42P18` (§5), the transaction-state class-25 codes
(`25001`/`25006`/`25P02`, transactions.md §6), and the **cancellation** code `57014`
`query_canceled` (§11, PG's exact code for a canceled statement / `statement_timeout`). The
SQLSTATE class (first two chars) is a stable category (`22` data, `23` integrity, `25`
transaction state, `42` syntax/access, `57` operator intervention, `58` system, `XX` internal).

`EngineError` also carries four **optional structured diagnostic fields** modeled on pgx's
`pgconn.PgError` ([error-fields.md](error-fields.md)) — `constraint_name` / `table_name` /
`column_name` / `data_type_name` (Rust `Option<String>`; Go `string`; TS optional) — so a host can
identify *which* constraint fired without parsing the (non-contractual) message text. They are set
on the integrity violations (23505/23514/23503/23P01 → constraint + table; 23502 → table + column)
and the type errors (22003/22001 → data type). Absent fields are `None`/`""`/`undefined`. Additive:
The rendered message format is unchanged. **`database_name`** (Go `DatabaseName`, TS
`databaseName?`), jed's analog of PostgreSQL's `SchemaName`, is set whenever `table_name` is: the
database holding the table — `main`, `temp`, or a host attachment's name ([error-fields.md](error-fields.md)
§12).

A fifth field, **`detail`** (Rust `detail: Option<String>`, Go `Detail`, TS `detail?`), carries
PostgreSQL's DETAIL sentence naming the offending values: `Key (id)=(1) already exists.`,
`Key (p)=(99) is not present in table "t".`, `Failing row contains (1, null).`. It is set on the
class-23 violations, renders each value through the result-cell text path (64-byte cap per value), and
is withheld when the session lacks `SELECT` on the table whose values it would show
([error-fields.md](error-fields.md) §9). It is never appended to the rendered message.

Two more fields locate and explain a mistake in the query text. **`position`** (Rust
`position: Option<u32>`, Go `Position int32` with `0` absent, TS `position?`) is the 1-based
**character** offset of the offending token: set on lexer/parser errors (except the class-54 limits),
on a column reference's `42703`/`42702`/`42P01`, on an unknown INSERT column or SET target, on an
unknown FROM table, and on the resolver's type, cast, operator, function, sort-key, and literal-input
errors ([error-fields.md](error-fields.md) §10.2). For `execute_script` it counts from the start of the script. **`hint`** (Rust
`hint: Option<String>`, Go `Hint`, TS `hint?`) carries PostgreSQL's hints: the misspelled-column and
table-alias suggestions (`Perhaps you meant to reference the column "t.name".`), the LATERAL hints, and
the fixed function-lookup, operator-lookup, assignment, collation, identity-column, and dependent-object
sentences. Both are additive metadata
([error-fields.md](error-fields.md) §10, §11).

## 8. Cost ceiling (`max_cost`)

A first-class use case is **safely evaluating untrusted, user-supplied queries** (CLAUDE.md
§13). The handle carries a **`max_cost`** setting — `db.set_max_cost(limit)` /
`db.SetMaxCost(limit)` / `db.setMaxCost(limit)` — that bounds the deterministic execution cost
([cost.md](cost.md)) of every statement run on it:

- `limit <= 0` (the **default**, `0`) ⇒ **unlimited** (the metered cost is still reported on
  `Rows`, nothing aborts).
- `limit > 0` ⇒ at the first bounded checkpoint where cost **reaches** or passes `limit`, execution aborts
  with **`54P01`** (`cost_limit_exceeded`). A checkpoint stops further work.
  A completed query with no checkpoint left, such as an empty scan, can succeed.
  The final batch may finish past that threshold. Direct charges stop at the first
  exhausted budget ([cost.md §6](cost.md)). Cost units approximate work, without a timing guarantee.

The abort is **deterministic and cross-core identical** — the same `(query, db, max_cost)`
aborts (or completes) in Rust, Go, and TS alike (cost.md §6) — and it is an **ordinary engine
error**, so it integrates with rollback-on-error: an aborted autocommit `DELETE`/`UPDATE` leaves
the table untouched, and inside an explicit block it poisons the block (transactions.md §6).

It is a **handle setting**, not stored in the file and not a per-statement argument: the host
configures the budget once on whatever handle serves untrusted queries. A per-call override (an
options object on `execute`/`prepare`) stays open for later without changing this surface. The
`# max_cost: N` conformance directive (cost.md §6) exercises it cross-core.

### Input-size limit (`max_sql_length`)

A second untrusted-query safety setting bounds the work done **before** a statement runs — the
parse — which the cost ceiling cannot reach (parsing precedes metering). The handle carries a
**`max_sql_length`** setting — `db.set_max_sql_length(bytes)` / `db.SetMaxSQLLength(bytes)` /
`db.setMaxSqlLength(bytes)` — that caps the input SQL text length, in **bytes**, of every statement
parsed on it ([cost.md](cost.md) §7a):

- The **default** is **1 MiB** (`DEFAULT_MAX_SQL_LENGTH`) — generous for hand-written / ORM SQL, yet
  bounding the parse tree to a few MB.
- `bytes > 0` ⇒ a statement whose UTF-8 byte length **exceeds** `bytes` is rejected with **`54000`**
  (`program_limit_exceeded`) at parse entry, before lexing. The cap is the *maximum allowed* length
  (a statement of exactly `bytes` runs; one byte over aborts).
- `bytes == 0` ⇒ **unlimited** (a trusted caller's opt-out, e.g. a bulk load).

Like `max_cost` it is a **handle setting**, not stored in the file, and the abort is deterministic
and cross-core identical (same `(statement, max_sql_length)` → same outcome in Rust, Go, TS). It
applies on **every** handle-bound parse path — `execute`/`execute_params`, `prepare`, and the
session read/write handles — so the per-handle limit has no hole. Because jed is single-statement
per call, this one byte cap also transitively bounds the parse-tree node count (cost.md §7a). A
companion fixed limit, **`MAX_IDENTIFIER_LENGTH = 63` bytes** (`42622 name_too_long`, not a handle
setting), bounds any single identifier. A third fixed limit, **`MAX_COMPOSITE_DEPTH = 32`**
(`54001 statement_too_complex` at `CREATE TYPE`, `XX001` on a corrupt over-deep file; not a handle
setting), bounds composite-type nesting — a chain of cheap `CREATE TYPE`s that neither the input-size
cap nor the parser nesting limit sees, but whose recursive codec/comparator walks would overflow the
native stack ([cost.md §7b](cost.md)). The `# max_sql_length: N` conformance directive exercises the
input-size cap cross-core.

## 9. Non-goals this slice

- **Streaming rows at the cursor — IN, not a non-goal.** The fully pull-based cursor is specified
  in [streaming.md](streaming.md) and landing in slices (§4); **S3 + S4 have landed (all three
  cores):** a `query()` → `Rows` over the single-table no-blocking-operator read is a lazy `Streaming`
  pull source (S3), and a blocking read (non-PK `ORDER BY` / `DISTINCT` / aggregate / window / join) is
  a lazy `Buffered` cursor that buffers its input but yields the output one row at a time (S4); and a
  top-level set operation / pure-query `WITH` is a lazy **deferred** cursor that defers its run to the
  first pull (S6), the `exec_streaming_sort` output is yielded lazily from the `SortedRows` pull
  iterator (S7), and a **prepared** query (`prepare` + `query_prepared`) routes its AST through those
  same lazy lanes (S8) — all pin their snapshot for their life (the exec-side `execute` / `run` drains
  that same lazy cursor for its command tag). The internally-streamed *operators* (the `ORDER BY` external merge sort spilling
  under `work_mem`, [spill.md](spill.md)) landed earlier. What stays deferred is a `Database::query`
  watermark on the bare single-handle path, the spilling hash aggregate / `DISTINCT` / hash JOIN
  ([spill.md §7](spill.md)), and lazy small-inline-column decode ([streaming.md §8](streaming.md)).
- **Transactions are IN, not a non-goal.** The §3 staging buffer, autocommit, the `Transaction`
  surface (`begin`/`view`/`update`), the `synchronous` durability setting, and SQL
  `BEGIN`/`COMMIT`/`ROLLBACK` are specified in [transactions.md](transactions.md) and **landed in
  Phase 5**; §2.2–§2.3 above are revised accordingly (autocommit replaces the original "no
  autocommit" rule; `close` no longer drops committed work). `synchronous=off` batching and
  its fsync coalescing landed later (transactions.md §9). What stays deferred is
  `SAVEPOINT`/nested transactions and a time-based flush (transactions.md §11).
- **Browser/OPFS host — landed (TS only), not a non-goal.** The Node `fs` host built here has a
  sibling OPFS host in the TS core ([hosts.md](hosts.md) §5): `OpfsBlockStore` over
  `FileSystemSyncAccessHandle`, with the engine in a Web Worker driven by an **async** client. Its
  entry points are `createOpfs`/`openOpfs` (async, see the §6 note); the synchronous core is unchanged.
- **No low-level direct-access API** — kept open, not built ([storage.md](storage.md) §5).

## 10. The environment — entropy, clock, and loaded data

Every input the engine takes from outside itself, except storage, arrives in one immutable
**`Environment`** ([environment.md](environment.md)) passed to `create`/`open`: the loaded Unicode
and time-zone data, the host functions (§12), and the random and clock sources. An environment is
produced by a builder and has no mutating methods, so a database's outside inputs never change while
it is open; `env.to_builder()` derives a variant that shares the original's contents. One environment
may serve any number of databases; each handle (its sessions, attachments, and temp domains) uses
exactly one. A missing environment means a **fresh, empty** one — `C` collation and ASCII casing,
`UTC` and fixed offsets, no host functions, OS entropy, the wall clock — never a process-wide
default.

The volatile UUID generators (`uuidv4`, `uuidv7`) and the current-time functions
(`now()`/`current_timestamp`, `clock_timestamp()`) read the environment's two sources
([entropy.md](entropy.md), [determinism.md](determinism.md) §5), so they stay deterministic given the
environment:

- **Random source** — fills N random bytes. **The default draws from the OS CSPRNG per value, so
  production UUIDs are unpredictable** — not derived from a single seeded PRNG. The engine provides
  a **seeded source** (a byte-exact splitmix64 stream — entropy.md §2) for the reproducible path,
  reseedable in place; the conformance corpus drives it via the **`# seed:`** directive
  ([conformance.md](conformance.md) §4).
- **Clock source** — returns micros since the Unix epoch that `uuidv7` embeds and that
  `now()`/`current_timestamp` (read once per transaction) and `clock_timestamp()` (read per call)
  return (the default: the wall clock — entropy.md §5). The engine provides a **manual clock**
  (`set`/`advance`) and an **advancing clock** (returns `start, start+step, …`, one increment per
  read, `reset`-able — distinguishes the per-call `clock_timestamp()` from the transaction-stable
  `now()`); the corpus drives them via the **`# clock:`** and **`# clock_advance:`** directives.

A source is an object; the environment fixes *which* source is installed, and the host keeps a
reference to control its state (entropy.md §6). Defaults read **OS entropy per value** and the
**wall clock**: Go `crypto/rand` + `time`, TS `node:crypto` + `Date`, Rust the `getrandom` crate
(CLAUDE.md §14) + `SystemTime`. Neither source changes what a non-generator query observes; a
generator's *cost* is invariant to both (one `operator_eval` per call). An out-of-range clock makes
`uuidv7` trap `22008`.

**Unicode-data load.** Collation tables and Unicode casing data are not
built into the engine — a host loads them into the environment via the builder's
**`load_unicode_data(bytesOrReader)`** (privileged,
bytes or a reader, **never a path**, **not** SQL-reachable), handing the engine a pinned `JUCD`
bundle's bytes ([collation.md §4/§9](collation.md)). Unlike the entropy/clock seam this is **not** a
per-query draw and introduces no nondeterminism — the bytes are jed's own pinned data; like the
storage seam, the host owns where they come from (a file, a fetch, or a compiled-in `include_bytes!` /
`//go:embed` / bundled asset) and the engine does no I/O. A bare binary with no bundle loaded is `C`
collation + ASCII casing only ([collation.md §16](collation.md)). It is part of the environment,
additive across builder calls, never a per-statement argument. Time-zone data loads the same way
(`load_time_zone_data`, [timezones.md §3.3](timezones.md)). The sibling **`db.upgrade_collations()`** is the same
kind of privileged, not-SQL-reachable host op: after loading a *newer* bundle, it adopts that version
for this database — rebuilding the collated keys whose pin is now skewed and re-pinning the stamp, so
the affected tables are read-write again ([collation.md §12](collation.md)). Whole-database, atomic,
idempotent (returns the count of collations re-pinned; persisted by the next explicit `commit`).

## 11. Ergonomic bindings (per-core surface)

§2–§5 fix the *typed* surface — `prepare`/`execute`/`query` over the engine's tagged `Value` and
a row cursor of `Vec<Value>`/`[]Value`. That surface is exact and stays the floor; **this section
adds the ergonomic layer host programmers actually want** — pass plain language-native values,
scan into native destinations — modeled on `database/sql`/pgx (Go), `rusqlite` (Rust), the
object-row APIs (TS). It is **additive**: a thin conversion layer over the same `Value` currency,
no engine or executor change beyond the cancellation hook (below). Like the rest of this doc it is
a **per-impl surface, NOT the shared corpus** (§1, [conformance.md](conformance.md) §1.2) — each
core spells it idiomatically; this section fixes the **shape** so the cores stay recognizable.

The design was worked out against the Go core first (`impl/go/ergonomic.go`, `database/sql`/pgx-
shaped). The other cores do **not** transliterate it — each takes its language's *de facto*
embedded-SQL idiom, because the reason to add a per-language surface is to give *that* language's
users the best experience, not to keep the surfaces uniform (CLAUDE.md §2). So: **Go** =
`database/sql`/pgx (`...any` args, `Scan(&dest)`, struct mapping, `iter.Seq`); **Rust** = `rusqlite`
traits (`ToValue`/`FromValue`, tuple/array `Params`, `row.get::<T>`); **TS** = better-sqlite3
(`db.prepare(sql)` → a `Statement` with `run`/`get`/`all`/`iterate`, rows-as-objects). What is
shared is the **contract**, not the spelling: native params in + typed rows out, over the one
`Value` currency, additive over §2–§5, a per-impl surface (not the corpus). The §11.1–§11.3
descriptions below are the *Go* shape (the first landing); the Rust/TS subsections in §11.5 give
their idiomatic equivalents. It rests on a fact already true of the engine: **parameters are typed
by context, not by the value supplied** (§5), so a "loosely-typed" `Value` built from a native value
(`int64 → IntValue`) is still coerced two-phase to the inferred type — the conversion layer **adds
no path around the strict type system**, it only saves the caller from hand-building `Value`s.

### 11.1 Three layers over one `Value` currency

- **Ergonomic (default).** `Query`/`Exec`/`QueryRow` take native args (`...any` in Go, an
  `IntoValue` bound in Rust, JS values in TS) and a cancellation token (§11.4); the cursor's
  `Scan` converts each column into a native destination.
- **Typed fast path.** Per-type accessors (`Rows.Int(col)`/`Text(col)`/…) read one column with a
  single kind-check, skipping `Scan`'s per-destination type switch — for hot loops over millions
  of rows. (The `Scan` switch is itself only a few ns/column when it avoids reflection and lets the
  destination slice stay non-escaping — but the accessor removes even that.)
- **Raw.** `Rows.Value(col)` and the §2–§5 `Value`/`[]Value` methods stay, for full fidelity
  (exact `decimal` bits, the float-verbatim rule, composite/array/range/json trees).

### 11.2 Argument and Scan conversion

**Args (native → `Value`).** A type switch with an escape hatch (`Valuer`): `nil`→NULL; `bool`;
the integer widths (range-checked into `i64`); `f32`/`f64`; `string`→`text`; bytes→`bytea`;
the host time type→a temporal `Value`; the engine's own `Decimal`/`Interval`/`uuid` types (Go's
`uuid` is the standard library's `uuid.UUID`. Go builds
a `Decimal` from its text form with `ParseDecimal`, keeping the written scale); a list→a
one-dimensional array, for an array parameter (§5: a Go slice other than `[]byte`, nil binding NULL;
a JS array; in Rust the `Array(vec![…])` newtype, because a bare `Vec<T>` is a parameter *set* and
`Vec<u8>` is `bytea`); a bare `Value` passes through, which is how a host binds a range or composite
value. **The one impedance point is temporal**: Go's single `time.Time` (and the
equivalents) maps to three jed types — it is bound as `timestamptz` and the §5 binder re-coerces to
the inferred parameter type: **`timestamptz` takes the instant; `timestamp` and `date` take the
time's calendar fields in its own `Location`** (year, month, day, hour, minute, second,
microsecond — what the same time formatted without a zone would read as), so a date built at UTC
midnight binds as that date whatever the session time zone, and a `[]time.Time` binds each element
the same way for a `timestamp[]`/`date[]` parameter. A cast is context enough (`$1 :: date`
binds the date); a host that needs another rule passes a `Value`. A non-temporal target rejects a
`time.Time` as a family mismatch (`42804`), like a literal. A Go `string` is checked for valid UTF-8
without NUL at conversion (`22021`, §5).

Host times are checked against the inferred temporal type's finite range before storage
(`22008` on overflow or an infinity sentinel), including each element of a `[]time.Time`.
The check happens after the target is known: a date may be valid even when its midnight
does not fit a timestamp's microsecond range.

**Scan (`Value` → native `*T`).** The mirror, an **inline type switch with explicit cases for the
common destinations** (`*i64/i32/i16/int`, `*string`, `*bool`, `*f64/f32`, `*[]byte`, the temporal
type, the engine value types, the host uuid type (Go `*uuid.UUID`), `*any`) — **never reflection on this path**, and the destination must
not escape (so it stays allocation-free). Narrowing integer destinations are range-checked
(`22003`-style), including Go `*int` at the host's native integer width.
**NULL into a plain scalar destination is an error**; the nullable targets are the
language's idiom plus a generic `Null[T]` (Go) — which implements the `Scanner` hook so it needs no
per-type case — and `*any` (→ the language's null). A `Scanner`/`ScanJed` hook covers custom types.

`Values()` returns a whole row as native values (pgx's `Values` — for callers that don't know the
schema), disambiguating `timestamp`/`timestamptz`/`date` via the column type (§4 `ColumnTypes`). A
`time` (time of day) is not a `time.Time`: Go scans it into a `*time.Duration` since midnight
([time.md](time.md) §10).
**An infinite `timestamp`/`timestamptz`/`date` has no `time.Time` form** (`time.Time` is finite,
and the `±infinity` sentinels are the extreme instants, which would otherwise read as real dates
in the year ±292 277): `Scan` into a `*time.Time` is an error naming the infinite value, and
`Values()` hands the cell back as its raw `Value` (`Value.Kind` + the sentinel), never a bogus
finite instant.
Rich container types (composite/array/range/json) map to the engine value type for now; a richer
native mapping is a follow-on. An **enum** value ([enum.md](enum.md)) is the engine's enum value — its
label with the label's sort key (Rust `Value::Enum`, Go `ValEnum`, TS `{ kind: "enum", e }`); `Scan` / `FromValue` into a string destination
reads its label, and a bound text value in an enum context is read by `enum_in`. A **bpchar** value
([bpchar.md](bpchar.md)) is its padded string (Rust `Value::Bpchar`, Go `ValBpchar`, TS
`{ kind: "bpchar", text }`); `Scan` / `FromValue` into a string destination reads that string, and a
bound text value in a bpchar context is the bpchar of the same string.
A **domain**-typed column ([domain.md](domain.md)) reports and returns its base type's values —
the domain is erased from result types — and a bound value assigned to it is checked against the
domain's constraints like any assigned value.

### 11.3 Iterators, single-row, struct mapping

- **Iterators** (Go 1.23+ range-over-func; the equivalent elsewhere). `Rows.All()` yields the
  cursor positioned at each row and **closes it on loop exit** — break, return, panic, or
  exhaustion — eliminating the `defer close` boilerplate and the forget-to-close bug; the terminal
  error is read via `Err()` after the loop (the `bufio.Scanner` idiom, because a single-value
  `iter.Seq[Row]` has no slot for it). A generic `MapRows(rows, fn)` yields `(T, error)` for the
  fused case. Iterators are a **layer over** the explicit `Next`/`Scan`/`Err` cursor, not a
  replacement — the explicit form is the documented base because it gives the terminal error a
  clean home. Overhead is negligible for a row loop (one indirect `yield` call per row, no
  per-row allocation when designed right), and aligns with the future streaming cursor (§4/§9),
  where "fetch next, yield it" maps onto pull-per-row with no impedance.
- **Single-row.** `QueryRow(...).Scan(dest…)` runs, scans the first row (ignoring extras, like
  `database/sql`/pgx), closes the cursor, and returns `ErrNoRows` when empty.
- **Struct mapping.** `RowToStructByName[T]` (generics/reflection, **off** the hot path) matches
  column names case-insensitively to exported fields, using `db:"…"` tags or falling back
  to field names. An exact `db:"-"` tag excludes the field from mapping. Every result column
  must match an eligible field or mapping returns an error; excluded fields remain zero-valued.
  `RowTo[T]` scans a single-column row into a `T`. Both
  compose with `MapRows` for `for row, err := range MapRows(rows, RowToStructByName[T])`.

### 11.4 Cancellation (`context.Context` → `57014`)

The ergonomic `Query`/`Exec`/`QueryRow` take a cancellation handle — Go `context.Context`
(first parameter, pgx convention), Rust a cancellation token / `AtomicBool`, TS an `AbortSignal`.
It is captured on the operation and polled at **execution checkpoints**, independently of
cost enforcement. Go samples input-row, join-candidate, recursive-iteration and operator loops
every 256 steps. Rust keeps its cheap atomic poll at each such step: sampling did not improve
throughput and delayed cancellation. Ordinary expression nodes enforce cost without polling
cancellation in either core.
Batch boundaries and host-call boundaries poll immediately. Selected expensive built-ins retain
internal checks (decimal work, regex search and JSONPath traversal). These intervals count work,
not time, and are implementation details rather than a response-time guarantee.
An observed cancellation aborts with **`57014 query_canceled`**
(PostgreSQL's exact code for a canceled statement / `statement_timeout`), which **rolls back like
any error** (autocommit write → table untouched; inside a block → poisons it, transactions.md §6),
exactly as the `54P01` cost abort does.

It is **not** in the conformance corpus — whether a cancel lands at row 1k or 5k is timing, hence
nondeterministic — so it is **per-core unit-tested only**, the same treatment benchmarks get
(CLAUDE.md §10). This does not weaken the determinism contract: a cancel yields an *error*, never
wrong rows; completed statements retain identical deterministic cost. Go skips the poll for a
background context (nil `Done`); a live context uses a cached `Done` channel with no watcher
goroutine. Rust polls its shared atomic token. Neither changes cost accrual or cost-limit checks.
Eligible columnar scans and aggregate folds may keep their optimized execution when cancellation
is armed: they check between batches of up to 256 records, independently of deterministic cost
ceilings. A finite statement or lifetime cost limit still selects the scalar enforcement path. A canceled
batch retains its consumed scan/fold cost in the session lifetime total; it does not erase work
merely because the successful path accrues those units in bulk.
Cancellation remains best effort: parsing, sorting, individual scalar kernels, host callbacks, and
commit work are not made preemptible. The existing commit boundary is unchanged.

**Per-core reality** (CLAUDE.md §2). Go and Rust poll thread-safe cancellation at checkpoints.
The TS async runtime maps `AbortSignal` to a shared atomic flag on Node and supported isolated
browsers, polling parser/resolver and meter checkpoints during synchronous execution. All hosts
also yield at logical page boundaries and common execution loops, including warm scans, so
browsers without shared memory can process cancellation during a query. Cancellation is best
effort: sorting, parsing/planning and long scalar kernels remain synchronous, with no guaranteed
maximum latency. The internal synchronous `*Cancelable` methods
continue checking the local signal at entry. Commit cancellation stops at the last safe point
before storage/publication; a later abort cannot turn a completed commit into a rollback reply.

The meter carries separate cost guards and cancellation checkpoints; the cursor also captures
the token and re-checks it in Go's `Next()`. Streaming and deferred cursors execute after `Query` returns, so their frozen
engines and meters retain the operation's cancellation state for the entire cursor lifetime.
Restoring the live session after `Query` must not disarm the cursor or affect another operation.
Go closes cursor resources and reader pins on exhaustion or terminal iteration error; an early
exit still requires `Close`. Once closed or exhausted, later cancellation cannot change its result.

**Go cancellation errors and writer waits.** A context cancellation remains an
`*EngineError` with SQLSTATE `57014`, and unwraps to the originating context's
`Err()` (`context.Canceled` or `context.DeadlineExceeded`). This applies at entry,
inside execution, and during cursor iteration. Context causes are attached at the
host boundary; hot execution meters still poll only a cached channel. Waiting for
the local single-writer gate is cancelable without a stranded goroutine or a later
lock acquisition. Cancellation never reports a rollback after durable publication
has begun. Callback transactions release their writer gate or reader pin and roll
back on panic before allowing that panic to propagate, including callbacks on a
persistent Go `Session`.

The owner's service gate also observes the cancellation channel. For a page client,
the unchanged protocol-v2 `begin_write` request uses bounded lock waits (at most
50 ms each for a cancelable call), retried against the original lock-timeout
deadline. Replies are consumed before retry/return, so cancellation cannot orphan
a pending writer request or close the shared connection and invalidate other
readers. Transport I/O and ownership recovery remain best effort, not preemptible.

Go `Database.BeginFunc`, `Database.ExecuteScript` and the matching `Session` methods,
plus `Begin`, take `context.Context` first. `Begin`'s context covers admission and
acquisition only, like pgx: it does not automatically end a transaction after return.
Individual statements take their own contexts, and `Transaction.Commit(ctx)` checks its
own before committing. `BeginFunc` checks cancellation before beginning and before
committing; callers
pass the same context to statements in the callback to cancel their execution.
The callback itself is synchronous and is never forcibly interrupted. Scripts
poll between statements and through ordinary execution checkpoints, and check
before their wrapper commit. Cancellation rolls back a script's owned wrapper or
aborts the caller's existing block. Rollback/Close remain available for cleanup
regardless of cancellation. Already-materialized results remain readable after
cancellation: execution (including any commit) has already completed.

### 11.5 Status and naming

**Landed (Go, `impl/go/ergonomic.go`):** the arg/scan conversion, `Query`/`Exec`/`QueryRow` on
**`Database`, `Session`, *and* `Transaction`** — each with a `QueryPrepared`/`ExecPrepared`/
`QueryRowPrepared` sibling taking a `*PreparedStatement` in place of `sql` (the statement itself
carries no query methods; the handle supplies the session, §2.4), `Result` command tag,
`Scan`/`Values`/`Err`/`Close`, the typed
accessors, `All()`/`MapRows`, `RowTo`/`RowToStructByName`, `Null[T]`, `Valuer`/`Scanner`. The
conversion + cancellation logic lives once (`ergoQuery`/`ergoExec`); the per-type methods are
one-liners over the raw `[]Value` primitives. **Cancellation is wired through the cost meter:** each
operation captures `ctx.Done()` once and arms that channel (`engine.armCancel`) on the
`sessionState` of the engine that runs the
statement, `sessionState.newMeter` copies it into the statement's meter, and execution
checkpoints consult it — so a flipped `context.Context` aborts a long-running statement with the
registered **`57014 query_canceled`** at the next cancellation checkpoint, not only at the cursor/entry
boundary (`doneErr`). A lazy `Rows` retains the same channel for its immediate entry check,
plus the cancelable context's `Err` method for error identity; Close releases both.
Meters retain only the channel. The channel is `nil` (no channel
polling, the §8 cost determinism intact) unless a cancelable ctx is active; a non-cancelable
background ctx (nil `Done`) arms
nothing. Verified by `impl/go/cancellation_test.go` (the meter-checkpoint and sampling unit tests, the boundary
abort, synchronized cancellation inside `Next` across all ergonomic handles and prepared/Exec
paths, transaction poisoning/rollback, cleanup/isolation, and batch/cost-limit regressions).
Reproducible overhead and response-latency measurements are in `bench/cancellation/README.md`. The **`Queryer`** interface
(`Query`/`QueryRow`/`Exec` + the `*Prepared` trio) is satisfied by `Database`, `Session`, and
`Transaction`, so a data-access function written against it runs unchanged on a handle, a durable
session, or inside a transaction (pgx's `Querier`). The raw `[]Value` query method on
each type was renamed **`QueryValues`** so the ergonomic `Query` owns the name (the raw-path
`*Values` convention; `Execute([]Value)` keeps its name since `Exec` doesn't collide).
**Landed (Rust, cancellation — `impl/rust/src/cancel.rs`):** the cancellation half of the mirror.
A public **`CancellationToken`** (a clonable `Arc<AtomicBool>` with `cancel()` / `is_cancelled()`)
is the Rust spelling of Go's `context.Context` cancellation — and *simpler*, because Rust has real
threads (CLAUDE.md §2): thread B flips the same token thread A is running under, with no watcher.
Go checks a cached context channel. `Meter` carries a `cancel: Option<CancellationToken>` polled
by execution checkpoints, separately from deterministic `guard()` checks. `SessionState` has a
`cancel` field that `new_meter` copies into every statement's meter, and the cancelable methods —
`execute_cancelable` / `query_cancelable` on **`Session`, `Database`, *and* `Transaction`** — arm a
clone for the statement's duration (a cheap boundary `check()` first, then restore the prior token),
so a flipped token aborts a long-running statement with `57014` at the next cancellation checkpoint, not only
at the boundary. `None` (the default) skips atomic polling; the §8 cost determinism is untouched. Verified by
`impl/rust/tests/cancellation.rs` (the `Meter::checkpoint` and cost-separation unit tests, the boundary abort on `Session`/
`Database`, the un-cancelled-completes regression, and the transaction roll-back) plus the white-box
mid-scan-via-meter test inline in `src/shared.rs` (it reaches the private session state to bypass the
boundary poll and prove the *meter* aborts the running scan). The Rust **arg/scan ergonomic layer**
has since landed (next paragraph). **Follow-ups, ledgered:** (a) richer native mapping for container
types (today they degrade to the raw `Value` in Go / the canonical text in TS); (b) the same surface
on the shared `ReadHandle`/`WriteHandle` (§2.5); (c) thread the poll deeper so even a non-`Guard`-
metered tight loop (if any) is interruptible — today every unbounded-work point is already a `Guard`
site, so this is belt-and-suspenders. Update the `/web` API pages in the same change as the
ergonomic surface stabilizes across cores (CLAUDE.md §10).

**Landed (Rust, arg/scan — `impl/rust/src/ergonomic.rs`, `rusqlite`-style):** the rusqlite idiom,
**additive** — the raw `&[Value]` `execute`/`query` are unchanged (the FFI wraps and the conformance
harness depend on them), so the ergonomic methods are a *new, non-colliding* set rather than a
generic-ized signature. Three pieces mirror rusqlite's `ToSql`/`FromSql`/`Row`: **`ToValue`** (native
→ `Value`: the int/float primitives, `bool`, `&str`/`String`, byte slices, `Decimal`, `Option<T>` as
the nullable binder, `Array<T>` as an array parameter, and `Value`/`&Value` as the identity) and **`Params`** (a *set* — `()`, tuples
to 12-arity, `[T; N]`/`&[T]`/`Vec<T>`, so a raw `&[Value]` is still a `Params` via `Value: ToValue`);
**`FromValue`** (column `Value` → native, with `Option<T>` the only NULL-accepting target — a bare
scalar rejects NULL with `22004`, a narrowing overflow is `22003`, a family mismatch `42804`) and
**`Row`** (`get::<T>(idx)` / `get_by_name::<T>(name)` / `value(idx)` for the raw `Value`; a bad
index/name is `42703`). The methods on **`Database`, `Session`, *and* `Transaction`** are `run`
(native params → affected-row count), `query_rows` (→ `Vec<Row>`), `query_map` (map each row → `T`),
and `query_row` (→ `Option<T>`, the idiomatic-Rust "maybe a row" rather than rusqlite's no-rows
error). `run` is the write verb because the raw `execute` name is kept for the `&[Value]` path. A
small macro keeps the three handles' method bodies identical (inherent methods can't share a trait
without shadowing the raw pair). Verified by `impl/rust/tests/ergonomic.rs` (the param shapes, typed
`get`, the `Option`/error-code conversions, `query_map`/`query_row`, and the on-Session/Transaction
surface).

**Landed (TS, cancellation — `impl/ts/src/cancel.ts`, `src/async`):** the async runtime's
`query`/`execute` and prepared methods accept `{signal}` and carry cancellation through cursor
fetches. The scoped hook polls shared flags without changing cost, and is absent on ordinary
noncancelable work so existing fast paths remain available. `57014` aborts the statement and
poisons an open block. Node tests flip a flag while resident SQL is running; browser tests cover
the non-shared-memory boundary behavior. Commit tests distinguish safe pre-write rollback from
late abort after durable work begins. The internal `executeCancelable`/`queryCancelable` surface
retains its operation-entry behavior (`cancellation.test.ts`). No bounded cancellation latency is
claimed for every long scalar kernel or for ordinary-browser blocking execution.

**TypeScript application API.** All five statement methods accept one readonly array mixing
native parameters and tagged values, then optional `{signal}`. `run` drains the statement. `get<T>`,
`all<T>` and `query<T>` return object rows with an unchecked type assertion. `queryValues`
retains tagged positional results. Decimal, JSON, SQL array and time conversions are specified in
[ts-api.md §4](ts-api.md#values). The worker's default writer timeout is 5 s. Configure the
collector separately from the streaming limit. See [ts-runtime.md §10](ts-runtime.md#10-implemented-async-host-contract).

**Internal synchronous TS helpers ( `impl/ts/src/ergonomic.ts`, better-sqlite3-style):** the better-sqlite3
idiom, **additive** — the raw `Value[]` `execute`/`query` are unchanged. `db.prepare(sql)` (on
**`Database`, `Session`, *and* `Transaction`**) returns a **`Statement`** with `run(...params)` (→ a
`RunResult` `{changes, cost}`), `get(...params)` (→ the first row as an object, or `undefined`),
`all(...params)` (→ object rows), and `*iterate(...params)` (lazy object rows); the same four verbs
exist as one-shot shorthands on the handle (`db.run`/`get`/`all`). Params and columns spread/return
**plain JS values**: a param maps `bigint`→int, an integer-valued `number`→int (so `run(1)` binds an
integer — JS can't tell `1` from `1.0`), other `number`→f64, `boolean`/`string`/`Uint8Array`/`Decimal`
to their types, a JS array→an array, `null`/`undefined`→NULL, a raw `Value` passes through; a result maps int→**`bigint`**
(i64 is exact — jed's identity), `bool`/`f32`/`f64`/`text`/`bytea` to their JS natives, and every
other type (decimal, uuid, the temporal types, enum, array/range/json/composite) to its **canonical text**
— lossless and predictable, with the raw `query` path kept for the engine `Value` itself (a
structured mapping is a follow-up). Rows are objects keyed by output column name (last wins on a
duplicate). The `Statement` re-parses per call (the parser is cheap; parse caching is a future
optimization), so every run routes through the full session envelope. Verified by
`impl/ts/tests/ergonomic.test.ts` (the affected-count, rows-as-objects + scalar mapping, `iterate`,
the param mapping, the rich-type→text mapping, and the on-Session/Transaction surface).

The TypeScript host boundary copies mutable values when binding parameters and yielding rows,
including nested byte buffers, array/composite containers, and decimal/JSON payloads. This applies
to the internal raw `Value` cursor as well as the ergonomic layer. A deferred cursor captures its
parameters when opened. Mutating a supplied or returned value must not modify stored data, an
index, a prepared plan, or a later result row.

**All three cores now carry both halves** — cancellation *and* an idiomatic arg/scan ergonomic layer
(Go `database/sql`/pgx, Rust `rusqlite`, TS better-sqlite3).

**Landed (`/web`, the "Queries & parameters" doc page):** with all three cores carrying the ergonomic
surface, the website's per-language `CodeTabs` page is cut (CLAUDE.md §10): `web/src/routes/docs/api/
queries/+page.md` documents binding parameters and reading typed rows, with one idiomatic example per
language under `web/examples/queries/{rust.rs,go.go,ts.ts}` (rusqlite `run`/`query_row`/`query_map`;
`database/sql` `Exec`/`QueryRow`/`Scan` + `RowToStructByName`; better-sqlite3 `prepare`/`run`/`get`/
`iterate`). The page is in the Embedding-API nav and guarded by a `web/e2e/docs.spec.ts` test that the
three language variants each render their idiom. The remaining ledgered work is the container-type
native mapping (follow-up (a) above) and the same ergonomic surface on the shared `ReadHandle`/
`WriteHandle` (§2.5).

---

### 11.6 Go configuration validation and durations

Go's host API expresses timeouts and intervals with `time.Duration`. The SQL settings,
shared millisecond units, page-service protocol, and other language APIs are unchanged.

- `SessionOptions.LockTimeout` is a duration; zero retains the unlimited default.
  `Session.LockTimeout()` returns a duration and `SetLockTimeout(time.Duration) error`
  rejects a negative value without changing the current setting.
- `OpenOptions` (and so a file create's `CreateOptions.Open`) exposes `FlushInterval`, `FileLockTimeout`,
  `IdleInTransactionTimeout`, `IdleSessionTimeout`, `YieldGrace`, and `ShutdownGrace`
  as `*time.Duration`. `AttachFileOptions.FileLockTimeout` uses the same type.
  Nil selects the existing default; a pointer to zero retains each field's explicit-zero
  meaning (disable the relevant timer, or try file-lock acquisition once).
  `DefaultFlushInterval` is `time.Second`.
- Negative durations fail with `22023 invalid_parameter_value` before resource acquisition,
  even when the selected mode would ignore the option. Create, open, remote open, and attach
  validate at their public entry points; an attachment source is validated when attached.
- Millisecond-backed settings (`LockTimeout`, `FileLockTimeout`, `FlushInterval`) round
  positive fractional milliseconds up, so a positive timeout never becomes unlimited.
  Page-service idle and grace timers retain duration precision. Conversion back from
  milliseconds saturates at the largest Go duration, avoiding overflow for large SQL or
  protocol values and the rounded maximum Go duration.
- `Database.Session(SessionOptions) (*Session, error)` validates before constructing a
  session or registering a reader pin. An empty `TimeZone` selects UTC; malformed offsets,
  unknown zones, and named zones missing from the database's environment fail with `22023`.
  There is no silent UTC fallback. Loaded named zones and built-in fixed offsets remain valid.

These are Go source-breaking host API changes. Migrate `FileLockTimeoutMs: &ms` to a
`FileLockTimeout` pointer containing `time.Duration(ms) * time.Millisecond` (checking the
range when converting arbitrary integers), and handle the error returned by `Session`.
No persisted bytes, SQL results, or deterministic costs change.

---

### 11.7 Go documentation and tooling boundary

The ordinary Go package documents the embedding API in `impl/go/doc.go`; external-package
`Example…` tests compile and execute its query, session, transaction, mapping, and prepared-statement
examples. Applications should define consumer-owned interfaces with the methods they use;
`Queryer` remains an optional convenience for all six query methods.

The lazy generic row mapper is named `MapRows`, returning `iter.Seq2[T, error]`. It replaces
`Collect` without changing iteration behavior. It closes the cursor once iteration starts,
including on early exit, errors, and panic; an unconsumed iterator still requires explicit cursor
cleanup. It does not compose directly with `slices.Collect`, whose input is `iter.Seq[T]`.
There is no eager `CollectRows` helper; callers collecting rows must preserve the error channel.

White-box catalog accessors (`table`, `compositeType`, `rowsInKeyOrder`) on `Database` and
`Session` are test-only. Supported metadata uses the exported `CollationInfo`, `CollationVerdict`
(`CollationFull` / `CollationSkewed`), and `TimeZoneInfo` types. Compiled collation tables,
resolved zone references, and unfetched storage values remain private implementation types.

The exported API of an ordinary build is pinned in `impl/go/testdata/api.txt`, one line per
exported declaration (types, struct fields, interface methods, functions, methods, constants and
variables, with parameter names dropped). `TestAPIGolden` fails when the package's API differs from
it, so a newly exported identifier, an engine internal included, or a changed signature cannot land
unnoticed. An intended change regenerates the file with
`JED_UPDATE_API=1 go test -run TestAPIGolden .` in the same change as its docs. This takes the place
of an `internal/` package boundary: type aliases would hide the methods from `go doc`, and wrapper
types would add a conversion to every `Scan`, argument and host-function batch.

Standalone conformance and process actors require the `jedtooling` build tag. The tag enables
repository-only fault injection, page-service inspection, spill controls,
and memory/storage invariant instrumentation. Ordinary builds export none of those hooks.
The standard Go unit task checks both the ordinary library and tagged command packages; corpus,
mutation, reducer, and page-service tools explicitly build with the tag.


### 11.8 Go transactions, limits, values, and host operations

The Go API follows Go and pgx conventions where they differ from the shared concept names. The
behavior, SQL results, errors and costs are unchanged; only the Go host surface is.

- **Transactions.** `Database` and `Session` have `Begin(ctx, TxOptions) (*Transaction, error)`
  and `BeginFunc(ctx, TxOptions, fn) error`. `TxOptions.AccessMode` is `ReadWrite` (the zero value,
  PostgreSQL's default) or `ReadOnly`; another value is `22023`. `BeginFunc` is the closure form of
  §2.2 (`view`/`update` in Rust and TS). `Database.Begin` mints a session the transaction owns and
  closes when it ends. There is no `ReadSession` / `WriteSession`: §2.5's read and write sessions are
  a `Session` with a read-only or read-write `Begin`. The conformance harness reaches the exact
  forms through `jedtooling` hooks.
- **Ending a `Transaction`.** `Commit(ctx)` and `Rollback(ctx)`; both return nil once the
  transaction has ended, so a deferred `Rollback` is safe. `Commit` with a canceled context rolls
  back and returns the cancellation error. `Commit` of a block a statement failed rolls back and
  returns `25P02`, as `BeginFunc` does, instead of SQL `COMMIT`'s silent `ROLLBACK`. SQL
  `COMMIT`/`ROLLBACK` through any `Transaction` is `2D000`, and a statement through an ended one is
  `25P01` rather than running in autocommit. `Session.Close` returns an error.
- **Limits.** Every size and count limit takes one rule: a positive value is the limit, `0` the
  documented default, `Unlimited` (`-1`) no limit, and any other negative value `22023`. It covers
  `SessionOptions`, the `Session` setters (which return an error) and getters (which report a
  default as its number and no limit as `Unlimited`), `MemoryOptions` / `OpenOptions` /
  `DeserializeOptions` (`MaxStorageBytes`, `CacheBytes`, `WorkMem`, `MaxConnections`),
  `AttachSource.WithMaxStorageBytes`, `Database.SetMaxStorageBytes` and
  `IntegrityCheckOptions.MaxFindings`. The defaults are the shared ones, so `MaxCost: 0` is still
  unlimited; only "no limit" for a limit whose default is finite changes spelling, from `0` to
  `Unlimited`.
- **Values.** `Value`'s representation is private. `Kind()` reports its type; `Scan(dest)` converts
  it as `Rows.Scan` converts a column, adding `*ArrayVal`, `*RangeVal`, `*JSONNode` and `*[]Value`
  (a composite's fields) as copies; `String()` is the canonical text. `Decimal` exposes
  `ParseDecimal`, `String`, `Cmp` and `IsZero`; its arithmetic, key encoding and codec stay inside
  the core, as do `Interval`'s and the three-valued comparisons.
- **Host operations.** `Attach`, `Compact`, `Backup`, `Rekey`, `ChangeCredential`, `Serialize`,
  `UpgradeCollations` and `SetDefaultCollation` take a context first. `Attach` polls it during its
  file-lock wait and page-service election; the collation writes use it for the writer-slot wait;
  the others check it before starting (and after the key derivation). `Attach` takes
  `AttachOptions{ReadOnly}` instead of a bool, and `AttachFile(path, AttachFileOptions)` replaces
  `AttachFileWithOptions`.
- **Names.** Exported names write initialisms in one case (`SQLState`, `JSONNode`, `UUIDValue`,
  `IOError`, `ActiveSQLTransaction`, …): the error-code generator uses a Go-only spelling.
  `IntegrityFinding.Kind` and `IntegritySkip.Reason` are the generated `IntegrityKind` and
  `IntegritySkipReason` string types.

---

## 12. Host extensions — scalar functions (on the environment)

A host may register its own **scalar functions over the built-in types** and expose them to SQL
(spec/design/extensibility.md §4.2 / §14 step 3). The host registers functions on an **environment
builder** (§10, [environment.md](environment.md) §5) and passes the built `Environment` in the
create/open options; the environment is immutable, so the function set is **frozen for the handle's
lifetime** and shared into every session (§7 — registration is a **host-API act, never SQL**:
there is no `CREATE FUNCTION … LANGUAGE HOST` DDL, which keeps it off the untrusted-query surface).
This is the *function seam* of extensibility.md §5.1: **strict** (a NULL argument short-circuits to
NULL before the kernel runs), **exact scalar signatures** — a call that matches none takes the
cheapest implicit argument coercions, as built-ins do ([arg-coercion.md](arg-coercion.md) §4.2), and
the kernel always receives its declared types — and a
**single-row, batch or lane kernel** (the column-in → column-out ABI, extensibility.md §4.2.1). Since step 4 an `immutable` host function
that also declares a **component identity** may back a **persisted index** (below).

The TypeScript application API performs this registration inside its execution worker, before
opening storage: Node loads a trusted `extensionModule` exporting `configure(builder)`, and a
browser application's `workerFactory` supplies a dedicated worker that calls
`startDatabaseWorker({ configure })` from `jed-ts/browser/worker`. Configuration may return a
promise; the scalar/batch kernels themselves remain synchronous. Application closures and built
environments do not cross the worker boundary. See [ts-runtime.md §10](ts-runtime.md#10-implemented-async-host-contract)
for the factory ownership and initialization contract. The TS table below describes the internal
synchronous core that the worker configures.

- **Register.** A function carries a name (taken **verbatim**, never folded — register a lowercase
  name to make it callable with a bare spelling, grammar.md §3), an exact scalar argument signature, a scalar result type,
  a kernel, and two declarations: **`volatility`** (`immutable`/`stable`/`volatile`: an immutable
  call of constants folds and may back an index, a non-volatile one over constants or parameters is
  a plan-time constant — extensibility.md §4.2) and **`cost`** (a non-negative declared static
  weight, cost.md §6 design (a)). There is no cross-core declaration (extensibility.md §10 is design,
  not built). Registration errors: a negative cost or an empty component identity is `22023`; an
  unknown type name is `42704` (Go/TS, which name types by string); a second function with an
  **identical** `(name, arg-types)` signature or a conflicting kind is `42723`. Overloads can
  differ by argument type. A scalar and a plain aggregate registered under a host-only name
  must accept disjoint argument counts, including defaulted and variadic forms
  ([extensibility.md §4.2](extensibility.md)).
- **Batch kernels.** A function may instead carry a **batch kernel** — column-major arguments
  (`args[j][i]` is argument `j` of row `i`, never NULL) in, one appended result per row out; on
  error, the count of results appended is the failing row (extensibility.md §4.2.1). Where the
  engine holds a chunk of rows (the buffered projection) or reads one ahead (the streaming
  primary-key scan's projection and `WHERE`, the streaming sort's output), a non-`volatile`
  function's batch kernel runs once per chunk (up to 1,024 rows in hand, 64 read ahead) and the
  row-at-a-time evaluation replays against the results, so rows, cost, and errors are identical to
  the single-row form; elsewhere — and always for a single-row kernel — it is called per row. A
  malformed batch (too many results, too few on success, an error after answering every row) is
  `22000`. TypeScript rejects a spec with both or neither of `kernel`/`batchKernel` (`22023`).
- **Lane kernels.** A function may instead carry a **lane kernel** (extensibility.md §4.2.1 *Lane
  kernels*, layout-classes.md §13.6): each argument arrives as a typed column of its type's layout
  class (`bool`, `int16`/`int32`/`int64` — a date, timestamp, time or integer host type as its
  integer — `float32`/`float64`, `bytes(n)` as bytes with a stride, `varbytes` as a blob and end
  offsets), and the kernel writes each row's result into a preallocated output lane of the result
  class. To fail it names the row (Go `*LaneError{Row, Err}`, Rust `LaneError { row, error }`, TS
  `HostLaneError`): the rows before it stand, as the batch kernel's prefix rule. Any other error
  raises at the batch's first row, and a row outside the batch is `22000`. Otherwise it is a batch
  kernel to every rule above. A slot or result of an `interval`, `decimal` or `jsonb` type has no
  lane form and is refused at registration (`22023`).
- **Resolve + evaluate.** A host name (or a host overload of a built-in name over a new signature)
  resolves after the built-in catalog — **a built-in overload always wins an exact collision.** At
  eval the kernel is reached **by id** through the environment's frozen function set; the declared `cost` is charged
  once per call and **guarded against `max_cost`** (a heavy declared weight aborts `54P01` before the
  kernel runs — so host functions stay inside the untrusted-query bound, §8 / CLAUDE.md §13, *when the
  host declares their cost*). A kernel that returns a value not matching its declared result type is
  caught (`22000`), so a misbehaving host cannot leak a wrong-typed value into jed's strict type
  system.
- **Index-backing (step 4, `format_version` 31).** A function may additionally declare a
  **`component_id`** (a stable string naming the implementation, e.g. `"com.example/geo_hash"`) and a
  **`semantic_version`** (`u32`). An `immutable` function carrying both may back an expression /
  partial index (`CREATE INDEX ON t (geo_hash(a))`); the index persists the resolved dependency and
  re-checks it on reopen. If the environment then supplies a *different* `component_id` / a *bumped*
  `semantic_version` for that signature, or the function is absent, the index is **unusable** —
  reads skip it (a correct heap scan), writes that would maintain it are refused (`XX002` on a
  mismatch, `42883` when missing) — never a silent stale-key read. A non-`immutable` or unversioned
  host function in an index is `42P17`.
- **The function set itself is not stored in the file.** It is part of the environment; a reopening
  host brings its own. Only the *dependency* of a persisted index on a host function is written to disk (the
  `component_id`/`semantic_version` tuple above), so reopen can verify it.

Same shape across cores (a host function registered identically on every core accrues the **same
cost** — the defaults match):

| | Rust | Go | TS |
|---|---|---|---|
| build | `let b = Environment::builder();` | `b := NewEnvironmentBuilder()` | `const b = Environment.builder()` |
| register | `let b = b.register_function(HostFunction::new("f", vec![ScalarType::Int64, ScalarType::Int64], ScalarType::Int64, Box::new(\|ctx, a\| Ok(...))).cost(3))?` | `b.RegisterFunction(NewHostFunction("f", []string{"i64","i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) { ... }).WithCost(3))` | `b.registerFunction({ name: "f", argTypes: ["i64","i64"], result: "i64", kernel: (ctx, a) => ..., cost: 3n })` |
| batch kernel | `HostFunction::batched("f", vec![ScalarType::Int64], ScalarType::Int64, Box::new(\|ctx, args, out\| { out.extend(…); Ok(()) }))` | `NewHostBatchFunction("f", []string{"i64"}, "i64", func(ctx *HostContext, args [][]Value, out []Value) ([]Value, error) { …; return out, nil })` | `b.registerFunction({ name: "f", argTypes: ["i64"], result: "i64", batchKernel: (ctx, args, out) => { out.push(…) } })` |
| lane kernel | `HostFunction::lanes("f", vec![ScalarType::Int64], ScalarType::Int64, Box::new(\|ctx, args, out\| { …; Ok(()) }))` | `NewHostLaneFunction("f", []string{"i64"}, "i64", func(ctx *HostContext, args []Lane, out *LaneOut) error { for i, x := range args[0].Int64 { out.Int64[i] = … }; return nil })` | `b.registerFunction({ name: "f", argTypes: ["i64"], result: "i64", laneKernel: (ctx, args, out) => { … } })` |
| aggregate | `b.register_aggregate(HostAggregate::new("agg", vec!["i64"], "i64", "i64", Box::new(\|ctx, st, a\| …)).initial(Value::Int(0)))?` | `b.RegisterAggregate(NewHostAggregate("agg", []string{"i64"}, "i64", "i64", func(ctx *HostContext, state Value, args []Value) (Value, error) { … }).WithInitial(IntValue(0)))` | `b.registerAggregate({ name: "agg", args: ["i64"], state: "i64", result: "i64", step: (ctx, st, a) => …, initial: 0n })` |
| aggregate extras | `HostAggregate::new(…).strict(false).volatility(Volatility::Stable).keeps_inputs().moving("i64", step, inverse).moving_initial(Value::Int(0)).moving_final(f)`; an empty argument list for `name(*)` | `NewHostAggregate(…).WithStrict(false).WithVolatility(VolatilityStable).KeepsInputs().WithMoving("i64", step, inverse).WithMovingInitial(IntValue(0)).WithMovingFinal(f)`; `nil` argument types for `name(*)` | `{ …, strict: false, volatility: "stable", keepsInputs: true, movingState: "i64", movingStep, movingInverse, movingInitial, movingFinal }`; `args: []` for `name(*)` |
| prefix operator | `b.register_operator(HostOperator::prefix("~", "flag_isnt", "flag"))?` | `b.RegisterOperator(NewHostPrefixOperator("~", "flag_isnt", "flag"))` | `b.registerOperator({ symbol: "~", function: "flag_isnt", right: "flag", prefix: true })` |
| transition keeps inputs | `HostFunction::new(…).keeps_inputs(true)`; `Kernel::new(…).keeps_inputs(true)` | `NewHostFunction(…).WithKeepsInputs(true)`; `NewKernel(…).WithKeepsInputs(true)` (a SQL aggregate over it charges its inputs, builtin-registration.md §3.4 item 3) | `{ …, keepsInputs: true }` on a function or kernel |
| NULL handling, size cost | `HostFunction::new(…).strict(false).size_cost(1)` | `NewHostFunction(…).WithStrict(false).WithSizeCost(1)` | `{ …, strict: false, sizeCost: 1n }` |
| index-backing | `HostFunction::new(…).volatility(Volatility::Immutable).component_id("com.example/f").semantic_version(1)` | `NewHostFunction(…).WithVolatility(VolatilityImmutable).WithComponentID("com.example/f").WithSemanticVersion(1)` | `{ …, volatility: "immutable", componentId: "com.example/f", semanticVersion: 1 }` |
| planner facts | `HostFunction::new(…).traps(false).preserves_equality(true)` | `NewHostFunction(…).WithTraps(false).WithPreservesEquality(true)` | `{ …, traps: false, preservesEquality: true }` |
| engine kernel | `HostFunction::engine_kernel("money_add", vec![money, money], money, "int64_add")`; `engine_kernels() -> Vec<EngineKernelInfo>` | `NewEngineKernelFunction("money_add", []string{"money","money"}, "money", "int64_add")`; `EngineKernels() []EngineKernelInfo` | `b.registerFunction({ name: "money_add", argTypes: ["money","money"], result: "money", engineKernel: "int64_add" })`; `engineKernels()` |
| engine aggregate kernel ([builtin-registration.md](builtin-registration.md) §8 item 12 (a)) | `HostAggregate::engine_kernel("total", vec!["money"], "decimal", "int64_sum")`; `EngineKernelInfo.aggregate`, `EngineKernelSlot.polymorphic` | `NewEngineKernelAggregate("total", []string{"money"}, "decimal", "int64_sum")`; `EngineKernelInfo.Aggregate`, `EngineKernelSlot.Polymorphic` | `b.registerAggregate({ name: "total", args: ["money"], result: "decimal", engineKernel: "int64_sum" })`; `aggregate`, `polymorphic` on the listed kernel and slot |
| generic signature | `HostFunction::new("first", vec!["anyarray"], "anyelement", k)`; the same strings as Go | `NewHostFunction("first", []string{"anyarray"}, "anyelement", k)`; `NewHostFunction("twice", []string{"family:integer"}, "same_as_input", k)`; `NewHostFunction("sum", []string{"i64[]"}, "i64", k)` | `b.registerFunction({ name: "first", argTypes: ["anyarray"], result: "anyelement", kernel })`; the same strings as Go |
| call notation | `HostFunction::new("greet", vec!["text", "text"], "text", k).param_names(&["name", "greeting"]).defaults(vec![Value::Text("hello".into())])`; `HostFunction::new("total", vec!["i64[]"], "i64", k).variadic()` | `NewHostFunction("greet", []string{"text", "text"}, "text", k).WithParamNames("name", "greeting").WithDefaults(TextValue("hello"))`; `NewHostFunction("total", []string{"i64[]"}, "i64", k).WithVariadic()` | `b.registerFunction({ name: "greet", argTypes: ["text", "text"], result: "text", kernel, paramNames: ["name", "greeting"], defaults: [textValue("hello")] })`; `{ name: "total", argTypes: ["i64[]"], result: "i64", kernel, variadic: true }` |
| typed kernel, prepare, `VARIADIC "any"` | `ctx.arg_type(0).name()`, `ctx.result_type()`, `ctx.variadic()`; `HostFunction::new("matches", vec!["text", "text"], "boolean", k).prepare(Box::new(\|ctx\| { let p = ctx.const_arg(1); … }))`, the kernel reading `ctx.prepared()` (downcast); `HostFunction::new("join_any", vec!["text", "any"], "text", k).variadic()` | `ctx.ArgType(0).Name()`, `ctx.ResultType()`, `ctx.Variadic()`; `NewHostFunction("matches", []string{"text", "text"}, "boolean", k).WithPrepare(func(ctx *HostContext) (any, error) { p, ok := ctx.ConstArg(1); … })`, the kernel reading `ctx.Prepared()`; `NewHostFunction("join_any", []string{"text", "any"}, "text", k).WithVariadic()` | `ctx.argType(0).name()`, `ctx.resultType()`, `ctx.variadic()`; `b.registerFunction({ name: "matches", argTypes: ["text", "text"], result: "boolean", kernel, prepare: (ctx) => { const p = ctx.constArg(1); … } })`, the kernel reading `ctx.prepared()`; `{ name: "join_any", argTypes: ["text", "any"], result: "text", kernel, variadic: true }` |
| named kernel ([builtin-registration.md](builtin-registration.md) D12a) | `b.register_kernel(Kernel::new("myapp.status_label", vec![KernelSlot::enum_labels(["new", "paid"])], KernelSlot::of_type("text"), k).volatility(Volatility::Immutable).traps(false).version(1))?`; slots `KernelSlot::of_type("i64")` / `of_type("family:integer")` / `of_type("anyelement")`, `KernelSlot::class("fixed8")`, `KernelSlot::enum_labels(labels)`, `KernelSlot::composite(vec![KernelField::new(name, type), …])`, `KernelSlot::domain("i32")`; `Kernel::batched`, `Kernel::lanes`; SQL binds it as Go's; `SessionOptions::allow_host_kernels: Option<bool>` (default: `allow_ddl`'s value), `Session::allow_host_kernels()` / `set_allow_host_kernels(bool)` | `b.RegisterKernel(NewKernel("myapp.status_label", []KernelSlot{KernelEnum("new", "paid")}, KernelType("text"), k).WithVolatility(VolatilityImmutable).WithTraps(false).WithVersion(1))`; slots `KernelType("i64")` / `KernelType("family:integer")` / `KernelType("anyelement")`, `KernelClass("fixed8")`, `KernelEnum(labels…)`, `KernelComposite(KernelField{Name, Type}…)`, `KernelDomain("i32")`; `NewBatchKernel`, `NewLaneKernel`; SQL binds it with `CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label'`; `SessionOptions.AllowHostKernels *bool` (default: `AllowDDL`'s value), `Session.AllowHostKernels()` / `SetAllowHostKernels(bool)` | `b.registerKernel({ name: "myapp.status_label", args: [kernelEnum("new", "paid")], result: kernelType("text"), kernel, volatility: "immutable", traps: false, version: 1 })`; slots `kernelType("i64")` / `kernelType("family:integer")` / `kernelType("anyelement")`, `kernelClass("fixed8")`, `kernelEnum(...labels)`, `kernelComposite({ name, type }, …)`, `kernelDomain("i32")`; `batchKernel` / `laneKernel` in place of `kernel`; SQL binds it as Go's; `SessionOptions.allowHostKernels?: boolean` (default: `allowDdl`'s value), `session.allowHostKernels` / `setAllowHostKernels(allow)` |
| set-returning ([extensibility.md](extensibility.md) §4.2.9) | `HostFunction::set_returning("series", vec!["i64", "i64"], "i64", Box::new(|ctx, a| { …; Ok(Some(Box::new(rows))) }))` where a `HostRows` (or a `FnMut(&mut HostContext) -> Result<Option<Vec<Value>>>` closure) yields rows and is closed once; `HostFunction::table_returning(name, args, columns, k)`; `.rows(5)`; `Kernel::set_returning(name, args, result, k).rows(n)` | `NewHostSetFunction("series", []string{"i64", "i64"}, "i64", func(ctx *HostContext, a []Value) (HostRows, error) { …; return HostRowsFunc(func(ctx *HostContext) ([]Value, bool, error) { … }), nil })`; `NewHostTableFunction("pairs", []string{"i64"}, []HostColumn{{Name: "n", Type: "i64"}, {Name: "label", Type: "text"}}, k)`; result `"record"` for a column-definition list (the kernel reads `ctx.ResultType()`); `.WithRows(5)`; a `HostRows` is `Next(ctx) ([]Value, bool, error)` and `Close()`; `NewSetKernel(name, args, result, k).WithRows(n)` (result a type, `KernelComposite(…)` or `KernelType("record")`), bound by `CREATE FUNCTION … RETURNS SETOF t \| RETURNS TABLE(…) [ROWS n]` | `b.registerFunction({ name: "series", argTypes: ["i64", "i64"], result: "i64", setKernel: (ctx, a) => ({ next: (ctx) => row or null, close() {} }) })`; `columns: [{ name: "n", type: "i64" }, …]` with `result: "record"`; `rows: 5n`; `registerKernel({ …, setKernel, rows })` |
| window ([extensibility.md](extensibility.md) §4.2.10) | `HostFunction::window("prev", vec!["anyelement", "i64"], "anyelement", Box::new(|w: &mut HostWindow| { …; Ok(w.arg_in_partition(0, -n, WindowSeek::Current)?.unwrap_or(Value::Null)) }))` (reads return `Result<Option<Value>>`, `None` outside the partition or frame; the call context is `w.context()`); `.frame_sensitive(true)` to read `w.arg_in_frame(arg, off, WindowSeek::Head \| WindowSeek::Tail)` and `w.frame_bounds()`; `Kernel::window(name, args, result, k).frame_sensitive(true)` | `NewHostWindowFunction("prev", []string{"anyelement", "i64"}, "anyelement", func(ctx *HostContext, w *HostWindow) (Value, error) { off, err := w.ArgCurrent(1); …; v, _, err := w.ArgInPartition(0, -n, WindowSeekCurrent); return v, err })`; `.WithFrameSensitive(true)` to read `w.ArgInFrame(arg, offset, WindowSeekHead \| WindowSeekTail)` and `w.FrameBounds()`; `w.PartitionRowCount()`, `w.CurrentPosition()`, `w.PeerGroup()`, `w.RowsArePeers(a, b)`, `w.PartitionState()` / `SetPartitionState(v)`; `NewWindowKernel(name, args, result, k).WithFrameSensitive(true)`, bound by `CREATE FUNCTION … RETURNS t WINDOW LANGUAGE internal` | `windowKernel: (ctx, w) => w.argInPartition(0, -n, "current") ?? nullValue()` (`null` outside the partition or frame); `frameSensitive: true` to read `w.argInFrame(arg, off, "head" \| "tail")` and `w.frameBounds()`; `w.partitionRowCount()`, `currentPosition()`, `peerGroup()`, `rowsArePeers(a, b)`, `partitionState()` / `setPartitionState(v)`; `registerKernel({ …, windowKernel, frameSensitive })` |
| ordered-set aggregate ([extensibility.md](extensibility.md) §4.2.11) | `HostAggregate::ordered_set("pct", vec!["f64"], vec!["i64"], "i64[]", "i64", step).initial(…).keeps_inputs().ordered_set_final(Box::new(\|ctx, state, direct\| …))`, `.hypothetical()` | `NewHostOrderedSetAggregate("pct", []string{"f64"}, []string{"i64"}, "i64[]", "i64", step).WithInitial(…).KeepsInputs().WithOrderedSetFinal(func(ctx *HostContext, state Value, direct []Value) (Value, error) { … })`, called `pct(0.5) WITHIN GROUP (ORDER BY x)`; the step folds the group's rows sorted by the keys; `.Hypothetical()` for a hypothetical-set aggregate; `CREATE AGGREGATE pct(f64 ORDER BY i64) (SFUNC = …, STYPE = …, FINALFUNC = … [, FINALFUNC_EXTRA] [, HYPOTHETICAL])` | `b.registerAggregate({ name: "pct", orderedSet: true, directArgs: ["f64"], args: ["i64"], state: "i64[]", result: "i64", step, initial, keepsInputs: true, orderedSetFinal: (ctx, state, direct) => …, hypothetical })` |
| component ([builtin-registration.md](builtin-registration.md) D1, §8 item 10) | `b.component("com.example/geo", \|b\| { …registrations…; Ok(b) })?` (by value, like every Rust builder method) | `b.Component("com.example/geo", func(b *EnvironmentBuilder) error { …registrations…; return nil })`: every registration inside (types, kernels, functions, aggregates, operators, casts, GiST opclasses) belongs to the extension-level component, ranked by its first registration; `""` is `22023`; a nested call scopes its own registrations; outside every call, the host's default component | `b.component("com.example/geo", (b) => { …registrations… })` (throws on error, after restoring the scope) |
| install | `Database::create_memory(MemoryOptions { environment: b.build(), ..Default::default() })` | `CreateMemory(MemoryOptions{Environment: b.Build()})` | `createMemoryDatabase({ environment: b.build() })` |

Then a query calls the function by name: `SELECT f(a, b) FROM t`. The kernel receives its call
context and the evaluated argument values (never NULL, unless the function is declared non-strict)
and returns a `Value` (or raises an `EngineError` — a Rust `Result`, a Go `error`, a TS `throw`),
exactly the surrounding idiom. Through the context ([extensibility.md](extensibility.md) §4.2.4) a
kernel charges the statement's meter, reserves scalar bytes, checks cancellation and — if declared
`stable` or `volatile` — reads the session time zone, its input collation and the transaction
clock, and — if `volatile` — the random source; an undeclared read is `38004` (step 2a of
[builtin-registration.md](builtin-registration.md)). Because a host kernel is opaque to the
engine, host functions are **outside** the built-in untrusted-query safety guarantee (CLAUDE.md §13):
a host that exposes them to untrusted SQL owns that decision; the cost gate is the one mechanical
defense, and it binds only a function that declared its cost.

A function may instead name an **engine kernel** — jed's own compiled routine for a built-in, from
the public catalog `spec/functions/kernels.toml` (`int64_add`, `text_upper`, …; listed by
`EngineKernels()`) — and is then evaluated exactly as that built-in, at its cost, with no callback
([extensibility.md](extensibility.md) §4.2.5). Its argument and result types must meet the
kernel's contract (`22023`; an unknown name is `42883`), its facts are the kernel's (a declared
fact may restate one; one that differs, weaker or stronger, is `22023`, as is any declared cost),
and an integer kernel over a host type of its class returns that type, with the type's own
out-of-range error. Such a function is inside jed's untrusted-query guarantee, as the built-in is
(step 2b of [builtin-registration.md](builtin-registration.md)).

A signature may be **generic** ([extensibility.md](extensibility.md) §4.2.6): an argument type may be
a family (`family:integer`, every member at no cost), a polymorphic pseudo-type (`anyelement`,
`anyarray`, `anycompatible`, `anycompatiblearray`, `anyrange`, `anyenum`, bound per call by
PostgreSQL's rule) or an array or range type (`text[]`, `int8range`), and the result a fixed type
(arrays and ranges too), `promoted`, `same_as_input` / `same_as_input:N` or a polymorphic type read
back from the binding. The kernel receives each argument converted to the type the call bound and
its result is checked against the type the rule decided. A result the slots cannot decide is
`42P13` at registration. Such a function cannot back an index or `CHECK` (`0A000`), nor a cast or
operator, nor use a lane or engine kernel (`22023`) (step 3a of
[builtin-registration.md](builtin-registration.md)).

A function may declare PostgreSQL's **call notation** ([extensibility.md](extensibility.md) §4.2.7):
parameter names (`f(b => 2, a => 1)`, or mixed with positional arguments first), constant defaults
for its trailing parameters (an omitted argument takes its default), and a `VARIADIC` last parameter
over an array slot, which a call fills with a spread of trailing arguments (`total(1, 2, 3)`,
collected into an array of their element type) or, with the keyword, an array (`total(VARIADIC
ARRAY[1, 2])`). Registration checks them as `CREATE FUNCTION` does (`42P13`; a default of another
type `42804`, of a family or polymorphic parameter `0A000`), and a call is matched as PostgreSQL
matches one: two functions taking it alike are `42725`. The kernel receives its parameters in
declared order (step 3b of [builtin-registration.md](builtin-registration.md)).

A kernel may read its call's **resolved types** ([extensibility.md](extensibility.md) §4.2.8):
`ArgType(i)` and `ResultType()` describe each as a read-only `TypeInfo` (kind, name, a host type's
component, an array's element or range's subtype, a composite's fields, an enum's labels), resolved
once per call so reading them allocates nothing, and `Variadic()` tells a `VARIADIC` keyword call
from a spread. A **prepare hook** runs once per call per statement execution with the call's types
and constant arguments (`ConstArg(i)`), returning a state the kernel reads through `Prepared()`;
its charges reach the statement at the call's first evaluation and its error is raised there, never
at resolve. An **`"any"`** parameter takes an argument of any type unconverted, and a `VARIADIC
"any"` one passes each spread argument as its own (at least one), or with the keyword one array.
(Step 3c of [builtin-registration.md](builtin-registration.md).)

The planner facts are the two a built-in function's catalog row carries (functions.md §15), with
the same defaults: a function may trap and does not preserve equality. Declaring `traps = false`
(and not being `volatile`) lets the planner move a `WHERE` or `ON` conjunct over the function to a
relation's scan or into a derived body; declaring `preserves_equality` too lets it move into a
grouped, `DISTINCT`, windowed or set-operation body ([planner.md](planner.md) §3.2, §3.5). A host
operator and a registered cast take their function's declarations. jed trusts them as declared: a
false one can raise an error, or split rows, that the query as written would not.

A host **aggregate** (`RegisterAggregate` / `register_aggregate` / `registerAggregate`) is
PostgreSQL's `CREATE AGGREGATE`, strict by default: argument, state and result types, an optional
initial state, a row or lane step `(state, args) → state` and an optional final `state → result`,
each step charged the declared cost. It is called wherever a built-in aggregate may be (grouped,
`FILTER`, `DISTINCT`, an in-aggregate `ORDER BY`, `OVER`). It may overload a plain aggregate
or share a host scalar's name at disjoint argument counts. It may also be non-strict (`WithStrict(false)`),
over no arguments (called `name(*)`), polymorphic, stable or volatile (`WithVolatility`, so its
step and final read the input collation and the session through their context), declared to keep
its inputs (`KeepsInputs()`, charged to query memory) and given a moving implementation for sliding
window frames (`WithMoving`, `WithMovingInitial`, `WithMovingFinal`). The folding rules, options and
registration errors are in [extensibility.md §4.2.3](extensibility.md).

### Host types, casts, operators and GiST opclasses

The same builder registers host **types** (`RegisterType` / `register_type` / `registerType`), casts
(`RegisterCast` / `register_cast` / `registerCast`; in Go it takes a `*HostCast` built by `NewHostCast`, or by
`NewEngineKernelCast` for a cast computed directly by an engine kernel, and an implicit one declares
its coercion cost with `WithCost` (default `DefaultCoercionCost`, 10); Rust `HostCast::new`,
`HostCast::engine_kernel`, `.cost(n)`, `DEFAULT_COERCION_COST`; TypeScript `{ source, target,
function | engineKernel, context, cost }`, `DEFAULT_COERCION_COST`), operators over existing binary symbols
(`RegisterOperator`; in Go it takes a `*HostOperator` built by `NewHostOperator`, or by
`NewHostPrefixOperator` for a prefix operator — Rust `HostOperator::prefix`, TypeScript `prefix: true` — and declaring its
commutator, negator and `Selectivity` class) and a default GiST operator class per type
(`RegisterGistOpclass`), additional GiST classes (`RegisterNamedGistOpclass`), and a GIN one (`RegisterGinOpclass` with `HostGinOpclass` and `GinSearchMode`; Rust `register_gin_opclass` with `HostGinOpclass` and `GinSearchMode`; TypeScript `registerGinOpclass` with `HostGinOpclassSpec` and `GinSearchMode`; builtin-registration.md §7 step 7e) — and the value API
gains a host kind (`ValHost` / `Value::Host` / `{ kind: "host" }`). A cast is registered by the component
owning its source or target type: a cast between two built-in types is `42501` in every context
(cast ownership, [builtin-registration.md](builtin-registration.md) D1; in Go, Rust and TypeScript
following — [host-types.md §5.2](host-types.md)). The contract, per-core names and errors are in
[host-types.md](host-types.md); each core ships PostgreSQL's `inet`/`cidr` as an example extension
built only on that surface (Go `hostext/inet`, Rust `jed::hostext::inet`, TS `hostext/inet`).
A type may claim a layout class other than `varbytes` ([host-types.md §2.1](host-types.md)): Go
`NewHostIntType` / `NewHostBytesType`, Rust `HostType::new_int` / `HostType::new_bytes`, TS the
registration's `class` field; an integer-class value is built and read as an integer (Go
`IntValue` / `HostIntValue` / `HostInt`, Rust `int_value` / `Value::host_int` / `as_host_int`, TS
`hostIntValue` / `.int`). A bool-class type is Go `NewHostBoolType`, Rust `HostType::new_bool`,
TS `class: "bool"`, and its value is built and read as a boolean (Go `BoolValue` / `HostBoolValue` /
`HostBool`, Rust `bool_value` / `Value::host_bool` / `as_host_bool`, TS `hostBoolValue` / `.bool`).
A type of the float32, float64, decimal, interval or jsonb class ([builtin-registration.md §7](builtin-registration.md)
step 6c item 6d) takes its class's built-in value: Go `NewHostFloatType(name, componentID,
HostFloat64|HostFloat32, input, output)`, `NewHostDecimalType`, `NewHostIntervalType` and
`NewHostJSONBType` (inputs and outputs over `float64`, `Decimal`, `Interval` and `JSONNode`), values
built by `HostType.FloatValue` / `DecimalValue` / `IntervalValue` / `JSONBValue` or by name
(`HostFloatValue`, `HostDecimalValue`, `HostIntervalValue`, `HostJSONBValue`) and read by
`Value.HostFloat` / `HostDecimal` / `HostInterval` / `HostJSONB`, a typmod by `.WithFloatTypmod` /
`.WithDecimalTypmod` / `.WithIntervalTypmod` / `.WithJSONBTypmod`; an integer-class type may declare a
stored range (`.WithStoredRange(valid)`, a decoded value it rejects XX001). TypeScript registers them
with `registerType({ name, componentId, class: "float32" | "float64" | "decimal" | "interval" |
"jsonb", input, output })` over `number`, `Decimal`, `Interval` and `JsonNode`, builds values with
`hostFloatValue` / `hostDecimalValue` / `hostIntervalValue` / `hostJsonbValue(typeName, v)`, reads
them with `hostFloat` / `hostDecimal` / `hostInterval` / `hostJsonb(v)` (`null` for another value),
takes a typmod as the registration's `typmod: { in, out, apply }` (the apply over the lane form) and
a stored range as `storedRange: (v: bigint) => boolean`. Rust has `HostType::new_float(name,
component_id, HostFloatClass::Float64 | HostFloatClass::Float32, input, output)`, `new_decimal`,
`new_interval` and `new_jsonb` (inputs and outputs over `f64`, `Decimal`, `Interval` and
`JsonNode`, each exported from the crate root), values built by `HostTypeHandle::float_value` /
`decimal_value` / `interval_value` / `jsonb_value` or by name (`Value::host_float`, `host_decimal`,
`host_interval`, `host_jsonb`) and read by `Value::as_host_float` / `as_host_decimal` /
`as_host_interval` / `as_host_jsonb` (`None` for another value), a typmod by `.with_float_typmod` /
`.with_decimal_typmod` / `.with_interval_typmod` / `.with_jsonb_typmod` and a stored range by
`.with_stored_range(|v: i64| -> bool)`.
A type may take its input and output from a named engine type codec instead of callbacks
([host-types.md §2](host-types.md), [builtin-registration.md §3.6](builtin-registration.md) item 1):
Go `NewHostCodecType(name, componentID, codec)`, the class being the codec's, and `EngineCodecs()`
listing the codecs offered (`date_io`, `bytea_io`, `timestamptz_io`, …); Rust `HostType::new_codec(name,
component_id, codec)` and `engine_codecs()`; TypeScript `registerType({ name, componentId, codec })`
and `engineCodecs()`. jed's own
types register through the same `RegisterType`, first, when a builder is created.
A `varbytes` type may instead compare by a custom key or be not comparable
([host-types.md §2.3](host-types.md)): Go `.WithKey(key)` / `.NotComparable()`, Rust
`.with_key(key)` / `.not_comparable()`, TS the registration's `key` and `comparable: false`. Any
type may declare PostgreSQL's category and preferred flag ([host-types.md §2.4](host-types.md)):
Go `.WithCategory(c)` / `.Preferred()`, Rust `.with_category(c)` / `.preferred()`, TS the
registration's `category` and `preferred`. A non-preloaded type may take PostgreSQL's type
modifier, `bounded(3)` ([host-types.md §2.5](host-types.md)), by registering `typmod_in`,
`typmod_out` and `typmod_apply` together: Go `.WithTypmod(in, out, apply)` for a bytes class and
`.WithIntTypmod(in, out, apply)` for an integer class (the function types `HostTypmodIn`,
`HostTypmodOut`, `HostTypmodApply`, `HostIntTypmodApply`), Rust `.with_typmod` / `.with_int_typmod`,
TS the registration's `typmod`. A result column's type names no typmod, as for a built-in type. Such
a type may also register a **class rule** ([host-types.md §2.5](host-types.md), format v73): the
layout class a use declared with a typmod stores in, within the registered class's lane value. Go
`.WithClassRule(rule)` with `HostClassRule func(typmod int32) HostClass` and the class built by
`HostClassOfInt`, `HostClassOfBytes`, `HostClassVarbytes` or `HostClassBool` (`HostClass.String`
names it), Rust `.with_class_rule(rule)` returning a `HostClass`, TS the registration's
`typmod.classOf` returning a `class` string. Such a type may register a **typmod-aware input**
([host-types.md §2.5](host-types.md)), PostgreSQL's `typinput(text, typmod)`, read in place of the
input followed by `typmod_apply` wherever text meets a declared typmod: Go `.WithTypmodInput(f)` /
`.WithIntTypmodInput(f)` (`HostTypmodInput func(text string, typmod int32) ([]byte, error)`,
`HostIntTypmodInput`), Rust `.with_typmod_input` / `.with_int_typmod_input`, TS `typmod.input`.
Any type but a `bool` one may register a **session-reading input** ([host-types.md
§5.1](host-types.md)), declared STABLE, which takes the kernel context (the time zone, `Collation`,
`TransactionTime`): Go `.WithSessionInput(f)` / `.WithIntSessionInput(f)` (`HostSessionInput
func(ctx *HostContext, text string) ([]byte, error)`, `HostIntSessionInput`; the input passed to the
constructor may then be nil) and, for a typmod input that reads the session,
`.WithSessionTypmodInput(f)` / `.WithIntSessionTypmodInput(f)`; Rust `.with_session_input(f)` /
`.with_int_session_input(f)` (`HostSessionInput` = `Fn(&mut HostContext, &str) -> Result<Vec<u8>>`,
`HostIntSessionInput`; the constructor's input is then never called) and
`.with_session_typmod_input(f)` / `.with_int_session_typmod_input(f)` (`HostSessionTypmodInput`,
`HostIntSessionTypmodInput`), the pure typmod input's types being `HostTypmodInput` /
`HostIntTypmodInput`; TS
`sessionInput: (ctx, text) => …` (`HostSessionInput`, `HostIntSessionInput`; `input` may then be
left out) and `typmod.sessionInput: (ctx, text, typmod) => …` (`HostSessionTypmodInput`,
`HostIntSessionTypmodInput`), the pure typmod input being `typmod.input` (`HostTypmodInput`,
`HostIntTypmodInput`) (built in every core 2026-12-11).

### Scalar allocation setting

Session options accept `max_scalar_bytes` (Rust i64), `MaxScalarBytes` (Go int64),
or `maxScalarBytes` (TypeScript bigint). The matching setters/getters are
`set_max_scalar_bytes` / `max_scalar_bytes`, `SetMaxScalarBytes` / `MaxScalarBytes`,
and `setMaxScalarBytes` / `maxScalarBytes`. Default: 64 MiB; non-positive restores
that finite default. It is independent of max_cost, and cannot be weakened from
SQL. `54P04` rejects a reservation **above** the allowance before allocation;
exact equality is allowed. See memory.md for the cumulative per-statement model,
covered scalar kernels, and frozen cursor behavior.

### Query memory setting

Session options accept `max_query_memory_bytes` (Rust i64), `MaxQueryMemoryBytes`
(Go int64), or `maxQueryMemoryBytes` (TypeScript bigint). The matching
setters/getters are `set_max_query_memory_bytes` / `max_query_memory_bytes`,
`SetMaxQueryMemoryBytes` / `MaxQueryMemoryBytes`, and `setMaxQueryMemoryBytes` /
`maxQueryMemoryBytes`. Default: **unlimited**; a positive value is a live
per-statement budget in logical bytes, and non-positive restores unlimited (the
getter reports `0`). It is independent of `max_cost`, `max_scalar_bytes`, and
`work_mem`, and cannot be changed from SQL. A reservation above the budget fails
`54P05`; exact equality is allowed. The budget is a deterministic guardrail over
the owners memory.md §4 lists as covered (today: row buffers and engine result
collectors, slice Q1; operator state, slice Q2; and a transaction's pending
writes, slice Q3 — each statement's account opens holding them, and they must
fit after every statement), not a heap or RSS limit. On a
file-backed database with a positive `work_mem`, a spill-capable operator whose
reservation the budget rejects spills instead of failing (memory.md §6.6), and a
spilling operator releases its charge as it spills. A cursor keeps the budget of the
statement that opened it; the engine-owned materializing helpers (Rust
`query_rows`, TypeScript `Statement.all()`) admit every row they collect against
it, while rows a host pulls one at a time from a cursor — including through Go's
iterators — are the host's memory.

### Committed storage setting

`max_storage_bytes` limits a database's committed storage (memory.md §8). An
**in-memory** database is measured by its logical page high-water times its page
size (§8.2); a **file-backed** database by its live pages — those reachable from
its catalog root — times its page size (§8.7), so neither free pages nor the
file's length count. It belongs to the database, not a session: set it with
`MemoryOptions { max_storage_bytes }` (Rust i64) / `MemoryOptions.MaxStorageBytes`
(Go int64) / `maxStorageBytes` (TS) on `create_memory`, with the same field of the open
options on a file `create` or `open`, with the attach source's option (Rust
`AttachSource::memory().max_storage_bytes(n)` or `AttachSource::file(p).max_storage_bytes(n)`
and their Go/TS equivalents), or later with `set_max_storage_bytes(name, n)` /
`SetMaxStorageBytes` / `setMaxStorageBytes`, where `name` is `main` or an
attachment. Every session on the handle shares it; each process sharing a file
enforces its own setting against the one persisted count. The read-only gauge
`storage_bytes(name)` / `StorageBytes` / `storageBytes` reports the measure the
limit checks. The public TS async forms are `await db.setMaxStorageBytes(name, bytes)`
and `await db.storageBytes(name)`, accepting and returning `bigint` bytes. Default:
**unlimited**; non-positive restores it. A name that is not
attached is `42704`. A commit that would grow the measure past the limit fails
`54P06` and commits nothing (an in-memory database first tries one forced
compaction); commits that do not grow the measure, and pure deletes and drops, are
always admitted. Not persisted, not transactional, and not reachable from SQL.

### Encryption at rest (credentials)

A file database may be created **encrypted** ([encryption.md](encryption.md); bytes in
[../fileformat/encrypted.md](../fileformat/encrypted.md)): pass a **credential** on `create` —
a passphrase (stretched with Argon2id) or a 32-byte key the host keeps elsewhere — and the same
credential to every later `open` and file `attach` (Rust `CreateOptions { kdf, open: OpenOptions { credential, .. }, .. }`,
`OpenOptions { credential }`, `AttachSource::file(p).credential(c)` with
`Credential::Passphrase` / `Credential::Key`; Go and TS carry the same fields on their options). The
credential is a host argument only: it is never stored, never a setting, and never reaches SQL or
an error message. An encrypted file needs a `page_size` of at least 1024.

Failures are fail-closed: a credential that does not unwrap the file's key is `28P01`, an
encrypted file opened without one `28P02`, a credential offered for a plaintext file `28P03`, a
page size below 1024 `0A000`. An in-memory database has no credential field (`MemoryOptions`,
§2.1), so it cannot be asked to encrypt. Under `locking =
auto` an encrypted database is served like any other (encrypted.md §14): every process passes its
own credential, a page client unlocks from the key block it reads through the owner, and a client
connected across a rekey gets `28P04` and reopens. Compaction and backups keep the key (encrypted.md
§13).

**Scratch encryption.** `scratch_encryption` (`Auto` | `On`; Rust `ScratchEncryption`, Go
`ScratchEncryptionAuto`/`ScratchEncryptionOn`, TS `"auto"`/`"on"`) on the create and open options
decides whether the handle seals its scratch files — sort runs, hash partitions, row spools, spilled
temp tables (encrypted.md §11). `Auto`, the default, seals them when the main database is
encrypted. It is fixed for the handle's life. An encrypted file attachment is refused (`55000`) by a
handle whose scratch files are plaintext; open the handle with `On` to attach one.

**Changing the credential.** `change_credential(name, credential, kdf)` (Rust
`Database::change_credential`, Go `DB.ChangeCredential`, TS `db.changeCredential`, awaited on the
public async API) rewraps the data
key of the encrypted file database `name` — `"main"` or a file attachment — for a new credential,
writing only the key block (encrypted.md §5), so it takes no longer than the new credential's
Argon2id, which runs before the writer gate is taken. When it returns, only the new credential unlocks
the file; if it fails partway the handle must be reopened, and exactly one of the two credentials
unlocks it (a writable open then repairs the key block). It never waits: `42704` for a name that is
not attached, `25006` for a read-only database, `55000` for an in-memory one, `28P03` for a plaintext
file, `55006` while a write transaction is open, `22023` for Argon2id parameters out of range. The
current credential is not asked for again: the handle already holds the data key. Like compaction it
is a host call, never SQL.

**Rekeying.** `rekey(name, credential, kdf)` (Rust `Database::rekey`, Go `DB.Rekey`, TS `db.rekey`,
awaited on the public async API)
rewrites the file database `name` under a new data key (encryption.md §5; bytes in encrypted.md §12):
encrypted for `credential` when one is given — rotating an encrypted file's key, or encrypting a
plaintext file — and plaintext when it is null, decrypting an encrypted file. Every tree is rebuilt
under the target layout and the result replaces the file the way compaction does, with compaction's
limits: it never waits (`55006` while a reader, a write transaction or another process has the file).
A row or index key the target cannot store, or a result over `max_storage_bytes` (`54P06`), fails
before the file is replaced. Encrypting needs a handle with `scratch_encryption = On` (else `55000`)
and a page size of at least 1024 (`0A000`). Under the page service only the owner rekeys; a client
connected meanwhile fails `28P04` at its next transaction. Other errors match `change_credential`,
and a page client's `change_credential` is `55000`. Copies of the
file made before still open with their old credential: rotation protects the file from here on. The environment's
key-entropy source draws the key material and nonces: the OS CSPRNG. The insecure seeded stream
under which every core writes identical bytes is repository tooling, not part of this API
(encrypted.md §8).
