# Maintaining the SQL language reference

The [SQL guides](src/routes/docs/sql/) teach by topic. The
[reference](src/routes/docs/reference/) lets readers look up a form, see its limitations
and try an example against the same data.

## Add or change a SQL form

1. Check the [grammar](../spec/grammar/grammar.ebnf), the relevant design document and
   [corpus](../spec/conformance/suites/). A form the parser recognizes can still fail at
   resolution. Verify the example and any restrictions.
2. Edit a [topic](src/lib/content/reference/) in the appropriate collection.
   The key is its URL slug. Preserve it when editing the title. The
   [template](src/routes/docs/reference/%5Bsection%5D/%5Bslug%5D/+page.svelte) displays
   the synopsis, parameters, result, example, PostgreSQL differences and related topics.
   Put alternative spellings in `aliases` and shared clauses in their own topic.
   Use `see` for links by slug and `guide` for a related SQL guide. Both directions of
   the guide link are generated.
3. Use uppercase for SQL words in a synopsis and lowercase for placeholders. The
   [reference builder](src/lib/server/reference.ts) derives keyword contexts from these
   synopses and [additional mappings](../spec/grammar/reference.toml). Document limitations
   outside the synopsis so rejected options stay out of the supported index. Check the
   [PostgreSQL comparison](src/routes/docs/reference/postgresql/+page.svelte) when
   adding support or changing a restriction.
4. Run `mise run web:check` and `mise run e2e:web`. The build checks each top-level
   statement production against the catalog, using hyphenated production names or the
   explicit mappings. It checks that multi-letter word terminals have a documented use
   or an explicit classification. The check does not infer semantics or validate each
   combination of options. Browser tests run every topic example and check links,
   aliases, filters and the sitemap under the deployment prefix.

The indexes, topic pages and sitemap are prerendered. The server loads select the fields
each page needs, keeping the grammar and the rest of the catalog out of its client code.
Pagefind indexes the resulting HTML.

## Work with the issue tracker

The [download](static/issue-tracker.sql) comes from the
[issue tracker benchmark](../bench/README.md#issue-tracker). The
[sample task](../mise-tasks/web/sample) keeps the first twenty issues, includes an
empty project, and bounds long comment threads and event histories. It uses the
benchmark loader's column and index metadata and checks that related rows exist.
The benchmark has no declared foreign keys.

- Regenerate the download with `mise run web:sample`. Check it with
  `mise run web:sample --check`. No benchmark or server is needed.
- Every [live editor](src/lib/components/LiveSql.svelte) loads the same SQL in its own
  worker. Give a topic an optional `setup` script for local additions such as JSON columns
  or views. Readers can inspect it under **Additional setup**. Reset reloads the sample,
  runs setup and restores the original query. A failed example should specify its expected
  SQLSTATE in `error`.
- The [database tool](src/routes/tool/+page.svelte) starts with the same issue dashboard
  in memory. It never loads the sample into a reader’s local file.
- Keep the [sample page](src/routes/docs/sample-database/+page.svelte) in sync when the
  schema or data changes. Check the dashboard, relationships and example outputs.
  The [embedding examples](examples/) use the same SQL. Run `mise run web:examples`
  for Go and Rust, and `mise run web:examples:ts` for TypeScript.

The full merge gate is `mise run ci`.
