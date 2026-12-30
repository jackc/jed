# Sessions — the configured host context

> The **session**: the explicit, stateful, capability-bearing context a host runs statements
> through. This doc un-fuses two jobs the first host API fused into `Database` — **storage
> identity** (the file / committed state) and the **configured handle** (cost ceilings, the
> entropy/clock seam, read-only, …) — and makes the second a first-class concept that also
> carries the *new* host controls — a GRANT/REVOKE-style per-table (and per-function) privilege
> model, a per-session lifetime cost budget, session bindings, a session time zone, and an
> `execute_script` convenience — over an explicit transaction state machine. It also specs a
> **library-level** multi-statement splitter (`split_statements`) that depends on neither `Session`
> nor `Database` and feeds the single-statement path. [api.md](api.md) owns the bare
> prepare/execute/row-cursor surface and the idiomatic
> per-core mapping; this doc owns the **session** above it. When a decision here changes, update
> [CLAUDE.md](../../CLAUDE.md) §3/§13, [api.md](api.md) §1/§8/§10, and [cost.md](cost.md) §6 in
> the same edit.

## 1. What this refines, and the accident it corrects

The first host API ([api.md §1](api.md)) made **`Database`** do two unrelated jobs at once:

1. **Storage identity** — the committed in-memory state plus the persistence identity (`path`,
   the monotonic `txid`, the `page_size` the file is serialized with, the buffer pool).
2. **The configured handle** — `max_cost`, `work_mem`, `read_only`, the entropy/clock sources
   ([api.md §8/§10](api.md)): per-caller policy that has nothing to do with *which file* is open.

This is the same fusion [transactions.md §1](transactions.md) already diagnosed and un-fused
once (transaction boundary vs. durability). The fix is identical in spirit: **separate storage
identity from the session context.**

- **`Database`** keeps the storage identity — `path`, `txid`, `page_size`, the committed
  `Snapshot`, the buffer pool, `synchronous` (a property of *this file's* durability), and the
  **physical read-only-file** flag ([api.md §2.1](api.md), OS-enforced, `25006` — distinct from
  session *authorization*, §5.1).
- **`Session`** is the configured, stateful context opened *over* a `Database`. It carries the
  capability envelope, the cost meters, the entropy/clock seam, session bindings, and the time
  zone; statements run on a session (autocommit) or on a `Transaction` opened from one.

Session-scoped state already exists implicitly — `currval`/`lastval` raise `55000` "before
`nextval` … in this session" ([sequences.md §6](sequences.md)). The session is simply the
explicit home that state always lacked.

An embedded application can share one database among callers. It gives each caller a session
with its own limits, privileges, time zone and optional extension bindings. Only the host sets
these inputs. Sharing a database requires no shared caller identity or SQL configuration interface.

**Update — the persistent default session was removed.** An earlier revision had a bare `Database`
own **one long-lived default session** (the "back-compat bridge" the narrative below describes).
That persistent session is **gone.** `Database` is now simply the shared core, and its bare
convenience methods (`execute`/`query`/`execute_script`/`view`/`update`) **mint a fresh session per
call** and discard it — committed data persists through the core, but no session-local state (an
open `BEGIN` block, session bindings, `currval`, session-local temp tables) carries across calls.
Durable per-connection state, and the connection-style setters/transaction calls
(`set_max_cost`/`grant`/`begin`/`commit`/`rollback`/…), live **only on an explicit
`Session`** minted with `db.session(opts)` / `read_session()` / `write_session()`. In Rust this also
let `Database` absorb the old `Send + Sync` `SharedCore` (it is now `Send + Sync + Clone` itself; the
separate `SharedCore` type and `db.core()` are gone). The sections below are kept for the design
rationale; where they say "the default session," read "a fresh per-call session, with durable state
on an explicit `Session`."

## 2. The shape and lifecycle

```
Database ─ the shared core: committed storage (Snapshot, txid) + the session minters
  │  db.execute / query / execute_script / view / update  (each mints a FRESH session, runs, drops)
  │  db.session(opts) / read_session() / write_session() ─▶ Session(s)
  ▼
Session ─ stateful: txn status · bindings · time zone · cost meters · currval · privileges
      begin / view / update  +  SQL BEGIN / COMMIT / ROLLBACK  ─▶  Idle ⇄ Open ⇄ Failed
```

### 2.1 The convenience methods, and where state lives

`Database` is the shared core and owns **no** persistent session. The bare convenience methods —
`db.execute`, `db.query`, `db.view`/`update`, `db.execute_script` (§4) — each **mint a fresh
autocommit session, run on it, and drop it**. So they are *not* stateful across calls: an open
`BEGIN` block, session bindings, the time zone, the cost meters, and `currval` do **not** carry
from one bare call to the next (committed data does — it lives on the core). For a stateful,
connection-style handle, `db.session(opts) -> Session` mints an **independent** session with its own
state and envelope (`opts` is the `SessionOptions` of §3; an absent field takes its default); the
connection-style setters (`set_max_cost`/`grant`/…) and the cross-call `begin`/`commit`/
`rollback` block live **only** there.

State ownership splits cleanly — the load-bearing rule:

- **Committed data state** — the `Snapshot` and `txid` — lives on **`Database`**, shared by every
  session and surviving all of them. An autocommit statement on *any* session publishes here, so a
  `CREATE TABLE` on one session is visible to the next ([api.md §6](api.md) committed-snapshot reads).
- **Session state** includes the transaction status (§2.2), host bindings, time zone, and
  per-statement and lifetime cost meters. Session settings and host bindings survive rollback
  (§6). Closing a session releases its reference to the bindings. Open streaming cursors
  retain theirs. [Sequence counters](sequences.md) roll back, a documented PG divergence.
  Whether the session has called `nextval` (the `55000` check) is session-local.

The default session is stateful, so a host that drives it across calls drives it from **one**
caller at a time (it carries an open `BEGIN` block, the time zone, the cost meters). For **genuine
concurrency** — many readers running alongside a writer — a host mints **additional sessions**
(`db.session(opts)` / `db.read_session()` / `db.write_session()`), each an independently-usable
per-caller handle over the one shared `Database`. This is the **converged** shape (§2.4): a
`Session` *is* the configured concurrency handle, so there is no separate `SharedDb`/`ReadHandle`/
`WriteHandle` surface — the session is both the envelope and the handle.

### 2.2 The transaction state machine

A session carries an explicit **transaction status**, mirroring PostgreSQL's three connection states:

- **`Idle`** — autocommit; each statement is its own transaction.
- **`Open{writable}`** — inside an explicit transaction.
- **`Failed`** — open but poisoned: only `ROLLBACK` / `COMMIT` (the latter acting as rollback) and
  `ROLLBACK TO` a savepoint (which returns the session to `Open`) are accepted, every other statement
  is `25P02` ([transactions.md §6, §11](transactions.md)).

There is **one** state machine with **three entry points** — this is what removes the
`BEGIN`-vs-`session.begin` overlap:

| entry point | role |
|---|---|
| SQL `BEGIN` / `COMMIT` / `ROLLBACK` | the open-ended / interactive spelling; `Idle ⇄ Open` |
| `session.begin(writable)` / `commit()` / `rollback()` | the **same** transitions, from the host API |
| `session.view(fn)` / `session.update(fn)` | **scoped sugar**: require `Idle`, open → run `fn` → commit/rollback → `Idle`; panic-safe. `fn` may not end the block itself: `COMMIT`/`ROLLBACK` through its `tx` is `2D000` ([api.md §2.2](api.md)) |

`session.begin` and SQL `BEGIN` are two spellings of one transition; the closures are the bounded,
guaranteed-to-close wrapper. Consequently the separate **`Transaction` object** the first
[api.md §6](api.md) draft carried **collapses**: statements run *on the session*, and a
`Transaction` is at most optional per-core RAII sugar (Rust rollback-on-drop) driving the session —
never an independent state holder ([api.md §2.2/§6](api.md) are revised to match when S1 lands, §10).

**Can a session sit in a transaction indefinitely?**

- Via `view` / `update`: **no** — the transaction's lifetime *is* the closure; it cannot outlive `fn`.
- Via `BEGIN` (SQL or `session.begin`): **yes, open-ended** — until `COMMIT` / `ROLLBACK` / `close`.
  Intended for interactive use (the CLI/REPL), but a **writable** open transaction holds the
  single-writer lock ([transactions.md §10](transactions.md)) and **starves every other writer**
  while held. The guard is the Bucket-A **`idle_in_transaction_timeout`** setting (§3; PG's
  `idle_in_transaction_session_timeout`): an open transaction idle past the bound is auto-rolled-back
  and the session returned to `Idle` (`25P03`). Default off (unbounded), like the cost ceilings;
  enforcement is a deferred slice (§11).

**Autocommit and the implicit script transaction are the same mechanism.** A single statement on an
`Idle` session wraps that one statement in a transaction; `execute_script` (§4) on an `Idle` session
wraps the *sequence*. The multi-statement path is **not** a new transaction concept — it is
autocommit generalized to a statement sequence. A statement (or script) run while the session is
already `Open` simply joins that transaction.

### 2.3 Close, and the shared handle

`session.close()` releases the session and **rolls back any open transaction it owns** (mirroring
[api.md §2.3](api.md)); the underlying `Database` and other sessions over it are unaffected.
Idempotent. Closing the default session closes the `Database`.

The earlier refinement specified the settings/state layer separately from the `SharedDb` /
`ReadHandle` / `WriteHandle` concurrency surface ([api.md §2.5](api.md)). §2.4 **converges** the
two: a `Session` *is* the per-caller concurrency handle, so a read-only session is what a
`ReadHandle` was and a writable session what a `WriteHandle` was — one type, one surface.

### 2.4 Convergence: `Database` is the shared core, `Session` is the concurrent handle

The first concurrency surface (api.md §2.5) was a *separate* `SharedDb` that minted `ReadHandle` /
`WriteHandle`, each wrapping a private single-threaded `Database`, while `Session` (the envelope
above) ran by **swapping** into a `Database`'s one default-session slot — two parallel surfaces for
what is conceptually one thing: *a configured, isolated, per-caller handle.* They **converge into
two types**, eliminating the third:

```
Database ─ THE SHARED CORE (cheap to clone/share across threads):
  │          committed cell (the file root) · single-writer gate · reader watermark
  │          · storage identity (path · page_size · pager/buffer-pool)
  │ owns one default Session (back-compat)      db.session/read_session/write_session(opts)
  ▼                                                          │ mint additional
default Session ──────────────── Session ◀──────────────────┘
   a per-caller handle = the envelope (§3) + a private Engine (committed snapshot / working set /
   open tx) + an access mode. Independently usable; readers run concurrently with the one writer.
```

- **`Database` absorbs the shared core.** It *is* what `SharedDb` was — the committed-root cell
  (the file `Snapshot`, transactions.md §8/§10), the single-writer gate, and the live-reader
  watermark — fused with the **storage identity** (§1:
  `path`, `page_size`, the pager/buffer-pool). It is **cheap to clone and safe to share across
  threads**, and it is what `new` / `open` / `create` return ([api.md §2.1/§2.5](api.md)). The
  old single-threaded executor handle named `Database` is **renamed `Engine`** — an internal type a
  `Session` owns privately; it is never the host surface.
- **`Session` absorbs the per-caller handle.** A session owns a private `Engine` (its committed
  snapshot / working set / open transaction) plus the §3 envelope plus an **access mode**. Because
  each session runs on its *own* `Engine`, the `activate`/swap mechanism **is deleted** — additional
  sessions no longer run sequentially by borrowing one slot; they are genuinely independent. A
  read-only session pins an immutable snapshot and is never blocked by, nor blocks, the writer; a
  writable session takes the single-writer gate (below). This is the `ReadHandle`/`WriteHandle`
  fold-in the prior refinement deferred.

**The lazy-gate lifecycle (the unified, PG-like rule).** A session does not hold the write gate for
its life; it acquires it only to write, mirroring a PostgreSQL backend:

Writable completion publishes only changed main/attachment domains (transactions.md §2.1).
Empty, SELECT-only, and temp-only writable blocks leave main's version and durable bytes unchanged.
An attachment-only commit publishes its roots without persisting main. Writer-gate/pin cleanup
always runs, including when no publication is needed.

- **Autocommit read** — pins the *latest* committed snapshot for that one statement; no gate. (Each
  autocommit statement sees the newest committed state, PG-faithful.)
- **Autocommit write** — acquires the gate → captures committed as a working set → applies →
  publishes changed roots (advancing main’s version only when main changed) → **releases** the gate. Per-statement, so an
  idle writable session holds nothing and never starves other writers.
- **`BEGIN`** — pins one snapshot for the block and registers it in the watermark; acquires the gate
  **lazily on the block's first write** (or eagerly at `BEGIN READ WRITE`), holding it until
  `COMMIT`/`ROLLBACK`. A long-held writable block starves other writers — exactly the case
  `idle_in_transaction_timeout` (§3) guards.
- **`db.read_session()` (READ ONLY)** — pins a stable snapshot for its life, registers in the
  watermark, **never** takes the gate; a write through it is `25006`. `db.write_session()` /
  `db.session()` default to READ WRITE (lazy gate as above). The access mode is the §3 read-only
  property, now carried by the session. Go spells both as a `Session` with a read-only or read-write
  `Begin` ([api.md](api.md) §11.8).
- **Second concurrent writer** — **blocks** until the holder releases (Rust/Go true threads) or is
  rejected **`25001`** (TS, which cannot block its one thread). Unchanged from api.md §2.5.

**The default session is the back-compat bridge.** `Database` owns one long-lived default session
and `db.execute`/`db.query`/`db.begin`/`db.status`/`db.execute_script` delegate to it (§2.1), so the
single-handle surface — and every conformance harness, example, and the web worker bridge that uses
it — is **unchanged**. The default session is a writable session under the lazy-gate rule, so its
autocommit writes take the gate per statement and coexist with additional sessions. The two former
surfaces are now one: today's "bare `Database` + its default session" *is* the single-handle path;
today's `SharedDb.read()/write()` *are* `db.read_session()/write_session()`.

**File-backed sessions add two correctness requirements** absent in-memory (where snapshots are pure
COW structure-sharing): (a) the **pager/buffer-pool must be safe under concurrent reader page-faults
running alongside a committing writer** (the gate serializes writers, but readers fault pages
concurrently); (b) **page reclamation must be watermark-gated** — the commit allocator must not reuse
a free-list page still referenced by a live reader's pinned snapshot (transactions.md §8 earmarked
the watermark for exactly this; it goes live here). TS is unaffected by (a) — no threads.

**Per-core reality differs, by design** (CLAUDE.md §2 — best experience per language, not uniform
parallelism): Rust and Go give true OS-thread parallelism (reader threads run while a writer
commits); TS gives snapshot **isolation** across async interleavings (a pinned reader sees one stable
version even as a writer commits between its calls), minus the parallelism, with a second writer
**rejected `25001`** rather than blocked.

**Testing is unchanged in kind** (transactions.md §10): logical transaction/visibility semantics stay
in the **shared corpus** (the `# format: concurrency` schedules run byte-identically over the new
API); the scheduling-dependent mechanism — reader-doesn't-block, writer-exclusive, watermark
tracking, `25006`/`25001` — stays in **per-core tests** (Rust/Go fan out real threads under the race
detector; TS asserts isolation across interleaved calls). The corpus and its results do **not**
change; only the harness *driver*'s API calls migrate (`SharedDb`→`Database`, `read()/write()`→
`read_session()/write_session()`).

## 3. The two buckets — what a session carries

`SessionOptions` splits cleanly into two kinds of setting, and the distinction is **load-bearing
because they have different conformance contracts**:

| setting | bucket | default | affects | corpus |
|---|---|---|---|---|
| `default_privileges` | A — envelope | `{SELECT,INSERT,UPDATE,DELETE}` | per-table DML ops permitted on *every* table (`42501`) | `# default_privileges:` |
| `grant` / `revoke` | A — envelope | empty | per-table & per-function privilege deltas (`42501`) | `# grant:` / `# revoke:` |
| `allow_ddl` | A — envelope | on | whether DDL (schema changes) is permitted (`42501`) | `# allow_ddl:` |
| `allow_host_kernels` | A — envelope | `allow_ddl`'s value | whether `CREATE FUNCTION` may bind a host kernel ([builtin-registration.md](builtin-registration.md) D12; `42501`) | `# allow_host_kernels:` |
| `max_cost` | A — envelope | `0` (unlimited) | per-statement abort (`54P01`) | `# max_cost:` (existing) |
| `max_sql_length` | A — envelope | 1 MiB | parse-size abort (`54000`) | `# max_sql_length:` (existing) |
| `lifetime_max_cost` | A — envelope | `0` (unlimited) | per-session cumulative abort (`54P02`) | concurrency-style schedule |
| `idle_in_transaction_timeout` | A — envelope | `0` (off) | auto-rollback of an idle open txn (`25P03`, §2.2) | ordered schedule *(deferred, §11)* |
| `lock_timeout_ms` | A — envelope | `0` (no deadline) | writer-gate wait, local or the page-service owner's (`55P03`, locking.md §7.1) | real-process coordination suite |
| `commit_durability` | A — envelope | `visible` | whether the session's commits wait for the local durable floor (`visible`, `local`; validated-cow.md §4.2); results never depend on it | per-core host tests, simulation `flush` step |
| `work_mem` | A — envelope | 256 MiB | *when* an operator spills (never results) | invariant (spill.md §6) |
| `max_scalar_bytes` | A — envelope | 64 MiB | cumulative scalar allocation per statement (`54P04`) | `# max_scalar_bytes:` |
| `max_query_memory_bytes` | A — envelope | `0` (unlimited) | live row-buffer and operator-state memory per statement (`54P05`, memory.md) | `# max_query_memory_bytes:` |
| host bindings | B — semantic | none | host kernels (§6.1) | layouts test extension |
| `time_zone` | B — semantic | `UTC` | `timestamptz`↔`date`/`text` casts, `AT TIME ZONE` | `# timezone:` |
| random / clock source | B — semantic | OS draws | generator values (entropy.md) | `# seed:` / `# clock:` (existing) |

The coarse **physical** read-only file / `BEGIN READ ONLY` transaction (`25006`) is a
`Database`/transaction property, **not** a session setting (§5.1); a read-only *session* is
expressed in the privilege model as `default_privileges = {SELECT}` + `allow_ddl = off`.

- **Bucket A — the safety/authorization envelope.** Governs what a statement is *allowed* to do;
  violations are deterministic errors. This is the **untrusted-query envelope** (CLAUDE.md §13)
  made concrete (§5): a session granted only `SELECT` on the tables it needs (`default_privileges`
  + per-table `grant`) + per-statement-capped + lifetime-budgeted is exactly what a host wraps
  around adversarial SQL.
- **Bucket B — semantic settings.** Feed query *results*, so they are part of the conformance
  contract and must be deterministic and byte-identical across cores (§6). They make the session
  the engine's **fourth host seam**, alongside storage, cost, and entropy/clock (§6).

`work_mem` sits in A by housekeeping (it is an envelope/resource knob) but, like `max_cost`,
**never changes what a query observes** ([spill.md §6](spill.md)) — only when an operator spills.

## 4. Multi-statement input — the splitter, not a buffering batch

Until now jed is strictly single-statement per call ([cost.md §7a](cost.md)). A host still needs to
run a *string of several statements* — a migration, a data import, a `.sql` file. The obvious shape
— an `execute_batch(sql) -> Vec<Outcome>` that buffers every statement's result rows — is **wrong**:
materializing all results *simultaneously* is an unbounded buffer, so the multi-statement interface
would itself violate the §13 "cannot exhaust resources" guarantee. There is therefore **no
simple-protocol batch executor.** The engine provides a **library-level primitive** (no `Session`,
no `Database`) and one thin **session convenience** built on it; the host owns the policy.

### 4.1 The primitive — `split_statements`, a library-level statement iterator

```
split_statements(sql) -> Iterator<Item = StatementSpan>   # top-level core export; no Session/Database
```

A pure, streaming **statement splitter** that operates on a **string and nothing else** — it
depends on neither `Session` nor `Database`, so it is a **top-level core export** (conceptually part
of the parser/lexer surface, [grammar.md](grammar.md)), callable before any database is even opened.
It is documented *here* because the multi-statement *use case* is, not because it belongs to the
session. It scans the input at the **lexer level** — respecting string literals, dollar-quoted
strings, and line/block comments, so a `;` inside them is never a boundary — and **yields one
statement's source text at a time**, lazily. Empty spans (a trailing `;`, blank/comment-only text
between separators) are **skipped**. It allocates **no parse tree** (an O(n) scan) and buffers
**nothing** across statements. Each `StatementSpan` carries its source text and byte offset (for
error reporting).

This is the whole new mechanism. **Execution is unchanged** — the host feeds each span to the
existing single-statement path (`session.execute` / `session.query` / `session.prepare`), so every
existing bound applies per statement *for free*: `max_sql_length` and the `54001` depth limit at
each parse, `max_cost` (`54P01`) per statement, the `lifetime_max_cost` budget (`54P02`) across the
run, the privilege checks (`42501`), and the streaming `Rows` cursor for results. **The host owns
the policy** — wrap the loop in one transaction or autocommit each, drain a statement's rows or drop
them — because it is just a loop over normal single-statement calls:

```
for stmt in split_statements(sql) {
    let rows = session.query(stmt.text());   // or .execute; consume or ignore — the host's call
}
```

The splitter's boundary correctness (a `;` inside a string / dollar-quote / comment is not a split)
is a lexer detail, **per-core unit tested**; it adds no SQL semantics, so it is not itself in the
shared corpus (the *behavior* of what the host runs already is).

### 4.2 The convenience — `session.execute_script`, the migration path

The dominant case — "run this script; I only care that it succeeded, not the rows" — gets a thin
helper so it is a one-liner:

```
session.execute_script(sql) -> ScriptSummary   # split + run each in order, discard result rows
```

It calls the library-level `split_statements` and runs each statement on the session, **discards result-set rows**
(keeping only counts), and — when the session is `Idle` — wraps the run in **one implicit
transaction**, all-or-nothing: any statement's error stops the run, rolls the implicit transaction
back, and returns that `EngineError`. A script run while the session is already `Open` **joins**
that transaction (no wrapper, no auto-commit — the caller's block stays open and owns the boundary,
so a mid-run error leaves the block `Failed` for the caller to roll back). `ScriptSummary` is
**`O(1)`, not `O(rows)`** — `{ statements_run, rows_affected_total, cost }` (`rows_affected_total`
sums only the DML command-tag counts — a `SELECT` contributes to neither it nor, by itself, an
error) — so memory is bounded by construction (one statement's transient result at a time,
discarded), and `lifetime_max_cost` (when it lands) bounds the total work.

**v1 narrowing — transaction control inside a script is `0A000`.** Because the implicit wrapper owns
the transaction boundary, an explicit `BEGIN` / `COMMIT` / `ROLLBACK` (or `START TRANSACTION`) or
savepoint statement (`SAVEPOINT` / `RELEASE` / `ROLLBACK TO` — PostgreSQL likewise rejects a
savepoint in its implicit multi-statement block) **inside** an `execute_script` run is rejected **`0A000 feature_not_supported`**, aborting
the run (and rolling the implicit wrapper back). The PG-simple-query **partitioning** semantics —
where an in-script `COMMIT` would partition the run into separately-committed segments and an
in-script `BEGIN` would open a nested explicit block — is a deferred follow-on (§11); the implicit
wrapper coexisting with in-script `BEGIN` is the subtlety that defers it. A host that needs
self-managed transactions in a multi-statement run writes the explicit §4.1 `split_statements` loop
instead, which has no wrapper and runs each statement under the session's own state.

A host that *does* want rows from a multi-statement run does **not** call `execute_script` — it
writes its own §4.1 loop and consumes the cursors it cares about. `execute_script` is **host-API
surface** (like `open`/`commit`/`close` and the §2 session methods), so its behavior — all-or-nothing
when `Idle`, join-when-`Open`, error-stops-the-run, the `0A000` control-statement gate, the
`ScriptSummary` counts — is **per-core unit tested**, the same way S1's session machine is
(CLAUDE.md §10: the single-statement corpus cannot *call* `execute_script`, and the transaction
*atomicity* it rests on is already corpus-covered by the transactions suite). The splitter's
boundary correctness (§4.1) is likewise per-core unit tested.

## 5. The safety envelope (bucket A)

The host is the policy decision point. CLAUDE.md §3 deletes in-database users/roles/RBAC, so
authorization is **not** a permission catalog — it is a capability envelope the host configures on
the session and the engine *mechanically enforces*. This is the host-extension boundary in the
other direction: the engine provides the containment mechanism; the host decides the policy.

### 5.1 The transaction access mode (`25006`) — distinct from privileges

The coarse "this transaction cannot write *anything*" gate stays exactly as it is: a **physically
read-only file** (`Database::open(read_only)`, [api.md §2.1](api.md), OS-enforced — no write
access at all) or a **`BEGIN READ ONLY`** transaction ([transactions.md](transactions.md)) raises
**`25006`** (PG hot-standby behavior) on **any** write, DML or DDL. It is a property of the *file*
/ *transaction*, **not** of authorization, so it is a `Database`/transaction concern, not a
session setting.

The session-level read-only/read-write *option* the first draft carried is **replaced** by the
fine-grained **privilege model** of §5.3: a read-only session is one whose `default_privileges`
is `{SELECT}` (and `allow_ddl` off), so a write resolves to **`42501`** (authorization) rather
than `25006` (access mode). The two gates are **orthogonal and compose** — a write succeeds only
if the transaction is writable (`25006` otherwise) **and** the session holds the privilege
(`42501` otherwise). A writable file may host sessions of any privilege shape.

### 5.2 Per-statement cost ceiling (relocated)

`max_cost` is the existing per-statement ceiling ([api.md §8](api.md), [cost.md §6](cost.md)) —
at the first bounded checkpoint that reaches or exceeds it, execution aborts `54P01`. Unchanged except
that it lives on the session.

### 5.3 Privileges — the GRANT/REVOKE model

Authorization is **per-object, per-operation**, mirroring PostgreSQL `GRANT`/`REVOKE`. CLAUDE.md
§3 deletes in-database users/roles, so these grants are **not** a privilege catalog — the *host*
holds them on the session and the engine mechanically enforces them. One privilege set per object
kind, exactly PG's:

- **Tables** — the four DML privileges **`SELECT`**, **`INSERT`**, **`UPDATE`**, **`DELETE`** (PG's
  table privileges, minus `TRIGGER` and `REFERENCES`, which jed has no feature for, and `TRUNCATE`,
  whose statement needs `DELETE` instead: it removes the same rows).
- **Functions** — a single **`EXECUTE`** privilege (PG's function privilege).

The session expresses authorization in three layers — the analogue of `GRANT … ON ALL TABLES`
plus per-object `GRANT`/`REVOKE`:

1. **`default_privileges`** — the table-privilege set granted to **every** table (the "all tables"
   default). Default = all four, so a fresh session behaves as today. **This replaces the
   read-only/read-write boolean:** a read-only session is `default_privileges = {SELECT}`. Functions
   default to **`EXECUTE` granted on all**.
2. **`grant`** (the *whitelist*) — `grant[T]` adds privileges to a specific table *beyond* the
   default; `grant[F]` re-grants `EXECUTE` on a function the default withheld.
3. **`revoke`** (the *blacklist*) — `revoke[T]` withholds privileges from a specific table;
   `revoke[F]` withholds `EXECUTE` on a function.

**Effective privilege** for an operation `OP` on object `X`:

> `OP ∈ ( default(kind of X) ∪ grant[X] ) \ revoke[X]`

**revoke takes precedence over grant** (deny wins — order-independent, the safe default). The old
allow-list / deny-list shapes fall out as special cases: a function *allow-list* is "`EXECUTE`
default-off + per-function `grant`"; a *deny-list* is "default-on + per-function `revoke`."

**Which privilege a statement requires** (PG-faithful):

- **`SELECT`** on every table whose **columns it reads** — `FROM`/`JOIN` tables, subquery and
  scalar-subquery tables, an `INSERT … SELECT` source, and the columns an `UPDATE`/`DELETE` reads
  in its `WHERE` / assignment RHS / `RETURNING`. An `INSERT` reads its target when it has an `ON
  CONFLICT` conflict target (the arbiter columns — a column list or `ON CONSTRAINT`) or a
  `RETURNING` that references a column (`*` included); a target-less `ON CONFLICT DO NOTHING` and a
  column-free `RETURNING 1` read nothing. An `UPDATE`/`DELETE` follows the same column rule: a
  `WHERE true`, a `RETURNING 1`, or a constant-only `SET` reads nothing, so the write privilege
  alone suffices; a column reference in any of those positions needs `SELECT`. These are
  PostgreSQL's rules, at table granularity. One **conservative narrowing**: a subquery in a
  `WHERE` / `RETURNING` / assignment RHS is taken as a read of the target whether or not it is
  correlated (the preflight walks the unresolved tree), so `DELETE FROM t WHERE (SELECT 1) = 1`
  needs `SELECT` on `t` where PostgreSQL does not; the subquery's own tables need `SELECT` as usual.
- **`INSERT` / `UPDATE` / `DELETE`** on the statement's **write target**. A statement that both
  reads and writes a table needs both privileges: `UPDATE t SET … WHERE …` requires `UPDATE` *and*
  `SELECT` on `t`; a bare `INSERT INTO t VALUES …` (no read) requires only `INSERT`. `INSERT … ON
  CONFLICT … DO UPDATE` also requires `UPDATE` (and, through its conflict target, `SELECT`).
  `UPDATE … FROM` and `DELETE … USING` require `SELECT` on the target beside the write privilege, as
  `MERGE` does, and `SELECT` on their source tables. `TRUNCATE` requires `DELETE` on every table it
  empties, those `CASCADE` adds included.
- **`EXECUTE`** on every **named function** the statement calls. Built-in *operators* are **not**
  gated — they are pure and unavoidable (CLAUDE.md §13); the function privilege is most useful for
  pinning determinism (revoke `uuidv4`/`now()`) or disabling set-returning functions. Every
  expression position counts, not only a call's argument list: select items, `WHERE`, `JOIN … ON`,
  `GROUP BY`, `HAVING`, `ORDER BY` (of a query or set operation), an aggregate's `FILTER`, its
  `WITHIN GROUP` and in-aggregate `ORDER BY` keys, a window's `PARTITION BY`, `ORDER BY`, and frame
  offsets (inline or through a named `WINDOW`), `FROM`-clause function arguments, `VALUES` rows,
  `JSON_TABLE`'s context item and path, subqueries at any depth, CTE bodies (writable ones
  included), `RETURNING`, and `ON CONFLICT DO UPDATE`'s `SET` and `WHERE`. The same walk also finds
  the tables those positions read, and the `nextval`/`setval` calls that make a read a write (§5.1).
  It also includes functions reached indirectly through a **catalog expression** the statement makes
  the engine evaluate, as PostgreSQL checks them against the current user: the column default an
  `INSERT` fills (an omitted column, a `DEFAULT` slot, `DEFAULT VALUES`) or `SET x = DEFAULT`
  assigns (in `UPDATE` or an `ON CONFLICT DO UPDATE` action), and the `CHECK` constraints and stored
  generation expressions ([generated-columns.md](generated-columns.md)) of an
  `INSERT`/`UPDATE`/upsert target. Every generation expression of the target counts, even one the
  statement does not recompute (an `UPDATE` that assigns none of its columns), which keeps the check
  static. Through an updatable view these are the base table's
  ([views.md](views.md) §15.4). Privilege preflight walks those selected expressions before any row
  is evaluated, so the check is static: a write that touches no row still needs them. Index
  expressions and partial-index predicates are not checked (nor are they in PostgreSQL, whose index
  maintenance runs no permission check), and foreign-key actions check nothing against the writer
  (PostgreSQL runs them as the table's owner).

**DDL** (CREATE / DROP / ALTER of tables, indexes, types, sequences) is **not** a per-table
privilege — jed has no schema/owner model (§3) — so a session capability **`allow_ddl`**
(default **on**) governs it; a denied schema change is `42501`. A finer per-object CREATE/ownership
privilege is a deferred follow-on (§11), with **one split already designed**: temporary-table DDL
(temp-tables.md §5). Because a temp table is bounded, never-durable scratch space a host *wants* to
expose to an otherwise-untouching untrusted session, `allow_ddl` splits by the **kind** of relation
the statement targets into two gates — **`allow_ddl`** (persistent DDL, the existing gate, name and
default unchanged) and **`allow_temp_ddl`** (session-local temp DDL). The new gate **defaults to
`allow_ddl`'s value**, so existing callers are unaffected and the §5.3 default-deny posture holds; the
untrusted-scratch pattern is `allow_ddl = off` + explicit `allow_temp_ddl = on`. (A third gate,
`allow_shared_temp_ddl`, for a database-wide shared temp kind, was briefly shipped and then removed —
temp-tables.md §13, attached-databases.md §6.)

**Function definitions** (`CREATE` / `DROP` / `ALTER FUNCTION … LANGUAGE internal`,
[builtin-registration.md](builtin-registration.md) D12) are DDL under `allow_ddl`. A definition that
binds a **host kernel** (one whose name is outside jed's reserved component, registered with
`RegisterKernel`) additionally needs the capability **`allow_host_kernels`** (bucket A; default
**`allow_ddl`'s value**, as `allow_temp_ddl`'s is; `SessionOptions.AllowHostKernels`,
`Session.SetAllowHostKernels`); off, such a `CREATE FUNCTION` is `42501` ("binding host kernel … is
not permitted in this session"). One binding a jed engine kernel (`int64_add`) needs `allow_ddl`
alone, since those keep jed's guarantees. Calling a defined function needs neither: only `EXECUTE`,
as any function. Only a kernel registered by name is visible to SQL, so the envelope needs no
allow-list. The corpus runner's `# allow_host_kernels: on|off` directive sets it for one record.
`CREATE` / `DROP OPERATOR`, `AGGREGATE` and `CAST` (step D12b) are DDL under `allow_ddl` alone:
`allow_host_kernels` is not transitive, since an operator, aggregate or cast uses a function whose
binding was already permitted (corpus `ddl/create_aggregate_host_jed.test`).

**`ANALYZE` (P9)** is SQL-reachable maintenance that reads every requested target-column value and
publishes planner metadata. It therefore requires target-table `SELECT` **and** `allow_ddl`, is a
write for transaction/read-only classification, and adds no separate PostgreSQL-style `MAINTAIN`
privilege in this slice ([statistics.md](statistics.md) §1). The same `allow_ddl` gate applies to a
temporary target; `allow_temp_ddl` controls temporary schema creation/removal, not durable planner-
metadata authority. A host that wants ANALYZE without general DDL can run it through a separately
trusted session; splitting a maintenance capability is deferred. **`REINDEX`** follows the same rule
([indexes.md](indexes.md) §10): `INDEX`/`TABLE` need `allow_ddl` and `SELECT` on the target table (an
index's owning table), `DATABASE`/`SYSTEM` need only `allow_ddl`, and a temporary target is not moved
to `allow_temp_ddl`. **`REFRESH MATERIALIZED VIEW`** is maintenance too: it needs `allow_ddl` and `EXECUTE` on the
functions the stored body calls, but not `SELECT` on what the body reads, which was checked when the
materialized view was created ([materialized-views.md](materialized-views.md) §8).

The capability envelope governs the **SQL surface** only. Privileged **host-API** maintenance ops —
building the environment (loading Unicode data, [environment.md](environment.md)), `db.set_default_collation`, and `db.upgrade_collations()` (the COLLATION
UPGRADE migration, [collation.md §12](collation.md)) — are **not SQL-reachable**, so they sit
**outside** this envelope entirely: no `allow_ddl` gate applies, and an untrusted query can never
trigger them ([collation.md §11](collation.md), CLAUDE.md §13). The host decides when to call them.

**Enforcement** is at **name resolution**, after a name resolves to a catalog object: a missing
privilege raises **`42501 insufficient_privilege`** — PostgreSQL's own permission-denied code
(messages "permission denied for table t" / "for function f"), matched byte-exactly on the
catalog name (a grant's table or function name is a host-API name, taken verbatim — grammar.md §3). The error is **explicit** — the caller learns the object exists but the
operation is off-limits (the chosen behavior over hiding existence behind `42P01`); a host wanting
to hide schema existence from adversarial callers layers that above the engine.

Deterministic and corpus-tested via the GRANT-shaped directives **`# default_privileges:`**,
**`# grant:`**, **`# revoke:`**, and **`# allow_ddl:`** (§6, §9). Capabilities: `session.privileges`
(tables + functions), `session.allow_ddl`. **v1 narrowings (relax later):** base-table and
named-function names only (not PG's per-*column* `GRANT`); `allow_ddl` is one boolean (no
per-object CREATE/ownership privilege); function `EXECUTE` defaults **on**, so only `revoke` disables
a function (the deny-list — `revoke uuidv4`/`now()` to pin determinism). A function *allow-list*
(default-off + per-function `grant`) is the symmetric shape but needs a function-default toggle the v1
`SessionOptions` (which carries only the *table* `default_privileges`) does not expose; deferred (§11).

**`CREATE TABLE … AS`** ([create-table-as.md](create-table-as.md) §4) is `CREATE TABLE`'s DDL gate
(`allow_ddl`, or `allow_temp_ddl` for a temp table) plus everything its query needs — `SELECT` on what
it reads, `EXECUTE` on what it calls — as PostgreSQL checks it when the query runs. `WITH NO DATA`
never runs the query, so it needs nothing on what the query names, and the new table needs no
`INSERT` to be filled (PostgreSQL 18 checks none).

**Views** ([views.md](views.md) §9). A view is a relation for privilege purposes: grants and
`default_privileges` name it like a table. Reading a view needs `SELECT` on the view only; the
relations its body reads are not checked against the reading session (PostgreSQL's default view
semantics, with the "owner" check done once at `CREATE VIEW`: the creating session needs
`allow_ddl` and `SELECT` on every relation the body reads). Function `EXECUTE` inside a view body is
checked against the reading session, and so is `EXECUTE` on the functions a read or written table's
**virtual generated columns** call ([generated-columns.md §5.6](generated-columns.md)). So a host can
expose some rows or columns of a table through a view to a session that has no grant on the table. Writing through an updatable view
([views.md](views.md) §15.4) is checked like a table: the writer's `INSERT`/`UPDATE`/`DELETE` (and
`SELECT` when it reads view columns) on the view, nothing on the base relation. A host can thus expose
a writable subset of a table too.

### 5.4 Session lifetime cost budget

✅ **Landed (all 3 cores, §10 slice 4).** `max_cost` bounds **one statement**; `lifetime_max_cost`
bounds the **whole session**. The session
holds a running cumulative cost total; **every** statement (autocommit, batch, or in a
transaction) accrues its metered cost into it. Semantics, mirroring the per-statement ceiling so
the two gates compose:

- Each unit accrues to the session **once**, at the work site. When a nested
  execution uses the same session, its parent includes that cost in the
  statement and checks the statement ceiling without incrementing the
  session again. This includes inline relations, correlated subqueries,
  DML sources and preliminary work such as converting a column default.
  Conversely, work computed on a detached meter must reach the session
  when its cost is accepted. This prevents both premature budget exhaustion
  and missed charges when the physical execution path changes.
- `lifetime_max_cost <= 0` (the **default**, `0`) ⇒ **unlimited** (the cumulative total is still
  tracked and readable, nothing aborts).
- `lifetime_max_cost > 0` ⇒ at the first bounded checkpoint that reaches the **session's cumulative** limit,
  the running statement aborts with **`54P02 session_cost_limit_exceeded`** (a new jed-specific
  `P`-subclass code, sibling to `54P01`). A statement aborts at whichever ceiling it reaches
  first — its own `max_cost` (`54P01`) or the session budget (`54P02`).
  Ties go to the statement. A final batch can run past the threshold. Direct charges
  debit only the remaining room under both limits ([cost.md §6](cost.md)). This bounds
  runaway work without making the meter a precise measure of CPU time.
- The budget is a monotonic allowance: an aborted statement's **partial** cost still counts
  (the work happened), and once the budget is spent **every** further statement on the session is
  rejected `54P02` at admission (it cannot accrue). The meter is **session state, not snapshot
  state**, so it does **not** roll back when an aborted statement (or an explicit `ROLLBACK`)
  undoes the statement's *effects* — the compute was spent regardless. This is the clean
  "this session has a total compute allowance" model for a multi-tenant / untrusted host.

Determinism: the cumulative total is a deterministic function of the statement sequence against a
given database (each statement's cost is already deterministic and cross-core — [cost.md §1](cost.md)),
so the abort point is itself deterministic and cross-core identical. It is asserted with a
concurrency-style ordered schedule (a sequence of statements on one session, asserting the
`54P02` abort after a known cumulative cost), not the single-record `# cost:` directive (which
is per-statement). Capability: `session.lifetime_cost`.

## 6. Semantic settings (bucket B) — the fourth host seam

Semantic settings can affect query results. Built-in behavior must be byte-identical across
cores given the same inputs (CLAUDE.md §8). jed never reads the OS locale or time zone.
Host bindings hold native values. For a cross-core extension the host supplies equivalent
inputs and behavior in each language under [extensibility.md §2](extensibility.md).

**A distinction from the clock/entropy seam.** The clock/entropy seam's *production* default
reads the nondeterministic OS (so it earns determinism-ledger entries — `now-clock`,
`uuidv4-entropy`). The session-settings seam's default is a **fixed deterministic value** (`UTC`,
no host bindings), so it needs **no** exception-ledger entry: it is the seam discipline
(host supplies it, injected for tests) *without* the nondeterminism. A host that points the time
zone at the OS zone owns that determinism consequence (the host-extension boundary, CLAUDE.md §13).

### 6.1 Typed host session bindings

An extension or the application creates an opaque **session key** for a native value type. Each key has
its own identity, independent of the value type, component, function name and registration order.
Kernels can share a key deliberately. An extension can keep its key private and expose just a
helper that binds a validated value. The host supplies the resulting heterogeneous collection in
the session options. Duplicate keys and invalid bindings fail with `22023` before the session is
used. No key registration or global directory is needed in the core.

- The association of key to value is fixed at session creation. A read of an unbound key
  reports absence, distinct from zero or a null payload. A key may instead supply a synchronous
  initializer with no arguments. Its first permitted read in the session creates and retains the
  value. An explicit binding always wins. Initialization runs once per session, including across
  transactions and cursors. A speculative read that would initialize a value abandons prefetch
  and waits for real evaluation. Initializers must return a value and may not reenter jed.
- Each session, including a transient one, has its own store. Reusing options never shares lazy
  state. The engine captures the supplied associations without deep copying host objects. Hosts
  can deliberately share references. Host-owned mutable state follows the function's volatility
  contract. A cache may affect the work done by a stable function only if its results, errors
  and declared accounting stay the same. Observable mutations require volatile execution.
- The executing session supplies the store. Prepared plans never retain it. A streaming cursor
  keeps the same store alive even if the session handle is released. Rollback has no effect on
  bindings or initialized state. Nothing is serialized in the database, catalog or query plan.
  The host owns the storage and lifetime of any external resources its values reference.
- Only execution callbacks that can read stable session inputs may look up a key, under the
  existing [context checks in §4.2.4](extensibility.md).
  An immutable registration fails with `38004` even for a missing key. Prepare hooks and type
  input callbacks reject the operation with `0A000`. Ordinary lookup is covered by the host
  call's cost, like input collation. The extension owns its additional work (§2 of that design).
- [TypeScript workers](ts-runtime.md#10-implemented-async-host-contract) receive plain data with
  extension-defined transport identifiers. Worker-local decoders turn them into typed bindings
  before a session opens. Unknown, duplicate or invalid bindings fail. The identifiers have no
  meaning to SQL or to the other cores.

jed omits PostgreSQL's custom session settings. An embedded host can expose exactly the operations
it wants through ordinary functions with typed results. There is no built-in `current_setting`,
`set_config`, SQL enumeration or mutation of bindings. SQL privileges govern calls to exposed
functions. Trusted callbacks need no additional grant to use a key. Time zone, privileges and
resource limits keep their own APIs.

### 6.2 Session time zone

The session time zone defaults to **`UTC`** on every host.

**Implemented** with the tz conversion slice ([timezones.md §9](timezones.md)): the slot is the zone a
`timestamptz` is **decomposed in** by `date_trunc` / `EXTRACT` / the cross-family datetime casts, and
the zone an offset-less `timestamptz` string is **read in** on every input path (timezones.md §9.3). It is
set through the **host API** (`set_time_zone` / `SessionOptions::time_zone` — Rust
`Session::set_time_zone`, Go `SetTimeZone`, TS `setTimeZone`), **validated against the loaded zone set**
(`UTC` and fixed numeric offsets like `+05:00` always; a **named** IANA zone now accepted when a loaded
`JTZ` bundle provides it — else **`22023`**, lifting the earlier `0A000`-on-named narrowing), and stored
as a resolved `ZoneRef`. There is **no SQL `SET TIME ZONE`** grammar yet (a follow-on). The slot is
also the zone every `timestamptz` renders to text in (timezones.md §9.5): the `::text` cast, a
`timestamptz` nested in an `array → text` cast, and a result cell rendered through the session's
**`render`** method (Rust `Session::render` / `Transaction::render`, Go `Session.Render` /
`Transaction.Render`, TS `Session.render` / `Transaction.render`), which renders a value the way
PostgreSQL shows a result column, in the session's current zone. The canonical value render
(`Value::render` / `Value.Render` / `render(value)`) stays zone-free (UTC). Capability:
`session.timezone`; corpus directive `# timezone: <zone>`, which governs the record's rendering too.

## 7. Errors

The session adds one code and reuses the rest:

| code | when |
|---|---|
| **`54P02 session_cost_limit_exceeded`** | the session's cumulative cost reached `lifetime_max_cost` (§5.4) — **new** |
| `54P01 cost_limit_exceeded` | a single statement reached `max_cost` (§5.2, existing) |
| `42501 insufficient_privilege` | a statement lacked a table privilege (`SELECT`/`INSERT`/`UPDATE`/`DELETE`), a function `EXECUTE` privilege, or DDL permission (§5.3) — existing PG code, new use |
| `25006` | a write against a physically read-only file / `READ ONLY` transaction (§5.1, existing) |
| `25P03 idle_in_transaction_session_timeout` | an open transaction sat idle past `idle_in_transaction_timeout` (§2.2) — existing PG code, deferred enforcement |
| `54000` | a statement (or a script's statement) exceeded `max_sql_length` (§4, existing) |
| `22023` | duplicate or invalid host session binding (§6.1) |
| `38004` / `0A000` | an immutable function / a prepare hook or type input reads a session binding (§6.1) |

`54P02` is registered in [../errors/registry.toml](../errors/registry.toml) when the lifetime-cost
slice lands, modeled on `54P01` (a documented `P`-subclass divergence — PG has no execution-cost
ceiling, CLAUDE.md §1/§13).

## 8. Idiomatic mapping

Extends the [api.md §6](api.md) table; same shape across cores, idiomatic spelling per core.

| Concept / op | Rust | Go | TS |
|---|---|---|---|
| split statements *(top-level — not a `Session`/`Database` method)* | `jed::split_statements(sql) -> impl Iterator<Item = StatementSpan>` | `jed.SplitStatements(sql) iter.Seq[StatementSpan]` | `splitStatements(sql): Iterable<StatementSpan>` |
| open session | `db.session(opts) -> Session` | `db.Session(opts) (*Session, error)` | `session(db, opts): Session` |
| close session | `session.close()` + `Drop` | `session.Close() error` | `session.close(): void` |
| run a script | `session.execute_script(sql) -> Result<ScriptSummary>` | `session.ExecuteScript(ctx, sql) (ScriptSummary, error)` | `session.executeScript(sql): ScriptSummary` |
| set lifetime budget | `session.set_lifetime_max_cost(n)` | `session.SetLifetimeMaxCost(n)` | `session.setLifetimeMaxCost(n)` |
| set writer-lock timeout | `session.set_lock_timeout_ms(n)` | `session.SetLockTimeout(n)` | `session.setLockTimeoutMs(n)` |
| set commit durability | `session.set_commit_durability(d)` | `session.SetCommitDurability(d)` | `session.commitDurability = d` |
| cumulative cost gauge | `session.lifetime_cost() -> i64` | `session.LifetimeCost() int64` | `session.lifetimeCost: number` |
| default privileges | `SessionOptions { default_privileges }` | `SessionOptions{ DefaultPrivileges }` | `{ defaultPrivileges }` |
| grant / revoke | `session.grant(privs, on)` / `session.revoke(privs, on)` | `session.Grant` / `session.Revoke` | `session.grant` / `session.revoke` |
| allow DDL | `SessionOptions { allow_ddl }` | `SessionOptions{ AllowDDL }` | `{ allowDdl }` |
| create a key | `SessionKey::<T>::new()` | `jed.NewSessionKey[T]()` | `new SessionKey<T>()` |
| lazy key | `SessionKey::with_initializer(init)` | `jed.NewSessionKeyWithInitializer(init)` | `new SessionKey(init)` |
| session options | `bindings: SessionBindings::new([key.bind(v)])?` | `Bindings: []jed.SessionBinding{key.Bind(v)}` | worker client `bindings: [{id, data}]`, local `bindings: [key.bind(v)]` |
| kernel read | `key.get(ctx) -> Result<Option<Arc<T>>>` | `key.Get(ctx) (T, bool, error)` | `key.get(ctx): T \| undefined` |
| time zone | `SessionOptions { time_zone }` / `session.set_time_zone(z)` | `SessionOptions{ TimeZone }` / `SetTimeZone` | `{ timeZone }` / `setTimeZone` |

The settings already on the handle today — `max_cost`, `max_sql_length`, `work_mem`, the
random/clock sources ([api.md §6/§8/§10](api.md)) — relocate onto `Session` unchanged in shape
(the bare `Database` proxies them to its default session for back-compat). `read_only` is the one
exception: its *physical* form stays a `Database` open option ([api.md §2.1](api.md), `25006`),
and its session-level *authorization* role is superseded by the privilege model (§5.3, `42501`).
`lock_timeout_ms` is an additive host-only Bucket-A setting from [locking.md](locking.md) §7.1: it
controls only how long a writer waits for the writer gate (the local one, or the page-service owner's
for a page client) and uses monotonic host time.
`commit_durability` is host-only in the same way: untrusted SQL must not choose how durable a
host's data is, so no SQL statement reads or sets it (PostgreSQL lets a transaction
`SET LOCAL synchronous_commit`; a deliberate divergence, CLAUDE.md §1).

## 9. Determinism & the conformance contract

Both buckets are deterministic and corpus-testable, which is what keeps the session inside the
no-reference-implementation net (CLAUDE.md §2):

- **Envelope errors are deterministic** — a blocked table (`42501`), a per-statement ceiling
  (`54P01`), a lifetime budget (`54P02`) all fire at a deterministic, cross-core-identical point.
  The lifetime budget specifically is pinned by an ordered multi-statement schedule (the
  concurrency-suite style — [conformance.md](conformance.md)), since it is cumulative across
  statements and the single-record `# cost:` directive cannot express it.
- The session time zone defaults to UTC. The corpus injects a zone using `# timezone:` when needed.
  The `layouts` extension exercises lazy initialization, rollback and volatility in
  `types/host_context_jed.test` and `session/host_bindings_jed.test`. Host API tests cover key
  identity, duplicate rejection, binding options and sharing a prepared statement across sessions.
  As for other host inputs, the host owns reproducibility of its values and initializer behavior.

## 10. Slicing / delivery

Not one slice — a sequence of vertical slices (CLAUDE.md §10), each independently testable. Spec
(this doc) lands first; cores follow in lockstep:

1. **Session concept + the one stateful default session** — ✅ **landed (all 3 cores).** Un-fused
   `Database`/`Session`, relocated the settings onto `Session`, made the `Database`-owned default
   session explicit and stateful (§2.1) and the **transaction state machine** explicit on the session
   (`Idle`/`Open`/`Failed` = `TxStatus`/`db.status()`, §2.2) — collapsing the separate `Transaction`
   object into session state + RAII sugar. `db.session(opts)` mints additional sessions that share
   committed storage and run sequentially via a swap. Near-pure refactor — corpus + all suites
   unchanged (162/0 ×3, NoREC 660/660), per-core `session` tests added. (One per-core divergence: the
   TS `Session` exposes `execute` + settings + `status`; its `view`/`update` closure sugar is deferred
   to avoid an `api.ts` module cycle — TS drives an additional session's transactions via SQL
   `BEGIN`/`COMMIT` through `execute`.)
2. **Multi-statement splitter + `execute_script`** (§4) — ✅ **landed (all 3 cores).** The
   **library-level** lexer `split_statements` function (a top-level export, no `Session`/`Database`) + the session-level discard-rows /
   one-implicit-transaction `execute_script` convenience. Both are **host-API surface**, so both are
   **per-core unit tested** (the single-statement corpus can call neither, CLAUDE.md §10);
   `execute_script`'s atomicity rests on the already-corpus-covered transaction machinery, and the
   splitter adds no SQL semantics. v1 narrowing: an in-script `BEGIN`/`COMMIT`/`ROLLBACK` is `0A000`
   (partitioning is a §11 follow-on). No new capability flag (nothing in the corpus gates on it).
3. **Privileges — the GRANT/REVOKE model** (§5.3) — ✅ **landed (all 3 cores).** Per-table
   `SELECT`/`INSERT`/`UPDATE`/`DELETE` + function `EXECUTE` + `allow_ddl`, collected by an exhaustive
   per-statement AST walk and enforced at the executor's `dispatch_stmt` seam with `42501` — DDL
   gated by `allow_ddl`, each table privilege required only for a name that **resolves to an existing
   catalog table** (a missing table stays `42P01`; a CTE / derived-table label is statement-local and
   skipped), each named function needing `EXECUTE`. A fully-permissive session (the default) skips the
   walk entirely, so the common path is untouched. The four `# default_privileges:` / `# grant:` /
   `# revoke:` / `# allow_ddl:` directives configure the session per record (reset after, like
   `# max_cost:`); the SQL-observable `42501` is **cross-core corpus-tested**
   (`suites/session/privileges.test`, jed-specific so not oracle-checked), the host-API surface
   (`grant`/`revoke`/`set_default_privileges`/`set_allow_ddl`, the additional-session envelope, the
   `Privilege`/`PrivilegeSet` value API) **per-core unit tested**. Registers `42501` in the registry;
   no on-disk format change (the envelope is session state, never persisted). Capabilities
   `session.privileges` / `session.allow_ddl`. **v1 narrowing beyond §5.3's two:** function `EXECUTE`
   defaults **on**, so only `revoke` disables a function (the deny-list — the determinism-pinning use
   case); a function *allow-list* (default-off + per-function grant) needs a function-default toggle
   the v1 option surface omits and is deferred (§11).
4. **Lifetime cost budget** (§5.4) — ✅ **landed (all 3 cores).** The session holds a running
   cumulative cost total (`lifetime_cost`); the per-statement `Meter` live-charges into it through a
   shared handle (`Rc<Cell<i64>>` / `*int64` / object reference), so **partial cost of an aborted
   statement counts automatically** and the cumulative is **session state, not snapshot state** (it
   does not roll back with a transaction). At the first checkpoint where the total reaches `lifetime_max_cost` the
   in-flight statement aborts `54P02`; a statement aborts at whichever ceiling it reaches first (its
   own `max_cost`/`54P01` or the session budget/`54P02`, the per-statement ceiling winning an exact
   tie). Once the budget is spent, every further statement is rejected `54P02` at **admission**
   (checked before privileges and before any work). The SQL-observable `54P02` (in-flight abort,
   admission rejection, `54P01`-vs-`54P02` precedence) is **cross-core corpus-tested** via a sticky
   `# lifetime_max_cost: N` directive over an ordered statement sequence on the one session
   (`suites/session/lifetime_cost.test`); the gauge / setters / no-rollback / partial-cost host-API
   surface is per-core unit tested. Capability `session.lifetime_cost`; registers `54P02`. No on-disk
   format change (the cumulative is session state, never persisted).
5. **Typed host bindings** (§6.1) replace the text map. The SQL surface is limited to the
   functions the host exposes. The existing `host.kernel_context` capability covers reads.
6. **Session time zone slot** (§6.2) — the `time_zone` built-in (default `UTC`; `UTC` + fixed offsets
   + **named loaded zones**, `22023` otherwise), the `# timezone:` directive. Capability
   `session.timezone`. The consumers (`date_trunc` / `EXTRACT` / cross-family casts) landed with the tz
   conversion slice ([timezones.md §9](timezones.md)): the slot is the zone a `timestamptz` decomposes in,
   is read in (§9.3), and renders in (§9.5, with the host-API session render).
7. **Convergence with the shared handle** (§2.4) — fold `SharedDb`/`ReadHandle`/`WriteHandle` into
   `Database` + `Session` so a session *is* the configured concurrency handle. Decided shape (this
   doc): **full rename** (`SharedDb`→`Database`, the old executor handle→`Engine`), **unified
   PG-like sessions** (one writable session, lazy gate on first write), **file-backed included**.
   Sub-slices, all three cores in lockstep, the rename landed as its own commit so the semantic diff
   is reviewable:
   - **7a — rename only.** `Database`→`Engine`, `SharedDb`→`Database`, no semantic change; green ×3.
   - **7b — in-memory convergence.** ✅ **landed (all 3 cores)** — the handle convergence + the
     additional-session fold-in. The envelope type renamed `Session`→`SessionState` (an internal type
     an `Engine` owns as `engine.session`); the **unified `Session`** is now the host handle — the §3
     envelope + a private `Engine` + an access mode — minted by **`db.read_session()`** (READ ONLY,
     pinned, registered in the watermark, a write is `25006` — the old `ReadHandle`),
     **`db.write_session()`** (READ WRITE with an eager open write block — the BEGIN READ WRITE form,
     §2.4 — the old `WriteHandle`), and **`db.session(opts)`** (a configured session running
     **autocommit with the lazy gate**: an autocommit read pins the latest committed for that one
     statement, an autocommit write takes the gate per statement / publishes / releases, and
     `BEGIN`/`COMMIT`/`ROLLBACK` open and end an explicit block — the old `Engine::session(opts)` swap,
     now owning its own `Engine`). The `activate`/swap is **deleted**; `ReadHandle`/`WriteHandle` are
     **folded into `Session`**. Migrated the concurrency conformance driver (`read()/write()`→
     `read_session()/write_session()`, the read/write enum collapsed to one type), the stress harness,
     and the `shared`/`session`/`privileges`/`execute_script`/`lifetime_cost`/`session_bindings` per-core
     tests. Corpus + results **byte-identical** (281×3); the threaded concurrency suites still pass
     under the Go/Rust race detector. No new capability flags, no on-disk format change.
     **Scope note (refines this plan):** the **`Database`-level default-session delegators**
     (`db.execute`/`db.query`/`db.begin`/`db.status`/`db.execute_script`) move to **7c** — they are
     load-bearing only once `open`/`create` return a `Database` (the bare single-handle path is still
     `Engine` through 7b), and folding them in there keeps the primary-handle shape (and, in Rust, the
     `Send`/`Sync` boundary — `Database` stays `Arc<Shared>`, the `!Send` `Session` is minted per
     thread) decided in one place. Through 7b the bare `Engine` remains the single-handle path,
     unchanged.
   - **7c — file-backed sessions + the default-session bridge.** ✅ **landed (all 3 cores).** The
     shared core gained the **storage identity** (path / page size / pager+buffer-pool / the mutable
     page accounting) and a writer's publish now routes through the core's `persist` — the incremental
     copy-on-write file-layer recipe under the writer gate (a no-op in-memory). `open`/`create` return
     a handle named **`Database`** that owns one long-lived **default `Session`**, and the
     **default-session delegators** (`execute`/`query`/`begin`/`commit`/`rollback`/`status`/
     `execute_script` + the envelope setters) drive it — the back-compat single-handle bridge.
     **Per-core handle shape** (a deliberate divergence, CLAUDE.md §2 best-experience-per-language):
     in **Go** and **TS** `Database` *is* the goroutine-/single-thread-safe core itself (it both drives
     the single handle and mints additional sessions); in **Rust** `Database` is a `!Send` owned handle
     (core + default session) and the `Send + Sync` core is the separately-named **`SharedCore`**
     (reached via `db.core()`), because a `!Send` default `Session` cannot live on the type the
     concurrency/stress harnesses move across threads. **Thread-safe pager/buffer-pool under concurrent
     reader faults** holds *by construction* — the `Mutex`-guarded `SharedPaging` already serializes a
     reader's page fault against the committing writer, and a pinned copy-on-write snapshot's leaves are
     never overwritten. **Page reclamation is watermark-gated, satisfied trivially:** the free-list is
     reconstruct-on-open only (every reusable page was already dead at the opened version, so it is
     older than any live reader's pin), so reuse can never recycle a page a live reader observes —
     *continuous* within-session reclamation, where the gate becomes load-bearing, stays the deferred
     follow-on (transactions.md §8). A minted session serializes/splits at the **file's** page size
     (not the in-memory default) so the cores stay byte-identical for non-default-page-size files (§8).
     No on-disk format change, no new capability flags. The `Database` concurrent-reader bench lands
     with this slice ([../../TODO.md](../../TODO.md)).
   - **7d — docs.** ✅ The website's host/embedding docs now teach the converged surface: the six
     `web/examples/*` topics (open-database, transactions, scripts, authorization, resource-limits,
     session-bindings) × {Rust, Go, TS} were rewritten to the `Database` handle and its delegators —
     `Database::create`/`open` (Rust), `jed.CreateDatabase`/`OpenDatabase` (Go),
     `createDatabase`/`openDatabase` (TS) — an in-memory database was then `create` with no path;
     it is now its own constructor, `create_memory` ([api.md §2.1.1](api.md)) — running SQL via `db.execute`/
     `db.query`, minting an untrusted/concurrent **session** with `db.session(opts)` (whose `execute`/
     `query` no longer take a `db` argument — the session owns its `Engine`), and `tx`/`update`/`view`
     in Rust/Go (TS drives the block via `begin`/`commit`/`rollback`, having no closure helper). The
     `web/src/routes/docs/api/*` prose was corrected to match (in-memory constructor names, the
     update/view-vs-begin split, the `Database` handle intro). Verified by `vite build` (Shiki) +
     the 42-test Playwright e2e (incl. the language-switcher and OPFS suites). The worker bridge keeps
     the single-handle path via the delegators.

   No new capability flags (the concurrency corpus suites and their results are unchanged). The
   simple/fast single-handle path stays cheap (an autocommit read is one snapshot pin; an autocommit
   write is one uncontended gate acquire) — guarded by the new concurrent-reader bench.

## 11. Open / deferred (none foreclosed)

- **`execute_script` transaction partitioning** — the PG-simple-query semantics where an in-script
  `COMMIT`/`ROLLBACK` partitions a multi-statement run into separately-committed segments (and an
  in-script `BEGIN` opens a nested explicit block inside the implicit wrapper). v1 rejects **all**
  in-script transaction control with `0A000` (§4.2) — clean and well-defined — and leaves the
  partitioning state machine, which must reconcile the implicit wrapper with an in-script `BEGIN`,
  for a later slice. The §4.1 `split_statements` loop is the escape hatch in the meantime.
- **`idle_in_transaction_timeout` enforcement** — the setting slot is defined (§2.2/§3); the
  background auto-rollback of an idle open transaction + the `25P03` abort is a deferred slice (it
  needs a clock read on the §6 seam, so its trigger stays deterministic-given-the-clock).
- **A streaming multi-result reader is *not* a special API** — a host that wants the rows of every
  statement in a multi-statement run loops `split_statements` (§4.1) and consumes each
  `session.query` cursor itself; nothing further is owed. (The cursor's own pull-streaming is the
  separate [spill.md](spill.md) / [api.md §4](api.md) work.)
- **Named time zones + a tz database** — v1 accepts `UTC` and fixed offsets only (§6.2); named
  zones (`America/New_York`) need a tz database (a separate, large feature).
- **Column-level privileges + a CREATE/ownership privilege** — PG has per-*column* `GRANT` and
  models DDL via `CREATE`-on-schema + ownership; v1 gates whole base-table + named-function names
  and folds all DDL under one `allow_ddl` boolean (§5.3).
- **Function `EXECUTE` allow-list (default-off)** — v1 functions default `EXECUTE`-on, so only
  `revoke` disables one (the deny-list, §5.3); the symmetric allow-list (default-off + per-function
  `grant`) needs a function-level default toggle the v1 `SessionOptions` does not carry. A small
  additive option when wanted.
- **Per-statement setting overrides** — an options object on `execute`/`prepare` overriding a
  session setting for one call (the [api.md §8](api.md) "per-call override stays open" note),
  unchanged by this doc.

### Scalar allocation envelope

`max_scalar_bytes` is a nontransactional host session setting (64 MiB default).
Each statement receives a fresh shared scalar reservation account; frozen cursors
retain theirs. The host may change the setting for subsequent statements; SQL
cannot raise it. See [memory.md](memory.md) for coverage and `54P04` semantics.

### Query memory envelope

`max_query_memory_bytes` is a nontransactional host session setting, **unlimited
by default** — like `max_cost`, a host serving untrusted SQL opts in. Each
statement receives a fresh live account shared by all of its internal meters; a
cursor retains its statement's account until closed. Over-budget fails
`54P05 query_memory_limit_exceeded`, an ordinary statement failure. The untrusted
envelope is therefore `default_privileges = {SELECT}` + per-table `grant` +
`max_cost` + `lifetime_max_cost` + `max_query_memory_bytes`. See
[memory.md](memory.md) for the size schedule and the covered owners.
