<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Transactions — jed</title>
	<meta name="description" content="Atomic transactions in jed from Rust, Go, or TypeScript." />
</svelte:head>

# Transactions

jed has a **single writer**: at most one write transaction at a time, with readers never blocked
except during the brief commit. A transaction's changes apply all-or-nothing.

Transaction callbacks commit on success and roll back on error. Rust offers `update` and
`view`. Go uses `BeginFunc` with `TxOptions`. TypeScript uses `await db.transaction(fn)`
for writes and `await db.transaction(fn, { readOnly: true })` for a read-only snapshot.
A database creates a fresh session for the callback. You can also call these helpers on a session.

For explicit control, begin on a session and commit or roll back the transaction. Go and Rust
also support beginning a transaction on the database.

In Rust, `db.begin(AccessMode::ReadWrite)?` acquires the writer gate and owns a fresh session.
`session.begin(AccessMode::ReadOnly)?` borrows that session and pins its snapshot. Either
mode works on either handle. Commit or roll back the returned guard explicitly, or let it
drop to roll back, including on early return or panic. Host commit reports `25P02` after
rolling back a failed block.

TypeScript's `await session.begin({ readOnly, signal })`
returns a transaction that owns the session until it ends. Use `tx` for every statement
inside a callback. A competing write through `db` waits for the writer, then fails with
`55P03` after five seconds by default. Set `lockTimeoutMs` on open or on the session
to change the wait. Zero waits indefinitely. A transaction's `signal` applies to its
statements, fetches and commit. Rollback remains available after cancellation.

Rust closures borrow the guard, so only the caller can consume it. In a transaction guard, issuing `COMMIT` or `ROLLBACK` as SQL is refused with `2D000` and fails the
block like any other error. If your closure swallows a statement error and returns normally,
`update` reports `25P02` instead of pretending to commit — a failed transaction commits nothing.
Savepoints (below) work inside the closure as usual. (The async TypeScript runtime drives the block
through the session and does not yet enforce this: a `COMMIT` inside its closure commits through the
session, and later statements autocommit.)

A writable transaction that makes no persistent changes commits without rewriting the database or
issuing an fsync. This includes empty transactions, SELECT-only work, and zero-row writes without
other effects. Temporary-only changes stay in the session; attachment-only changes persist only the
changed attached database. A query that advances a sequence still writes, even if it returns no rows.
The read-only `view` helper remains useful for enforcing access restrictions and avoiding writer contention.

Open a [fresh copy of `tracker.jed`](../opening-a-database/). Raise issue 1's priority and
assign it to User 17 in a single transaction. A failure during assignment also undoes the
priority change.

<CodeTabs topic="transactions" />

In Go, call `db.BeginFunc(ctx, jed.TxOptions{}, fn)` for a read-write transaction or
`db.BeginFunc(ctx, jed.TxOptions{AccessMode: jed.ReadOnly}, fn)` for a read-only one, or the same
method on a session. It rolls back and releases its locks and snapshot pins before propagating a
panic. The context controls transaction admission and the check before commit; pass it to
`tx.Exec` / `tx.Query` inside the callback to cancel those statements too. Callbacks run
synchronously and are never forcibly interrupted.

For a manual block, `db.Begin(ctx, opts)` or `session.Begin(ctx, opts)` returns a
`*jed.Transaction`. The context bounds the wait to begin; after that, each statement takes its own
context. End the transaction with `tx.Commit(ctx)` or `tx.Rollback(ctx)`; a deferred
`tx.Rollback(ctx)` does nothing after a commit. `Commit` with a canceled context rolls back instead,
and `Commit` of a transaction a statement failed rolls back and returns `25P02`. Running `COMMIT` or
`ROLLBACK` as SQL through a `Transaction` is `2D000`.

## Savepoints

Inside a transaction, savepoints give you nested rollback with PostgreSQL's semantics. Run them as
ordinary SQL on the open transaction — there are no extra API methods:

```sql
BEGIN;
UPDATE issues SET priority = 2 WHERE id = 1;
SAVEPOINT before_assignment;
INSERT INTO assignments VALUES (1, 17);
ROLLBACK TO SAVEPOINT before_assignment;  -- discard the new assignment
RELEASE SAVEPOINT before_assignment;
COMMIT;                                   -- keep the priority change
```

`ROLLBACK TO` undoes everything since the savepoint — rows, schema changes, sequence advances,
temporary tables, and writes to attached databases — and keeps the savepoint so you can roll back to
it again. It is also how a transaction recovers after an error: once a statement fails, every other
statement is rejected with `25P02` until you `ROLLBACK` or `ROLLBACK TO` a savepoint taken before the
error. Savepoint names may repeat; `RELEASE` and `ROLLBACK TO` use the most recent one.

A savepoint statement outside a transaction is `25P01`, and a name with no savepoint is `3B001`.
Because sequences in jed are transactional, a value handed out after a savepoint is handed out again
after `ROLLBACK TO` (PostgreSQL would skip it).

## Isolation

Readers see the last committed state and run without blocking against an in-flight writer; the only
exclusive moment is the commit itself. This is **not** MVCC — there is exactly one committed version
plus the current writer's pending changes. It keeps the model simple and the read path nearly
lock-free.

## Durability

With the default `synchronous = on`, a successful file-backed commit makes its persistent changes
durable. Steady-state commits write changed pages and a validation manifest, then issue one durable
flush. File growth and recovery may require additional flushes; a transaction with no persistent
changes needs none. On macOS, jed uses `F_FULLFSYNC`; latency depends on the storage device and host.

With `synchronous = off`, commits become visible before the later batch flush and can be lost after
an OS crash or power failure. `skip_fsync` is a separate, unsafe scratch-data option. See
[durability settings](../opening-a-database/#durability) for the guarantees and flush interval.

Group related writes in one transaction to make them atomic and amortize durable flushing.
