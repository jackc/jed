<script lang="ts">
  import { base } from '$app/paths';
  import type { LayoutProps } from './$types';
  let { data, children }: LayoutProps = $props();
</script>

{@render children()}

{#if data.references.length}
  <h2>SQL reference</h2>
  <nav class="not-prose flex flex-wrap gap-2 text-sm" aria-label="Related SQL reference">
    {#each data.references as ref}
      <a
        class="rounded border border-slate-200 px-2 py-1 font-mono text-jed-accent hover:bg-blue-50"
        href="{base}{ref.href}">{ref.title}</a
      >
    {/each}
  </nav>
{/if}
