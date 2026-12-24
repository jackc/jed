<script lang="ts">
  import { base } from '$app/paths';
  import type { PageData } from './$types';
  let { data }: { data: PageData } = $props();
  let query = $state('');
  const matches = $derived(
    data.entries.filter(({ word }) => word.includes(query.toUpperCase().trim()))
  );
</script>

<svelte:head>
  <title>SQL keywords — jed</title>
  <meta
    name="description"
    content="Find where jed accepts an SQL keyword and how to use it as an identifier."
  />
</svelte:head>
<h1>Keywords</h1>
<p>
  jed recognizes keywords by position. No word is reserved everywhere. Use <code>AS "from"</code> to
  make a keyword unambiguous as a column label. See
  <a href="{base}/docs/reference/lexical/#identifiers">identifier rules</a>.
</p>
<p>
  Choose a word’s context to see the syntax. For instance, <a
    href="#using"
    onclick={() => (query = '')}>USING</a
  >
  can introduce a join key, a data source or an index method.
</p>

<div class="not-prose flex items-center gap-4" data-pagefind-ignore>
  <input
    type="search"
    bind:value={query}
    aria-label="Filter keywords"
    placeholder="Filter keywords…"
    class="min-w-0 grow rounded-md border border-slate-300 px-3 py-2 text-sm focus:border-jed-accent"
  />
  <span class="text-sm text-jed-muted" aria-live="polite">{matches.length} words</span>
</div>
<dl class="not-prose mt-4 divide-y divide-slate-200 border-y border-slate-200 text-sm">
  {#each matches as entry}
    <div
      id={entry.word.toLowerCase()}
      class="grid gap-2 px-2 py-3 target:bg-blue-50 sm:grid-cols-[11rem_1fr]"
    >
      <dt class="font-mono font-medium text-jed-ink">
        <a href="#{entry.word.toLowerCase()}">{entry.word}</a>
      </dt>
      <dd class="flex flex-wrap gap-x-4 gap-y-1">
        {#each entry.links as link}
          <a class="text-jed-accent hover:underline" href="{base}{link.href}">{link.title}</a>
        {/each}
      </dd>
    </div>
  {:else}
    <p class="py-3">
      No supported context found. <button
        onclick={() => (query = '')}
        class="text-jed-accent underline">Clear filter</button
      >
    </p>
  {/each}
</dl>
<h2 id="exceptions">Other recognized words</h2>
<p>
  The parser checks <code>{data.aliasOnly.join(', ')}</code> when deciding whether a word can be a
  bare output label. This does not enable commands such as <code>GRANT</code> or clauses such as
  <code>FETCH FIRST</code>.
</p>
<p>
  jed rejects <code>MATCH PARTIAL</code>, <code>REINDEX (TABLESPACE …)</code> and
  <code>UNLOGGED</code> with <code>0A000</code>. See
  <a href="{base}/docs/reference/postgresql/">PostgreSQL differences</a>.
</p>
