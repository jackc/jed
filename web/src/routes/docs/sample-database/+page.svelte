<script lang="ts">
  import { base } from '$app/paths';
  import LiveSql from '$lib/components/LiveSql.svelte';
  import { dashboard } from '$lib/content/tracker.ts';

  const detail = `SELECT i.id, i.title, p.display_name AS reporter,
       date '1970-01-01' + i.created::integer AS opened
FROM issues AS i
JOIN people AS p ON p.id = i.author_id
WHERE i.project_id = 2 AND i.status = 1
ORDER BY i.created, i.id;`;

  const tables = {
    organizations: 'id org_name',
    people: 'id display_name',
    teams: 'id org_id team_name',
    memberships: 'team_id person_id',
    projects: 'id org_id team_id project_name',
    milestones: 'id project_id milestone_name',
    issues: 'id project_id author_id milestone_id status priority title created updated',
    comments: 'id issue_id author_id body posted',
    labels: 'id org_id label_name',
    issue_labels: 'issue_id label_id',
    assignments: 'issue_id person_id',
    activity: 'id issue_id event_name occurred',
    dependencies: 'issue_id blocker_id'
  };

  const targets: Record<string, keyof typeof tables> = {
    org_id: 'organizations',
    person_id: 'people',
    author_id: 'people',
    team_id: 'teams',
    project_id: 'projects',
    milestone_id: 'milestones',
    issue_id: 'issues',
    label_id: 'labels',
    blocker_id: 'issues'
  };

  // A table can point to the same parent twice (dependencies). Keep both edges.
  const links = Object.entries(tables).flatMap(([from, columns]) =>
    columns
      .split(' ')
      .filter((column) => column in targets)
      .map((column) => ({
        from,
        column,
        to: targets[column]
      }))
  );
  let focus = $state<keyof typeof tables>('issues');
  const parents = $derived(links.filter((edge) => edge.from === focus));
  const children = $derived(links.filter((edge) => edge.to === focus));
</script>

<svelte:head>
  <title>Sample database · Issue tracker — jed</title>
  <meta
    name="description"
    content="Run queries against the issue tracker used throughout the jed examples. Explore the 13 related tables or download the SQL setup script."
  />
</svelte:head>

<h1>Sample database</h1>
<p>
  The examples use an issue tracker with 20 tickets across seven projects. Each live editor starts
  with its own copy. Edit a query and choose <strong>Run</strong> to try it.
  <strong>Reset</strong> restores the original query and data in that editor. For a larger editor
  with a schema browser, <a href="{base}/tool/">open the tracker in the database tool</a>.
</p>
<p>
  <a href="{base}/issue-tracker.sql" download>Download issue-tracker.sql</a> to run the same
  examples locally. Load the script once into an empty database, as shown in
  <a href="{base}/docs/api/opening-a-database/">Opening a database</a>. If an example lists
  additional setup, run that SQL before its query.
</p>

<h2 id="dashboard">Count open issues</h2>
<p>
  Project 2 has three open issues. Project 7 has no issues at all. The <code>LEFT JOIN</code>
  keeps both projects, and <code>count(i.id)</code> counts only matching issues. Try changing the
  status to <code>0</code> to count closed issues.
</p>
<LiveSql demo="trackerDashboard" title="Open issues by project" query={dashboard} />

<h2 id="schema">Explore the schema</h2>
<p>
  Choose a table to see how to join it to its neighbors. Each arrow points from a column to the ID
  it identifies. The tracker enforces primary keys on <code>id</code> columns. The other links are conventions
  in the data, with no foreign key constraints.
</p>

<div class="not-prose rounded-lg border border-slate-200 bg-slate-50 p-4 text-sm">
  <label class="flex flex-wrap items-center gap-2 font-semibold">
    Show connections for
    <select class="rounded border border-slate-300 bg-white p-1 font-mono" bind:value={focus}>
      {#each Object.keys(tables) as name}
        <option value={name}>{name}</option>
      {/each}
    </select>
  </label>
  <div
    class="mt-4 grid grid-cols-1 items-center gap-3 lg:grid-cols-[1fr_auto_1fr]"
    aria-live="polite"
  >
    <div class="space-y-2">
      {#each children as edge}
        <div
          class="flex items-center justify-between gap-2 rounded border border-slate-200 bg-white px-2 py-1"
        >
          <code>{edge.from}.{edge.column}</code>
          <span class="text-jed-accent" aria-label="references"
            ><span class="lg:hidden">↓</span><span class="hidden lg:inline">→</span></span
          >
        </div>
      {:else}
        <p class="text-jed-muted">No incoming links</p>
      {/each}
    </div>
    <div class="rounded bg-jed-ink px-3 py-3 text-center font-mono font-semibold text-white">
      {focus}{children.length ? '.id' : ''}
    </div>
    <div class="space-y-2">
      {#each parents as edge}
        <div class="rounded border border-slate-200 bg-white px-2 py-1">
          <code>{edge.column} <span class="text-jed-accent">→</span> {edge.to}.id</code>
        </div>
      {:else}
        <p class="text-jed-muted">No outgoing links</p>
      {/each}
    </div>
  </div>
</div>

<p>
  Names, titles and comment bodies use <code>text</code>. All other columns use
  <code>bigint</code> (<code>i64</code>). A row in <code>dependencies</code> means
  <code>blocker_id</code> blocks <code>issue_id</code>. Follow the chain from issue 4 back through 3
  and 2 to issue 1.
</p>

<div class="overflow-x-auto">
  <table>
    <thead><tr><th>Table</th><th>Columns in declaration order</th></tr></thead>
    <tbody>
      {#each Object.entries(tables) as [table, columns]}
        <tr id={table}
          ><th scope="row"><code>{table}</code></th>
          <td><code>{columns.split(' ').join(', ')}</code></td></tr
        >
      {/each}
    </tbody>
  </table>
</div>

<h2 id="codes">Read the codes and dates</h2>
<ul>
  <li>
    <code>status</code> is 0 for closed or 1 for open in the dashboard. Codes 2 and 3 are other active
    states. The benchmark assigns them no further names.
  </li>
  <li><code>priority</code> ranges from 0 (lowest) to 3 (critical).</li>
  <li>
    <code>created</code>, <code>updated</code>, <code>posted</code> and <code>occurred</code>
    count days since January 1, 1970. Add the count to that date to read it on a calendar.
  </li>
</ul>
<LiveSql demo="trackerDetails" title="Open issues in Project 2" query={detail} />

<p>
  The data is a fixed slice of the synthetic issue tracker used in jed's application benchmarks. It
  preserves the original IDs, a maximum of three replies per issue and the first and last activity
  events. Gaps in IDs are expected. Continue to the <a href="{base}/docs/sql/select/">query guide</a
  >
  to try more joins and filters.
</p>
