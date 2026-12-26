<script>
	import LiveSql from '$lib/components/LiveSql.svelte';

	const grouped = `SELECT p.project_name, count(*) items, max(i.priority) AS highest
FROM projects p JOIN issues i ON i.project_id = p.id
WHERE i.status = 1
GROUP BY p.id, p.project_name
ORDER BY items DESC, p.id;`;

	const aggOrder = `SELECT project_id, jsonb_agg(id ORDER BY priority DESC, id) AS by_priority
FROM issues
WHERE status = 1
GROUP BY project_id
ORDER BY project_id;`;

	const distinctOn = `SELECT DISTINCT ON (project_id) project_id, title, priority
FROM issues
WHERE status = 1
ORDER BY project_id, priority DESC, id
LIMIT 2;`;

	const filtered = `SELECT id, title, priority
FROM issues
WHERE project_id = 2 AND status = 1
ORDER BY priority DESC, id;`;

	const cte = `WITH backlog AS (
  SELECT id, title, priority FROM issues WHERE status = 1
)
SELECT title, priority FROM backlog ORDER BY priority DESC, id;`;

	const dmlKey = `WITH queue AS (SELECT id, priority FROM issues)
UPDATE issues
SET priority = (SELECT priority FROM queue WHERE id = 14)
WHERE id = 1
RETURNING title, priority;`;

	const assign = `WITH assigned AS (
  INSERT INTO assignments (issue_id, person_id)
  SELECT 1, 17 WHERE NOT EXISTS (
    SELECT 1 FROM assignments WHERE issue_id = 1 AND person_id = 17
  )
  RETURNING issue_id, person_id
)
SELECT i.title, p.display_name AS assignee
FROM assigned a
JOIN issues i ON i.id = a.issue_id
JOIN people p ON p.id = a.person_id;`;

	const recursive = `WITH RECURSIVE series(n) AS (
  SELECT 1
  UNION ALL
  SELECT n + 1 FROM series WHERE n < 5
)
SELECT n FROM series ORDER BY n;`;

	const graphSeed = `INSERT INTO dependencies VALUES (1, 3);`;

	const searchCycle = `WITH RECURSIVE walk(node) AS (
  SELECT 4::bigint
  UNION ALL
  SELECT d.blocker_id FROM dependencies d JOIN walk ON d.issue_id = walk.node
) SEARCH DEPTH FIRST BY node SET ord
  CYCLE node SET is_cycle USING path
SELECT node, is_cycle, path FROM walk ORDER BY ord;`;

	const nestedWith = `WITH backlog AS (
  SELECT project_id, priority FROM issues WHERE status = 1
)
SELECT project_id, lowest, above_min
FROM (
  WITH per_project AS (
    SELECT project_id, min(priority) AS lowest FROM backlog GROUP BY project_id
  )
  SELECT project_id, lowest,
         lowest - (SELECT min(priority) FROM backlog) AS above_min
  FROM per_project
) AS s
ORDER BY project_id;`;

	const dataModifying = `WITH escalated AS (
  UPDATE issues SET priority = priority + 1
  WHERE project_id = 2 AND status = 1 AND priority < 3
  RETURNING id, title, priority
)
SELECT title, priority FROM escalated ORDER BY priority DESC, id;`;

	const derived = `SELECT project_id, top
FROM (SELECT project_id, max(priority) AS top FROM issues GROUP BY project_id) AS d
WHERE top > 1
ORDER BY project_id;`;

	const valuesBody = `SELECT label, qty * 2 AS doubled
FROM (VALUES ('a', 1), ('b', 2), ('c', 3)) AS v (label, qty)
ORDER BY label;`;

	const valuesLimited = `SELECT label
FROM (VALUES ('a', 3), ('b', 1), ('c', 2) ORDER BY column2 LIMIT 2) AS v (label, qty);`;

	const valuesQuery = `SELECT id, title FROM issues WHERE project_id = 2 AND status = 1
UNION ALL
VALUES (21, 'Review pull request'), (22, 'Write tests')
ORDER BY id;`;

	const setOps = `(SELECT id, title FROM issues WHERE project_id = 1 ORDER BY updated DESC, id LIMIT 1)
UNION ALL
(SELECT id, title FROM issues WHERE project_id = 2 ORDER BY updated DESC, id LIMIT 1)
ORDER BY id;`;

	const parenthesized = `SELECT p.project_name, i.title, u.display_name
FROM projects AS p
LEFT JOIN (issues AS i JOIN people AS u ON u.id = i.author_id)
  ON i.project_id = p.id
WHERE p.id >= 5
ORDER BY p.id, i.id;`;

	const lateral = `SELECT p.project_name, top.title, top.priority
FROM projects AS p
CROSS JOIN LATERAL (
  SELECT title, priority FROM issues
  WHERE project_id = p.id AND status = 1
  ORDER BY priority DESC, id LIMIT 1
) AS top
ORDER BY p.id;`;

	const lateralKey = `SELECT p.project_name, i.title
FROM projects AS p
LEFT JOIN LATERAL (
  SELECT id, title FROM issues WHERE project_id = p.id
) AS i ON i.id = 1
WHERE p.id <= 2
ORDER BY p.id;`;

	const conditional = `SELECT title,
       CASE WHEN priority >= 2 THEN 'urgent' ELSE 'normal' END AS tier,
       coalesce(u.display_name, 'Unassigned') AS assignee,
       least(priority, 2) AS capped
FROM issues i LEFT JOIN assignments a ON a.issue_id = i.id
LEFT JOIN people u ON u.id = a.person_id
WHERE i.status = 1
ORDER BY i.id, u.id;`;

	const scalarFrom = `SELECT project_name, normalized, lag(normalized) OVER (ORDER BY id) AS previous
FROM projects CROSS JOIN lower(projects.project_name) AS normalized
ORDER BY id;`;

	const unnestExample = `SELECT colors.tag
FROM unnest(ARRAY['red', 'green', 'blue']) AS colors(tag)
ORDER BY colors.tag;`;

	const issueIds = `SELECT p.project_name,
       ARRAY(SELECT i.id FROM issues AS i
             WHERE i.project_id = p.id ORDER BY i.id) AS issue_ids
FROM projects AS p
ORDER BY p.id;`;

	const containmentExample = `SELECT ARRAY[1, 2, 3] @> ARRAY[2]   AS contains,
       ARRAY[2]       <@ ARRAY[1, 2, 3] AS contained_by,
       ARRAY[1, 2]    && ARRAY[2, 3]    AS overlaps;`;

	const quantifiedExample = `SELECT 2 = ANY(ARRAY[1, 2, 3])  AS any_match,
       5 > ALL(ARRAY[1, 2, 3])  AS all_greater,
       9 = ANY(ARRAY[1, 2, 3])  AS no_match;`;

	const quantifiedSubquery = `SELECT title, priority
FROM issues
WHERE priority > ANY(SELECT priority FROM issues WHERE project_id = 2)
ORDER BY priority DESC, id;`;

	const floatPickSeed = `CREATE TABLE estimates (days real PRIMARY KEY, task text);
INSERT INTO estimates VALUES (0.1, 'Review'), (0.5, 'Test');
CREATE TABLE requested (days double precision);
INSERT INTO requested VALUES (0.1), (0.5);`;

	const floatPick = `SELECT task FROM estimates
WHERE days IN (SELECT days FROM requested)
ORDER BY task;`;

	const rowSubquery = `SELECT title, project_id, priority
FROM issues
WHERE (project_id, priority) IN (
  SELECT project_id, max(priority) FROM issues GROUP BY project_id
)
ORDER BY project_id, id;`;

	const variadicExample = `SELECT num_nulls(1, NULL, 3)                AS spread,
       num_nulls(VARIADIC ARRAY[1, NULL, 3]) AS variadic,
       num_nonnulls(1, NULL, 3)              AS non_nulls;`;

	const compositeBuildSeed = `CREATE TYPE addr AS (street text, zip i32);
CREATE TABLE contributor_profiles (id i32 PRIMARY KEY, home addr DEFAULT ROW('Unknown', 0));
INSERT INTO contributor_profiles VALUES (1, ROW(upper('main'), 90000 + 210));
INSERT INTO contributor_profiles (id) VALUES (2);
UPDATE contributor_profiles SET home = ROW((home).street || ' St', (home).zip + 1) WHERE id = 1;`;

	const compositeBuildExample = `SELECT id,
       home,
       home::text                      AS as_text,
       ('(Oak,' || id || ')')::addr    AS parsed,
       ROW(id, 7)::addr                AS cast_row
FROM contributor_profiles
ORDER BY id;`;

	const arrayCompositeSeed = `CREATE TYPE addr AS (street text, zip i32);
CREATE TABLE contributor_profiles (id i32 PRIMARY KEY, places addr[]);
INSERT INTO contributor_profiles VALUES
  (1, ARRAY[ROW('Main', 90210), ROW('Side', 5)]),
  (2, '{"(Oak,)"}');`;

	const arrayCompositeExample = `SELECT id,
       places[1]            AS first,
       (places[1]).street   AS first_street,
       (places[1]).zip      AS first_zip
FROM contributor_profiles
ORDER BY id;`;

	const unnestCompositeExample = `SELECT u          AS place,
       (u).street AS street,
       (u).zip    AS zip
FROM unnest('{"(Main,90210)","(Side,5)"}'::addr[]) AS u
ORDER BY u;`;

	const arrayCompositeFnExample = `SELECT id,
       cardinality(places)            AS n,
       '(Side,5)'::addr = ANY(places) AS has_side
FROM contributor_profiles
ORDER BY id;`;

	const compositeArrayFieldSeed = `CREATE TYPE trend AS (name text, pts i32[]);
CREATE TABLE project_trends (id i32 PRIMARY KEY, p trend);
INSERT INTO project_trends VALUES
  (1, ROW('a', ARRAY[10, 20, 30])),
  (2, ROW('b', ARRAY[5]));`;

	const compositeArrayFieldExample = `SELECT id,
       p,
       (p).pts      AS points,
       (p).pts[1]   AS first_point
FROM project_trends
ORDER BY p;`;

	const dateSeed = `CREATE TABLE project_events (id i32 PRIMARY KEY, name text, on_day date);
INSERT INTO project_events VALUES
  (1, 'launch',  '2024-01-15'),
  (2, 'review',  '2023-11-02'),
  (3, 'kickoff', '2024-06-15'),
  (4, 'someday', 'infinity');`;

	const dateExample = `SELECT name, on_day
FROM project_events
WHERE on_day < DATE '2024-03-01'
ORDER BY on_day;`;
</script>

<svelte:head>
	<title>Querying — jed</title>
	<meta name="description" content="SELECT, WHERE, ORDER BY, GROUP BY and aggregates in jed — run against a live database." />
</svelte:head>

# Querying

`SELECT` supports the usual shape: `WHERE`, `ORDER BY`, `LIMIT` / `OFFSET`, `DISTINCT` and
`DISTINCT ON`, joins,
`GROUP BY` with `HAVING`, set operations, subqueries, and `WITH` (common table expressions).
An `ORDER BY` key is a **general expression** (`ORDER BY a + b`, `ORDER BY abs(x)`, `ORDER BY sum(x)`
in a grouped query — a column name is its simplest form), an **output-column alias / name**
(`SELECT a + b AS s … ORDER BY s` sorts by the aliased value — a bare name binds an output column
before an input column, matching PostgreSQL), or an **output-column position** (`ORDER BY 1` sorts by
the first select-list item), each with optional `ASC` / `DESC` and `NULLS FIRST` / `NULLS LAST`.
A `LIMIT` / `OFFSET` count is an integer literal or a bound parameter (`LIMIT $1 OFFSET $2`); a
NULL count means no limit / no offset, and a negative one is an error (`2201W` / `2201X`), as in
PostgreSQL.

With a simple scan inside a derived table or a single-use inline CTE, an outer
`LIMIT` can stop the scan as soon as enough rows pass the outer filter.
Expressions on later rows may never run, so errors such as division by zero
on those rows may never surface. A blocking sort can still require all rows.
Use an outer `ORDER BY` when it matters which rows you get.

A `count`, `sum`, `avg`, `min` or `max` can also consume a simple
derived table or single-use inline CTE as it runs. An inner `LIMIT` restricts
the rows included in the aggregate. An outer `LIMIT` applies to the result.
This also works through nested derived tables and single-use inline CTEs.
Each stage filters its input before applying its own `OFFSET` and `LIMIT`.
When one stage reaches its limit, the scan stops even if the next stage
rejects the last row. A single reader can also stop a simple `MATERIALIZED` scan early.
With a simple `GROUP BY`, jed can keep just the groups while scanning and
spill them if necessary. An error in a grouping key or aggregate expression
can surface before an error on a later input row.

Aggregates use PostgreSQL-style widening
(for example, `sum` over `numeric` returns `numeric`, exact), and accept a leading `DISTINCT`
(`count(DISTINCT x)`) and a trailing `FILTER (WHERE …)` (`count(*) FILTER (WHERE x > 0)`).
Beyond `count`, `sum`, `avg`, `min`, and `max`, the aggregates include `bool_and`, `bool_or`,
`every`, `bit_and`, `bit_or`, `bit_xor`, `array_agg` (`array_agg(title ORDER BY priority)`), `string_agg`
(`string_agg(name, ', ' ORDER BY name)`), and the statistical `var_pop`, `var_samp`, `variance`,
`stddev_pop`, `stddev_samp`, `stddev`, `covar_pop`, `covar_samp`, `corr`, and `regr_count`,
`regr_avgx`, `regr_avgy`, `regr_sxx`, `regr_syy`, `regr_sxy`, `regr_slope`, `regr_intercept`, and
`regr_r2`. As in PostgreSQL, the variance and standard-deviation aggregates are exact over integers
and `numeric` (a `numeric` result) and use `double precision` over floats, and the two-argument ones
take `double precision`, an integer or `numeric` argument converted to it, and return `double precision`.
An aggregate's argument list may end in its own `ORDER BY` — the order it folds its input in — which
is what fixes the element order of `jsonb_agg` / `json_agg` and the last-wins key of
`jsonb_object_agg` (`jsonb_agg(title ORDER BY priority DESC)`, `jsonb_object_agg(k, v ORDER BY ts)`).
`GROUP BY` also takes `GROUPING SETS`, `ROLLUP`, and `CUBE` to compute several groupings at once,
with the `GROUPING(col)` function to tell subtotal rows apart, and groups by an output column,
a select-list position (`GROUP BY 1`), or any expression (`GROUP BY a + b`), not just a column.
Inside a subquery a grouping key may even reference the enclosing query (`GROUP BY o.region`), which,
as in PostgreSQL, is a constant for each outer row.
The ordered-set aggregates `mode`, `percentile_cont`, and `percentile_disc` are written with a
`WITHIN GROUP (ORDER BY …)` clause (for example, `percentile_cont(0.5) WITHIN GROUP (ORDER BY x)`
for the median), and the hypothetical-set aggregates `rank`, `dense_rank`, `percent_rank`, and
`cume_dist` take a hypothetical row the same way (`rank(50) WITHIN GROUP (ORDER BY score)`).
An ordinary aggregate such as `count(*)` rejects `WITHIN GROUP (ORDER BY priority)` with `42809`.
The percentile functions also accept an array of fractions and return an array with the same
dimensions and lower bounds, with one percentile per element and NULLs preserved.
`FILTER (WHERE …)` and these aggregate forms also compose with window functions (`OVER`).

A select-list (or `RETURNING`) item names its output column with `AS` (`count(*) AS items`) or, as
in PostgreSQL, without it (`count(*) items`, `id "Id"`). Without `AS`, the label may be any word
except the 39 that can continue a query or an expression in PostgreSQL — such as `from`, `where`,
`order`, `limit`, `union`, `over`, `filter`, `year`, `day`, and `with`. Those need `AS` or
quotes (`1 AS year`, `1 "year"`); the full list is in
[grammar.md §8](https://github.com/jackc/jed/blob/master/spec/design/grammar.md).

Count open issues and find the highest priority in each active project. The
[issue tracker](../../sample-database/) uses `status = 1` for open issues. Project 2 has the
largest backlog. To see which issues contribute to that count, try the filter below.

<LiveSql demo="grouped" query={grouped} rows={6} />

Collect open issue IDs for each project, highest priority first. Ties use the lower ID first.

<LiveSql demo="aggOrder" query={aggOrder} rows={3} />

`AND` and `OR` evaluate their operands **left to right and stop early**: a `FALSE` left operand
decides `AND` and a `TRUE` one decides `OR`, so the right operand is never evaluated. A guard
written first therefore protects what follows it — `WHERE qty <> 0 AND total / qty > 5` never
divides by zero. In a `WHERE`, `ON`, or `HAVING`, a `NULL` condition also stops the `AND` chain,
since the row can no longer qualify; elsewhere (the select list, `CASE`, `CHECK`) a `NULL` left
operand decides neither, so the right operand still runs.

Like PostgreSQL, a `WHERE`, `ON`, or `HAVING` first sorts its top-level `AND` conditions cheapest
first (by how many operators each evaluates; equal ones keep their written order), so the guard also
works written second: `WHERE total / qty > 5 AND qty <> 0` checks `qty <> 0` first. Every other
`AND` and `OR` runs exactly as written.

Filtering and ordering — edit the `WHERE` and `ORDER BY` and re-run:

<LiveSql demo="filtered" query={filtered} rows={6} />

## One row per group (`DISTINCT ON`)

`SELECT DISTINCT ON (keys) …` keeps one row for each distinct value of its keys: the first row of
each group in `ORDER BY` order. Here each project contributes its highest-priority open issue.
The limit keeps the first two projects.

<LiveSql demo="distinctOn" query={distinctOn} rows={2} />

The keys are written like `ORDER BY` keys (a column, an output name, a position, or an expression)
and need not be in the select list. As in PostgreSQL, they must match the leading `ORDER BY` keys;
with no `ORDER BY`, the rows are sorted by the keys. `LIMIT` and `OFFSET` apply to the rows that
remain, and window functions see every row. When the `ORDER BY` leaves a tie inside a group, jed
keeps the first row by primary key, where PostgreSQL's choice is unspecified. Only the rows that are
kept evaluate the select list.

When a primary key or index supplies the sort order, jed skips the sort and drops duplicates as
rows arrive. With a `LIMIT`, jed can choose an index just for its order, even without a `WHERE`
clause. It stops after finding enough distinct groups to cover the offset and limit.

Over a `DISTINCT ON` subquery, CTE or view, an outer `WHERE` condition that reads only
its key columns filters before the duplicates are dropped, so it can use the table's keys and
indexes, as in PostgreSQL. A condition on any other column still filters the kept rows.

## Window functions and named windows

A window function (`row_number`, `rank`, `dense_rank`, `percent_rank`, `cume_dist`, `ntile`, `lag`,
`lead`, `first_value`, `last_value`, `nth_value`, or any aggregate) with an `OVER` clause computes a
value for each row from a set of related rows, without collapsing them. A `WINDOW` clause (after
`HAVING`, before `ORDER BY`) names window definitions so several functions can share one, and a
definition may extend an earlier one:

```sql
SELECT id, project_id,
       rank() OVER w                                 AS priority_rank,
       count(*) OVER (w ROWS UNBOUNDED PRECEDING)    AS running_count,
       lag(priority) OVER w                          AS previous_priority
FROM issues
WINDOW w AS (PARTITION BY project_id ORDER BY priority DESC, id)
ORDER BY project_id, priority DESC, id;
```

The rules are PostgreSQL's. `OVER w` copies `w` whole, frame included. `OVER (w …)` and
`WINDOW w2 AS (w …)` extend `w`: they keep its `PARTITION BY`, keep its `ORDER BY` or add one if it
has none, and supply their own frame. Adding a `PARTITION BY`, replacing an existing `ORDER BY`, or
extending a window that has a frame is an error (`42P20`), as is defining a name twice. A name that
is not defined at the same query level is `42704`. Every `WINDOW` entry is checked even when no
`OVER` uses it. Functions whose windows have the same `PARTITION BY` and `ORDER BY` share a single
partition-and-sort pass.

## Set operations (`UNION` / `INTERSECT` / `EXCEPT`)

`UNION`, `INTERSECT`, and `EXCEPT` combine two queries' rows; the bare form removes duplicates and
`ALL` keeps them. `INTERSECT` binds tighter than `UNION` and `EXCEPT`. The output columns take the left
query's names, and each column's type unifies across both sides. A trailing `ORDER BY` / `LIMIT`
applies to the whole result.

Parenthesize an operand to give it its own `ORDER BY` / `LIMIT` / `OFFSET` (or its own `WITH`) or to
override precedence. Here each branch returns the most recently updated issue in one project.

<LiveSql demo="setOps" query={setOps} rows={2} />

As in PostgreSQL, a parenthesized query is the same query as its contents: `(SELECT a FROM t) ORDER BY
b` sorts the inner query, and writing the same clause inside and after the parentheses
(`(SELECT … LIMIT 2) LIMIT 1`) is an error (`42601`).

A set operation can also be the source of an `INSERT`, parenthesized or `WITH`-prefixed forms
included. Each unified column type must be assignable to its target column, and `ON CONFLICT` and
`RETURNING` work as usual — try it in the panel above:

```sql
INSERT INTO labels
  SELECT id + 100, org_id, label_name || '-review' FROM labels WHERE id IN (1, 2)
  UNION ALL
  SELECT 200, 1, 'ready'
RETURNING id, label_name;
```

## Common table expressions (`WITH`)

A `WITH` clause names a query and exposes it to the `FROM` clause like a table. Define one or more —
each is visible to later ones and to the main query:

<LiveSql demo="cte" query={cte} rows={4} />

By default, a CTE referenced once is **inlined**. Multiple readers share a **buffered**
result. `MATERIALIZED` keeps the outer filter above the CTE and runs its body once.
A single reader with a finite `LIMIT` can still stop a simple scan early. For example,
`WITH d AS MATERIALIZED (SELECT id FROM issues ORDER BY id) SELECT id FROM d LIMIT 1`
can stop after reading the first issue. Errors on later rows may never occur. An
inlined CTE is planned where it is used, so the main query's `WHERE` conditions on it are pushed into
its body — `WITH c AS (SELECT * FROM t) SELECT * FROM c WHERE id = 5` looks up `id = 5` by key (see
[EXPLAIN](../explain/)). Add an optional column-rename list (`WITH t (a, b) AS (…)`).

The same rule applies to a single use in a write's source query or subquery. This update
copies issue 14's priority to issue 1. It can look up issue 14 directly in the
`queue` CTE. For a write, a `MATERIALIZED` CTE still computes its full result.

<LiveSql demo="dmlKey" query={dmlKey} rows={1} />

### Data-modifying CTEs

A CTE body or the statement after `WITH` can use `INSERT`, `UPDATE`, `DELETE` or `MERGE`. Its
`RETURNING` rows flow forward like any CTE's, so one statement can write and read its own changes:

<LiveSql demo="dataModifying" query={dataModifying} rows={2} />

Issue 1 has no assignee. Give it to User 17 and join the returned IDs to their names. Run
again to see why the `NOT EXISTS` test matters. The second run inserts no rows. Reset to start
from the original assignments.

<LiveSql demo="assign" query={assign} rows={11} />

You can also create an archive, then move a comment into it atomically.

```sql
CREATE TABLE comment_archive AS SELECT * FROM comments WITH NO DATA;
WITH moved AS (DELETE FROM comments WHERE id = 1 RETURNING *)
INSERT INTO comment_archive SELECT * FROM moved;
```

Every part of the statement reads **one pre-statement snapshot** — of every table it touches,
temporary and attached-database tables included — so the parts cannot see each other's effects on
the target tables, and data crosses only through a CTE's `RETURNING` buffer (`SELECT count(*) FROM
comments` next to the `DELETE` above still sees the rows). The data-modifying parts run once each, in
order, and the whole statement is one all-or-nothing transaction. As in PostgreSQL, foreign keys are
checked once, at the end of the whole statement, against every part's writes: a parent row any part
inserts satisfies a child row any other part inserts, before or after it. Referential actions such
as `ON DELETE CASCADE` run with the part that fires them.

### Recursive CTEs (`WITH RECURSIVE`)

`WITH RECURSIVE` lets a CTE reference **itself**, computing a result by iterating to a fixpoint —
hierarchy walks, graph reachability, generated series. The body is a `UNION`: the left side (the
**non-recursive term**) seeds the result, and the right side (the **recursive term**) is re-evaluated
against the rows the previous step produced until it yields none:

<LiveSql demo="recursive" query={recursive} rows={5} />

`UNION ALL` keeps every row; `UNION` drops rows that duplicate one already produced (which is what
makes a cyclic graph walk terminate). The column types are fixed by the non-recursive term. A
recursion with no stopping condition runs until it hits the statement's
[cost ceiling](../../api/resource-limits/) — set one when running untrusted queries.

As in PostgreSQL, the recursive term may itself be a set operation (`SELECT … FROM tree … UNION
SELECT …`), and the self-reference may sit inside a `FROM` subquery; it may appear only once, and
not inside an expression subquery, on the nullable side of an outer join, or under `INTERSECT ALL`
or `EXCEPT`'s right side (`42P19`). In a `RECURSIVE` list a CTE may read one declared after it;
two CTEs that read each other are mutual recursion, which PostgreSQL does not support either
(`0A000`).

A recursive CTE may end with `SEARCH` and `CYCLE` clauses, as in PostgreSQL. `SEARCH DEPTH FIRST BY
cols SET ord` adds a column whose order is depth-first (`BREADTH FIRST` for breadth-first), and
`CYCLE cols SET is_cycle USING path` adds the path of rows visited and a flag that marks a row
repeating one on its path — a marked row is not expanded, so a walk over a cyclic graph ends. Use
`TO value DEFAULT value` to choose the flag's values instead of `true` / `false`:

Starting at issue 4, follow each blocker. The setup adds a dependency from issue 1 back to
issue 3, so the walk visits issue 3 twice and stops there.

<LiveSql demo="searchCycle" seed={graphSeed} query={searchCycle} rows={5} />

The added columns are anonymous `record` and `record[]` values. They live only in the query: a
`CREATE TABLE … AS` or view column of that type is an error (`42P16`), as in PostgreSQL.

### Nested `WITH`

A `WITH` clause may also prefix any **parenthesized** query — a subquery, a derived table, or another
CTE's body — so you can scope helper CTEs to just the part of the statement that needs them. The
nested CTEs (including `WITH RECURSIVE`) get the full machinery above:

<LiveSql demo="nestedWith" query={nestedWith} rows={2} />

Here `above_min` compares each project's lowest open priority with the overall minimum.
The subquery that finds the overall minimum reads only the outer `backlog` CTE, so jed runs it
once and shares the result across projects.

A nested `WITH` establishes a **child** scope: its CTEs are visible only inside that parenthesized
query, and it inherits CTEs visible in the enclosing statement. An inner CTE with the same name
shadows the outer one after it is declared; its own non-recursive body still sees the outer binding
because a CTE cannot see itself. Data-modifying CTEs stay top-level only,
as in PostgreSQL.

Inside a subquery, a nested CTE's body may reference columns of an *enclosing* query level, like any
correlated subquery: `SELECT o.id, (WITH c AS (SELECT o.x AS v) SELECT v FROM c) FROM o` returns each
row's `x`. It still cannot see the `FROM` of the query its `WITH` belongs to. The subquery then runs
once per outer row, and a materialized CTE is recomputed for each of those runs.
Subqueries that read a local CTE also run again each time they are evaluated.

## Derived tables (`FROM (SELECT …) AS t`)

A `FROM` item can be a parenthesized subquery used as a relation — a **derived table**. It is an
anonymous, always-inlined single-reference CTE: the body runs in place, and you reference its output
columns through the alias. The alias is optional (matching PostgreSQL 18); when present it may carry a
column-rename list (`AS t (a, b)`):

<LiveSql demo="derived" query={derived} rows={4} />

A table or [view](../views/) in `FROM` takes the same column-rename list after its alias:
`FROM projects AS p (pid, org)` exposes the first two columns of `projects` as `p.pid` and `p.org`
(the rest keep their names). As in PostgreSQL, the old names are no longer visible through that
alias, `*` expands under the new names, and a list longer than the table's columns is `42P10`. The
list needs an alias: `FROM projects (pid)` would be a call of a function named `projects`.

By default the body cannot see the other `FROM` relations beside it — mark it `LATERAL` (below) to
correlate it with them. Inside a subquery, though, the body may reference columns of an *enclosing*
query level, like any correlated subquery: `SELECT (SELECT z FROM (SELECT a.x AS z) d) FROM a`.

Each output column keeps its body column's collation, as in PostgreSQL: a `text COLLATE "unicode"`
column selected through a derived table or a CTE still orders and compares by `unicode` outside it.

A collation also flows through text functions and set operations. `ORDER BY btrim(name)` sorts by
`name`'s collation, and a `UNION`, `INTERSECT`, or `EXCEPT` output column takes the collation its
inputs share. Combining two columns with different collations is an error (`42P21`), except under
`UNION ALL`: there the column has no collation, and sorting it needs an explicit
`ORDER BY x COLLATE "…"` (otherwise `42P22`).

Every other text-valued expression carries a collation the same way: a cast to `text`, `CASE`,
`COALESCE`, `GREATEST`/`LEAST`, `min`/`max`, `lag`/`lead`/`first_value`, `mode`, and a scalar
subquery all keep their inputs' collation. `min(name)` and `max(name)` also compare by it, and
`name < ANY (SELECT …)` compares by `name`'s collation. Sorting or grouping by an expression that
mixes two columns' different collations (`ORDER BY coalesce(a, b)`) is `42P21`; add a `COLLATE` to
pick one.

A `text[]` carries its elements' collation in the same way. A `text[]` column takes a `COLLATE`
clause (`tags text[] COLLATE "unicode"`) or the database default, and `ORDER BY tags`, `tags < …`,
`min(tags)`, and a primary key or index over it order the elements by that collation. `ARRAY[name]`,
`tags[1]`, `array_append(tags, …)`, and `unnest(tags)` keep it, and `name < ANY (tags)` combines
`name`'s collation with the array's.

## `VALUES` lists in `FROM` (`FROM (VALUES …) AS v(x)`)

A derived table's body may also be a `VALUES` list — a literal table of rows you write inline,
without a base table. The columns default to `column1`, `column2`, … (overridable by the alias's
column-rename list), and each column's type unifies across the rows the way `UNION` does. Each value
is a general constant expression (`qty * 2` below):

<LiveSql demo="valuesBody" query={valuesBody} rows={3} />

A trailing `ORDER BY` / `LIMIT` / `OFFSET` inside the parentheses sorts and windows the rows before
the outer query sees them. Its keys name the `VALUES` columns `column1`, `column2`, … (or a position),
not the alias's renamed columns:

<LiveSql demo="valuesLimited" query={valuesLimited} rows={2} />

A `VALUES` list is also a query on its own, wherever a `SELECT` can go: a whole statement (`VALUES
(1, 'one'), (2, 'two') ORDER BY column2`), an operand of `UNION` / `INTERSECT` / `EXCEPT`, a `WITH`
or view body, or a subquery (`x IN (VALUES (1), (3))`). Its columns are again `column1`, `column2`,
…, and a column of only strings or only `NULL`s is `text`, so `SELECT 1 UNION VALUES (NULL)` is a
type error (`42804`) where `SELECT 1 UNION SELECT NULL` is not — as in PostgreSQL:

<LiveSql demo="valuesQuery" query={valuesQuery} rows={4} />

As an `INSERT` source, a `VALUES` list on its own (even parenthesized) is the `INSERT`'s own row list,
whose slots may be `DEFAULT`. Followed by a set operator or a trailing `ORDER BY` / `LIMIT`, it becomes
a query instead — `INSERT INTO t VALUES (1, 'a') UNION ALL SELECT id, name FROM u` — where `DEFAULT`
is an error (`42601`).

## `LATERAL` joins

A `LATERAL` `FROM` item may reference columns of the `FROM` relations that appear **before** it — a
dependent join re-evaluated once per left-hand row. It is the idiomatic way to express
**top-N-per-group**. Find the highest-priority open issue per project.

<LiveSql demo="lateral" query={lateral} rows={2} />

Reach it through explicit join syntax — `CROSS JOIN LATERAL`, `JOIN LATERAL … ON …`, or `LEFT JOIN
LATERAL … ON …` (a `LEFT JOIN` keeps a left row even when the lateral side produces no rows) — or
through a **comma**: `FROM t, LATERAL (…)` is the same as `t CROSS JOIN LATERAL (…)`. A
sub-`SELECT` or `VALUES` body is lateral only with the keyword; a **table function** (`generate_series`,
`unnest`) is *implicitly* lateral, so `… CROSS JOIN unnest(t.tags)` correlates with or without it.

When a condition reads only a lateral subquery's own columns, jed can apply it inside that
subquery for each left row. Here the `ON` condition allows a key lookup on issue 1 for each
project. Project 1 still appears with a null title because this is a left join. A
`LIMIT` inside the subquery keeps the condition outside, so the limit applies first.

<LiveSql demo="lateralKey" query={lateralKey} rows={2} />

On the right side of a `RIGHT` or `FULL` join, a lateral item may not reference that join's left side
(`42P10`, as in PostgreSQL) — those rows must be kept whole, not re-evaluated per left row. It may
still reference tables **outside** the join: an earlier comma item (`FROM a, b RIGHT JOIN LATERAL
(SELECT a.x) s ON …`), or an outer query from inside a subquery.

A comma in `FROM` is an implicit `CROSS JOIN` generally — `FROM a, b` is `a CROSS JOIN b`. The comma
binds looser than `JOIN`, so each comma-separated item is its own join group: a join's `ON` may
reference only relations inside its own group (`FROM a, b JOIN c ON a.x = c.x` is an error), matching
PostgreSQL. A `RIGHT` or `FULL` join therefore applies within its group: in `FROM a, b RIGHT JOIN c ON
…` every unmatched `c` row is kept once per row of `a`.

To select all columns of **one** relation in a join, use a qualified star `t.*` — the per-table
counterpart of `*`. Like bare `*`, it can be mixed with other items: `SELECT a.*, b.label FROM a
JOIN b ON …` expands all of `a`'s columns followed by `b.label`.

`JOIN ... USING (col, …)` is an equi-join on the named columns that **merges** each into a single
output column — `a JOIN b USING (k)` joins on `a.k = b.k` and the result carries one `k` (listed
first, before the other columns; in a chain of joins each join's merged columns lead its own output,
so the last join's come first, as in PostgreSQL). A bare `k` then refers to the merged column; `a.k` and `b.k` still
reach each side. It works with `LEFT`/`RIGHT` joins and multi-column lists; `FULL JOIN ... USING` is
not yet supported.

`NATURAL JOIN` is the shorthand: `a NATURAL JOIN b` joins on **every column the two tables share by
name** (merging each, like `USING`). With no shared column it is a `CROSS JOIN`. It composes with
`LEFT`/`RIGHT` (`a NATURAL LEFT JOIN b`); `NATURAL FULL JOIN` is not yet supported.

## Parenthesized joins (`FROM (a JOIN b ON …)`)

Parentheses group joins into a single `FROM` item and so set the join tree. For projects 5–7,
the inner join matches each issue with its author. The left join keeps Project 7 even though it
has no issues.

<LiveSql demo="parenthesized" query={parenthesized} rows={4} />

Without an alias the inner tables' names stay visible (`i.project_id`, `u.display_name`, `u.*`) and must not
repeat another `FROM` name. With an alias, `(a JOIN b ON …) AS g` behaves like the derived table
`(SELECT * FROM a JOIN b ON …) AS g`: you reference its columns through `g` (an optional column list
`AS g (x, y)` renames them), and the inner names are hidden. The join's `ON` clauses see only its own
tables, and it must contain at least one join — `FROM (a)` is an error. A `LATERAL` item or table
function inside the parentheses also sees the tables to the group's **left**, aliased or not, as in
PostgreSQL: in `FROM a JOIN (b JOIN LATERAL (SELECT a.x + b.y AS v) s ON true) ON true` the group is
re-evaluated for each row of `a`. As with any `LATERAL` reference, the group may not be the right side
of a `RIGHT` or `FULL` join to the table it references (`42P10`); a `RIGHT JOIN LATERAL` *inside* the
group may reference a table to the group's left.

## Conditional expressions (`CASE`, `COALESCE`, `GREATEST`/`LEAST`, `NULLIF`)

`CASE` is the SQL conditional: the searched form `CASE WHEN cond THEN r … [ELSE e] END` returns
the first `WHEN` whose condition is true (an unmatched `CASE` with no `ELSE` is `NULL`), and the
simple form `CASE x WHEN v THEN r … END` compares an operand for equality per branch.
`COALESCE(a, b, …)` returns its first non-`NULL` argument, or `NULL` when all are — the usual
way to substitute a default (`coalesce(u.display_name, 'Unassigned')`) or make an empty aggregate count as zero
(`coalesce(sum(x), 0)`). `CASE` and `COALESCE` both evaluate lazily, left to right, exactly as far
as needed — a `1/0` in an unreached branch or argument never runs — and the branch/argument types
must unify to one common type (numerics promote, an integer or `numeric` with a float is the float,
`f32` with `f64` is `f64`, and identical types of any kind — `jsonb`, ranges, arrays, composites —
always unify; mixing, say, an integer and a text branch is an error). A bare string literal takes its type from the other branches, as in PostgreSQL,
when that type is a date/time type, `interval`, `uuid`, `bytea`, a JSON type, an enum, an array or a
range — `coalesce(due_date, '2025-01-01')` is a `date`, `ARRAY['…'::uuid, '…']` a `uuid[]` — but
never a number or a boolean (`coalesce(n, '0')` is still `42804`). `UNION`/`INTERSECT`/`EXCEPT` and
`VALUES` columns unify by the same rule; the
deduplicating set operations (all but `UNION ALL`) also need an equality operator, so they reject a
`json` or `jsonpath` column — use `jsonb`, or `UNION ALL`.

`GREATEST(a, b, …)` / `LEAST(a, b, …)` are the variadic maximum / minimum — handy to clamp a value
(`least(priority, 2)`) or take a row-wise max across columns. `NULL` arguments are **ignored**
(the result is `NULL` only when every argument is `NULL`), and they share `COALESCE`'s type
unification. Unlike `CASE`/`COALESCE` they are **eager** — every argument is evaluated, so
`greatest(1, 1/0)` does divide by zero:

<LiveSql demo="conditional" query={conditional} rows={4} />

`NULLIF(a, b)` is the inverse of `COALESCE`: it returns `NULL` when `a = b`, and `a` otherwise — the
usual guard against dividing by zero (`total / nullif(n, 0)` is `NULL`, not an error, when `n` is
0) or for treating a placeholder as missing (`nullif(trim(name), '')`). A `NULL` on either side never
matches, so `nullif(a, NULL)` is `a`. The two operands are compared like `a = b`, so they must be
comparable, and the result has `a`'s type — except that an integer compared with a `decimal` gives a
`decimal`, as in PostgreSQL. Like `GREATEST`/`LEAST` it is eager: both operands are always
evaluated.

## Functions in `FROM`

A scalar function supplies one row with one column, even when the result is `NULL`.
`SELECT * FROM pi()` names the column `pi`. A table alias renames it. When a call reads an
earlier table, jed evaluates it for each row of that table.

<LiveSql demo="scalarFrom" query={scalarFrom} rows={4} />

Here `lag` reads the previous row's normalized name. Try removing `OVER (ORDER BY id)`.
`lag(normalized)` needs that clause (`42809`), while `lag()` has too few arguments (`42883`).
Applying `OVER` to a scalar function such as `lower` gives `42809`.

A `FROM` item can be a set-returning function — a computed row source instead of a stored table.
`generate_series(start, stop[, step])` yields an integer series, or a `decimal` series when any
argument is a `decimal` (`generate_series(0, 1, 0.25)` → `0, 0.25, 0.50, 0.75, 1.00`, exact, as in
PostgreSQL). Over `timestamp` or `timestamptz` it takes an `interval` step:
`generate_series(timestamp '2024-01-01', '2024-06-01', '1 month')`. `unnest(anyarray)` expands an array
into one row per element (a multidimensional array flattens, a `NULL` element becomes a `NULL` row,
and a `NULL` or empty array yields no rows). The produced relation has one column, named after the
function or its alias by default — except that a function with a named output parameter keeps that
name, so `jsonb_array_elements(doc) AS e` exposes `e.value`, as in PostgreSQL. The alias alone also
reads that one column, so `SELECT e FROM jsonb_array_elements(doc) AS e` works too. Add a
column-alias list when the output deserves a clearer name:
`unnest(tags) AS expanded(tag)` exposes `expanded.tag`. Multi-column table functions accept the same
left-to-right renaming, and a shorter list leaves the remaining output names unchanged. The relation
composes with `WHERE` / `ORDER BY` / `LIMIT` / joins like any other:

<LiveSql demo="unnestExample" query={unnestExample} rows={6} />

<span id="arrays-from-a-subquery"></span>

## Arrays from a subquery

`ARRAY(SELECT …)` collects a single column into an array, keeping duplicates and `NULL` elements.
Put `ORDER BY` inside the subquery to control element order. Here each project gets an array of
issue IDs. Project 7 has no issues, so its array is empty.

<LiveSql demo="issueIds" query={issueIds} rows={3} />

If the column itself contains arrays, the result has one extra dimension. Each input array must
be nonempty, have the same dimensions and lower bounds, and be a non-`NULL` value.

## Array containment and overlap

The `@>` (contains), `<@` (contained by), and `&&` (overlaps) operators compare two arrays as sets:
`a @> b` is true when every element of `b` appears in `a`, `a && b` when they share at least one
element. Matching is strict — a `NULL` element matches nothing, including another `NULL` — and a
`NULL` whole array yields `NULL`:

<LiveSql demo="containmentExample" query={containmentExample} rows={2} />

## Operator tokens and precedence

Operators are read the way PostgreSQL reads them. Any run of the characters
``~ ! @ # ^ & | ` ? + - * / % < > =`` is **one** operator, cut before a `--` or `/*` comment
inside it; a trailing `+` or `-` is split off only when the run holds none of ``~ ! @ # ^ & | ` ? %``.
So `1*-1` is `1 * -1` and `1<>-1` is `1 <> -1`, but `'a'||-1` is the operator `||-`, `5%-2` is
`%-`, and `a->>='x'` is `->>=` — each "operator does not exist" (`42883`), exactly as in
PostgreSQL. Put a space between two operators to keep them apart: `a ->> 'k' = 'x'`.

From loosest to tightest: `OR`, `AND`, `NOT`, the comparisons (`=`, `<>`/`!=`, `<`, `>`, `<=`,
`>=`, `LIKE`, `~`, `BETWEEN`, `IN`, `IS`), then every other operator (`||`, `@>`, `<@`, `&&`, the
integer bitwise operators `&`, `|`, `#`, `<<`, `>>` and prefix `~`, the JSON and range operators, and any operator a host registers under a new symbol, such as `<->`),
then `+` `-`, then `*` `/` `%`, then `^`, then `AT TIME ZONE`, unary `-`, and `::`. jed has no
built-in `^`; like PostgreSQL it ranks the symbol tighter than `*` and gives it no prefix form. An operator jed has no
built-in meaning for (`!`, `@`, `<->`, …) parses at the "other operator" rung and is `42883`
unless a host operator (see Host types) is registered for its operand types.

## Quantified comparisons (`ANY` / `ALL`)

A comparison operator followed by `ANY` (or its synonym `SOME`) or `ALL` over an array tests it
against every element. `x = ANY(arr)` is the array spelling of `IN` — true when `x` equals some
element; `x op ALL(arr)` is true when the comparison holds for every element. Both are three-valued,
exactly like `IN`: a `NULL` element (or a `NULL` `x`) makes the result `NULL` when no element settles
it, an empty array makes `ANY` false and `ALL` true, and a `NULL` whole array yields `NULL`:

<LiveSql demo="quantifiedExample" query={quantifiedExample} rows={2} />

The operand may also be a **subquery** — `x op ANY/ALL(SELECT …)`, the subquery spelling of `IN`.
`x = ANY(SELECT …)` is exactly `x IN (SELECT …)`; the other operators generalize it over the
subquery's single column, with the same three-valued fold (and no row-count limit):

<LiveSql demo="quantifiedSubquery" query={quantifiedSubquery} rows={4} />

For `IN` and `= ANY` over a key, jed can use individual index lookups even when the
key and the subquery use different float widths. Only exact matches count. Both `real`
and `double precision` represent `0.5` exactly, but they store different approximations
of `0.1`. The following query returns only the half-day task.

<LiveSql demo="floatPick" seed={floatPickSeed} query={floatPick} rows={3} />

An **uncorrelated** subquery, one that references nothing from the outer query, runs at most once
per statement. A membership subquery that can supply lookup keys runs when its query block opens.
Other independent subqueries run on first use. A skipped one raises no error and adds no cost.
That covers one behind a `CASE`
branch no row takes, one skipped by `AND`, `OR` or `COALESCE`, and one over an empty table. A
**correlated** subquery normally runs again for each outer row that reaches it.

For `WHERE EXISTS` and `WHERE NOT EXISTS` with matching integer or text
columns, jed can instead collect the matching keys once and check each
outer row against that set. With a suitable index, jed can also look
up each outer key and stop at the first match that passes the inner
conditions. A duplicate inner key never adds another
copy of the outer row. A `NULL` in either key cannot match, so an outer
`NULL` passes `NOT EXISTS` for an equality test. See how to recognize
[semi-joins and anti-joins](../explain/#semi-joins-and-anti-joins).

## Row comparisons and row-valued subqueries

A parenthesized list of two or more expressions — `(a, b)`, the same value as `ROW(a, b)` — is a
**row**. Rows compare field by field: `=` needs every field equal, and `<` / `>` are decided by the
first field that differs, so `WHERE (project_id, id) > (2, 3)` is a keyset-pagination predicate.
A `NULL` field makes the comparison `NULL` when it is the field that decides.

A row on the left of a comparison, `IN`, or `ANY` / `ALL` makes the subquery on the right
**row-valued**: it must return exactly as many columns as the row has fields (otherwise `42601`), and
each of its rows is compared as a row. The single-row comparison `(a, b) = (SELECT x, y …)` still
requires at most one row (`21000`); `IN`, `ANY`, and `ALL` take any number:

<LiveSql demo="rowSubquery" query={rowSubquery} rows={4} />

## Variadic functions (`VARIADIC`)

A variadic function takes a variable number of trailing arguments. `num_nulls` and `num_nonnulls`
count the `NULL` / non-`NULL` arguments — either as a spread of values, or, with the `VARIADIC`
keyword, by passing one array whose elements are the arguments. The two forms agree, and the spread
form never returns `NULL` (it counts), while `VARIADIC` over a `NULL` array yields `NULL`:

<LiveSql demo="variadicExample" query={variadicExample} rows={2} />

## Building and casting composite values

A `ROW(…)` constructor — or the bare `(a, b)` form — fills a composite column from any expressions:
in an `INSERT … VALUES` slot, an `UPDATE … SET`, an `ON CONFLICT DO UPDATE SET`, or a column
`DEFAULT`. Each field is converted to its field's type as a value stored in a column of that type
would be, so an integer is range-checked and a decimal rounded to its scale; a nested
`ROW(ROW(…), …)` fills a nested composite field. The field count must match the type
(`42804` otherwise). Casts convert in both directions: `home::text` renders the row text,
`text::addr` parses it at run time, and `ROW(…)::addr` casts each field to its field's type:

<LiveSql demo="compositeBuildExample" seed={compositeBuildSeed} query={compositeBuildExample} rows={2} />

## Arrays of composite types

An array's element type can be a composite type, so a column holds a list of rows: `addr[]` is an
array of `addr`. Build one with the `ARRAY[ROW(…)]` constructor or the `'{…}'::addr[]` text literal,
subscript it to read an element (`places[1]`), and reach into a field with `(places[1]).street`.
Comparison, `ORDER BY`, `DISTINCT`, and `GROUP BY` all work — a `NULL` field inside a composite
element is comparable (so two arrays with matching `NULL` fields are equal and sort together), unlike
a bare row comparison:

<LiveSql demo="arrayCompositeExample" seed={arrayCompositeSeed} query={arrayCompositeExample} rows={2} />

`unnest` expands a composite array into one **composite row** per element — read the whole row
(`u`) or reach into a field (`(u).zip`). An array of *anonymous* rows (`ARRAY[ROW(1, 'a'::text)]`, or
`array_agg(ROW(id, name))`) has no field names to expose, so, as in PostgreSQL, `unnest` over it needs
a column-definition list that names and types its columns:
`SELECT * FROM unnest(ARRAY[ROW(1, 'a'::text), ROW(2, 'b'::text)]) AS u(id i32, name text)`.

<LiveSql demo="unnestCompositeExample" seed={arrayCompositeSeed} query={unnestCompositeExample} rows={2} />

The array functions and operators work over composite elements too — `array_append`, `||`,
`cardinality`, `@>`/`<@`/`&&`, `array_remove`, and `= ANY` / `= ALL` (which compares whole rows,
so a matching `NULL` field still counts as equal):

<LiveSql demo="arrayCompositeFnExample" seed={arrayCompositeSeed} query={arrayCompositeFnExample} rows={2} />

## Composite types with array fields

The nesting works the other way too: a composite type can have an **array-typed field**, so one
row holds a list — `CREATE TYPE trend AS (name text, pts i32[])`. Build a value with `ROW(name,
ARRAY[…])` (or write the field as a text literal, `ROW(name, '{10,20,30}')`), read the whole array
with `(p).pts`, and subscript it with `(p).pts[1]`. Comparison and `ORDER BY` follow the row order
field-by-field, using the array's element-wise order for the array field:

<LiveSql demo="compositeArrayFieldExample" seed={compositeArrayFieldSeed} query={compositeArrayFieldExample} rows={2} />

## Dates

A `date` is a calendar date — year/month/day, no time or zone. Write one as a quoted ISO string
(`'2024-01-15'`) that adapts to the column, or with the `DATE '…'` keyword literal. Dates compare
and sort chronologically, and `infinity` / `-infinity` are first-class values. (A literal carrying
a time keeps only the date part, so `'2024-01-15 09:30:00'` stores `2024-01-15`.)

<LiveSql demo="dateExample" seed={dateSeed} query={dateExample} rows={3} />

## Cost

Cost is shown with every result. Each query accrues a deterministic cost, and a caller can set a
ceiling so an expensive query aborts with `54P01` rather than running away — which is what makes it
safe to run untrusted SQL.

When an `ORDER BY` already matches the order the data is stored in — an ascending prefix of the
table's `PRIMARY KEY` — jed skips the sort and reads rows straight from the table in order. Paired
with a `LIMIT`, this becomes a **top-N**: the scan stops as soon as the window is full, so
`SELECT … ORDER BY <pk> LIMIT 100` over a million-row table reads ~100 rows, not a million. A
collated primary key is stored in its collation's order, so a collated `ORDER BY` is satisfied the
same way, with no in-memory re-sort. (Ordering by a non-key column, or `DESC`, still does a full
sort for now.)

Joins also reuse indexes without statistics: when the right side's primary key, B-tree key, GIN
array predicate, or GiST range/scalar predicate takes its query value from a bare column of an
earlier `FROM` item, jed opens that bound once per left row and residual-checks the complete join
predicate. NULL and empty values keep the same SQL semantics, including LEFT-join NULL extension.
With `ORDER BY` on the outer primary key plus `LIMIT`, these storage-key-ordered inner bounds compose
with the join top-N and later outer rows are never opened after the window fills.
