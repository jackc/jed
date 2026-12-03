<script>
	import LiveSql from '$lib/components/LiveSql.svelte';

	const seed = `CREATE TABLE sale (
  id     i32 PRIMARY KEY,
  region text NOT NULL,
  amount numeric(9,2) NOT NULL
);
INSERT INTO sale VALUES
  (1, 'north', 120.00),
  (2, 'north',  80.00),
  (3, 'south', 200.00),
  (4, 'west',   45.50);
CREATE MATERIALIZED VIEW region_totals AS
  SELECT region, count(*) AS sales, sum(amount) AS total
  FROM sale
  GROUP BY region;
CREATE UNIQUE INDEX region_totals_region ON region_totals (region);`;

	const query = `INSERT INTO sale VALUES (5, 'south', 99.99);
SELECT region, sales, total FROM region_totals ORDER BY region;`;

	const refresh = `INSERT INTO sale VALUES (5, 'south', 99.99);
REFRESH MATERIALIZED VIEW region_totals;
SELECT region, sales, total FROM region_totals ORDER BY region;`;

	const noData = `REFRESH MATERIALIZED VIEW region_totals WITH NO DATA;
SELECT name, populated FROM jed_matviews;`;

	const explainSeed = `CREATE TABLE reading (id i32 PRIMARY KEY, sensor i32 NOT NULL, value i32 NOT NULL);
INSERT INTO reading SELECT n, n % 500, n % 97 FROM generate_series(1, 5000) AS n;
CREATE MATERIALIZED VIEW sensor_peak AS
  SELECT sensor, max(value) AS peak FROM reading GROUP BY sensor;
CREATE UNIQUE INDEX sensor_peak_sensor ON sensor_peak (sensor);`;

	const explain = `EXPLAIN SELECT peak FROM sensor_peak WHERE sensor = 42;`;
</script>

<svelte:head>
	<title>Materialized views — jed</title>
	<meta name="description" content="CREATE, REFRESH, ALTER, and DROP MATERIALIZED VIEW in jed — a query's result stored as a table, recomputed on demand, with indexes, statistics, dependency tracking, and PostgreSQL's REFRESH … CONCURRENTLY rules." />
</svelte:head>

# Materialized views

A **materialized view** stores the result of a query. Where a [view](../views/) runs its query each
time it is read, a materialized view runs it once and keeps the rows, like a table. The rows stay as
they are until you refresh the view:

```sql
CREATE MATERIALIZED VIEW region_totals AS
  SELECT region, count(*) AS sales, sum(amount) AS total
  FROM sale
  GROUP BY region;

REFRESH MATERIALIZED VIEW region_totals;
```

The panel below adds a sale and then reads the view. The new sale is not counted yet, because the
view still holds the rows from when it was created:

<LiveSql demo="query" {seed} {query} rows={3} />

A refresh runs the query again and replaces the stored rows:

<LiveSql demo="refresh" {seed} query={refresh} rows={3} />

Things to try in the panels above:

- Write to it — `DELETE FROM region_totals;` &rarr; error `42809`
- Drop a table it reads — `DROP TABLE sale;` &rarr; error `2BP01`
- Refresh it while readers keep working — `REFRESH MATERIALIZED VIEW CONCURRENTLY region_totals;`
- See its columns — `SELECT name, type FROM jed_columns WHERE table_name = 'region_totals' ORDER BY ordinal;`

## Creating one

```sql
CREATE MATERIALIZED VIEW [IF NOT EXISTS] name [(column, …)] AS query
  [WITH [NO] DATA]
```

The query follows a view's rules: anything a subquery in `FROM` accepts, no parameters (`$1` is
`42P02`) and no data-modifying `WITH` (`0A000`). `*` is expanded when the view is created, and the
optional column list renames the leading columns. The columns get the types the query produces,
exactly as `CREATE TABLE … AS` would give them, lengths and precisions included.

`WITH DATA`, the default, runs the query and stores its rows. `WITH NO DATA` only creates the view;
it holds no rows until its first refresh. A taken name is `42P07`, or a silent no-op with
`IF NOT EXISTS`.

A materialized view belongs to the main database. It cannot be temporary or read a temporary table
or view (`0A000`).

## Refreshing

```sql
REFRESH MATERIALIZED VIEW [CONCURRENTLY] name [WITH [NO] DATA]
```

A refresh empties the view and runs its query again, as `INSERT INTO name <query>` would: the same
rows, errors, and cost. If the refresh fails, the view keeps its old rows. `WITH NO DATA` empties the
view and leaves it **unpopulated**.

Reading an unpopulated materialized view is error `55000`, with the hint *Use the REFRESH
MATERIALIZED VIEW command.* That includes reading it through a view, or from the query of another
materialized view that is being refreshed:

<LiveSql demo="noData" {seed} query={noData} rows={1} />

jed decides this from the statement as written, so `SELECT * FROM region_totals WHERE false` is
`55000` too. PostgreSQL skips that scan and returns no rows.

### `CONCURRENTLY`

In PostgreSQL, a plain refresh locks readers out until it finishes, and `CONCURRENTLY` avoids that
by computing the changes separately and applying them under a weaker lock. jed has one writer and
readers never wait for it: a reader keeps seeing the old rows until the refresh commits, then sees
all of the new ones. So in jed every refresh already behaves like a concurrent one.

`CONCURRENTLY` is accepted, and PostgreSQL's conditions for it are checked, so a script that runs
against PostgreSQL runs here and one that fails there fails here:

- the view must be populated (`0A000`);
- it cannot be combined with `WITH NO DATA` (`42601`);
- the view needs a unique index on plain columns, with no `WHERE` clause (`55000`).

Then the ordinary refresh runs. One difference shows: if the new rows include two identical rows,
the unique index reports `23505`, where PostgreSQL reports `21000`.

## Indexes, statistics, and plans

The stored rows are read like a table's rows. You can create indexes on a materialized view (unique,
expression, and partial indexes included), `ANALYZE` it, and the planner uses both. Here a lookup of
one sensor's peak among 500 stored rows uses the unique index instead of computing 5,000 rows'
`max`:

<LiveSql demo="explain" seed={explainSeed} query={explain} rows={3} />

A refresh rebuilds every index along with the rows. A unique index is checked as the rows go in, so a
refresh whose rows repeat a key fails with `23505` and keeps the old rows.

## What a materialized view refuses

It is not a table you write to. `INSERT`, `UPDATE`, `DELETE`, `MERGE`, `INSERT … ON CONFLICT`, and a
data-modifying `WITH` that targets it are `42809` (*cannot change materialized view*), and it is never
updatable through a view over it. A foreign key cannot reference it (`42809`). `DROP TABLE` or
`DROP VIEW` on it is `42809`, with a hint to use `DROP MATERIALIZED VIEW`.

## Changing and dropping one

```sql
ALTER MATERIALIZED VIEW [IF EXISTS] name RENAME TO new_name
ALTER MATERIALIZED VIEW [IF EXISTS] name RENAME [COLUMN] column TO new_column
DROP MATERIALIZED VIEW [IF EXISTS] name [, …] [RESTRICT | CASCADE]
```

Renames rewrite the views that read it, as they do for a table. A view or materialized view that
reads it blocks `DROP` (`2BP01`) unless you write `CASCADE`, and it blocks dropping the tables and
columns its own query reads in the same way. The other `ALTER MATERIALIZED VIEW` forms
(`SET SCHEMA`, `OWNER TO`, storage parameters) change things jed does not have, so they are
`0A000`.

All of these statements are transactional and roll back with their transaction.

## Privileges

Creating a materialized view needs `allow_ddl`, `SELECT` on every table and view its query reads,
and `EXECUTE` on the functions it calls, even `WITH NO DATA`. Reading it needs `SELECT` on the
materialized view alone. A refresh needs `allow_ddl` and `EXECUTE` on the query's functions, but not
`SELECT` on what the query reads: that was checked when the view was created. See
[Authorization](../../api/authorization/).

## Introspection and dumps

`jed_matviews` lists each materialized view with its `name`, stored `definition`, `columns`, and
whether it is `populated`. Materialized views are not listed in `jed_tables` or `jed_views`. Their
columns are in `jed_columns`, their indexes in `jed_indexes`, and their statistics in
`jed_statistics`. See [Introspection](../introspection/).

The CLI's `--dump` writes each materialized view as `CREATE MATERIALIZED VIEW … WITH NO DATA` plus
its indexes, then refreshes the populated ones at the end, as `pg_dump` does. The stored rows are not
dumped, so a restored view is computed from the restored tables.

## Not supported yet

- Materialized views in an attached database, or whose query reads an attached database (`0A000`).
- `WITH (storage_parameter …)`, `USING`, and `TABLESPACE` (`42601`): jed has none of these.
