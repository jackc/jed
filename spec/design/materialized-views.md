# Materialized views — design

> `CREATE MATERIALIZED VIEW [IF NOT EXISTS] name [(cols)] AS query [WITH [NO] DATA]`, `REFRESH
> MATERIALIZED VIEW [CONCURRENTLY] name [WITH [NO] DATA]`, `DROP MATERIALIZED VIEW`, and `ALTER
> MATERIALIZED VIEW … RENAME`: a **view whose rows are stored**. This doc is the contract all three
> cores implement in lockstep (CLAUDE.md §2). The grammar is in
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) and [grammar.md](grammar.md) §61. The byte layout
> is in [../fileformat/format.md](../fileformat/format.md) (`format_version` 63). PostgreSQL 18
> behavior was pinned against the live oracle (CLAUDE.md §1); the recorded divergences are §13.
>
> Corpus: `ddl/matview.test` (PostgreSQL-checked), `ddl/matview_refresh.test` (PostgreSQL-checked),
> `ddl/matview_dependencies.test` (PostgreSQL-checked), `ddl/matview_alter.test`
> (PostgreSQL-checked), `ddl/matview_jed.test` (jed's own codes and narrowings),
> `query/matview_index.test` (indexes, access paths, `EXPLAIN`, statistics, cost),
> `introspection/jed_matviews.test`, `session/matview_privileges.test`, and
> `storage/matview_reopen.test`. Capability `ddl.materialized_view`.

A materialized view joins the other relation kinds of [views.md](views.md) §2. It has the two halves
its name suggests, and the design is that each half reuses the machinery that already exists for it:

1. **A view half** — the stored definition, exactly a view's: the canonical token text of the body
   with every `*` frozen (views.md §3, §5), the output column names, and the persisted dependency
   list (views.md §6). Everything views.md says about tracing dependencies, `RENAME` rewrites,
   re-validation after `ALTER TABLE`, `2BP01`, and `CASCADE` applies to it unchanged, because it *is*
   a view entry, flagged `materialized`.
2. **A table half** — the stored rows, exactly a table's: a table definition and state of the same
   name, whose columns are the body's output columns with `CREATE TABLE … AS`'s types, typmods and
   collations ([create-table-as.md](create-table-as.md) §2), no constraint, default, or key, and
   synthetic rowids. Its pages, scans, secondary indexes, statistics, `ANALYZE`, access paths,
   estimates, `EXPLAIN`, cost, spill, larger-than-RAM residency, and the integrity check are a
   table's, because it *is* a table.

Reading a materialized view reads the table half; refreshing it replaces the table half's rows with
the view half's body, run as `INSERT INTO mv <body>` would run it. Nothing new is added to the
planner, executor, or storage layer: no operator, no page type, no cost unit.

## 1. Surface

```
CREATE MATERIALIZED VIEW [IF NOT EXISTS] [main.]name [( col [, …] )] AS query [WITH [NO] DATA]
REFRESH MATERIALIZED VIEW [CONCURRENTLY] [main.]name [WITH [NO] DATA]
DROP MATERIALIZED VIEW [IF EXISTS] [main.]name [, …] [CASCADE | RESTRICT]
ALTER MATERIALIZED VIEW [IF EXISTS] [main.]name RENAME TO new_name
ALTER MATERIALIZED VIEW [IF EXISTS] [main.]name RENAME [COLUMN] col TO new_col
```

- **`query`** is a `subquery_expr`, everything a view body accepts (views.md §1): joins,
  aggregates, window functions, recursive CTEs, set operations, `VALUES`, `ORDER BY` / `LIMIT`, and
  the `jed_` catalog relations. It is planned in the isolated view scope (views.md §4.1).
- **`WITH DATA`** (the default) fills the view at creation; **`WITH NO DATA`** creates it
  **unpopulated** (§4). The trailing clause is cut off before the body is parsed, as `CREATE TABLE …
  AS` cuts it ([create-table-as.md](create-table-as.md) §1).
- **The column list** renames the output columns left to right; a shorter list keeps the rest of the
  body's names (create-table-as.md §2).
- **`IF NOT EXISTS`** is PostgreSQL's: a taken name is a silent no-op (PostgreSQL's notice; jed has no
  notice channel), decided **after** the body is analyzed, as for `CREATE TABLE … AS` (§2 step 5).
- **`CONCURRENTLY`** is accepted with PostgreSQL's preconditions and runs the ordinary refresh (§3.2).
- `MATERIALIZED` is recognized positionally after `CREATE`, `REFRESH`, `DROP`, and `ALTER`; no word
  becomes reserved. `TEMP` / `TEMPORARY` before `MATERIALIZED` is a syntax error (`42601`), as in
  PostgreSQL, and `UNLOGGED` is `0A000` *materialized views cannot be unlogged*, PostgreSQL's code.
  `CREATE OR REPLACE MATERIALIZED VIEW` is `42601` (PostgreSQL 18 has no such statement).
- **Transactional DDL.** Every statement here is DDL in the staging model of
  [transactions.md](transactions.md) §3: it rolls back with its transaction (a `REFRESH` included —
  the old rows come back), is refused in a read-only transaction (`25006`), and is all-or-nothing.
- **Scope.** A materialized view lives in the main database. `temp.` is `0A000` *materialized views
  cannot be temporary*; an attachment qualifier is `0A000` (views in attached databases are a
  follow-on, views.md §10), and an unknown one `42P01`.

## 2. `CREATE MATERIALIZED VIEW` (validation order, PG-matched)

1. **Admission.** `allow_ddl` (`42501`); the read-only transaction (`25006`); then the privilege
   preflight (§8): `SELECT` on every relation the body names and `EXECUTE` on every function it calls
   (`42501`), as `CREATE TABLE … AS` checks its query (create-table-as.md §4).
2. **The qualifier** (§1 *Scope*), then the **`jed_` reservation** (`42939`, kind `materialized
   view`, [introspection.md](introspection.md) §4).
3. **The body is planned** in the isolated view scope, with a dependency trace (views.md §4.1, §6).
   Every resolution error surfaces here (`42P01`, `42703`, `42883`, …). Then, in PostgreSQL's order:
   a data-modifying `WITH` is **`0A000`** *materialized views must not use data-modifying statements
   in WITH*; a temporary table, view, or sequence read by the body is **`0A000`** *materialized views
   must not use temporary tables or views* (a view would have become temporary, views.md §10; a
   materialized view cannot). A `$N` is **`42P02`** *there is no parameter $N*, as for a view
   (views.md §4) and as PostgreSQL's simple protocol says; binding parameters to the statement is
   `42601`, as for all DDL but `CREATE TABLE … AS` (api.md §5). An attached relation is `0A000` as for a view, and a constant `nextval` argument naming
   no sequence `42P01` (views.md §6.2).
4. **A taken name** in the relation namespace: a silent no-op under `IF NOT EXISTS` (nothing below
   runs; nothing is created or filled, and the cost is 0), else **`42P07`** *relation "mv" already
   exists*.
5. **The columns**, in `CREATE TABLE … AS`'s order (create-table-as.md §3 step 5): an underivable
   collation (`42P22`), too many column names (`42601` *too many column names were specified*), a
   repeated final name (`42701`), a column type no table may have (`42P16` for `record`, `0A000` for
   jed's narrowings). A body with no output column is **`0A000`**, as for a view (views.md §12).
6. **`*` is frozen** and the frozen text verified (views.md §5; `0A000` when an expansion is not
   referenceable by name).
7. **The catalog entries are written**: the view half (definition, output names = the final column
   names, dependencies) and the table half (§5), **populated** under `WITH DATA` and unpopulated under
   `WITH NO DATA`.
8. **`WITH DATA` fills it** (§3.1). A materialized view the body reads that is itself unpopulated is
   `55000` first (§4).

The created columns take the name, base type, typmod and collation of `CREATE TABLE … AS`
([create-table-as.md](create-table-as.md) §2). A materialized view keeps the erased base type of a
domain output because its stored table cannot carry domain constraints (§5). A view's output types are derived on every use (views.md §3); a
materialized view's are fixed when it is created, and every change that could alter its body's
output is already blocked or re-validated (views.md §6, §8), so the body keeps producing them.

## 3. Filling and `REFRESH MATERIALIZED VIEW`

### 3.1 The fill

Filling a materialized view — at `CREATE … WITH DATA` and at each `REFRESH … WITH DATA` — is:

1. empty the table half: every row and every secondary-index entry is removed, and the synthetic
   rowid counter restarts at 0 (PostgreSQL builds a new heap; jed's equivalent is a new tree);
2. run the stored body, planned now in the isolated view scope against the current catalog, as
   `INSERT INTO main.mv <body>` would run it: the rows, their order (so the rowids `0, 1, 2, …`), the
   errors (`22012`, `22003`, …), the unique-index checks (`23505`), and the **cost** are that
   `INSERT … SELECT`'s ([grammar.md](grammar.md) §24, [cost.md](cost.md)). Emptying and storing are
   unmetered;
3. mark the view populated.

The fill streams: the body's rows flow through the `INSERT … SELECT` path into the table half's
B-tree, which pages like any table's ([storage.md](storage.md)); no step holds the old or new rows in
memory (CLAUDE.md §9). The emptied tree's pages are reclaimed by the ordinary orphan machinery
(format.md *Reclamation*). A failure anywhere rolls the statement back, so the old rows, the old
populated state, and the old statistics are all restored. Each refresh writes, so it marks the view's
statistics stale as any write does ([statistics.md](statistics.md)).

The internal `INSERT` is not subject to §6: it is the one writer of the table half.

### 3.2 `REFRESH MATERIALIZED VIEW`

In order:

1. **Admission.** `allow_ddl` (`42501`; a refresh is maintenance, like `ANALYZE` — session.md §5.3)
   and the read-only transaction (`25006` *cannot execute REFRESH MATERIALIZED VIEW in a read-only
   transaction*); `EXECUTE` on every function the stored body calls (§8).
2. **The name.** The qualifier rules of §1. No relation of the name is **`42P01`** *relation "x" does
   not exist*. A view, index, or sequence is **`42809`** *"x" is not a table or materialized view*; a
   table is **`0A000`** *"t" is not a materialized view* — PostgreSQL's two codes, kept as they are.
   A body this binary cannot parse is `XX003` ([unparsable-definitions.md](unparsable-definitions.md)
   §3.1).
3. **`CONCURRENTLY`**, PostgreSQL's preconditions in its order: an unpopulated view is **`0A000`**
   *CONCURRENTLY cannot be used when the materialized view is not populated*; `WITH NO DATA` is
   **`42601`** *CONCURRENTLY and WITH NO DATA options cannot be used together*; a view with no
   **qualifying unique index** is **`55000`** *cannot refresh materialized view "mv" concurrently*,
   hinted *Create a unique index with no WHERE clause on one or more columns of the materialized
   view.* A qualifying index is a unique B-tree index with no predicate whose every key element is a
   column (an expression key does not qualify, as in PostgreSQL).
4. **`WITH NO DATA`** empties the table half (step 1 of §3.1) and marks the view unpopulated. Its cost
   is 0; the body is not planned or run.
5. **`WITH DATA`**: a materialized view the body reads that is unpopulated is `55000` (§4), then the
   fill (§3.1).

The statement reports no row count, as in PostgreSQL. `EXPLAIN REFRESH …` is `42601`: there is no
plan to render (PostgreSQL returns the one row *Utility statements have no plan structure*; §13).

**What `CONCURRENTLY` means here.** PostgreSQL's concurrent refresh exists so that readers are not
locked out while the view is rebuilt: it computes the new rows into a temporary table, diffs them
against the old ones, and applies the difference under a weaker lock. jed is single-writer
([transactions.md](transactions.md)): a refresh, like every write, builds its result in the writer's
pending set, and a reader keeps reading the last committed version until the refresh commits, then
sees all of it. No reader ever waits for a refresh or sees part of one, with or without the keyword.
So `CONCURRENTLY` is accepted for compatibility, its preconditions are checked exactly as PostgreSQL
checks them (so a script that is valid against PostgreSQL is valid here, and one that is not fails
the same way), and it then runs the ordinary refresh. The difference is observable in one place,
recorded in §13: PostgreSQL's diff reports new rows that duplicate each other entirely (with no NULL)
as `21000`; jed's ordinary fill reports them through the qualifying unique index as `23505`.

## 4. Unpopulated materialized views (`55000`)

A materialized view created `WITH NO DATA` or refreshed `WITH NO DATA` is **unpopulated**: its table
half holds no rows, and reading it is an error, not an empty result:

> **`55000`** *materialized view "mv" has not been populated*, hinted *Use the REFRESH MATERIALIZED
> VIEW command.*

The check is a statement-admission gate, after the privilege preflight and before the statement runs
(PostgreSQL raises it when the executor opens the scan). It applies to a statement that **executes**:
a query, a DML statement, `CREATE TABLE … AS … WITH DATA`, `CREATE MATERIALIZED VIEW … WITH DATA`,
`REFRESH … WITH DATA` (over the stored body), and `EXPLAIN ANALYZE` of any of them. It does **not**
apply to plain `EXPLAIN`, `CREATE VIEW` (a view over an unpopulated materialized view can be created,
and fails when it is read), `CREATE TABLE … AS … WITH NO DATA`, `CREATE MATERIALIZED VIEW … WITH NO
DATA`, `jed_columns` (whose types are stored), or `ANALYZE` (which gathers statistics over the empty
table half, as in PostgreSQL).

**Which references count.** Every relation reference written in the statement that resolves to an
unpopulated materialized view — in any `FROM`, `JOIN`, subquery, CTE body, set-operation arm, or DML
source — and, transitively, every one written in the body of a view the statement reads (views.md §4;
a materialized view's own body is not entered, since reading it reads its rows). The first such
view in **name byte order** is named. PostgreSQL raises only for the scans its plan keeps, so a
reference the planner removes (`WHERE false`, an unreferenced CTE) does not fail there; jed decides
from the statement as written, which keeps the rule a function of the text and the catalog and
independent of planner choices (§13).

## 5. Storage (`format_version` 63)

A materialized view is two sets of catalog entries under one name
([../fileformat/format.md](../fileformat/format.md)):

- a **view entry** (group `7`) whose `view_flags` byte sets **bit 2 `materialized`**, and **bit 3
  `populated`** when the view is populated. Its definition, output column names, and dependency list
  are a view's. Its `check_option` is 0, bits 0–1 of `view_flags` (the view options) are clear, and no
  output column has a default;
- a **table definition** (group `4`) and **table state** (group `5`) of the same name: the table half.
  Its columns carry no constraint flag (no `NOT NULL`, default, identity, or generation; `has_collation`
  is allowed), and it has no primary key, `CHECK`, foreign key, or `EXCLUDE` constraint. Its index list
  holds the secondary indexes created on the view (§7). Its rows, index trees, and statistics are a
  table's in every byte.

The reader rejects, as `XX001`: a `materialized` view entry with no table definition of its name, or
whose output column names differ from the table's column names in count or in any position; a table
definition that shares a view entry's name when that view entry is not `materialized`; bit 3 without
bit 2; a nonzero `check_option`, a view option bit, or a column default on a materialized view entry;
a table half with a primary key, a `CHECK`, a foreign key, an `EXCLUDE`, or a column flag other than
`has_collation`; and an **unpopulated** view whose table state holds a row.

**Dependencies on a materialized view** are recorded as view dependencies: `dep_kind 1`, no columns,
naming the view entry (views.md §6). A reference to a materialized view inside a view or another
materialized view binds its table half's rows, but what the dependent depends on is the view, so
`DROP`, `RENAME`, and `CASCADE` treat it as they treat a view (§9). A `dep_kind 0` (table) dependency
naming a materialized view's table half is `XX001`.

A file with no materialized view is byte-identical to v62 apart from the version byte and the meta
CRC. Readers accept only the exact current version.

## 6. What a materialized view refuses

| Statement | Result | PostgreSQL |
|---|---|---|
| `INSERT INTO mv …`, `UPDATE mv …`, `DELETE FROM mv …`, `MERGE INTO mv …`, `INSERT … ON CONFLICT`, a writable CTE targeting `mv` | `42809` *cannot change materialized view "mv"* | same |
| A write through a view whose base relation is `mv` | `55000` *cannot insert into view "v"* (update / delete), detailed *Views that do not select from a single table or view are not automatically updatable.* — a materialized view is not an updatable base | same |
| `REFERENCES mv` (a foreign-key parent) | `42809` *referenced relation "mv" is not a table* | same |
| `DROP TABLE mv` | `42809` *"mv" is not a table*, hinted *Use DROP MATERIALIZED VIEW to remove a materialized view.* (also under `IF EXISTS`) | same |
| `DROP VIEW mv` | `42809` *"mv" is not a view*, same hint | same |
| `DROP MATERIALIZED VIEW t` (a table, view, index, or sequence) | `42809` *"t" is not a materialized view*, hinted *Use DROP TABLE to remove a table.* (the statement for its kind) | same |
| `ALTER VIEW mv RENAME …` | `42809` *"mv" is not a view* | `RENAME TO` same; PG renames a column |
| `ALTER TABLE mv RENAME TO …` / `RENAME [COLUMN] …` | the materialized-view rename (§9) | same |
| Any other `ALTER TABLE mv …` action | `42809` *ALTER action … cannot be performed on relation "mv"* | same |
| `ALTER MATERIALIZED VIEW t …` (`t` not a materialized view) | `42809` *"t" is not a materialized view* (also under `IF EXISTS`) | same |
| `CREATE OR REPLACE VIEW mv …` | `42809` *"mv" is not a view* | same |
| `ALTER SEQUENCE mv` / `DROP SEQUENCE mv` / `nextval('mv')` | `42P01`, as for a table | PG: `42809` |
| `CREATE INDEX … ON mv` | an index on the table half (§7) | same |
| `ANALYZE mv` | statistics of the table half (§7) | same |

## 7. Indexes, statistics, and `EXPLAIN`

**Indexes.** `CREATE [UNIQUE] INDEX [IF NOT EXISTS] … ON mv …` creates a secondary index on the table
half with every rule of [indexes.md](indexes.md): B-tree, unique, expression keys, partial predicates,
key options, GIN, and GiST, with their build cost and their `0A000` / `42704` narrowings. The index
lives in the relation namespace and is listed by `jed_indexes` with `table_name = mv`. Every fill
maintains it (§3.1); a unique index that the new rows violate fails the refresh with `23505`, and the
old rows remain. `DROP INDEX` and `REINDEX` work as on a table. Constraints cannot be added
(`ALTER TABLE mv ADD …` is `42809`, §6), so a materialized view has no `UNIQUE` constraint, primary
key, or exclusion constraint.

**Statistics.** `ANALYZE mv` collects the table half's statistics ([statistics.md](statistics.md)).
An unpopulated view analyzes as an empty table. Each fill marks them stale. `jed_statistics` lists them.

**Reading and `EXPLAIN`.** A `FROM mv` reference reads the table half: access-path selection,
estimates (from its statistics or exact row count), join planning, and cost are a table's, and
`EXPLAIN` renders the scan as a table's (`Seq Scan on mv`, `Index Scan using mv_a on mv`). No view
body is planned when the view is read.

**`EXPLAIN CREATE MATERIALIZED VIEW`** renders the plan of the body, as `EXPLAIN CREATE TABLE … AS`
renders its query ([create-table-as.md](create-table-as.md) §7), after the checks of §2 steps 1–4:
plain `EXPLAIN` creates nothing and is a read; under `IF NOT EXISTS` a taken name renders no rows.
`EXPLAIN ANALYZE CREATE MATERIALIZED VIEW` runs the statement and reports its cost and inserted row
count; under `WITH NO DATA` it creates the empty view and reports `0`.

## 8. Privileges

jed has no owners ([session.md](session.md) §5.3), so PostgreSQL's owner checks are done where the
owner would be fixed, as for a view (views.md §9):

- **`CREATE MATERIALIZED VIEW`** needs `allow_ddl`, `SELECT` on every relation the body names, and
  `EXECUTE` on every function it calls — under `WITH NO DATA` too. A later refresh runs the body with
  the creator's read authority, so a session cannot create a materialized view over anything it could
  not read itself.
- **Reading** a materialized view needs `SELECT` on the view alone; grants and `default_privileges`
  name it like a table. Its body is not run, so nothing inside it is checked.
- **`REFRESH`** needs `allow_ddl` (maintenance, like `ANALYZE` and `REINDEX`, session.md §5.3) and
  `EXECUTE` on the functions the body calls, as reading a view checks its body's functions against the
  reader (views.md §9). The relations the body reads are not checked against the refreshing session:
  the body reads them with the creator's authority, as PostgreSQL's refresh runs as the owner.
- **`DROP` / `ALTER MATERIALIZED VIEW`**, and `CREATE INDEX` / `DROP INDEX` / `REINDEX` on it, need
  `allow_ddl`, as on a table.

This keeps CLAUDE.md §13 intact: a materialized view exposes nothing its creator could not read, its
refresh is metered by the refreshing session's cost ceiling, lifetime budget, and query-memory limit,
and the built-in surface stays pure.

## 9. Dependencies, `DROP`, and `RENAME`

The view half's dependency list is a view's (views.md §6), so the operations on what a materialized
view reads behave as for a view, with the dependent named *materialized view*:

| Operation | Effect | Code |
|---|---|---|
| `DROP TABLE t` / `DROP VIEW u` / `DROP SEQUENCE s` / `DROP TYPE c` while `mv` depends on it | refused (*cannot drop table t because materialized view mv depends on it*) | `2BP01` |
| `ALTER TABLE t DROP COLUMN c` while `mv` depends on `t.c` | refused | `2BP01` |
| `ALTER TABLE t ALTER COLUMN c TYPE …` while `mv` depends on `t.c` | refused (*cannot alter type of a column used by a view or rule*) | `0A000` |
| the same under `CASCADE` | `mv` is dropped too, with its dependents (views.md §6.1) | — |
| `ALTER TABLE t RENAME …`, `ALTER VIEW u RENAME …`, `ALTER SEQUENCE s RENAME …` | `mv`'s text is rewritten (views.md §7) | — |
| any other `ALTER TABLE t`, `CREATE OR REPLACE VIEW u` | `mv` is re-validated (views.md §8) | `0A000` |

**What depends on a materialized view.** A view or materialized view whose body reads `mv` records a
view dependency on it (§5):

| Operation on `mv` | Effect | Code |
|---|---|---|
| `DROP MATERIALIZED VIEW mv` while a view `v` depends on it | refused (*cannot drop materialized view mv because view v depends on it*) | `2BP01` |
| `DROP MATERIALIZED VIEW mv CASCADE` | the closure of its dependents is dropped (views.md §6.1) | — |
| `ALTER MATERIALIZED VIEW mv RENAME TO mv2` | each dependent's text is rewritten as for a view rename (views.md §7.1) | — |
| `ALTER MATERIALIZED VIEW mv RENAME COLUMN a TO b` | the dependents keep seeing `a` through a column alias list (views.md §7.1) | — |

**`DROP MATERIALIZED VIEW`** follows `DROP VIEW` (views.md §1): two-phase and all-or-nothing over a
comma list, a repeated name deduplicated, a missing name **`42P01`** *materialized view "x" does not
exist* unless `IF EXISTS`, a relation of another kind **`42809`** (§6) even under `IF EXISTS`, and
the dependents checked (`2BP01`, naming the first blocking view in name byte order) or, under
`CASCADE`, dropped. Dropping a materialized view drops both halves: the view entry, the table half's
rows, its indexes, and its statistics. A view dropped by `CASCADE` that is itself materialized is
dropped the same way. Dropping is a catalog edit with zero cost.

**`ALTER MATERIALIZED VIEW … RENAME`**, and the same `ALTER TABLE` forms on a materialized view, take
views.md §7.1's validation in order — the `allow_ddl` gate and the qualifier; the name (`42P01`, a
silent no-op under `IF EXISTS`; `42809` *"t" is not a materialized view* for another kind under
`ALTER MATERIALIZED VIEW`, not suppressed by `IF EXISTS`); `RENAME TO`: the `jed_` reservation
(`42939`) then a taken name (`42P07`, the view's own included); `RENAME COLUMN`: a missing column
(`42703`) then a taken one (`42701`) — then rename both halves: the view entry's key or output column,
and the table's name or column (its indexes keep their names, as on a table rename; its statistics
follow). Dependents are rewritten and re-validated as for a view (views.md §7.1, §8; `0A000` *cannot
alter materialized view mv because it would change the definition of view w*). The stored definition
is unchanged by a column rename; the fill writes by position. The other `ALTER MATERIALIZED VIEW`
actions PostgreSQL has (`ALTER COLUMN … SET STATISTICS`, `SET` / `RESET` storage parameters, `CLUSTER
ON`, `SET WITHOUT CLUSTER`, `OWNER TO`, `SET SCHEMA`, `SET TABLESPACE`, `SET ACCESS METHOD`, `ALTER
COLUMN … SET STORAGE` / `SET COMPRESSION`, `DEPENDS ON EXTENSION`) are `0A000`: jed has none of the
objects they change.

## 10. Introspection and the dump

**`jed_matviews`** is a new catalog relation ([introspection.md](introspection.md) §5.5), with every
§5 gate (resolution, scoping by qualifier, read-only `42809`, `SELECT` privilege, `generated_row` per
row, `EXPLAIN` `Catalog Scan jed_matviews`):

```
jed_matviews(
  name        text    NOT NULL,  -- the materialized view name (exact, grammar.md §3)
  definition  text    NOT NULL,  -- the stored canonical definition (views.md §3/§5/§7)
  columns     text[]  NOT NULL,  -- the column names, in order
  populated   boolean NOT NULL   -- PostgreSQL's pg_matviews.ispopulated
)
```

One row per materialized view of the qualified database, in ascending name byte order. `temp.` and an
attachment list none. A materialized view is **not** a row of `jed_tables` or `jed_views`
(PostgreSQL's `pg_tables` / `pg_views` / `pg_matviews` split). Its columns are rows of `jed_columns`
with their stored types (no planning), `not_null = false`, and no default; its indexes are rows of
`jed_indexes`; its statistics, of `jed_statistics`.

**The CLI dump** ([cli.md](cli.md)) emits each materialized view among the views, in dependency order
(a view or materialized view after everything it reads; ties in name byte order), as
`CREATE MATERIALIZED VIEW <name> (<columns>) AS <definition> WITH NO DATA;` followed by its indexes;
after every view, each populated materialized view is refreshed, in the same order
(`REFRESH MATERIALIZED VIEW <name>;`). This is `pg_dump`'s shape: the dump does not carry the stored
rows, so a restore recomputes them from the restored tables, and a view that was stale when dumped
is fresh after the restore. A populated materialized view whose body reads an unpopulated one cannot
be restored this way (its refresh is `55000`), as with `pg_dump`.

## 11. Simulation

The simulation generator ([simulation-testing.md](simulation-testing.md) §9, the `matview` weight of
the `ddl-churn` profile) creates (with and without data), refreshes (with and without data, and
`CONCURRENTLY` once a unique index exists and the view is populated), indexes, analyzes, reads, and
drops materialized views over the generated tables, interleaved with the DML on those tables, and a
table's `DROP TABLE … CASCADE` drops its materialized views with it. So the commit path, crash
recovery, the reclamation of refreshed trees, and the image checker (which walks a table half and its
indexes as a table's, §5) all see materialized views, and the cores' transcripts of every read of one
must agree.

## 12. Determinism

- The view half's bytes are a view's (views.md §13): the same `CREATE` stores the same text and
  dependency list in every core.
- The table half's columns are `CREATE TABLE … AS`'s, a function of the planned body.
- A fill is an `INSERT … SELECT` that starts from an empty tree with the rowid counter at 0, so the
  rows, rowids, index entries, cost, and errors are the same in every core.
- The `55000` of §4 names the first unpopulated view in name byte order; the `2BP01` and `0A000` of §9
  name the first blocking view in name byte order, as for views.

## 13. Divergences and deferred work

Recorded divergences from PostgreSQL (CLAUDE.md §1):

| Divergence | Reason |
|---|---|
| A reference to an unpopulated materialized view is `55000` even where PostgreSQL's planner removes the scan (`WHERE false`, an unreferenced CTE, a pruned branch) | the check is decided from the statement and the catalog, not from a plan (§4) |
| The `55000` names the first unpopulated view in name byte order; PostgreSQL names the first scan its executor opens | determinism without a plan dependency (§4, §12) |
| `REFRESH … CONCURRENTLY` whose new rows include two identical rows with no NULL reports `23505` through the qualifying unique index; PostgreSQL reports `21000` *new data for materialized view "mv" contains duplicate rows without any null columns* | jed's concurrent refresh is the ordinary fill (§3.2) |
| A refresh whose rows violate a unique index says *duplicate key value violates unique constraint*; PostgreSQL says *could not create unique index* (same `23505`) | the fill maintains the index row by row, as `INSERT` does (§3.1) |
| `REFRESH` needs `allow_ddl`; PostgreSQL needs ownership or the `MAINTAIN` privilege | jed has no owners; refresh is maintenance like `ANALYZE` (session.md §5.3) |
| `CREATE MATERIALIZED VIEW … WITH NO DATA` needs `SELECT` on what the body reads; PostgreSQL checks nothing until the first refresh, which runs as the owner | the owner check is fixed at creation (§8) |
| `REFRESH` checks `EXECUTE` on the body's functions against the refreshing session; PostgreSQL checks them against the owner | jed has no owner; a reader of a view is checked the same way (views.md §9) |
| A materialized view with no column is `0A000`; PostgreSQL accepts `AS SELECT FROM t` | the canonical text cannot express an empty select list, as for a view (views.md §12) |
| `CREATE MATERIALIZED VIEW temp.mv` / `pg_temp` is `0A000`; PostgreSQL creates one in its temporary schema when the body reads nothing temporary | a materialized view is a persistent object of the main database (§1) |
| `WITH (storage_parameter …)`, `USING method`, and `TABLESPACE` are `42601` | jed has no storage parameters, access methods, or tablespaces (as for `CREATE TABLE`) |
| The other `ALTER MATERIALIZED VIEW` actions are `0A000` (§9) | jed has none of the objects they change |
| `ALTER VIEW mv RENAME COLUMN …` is `42809`; PostgreSQL renames the column | `ALTER VIEW` names views only (views.md §12) |
| `CREATE MATERIALIZED VIEW IF NOT EXISTS` and the `DROP … CASCADE` of one emit no notice | jed has no notice channel |
| The CLI dump recomputes the rows rather than carrying them | as `pg_dump` does (§10) |
| `EXPLAIN REFRESH MATERIALIZED VIEW` is `42601`; PostgreSQL returns one row, *Utility statements have no plan structure* | jed's `EXPLAIN` takes only statements with a plan (§3.2) |

Deferred follow-ons, none foreclosed:

- materialized views in or over attached databases (with views, views.md §12);
- an incremental `CONCURRENTLY` that applies only the difference, should a host ever need a refresh
  that rewrites fewer pages; it would change no result but the `21000` above.
