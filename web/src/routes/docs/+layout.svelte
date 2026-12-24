<script lang="ts">
  import { base } from '$app/paths';
  import { page } from '$app/state';
  import { afterNavigate } from '$app/navigation';
  import { DOCS_NAV } from '$lib/content/docs-nav.ts';
  import Search from '$lib/components/Search.svelte';

  // Docs chrome: a section sidebar + the prose content area that every docs page (Markdown or
  // Svelte) renders into. `data-pagefind-body` marks the article as the indexed content and
  // `data-pagefind-ignore` keeps the nav out of search results (Pagefind, wired at build).
  let { children } = $props();
  let expanded = $state(false);
  afterNavigate(() => {
    expanded = false;
  });

  function isActive(href: string): boolean {
    return (
      page.url.pathname.startsWith(`${base}${href}`) &&
      (href !== '/docs/' || page.url.pathname === `${base}${href}`)
    );
  }
</script>

<div class="grid grid-cols-1 gap-8 md:grid-cols-[14rem_minmax(0,1fr)]">
  <aside
    class="md:sticky md:top-4 md:max-h-[calc(100vh-2rem)] md:self-start md:overflow-y-auto md:pr-2"
    data-pagefind-ignore
  >
    <div class="mb-5">
      <Search />
    </div>
    <button
      class="mb-3 flex w-full items-center justify-between rounded-md border border-slate-200 px-3 py-2 text-sm md:hidden"
      aria-expanded={expanded}
      aria-controls="docs-links"
      onclick={() => (expanded = !expanded)}
    >
      Browse documentation <span aria-hidden="true">{expanded ? '−' : '+'}</span>
    </button>
    <nav id="docs-links" class="space-y-5 text-sm md:block" class:hidden={!expanded}>
      {#each DOCS_NAV as section (section.title)}
        <div>
          <p class="mb-2 text-xs font-semibold tracking-wide text-jed-muted uppercase">
            {section.title}
          </p>
          <ul class="space-y-1 border-l border-slate-200">
            {#each section.links as link (link.href)}
              <li>
                <a
                  href="{base}{link.href}"
                  class="-ml-px block border-l-2 py-0.5 pl-3 {isActive(link.href)
                    ? 'border-jed-accent font-medium text-jed-accent'
                    : 'border-transparent text-slate-600 hover:border-slate-300 hover:text-jed-ink'}"
                >
                  {link.title}
                </a>
              </li>
            {/each}
          </ul>
        </div>
      {/each}
    </nav>
  </aside>

  <article class="prose max-w-none" data-pagefind-body>
    {@render children()}
  </article>
</div>
