<script lang="ts">
  import { base } from '$app/paths';
  import { afterNavigate } from '$app/navigation';
  import type { PageData } from './$types';
  let { data }: { data: PageData } = $props();
  let query = $state('');
  let grouped = $state(false);
  // The first load has no `from`. Its callback runs after the scripts start, so resetting there would
  // discard a filter typed into the prerendered page.
  afterNavigate(({ from, to }) => {
    if (from && from.url.pathname !== to?.url.pathname) {
      query = '';
      grouped = false;
    }
  });
  const matches = $derived(
    data.items.filter((t) =>
      [t.title, t.group, t.summary].some((field) =>
        field.toLowerCase().includes(query.trim().toLowerCase())
      )
    )
  );
  const groups = $derived(grouped ? [...new Set(matches.map((t) => t.group))].sort() : ['']);
</script>

<svelte:head>
  <title>{data.name} · SQL reference — jed</title>
  <meta
    name="description"
    content="Look up SQL {data.name.toLowerCase()} in jed, with syntax, restrictions and editable issue tracker examples."
  />
</svelte:head>

<h1>{data.name}</h1>
<p>
  Look up syntax, parameters and examples that run against the
  <a href="{base}/docs/sample-database/">issue tracker</a>. For a word with several meanings, try
  the <a href="{base}/docs/reference/keywords/">keyword index</a>.
  {#if data.name === 'Expressions'}
    See also <a href="{base}/docs/reference/lexical/#parameters">bound parameters</a>,
    <a href="{base}/docs/reference/functions/">functions and operators</a> and
    <a href="{base}/docs/reference/types/">data types</a>.
  {/if}
</p>

<div class="not-prose" data-testid="reference-index">
  <div class="mb-4 flex flex-wrap items-center gap-3" data-pagefind-ignore>
    <input
      type="search"
      aria-label="Filter {data.name.toLowerCase()}"
      placeholder="Filter {data.name.toLowerCase()}…"
      bind:value={query}
      class="min-w-0 grow rounded-md border border-slate-300 px-3 py-2 text-sm focus:border-jed-accent"
    />
    <label class="flex items-center gap-2 text-sm"
      ><input type="checkbox" bind:checked={grouped} /> Group by category</label
    >
    <span class="text-sm text-jed-muted" aria-live="polite">{matches.length} entries</span>
  </div>
  {#each groups as group}
    {#if group}<h2 class="mt-7 mb-2 text-lg font-semibold text-jed-ink">{group}</h2>{/if}
    <ul class="divide-y divide-slate-200 border-y border-slate-200">
      {#each matches.filter((t) => !group || t.group === group) as item}
        <li>
          <a
            class="grid gap-1 rounded px-2 py-3 text-sm hover:bg-blue-50 sm:grid-cols-[minmax(12rem,32%)_1fr] sm:gap-5"
            href="{base}{item.href}"
          >
            <span class="font-mono font-semibold text-jed-accent">{item.title}</span>
            <span class="text-slate-700">{item.summary}</span>
          </a>
        </li>
      {/each}
    </ul>
  {/each}
  {#if !matches.length}<p>
      No matching entries. <button class="text-jed-accent underline" onclick={() => (query = '')}
        >Clear filter</button
      >
    </p>{/if}
</div>
