<script lang="ts">
  import { base } from '$app/paths';
  import { href } from '$lib/content/reference/model.ts';

  const styles = {
    Supported: 'text-emerald-800',
    Partial: 'text-amber-800',
    'Different behavior': 'text-blue-800',
    Unsupported: 'text-rose-800',
    'Out of scope': 'text-slate-600'
  };
  type Status = keyof typeof styles;
  type Feature = [name: string, status: Status, note: string, path: string];

  const statement = (slug: string) => href('statements', slug);
  const clause = (slug: string) => href('clauses', slug);
  const guide = (slug: string) => '/docs/sql/' + slug + '/';
  const api = (slug: string) => '/docs/api/' + slug + '/';

  // Rate individual SQL forms. A supported command may have unsupported options.
  const sections: Record<string, Feature[]> = {
    'Writing SQL': [
      [
        'Identifiers and reserved keywords',
        'Different behavior',
        'Keywords depend on position. Quote non-ASCII names and ambiguous aliases. Names over 63 UTF-8 bytes raise 42622 instead of being truncated.',
        '/docs/reference/lexical/#identifiers'
      ],
      [
        'String literals',
        'Partial',
        "Use ordinary single quotes, E'…' escape strings or Unicode escapes. Dollar quoting is unavailable.",
        '/docs/reference/lexical/#strings'
      ],
      [
        'Multiple statements',
        'Different behavior',
        'Submit one statement without a terminator to the query or execute API. Use a script API for semicolon-separated statements.',
        api('scripts')
      ]
    ],
    Queries: [
      [
        'DISTINCT ON',
        'Supported',
        'Put the distinct keys first in ORDER BY and break ties explicitly to choose a predictable row.',
        clause('distinct')
      ],
      [
        'FULL JOIN',
        'Partial',
        'Use ON. USING and NATURAL FULL JOIN with shared columns raise 0A000. Project coalesce(left_key, right_key) to merge the keys.',
        clause('join')
      ],
      [
        'LATERAL',
        'Supported',
        'A subquery can refer to rows on its left. Table functions have this access implicitly.',
        clause('lateral')
      ],
      [
        'Set-returning functions',
        'Partial',
        'Put unnest or generate_series in FROM. The SELECT list cannot expand a function into rows.',
        clause('from')
      ],
      [
        'WITH RECURSIVE, SEARCH, CYCLE',
        'Supported',
        'Compute traversal keys and cycle marks. Sort by the generated key to display traversal order.',
        statement('with')
      ],
      [
        'Data-modifying CTEs',
        'Supported',
        'Use RETURNING to pass changes to the main statement. Reads share the pre-statement snapshot.',
        statement('with')
      ],
      [
        'GROUPING SETS, ROLLUP, CUBE',
        'Supported',
        'Compute several grouping levels in one query.',
        clause('grouping-sets')
      ],
      [
        'Window frames',
        'Partial',
        'ROWS, RANGE and GROUPS support frame boundaries and exclusions. RANGE value offsets require a numeric ordering key.',
        clause('frames')
      ],
      [
        'LIMIT, OFFSET',
        'Partial',
        'Use nonnegative integer literals or bind parameters. LIMIT ALL and OFFSET … ROWS are accepted. Arbitrary count expressions are unavailable.',
        clause('limit')
      ],
      [
        'FETCH FIRST, WITH TIES',
        'Partial',
        'FETCH FIRST n ROWS ONLY is another spelling of LIMIT. WITH TIES raises 0A000. To include ties, filter on rank() in an outer query.',
        clause('limit')
      ],
      [
        'SELECT FOR UPDATE, SKIP LOCKED',
        'Out of scope',
        'jed has one writer at a time and no row-level locks. Use a short write transaction to claim work.',
        statement('begin')
      ]
    ],
    'Changing rows': [
      [
        'INSERT ON CONFLICT (upsert)',
        'Supported',
        'Choose DO NOTHING or identify a conflict target for DO UPDATE. The proposed values are available through excluded.',
        clause('on-conflict')
      ],
      [
        'UPDATE FROM',
        'Supported',
        'If several source rows match one target row, the first match in source order is used. PostgreSQL leaves the choice undefined.',
        statement('update')
      ],
      [
        'DELETE USING',
        'Supported',
        'Join the target to other tables in USING. Each matched target row is deleted once.',
        statement('delete')
      ],
      [
        'MERGE',
        'Partial',
        'Match by source or target, including a joined source. Assign columns individually. A repeated update or deletion of the same target row raises 21000.',
        statement('merge')
      ],
      [
        'RETURNING OLD, NEW',
        'Supported',
        'Read the changed rows with either qualifier or give the transition rows aliases.',
        clause('returning')
      ],
      [
        'TRUNCATE',
        'Supported',
        'Empty one or more tables, with RESTART IDENTITY and CASCADE. It requires the DELETE privilege, since jed has no TRUNCATE privilege.',
        statement('truncate')
      ],
      [
        'UPDATE of UNIQUE keys',
        'Different behavior',
        'jed checks the final key set of the update. Swapping two values in one statement can succeed even when PostgreSQL would reject an intermediate duplicate.',
        clause('constraints')
      ]
    ],
    'Tables and indexes': [
      [
        'CREATE TEMP TABLE',
        'Different behavior',
        'A temporary table cannot shadow a visible table, index or sequence. Give the new relation its own name.',
        guide('temp-tables')
      ],
      [
        'CREATE UNLOGGED TABLE',
        'Unsupported',
        'Use a persistent table or a session-local temporary table. UNLOGGED raises 0A000.',
        statement('create-table')
      ],
      [
        'GENERATED columns',
        'Supported',
        'Choose STORED or VIRTUAL for expressions. GENERATED ALWAYS AS IDENTITY and GENERATED BY DEFAULT AS IDENTITY use an owned sequence.',
        clause('generated')
      ],
      [
        'FOREIGN KEY',
        'Partial',
        'Use MATCH SIMPLE or MATCH FULL. MATCH PARTIAL raises 0A000. Multi-column keys are supported.',
        clause('foreign-key')
      ],
      [
        'DEFERRABLE, SET CONSTRAINTS',
        'Unsupported',
        'Constraint checks cannot be postponed until commit. Arrange writes so each statement satisfies all constraints.',
        clause('constraints')
      ],
      [
        'UNIQUE NULLS NOT DISTINCT',
        'Unsupported',
        'A unique key allows multiple nulls. Use NOT NULL separately when missing values should be rejected.',
        clause('constraints')
      ],
      [
        'CREATE INDEX',
        'Partial',
        'B-tree, GIN and GiST are available. INCLUDE and CREATE INDEX CONCURRENTLY are unavailable.',
        statement('create-index')
      ],
      [
        'REFRESH MATERIALIZED VIEW CONCURRENTLY',
        'Different behavior',
        'A qualifying unique index is required. jed rebuilds the full result, including on a concurrent refresh.',
        statement('refresh-materialized-view')
      ],
      [
        'CREATE TRIGGER',
        'Unsupported',
        'Keep related writes together in an explicit transaction or use a writable CTE.',
        statement('with')
      ],
      [
        'ANALYZE',
        'Partial',
        'Name one table per command, optionally with a list of columns.',
        statement('analyze')
      ],
      [
        'EXPLAIN ANALYZE',
        'Different behavior',
        'Reports execution work in deterministic cost units. It executes writes too.',
        statement('explain')
      ]
    ],
    'Types and expressions': [
      [
        'numeric, decimal',
        'Different behavior',
        'Exact numerics are finite. NaN and Infinity raise 22P02. Floating-point types allow those special values.',
        guide('types')
      ],
      [
        'time without time zone',
        'Supported',
        'Use time for a time of day with microsecond precision.',
        guide('types')
      ],
      [
        'timetz, CURRENT_TIME',
        'Unsupported',
        'time with time zone raises 0A000. LOCALTIME gives a time of day without an offset.',
        guide('types')
      ],
      [
        'Arrays of composites',
        'Partial',
        'Store composite elements in arrays. Such arrays cannot be ordered index or primary keys.',
        guide('types')
      ],
      [
        'Range types',
        'Partial',
        'Built-in ranges are available. Custom ranges and multiranges are unavailable.',
        guide('types')
      ],
      [
        'ALTER TYPE ADD VALUE',
        'Different behavior',
        'An enum label added in the current transaction can be used immediately. RENAME VALUE is unavailable.',
        statement('alter-type')
      ],
      [
        'jsonb indexes',
        'Partial',
        'Use GIN for supported document predicates. Ordered B-tree keys and primary keys of type jsonb are unavailable.',
        guide('indexes')
      ],
      [
        'JSON_TABLE',
        'Supported',
        'Project documents into rows with regular, ordinality, EXISTS and NESTED PATH columns.',
        href('expressions', 'json-table')
      ],
      [
        'Regular expressions',
        'Partial',
        'Use the match operators and regexp functions. Patterns exclude lookaround and backreferences.',
        guide('pattern-matching')
      ],
      [
        'Full-text search',
        'Unsupported',
        'There are no built-in tsvector or tsquery types. For simple text matching, use LIKE, ILIKE or regular expressions.',
        guide('pattern-matching')
      ],
      [
        'CREATE FUNCTION',
        'Partial',
        'LANGUAGE internal binds a named implementation. SQL bodies and PL/pgSQL are unavailable.',
        statement('create-function')
      ],
      [
        'CREATE CAST',
        'Partial',
        'Use WITH FUNCTION. A database cannot add a conversion between two built-in types.',
        statement('create-cast')
      ]
    ],
    'Transactions and embedding': [
      [
        'BEGIN, START TRANSACTION',
        'Partial',
        'Choose READ ONLY or READ WRITE on an explicit session. There is no SQL isolation level selector.',
        statement('begin')
      ],
      [
        'SAVEPOINT, ROLLBACK TO, RELEASE',
        'Supported',
        'Use savepoints to recover from errors while keeping earlier changes.',
        statement('savepoint')
      ],
      [
        'Sequences, nextval, setval',
        'Different behavior',
        'Rolling back restores the counter. A value issued by nextval may be issued again.',
        statement('create-sequence')
      ],
      [
        'Schema-qualified names',
        'Different behavior',
        'A qualifier identifies main, temp or a host-attached database. CREATE SCHEMA and search_path are unavailable.',
        clause('from')
      ],
      [
        'pg_catalog',
        'Unsupported',
        'Use the jed_ catalog relations, including jed_tables, jed_columns and jed_indexes.',
        guide('introspection')
      ],
      [
        'CREATE ROLE, GRANT, REVOKE',
        'Out of scope',
        'The application assigns permissions when it creates a session.',
        api('authorization')
      ],
      [
        'SET, current_setting, set_config',
        'Out of scope',
        'The host configures the session and supplies typed bindings to extensions.',
        api('session-bindings')
      ],
      [
        'COPY to or from a file',
        'Out of scope',
        'Open files in the host application. Use parameterized inserts and query cursors for data transfer.',
        api('queries')
      ],
      [
        'CREATE EXTENSION',
        'Out of scope',
        'Register host functions and types when building the environment.',
        api('host-functions')
      ]
    ]
  };

  let search = $state('');
  let selected = $state<Status | ''>('');
  const terms = $derived(
    search
      .trim()
      .toLowerCase()
      .split(/[\s.…]+/)
  );
  const filtered = $derived(
    Object.entries(sections)
      .map(([section, entries]) => ({
        section,
        entries: entries.filter(([name, status, note]) => {
          if (selected && selected !== status) return false;
          const text = [section, name, note].join(' ').toLowerCase();
          return terms.every((term) => text.includes(term));
        })
      }))
      .filter((group) => group.entries.length > 0)
  );
  const count = $derived(filtered.reduce((sum, group) => sum + group.entries.length, 0));
</script>

<svelte:head>
  <title>PostgreSQL differences — jed</title>
  <meta
    name="description"
    content="Check PostgreSQL 18 statements and expressions against jed. Filter by support, find behavior changes and follow links to runnable examples."
  />
</svelte:head>

<h1>PostgreSQL differences</h1>
<p>
  jed uses <a href="https://www.postgresql.org/docs/18/sql-commands.html">PostgreSQL 18</a>
  as a guide to SQL behavior. Check a specific form below before moving a query. The table covers common
  portability questions. Follow a feature link for syntax, examples or an alternative.
</p>
<p>
  <strong>Supported</strong> applies to the named form. <strong>Partial</strong> means only some
  forms work.
  <strong>Different behavior</strong> flags SQL that runs with different effects.
  <strong>Unsupported</strong> marks missing SQL. <strong>Out of scope</strong> marks a capability that
  belongs to the host or falls outside jed’s single-writer design.
</p>

<div class="not-prose mb-4 flex flex-wrap items-end gap-3 text-sm" data-pagefind-ignore>
  <label class="flex min-w-48 flex-1 flex-col gap-1 font-medium">
    Find a feature
    <input
      type="search"
      class="rounded-md border border-slate-300 bg-white px-3 py-2 font-normal focus:border-jed-accent"
      placeholder="For example, UPDATE FROM"
      bind:value={search}
    />
  </label>
  <label class="flex flex-col gap-1 font-medium">
    Support
    <select
      class="rounded-md border border-slate-300 bg-white px-3 py-2 font-normal focus:border-jed-accent"
      bind:value={selected}
    >
      <option value="">All statuses</option>
      {#each Object.keys(styles) as status}
        <option value={status}>{status}</option>
      {/each}
    </select>
  </label>
  <button
    type="button"
    class="rounded-md border border-slate-300 px-3 py-2 hover:bg-slate-50"
    onclick={() => {
      search = '';
      selected = '';
    }}>Clear filters</button
  >
</div>

<p class="text-sm text-jed-muted" aria-live="polite" data-pagefind-ignore>
  {count === 0
    ? 'No matches. Try a shorter name or clear the filters.'
    : count === 1
      ? '1 feature'
      : count + ' features'}
</p>

{#each filtered as group (group.section)}
  <h2>{group.section}</h2>
  <table aria-label={group.section}>
    <thead class="sr-only sm:not-sr-only">
      <tr
        ><th class="sm:w-1/4">Feature</th><th class="sm:w-1/5">Support</th><th>Behavior in jed</th
        ></tr
      >
    </thead>
    <tbody>
      {#each group.entries as [name, status, note, path] (name)}
        <tr>
          <th
            scope="row"
            class="max-sm:block max-sm:pb-0 max-sm:pt-3 text-left font-mono font-medium wrap-anywhere"
          >
            <a href="{base}{path}">{name}</a>
          </th>
          <td class="max-sm:block max-sm:py-0 font-medium {styles[status]}">{status}</td>
          <td class="max-sm:block max-sm:pt-1">{note}</td>
        </tr>
      {/each}
    </tbody>
  </table>
{/each}

<h2>How behavior is checked</h2>
<p>
  The <a href="https://github.com/jackc/jed/blob/master/spec/conformance/oracle_profile.toml"
    >oracle profile</a
  >
  records PostgreSQL settings used to check comparable examples. The
  <a href="https://github.com/jackc/jed/blob/master/spec/conformance/oracle_overrides.toml"
    >override ledger</a
  >
  explains intentional differences for specific queries. See also the
  <a href="{base}/docs/status/">preview limitations</a>.
</p>
