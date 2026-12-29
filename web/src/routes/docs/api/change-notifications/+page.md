<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Change notifications — jed</title>
	<meta name="description" content="Learn when a jed database changed: a post-commit hook and a cheap data-version probe." />
</svelte:head>

# Change notifications

A host that caches query results, or mirrors a table into a UI, needs to know when the database
changed. jed offers two tools on the database handle:

- **A commit hook.** Install one function per handle. After each commit it receives the database
  (`main` or an attachment's name), that database's new `txid`, and the tables and materialized
  views whose rows the commit changed, sorted by name, plus whether the commit changed the schema.
  A transaction that changes main and an attachment produces one event for each.
- **`data_version(database)`.** Returns the `txid` of the newest commit to that database the handle
  can see now. If two calls return the same value, nothing committed in between. It is cheap enough
  to poll.

The hook runs **after** the commit, so it cannot veto it. Events arrive one at a time, in commit
order, with no lock held, so the hook may itself query or write the database. A commit made inside
the hook is reported after the hook returns. Rolled-back transactions and commits that changed
nothing are not reported.

Both tools also cover commits that **other processes** make to the same file through jed's page
service, with the tables each one changed. The process that owns the file hears of every other
process's commit as it lands. Any other process with a hook installed asks the owner to tell it
too, so its hook runs even while it is idle. These events run on a thread the handle starts for
them, not on one of yours (in TypeScript, on a later turn of the event loop).

Sometimes the table list is unknown, and the event says only which `txid` the database reached.
This happens after a lost connection to the owner (the commits missed meanwhile arrive as one
event), and for attached databases another process owns. Treat an unknown list as "anything may
have changed".

Use [`tracker.jed` from the opening example](../opening-a-database/). Updating the priority of
issue 1 tells the hook that the `issues` table changed.

<CodeTabs topic="change-notifications" />

In TypeScript, use `await db.dataVersion("main")` to read the latest visible commit ID as a
`bigint`. Install a listener with `await db.setCommitHook(fn)`. The database worker forwards
events in order to the application thread. The listener receives `database`, `txid`, `tables`
and `schemaChanged`. Its return value does not delay the commit. Pass `null` to remove it.
