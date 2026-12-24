<script lang="ts">
  import { base } from '$app/paths';
</script>

<svelte:head>
  <title>Documentation — jed</title>
  <meta
    name="description"
    content="Learn to embed jed, run SQL against a sample issue tracker and look up statements, keywords and PostgreSQL differences."
  />
</svelte:head>

<h1>Documentation</h1>
<p>
  <a href="{base}/docs/install/">Install jed</a> in your application, try the
  <a href="{base}/docs/sample-database/">issue tracker</a> in your browser or look up a
  <a href="{base}/docs/reference/statements/">SQL statement</a>. See
  <a href="{base}/docs/status/">preview status</a> for what to expect from a 0.x release.
</p>

<h2>SQL reference</h2>
<p>
  Look up a <a href="{base}/docs/reference/statements/">statement</a>,
  <a href="{base}/docs/reference/keywords/">keyword</a>,
  <a href="{base}/docs/reference/clauses/">clause</a> or
  <a href="{base}/docs/reference/expressions/">expression</a>. Check
  <a href="{base}/docs/reference/lexical/">lexical rules</a>
  and
  <a href="{base}/docs/reference/postgresql/">PostgreSQL differences</a>.
</p>

<h2>Embedding API</h2>
<p>
  Open a database, run statements, read rows and manage transactions. Choose
  <strong>Rust, Go or TypeScript</strong> in the top bar to switch the examples throughout the site.
</p>
<p><a href="{base}/docs/api/opening-a-database/">Start with “Opening a database” →</a></p>

<h2>SQL guides</h2>
<p>
  <a href="{base}/docs/sql/select/">Explore queries</a>, learn how to
  <a href="{base}/docs/sql/tables/">define tables</a> and try changing the examples. Each editor has
  its own copy of the <a href="{base}/docs/sample-database/">sample database</a>.
</p>

<h2>Catalogs</h2>
<p>
  Browse <a href="{base}/docs/reference/types/">types</a>,
  <a href="{base}/docs/reference/functions/">functions and operators</a> and
  <a href="{base}/docs/reference/errors/">error codes</a> generated from the jed specification.
</p>
