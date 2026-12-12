# Schema introspection — design

> How a query (and through it, a host) discovers what a database contains: the decision —
> **`jed_`-prefixed virtual catalog relations**, scoped per database by the existing qualifier —
> plus the **`jed_` name reservation** that keeps their namespace clear (§4, **implemented**).
> Fourteen relations are implemented — **`jed_tables` + `jed_columns`** (slice I1 — §5),
> **`jed_indexes` + `jed_constraints`** (slice I2 — §5.1), **`jed_statistics`** (P9 — §5.2),
> **`jed_sequences` + `jed_types` + `jed_type_fields`** (slice I3 — §5.3), **`jed_views`** (§5.4),
> **`jed_matviews`** (§5.5), **`jed_functions`** (§5.6), and **`jed_operators`**, **`jed_aggregates`**
> and **`jed_casts`** (§5.7–§5.9).
> [attached-databases.md](attached-databases.md) §3 owns the qualifier model the scoping rides;
> [session.md](session.md) owns the privilege gating; [api.md](api.md) §7 owns the host handle —
> which deliberately exposes **no** introspection convenience (the old `table_names()` was removed
> once these relations landed; §6); [grammar.md](grammar.md) §3 owns the identifier rules the
> reservation leans on. When a decision here changes, update [TODO.md](../../TODO.md) and those docs
> in the same edit.

## 1. The problem, and the decision

The engine's only schema introspection *was* the host-API `table_names()` (api.md §7) — a
sorted list of table names, nothing more. A host could not ask *from SQL* what tables exist, what
columns a table has, or what type a column is; a generic tool (a REPL, a migration checker, an
admin UI over an untrusted session) had no surface at all. CLAUDE.md §1 sets the bar: SQL is the
primary surface and **everything must be reachable through it** — introspection included. With the
relations below shipped, `table_names()` was **removed** (§6): SQL is now the whole surface.

**Decision (2026-07-04): introspection is a family of `jed_`-prefixed, read-only, computed
catalog relations in the ordinary relation namespace** — `jed_tables` and `jed_columns` first,
then `jed_indexes` / `jed_constraints` / `jed_sequences` / `jed_types` / `jed_type_fields` (§5) —
resolved like any
table and scoped to a database by the existing qualifier: unqualified = the implicit scope
(`main`), `temp.jed_tables` = the session temp domain, `reports.jed_tables` = the attachment
(attached-databases.md §3). They are **not stored**: rows are derived at execution from the
pinned catalog snapshot of the qualified database, so there is no on-disk change, no
`format_version` bump, and files stay self-describing.

Two parts, staged deliberately:

1. **The `jed_` name reservation** (§4) is **normative and implemented now**, ahead of the
   relations, so no database in the wild can ever contain a user relation the future built-in
   set collides with. This is the cheap, urgent half.
2. **The relations** (§5) are specified here and land as ordinary vertical slices (§8).

## 2. Prior art — why this shape

- **SQLite** (the deployment-model north star) is the closest precedent and a cautionary tale in
  one: it began with `sqlite_schema` (a per-database relation, reached as `aux.sqlite_schema` for
  an attached database) plus non-composable `PRAGMA table_info(…)` statements, and then spent
  3.16.0 adding **pragma table-valued functions** (`SELECT * FROM pragma_table_info('t')`)
  because users kept needing to filter, join, and aggregate over metadata. The lesson: make
  introspection a *relation* from the start. SQLite also reserves the `sqlite_` name prefix —
  the precedent for §4.
- **DuckDB** exposes `duckdb_tables()` / `duckdb_columns()` / … as its native surface — a
  prefixed relation family — with `information_schema` views layered above for compatibility
  (it can: DuckDB has real schemas).
- **Firebird** (historically schema-less, jed's structural cousin) uses prefixed relations in
  the flat namespace: `RDB$RELATIONS`, `RDB$RELATION_FIELDS`.
- **PostgreSQL** is `pg_catalog` tables + `information_schema` views over them; CLAUDE.md §1
  explicitly disclaims `pg_catalog` fidelity ("we own our surface").
- Host-level metadata APIs (JDBC `DatabaseMetaData`, ADO.NET `GetSchema`) are, in every serious
  engine, wrappers **over** the SQL introspection surface — the layering §6 keeps.

The pattern: engines without schemas expose introspection as prefixed relations in the flat
namespace, scoped per database by the database qualifier. That is exactly the shape jed's
attached-database model already provides for free.

## 3. Rejected alternatives (recorded)

- **`information_schema`** — rejected. It is a *schema*, and jed has none: the qualifier
  position is a **database** (attached-databases.md §3), so `information_schema.tables` parses
  as table `tables` in a database named `information_schema`; making it work would mean
  reserving the name and special-casing a schema-that-is-not-a-database into the qualifier
  grammar. Worse, the per-attachment form is inexpressible — `reports.information_schema.tables`
  is a three-part name the grammar deliberately excludes (§3's "the database qualifier never
  appears in column position" has a sibling: no three-part table names). Its SQL-standard column
  shape also presumes catalogs and schemata jed would fill with fakes. **Recorded as a
  deliberate PG divergence** per CLAUDE.md §1: jed ships no `information_schema` and no
  `pg_catalog`; if external tooling ever justifies it, standard-shaped views can be layered
  *above* the `jed_` relations (DuckDB's move) — the door stays open, nothing is planned.
- **Set-returning functions** (`SELECT * FROM jed_tables('reports')`) — rejected, narrowly. The
  FROM-clause-function machinery partially exists (json-table.md's C0 facility), but it requires
  a column-definition list (catalog functions would need a new fixed-row-type form), the target
  database becomes a runtime string instead of a resolved qualifier (a typo is a runtime error,
  not a resolution error; snapshot pinning is less legible), and gating moves from per-table
  `SELECT` to function `EXECUTE`. Relations dominate on every axis that matters here.
- **Functions returning `json`/`jsonb`** — rejected. It discards the type system on the one
  surface that *describes* the type system, and pushes parsing onto every consumer. A caller
  who wants JSON can wrap the relations with the existing `jsonb` surface.
- **Host-API-only introspection** — rejected. It violates CLAUDE.md §1 (everything reachable
  through SQL), gets reimplemented N ways per core *and* per binding (Ruby gem, WASM, future
  wraps) outside the conformance corpus's differential net, and gives untrusted-session tooling
  (which sees only SQL) nothing.

## 4. The `jed_` name reservation — normative, implemented

**Rule.** A **user-supplied** name for an object in the **relation namespace** — a table
(persistent, `TEMP`, or in an attached database), a view, an index, or a sequence
([sequences.md](sequences.md) §2: one shared namespace) — or in the **type namespace** (a
composite type, [composite.md](composite.md)) must not begin with `jed_`. The check is on the
**name** — the byte string after identifier folding (grammar.md §3) — and is **byte-exact**: a
name whose first four bytes are the lowercase `jed_` is reserved. A bare `JED_x` folds to `jed_x`
and is rejected; a quoted `"jed_x"` is the same name and is rejected; a quoted `"JED_x"` is a
different name that does not begin with `jed_` and is **allowed** — PostgreSQL's exact rule for its
`pg_` schema prefix, and safe because every built-in name is lowercase and every lookup is
byte-exact, so `"JED_TABLES"` can never shadow or be shadowed by `jed_tables`.
Violation is **`42939 reserved_name`** (PG's own code — PG uses it for the `pg_` schema prefix),
message `{kind} name {name} is reserved (the jed_ prefix is reserved for system objects)` with
*kind* ∈ `table` / `view` / `index` / `sequence` / `type` / `constraint` and the (folded) name.

**Checked sites** — every statement that introduces a user-supplied name into either namespace:

| Site | Checked name |
|---|---|
| `CREATE TABLE` (all scopes: bare, `TEMP`, `main.`/`temp.`/attachment-qualified; incl. `IF NOT EXISTS`, **not** suppressed) | the table name |
| `CREATE INDEX name ON …` (incl. `IF NOT EXISTS`, **not** suppressed) | the **explicit** index name only |
| `CREATE VIEW` (incl. `IF NOT EXISTS`, **not** suppressed — [views.md](views.md) §1.1) | the view name |
| `CREATE SEQUENCE` (incl. `IF NOT EXISTS` — reservation is not a collision, so it is **not** suppressed) | the sequence name |
| `CREATE TYPE … AS (…)` | the type name |
| `ALTER SEQUENCE … RENAME TO` | the **new** name |
| named `UNIQUE` / `EXCLUDE` constraint (`CONSTRAINT n UNIQUE (…)`, table- or column-level) | the constraint name — the constraint **is** its backing index (constraints.md §5, gist.md), so the user-written name enters the relation namespace |
| `ALTER TABLE … RENAME CONSTRAINT … TO n` | the new name **only when** the target is `UNIQUE` / `EXCLUDE`; CHECK / FK remain table-local and exempt |

**Engine-generated names are exempt.** A serial column's owned sequence `<table>_<col>_seq`
(sequences.md §12.2) and an unnamed index's auto-name `<table>_<cols>_idx` (indexes.md §2) are
derived from already-validated user names — a table legally named `jed` yields a sequence
`jed_id_seq` and an index `jed_a_idx`, both fine. The exemption is safe because jed controls
future built-in names: **no built-in catalog relation will ever carry an engine-auto-name
suffix** (`_seq` / `_idx` / `_key` / `_pkey` / `_check`); the built-in set is the fixed,
documented family in §5.

**Check order.** The reserved-name check sits **with each site's namespace-collision check**,
immediately before it (the point where `42P07` / `42710` would be raised). Every established
validation precedence is preserved — e.g. `CREATE INDEX jed_i ON nosuch (a)` still reports
`42P01` (table existence precedes name checks, the order create_index.test pins). Ordering
between `42939` and `42P07` for the *same* name is unobservable by construction: a reserved
name can never be in the catalog.

**Deliberately NOT reserved** (each considered):

- **Column names** — no collision surface: columns live per-table, and no built-in will ever
  occupy a user table's column namespace. (PG likewise does not reserve `pg_` columns.)
- **`CHECK` and `FOREIGN KEY` constraint names** — these own no backing relation (a CHECK is a
  predicate, an FK owns no B-tree — constraints.md §4/§6), so they live only in the per-table
  constraint namespace, which hosts no built-ins; and auto-names derived from a table named
  `jed` (`jed_x_check`, `jed_a_fkey`) must stay legal. Named `UNIQUE`/`EXCLUDE` constraints are
  the deliberate exception above — their names ARE relation names.
- **Function names** — the function catalog is curated and built-in-only (CLAUDE.md §13); there
  is no user-supplied function name to reserve. A host-registered function is the host's
  namespace and the host's problem (the §13 host-extension boundary).
- **Attachment names** (`db.attach`) — the qualifier namespace already reserves `main`/`temp`
  (attached-databases.md §7, `42710`), and no `jed_` *qualifier* will ever exist: catalog
  relations are reached through each database's own namespace (§5), never through a synthetic
  catalog database.

**Why now, before any relation ships.** The reservation must predate real-world databases: a
file created *after* this change structurally cannot contain a user relation that a future
built-in collides with. Files created before it could (nothing forbade `CREATE TABLE
jed_tables` until now); §5's built-in-first resolution rule defines what happens to such a
legacy name, and the affected set is expected to be empty in practice.

**Divergence note (CLAUDE.md §1).** PostgreSQL reserves `pg_` for *schemas* only, not relation
names — it has a schema to hide its catalog behind. jed has no schemas, so the reservation must
live in the relation and type namespaces themselves; SQLite's `sqlite_` prefix is the model.
Recorded here per the §1 rule.

Conformance: `suites/ddl/reserved_names.test` (rides the existing DDL capabilities — the
reservation is part of each DDL statement's semantics, not an optional feature).

## 5. The catalog relations — `jed_tables` + `jed_columns` implemented (I1)

**Model.** Each catalog relation is a **read-only computed relation**: at execution its rows are
derived from the **pinned catalog snapshot** of the database it is qualified into — never
stored, never maintained, no on-disk presence. This does not breach §9's "no external/virtual
row sources" guarantee: that rule keeps files reopenable without external code or data, and a
catalog relation is derived entirely from the file's *own* catalog. A spanning query mixing
`jed_tables` and `reports.jed_tables` is, like any spanning query, a pure function of the
per-database pinned snapshots (attached-databases.md §5). In every core the relation rides the
existing computed-relation (SRF-plan) execution shape, so each "computed, not scanned" gate —
no store, no index pushdown, no PK scan order, excluded from the streaming/vectorized fast
lanes — holds by construction rather than by N new checks.

**Resolution** (implemented, pinned by `suites/introspection/`). Built-in catalog names resolve
in every database's relation namespace, **checked before the user catalog** (deterministic, PG's
`pg_catalog`-first shape) and **after a statement-local CTE** — `WITH jed_tables AS (…)` shadows
the built-in, matching PostgreSQL's CTE-over-catalog resolution (oracle-checked against
`pg_tables`). An **unqualified** name reads the **implicit scope (`main`)** — never the temp-first
walk, since the built-in exists in *every* database and the scope must be pinned;
`temp.jed_tables` / `<attachment>.jed_tables` read that database's snapshot, and an unknown
qualifier is `42P01` (the ordinary "database … is not attached" wording). A FROM **alias renames
the relation only, never its column** (no single-column function-alias rule — these are
relations, not functions). Post-§4 a user-catalog collision is impossible; for a legacy file that
already contains a user relation named `jed_tables`, the built-in wins and the user relation
becomes unreachable by name (its data is intact and re-reachable by dump/recreate under a legal
name) — accepted and recorded rather than allowing shadowing, which attached-databases.md §3
deliberately banned.

**Read-only** (implemented). A mutation or DDL target naming a catalog relation is **`42809
wrong_object_type`**, checked by *name* before qualifier validation (the built-in resolves in
every database, so the rejection is scope-independent): INSERT / UPDATE / DELETE and `CREATE
INDEX … ON` raise `cannot modify system relation "jed_tables"`; `DROP TABLE` raises `cannot drop
system relation "jed_tables"`, and **`IF EXISTS` does not suppress it** (a kind rejection, not a
missing name). `CREATE` of any `jed_`-prefixed name stays the §4 reservation (`42939`). A
`REFERENCES jed_tables` FK parent stays `42P01` (the parent lookup resolves user tables only — a
catalog relation has no key to reference).

**Self-exclusion.** Catalog relations list **user objects only** — they do not list themselves
or each other (the doc-hidden `tooling` catalog accessors the CLI reaches, api.md §6, are likewise
user-objects-only).

**Privileges** (implemented). A catalog relation is gated exactly like a user table: per-table
`SELECT` under the session envelope (session.md), no special case — the privilege gate treats the
built-in names as existing relations, so an explicit-grant session (`default_privileges = NONE`)
raises `42501` without a `grant: SELECT ON jed_tables`. Whether an untrusted session may see the
schema is thereby a host policy decision made with existing machinery. Secure by default under
explicit-grant sessions.

**Determinism & cost** (implemented; pinned in [cost.md](cost.md) "`generated_row`"). Content is
a pure function of the pinned snapshot (CLAUDE.md §10). Rows are generated in ascending
name byte order (jed_columns: then ordinal, tables before views) — a deterministic internal order with no
map-iteration leak; the observable contract is the **multiset**, row order without `ORDER BY`
stays unspecified (§8 — the corpus compares `rowsort`). Each produced row charges one
**`generated_row`** at the source, under the meter guard (a ceiling aborts mid-generation,
CLAUDE.md §13), and a catalog scan charges **zero `page_read` / `storage_row_read`** (the catalog
is resident by construction — pager.md's catalog residency). `EXPLAIN` renders the leaf as
`Catalog Scan jed_tables (db=<scope>)`.

**Column sets** (implemented as proposed):

```
jed_tables(
  name        text NOT NULL      -- the table name (exact stored name, grammar.md §3)
)

jed_columns(
  table_name  text NOT NULL,     -- canonical owning-table (or view) name
  name        text NOT NULL,     -- canonical column name
  ordinal     i32  NOT NULL,     -- 1-based, CREATE TABLE order
  type        text NOT NULL,     -- canonical type rendering (below)
  not_null    boolean NOT NULL,  -- declared NOT NULL or PRIMARY KEY member
  pk_ordinal  i32,               -- 1-based position in the PRIMARY KEY, in KEY order
                                 --   (constraints.md §3 — may differ from declaration order);
                                 --   NULL if not a member
  column_default text,           -- the column's DEFAULT as canonical SQL text (below);
                                 --   NULL when it has none (or `DEFAULT NULL`)
  identity_generation text,      -- 'ALWAYS' / 'BY DEFAULT' for an identity column, else NULL
  generation_expression text,    -- a generated column's canonical expression text, else NULL
  generation_kind text           -- 'STORED' / 'VIRTUAL' for a generated column, else NULL
)
```

**The canonical `type` text** (a compatibility surface from the moment it ships; every
renderable type is pinned in `suites/introspection/jed_columns.test`): the scalar's canonical
name (`i32`, `text`, `boolean`, `decimal`, `f64`, `jsonb`, …) with the **typmod applied at the
leaf** — `varchar(10)`, `bpchar(3)` ([bpchar.md](bpchar.md) §9), `decimal(8,2)`, and PostgreSQL's `format_type` modifier spelling for the
temporal typmods: `timestamp(3)`, `timestamptz(0)`, `time(2)`, `interval day to second(3)`,
`interval(2)`, `interval year` (timestamp.md §8, time.md §4, interval.md §6.1; pinned in
`suites/introspection/temporal_typmod.test` and `suites/introspection/time_typmod.test`); a composite (and an enum) renders **its name as created**, a domain-typed column its domain's name (`posint`, `posint[]` — domain.md §9); a range its
canonical id from ranges.toml (`i32range`, `numrange`, …); an array appends `[]` to its element's
rendering (`i32[]`, `addr[]` — and when the element-typmod narrowing lifts, `varchar(5)[]`).

**The canonical `column_default` text** (added after I1 — the first use of the "growth by adding
columns" rule below; pinned in `suites/introspection/jed_columns.test`). The column is named for
PostgreSQL's `information_schema.columns.column_default` (DuckDB's `duckdb_columns` agrees; a bare
`default` would be a reserved word). A default is persisted in one of two forms (constraints.md §2),
and each renders without new state:

- An **expression** default renders its persisted expression text verbatim — the canonical token
  text a `CHECK` stores ([../fileformat/format.md](../fileformat/format.md) *Check-expression
  text*): `DEFAULT 1+1` shows `1 + 1`, `DEFAULT uuidv7()` shows `uuidv7 ( )`. The text is already
  cross-core byte-identical; views store their bodies in the same form (views.md §3). A `serial`
  or `GENERATED … AS IDENTITY` column shows the `nextval ( '<table>_<col>_seq' )` default it
  desugars to (sequences.md §12/§13) — jed's identity *is* that owned-sequence default.
- A **constant** default is stored as its value, already coerced to the column type at `CREATE
  TABLE`, so it renders as a SQL literal of that value: an integer, `decimal`, or `boolean` value
  renders bare by the canonical render (`-5`, `1.50`, `true`); every other value renders the
  canonical text quoted — `'` + the text with each `'` doubled + `'` (`'it''s'`, `'\x6869'`,
  `'2024-01-01'`). The canonical render is the zone-free one, so a `timestamptz` renders
  in UTC (`+00`) whatever the session time zone — the relation stays a pure function of the
  snapshot. The text re-parses to the same value when assigned to the column. Because the stored
  value is the coerced one, `DEFAULT 1.5` on `decimal(6,2)` shows `1.50`. A float value renders as
  its PostgreSQL text, quoted (`'1.5'`, `'1e+21'`; [float.md](float.md) §9).
- **`DEFAULT NULL` renders NULL**, the same as no default. The two behave identically, and
  PostgreSQL stores no default at all for `DEFAULT NULL` (`heap.c`, `AddRelationNewConstraints`),
  so its `column_default` is also NULL.

The column needs no storage change and no `format_version` bump: both forms are already in the
catalog. Generating it adds no cost unit (one `generated_row` per row, as before).

**`identity_generation`** (added with ALTER TABLE identity management, [alter.md §2.8](alter.md))
is PostgreSQL's `information_schema.columns.identity_generation`, spelled the same way: `ALWAYS` for
a `GENERATED ALWAYS` identity column, `BY DEFAULT` for `GENERATED BY DEFAULT`, NULL for every other
column (a `serial` column included — it is not an identity column) and for view columns. It is the
only place the persisted ALWAYS / BY DEFAULT bit is visible without trying an INSERT. Unlike
PostgreSQL's `column_default`, which is NULL for an identity column, jed's keeps showing the
`nextval` default the identity desugars to (above). From the flag bits; no storage change. Pinned in
`suites/introspection/jed_columns_identity.test`.

**`generation_expression`** and **`generation_kind`** (added with generated columns) are a generated
column's persisted expression text and its kind — [generated-columns.md §7](generated-columns.md).
Both are NULL for every other column and for view columns. From the catalog; no storage change beyond
the flag bits generated-columns.md §9 already defines. Pinned in
`suites/introspection/jed_columns_generated.test`.

**View columns** (added after I1). `jed_columns` also lists one row per output column of every view of
the **main** database (and, read as `temp.jed_columns`, of the session's temporary views — views.md
§10), after the tables, as PostgreSQL's `information_schema.columns` does.
`table_name` is the view name, `name` its stored output name (views.md §3), and `ordinal` its 1-based
position. A view column has no `NOT NULL` constraint or key, so `not_null` is `false` and `pk_ordinal`
is NULL; `column_default` is the column's view default (views.md §16.1) — its stored canonical text,
a constant already folded to its SQL literal — or NULL.
A consumer tells a view's columns from a table's by joining `jed_views` or `jed_tables`; no column was
added for it.

A view's output types are not persisted (views.md §3), so generating these rows **plans each view's
body**, exactly as a reference to the view would plan it. The `type` text is therefore the type a
query over the view produces, rendered by the same rules as above with two consequences of being a
*result* type:

- **The domain and typmod the body keeps.** A bare domain column or domain cast reads as the
  domain's name, including an element domain's `[]`. Otherwise `type` includes the output's typmod
  ([create-table-as.md](create-table-as.md) §2, PostgreSQL's `exprTypmod`): a bare reference to a
  `varchar(10)` column reads as `varchar(10)` and to a `decimal(8,2)` one as `decimal(8,2)`, through
  any chain of views, while an expression over them (`price * 2`) has none (`decimal`). This is the
  type `CREATE OR REPLACE VIEW` compares (views.md §1.2) and the one `CREATE TABLE … AS` from the
  view creates. An array keeps its element typmod by the same rule, extended to subscripts, slices
  and `ARRAY[…]` ([array.md](array.md) §13): `decimal(5,2)[]`, `varchar(3)[]`.
- **An untyped NULL reads as `text`**, the type a derived-table column of unknown type takes, and
  what PostgreSQL resolves an `unknown` view column to.

A body that cannot be planned (for example, one calling a host function the reopening host has not
registered — views.md §3) makes the read raise that planning error, the same error reading the view
raises; a view is never silently omitted. Planning is unmetered, as all planning is; the cost is
still one `generated_row` per produced row. Planning needs no privilege on the view or on what it
reads — `SELECT` on `jed_columns` is the whole gate, as for every other row.

An attached database's views are not readable (views.md §10), so a `<attachment>.jed_columns` read
lists no view columns. Listing an attachment's view columns arrives with views over attachments.

Deliberately minimal otherwise: no row-count column yet (v28 persists the fact for planning, but
exposing it is a separate introspection-surface decision), and no collation column yet.
**Growth is by adding columns**, so consumers should select columns by name, not `SELECT *`
positionally — documented at the relation, PG's own catalog posture.

## 5.1 `jed_indexes` + `jed_constraints` (I2) — implemented

The same model as §5 (read-only computed relations, scoped by the qualifier, riding the SRF-plan
shape, self-excluding, `SELECT`-gated, `42809` on a write target, one `generated_row` per produced
row): two more relations that describe a table's **indexes** and its **constraints**. Both are
resolved and gated by the identical `jed_`-name funnel as `jed_tables` / `jed_columns` — adding
them was adding two entries to the built-in-name classifier plus two row generators, so every
"computed, not scanned" gate holds by construction.

The I1 sketch listed these as `jed_indexes (name, table, columns, unique, method)` and
`jed_constraints (…)`; the formal column sets below **refine** that sketch — `table` →
`table_name` (consistent with `jed_columns`), `unique` → `is_unique` (a self-documenting boolean,
DuckDB's `duckdb_indexes` spelling), and `columns` is a **`text[]`** of column names (jed has
first-class arrays, so the member list is a queryable array, not a delimited string). Every column
name and value below is a **compatibility surface** from the moment it ships — pinned by
`suites/introspection/jed_indexes.test` and `jed_constraints.test`.

```
jed_indexes(
  name        text NOT NULL,     -- the index name (relation namespace, exact)
  table_name  text NOT NULL,     -- the canonical owning-table name
  columns     text[] NOT NULL,   -- the indexed column names in index-key order (duplicates included)
  is_unique   boolean NOT NULL,  -- whether the index enforces uniqueness (indexes.md §8)
  method      text NOT NULL,     -- the access method: 'btree' | 'gin' | 'gist'
  predicate   text,              -- a partial index's predicate text (canonical, indexes.md §9);
                                 --   NULL for a non-partial index (PG's pg_index.indpred analog)
  descending  boolean[] NOT NULL, -- per key element, parallel to columns: declared DESC (indexes.md §11)
  nulls_first boolean[] NOT NULL  -- per key element: NULLs sort first (DESC's default) — together
                                 --   PG's pg_index.indoption bits; all false for GIN/GiST
)

jed_constraints(
  name        text NOT NULL,     -- the constraint name (constraints.md naming)
  table_name  text NOT NULL,     -- the canonical owning-table name
  type        text NOT NULL,     -- 'check' | 'unique' | 'foreign_key' | 'exclude'
  columns     text[],            -- member/local column names: UNIQUE members, FK local columns,
                                 --   or EXCLUDE columns (constraint order); NULL for a CHECK
  expression  text,              -- the CHECK expression text (the persisted canonical token form,
                                 --   constraints.md §4.5 — cross-core byte-identical), or a partial
                                 --   EXCLUDE's WHERE predicate text (gist.md §7.1); NULL otherwise
  ref_table   text,              -- FOREIGN KEY: the referenced (parent) table name; NULL otherwise
  ref_columns text[],            -- FOREIGN KEY: the referenced parent column names (list order);
                                 --   NULL otherwise
  operators   text[],            -- EXCLUDE: each element's WITH operator ('&&' | '='), in element
                                 --   order, parallel to columns; NULL otherwise
  match_type  text               -- FOREIGN KEY: 'simple' | 'full' (constraints.md §6.3); NULL otherwise
)
```

**`jed_indexes` lists every secondary index** in `table.indexes` — a plain `CREATE INDEX`, a
`CREATE UNIQUE INDEX`, the unique index that *backs* a `UNIQUE` constraint (constraints.md §5), and
the index — GiST, or a non-unique ordered one for `USING btree` — that *backs* an `EXCLUDE` constraint (gist.md §7). A constraint-backing index
therefore appears in **both** `jed_indexes` and `jed_constraints` under the same name — the same
parallel PostgreSQL keeps between `pg_indexes` and `pg_constraint`, and the join key between the two
relations. `is_unique` is the catalog's `unique` flag; `method` renders the index kind;
`predicate` renders a **partial index's** predicate canonical text (indexes.md §9), NULL for a
non-partial index. The primary key owns no index object (its `<table>_pkey` name is not persisted —
constraints.md §5.4), so it is **not** a row here; it is surfaced by `jed_columns.pk_ordinal`.

**`jed_constraints` covers the four kinds the design doc enumerates — CHECK, UNIQUE, FK, EXCLUDE —
and *only* those.** The `PRIMARY KEY` and `NOT NULL` constraints are deliberately absent: they own
no named catalog object (constraints.md §1/§3, §5.4) and are already fully described by
`jed_columns` (`pk_ordinal`, `not_null`). A jed **`UNIQUE` constraint *is* its backing unique
index** (constraints.md §5), flagged `is_constraint` in the catalog (§5.5, format v50): `type =
'unique'` lists the unique indexes that back a `UNIQUE` constraint, and not a bare `CREATE UNIQUE
INDEX` (which `jed_indexes` lists with `is_unique = true`), as PostgreSQL's `pg_constraint`. `type =
'exclude'` lists the exclusion constraints: `columns` holds the excluded columns and `operators` the
`WITH` operator of each, both in element order, so `columns[i] WITH operators[i]` is element `i`
(`EXCLUDE USING gist (room WITH =, span WITH &&)` shows `{room,span}` and `{=,&&}`). The operator
renders as written in SQL (`&&`, `=`) — PostgreSQL's `pg_constraint.conexclop` holds operator OIDs,
which jed does not have. `operators` was added after I2 under the §5 "growth by adding columns"
rule, and so was `match_type`: an FK's match type, `'simple'` (the default, written or not) or
`'full'`, lowercased like `type` and `jed_indexes.method` (PostgreSQL's `pg_constraint.confmatchtype`
holds `s` / `f`).
`expression` is populated for `type = 'check'`, and for a **partial** `type = 'exclude'` (its
`WHERE (predicate)`, the backing index's predicate text — gist.md §7.1, the same text
`jed_indexes.predicate` shows), from the persisted canonical expression text
(constraints.md §4.5), which is already cross-core byte-identical, so it needs no new
canonical-form work (contrast the deferred `DEFAULT` rendering of §5).

**Generation order** (deterministic, no map-iteration leak — CLAUDE.md §8; the observable contract
is the multiset, row order without `ORDER BY` unspecified). `jed_indexes`: tables in ascending
name byte order, then each table's indexes in the catalog's ascending name byte order.
`jed_constraints`: tables in ascending name byte order, then per table by **kind** (check,
unique, foreign_key, exclude), each kind already held in ascending name byte order — a fixed
kind order because an FK and a UNIQUE index may share a name within one table (FK names are checked
only against the constraint namespace, constraints.md §6.2), so a global name sort is not a total
order.

## 5.2 `jed_statistics` (P9) — implemented

The same read-only, qualified, computed-relation model exposes one summary row per analyzed column:

```
jed_statistics(
  table_name       text NOT NULL,
  column_name      text NOT NULL,
  analyzed_rows    i64 NOT NULL,
  is_stale         boolean NOT NULL,
  null_count       i64 NOT NULL,
  distinct_count   i64,
  sample_rows      i64 NOT NULL,
  average_width    i64,
  mcv_count        i32 NOT NULL,
  histogram_count  i32 NOT NULL,
  term_count       i32
)
```

`distinct_count` is NULL for a distribution-ineligible type; `term_count` (the GIN term-list
length, [statistics.md §4.5](statistics.md)) is NULL for a column with no GIN operator class; `average_width` is NULL when the
analyzed population had no non-NULL value. Counts describe the stored analyzed fact, not a
row-count-rescaled current estimate. `is_stale` becomes true after later DML and remains visible
until explicit ANALYZE replaces the column fact ([statistics.md](statistics.md)). Rows generate by
table name (byte order) then column ordinal. The relation is independently privilege-gated under the
name `jed_statistics`, charges one `generated_row` per summary, and exposes no typed MCV/histogram
arrays in P9.

Capability ids are one per relation: `introspect.tables`, `introspect.columns`,
`introspect.indexes`, `introspect.constraints`, `introspect.statistics`, `introspect.sequences`,
`introspect.types`, `introspect.type_fields`.

## 5.3 `jed_sequences`, `jed_types`, `jed_type_fields` (I3) — implemented

The same model as §5 (read-only computed relations, scoped by the qualifier, riding the SRF-plan
shape, self-excluding, `SELECT`-gated, `42809` on a write target, one `generated_row` per produced
row, exact-count estimates): three relations describing the two **database-level** catalog-object
kinds that are not tables — sequences ([sequences.md](sequences.md)) and composite types
([composite.md](composite.md)). Every column name and value is a compatibility surface, pinned by
`suites/introspection/jed_sequences.test`, `jed_sequences_txn.test` (memory-only — a transaction
spanning records), and `jed_types.test`, with temp and attachment scoping in `temp_scope.test` /
`attached.test`.

```
jed_sequences(
  name             text NOT NULL,     -- the sequence name (relation namespace, exact)
  start_value      i64 NOT NULL,      -- START WITH
  min_value        i64 NOT NULL,      -- MINVALUE (inclusive)
  max_value        i64 NOT NULL,      -- MAXVALUE (inclusive)
  increment_by     i64 NOT NULL,      -- INCREMENT BY (non-zero; negative = descending)
  cycle            boolean NOT NULL,  -- CYCLE
  cache_size       i64 NOT NULL,      -- CACHE as declared (behaves as 1 — sequences.md §7)
  last_value       i64,               -- the last value handed out; NULL until the sequence is read
  owned_by_table   text,              -- the OWNED BY owning table (serial / IDENTITY); NULL otherwise
  owned_by_column  text               -- the owning column's name; NULL iff owned_by_table is NULL
)

jed_types(
  name  text NOT NULL,                -- the type name as created
  kind  text NOT NULL                 -- 'composite', 'domain', or 'enum'
)

jed_type_fields(
  type_name  text NOT NULL,           -- the owning type's name as created
  name       text NOT NULL,           -- the field name
  ordinal    i32  NOT NULL,           -- 1-based, CREATE TYPE order
  type       text NOT NULL,           -- the canonical type text (§5 — the jed_columns.type rendering)
  not_null   boolean NOT NULL         -- the field was declared NOT NULL
)
```

**`jed_sequences` column names follow PostgreSQL's `pg_sequences` view** (`start_value`,
`min_value`, `max_value`, `increment_by`, `cycle`, `cache_size`, `last_value`) — the spelling a PG
user already knows — except `name` (for `sequencename`), keeping the family's `name` convention.
Three deliberate differences from `pg_sequences`, each recorded per CLAUDE.md §1:

- **`last_value` follows PG's rule — NULL until the sequence has been read** (`is_called` false: a
  fresh sequence, after `setval(s, n, false)`, after `ALTER SEQUENCE … RESTART`). Because jed's
  `CACHE` behaves as 1, a non-NULL `last_value` is exactly the last value handed out (PG's may run
  ahead by the cache). The counter is a snapshot field (sequences.md §5), so the value is the
  reading transaction's: its own uncommitted `nextval` is visible, a rolled-back one is gone.
- **No `data_type` column.** The `AS smallint | integer | bigint` type is not persisted — it is
  reducible to the bounds (sequences.md §14) — so there is nothing to render; a consumer reads the
  bounds.
- **No `sequenceowner`; `owned_by_table` / `owned_by_column` instead.** PG's `sequenceowner` is a
  *role*, and jed has no roles (CLAUDE.md §3). The jed fact worth exposing is the **`OWNED BY`
  link** a `serial`/`bigserial`/`smallserial` or `IDENTITY` column creates (sequences.md §12/§13),
  which drives `DROP TABLE` auto-drop and the `DROP SEQUENCE` `2BP01`. The table renders by its
  canonical name, the column by its current name (the link stores an ordinal, so a column rename is
  reflected). A standalone `CREATE SEQUENCE` — including one a column references only through
  `DEFAULT nextval('s')` — has no link and shows NULL in both.

Owned temp sequences (temp-tables.md §8) live in the session temp domain, so
`temp.jed_sequences` lists them and unqualified `jed_sequences` (= `main`) does not.

**`jed_types` lists user-defined types only.** Built-in types are the spec (`spec/types/`), not
catalog facts, and arrays/ranges are structural (no catalog object — array.md §3, ranges.md §3), so
none is a row — the §5 user-objects-only rule. Composites, domains and enums share a name
space and a single name ordering. Only composites contribute rows to `jed_type_fields`.
`CREATE TYPE` and `CREATE DOMAIN` are persistent DDL, so `temp.jed_types` resolves but is always empty.

**Fields are their own relation, mirroring `jed_tables` / `jed_columns`.** A composite field has
the same shape as a table column (name, ordinal, typmod-bearing type, NOT NULL), so
`jed_type_fields` reuses `jed_columns`' column set and canonical type text, and joins to
`jed_types` on `type_name = name` (and to `jed_columns.type` to find a type's uses). The rejected
alternative — field lists as parallel `text[]` / `boolean[]` columns on the `jed_types` row — is
positional, cannot be filtered per field, and cannot carry a future per-field column without
another parallel array.

**Generation order** (deterministic; the multiset is the contract). `jed_sequences`: ascending
name byte order. `jed_types`: ascending name byte order. `jed_type_fields`: types in ascending
name byte order, then ordinal.

## 5.4 `jed_views` (views V1) — implemented

```
jed_views(
  name        text   NOT NULL,  -- the view name (exact, grammar.md §3)
  definition  text   NOT NULL,  -- the stored canonical definition (views.md §3/§5/§7)
  columns     text[] NOT NULL,  -- the output column names, in order
  check_option text  NOT NULL,  -- 'NONE', 'LOCAL', or 'CASCADED' (views.md §15.6)
  security_barrier boolean NOT NULL,  -- the view option (views.md §16.2)
  security_invoker boolean NOT NULL   -- the view option (views.md §16.2)
)
```

`temp.jed_views` lists the session's temporary views (views.md §10).

One row per view of the qualified database, generated in ascending name byte order, with every
§5 gate inherited unchanged (resolution, scoping, read-only `42809` — including `DROP VIEW
jed_views` — privileges, `generated_row` cost, `EXPLAIN` `Catalog Scan jed_views`). The definition is
the stored text, not a deparse: keywords lowercase, tokens single-spaced, every expanded `*` frozen
into quoted references, and `RENAME` rewrites visible. Views are **not** rows of `jed_tables`
(PostgreSQL's `pg_tables`/`pg_views` split); their columns are rows of `jed_columns`, typed by
planning the body (§5 *View columns*; [views.md](views.md) §3/§11). Corpus: `suites/introspection/jed_views.test` and
`jed_views_rename.test`.

## 5.5 `jed_matviews` (materialized views) — implemented

```
jed_matviews(
  name        text    NOT NULL,  -- the materialized view name (exact, grammar.md §3)
  definition  text    NOT NULL,  -- the stored canonical definition (views.md §3/§5/§7)
  columns     text[]  NOT NULL,  -- the column names, in order
  populated   boolean NOT NULL   -- PostgreSQL's pg_matviews.ispopulated
)
```

One row per materialized view of the qualified database ([materialized-views.md](materialized-views.md)
§10), generated in ascending name byte order, with every §5 gate inherited unchanged. `temp.` lists
none (a materialized view is never temporary), and neither does an attachment. A materialized view is
not a row of `jed_tables` or `jed_views` (PostgreSQL's `pg_tables` / `pg_views` / `pg_matviews` split).
Its columns are rows of `jed_columns` with their **stored** types — no body is planned —
`not_null = false`, and no default; its indexes are rows of `jed_indexes`, and its statistics of
`jed_statistics`, as a table's. Corpus: `suites/introspection/jed_matviews.test`.

## 5.6 `jed_functions` (function definitions) — implemented

```
jed_functions(
  name        text NOT NULL,  -- the function's name
  arguments   text NOT NULL,  -- the parameter list as CREATE FUNCTION writes it: [VARIADIC] [name] type [DEFAULT expr], …
  result      text NOT NULL,  -- the result as RETURNS writes it: a type's spelling, SETOF type, or TABLE(name type, …)
  kernel      text NOT NULL,  -- the bound kernel's name (int64_add, myapp.status_label)
  definition  text NOT NULL   -- a CREATE FUNCTION … LANGUAGE internal [WINDOW] statement that recreates it
)
```

One row per function definition of the qualified database ([builtin-registration.md](builtin-registration.md)
D12, step D12a), generated in catalog key order (the name, then the argument types' spellings; format.md
*Function entry*), with every §5 gate inherited unchanged. `temp.` and an attachment list none (a
definition lives in the main database). Preloaded functions (built-ins and a host's `RegisterFunction`)
are not rows: they are the environment's, not the database's. A type is its stored spelling and a
`DEFAULT` its stored text (rendered as a `CHECK` expression's is), so `definition` is accepted by
`CREATE FUNCTION` and recreates the definition; it restates no fact, since a definition's facts are its
kernel's (a set-returning definition's `ROWS` too). A dump writes the `definition` of each row after
the types it names. A window definition's statement writes `LANGUAGE internal WINDOW`, in
PostgreSQL's `pg_get_functiondef` order. Corpus: `suites/ddl/create_function_jed.test`,
`suites/types/create_function_set_jed.test`, `suites/types/create_function_window_jed.test`.

## 5.7 `jed_operators` (operator definitions) — implemented

```
jed_operators(
  name        text NOT NULL,  -- the operator's symbol
  left_type   text,           -- the left operand type's spelling; NULL for a prefix operator
  right_type  text NOT NULL,  -- the right operand type's spelling
  function    text NOT NULL,  -- the function the operator calls
  commutator  text,           -- the declared commutator's symbol, or NULL
  negator     text,           -- the declared negator's symbol, or NULL
  restrict    text NOT NULL,  -- the selectivity class: match, matching or opaque
  definition  text NOT NULL   -- a CREATE OPERATOR statement that recreates it
)
```

## 5.8 `jed_aggregates` (aggregate definitions) — implemented

```
jed_aggregates(
  name                 text NOT NULL,  -- the aggregate's name
  arguments            text NOT NULL,  -- its argument types' spellings, comma-separated; an
                                       -- ordered-set aggregate's 'direct ORDER BY aggregated' (v81)
  transition_function  text,           -- SFUNC; NULL for a kernel aggregate (v82)
  state_type           text,           -- STYPE; NULL for a kernel aggregate
  final_function       text,           -- FINALFUNC, or NULL
  initial_condition    text,           -- INITCOND's text, or NULL
  kernel               text,           -- KERNEL, the engine aggregate kernel, or NULL (v82)
  definition           text NOT NULL   -- a CREATE AGGREGATE statement that recreates it
)
```

## 5.9 `jed_casts` (cast definitions) — implemented

```
jed_casts(
  source      text NOT NULL,  -- the source type's spelling
  target      text NOT NULL,  -- the target type's spelling
  function    text NOT NULL,  -- the function the cast calls
  context     text NOT NULL,  -- explicit, assignment or implicit
  definition  text NOT NULL   -- a CREATE CAST … WITH FUNCTION statement that recreates it
)
```

One row per operator, aggregate or cast definition of the qualified database
([builtin-registration.md](builtin-registration.md) D12, step D12b), generated in catalog key order
(format.md *Operator entry*, *Aggregate entry*, *Cast entry*), with every §5 gate inherited unchanged;
`temp.` and an attachment list none. Preloaded operators, aggregates and casts are not rows. An
operator's links are the ones it stores, including a partner created later (builtin-registration.md
D12b, *Shells*). A row is listed even when the environment lacks its function (the definition is then
inert). A dump writes the `definition`s after the functions': operators, then aggregates, then casts.
An ordered-set aggregate's `arguments` spell its list as PostgreSQL's `pg_get_function_arguments`
does — `f64 ORDER BY i64`, `ORDER BY i64` without direct arguments — and its `definition` adds
`FINALFUNC_EXTRA` after `FINALFUNC` and `HYPOTHETICAL` last (builtin-registration.md §3.4 item 4;
`FINALFUNC_EXTRA` on a plain aggregate too). A kernel aggregate (`CREATE AGGREGATE f(t) (KERNEL =
'k')`, builtin-registration.md §7 step 6c item 3) has `kernel` set, `transition_function` and
`state_type` NULL, and the `definition` `CREATE AGGREGATE f(t) (KERNEL = 'k')`.
Corpus: `suites/ddl/create_operator_jed.test`, `create_aggregate_jed.test`, `create_cast_jed.test`,
`create_aggregate_ordered_set_jed.test` and `create_aggregate_kernel_jed.test`.

## 6. The host API carries no introspection convenience

**Decision (2026-07-04): the host handle exposes no schema-introspection convenience — introspection
is SQL, full stop.** With the `jed_` relations shipped, the pre-existing `table_names()` catalog read
(api.md §7) is **removed** from the public `Database`/`Session` surface in every core: a host that
wants the table list runs `SELECT name FROM jed_tables`, and everything richer is `jed_columns` /
`jed_indexes` / `jed_constraints`. This is the CLAUDE.md §1 rule taken to its conclusion — a second,
per-language, per-binding metadata surface (reimplemented N ways outside the conformance corpus's
differential net) is exactly the drift §5 exists to prevent, and it gave untrusted-session tooling
(which sees only SQL) nothing anyway. The earlier framing ("`table_names()` stays as a thin
convenience wrapping the relations") is superseded: there is no wrapper, because there is no second
surface to keep consistent.

**What remains is not a convenience but a doc-hidden tooling seam.** `table()` (and
`composite_type()`) survive as the `#[doc(hidden)]` `tooling` introspection accessors the **in-repo
CLI and white-box tests** reach for (api.md §6) — the CLI's `.dump` reconstructs `CREATE TABLE` from
the full catalog `Table`, which the `jed_` relations do not yet fully expose (collation,
and the row count have no column yet, §5). These are internal machinery, explicitly not the embedding
API, and a host is never pointed at them. Per core the seam differs by necessity (api.md §6): Rust
keeps `table`/`table_names` as `#[doc(hidden)]` handle accessors because its CLI is a separate crate;
Go drops the `TableNames` wrappers entirely; TS's tools reach `Engine.tableNames()` directly.

**Attachment listing is host-API-only, by design.** Which databases are attached is *handle*
state created by host-API acts (attached-databases.md §2), not database state — so there is no
`jed_databases` relation; the host already holds what it attached. This also keeps every catalog
relation a pure function of one database's snapshot.

## 7. Error codes

| Code | Name | Raised |
|---|---|---|
| `42939` | `reserved_name` | a user-supplied relation/type name beginning `jed_` (§4) — **registered and implemented now** |
| `42809` | `wrong_object_type` | a mutation / `CREATE INDEX` / `DROP TABLE` target naming a catalog relation (§5 — read-only; an existing registered code, this use pinned by I1, extended to the I2 relations by construction) |
| `42501` | `insufficient_privilege` | `SELECT` on a catalog relation without a grant under an explicit-grant session envelope (§5; the ordinary session.md gate) |

The later relations' own errors (if any new arise) are pinned by their implementing slices.

## 8. Slices & status

| Slice | Contents | Status |
|---|---|---|
| **I0** | this doc; `42939` in the error registry; the `jed_` reservation in all three cores; `suites/ddl/reserved_names.test` | ✅ landed |
| **I1** | `jed_tables` + `jed_columns`: resolution funnel interception (CTE-shadow / built-in-first / qualifier scoping), computed-relation execution riding the SRF plan shape, privilege gating, the 42809 read-only rejections, `generated_row` cost pinning (cost.md), `EXPLAIN` `Catalog Scan`, capabilities `introspect.tables`/`introspect.columns`, the canonical-type-text corpus (`suites/introspection/`, 4 files incl. temp + attachment scoping), `/web` docs | ✅ landed |
| **I2** | `jed_indexes` + `jed_constraints` (§5.1): two more built-in-name-classifier entries + two row generators (every gate inherited from I1), the `text[]` member-list columns, the CHECK `expression` from the persisted canonical text, capabilities `introspect.indexes`/`introspect.constraints`, corpus (`suites/introspection/jed_indexes.test` + `jed_constraints.test`), cost.md worked examples, `/web` docs | ✅ landed |
| **P9** | `jed_statistics` (§5.2): one summary row per analyzed column, qualified-domain scoping, stale/NDV/width/count visibility, capability `introspect.statistics`, corpus + `/web` docs | ✅ landed with column statistics |
| **V1** | `jed_views` (§5.4), capability `introspect.views`, `/web` docs | ✅ landed ([views.md](views.md)) |
| **I3** | `jed_sequences` + `jed_types` + `jed_type_fields` (§5.3): three classifier entries + three row generators (every gate inherited from I1), PG `pg_sequences`-spelled sequence columns with the `OWNED BY` link, composite types with their fields as a separate relation, capabilities `introspect.sequences`/`introspect.types`/`introspect.type_fields`, corpus (`suites/introspection/jed_sequences.test` + `jed_sequences_txn.test` + `jed_types.test`, temp + attachment scoping), cost.md worked examples, `/web` docs | ✅ landed |
| — | view columns in `jed_columns` (§5) and `jed_constraints.operators` (§5.1), added under the growth-by-adding-columns rule | ✅ landed |
| — | `information_schema` compat views over the `jed_` relations | door open, **not planned** |
