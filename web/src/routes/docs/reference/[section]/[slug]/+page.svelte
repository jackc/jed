<script lang="ts">
  import { base } from '$app/paths';
  import LiveSql from '$lib/components/LiveSql.svelte';
  import type { PageData } from './$types';
  let { data }: { data: PageData } = $props();
  const topic = $derived(data.topic);
</script>

<svelte:head>
  <title>{topic.title} · SQL reference — jed</title>
  <meta name="description" content={topic.summary} />
</svelte:head>

<nav
  class="not-prose mb-4 flex flex-wrap justify-between gap-2 text-sm text-jed-muted"
  data-pagefind-ignore
>
  <span>
    <a class="text-jed-accent hover:underline" href="{base}/docs/reference/{topic.section}/"
      >{data.section}</a
    >
    <span class="mx-1">/</span>
    {topic.group}
  </span>
  <a class="text-jed-accent hover:underline" href="#example">Try the example ↓</a>
</nav>
<h1>{topic.title}</h1>
<p>{topic.summary}</p>
{#if topic.aliases?.length}
  <p>
    Also indexed under {#each topic.aliases as name, i}{i ? ', ' : ''}<code>{name}</code>{/each}.
  </p>
{/if}

<h2 id="syntax">Synopsis</h2>
<pre class="overflow-x-auto"><code>{topic.syntax}</code></pre>
<details class="text-sm text-slate-600" data-pagefind-ignore>
  <summary class="cursor-pointer">How to read this syntax</summary>
  <p>
    Uppercase words are SQL, lowercase names stand for values or parts of a statement. Brackets mark
    an optional part, braces group choices separated by a vertical bar, and … or ... means repeat
    the preceding item. Type parentheses and commas as shown. Array constructors and subscripts use
    literal square brackets.
  </p>
</details>
<h2 id="parameters">Parameters</h2>
<dl class="not-prose divide-y divide-slate-200 border-y border-slate-200 text-sm">
  {#each Object.entries(topic.parameters) as [name, description]}
    <div class="grid gap-1 py-3 sm:grid-cols-[11rem_minmax(0,1fr)] sm:gap-4">
      <dt class="font-mono font-medium text-jed-ink">{name}</dt>
      <dd class="leading-6">{description}</dd>
    </div>
  {/each}
</dl>
<h2 id="result">Result</h2>
<p>{topic.result}</p>
<h2 id="example">Example</h2>
{#key topic.slug}
  <LiveSql
    demo={topic.slug}
    seed={topic.setup}
    query={topic.example}
    rows={Math.min(16, topic.example.split('\n').length + 1)}
  />
{/key}
{#if topic.difference}
  <h2 id="postgresql">PostgreSQL differences</h2>
  <p>{topic.difference}</p>
{/if}
<h2 id="related">See also</h2>
<div class="not-prose flex flex-wrap gap-2 text-sm">
  {#each data.related as link}
    <a
      href="{base}{link.href}"
      class="rounded border border-slate-200 px-2 py-1 font-mono text-jed-accent hover:bg-blue-50"
      >{link.title}</a
    >
  {/each}
</div>
{#if data.guide}<p>Guide to <a href="{base}{data.guide.href}">{data.guide.title}</a></p>{/if}
