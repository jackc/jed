// The docs sidebar structure (CLAUDE.md §6). Two content axes, kept as separate sections (the user
// note): the EMBEDDING API (per-language, switched by the nav selector) and the SQL itself
// (language-neutral, with live runnable panels), plus a generated REFERENCE. hrefs are base-relative
// (the layout prepends $app/paths base) and end in '/' to match trailingSlash: 'always'.

export type DocLink = { title: string; href: string };
export type DocSection = { title: string; links: DocLink[] };

export const DOCS_NAV: readonly DocSection[] = [
  {
    title: 'Getting started',
    links: [
      { title: 'Introduction', href: '/docs/' },
      { title: 'Installation', href: '/docs/install/' },
      { title: 'Preview status', href: '/docs/status/' },
      { title: 'Release & upgrade notes', href: '/docs/releases/' }
    ]
  },
  {
    title: 'Embedding API',
    links: [
      { title: 'Opening a database', href: '/docs/api/opening-a-database/' },
      { title: 'Queries & parameters', href: '/docs/api/queries/' },
      { title: 'Transactions', href: '/docs/api/transactions/' },
      { title: 'Change notifications', href: '/docs/api/change-notifications/' },
      { title: 'Running scripts', href: '/docs/api/scripts/' },
      { title: 'Authorization', href: '/docs/api/authorization/' },
      { title: 'Resource limits', href: '/docs/api/resource-limits/' },
      { title: 'Session variables', href: '/docs/api/session-variables/' },
      { title: 'Host functions', href: '/docs/api/host-functions/' },
      { title: 'Host types', href: '/docs/api/host-types/' }
    ]
  },
  {
    title: 'SQL',
    links: [
      { title: 'Types', href: '/docs/sql/types/' },
      { title: 'Tables & constraints', href: '/docs/sql/tables/' },
      { title: 'Temporary tables', href: '/docs/sql/temp-tables/' },
      { title: 'Indexes', href: '/docs/sql/indexes/' },
      { title: 'Views', href: '/docs/sql/views/' },
      { title: 'Materialized views', href: '/docs/sql/materialized-views/' },
      { title: 'Functions', href: '/docs/sql/functions/' },
      { title: 'Operators', href: '/docs/sql/operators/' },
      { title: 'Aggregates', href: '/docs/sql/aggregates/' },
      { title: 'Casts', href: '/docs/sql/casts/' },
      { title: 'Querying', href: '/docs/sql/select/' },
      { title: 'EXPLAIN', href: '/docs/sql/explain/' },
      { title: 'Statistics & ANALYZE', href: '/docs/sql/statistics/' },
      { title: 'Pattern matching', href: '/docs/sql/pattern-matching/' },
      { title: 'Introspection', href: '/docs/sql/introspection/' }
    ]
  },
  {
    title: 'Reference',
    links: [
      { title: 'Types', href: '/docs/reference/types/' },
      { title: 'Functions & operators', href: '/docs/reference/functions/' },
      { title: 'Error codes', href: '/docs/reference/errors/' }
    ]
  }
];
