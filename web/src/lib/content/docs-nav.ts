// The docs sidebar and sitemap share these base-relative links.
// The layout prepends $app/paths base. Keep the trailing slash on page URLs.

export type DocLink = { title: string; href: string };
export type DocSection = { title: string; links: DocLink[] };

export const DOCS_NAV: readonly DocSection[] = [
  {
    title: 'Getting started',
    links: [
      { title: 'Introduction', href: '/docs/' },
      { title: 'Installation', href: '/docs/install/' },
      { title: 'Sample database', href: '/docs/sample-database/' },
      { title: 'Preview status', href: '/docs/status/' },
      { title: 'Release & upgrade notes', href: '/docs/releases/' }
    ]
  },
  {
    title: 'SQL reference',
    links: [
      { title: 'Statements', href: '/docs/reference/statements/' },
      { title: 'Keywords', href: '/docs/reference/keywords/' },
      { title: 'Clauses', href: '/docs/reference/clauses/' },
      { title: 'Expressions', href: '/docs/reference/expressions/' },
      { title: 'Lexical structure', href: '/docs/reference/lexical/' },
      { title: 'PostgreSQL differences', href: '/docs/reference/postgresql/' }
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
      { title: 'Session bindings', href: '/docs/api/session-bindings/' },
      { title: 'Host functions', href: '/docs/api/host-functions/' },
      { title: 'Host types', href: '/docs/api/host-types/' }
    ]
  },
  {
    title: 'SQL guides',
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
    title: 'Catalogs',
    links: [
      { title: 'Types', href: '/docs/reference/types/' },
      { title: 'Functions & operators', href: '/docs/reference/functions/' },
      { title: 'Error codes', href: '/docs/reference/errors/' }
    ]
  }
];
