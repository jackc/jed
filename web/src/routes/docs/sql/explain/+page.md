<script>
	import LiveSql from '$lib/components/LiveSql.svelte';

	const fullScan = `EXPLAIN SELECT title FROM issues ORDER BY title LIMIT 2;`;
	const existence = `EXPLAIN ANALYZE SELECT count(*) FROM issues i
WHERE EXISTS (SELECT 1 FROM comments c WHERE c.issue_id = i.id)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id);`;
	const pkBound = `EXPLAIN SELECT title FROM issues WHERE id = 3;`;
	const ticketSeed = `CREATE TABLE ticket (id i32 PRIMARY KEY, project_id i32 NOT NULL);
INSERT INTO ticket SELECT g, g % 100 FROM generate_series(1, 2000) AS g;
CREATE INDEX ticket_project ON ticket (project_id);`;
	const projectSeed = `${ticketSeed}
CREATE TABLE project (id i32 PRIMARY KEY);
INSERT INTO project SELECT g FROM generate_series(1, 110) AS g;`;
	const firstMatch = `EXPLAIN ANALYZE SELECT p.id FROM project p
WHERE NOT EXISTS (SELECT 1 FROM ticket t WHERE t.project_id = p.id)
ORDER BY p.id LIMIT 3;`;
	const indexBound = `EXPLAIN SELECT id FROM ticket WHERE project_id = 1;`;
	const indexRange = `EXPLAIN SELECT id FROM ticket WHERE project_id > 1;`;
	const pointSet = `EXPLAIN SELECT title FROM issues WHERE id IN (1, 3, 5);`;
	const anyPointSet = `EXPLAIN SELECT title FROM issues WHERE id = ANY(ARRAY[1, 3, 5]);`;
	const metricsSeed = `CREATE TABLE issue_metrics (
  issue_id i32,
  day_no   i32,
  views    i32 NOT NULL,
  PRIMARY KEY (issue_id, day_no)
);
INSERT INTO issue_metrics
  SELECT s, k, (s * k) % 50
  FROM generate_series(1, 10) AS s, generate_series(1, 500) AS k;`;
	const tupleSet = `EXPLAIN SELECT day_no, views FROM issue_metrics
WHERE issue_id = 3 AND day_no = ANY(ARRAY[7, 42, 99]);`;
	const historySeed = `CREATE TABLE issue_history (
  id       i32 PRIMARY KEY,
  issue_id i32 NOT NULL,
  day_no   i32 NOT NULL
);
INSERT INTO issue_history
  SELECT g, (g - 1) % 10 + 1, (g - 1) / 10 + 1
  FROM generate_series(1, 5000) AS g;
CREATE INDEX event_by_issue_day ON issue_history (issue_id, day_no);`;
	const indexTupleSet = `EXPLAIN SELECT id FROM issue_history
WHERE issue_id = 3 AND day_no = ANY(ARRAY[7, 42, 99]);`;
	const indexNestedLoop = `EXPLAIN SELECT i.title
FROM issues i JOIN comments c ON i.id = c.issue_id;`;
	const hashJoin = `EXPLAIN SELECT i.title, j.id AS related_issue
FROM issues i JOIN issues j ON i.created = j.created;`;
	const leftHashSeed = `CREATE TABLE build_time (id integer PRIMARY KEY, seconds integer);
INSERT INTO build_time SELECT g, g * 3 FROM generate_series(1, 3000) AS g;`;
	const leftHash = `EXPLAIN SELECT count(*), count(f.seconds)
FROM generate_series(1, 7500) AS build(id)
LEFT JOIN build_time f ON f.id = build.id;`;
	const nwayJoin = `EXPLAIN SELECT i.title, c.id, r.project_name
FROM issues i
JOIN comments c ON i.id = c.issue_id
JOIN projects r ON r.id = i.project_id;`;
	const pushdown = `EXPLAIN SELECT i.title, c.id
FROM issues i JOIN comments c ON i.id = c.issue_id
WHERE regexp_like(substr(i.title, 1, 1), '^[io]$', 'i')
  AND c.id > 2;`;
	const contradiction = `EXPLAIN SELECT title FROM issues WHERE priority > 5 AND priority < 3;`;
	const constantFolding = `EXPLAIN (VERBOSE)
SELECT title,
       timestamptz '2024-03-10 03:30:00-04' -
       timestamptz '2024-03-10 01:30:00-05' AS elapsed,
       2 * 50
FROM issues WHERE id = 1 + 2 AND 1 = 1;`;
	const derivedPushdown = `EXPLAIN SELECT v.title
FROM (SELECT id, title, project_id FROM issues) v
WHERE v.id = 3;`;
	const groupedPushdown = `EXPLAIN SELECT g.project_id, g.issue_count
FROM (SELECT project_id, count(*) AS issue_count FROM issues GROUP BY project_id) g
WHERE g.project_id = 2;`;
	const windowPushdown = `EXPLAIN SELECT r.title, r.pos
FROM (SELECT title, project_id,
             row_number() OVER (PARTITION BY project_id ORDER BY title) AS pos
      FROM issues) r
WHERE r.project_id = 2;`;
	const ctePushdown = `EXPLAIN WITH c AS (SELECT id, title, project_id FROM issues)
SELECT c.title FROM c WHERE c.id = 3;`;
	const setopPushdown = `EXPLAIN SELECT x.id
FROM (SELECT id FROM issues UNION SELECT issue_id FROM comments) x
WHERE x.id = 3;`;
	const onPushdown = `EXPLAIN SELECT i.title, c.id
FROM issues i LEFT JOIN comments c ON i.id = c.issue_id AND c.id > 5;`;
	const aggregate = `EXPLAIN SELECT project_id, count(*)
FROM issues GROUP BY project_id;`;
	const analyze = `EXPLAIN (ANALYZE, VERBOSE)
SELECT count(*) FROM issues WHERE priority > 1;`;
</script>

<svelte:head>
	<title>EXPLAIN — jed</title>
	<meta name="description" content="EXPLAIN in jed renders the planner's chosen plan with deterministic row and cost estimates — plus the access path, join shape, and sort elision — while EXPLAIN ANALYZE reports real deterministic execution cost. Run live." />
</svelte:head>

# EXPLAIN

`EXPLAIN` shows **how** jed will run a statement — which access path the planner chose (a full scan,
a primary-key lookup, a B-tree/GIN/GiST/interval bound), how joins are shaped, and whether an `ORDER BY` is
served by scan order, a bounded top-k heap, or a full sort. It renders the plan as an ordinary result set. Bare
`EXPLAIN` has five columns:

- **`depth`** — the plan node's nesting level (0 = the top of the pipeline). The rows are a
  pre-order walk of the plan tree, so they read top-down as execution reads bottom-up.
- **`node`** — the operator (`Scan`, `Filter`, `Sort`, `Aggregate`, `Nested Loop`, `Hash Join`, `Limit`, …).
- **`detail`** — its attributes (the access path, key counts, and so on; `-` when it has none).
- **`est_rows`** — rows the node is estimated to deliver to its parent. A write root reports
  estimated affected rows.
- **`est_cost`** — cumulative estimated work through that node, using the same deterministic cost
  units as execution.

The parenthesized option form controls additional detail and columns:

```sql
EXPLAIN (VERBOSE, COSTS OFF, LANE ON) SELECT title FROM issues WHERE id = 3;
EXPLAIN (ANALYZE TRUE, COSTS FALSE) SELECT title FROM issues WHERE id = 3;
```

`VERBOSE` replaces compact predicate counts with canonical resolved expressions and appends the
projection list as `output=[...]`. `COSTS` controls the two estimate columns (on by default), `ANALYZE`
adds `actual_cost`, and together `ANALYZE` and `VERBOSE` include measured row counts.
`LANE` adds `streaming`, `buffered`, or `deferred`. Boolean options accept
`TRUE`/`FALSE` or `ON`/`OFF`; a missing value means true. Exact float bounds are shown as their
PostgreSQL text rather than a placeholder. SQL/JSON expressions include their resolved
`RETURNING`, wrapper/quotes, and `ON EMPTY`/`ON ERROR` behavior. Lanes describe the public dispatcher:
sequence-mutating SELECTs and WITH statements containing DML are buffered writes regardless of shape.

The plan is a **deterministic** function of the query and the database, so every jed core selects
the identical plan and estimates (with only the ledgered native float-text layout exception). For a one-table query, jed compares the complete scheduled work
of full, primary-key, ordered B-tree, GIN, GiST, and interval-set paths, including natural ordering,
the residual/projection, and LIMIT/OFFSET early-out. An `ORDER BY ... LIMIT` may also admit an
order-only B-tree walk. Exact ties use a fixed access-kind order and then lowercased index name.
Estimates are planner heuristics, not a resource limit or a promise to equal execution; runtime cost
ceilings always use the actual meter. For base-table `INNER`/`CROSS` joins, jed jointly compares
physical relation order, access paths, and legal nested-loop, index-nested-loop, and hash alternatives.
EXPLAIN lists children in execution order. Up to eight movable relations, jed uses
dynamic programming to compare left-deep join orders. Above eight it builds a plan
from the cheapest scan and can try a second start from a selective input. It compares
the completed plans, so paying for a filter early can win when that saves later probes.
Outer joins and dependencies limit which tables can move. A fixed prefix stays in place.

## A blocking sort and bounded top-k

With no usable scan order, `ORDER BY` is blocking and the scan reads the whole table. A finite LIMIT
adds `top-k=K` to the Sort: jed retains only `K = OFFSET + LIMIT` rows while preserving the exact
stable full-sort result. `touched=` reports how many stored columns the statement actually references;
UPDATE/DELETE include filter and assignment sources plus the storage-reading side of `RETURNING`.

<LiveSql demo="fullScan" query={fullScan} rows={8} />

## A primary-key lookup

A `WHERE` on the primary key bounds the scan to a point lookup — the `PK bound` detail names the
column and predicate. The original `WHERE` stays as the residual `Filter` above the scan.

For a composite primary key, the detail lists the usable members in key order. jed seeks an exact
tuple when every member has an equality, or scans a leading equality prefix with an optional range
on the next member; a predicate on only a non-leading member remains a full scan. `IN` lists and
`= ANY(array)` on the members are covered under *OR / IN key intervals* below.

<LiveSql demo="pkBound" query={pkBound} rows={8} />

## A secondary-index bound

An applicable predicate on an indexed non-key column contributes an index candidate. When its
estimate wins, EXPLAIN shows `Index bound: using <index>`. Every row the index admits then needs its
own lookup in the table, which costs far more than reading the next row of a scan, so an index pays
off for a selective lookup on a sufficiently large table. This example generates 2,000 tickets.
An **equality** (`project_id = 1`) is selective enough to seek the matching entries:

<LiveSql demo="indexBound" seed={ticketSeed} query={indexBound} rows={8} />

A **range** on an indexed column (`project_id > 1`, `<`, `<=`, `>=`, `BETWEEN`) is also a candidate. Without
[statistics](../statistics/), a one-sided range is assumed to admit a third of the table, and a
third of the rows fetched one by one costs more than reading the table once, so this example chooses
the full scan:

<LiveSql demo="indexRange" seed={ticketSeed} query={indexRange} rows={8} />

On a **composite** index over `(a, b, …)` the candidate bound extends to a **multi-column prefix**: an equality
on the leading columns, optionally followed by a range on the next (`a = 1 AND b > 3`). The `WHERE`
always stays the residual filter, so the rows are identical to a full scan — only the work drops.
The same `Index bound` detail appears below an `Update` or `Delete` root when a write's target scan
uses that index; an indexed `IN` list appears as an `Index interval set`. An `UPDATE` or `DELETE`
chooses its target scan by the same estimate as a one-table `SELECT`, so the two show the same bound
for the same `WHERE`. The chosen scan also fixes the order in which a write visits rows: when several
rows would raise an error, the first one visited — in that scan's order — is the one reported.

## OR / IN key intervals

An `IN`-list on the primary key — or an OR of equality/range predicates on that key — becomes a
canonical interval set, not a full scan. jed encodes runtime values, clips a co-present AND range,
and merges duplicates/overlaps before scanning each disjoint interval once. The same applies to an
indexed non-key column (`Index interval set: using <index>`).

<LiveSql demo="pointSet" query={pointSet} rows={8} />

`key = ANY(array)` is the array spelling of the same list, and it takes the same path: each element
of the array becomes one point in the interval set. That is what makes a bound list — `WHERE id =
ANY($1)` — a set of key lookups rather than a full scan. The array must be constant for the query (a
parameter, a literal or cast array, an outer query's column, or an `ARRAY[...]` of constants). Its
element type is usually the key's type, but an integer array also works against an integer key of
another width or a `decimal` key, and a `decimal` array against an integer key: each element is
converted to the key's type, and one no key can equal (out of range, or with a fractional part) is
skipped. EXPLAIN counts it as one of the set's intervals and marks it `arrays=1`,
since its point count is known only when the query runs. The estimate reads the array's elements,
so a bound list is planned with the values each execution binds. An uncorrelated `id IN (SELECT …)`
or `id = ANY(SELECT …)` works the same way: the subquery runs once before the scan, and its rows are
the list.

<LiveSql demo="anyPointSet" query={anyPointSet} rows={8} />

On a **composite** primary key, each member of the key can take one of these lists. `issue_id = 3 AND
day_no = ANY(...)` looks up each `(issue_id, day_no)` pair instead of reading all of issue 3's rows, and
`issue_id IN (1, 2) AND day_no IN (7, 9)` looks up all four pairs. The detail names the key members the
set covers, in key order. Members are used in key order while each has an equality or a list of
values, and the first member with a range (`day_no > 40`) is the last one used. With no condition on a
later member, the set scans each listed prefix, so `issue_id IN (1, 2)` reads both issues' rows. To keep
the work bounded, a list is used only while the number of combinations stays at or below 65,536.

<LiveSql demo="tupleSet" seed={metricsSeed} query={tupleSet} rows={8} />

A multi-column secondary index takes the same lists over its columns in index order. With an index on
`(issue_id, day_no)`, the same `WHERE` looks up each `(issue_id, day_no)` pair in the index and fetches only those
rows. The detail lists the index columns the set covers after the index name. To find each entry's
row, jed steps over every index column from the first non-leading column with a list or range onward,
which works for every scalar type, including `text` of any collation; an array, range, or composite
column there leaves only the plain index bound.

<LiveSql demo="indexTupleSet" seed={historySeed} query={indexTupleSet} rows={8} />

## An index-nested-loop join

When a join's inner relation is matched on **its own primary key or index** against a column of the
outer relation (`i.id = c.issue_id`), jed opens that bound **per outer row** instead of re-scanning the
whole inner table — an `Index-nested-loop … bound` on the inner `Scan`. Alongside primary-key and
ordered B-tree comparisons, GIN array predicates (`@>`, `&&`, array `=`, scalar `= ANY`) and GiST
range/scalar predicates (`&&`, `@>`, `=`) can use a bare earlier-sibling column.
A host GiST class can do this with a listed operator or registered function predicate.
For example, `s.addr <<= r.net` can probe an index on `r.net` for each address via
the operator's declared commutator. EXPLAIN names these
`Index-nested-loop GIN bound` and `Index-nested-loop GiST bound`. A key list can come from the outer
row too: `o.id = ANY(l.ids)` looks up each element of the outer row's array, and `b.issue_id =
s.issue_id AND b.day_no IN (7, 9)` looks up each `(issue_id, day_no)` pair for the outer row's issue — an
`Index-nested-loop PK interval set` or `Index interval set`. The plan stays a `Nested Loop`; the
inner child makes the per-outer access method visible.

Here the query lists `issues` first. The planner can start with `comments` and look up the
corresponding issue by its primary key.

<LiveSql demo="indexNestedLoop" query={indexNestedLoop} rows={8} />

An ordinary nested loop charges two units per pair visited, including pairs
rejected by `ON` and pairs in a cross join. Compare that with the work of an
index lookup or a hash probe. The number of output rows alone can hide a large
difference in the amount of work.

## A hash join

At an eligible `INNER` equality step, jed compares an in-memory `Hash Join` in each legal physical
orientation with its nested-loop and INL alternatives. The selected physical inner is the hash
build and the accumulated left prefix is the probe. Equalities between columns of the same type
can supply hash keys. The planner recognizes integer identities such as `a.id + 0 = b.id`
and matching widening casts when it can prove equality is preserved across the full input
domain. Multiple keys follow source order. NULL keys never match, and the complete `ON` predicate is still
checked on candidates. `keys=N` makes the choice visible. `LEFT` joins retain their authored order,
and a `CROSS JOIN ... WHERE a = b` is not rewritten into hash form. The query below pairs issues opened on the same day.

<LiveSql demo="hashJoin" query={hashJoin} rows={8} />

For a `LEFT JOIN`, jed keeps the written order and compares repeated index probes with
reading the right side once. The same choice applies when a derived table, `VALUES`, a
set-returning function, a CTE or a set operation drives the join. When the hash keys
cover the entire primary key, each probe can find at most one row.

Here 7,500 generated build IDs probe 3,000 timings. The hash join keeps all 7,500 builds,
including the 4,500 with no timing. Try lowering the end of the series to 10 to see the index probes.

<LiveSql demo="leftHash" seed={leftHashSeed} query={leftHash} rows={8} />

## Bounded N-way join ordering

For three or more base relations, each left-deep step carries its selected access method and join
algorithm. An index-nested-loop dependency becomes legal only after its referenced sibling is in the
physical left prefix. Each authored `ON` expression stays intact and runs at the earliest step where
its original right-side owner and every referenced relation are present. With an ordered LIMIT, jed
materializes the selected left subtree and streams only the final join step, so its estimates never
discount work the executor still performs.

<LiveSql demo="nwayJoin" query={nwayJoin} rows={11} />

## Pushed filters and contradictions

Before choosing access paths, jed rewrites the `WHERE` in two ways. In a join, a condition that
mentions only one base table and **cannot raise an error** runs **inside that table's scan**, so
rejected rows never reach the join. That covers comparisons, `IS [NOT] NULL`, `IS [NOT] DISTINCT
FROM`, and `AND`/`OR`/`NOT` over columns, literals, and parameters, plus the casts and functions that
never fail (`length`, `lower`/`upper`, the trims, `starts_with`, `strpos`, `left`/`right`, the digests,
integer → `text`/`decimal`/float casts, date/time → `text` casts, …), a `LIKE`/`ILIKE` whose pattern is
known not to end in a lone `\`, a regular-expression match whose pattern compiles, and integer `/` or
`%` by a divisor other than `0` and `-1` (a bound parameter counts, see below). Other arithmetic and
anything else that can fail stays where you wrote it. EXPLAIN shows it on the `Scan` as `filter:conjuncts=N`
(`VERBOSE` spells the expression), and the `Filter` node above the join keeps only what still needs
both sides (it disappears when nothing is left). Conditions on the NULL-extended side of an outer join
stay above the join, where they see the NULL-extended rows.

Here the planner can check the length passed to `substr`, the `regexp_like` flags and the
pattern before reading any rows. The scan of `issues` keeps titles starting with I or O. Try a negative
length or the unsupported global flag `g` and the condition stays above the join. For
`SIMILAR TO … ESCAPE`, jed checks both the escape and the translated pattern. Bound patterns and
escapes can qualify too. Case-insensitive regexes need a pattern and flags known at resolution.

<LiveSql demo="pushdown" query={pushdown} rows={8} />

If the `WHERE`'s literals rule out every row — `priority > 5 AND priority < 3`, `x = 1 AND x = 2`,
`WHERE false` — the statement reads no table at all. The plan keeps its shape, the `Filter` detail
ends in `contradiction`, and every scan estimates (and costs) zero. An ungrouped aggregate still returns
its one row. `UPDATE` and `DELETE` get the same check: a contradictory mutation reads no row, evaluates
none of its `SET` or `RETURNING` expressions, and changes nothing.

<LiveSql demo="contradiction" query={contradiction} rows={4} />

An expression built only from literals is computed once, while the query is planned, and replaced by
its value: arithmetic, comparisons, casts, `AND`/`OR`/`NOT`, `IS [NOT] NULL`, `CASE`, `COALESCE`,
`GREATEST`/`LEAST`, `ARRAY[…]`, `LIKE`, and the functions that never fail (`length`, `lower`, `md5`, …,
when the result is at most 1 KiB), over numbers, booleans, text, `bytea`, `uuid`, `date`, `timestamp`,
and `interval`. This happens in every clause — the select list, `WHERE`, `ORDER BY`, `GROUP BY`,
`SET`, `VALUES`, `RETURNING`, `CHECK`, and `DEFAULT`. A `CASE` arm whose condition is a constant false
or `NULL` is dropped, and a constant true one ends the `CASE`; `COALESCE` drops `NULL` arguments and
stops at a constant one. The folded value costs nothing per row, and it counts as a literal for
everything above: `id = 1 + 2` and `COALESCE(NULL, id) = 3` bound the primary key, and a `1 = 1`
beside another condition drops out of the filter. `VERBOSE` shows the folded expressions. An
expression that would fail (`1 / 0`) is left as written, so it still fails only if a row reaches it.
Parameters, columns, session-dependent functions such as `now()`, calls that reserve scalar memory
such as `repeat`, regular expressions, JSON, range, and composite values stay unfolded.

jed can also compare or subtract two constant `timestamptz` instants. In the example below the
clocks show two hours of difference, but the UTC offsets differ by an hour. Look for `01:00:00`
in the output list. Shifting an instant by a calendar day still runs at execution because the
session time zone can affect the result.

<LiveSql demo="constantFolding" query={constantFolding} rows={4} />

A **bound parameter** counts as a literal here and in every estimate: each execution is planned with
its values (its *custom plan* — see [prepared statements](../../api/queries/)), so `priority > $1 AND priority
< $2` bound to 5 and 3 reads no table either. Run `EXPLAIN` from your host with the values to see the
plan they get; a `$N` still prints as `$N`. Without values, `EXPLAIN` plans the parameters as unknown.

For a write, pass the same arguments you would use to run it. Both `EXPLAIN` and
`EXPLAIN ANALYZE` check the types of parameters in `VALUES`, `SET`, `ON CONFLICT`, `RETURNING`
and data-modifying `WITH` clauses, even when the plan omits those expressions.
The [host examples](../../api/queries/) show how to preview a parameterized `INSERT` before running it.

A condition on a subquery in `FROM` moves **into** the subquery when it only compares the subquery's
plain output columns and the subquery has no `LIMIT` or `OFFSET`. The subquery is then planned as if
you had written the condition inside it — here it becomes a primary-key lookup on `issues` rather than a
filter over every row the subquery returns. (A subquery that doesn't qualify, a materialized `WITH`
query, or a set-returning function in a join still gets the condition applied to its rows before the
join, shown as `filter:conjuncts=N` on its node.)

<LiveSql demo="derivedPushdown" query={derivedPushdown} rows={4} />

A grouped subquery takes the condition too when it only compares **grouping columns**: it then decides
which whole groups exist, so it runs before grouping. Here `ix_issues_project_id` limits the scan
under the `Aggregate` to issues in Project 2. A condition on an aggregate result, or on a
`ROLLUP`/`CUBE`/`GROUPING SETS` subquery, stays outside.

<LiveSql demo="groupedPushdown" query={groupedPushdown} rows={4} />

A subquery with a window function takes the condition when every window is `PARTITION BY` the columns
it compares: it then keeps or drops whole partitions, so each row's window value is unchanged. Here
`r.project_id = 2` runs below the `Window` as a filter on the scan of `issues`, and only Project 2's issues are
numbered. A condition on any other column — or on a window without `PARTITION BY` — stays outside,
since filtering first would change the numbering.

<LiveSql demo="windowPushdown" query={windowPushdown} rows={4} />

A `WITH` query that is used **exactly once** (and not marked `MATERIALIZED`) runs in place, like a
subquery — and is planned there like one, so it takes the condition the same way. Its body appears
under its `CTE Scan` node; here it becomes a primary-key lookup. A `WITH` query used twice is computed
once into a buffer, so a condition is only applied to the rows each use reads from it.

<LiveSql demo="ctePushdown" query={ctePushdown} rows={5} />

A `UNION`, `INTERSECT`, or `EXCEPT` subquery takes the condition into **every branch**, and each branch
plans it on its own table. Here jed looks up the primary key of `issues` and uses the
`ix_comments_issue_id` index on `comments`.
A branch whose column jed widens to the combined type gets the condition with the widening applied: an
`i32` branch of an `i64` column takes it as written, and an `i32` branch of a `decimal` column (or an
`f32` branch of an `f64` one) reads its column through `cast(… as decimal)`, exactly the value the
combined column holds.

<LiveSql demo="setopPushdown" query={setopPushdown} rows={6} />

The same applies to a join's `ON`: a condition on one table moves to that table when the join allows
it — either side of an inner join, or the side an outer join fills with NULLs. Here `c.id > 5` only
decides which comments can match, so it bounds the scan of `comments`. In this example the
hash join keeps `i.id = c.issue_id` as its one key (`keys=1`), and issues without matching comments are still returned with NULLs. A condition on
the side an outer join preserves stays in the `ON`.

<LiveSql demo="onPushdown" query={onPushdown} rows={4} />

## Aggregation

`GROUP BY` adds an `Aggregate` node over the scan, carrying the grouping-key and aggregate counts.

<LiveSql demo="aggregate" query={aggregate} rows={8} />

<span id="semi-joins-and-anti-joins"></span>

## Semi-joins and anti-joins

Count issues with at least one comment and no assignees. Each issue counts
once, regardless of how many comments it has.

<LiveSql demo="existence" query={existence} rows={4} />

Look for `Hash Semi Join` (a match is required) and `Hash Anti Join`
(a match disqualifies the row) in the `Filter` detail. Each set is built
when the predicate is first reached. The filter's cost includes building
and probing the sets. Its row counts refer to issues.

Now find the first three projects without tickets. The first matching
index key disqualifies a project, so jed can skip both the ticket row
and the rest of that project's keys. Look for `Index Only Anti Join`.

<LiveSql demo="firstMatch" seed={projectSeed} query={firstMatch} rows={4} />

`Index Only Semi Join` uses the same shortcut for `EXISTS`. If a match
also depends on a column in the row or a related row found by primary
key, look for `Index Semi Join` or `Index Anti Join`. The probe continues
until a candidate passes all the tests or the matching keys run out.
The filter's cost includes the lookups it performed.

For an indexed probe, `est_cost` includes the expected number of
candidates up to the first match. A rare match can require reading most
of the keys. Running `ANALYZE` on the inner tables can help jed decide
between probing an index and building a hash set. The estimate assumes
matches are spread through each group of keys. If matches cluster at
the end, `actual_cost` can be higher.

When a query asks for the first few matches in primary-key order,
the position of those keys also matters. If all matches are near the
smallest IDs, a descending scan can read most of the table before it
finds one. With complete `ANALYZE` statistics, jed can use the positions
of matching integer keys to estimate how far the scan will go. Compare
`est_rows` and `actual_rows` on the scan as well as the limit.

## EXPLAIN ANALYZE — measured work and rows

Plain `EXPLAIN` only **plans** the statement — it never runs it, so `EXPLAIN DELETE …` deletes
nothing. `EXPLAIN ANALYZE` also **executes** the statement and reports its **actual** accrued
[cost](../select/) and row count on an `Analyze` node. Because jed's cost is deterministic, this
figure is reproducible. For reads, jed drains the same cursor used by applications
with [plan capture](../../api/queries/). Profiling keeps optimizations
and cost limits active. The `actual_cost` column includes a node's children.
Compare it with `est_cost` to see where estimated and measured work differ.
Use a separate timer to measure elapsed time. Nested query frames keep same-labeled scans distinct, and work from a folded
uncorrelated expression subquery is included at its containing visible operator and parents.

Use `EXPLAIN (ANALYZE, VERBOSE)` to compare **`est_rows`** with **`actual_rows`**
at each stage. In this example the filter can pass many rows to the aggregate,
which returns just one. Counts cover the work reached before a limit stopped
execution. Zero is a measured count and −1 means unavailable or inapplicable.

- `input_rows` counts candidates in a scan, rows from the child of a unary
  operator, or the sum of both inputs at a join.
- `rows_removed` counts rows rejected by a scan predicate or a Filter,
  including rows where the predicate was NULL.
- `loops` counts invocations. An inner lookup can run once for each outer row,
  even when some lookups miss. The other counts are totals across those loops.
  For a correlated `LATERAL` subquery, the `Subquery` row totals all calls.
  The operators inside it show just the first call.
- `hash_build_rows` and `hash_probe_rows` show the two inputs to a hash join.

<LiveSql demo="analyze" query={analyze} rows={8} />

> `EXPLAIN ANALYZE` of an `INSERT` / `UPDATE` / `DELETE` **does** run the mutation (and commits it),
> exactly like PostgreSQL. Use plain `EXPLAIN` to inspect a write's plan without changing any data.

Plain EXPLAIN also supports a data-modifying `WITH`: every `CTE <name>` definition and its complete
write subtree are displayed in authored order, followed by the primary query or DML subtree, without
running any of them.

`EXPLAIN CREATE TABLE … AS` (and `EXPLAIN SELECT … INTO`) shows the plan of the statement's query, as
in PostgreSQL. Plain `EXPLAIN` creates nothing. It still checks the query and the table name, and
with `IF NOT EXISTS` an existing table gives an empty plan. `EXPLAIN ANALYZE` creates and fills the
table, and its `Analyze` node reports the statement's cost and the number of rows inserted.
