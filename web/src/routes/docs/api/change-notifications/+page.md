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
service. The handle learns of those when it next begins a transaction or statement, or calls
`data_version`. The event says which `txid` it reached but not which tables changed (the table list
is unknown), so treat it as "anything may have changed". Several such commits seen at once arrive
as one event.

<CodeTabs topic="change-notifications" />

In TypeScript the synchronous core has `db.setCommitHook(fn)` and `db.dataVersion("main")`. The async
runtime does not expose them yet.
