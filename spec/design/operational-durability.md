# Operational durability — design PROPOSAL

> **Status: PROPOSAL, not ratified.** Two of its build steps (§13) are built and specified in the
> docs they belong to: the public backup ([api.md](api.md) §2.6) and the local durable
> acknowledgement with group commit ([validated-cow.md](validated-cow.md) §4.2, [api.md](api.md)
> §2.11; §4.5 here says how the built design differs from this proposal). Nothing else is built. It
> records a design discussion with the
> maintainer (2026-12-29) so the agreed direction is not lost. Each point is marked **agreed** (the
> maintainer chose it in that discussion) or **proposed** (a detail filled in here, not yet
> confirmed). No ratified doc has been edited: until this is ratified,
> [validated-cow.md](validated-cow.md), [page-service.md](page-service.md),
> [replication.md](replication.md), [change-notifications.md](change-notifications.md) and
> [api.md](api.md) stand as written, including the two statements this proposal would change (§9).
> §11 lists the amendments each doc takes at ratification. Open points are in §12.

## 1. What this is for

jed is to be used in production. Five operational requirements came with that:

1. take a complete backup while the database is in use;
2. replicate live, as a continuous backup;
3. consider physical and logical replication;
4. let the primary wait until a replica reports a change durable, in a way that composes with a
   callback for local durability;
5. do it over the local endpoint that multi-process access already uses.

**The deployment this is designed for** (agreed): the Go and Rust cores, one process, a web
application server, so many concurrent requests each committing. Replica waits are rare, but when
they are needed the requirement is that no acknowledged commit is lost when the primary's disk
dies.

Where the spec already stands:

| Requirement | Status before this proposal |
|---|---|
| 1 backup | Built in Rust, Go and TS ([page-service.md](page-service.md) §9): page-identical and compacted forms, no writer gate. Only a test-only entry point exists; the public name is open. |
| 2 live replication | Designed, not built (page-service.md §10, phase 7; [replication.md](replication.md)). |
| 3 physical / logical | Physical block-shipping is decided. Logical is a door kept open (replication.md §7). |
| 4 wait for a replica | Ruled out: page-service.md §10 says "asynchronous by construction". No durability event exists for the host either. |
| 5 local endpoint | `subscribe` is a reserved page-service message; the same protocol runs over the local socket and SSH stdio. |

## 2. Summary

| # | Point | State |
|---|---|---|
| 1 | Three durability levels per commit: `visible`, `local`, `replica` (§3) | agreed |
| 2 | Group commit: a commit publishes, releases the writer gate, then waits for its level (§4) | agreed |
| 3 | A commit is visible to other sessions before it is durable (§4.2) | agreed |
| 4 | The flush is driven by waiters, and waits for queued writers (§4.3) | agreed in outline; the rule's constants are proposed |
| 5 | The blocking commit is the primary surface; `wait_durable`, a probe and a hook event are beside it (§5) | agreed |
| 6 | A write transaction can begin only after a named `txid`, or everything, is durable (§6) | agreed in outline |
| 7 | `pause_writes` / `resume_writes` on the handle; a paused write fails at once by default (§7) | agreed |
| 8 | Public backup names: `backup(destination, form)` and `jed backup <source> <destination>`, page-identical by default (§8) | agreed |
| 9 | Subscribers acknowledge a durable cursor from the first protocol version (§9.1) | agreed |
| 10 | Local flush, then ship, then the replica's sync (§9.2) | agreed |
| 11 | The engine reports replication faults and never refuses writes on its own; the host decides (§9.3) | agreed; revises page-service.md §10 |
| 12 | The retained log is a sibling directory, kept by size, not trimmed past the slowest connected subscriber (§9.4) | agreed |
| 13 | Logical replication is not a production blocker and is wanted later (§10) | agreed |

## 3. Durability levels and floors

A commit that advances a database's `txid` passes up to three points, in this order:

| Level | Reached when | Exists today |
|---|---|---|
| `visible` | the commit's meta is written and its snapshot published | yes: a `synchronous = off` commit returns here |
| `local` | a durable barrier covers the commit: the file's **local floor** is at or above its `txid` | the floor exists in memory ([validated-cow.md](validated-cow.md) §4); it is not exposed |
| `replica` | the required subscribers have acknowledged the commit durable: the **replica floor** is at or above its `txid` | no |

Each durable file domain (main, each writable file attachment) has its own floors. Both floors only
grow, in `txid` order, and `replica floor ≤ local floor ≤ committed txid` always holds, because the
primary ships only entries at or below its local floor (§9.2).

So a later commit is never durable at a level while an earlier one is not. Dependencies between
transactions inside the database need no extra care: a transaction that built on a commit not yet
durable cannot itself be acknowledged durable first.

An in-memory database has no barrier. A wait above `visible` on one returns at once (proposed),
as `synchronous` is ignored for it today.

## 4. Group commit

### 4.1 The commit

A commit takes a durability level. It writes its pages and meta and publishes exactly as a
`synchronous = off` commit does today (validated-cow.md §4), releases the writer gate, and then
blocks until the floor for its level reaches its `txid`. It returns durable to its caller, and the
barrier it waited for is shared with every commit published before that barrier ran.

Under `synchronous = on` today each commit holds the writer gate through its own barrier
([transactions.md](transactions.md) §12), so concurrent requests pay one barrier each, in series.
A durable commit is 2–4 ms in [benchmarks.md](benchmarks.md) (`insert_commit_durable`), nearly all
of it the barrier. That is what group commit removes.

The batched-durability rules are unchanged. This proposal adds an acknowledgement and one flush
point; the slot rule, the cumulative manifest, the reuse rule and the free-list exclusion of
validated-cow.md §4 are what make an unflushed generation safe to build on, and they stay as they
are. [durable-commit-experiments.md](durable-commit-experiments.md) recorded that group commit
"needs a durable-ack queue and cannot simply expose unflushed roots to the current reuse path";
the second half was solved by those rules, and this is the first half.

### 4.2 Visibility before durability

**Agreed.** Another session can read a commit before it is durable. Writers stay serialized and
each sees every earlier commit, fsynced or not.

- This is a deliberate PostgreSQL divergence for a commit that waits: PostgreSQL makes a
  transaction visible only after its WAL flush and synchronous-replication wait. It matches
  PostgreSQL's `synchronous_commit = off`, and jed's own `synchronous = off`. The reason is cost:
  hiding a commit until its flush needs the next writer to build on an unpublished snapshot
  (transactions.md §12, "not planned"). Ledger it at ratification (CLAUDE.md §1).
- The exposure is a **read-only** request that reads an undurable commit and answers a user, then
  a power loss removes that commit. A request that also writes and waits is safe by §3. A read
  that must not expose undurable state waits on its snapshot's `txid` before it answers (§5).

### 4.3 When the flush runs

A flush is **wanted** while some waiter's `txid` is above the floor of its file. The flusher (a
thread in Rust, a goroutine in Go, as the cap flush is today) runs one when a flush is wanted and
the first of these holds:

- **no session is waiting for the writer gate**;
- the batch cap is reached (validated-cow.md §4, unchanged);
- the oldest waiter has waited a **maximum delay** (proposed; a pin to set by benchmark, on the
  order of one barrier).

The first condition is what makes batches form. A commit does not overlap a flush: the domain's
next commit waits for an in-flight barrier, because both would write the same meta slot
(validated-cow.md §4). So requests pile up behind each barrier, and a flusher that ran for the
first waiter alone would cover one commit per barrier. Letting the gate's queue drain first makes
the batch track the load: under light load a commit flushes at once and costs what it costs today;
under heavy load one barrier covers every commit that arrived during the last one. The maximum
delay bounds the wait when the gate is never idle, or when its holder sits in a long transaction.

**Determinism.** This is a new flush point in validated-cow.md §4's list. Which commits a flush
covers decides meta slots and page reuse, so a file's bytes depend on when waiters arrived, as they
already depend on the clock readings of the time-based flush (validated-cow.md §4.1). Results,
plans and cost do not. Given the same sequence of commits and flushes every core writes the same
bytes, and the simulator runs a waiter's flush as an explicit step, as it runs the cap flush
inline. The TypeScript core has one engine thread, so a commit that waits flushes inline and gains
nothing; it implements the same surface (CLAUDE.md §2).

### 4.4 Relation to `synchronous`

Proposed: `synchronous` keeps its two values and selects the commit path (`on`: the barrier inside
the gate, as today; `off`: batched). A session default for the commit's level is added beside it,
with a per-commit override, so an application can make every commit wait for `local` without
changing its call sites. Under `synchronous = on` a `local` wait is satisfied by construction.

Not reachable from SQL (proposed): the level is a host and session setting, like every other
durability control. PostgreSQL lets a transaction `SET LOCAL synchronous_commit`; untrusted SQL
must not choose how durable a host's data is ([session.md](session.md)).

Whether batched commits with a `local` wait should become the default instead of `synchronous =
on` is left open until it is measured (§12).

### 4.5 As built

Built 2026-12-30 and specified in [validated-cow.md](validated-cow.md) §4.2, [api.md](api.md) §2.11
and [session.md](session.md) §3. Where it differs from §4.3–§5 above, those docs are right:

- **No flusher thread.** Each waiter runs the flush itself, under the lock every commit of the
  domain takes. A waiter that finds the floor already past its `txid` runs nothing, so the waiters
  one barrier covered return together without a leader being chosen.
- **The drain test** is "no session holds or awaits the writer gates", and the **maximum delay** is
  a 2 ms compatibility pin (the *waiter delay*). An in-process writer does not delay the flush
  otherwise; only a relaxed page client that is planning against the batch does.
- **The level is a session setting**, `commit_durability` (`visible` or `local`), set by the host.
  There is no per-commit override yet.
- **A commit's wait has no timeout and cannot be cancelled**, so no "committed, not confirmed"
  result exists yet (§12). `wait_durable` takes the host's timeout or cancellation.
- **`durable_version` and `wait_durable` take no level**: `local` is the only floor until §9.
- **A page client** is refused `0A000` for the three calls and for a `local` session's write when
  its handle is relaxed. The owner's floor notice (§5) is not built.

Not built from §5–§6: a commit that reports its `txid` (a host reads `data_version` after its
commit), the floor-advance hook event, and the begin after durability.

## 5. The acknowledgement surface

Per-core spelling is left to each core's API work; the capabilities are:

| Capability | Meaning |
|---|---|
| a commit reports its `txid` | today `commit` returns nothing in Rust and Go, so a caller cannot name the commit it would wait for |
| a commit takes a level | blocks until that level (§4.1). The primary surface for thread-per-request hosts |
| `wait_durable(database, txid, level)` | blocks until that database's floor for `level` reaches `txid`, with the host's timeout or cancellation |
| `durable_version(database, level)` | the floor now, beside `data_version` ([change-notifications.md](change-notifications.md) §1) |
| a hook event | **one per floor advance**, not per commit: `{database, level, txid}`. A flush moves the floor past a whole batch, so one event releases every waiter at or below it |
| `flush(database)` | an explicit flush point, for a host that batches by hand |

Outcomes of a wait:

- **Reached.** The commit is durable at the level.
- **Timed out or cancelled.** The commit stands: it is committed and visible, and may or may not
  be durable. The caller is told exactly that, with a result distinct from every failed commit.
  PostgreSQL does the same when a synchronous-replication wait is cancelled (a warning that the
  transaction "has already committed locally"). The SQLSTATE or result shape is open (§12);
  `08007 transaction_resolution_unknown` is wrong for it, since the commit's outcome is known.
- **The flush failed.** A failed barrier already revokes the storage (validated-cow.md §4); every
  waiter gets `58030`, and commits above the last floor may be lost though other sessions saw them.

A read that must not expose undurable state calls `wait_durable` on its snapshot's `txid`.

**Page clients.** The owner holds the floors. A client's wait needs the owner to tell it when a
floor moves: a notice like `commit_notice` ([../pageservice/README.md](../pageservice/README.md)
§3.8), sent to connections that asked. A protocol version bump.

## 6. Beginning a write after durability

Rarely, a write transaction acts outside the database before it commits and depends on an earlier
commit having survived. Two forms:

- **After a particular `txid`.** `wait_durable(txid, level)`, then begin. The floor never moves
  back, so nothing more is needed.
- **After everything.** Waiting and then beginning has a race: another commit can land in between.
  The race-free form is a begin option: take the writer gate, flush if anything is pending, then
  start the transaction. With the gate held no commit can interleave, so "everything" is well
  defined.

The second form already exists for one caller: the owner flushes before granting `begin_write` to
a page client whose handle runs `synchronous = on` (validated-cow.md §4, page-service.md §6). This
exposes the same step to in-process sessions.

At the `replica` level the gate is held across a network round trip and stalls every other writer
for it. Proposed: accepted, since the request is rare, and bounded by a timeout that releases the
gate and fails the begin.

## 7. Pausing writes

An application that decides to stop writing (§9.3) should not have to build that gate itself in
front of every request. The handle gets:

- **`pause_writes(mode)`.** New write transactions, autocommit writes included, stop at the writer
  gate. Reads continue. The call returns once the write in flight, if any, has finished, so after
  it returns the database's `txid` does not change until resume.
- **`resume_writes()`.**

Rules:

- `mode` is `reject` (default, agreed): a write fails at once, so a web server can answer quickly.
  Or `block`: a write waits as for the gate, under `lock_timeout_ms`, and fails `55P03` on expiry.
  The SQLSTATE for `reject` is open; `25006 read_only_sql_transaction` is the candidate, since a
  paused database is read-only for the moment.
- The pause is a **flag checked at the gate**, not a hold of the gate. Flushing and shipping must
  keep running while paused, and the idle flusher on a serving owner takes the gate itself
  (validated-cow.md §4.1).
- It covers page clients: the owner's gate is the only one. Proposed: only the owner's host may
  pause, and a client's request is refused, as a credential change is.
- Proposed: the engine's own commits wait too, so the `txid` really is fixed: a maintenance commit
  (page-service.md §6) is deferred until resume, and compaction is refused while paused.
- A pause ends with the handle. It is not stored in the file.

**The gap between a fault and the pause is harmless.** Commits that land in it are each reported
to their own callers with the outcome of §5, so no caller is told something false.

**Planned switchover.** Pause, read `data_version`, wait until the replica has acknowledged that
`txid`, promote the replica. No commit is lost and none is in doubt.

## 8. Backup

The mechanism is built (page-service.md §9). Agreed (2026-12-29) for the open name:

- host API: `backup(destination, form)`, `form` being `page_identical` or `compacted`;
- CLI: `jed backup <source> <destination>`, where the source is a path or an `ssh://` URL, opened
  as a page client with `ownership = yield`.

`jed backup` writes the page-identical form unless told otherwise (agreed 2026-12-29): it is the
form that can seed a replica (page-service.md §9), and the one a retained log could later be
replayed onto. The host API names the form in every call and has no default.

Open: attachments and progress reporting (page-service.md §9 lists them).

Built: the host call is [api.md](api.md) §2.10 and the command is [cli.md](cli.md) §3.3, which opens a
local source read-only.

## 9. Replication

The block-shipping design stands (replication.md; page-service.md §10). These points amend it.

### 9.1 Subscribers acknowledge

A subscriber reports the newest stream cursor it has made durable, on the connection it subscribed
on. This is in `subscribe` from its first version, though waiting on it (§9.2) can be built later,
so the later step needs no protocol change. The owner keeps each subscriber's cursor.

Proposed: a subscriber is anything that takes deltas and acknowledges a cursor. A replica's apply
loop over the socket or SSH is one. An in-process host callback that returns once it has stored
the delta (for example in object storage) is another, with no connection at all.

Proposed: the replica floor is the newest `txid` that the required number of subscribers have
acknowledged. Which subscribers count, and how many are required, are host settings.

### 9.2 Waiting for a replica

A commit at the `replica` level waits for the replica floor (§3). The order is fixed (agreed):
the local flush, then the ship, then the replica's own sync. `subscribe` ships only entries at or
below the local floor, as page-service.md §10 already says.

Shipping in parallel with the local flush would be faster, but a replica could then hold a commit
the primary loses in a crash, and the recovered primary would be behind its own replica. The
slower order keeps the replica a prefix of the primary's durable history, so a primary crash
starts no new timeline.

Remote access is still SSH and jed still listens on no network port: the replica's host opens the
connection (`subscribe` over SSH stdio), and the acknowledgement returns on it.

### 9.3 The application decides

**This revises two ratified statements** in page-service.md §10:

- "Asynchronous by construction. Without a server, no primary waits on a remote acknowledgment."
  The owner holds a live connection to each subscriber, so it can wait (§9.1–§9.2). Replication
  stays asynchronous unless a commit asks for the `replica` level.
- "Refusing writes until the log is healthy was rejected at ratification." That becomes: **the
  engine never refuses writes on its own** because of a replication fault. It reports the fault,
  and the host may pause (§7).

One fact limits what any policy can do. The commit that meets the fault is already committed
locally, and nothing short of two-phase commit can undo it; PostgreSQL has the same limit. So the
application's choice is only ever about later writes.

What the engine reports:

- per commit, the outcome of its wait (§5);
- per handle, a status probe and a hook event: the connected subscribers, each one's acknowledged
  cursor, the replica floor, and a broken stream (a new timeline, page-service.md §10).

No engine setting fails write transactions automatically (agreed): the host reads the status and
calls `pause_writes`.

### 9.4 The retained log

Agreed: a **sibling directory** of the database file (the coordination bundle holds no database
bytes, [locking.md](locking.md) §3.1), **kept by size**, and **not trimmed past the slowest
connected subscriber**.

Open: the directory's name, and the hard limit at which a stalled but connected subscriber is
dropped and told to re-seed. Without one, a stuck subscriber grows the log without bound.

## 10. Logical replication

**Not a production blocker; wanted eventually** (agreed). It moves from "Maybes" to a deferred
roadmap item after physical replication.

Its strongest use is a format change. A physical replica must share the primary's
`format_version` (replication.md §7), there is no in-place upgrade (page-service.md §7), and the
format changes often. Without a logical path every format change is a dump and restore, with
downtime that grows with the database. Its other uses are feeding non-jed consumers and a smaller
wire form.

Direction (proposed, **not checked**): derive the logical stream from the physical one. A keyed
subscriber holding snapshot N applies delta N+1 and compares the two snapshots, skipping subtrees
whose pages did not change, and emits each commit's net row changes. That costs the commit path
nothing, works on an archived log, and puts no new byte contract on the committing core. It has
not been checked against deferred interiors ([deferred-interior.md](deferred-interior.md)), where
a table's root page may not move when its rows change. The alternative is to emit changes at the
mutation layer, as replication.md §7 sketches.

## 11. Amendments at ratification

| Doc | Change |
|---|---|
| [validated-cow.md](validated-cow.md) §4 | the waiter-driven flush point and its rule (§4.3); the explicit `flush`; the gate-held flush for an in-process begin (§6) |
| [transactions.md](transactions.md) §9, §12 | durability levels; the group-commit bullet in §12 becomes the built design |
| [api.md](api.md) §2.2, §2.9 | the commit level and `txid`, `wait_durable`, `durable_version`, `flush`, `pause_writes`, `backup`, the replication status probe |
| [change-notifications.md](change-notifications.md) | the durability and replication-status hook events |
| [page-service.md](page-service.md) §9, §10 | the backup name; acknowledgements, the replica wait, §9.3's two revisions, the retained log |
| [replication.md](replication.md) §4, §7, §8 | acknowledged cursors; logical replication's status |
| [../pageservice/](../pageservice/README.md) | `subscribe` and its acknowledgement, the durability notice (§5); a protocol version |
| [session.md](session.md) | the session default for the commit level |
| [cli.md](cli.md) | `jed backup` |
| [../errors/registry.toml](../errors/registry.toml) | the wait's "committed, not confirmed" result and the paused-write error, if they are SQLSTATEs |
| [simulation-testing.md](simulation-testing.md) | the flush as a step; the oracle that no commit acknowledged at a level is lost below it (§8.2 there); pause; subscribers and acknowledgements |
| [concurrency-testing.md](concurrency-testing.md) | process scenarios for subscribe, acknowledgement and the replica wait |
| [benchmarks.md](benchmarks.md) | a concurrent-committer lane: `synchronous = on` against batched commits with a `local` wait |
| override ledger | visibility before durability for a waiting commit (§4.2); no SQL control of the level (§4.4) |

## 12. Open

- The maximum waiter delay is 2 ms as built (§4.5), chosen without a benchmark sweep. Whether "no
  session holds or awaits the gate" is the right drain test under long transactions is still open.
- Whether batched commits with a `local` wait replace `synchronous = on` as the default (§4.4).
- Names: §5's as built are in [api.md](api.md) §2.11 and await the maintainer's confirmation; §7's
  are open.
- The result or SQLSTATE of a wait that did not confirm (§5) and of a rejected paused write (§7).
- Whether a credential change is refused while paused (§7).
- Which subscribers count toward the replica floor and how many are required (§9.1).
- The retained log's directory name and its hard limit (§9.4).
- The in-process subscriber callback (§9.1) was proposed and not discussed further.
- Logical replication's design (§10).
- The encryption key-block stream item still needs its model before it is built
  ([encryption.md](encryption.md) §9); nothing here changes that.

## 13. Build order

Each step is testable on its own (CLAUDE.md §11).

1. **Public backup API and CLI.** The code exists; it gives a recovery story at once.
2. **Local durable acknowledgement and group commit** (§3–§6), with `flush`. Stands alone.
   **Built**, except the three items §4.5 lists.
3. **`pause_writes`** (§7). Small; needed before step 5 is useful.
4. **Phase 7 replication, asynchronous**, with acknowledged cursors and the status probe
   (§9.1, §9.3, §9.4).
5. **The replica wait** (§9.2).
6. **Logical replication** (§10), later.
