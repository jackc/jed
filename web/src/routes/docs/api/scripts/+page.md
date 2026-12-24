<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Running scripts — jed</title>
	<meta name="description" content="Run a multi-statement SQL script (a migration or import) in jed from Rust, Go, or TypeScript." />
</svelte:head>

# Running scripts

To run a whole file of SQL — a migration, a seed, a data import — use **`execute_script`**. It splits
the string into statements, runs each in order, and (when no transaction is open) wraps the lot in
**one implicit transaction**, so the script is all-or-nothing: any statement's error rolls the whole
run back.

It **discards result rows** and returns a small `ScriptSummary` — statements run, total rows
affected, accrued cost. That summary is `O(1)`, so even an import of millions of rows never buffers
results in memory.

The [opening example](../opening-a-database/) imports the issue tracker into `tracker.jed`.
The following migration adds watchers, people who want notifications for a particular issue.

<CodeTabs topic="scripts" />

Go uses `db.ExecuteScript(ctx, sql)` or `session.ExecuteScript(ctx, sql)`. The context
cancels writer waits, execution checkpoints, and work between statements. Cancellation
before commit rolls back the script's implicit transaction. If the script joined an
existing transaction, it marks that block failed and the caller must roll it back.
The error has SQLSTATE `57014` and supports Go's `errors.Is` checks for
`context.Canceled` and `context.DeadlineExceeded`.

## The splitter is a primitive too

`split_statements` is the library-level building block underneath `execute_script` — a pure,
streaming statement scanner that needs no open database. A `;` inside a string literal, a quoted identifier, a
dollar-quoted string, or a comment is never treated as a boundary. When you *do* want each
statement's rows (not just a success/fail summary), loop it yourself and run the spans through the
normal `execute` / `query` path — you own the policy (one transaction or autocommit, drain the rows
or drop them).

## Transaction control inside a script

Because `execute_script` owns the implicit transaction boundary, an explicit `BEGIN`, `COMMIT`, or
`ROLLBACK` — or a `SAVEPOINT`, `RELEASE`, or `ROLLBACK TO` — **inside** the script is rejected
(`0A000`). Run on a session that already has a
transaction open and the script simply joins it — no wrapper, no auto-commit, so the caller stays in
control. For a script that manages its own transactions, use the `split_statements` loop instead.
