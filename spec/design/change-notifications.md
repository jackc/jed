# Change notifications — design

> Status: ✅ landed in Rust, Go and the TS synchronous core. The TS async runtime does not expose it
> yet (§8).

A host that caches query results, or mirrors a table into a UI, needs to know when the database
changed. jed gives it two things, both on the `Database` handle ([api.md](api.md) §1):

- **`data_version(database)`**, a cheap "has anything committed since" probe, in the spirit of
  SQLite's `PRAGMA data_version`;
- **a commit hook**, a host callback run after each commit with the tables it changed and its
  `txid`, in the spirit of SQLite's `sqlite3_commit_hook` (which runs before the commit and may veto
  it; jed's runs after and may not).

Both cover commits made by other processes through the page service
([page-service.md](page-service.md)) as well as this handle's own. Neither is SQL: PostgreSQL's
`LISTEN`/`NOTIFY` is a server feature with no counterpart in an embedded library, and an untrusted SQL
session must not be able to observe or schedule host code ([session.md](session.md)).

## 1. `data_version`

`data_version(database) -> u64` returns the `txid` of the newest commit to `database` (`main` or an
attachment's name) that this handle can see **now**: it first brings the handle up to date with
other processes, exactly as a read begin does (a page-service owner adopts its clients' commits; a
page client asks its owner, one round trip), then reads that database's committed `txid`.

- Two calls return the same value iff no commit to that database became visible in between. The
  value only grows while the database stays attached.
- Every commit that advances a database's `txid` changes it, whoever made it: this handle, another
  handle, another process. A page-service maintenance commit (transactions.md §2.1) advances `txid`
  without changing any table, so it changes `data_version` too. An unchanged commit
  (transactions.md §2.1) does not.
- An in-memory database's or attachment's `txid` advances on each commit (api.md §3), so the
  probe works the same there; nothing outside the handle can commit to it.
- `temp` and a name that is not attached are `42704`, as for the storage accessors.
- It delivers queued commit events (§3) before returning, so a host that only polls still drains
  the hook.

It is the same number as the commit event's `txid` and the integrity check's version, so a host can
compare a remembered `data_version` against later events.

## 2. The commit hook

`set_commit_hook(hook | none)` installs, replaces or removes the handle's one hook. A hook receives
one **commit event** per database a commit changed:

| field | meaning |
|---|---|
| `database` | `main` or the attachment's name |
| `txid` | that database's `txid` after the commit |
| `tables` | the tables the commit changed, sorted (§2.1); **unknown** when the handle could not learn them (§2.2) |
| `schema_changed` | the commit changed the database's catalog; `true` when `tables` is unknown |

A transaction that changes main and an attachment yields two events, main's first, then the
attachments' in name order (bytewise). Session-local temporary tables are never reported: they do
not commit to a database.

### 2.1 Which tables a commit changed

A table or materialized view is listed when the transaction changed its stored rows: it inserted,
updated or deleted at least one of its rows (directly, through a foreign-key action, a writable CTE,
or `MERGE`), truncated it while it held rows, refreshed it, created it, dropped it, or rewrote it (an `ALTER` that
rewrites rows). A rename lists both names. This is per relation the same test transactions.md §2.1
applies per database: the relation's committed row store differs from the one the transaction
started from, so an UPDATE assigning a row its existing value lists the table, and a zero-row DELETE
does not. A table whose only change is in the catalog (a new index, a constraint, a comment, a
column default) is not listed; `schema_changed` reports it. A sequence is not a table and is never
listed. Creating, dropping, renaming or redefining one (`ALTER SEQUENCE s INCREMENT BY 2`) is a
catalog change and sets `schema_changed`. Moving only its counter (`nextval`, `setval`,
`ALTER SEQUENCE s RESTART`) is not: a commit that only does that yields an event with no tables and
`schema_changed` false.

Names are the relations' exact names, sorted by bytes (UTF-8), so every core lists the same names in
the same order (CLAUDE.md §8).

### 2.2 Another process's commits

Under the page service ([page-service.md](page-service.md)) every commit to a database passes
through its one owner, and a client commit carries its table set to it (`commit_end`,
[spec/pageservice/README.md](../pageservice/README.md) §3.5). So:

- **An owner** reports each client commit with its exact table set when it publishes it, as it
  reports its own commits.
- **A page client with a hook watches its owner** (README.md §3.8): the owner sends it a notice of
  each commit another process makes, with that commit's table set, as the commit lands. The client
  reports it at once, while idle too; it need not begin a transaction to hear of it. Its own commits
  it reports itself, and the owner does not echo them.

Only a commit whose committer did not know its set is reported with `tables` unknown (and
`schema_changed` true). A host treats an unknown table set as "anything may have changed".

What a handle hears of by no notice, it learns of when it next looks: at a transaction begin, an
autocommit statement's begin, or `data_version` (§1), the points where it adopts a newer snapshot.
When it observes a database at a `txid` newer than any it has reported, and the database is not one
it watches, it delivers **one** event for it: `txid` is the newest observed, `tables` is unknown,
and `schema_changed` is true. Several commits observed at once fold into that one event. That
covers:

- an attached database served by another process: attachments are not watched (§8);
- the commits a client missed while it had no connection to watch on: when it reconnects after a
  lost connection or a handoff (README.md §6.5) and watches again, the commits between its last
  report and the new watch's `txid` fold into one unknown-tables event;
- a backlog the owner folded: a watcher that fell more than 256 notices behind receives one notice
  for the newest commit with its tables unknown (README.md §3.8).

A hook installed on a page client starts from its owner's published `txid` when the watch takes
effect, not from the client's older snapshot: the commits before it are not reported.

An owner's maintenance commit (page-service.md §6) is reported by no one: it changes no table, the
owner does not report it, and its notices skip it. A client that observes it while not watching
reports it within an unknown-tables event, like any other commit it did not make.

### 2.3 Delivery

- **Order.** Events are delivered one at a time, never concurrently, in the order the commits
  became durable or were observed. For each database, `txid` strictly increases across the events
  delivered.
- **When.** A commit's events are queued when the commit is durable, before any other session can
  begin on top of it. The committing call delivers the queue after it has released the writer gate
  and every lock, before returning to the host. If another thread is already delivering, that
  thread delivers the new events too, and the committing call returns without waiting. Observed
  events (§2.2) are delivered by the call that observed them, the same way. Events that arrive with
  no call to deliver them — an owner's client commit, a watcher's commit notice — are delivered by a
  delivery thread the handle starts for them, which ends when the queue is empty (TS: a later turn
  of the engine thread's event loop, never inside another call; while a session on the handle holds
  the writer gate, the block's end delivers them instead, since TS cannot wait for the gate). The
  hook therefore runs while the host is idle, on a thread the host did not choose.
- **Reentrancy.** A hook may use the handle, including committing. A commit made inside a hook
  queues its events; they are delivered after the running hook returns, by the delivery already in
  progress.
- **Failure.** A hook cannot fail the commit: the commit is already durable. If a hook panics or
  throws, the error propagates out of the call that was delivering; the events after it stay queued
  and are delivered at the next delivery point. On a delivery thread (or TS event-loop turn) no call
  is there to receive it: that delivery ends and the process carries on.
- **Installing.** A newly installed hook starts from the handle's current committed `txid`s: it is
  told of later commits only. Removing the hook discards queued events. Attaching a database starts
  reporting it from its `txid` at attach; detaching stops.
- **Not reported.** Unchanged commits (transactions.md §2.1), rolled-back transactions, a failed
  commit, temp-only work, and `compact` (it rewrites the file, not its contents).
- **Cost.** A handle without a hook does no notification work beyond one flag test per commit and
  per read begin, and its owner sends it no notices. A commit computes its table set when a hook is
  installed or the handle takes part in the page service (a client sends every commit's set; a
  serving owner sends its own commits' sets to watchers): one identity comparison per relation.

The hook runs on whichever host thread delivers. It sees no wall clock and no per-core detail: an
event is the four fields above, identical in every core for the same commits.

## 3. Per-core surface

| | Rust | Go | TS (synchronous core) |
|---|---|---|---|
| probe | `db.data_version("main")? -> u64` | `db.DataVersion("main") (uint64, error)` | `db.dataVersion("main"): bigint` |
| hook | `db.set_commit_hook(Some(Arc::new(\|e: &CommitEvent\| …)))` | `db.SetCommitHook(func(e jed.CommitEvent) {…})`, `nil` removes | `db.setCommitHook((e: CommitEvent) => …)`, `null` removes |
| event | `CommitEvent { database: String, txid: u64, tables: Option<Vec<String>>, schema_changed: bool }` | `CommitEvent{Database string; Txid uint64; Tables []string; TablesKnown bool; SchemaChanged bool}` | `{ database: string; txid: bigint; tables: string[] \| null; schemaChanged: boolean }` |

## 4. Implementation

Each `Database` keeps a notification state behind one lock: the hook, a queue of events, a
`delivering` flag, per database the newest `txid` it has reported (`seen`), and whether main is
watched.

- **Local commits.** When a hook is installed or the handle is a page client or a serving owner, the
  commit computes each changed database's table set by comparing every relation's row store in the
  working snapshot with the committed one (the identity test the unchanged-commit rule already uses,
  per relation instead of per database) and its `schema_changed` from the catalog generation and a
  sequence-definition generation (a sequence's counter moves without bumping either). Once
  the database's commit is durable, it queues the event and raises `seen`, before publishing the new
  root. A page client sends main's set in its `commit_end`.
- **Owner.** When it publishes a client commit, an owner queues the commit's event (from the
  `commit_end`) and raises `seen`, before its own sessions can adopt the commit, and queues a notice
  on every other watching connection. Publishing its own commit queues the notices the same way.
- **Watching.** Installing a hook on a page client sends `watch_commits` on (removing it, off) and
  raises main's `seen` to the reply's `txid`. A connection that ends stops the watch it started (a
stale connection closed after a reconnect leaves the new connection's watch alone); a client that
  reconnects with a hook installed watches again and, when the reply's `txid` is above `seen`,
  queues one unknown-tables event for it. A commit notice above `seen` queues its event and raises
  `seen`. A page client's own commit is queued when its `committed` reply is read, before any later
  notice: the reply and the notices share one stream, so the per-database order holds without the
  engine thread having published the commit yet.
- **Observation.** After a read or write begin pins the committed roots, and in `data_version`,
  each pinned database that is not watched and whose `txid` is above `seen` queues an unknown-tables
  event and raises `seen`. A local commit raises `seen` before its root is visible, so its own commit
  is never also observed as another process's; a writer observes its base before it commits on top of
  it, so per-database order holds.
- **Delivery** takes the queue's head under the lock, releases it, runs the hook, and repeats until
  the queue is empty; the `delivering` flag makes a second deliverer (another thread, or a hook's own
  commit) leave its events to the first.

## 5. Tests

Per-core host-API tests (api.md is a per-core surface, conformance.md §1.2) cover: an autocommit and
a block commit's event; table sets for INSERT, a zero-row DELETE, an UPDATE to the same value,
deleting every row, CREATE/DROP/RENAME, DDL with no row change, sequence DDL and counter-only
sequence commits, a writable CTE and a foreign-key cascade; main plus an in-memory attachment in
one transaction; an unchanged commit and a rollback reporting nothing; reentrant commits from inside
the hook; replacing and removing the hook; and `data_version` over all of these.

The cross-process case lives in the process corpus
(`spec/conformance/process/change_notifications.process.toml`, concurrency-testing.md §10): an owner
and a page client (every Rust/Go/Node pairing) commit in turn; each reports its own commits and the
other's with exact tables — the client while idle, from the owner's notices — and `data_version`
agrees on both sides. Running in every pairing pins the table sets, the wire encoding of
`commit_end` and `commit_notice`, and the event text across cores. The simulator checks every
process's events under faults (simulation-testing.md §8.3).

## 6. Decisions and alternatives

- **Post-commit, not pre-commit.** SQLite's commit hook can turn a commit into a rollback; jed's
  host already decides whether to commit, and a hook that ran inside the commit window would hold
  the writer gate while running host code. So the hook runs after, and cannot veto.
- **One hook per handle.** Like SQLite. A host that wants several fans out itself.
- **`txid`, not a private counter.** SQLite's `data_version` is an opaque per-connection counter that
  ignores the connection's own commits. jed's is the database's `txid`, which already exists, is
  the same in every process, and matches the event's `txid`; including this handle's own commits is
  what a cache invalidator wants.
- **Table sets travel with the commit.** A process that did not make a commit cannot derive its
  table set by comparing catalogs: under deferred interiors a table's root page may not move when its
  rows change ([format.md](../fileformat/format.md), table state entry). The committer knows it
  exactly, and every client commit already passes through the owner, so `commit_end` carries it
  (protocol version 2). The owner trusts it as it trusts the rest of the delta's meaning: it decides
  nothing but the events reported.
- **Pushed, not polled.** A client hears of a commit from its owner's notice rather than at its next
  begin, so a UI or cache in another process reacts while idle. Only clients with a hook watch, so a
  process that does not ask pays nothing; the owner already serializes every commit, so a notice
  costs one small frame per watcher per commit. A watcher's notices are queued apart from the commit
  path and fold past 256, so a stalled client never holds up a commit or grows the owner's memory
  without bound.
- **No replay window.** A watch reports commits from its reply onward; the owner keeps no history of
  table sets. A client that reconnects reports the commits it missed as one unknown-tables event, as
  a handle without notices would. A replay window would make reconnection exact at the cost of
  owner state and a cursor in `watch_commits`; reconnection is rare enough that it was left out.

## 7. Decisions recorded

- Client commits carry their table set in `commit_end`, and the owner pushes commit notices to
  watching clients (decided 2026-12-04; spec/pageservice/README.md §3.5, §3.8; protocol version 2).

## 8. Follow-ons

- **Watching attached databases.** An attachment served by another process is still reported by
  observation (§2.2). Watching it means its inner connection forwards notices to the handle's
  notifier under the attachment's name, and re-watches when it reconnects.
- The TS async runtime ([ts-runtime.md](ts-runtime.md)): `dataVersion` as a worker request, and
  events forwarded from the worker to a main-thread hook.
