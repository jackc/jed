<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Queries & parameters — jed</title>
	<meta name="description" content="Bind parameters and read typed result rows from jed — in each language's native idiom: rusqlite for Rust, database/sql for Go, an asynchronous worker API for TypeScript." />
</svelte:head>

# Queries & parameters

Running a query means two things: **binding parameters** into the SQL, and **reading the rows** back
out. jed gives each language an ergonomic layer for both — and deliberately **not** the same shape in
every language. Rust and Go use familiar embedded-SQL interfaces; TypeScript keeps database work off the application thread:

- **Rust** accepts SQL or a prepared statement in `execute`, `query`, `query_row` and `query_map`.
  Use `()` for no arguments, a tuple for mixed types, or a vector or array for one type.
  Use `jed::params_from_iter(&ids)` for a borrowed slice of native values.
- **Go** — [`database/sql`](https://pkg.go.dev/database/sql) / [pgx](https://github.com/jackc/pgx):
  `Exec`, `Query`, `QueryRow` taking `...any` args, with `Scan(&dest)` and struct mapping.
- **TypeScript** — `await db.prepare(sql)` returns a worker-owned statement. Its `run`, `get`,
  and `all` methods return promises, with object rows for `get` and `all`. Use
  `for await (const row of await statement.query())` for bounded batches of objects.

Start with a [fresh copy of `tracker.jed`](../opening-a-database/). The example passes the
same issue ID, title and priority to [`EXPLAIN`](../../sql/explain/) and the `INSERT`.
The first plan row's `node` is `Insert issues`. Only the second call creates issue 101.
A left join checks two requested IDs against the primary key. Issue 101 exists and 102 is
missing. The [array subquery](../../sql/select/#arrays-from-a-subquery) collects the open
issue IDs in order. Casting the result to `text` gives `{1,8,10,12,14,101}`.

Use the **language selector** in the top bar to switch between the three examples.

<CodeTabs topic="queries" />

Go’s `RowToStructByName[T]` matches result columns case-insensitively to exported fields,
using `db:"…"` tags or field names. An exact `db:"-"` tag excludes a field and leaves it
zero-valued. Every result column must match an eligible field; otherwise mapping returns an error.

## Binding parameters

Parameters are positional `$1`, `$2`, … placeholders, bound left to right from the values you pass.
You pass **native values**, not engine `Value`s — the ergonomic layer converts them: integers,
floats, booleans, strings, byte arrays, and `NULL` all map across. This keeps user data **out of the
SQL string**, so there is no string-interpolation injection surface.

Bound values and result rows are independent of stored data. Changing a byte buffer after binding
it, or changing a buffer returned by a query, does not update the database; use SQL to make changes.

Text parameters must be valid UTF-8 without NUL, including text nested inside arrays and composite
values. Invalid text returns `22021` before any rows are stored.

Each placeholder's static type comes from its SQL context: a compared column, an arithmetic sibling,
an `INSERT`/`UPDATE` target, a cast, the common result type of `CASE`, `COALESCE`, `GREATEST`, and
`LEAST`, or the argument type a function declares. For example, `COALESCE($1, 0)` infers an integer
parameter, `translate($1, 'a', 'b')` a text one, and `s LIKE $1` or `'x%' LIKE $1` a text pattern. A
bare `SELECT $1` has no type context and reports `42P18`, and a function whose overloads leave the type
open (`abs($1)`, `round($1, 2)`) reports `42725`; write an explicit cast when the surrounding expression
cannot supply one. Once an earlier use has typed a placeholder, a later function argument uses that
type: `SELECT $1::i64, abs($1)` resolves `abs` for an `i64`. A `LIMIT $1` / `OFFSET $1` count binds as a
64-bit integer.

If one placeholder is used in several integer contexts, its bound value uses the widest
required integer type. Each expression still uses its own local type. Incompatible
contexts, such as using the same placeholder as both an integer and text, report `42804`.

A note on integers, because it is the one place the type systems differ. jed integers are 64-bit and
**exact**. In Rust and Go that is the natural integer type. In TypeScript a `number` is a float, so
jed reads integers as **`bigint`**. Safe integer numbers bind as integers. Other numbers bind as
`f64`, including large values like `1e300`. Use a `bigint` for large `i64` values.

TypeScript takes a single array of parameters followed by optional settings, as in
`await db.get("SELECT title FROM issues WHERE id = $1", [101], { signal })`.
A `Date` binds an instant to `timestamptz`. Dates and times read back as text to preserve microseconds.
A `decimal` reads as a `Decimal`. Pass it back directly or construct one with `Decimal.parse("12.50")`.
Its `toString()` and `toJSON()` preserve the scale as text.

Use `json(value)` for a JSON parameter, including an array or JSON null. Both `json` and `jsonb`
read as JavaScript values. Numbers that would change on a decimal round trip through `number`
read as `Decimal`. Use `queryValues` for the original spacing and duplicate keys of a `json` document.

An exact `decimal` binds from the engine's own `Decimal` type, which keeps its written scale; in Go,
`jed.ParseDecimal("12.50")` builds one from text. An integer or a `Decimal` also binds to a `f32`/`f64`
parameter, rounded to the nearest float. A finite decimal outside that width's range, including a
nonzero value that rounds to zero, returns `22003`.

Go also accepts `time.Time` and `[]time.Time`. A `timestamptz` parameter keeps the instant;
`timestamp` and `date` use the value's local calendar fields. A value outside the target type's
finite range returns `22008`, including an out-of-range array element.

Go binds the standard library's `uuid.UUID` as a `uuid` and scans a `uuid` column into a
`*uuid.UUID` (or `*jed.Null[uuid.UUID]` when it may be `NULL`).

### Arrays, ranges, and composite values

A parameter can also be an array, a range, or a composite type. It takes the container type it is
compared or assigned to: `tags @> $1` and `UPDATE t SET tags = $1` bind a `text[]`, `during && $1`
binds the range, `home = $1` binds the composite, and `$1::i32[]` binds an `i32[]`. `id = ANY($1)`
binds the array of `id`'s type, which is how you pass a list:

- **Rust** — wrap the list: `session.query_map("… WHERE id = ANY($1)", (jed::Array(vec![1, 3]),), …)`.
  A bare `Vec` is a list of separate parameters, and `Vec<u8>` binds as `bytea`.
- **Go** — pass a slice: `session.Query(ctx, "… WHERE id = ANY($1)", []int64{1, 3})`. A nil slice
  binds `NULL`; `[]byte` stays `bytea`.
- **TypeScript** — pass a JS array: `await db.all("… WHERE id = ANY($1)", [[1, 3]])`.

On a primary key or an indexed column, `id = ANY($1)` looks up each element of the list, like
`id IN (1, 3)` ([EXPLAIN](../../sql/explain/) shows it as an interval set). On a composite primary key,
`tenant = $1 AND id = ANY($2)` looks up each `(tenant, id)` pair, and so does an index on `(tenant, id)`.

Any container also binds from its text form, read like a string literal of that type: `'{1,3}'`,
`'[1,5)'`, or `'(1,x)'`. To bind a range or composite value directly, pass the engine `Value`.

## Reading rows

How a row arrives depends on the idiom:

- **Rust** streams `Result<Row>` from `query`. Read a column by index or exact name with
  `row.get::<T>(0)` or `row.get::<T>("title")`. The first matching name wins.
  `query_row` pulls only the first row and returns `None` for an empty result. It skips
  errors that would arise on later pulls. Writes finish before the first row is delivered.
  `query_map` collects mapped results and charges the input rows to query memory.
- **Go** scans columns into pointers with `Scan(&a, &b)`, or maps a whole row into a struct by column
  name with `RowToStructByName`. `QueryRow(...).Scan(...)` returns `jed.ErrNoRows` on an empty result.
  Integer scan destinations reject out-of-range values; `*int` uses the host's native integer width.
- **TypeScript** returns each row as an **object keyed by output column name** — `get` gives the first
  (or `undefined`), `all` collects an array, and `query` streams objects in bounded batches.
  The last duplicate column name wins. The optional type argument on `get<T>`, `all<T>` or
  `query<T>` is an **unchecked assertion**. Use `rows.columns` for names and types in SQL order
  and `queryValues` for tagged positional rows. SQL arrays read as nested JavaScript arrays.
  Only the tagged form keeps non-default lower bounds.

### Execution statistics

Use Go `rows.Stats()`, Rust `rows.stats()`, or TypeScript `rows.stats` to inspect a
query without fetching another row. The snapshot gives you the number of rows
delivered, the execution cost so far and whether iteration reached the end
successfully. A cursor closed early or stopped by an error stays incomplete.
In the TypeScript worker the cost can include rows fetched ahead of the application.

For estimates, actual costs and row counts by operator, enable `CapturePlan` in Go, `capture_plan` in Rust, or
`capturePlan` in TypeScript on the session. The first entry in the plan gives
the estimated rows and cost for the query. Each following entry describes an
operator, with depth showing how the operators nest. After successful exhaustion,
each entry reports its inclusive cost in `ActualCost` (Go), `actual_cost` (Rust)
or `actualCost` (TypeScript). The root equals the final cursor cost. Each parent
already includes the work below it, so adding the entries would double count.
Compare `EstimatedRows` with `ActualRows` in Go, `estimated_rows` with
`actual_rows` in Rust, or `estimatedRows` with `actualRows` in TypeScript.
A measured zero means no rows. Unavailable counts, including those before completion,
are `None` in Rust and −1 in Go and TypeScript. Until the cursor finishes, use only
the cursor totals. [EXPLAIN (ANALYZE, VERBOSE)](../../sql/explain/) shows
the same input and output rows, rejections, loops and hash join counts.

Plan capture defaults to off. Repeated prepared reads can reuse a captured plan.
Queries that need fresh estimates pay for that work at each execution.
A `WITH` or set operation supplies its plan on the first pull. The list is empty
for commands without a captured plan and when worker transport limits leave
insufficient space. Plan details can contain literals, so treat them like SQL
when logging.

### See which execution paths ran

Enable `CapturePaths` in Go, `capture_paths` in Rust or `capturePaths` in
TypeScript. It defaults to off and works with or without plan capture.
Drain the cursor and inspect `stats.Paths` in Go or `stats.paths` in Rust and
TypeScript. An empty list means capture was disabled, the cursor did not
finish successfully, or no diagnostics were available. Worker transport can
omit diagnostics when the message has insufficient space.

Each entry identifies a path and counts how often it ran. For example,
`aggregate/packed` identifies a reduction on packed values. A query may use
several paths, even within one scan. The other counters describe input rows,
row tuples constructed and encoded payload bytes decoded at that stage.
Zero is a measured zero. Unavailable counters are `None` in Rust and −1 in Go and TypeScript.
One row can pass through several stages, so use the cursor totals for the
number of results. Decoded bytes do not measure disk I/O.

For a join, compare the number of probes in `join/hash`, `join/index`
or `join/nested` with the matches passed to a batch consumer in
`join/typed`. A probe can produce multiple matches. A left join also
counts the NULL-extended result for an unmatched probe. An existence
test passes each qualifying outer position at most once. Scan counters
describe the work of reading the inputs separately. In a multiway
join, each step contributes probes and matches. For example, if the
first step produces 80 positions and the second produces 30, a fully
typed chain reports 110 matches in `join/typed`. The aggregate sees
only the final 30 positions.

These diagnostics can differ across implementations of the same plan.
They do not change plan selection, cost limits or SQL results.

### Compare two plans for the same query

For a read from base tables, the captured statistics also give you
`PlanChoices` in Go, `plan_choices` in Rust or `planChoices` in TypeScript.
Pass the array back with the same SQL to `session.PrepareWithPlan`,
`session.prepare_with_plan` or `session.prepareWithPlan`, respectively.
Run the resulting prepared statement as usual. You can turn capture off
for timed runs. A request affects only that statement.

For example, suppose you are investigating this query.

```sql
SELECT count(*) FROM issues i JOIN projects p ON p.id = i.project_id
```

The numbers below identify tables in the original FROM list, starting at
one. Each entry gives a source, method and access path in execution order.

| Request | What it fixes |
| --- | --- |
| `["v1", "2 * *"]` | Start with projects and let the planner choose the rest. |
| `["v1", "1 scan full", "2 hash full"]` | Scan both tables and build a hash table on projects. |
| `["v1", "1 scan full", "2 inl pk"]` | Probe the project primary key for each issue. |
| `["v1", "1 scan full", "2 nested full"]` | Visit every pair with ordinary nested loops. |

Use `scan` or `reverse` for the driver. For three or more inputs a captured
index probe includes its predicate source, such as `inl@2` for the second
JOIN or `inl@where`. Use `inl` to allow any eligible probe. Access choices
include `full`, `pk`, `pk_interval` and a named index such as `btree:by_project`,
`index_interval:by_project`, `gin:tags` or `gist:locations`. Either field can
be `*`. A request can end after any step.

An empty capture means no request is available. Version 1 covers the outermost
SELECT with up to 64 base tables and inner or cross joins. It leaves nested
queries, sorting, grouping and execution kernels to Jed. It excludes nearest
neighbor and single-endpoint aggregate plans. If Jed groups rows before a
join using a derived table, the capture is empty. A request for the original
base tables keeps grouping after the join. Requests must fit in 16 KiB.
An unsupported query raises `0A000`. A malformed request or unavailable choice
raises `22023`. A dropped index can make a previously valid request fail at
execution. Jed will never silently substitute another choice. Keep cost limits
enabled, and compare results under a total ordering if row order matters.

### NULL

SQL `NULL` needs an explicit home, so it can't silently become a zero. Each layer has a nullable
target: Rust's **`Option<T>`** (a bare `T` rejects `NULL` with `22004`), Go's **`*jed.Null[T]`** (or
`*any`), and TypeScript's **`null`** in the result object. A column you expect to be nullable should
be read into one of these.

## Handling constraint errors

A failed statement returns an error (`jed::Error` in Rust, `EngineError` in Go and TypeScript) carrying a stable 5-char SQLSTATE (`.code()` in Rust, `.code` in TypeScript) — never
match on the message text, which is informational. When the failure is a constraint or type
violation, the error also carries **structured diagnostic fields** (modeled on pgx's `PgError`) so you
can tell _which_ constraint fired without parsing the message: `constraint_name`, `table_name`,
`database_name`, `column_name`, and `data_type_name`. A field is absent (`None` / `""` / `undefined`)
when it does not apply. They are set on the integrity violations — `23505` unique, `23514` check,
`23503` foreign key, `23P01` exclusion (→ constraint + table); `23502` not-null (→ table + column) — and
the type errors `22003` / `22001` (→ data type). **`database_name`** (`DatabaseName` in Go,
`databaseName` in TypeScript) is jed's counterpart of PostgreSQL's schema name: whenever `table_name`
is set it names the database holding that table — `main`, `temp` for a temporary table, or the name a
host attached a database under.

Try inserting issue 1 again in the sample database. Its primary key already exists.

```rust
// Rust diagnostic strings are borrowed from the error.
if let Err(e) = session.execute("INSERT INTO issues (id) VALUES ($1)", (1_i64,)) {
    if e.code() == "23505" {
        // e.g. route the failure back to the offending form field
        eprintln!("duplicate on {:?}", e.constraint_name()); // Some("issues_pkey")
        eprintln!("{:?}", e.detail()); // Some("Key (id)=(1) already exists.")
    }
}
```

```go
// Go — fields are strings ("" when unset); assert the *jed.EngineError
_, err := session.Exec(ctx, "INSERT INTO issues (id) VALUES ($1)", 1)
var ee *jed.EngineError
if errors.As(err, &ee) && ee.Code() == "23505" {
    fmt.Println("duplicate on", ee.ConstraintName) // issues_pkey
    fmt.Println(ee.Detail)                         // Key (id)=(1) already exists.
}
```

```ts
// TypeScript — fields are optional string properties on EngineError
try {
  await session.run("INSERT INTO issues (id) VALUES ($1)", [1]);
} catch (e) {
  if (e instanceof EngineError && e.code === "23505") {
    console.log("duplicate on", e.constraintName); // issues_pkey
    console.log(e.detail); // Key (id)=(1) already exists.
  }
}
```

A fifth field, **`detail`** (`Detail` in Go), carries PostgreSQL's DETAIL sentence naming the
offending values, so you can tell the user _which_ value was the problem without re-querying:

| Error | `detail` |
|---|---|
| `23505` unique | `Key (id)=(1) already exists.` |
| `23503` foreign key, insert/update side | `Key (issue_id)=(99) is not present in table "issues".` |
| `23503` foreign key, delete/update side | `Key (id)=(1) is still referenced from table "watchers".` |
| `23P01` exclusion | `Key (span)=([3,7)) conflicts with existing key (span)=([1,5)).` |
| `23514` check, `23502` not null | `Failing row contains (4, null, -1).` |
| `22P02` malformed array, range, or JSON input | `Unexpected end of input.`, `Missing left parenthesis or bracket.`, `Token "x" is invalid.` |
| `22003` numeric field overflow | `A field with precision 5, scale 2 must round to an absolute value less than 10^3.` |
| `2BP01` a `DROP` other objects depend on | `view v depends on table t`, one line per dependent object |

Each value is rendered as a `SELECT` would show it, cut to 64 bytes (`...` marks a cut). A session
that lacks `SELECT` on the table gets no values: the field is absent, or for a foreign key the
value-free `Key is not present in table "issues".`. Like the other fields, `detail` is never
part of the rendered message.

## Pointing at the mistake: `position` and `hint`

For a query tool that shows errors to the person who typed the SQL, two more fields locate and
explain the mistake. **`position`** (`Position` in Go) is the 1-based **character** offset of the
offending token, as in PostgreSQL. It is set on syntax errors (`42601` and every other error the
parser raises, except the `54xxx` limits), on an unknown or ambiguous column reference (`42703`,
`42702`, `42P01`), on an unknown `INSERT` column or `SET` target, on an unknown FROM table or
`INSERT` / `UPDATE` / `DELETE` target (`42P01`), on an unknown function (`42883`, at its name), on an
operator with no implementation for its operand types (`42883`, at the operator), on a
non-boolean `WHERE` / `HAVING` / `ON` / `AND` / `OR` / `NOT` / `CASE WHEN` argument and a value of the
wrong type for its column or for its `CASE` / `COALESCE` / `ARRAY` / `VALUES` / `UNION` siblings
(`42804`, at that expression), on an unknown type name (`42704`), on a cast with no conversion (`42846`, at
the `::` or `CAST`), on two conflicting collations (`42P21`, at the expression that brought the
second, or at the second `COLLATE`), on a simple `CASE`'s comparison (at its `WHEN`), on a sort, grouping, or
`DISTINCT` key with no ordering or equality operator, on a recursive query's column type, and on a
malformed string literal converted at resolve time (`'abc'::int`, or an `INSERT … VALUES`
literal, `22P02` and the other input errors, at the literal). An error raised while running
the query — a cast of a column's value, say — has none. It
counts characters, not bytes, and a syntax error at end of input points one past the last
character. For `execute_script` it counts from the start of the whole script. It is absent
(`None` / `0` / `undefined`) otherwise. **`hint`** (`Hint`) carries PostgreSQL's suggestion, in its
exact words: for a misspelled column, a table name used in place of its alias, a column or table of
a FROM item to the left of a subquery not marked `LATERAL` (with a `detail` saying the item cannot be
referenced from there), a function or operator with no implementation for its argument types, a
value of the wrong type for its column, a collation conflict, a write to a `GENERATED ALWAYS`
identity column, and a `DROP` that other objects depend on:

| Statement | `code` | `position` | `hint` |
|---|---|---|---|
| `SELECT 1 +` | `42601` | `11` | |
| `SELECT nofunc(1)` | `42883` | `8` | `No function matches the given name and argument types. You might need to add explicit type casts.` |
| `SELECT 'abc'::int` | `22P02` | `8` | |
| `SELECT ttle FROM issues` | `42703` | `8` | `Perhaps you meant to reference the column "issues.title".` |
| `SELECT issues.id FROM issues i` | `42P01` | `8` | `Perhaps you meant to reference the table alias "i".` |
| `SELECT * FROM issues, (SELECT id) s` | `42703` | `31` | `To reference that column, you must mark this subquery with LATERAL.` |

```ts
// TypeScript: underline the offending character. Positions count code points, so index
// Array.from(sql), not the UTF-16 string.
try {
  await session.run(sql);
} catch (e) {
  if (e instanceof EngineError && e.position !== undefined) {
    const chars = Array.from(sql);
    const at = e.position - 1;
    const lineStart = at === 0 ? 0 : chars.lastIndexOf("\n", at - 1) + 1;
    const lineEnd = chars.indexOf("\n", at);
    console.log(chars.slice(lineStart, lineEnd < 0 ? chars.length : lineEnd).join(""));
    console.log(" ".repeat(at - lineStart) + "^");
    if (e.hint) console.log("HINT: " + e.hint);
  }
}
```

The `jed` CLI prints both the way psql does: a `LINE n:` excerpt with a `^` under the position, then
`HINT:  …`. When the error's table is in an attached database or `temp`, a `DATABASE:  …` line follows.

The rendered error message is unchanged — these fields are additive metadata alongside it.

## The raw `Value` path is still there

In Rust, pass `&[Value]` to the same methods to borrow raw parameters without cloning them.
Read a raw value with `row[0]` or take the entire vector with `row.into_values()`.
For bulk exports, iterate `rows.values()` to get a `Result<Vec<Value>>` for each
remaining row. This skips attaching column names to every row. Read the names
once with `rows.column_names()` before starting the loop.
TypeScript accepts
tagged values alongside native parameters and streams `Value[]` through `queryValues`. Go needs no separate method — a raw
`jed.Value` passes straight through the same variadic `Query` / `Exec` / `QueryRow` args (mixed freely
with native Go values), `Rows.Value(i)` reads a column back as its engine `Value`, and `Value.Scan`
converts one the way `Rows.Scan` does (plus `*jed.ArrayVal`, `*jed.RangeVal`, `*jed.JSONNode`, and
`*[]jed.Value` for a composite's fields). Either way the
raw path stays available for full fidelity: a rich type with no clean native counterpart in your
language (a `range`, a `jsonb`, a composite) round-trips losslessly as a `Value`, where the ergonomic
layer renders it to its canonical text. Reach for the raw `Value` when you need the engine value
itself; reach for the native ergonomic form — the recommended default — for everything else.

For an array parameter such as `$1::i32[]`, the [checked array constructors](../host-functions/#checked-arrays)
let you supply the lengths and lower bounds of every dimension along with the elements.

## Prepared statements

For a hot statement — a point lookup run thousands of times — jed offers an explicit **prepared
statement**: the SQL is parsed once, and its **resolved query plan is cached** and reused across
executes (planning dominates the latency of a trivial lookup, so this is the single biggest win for
high-frequency queries). Rust and Go prepared statements can be passed to the handle that should execute them.
TypeScript prepared statements stay in their execution worker and retain the database, session,
or transaction that prepared them; explicitly close them when finished.

- **Rust** — `db.prepare(sql)` → `session.query(&stmt, &params)` /
  `session.execute(&stmt, &params)` (also on `Database` and `Transaction`).
- **Go** — `db.Prepare(sql)` → `session.QueryPrepared(ctx, stmt, args...)` /
  `ExecPrepared` / `QueryRowPrepared` (also on `Database` and `Transaction`; the statement is safe
  to share across goroutines, each running it on its own session).
- **TypeScript** — `await session.prepare(sql)` → `await stmt.query(params)` or
  `await stmt.run(params)`. Every method accepts an array of native or tagged parameters. `await stmt.batch(bindings)` amortizes messaging across repeated
  executions without changing the surrounding transaction boundary. Finish with `await stmt.close()`.

The cache is transparent and always correct: a schema change (`CREATE`/`DROP`/`ALTER`) invalidates
it and the next execute re-plans; reusing a cached plan is by construction result- and
cost-identical to planning fresh, so a prepared statement never changes what a query returns — only
how fast it gets there.

### Plans see your values

Every execution is planned **as if its bound values were literals** — its *custom plan*. After
[`ANALYZE`](../../sql/statistics/), `WHERE status = $1` uses the most-common-value list and histogram
for the value you bind, exactly as `WHERE status = 1` would: a value in nearly every row can
choose a full scan while a rare one takes the index, from one prepared statement. The first planning
works out whether any estimate actually depends on a value:

- **Value-blind** statements — a primary-key or unique lookup like `WHERE id = $1`, or parameters
  that reach no statistics — keep one cached plan, so a hot point lookup still skips planning.
- **Parameter-sensitive** statements plan once per execution with their values, and remember the
  plans of up to 8 recent bindings, so a value you bind repeatedly is not planned again.

Unlike PostgreSQL, a statement never switches to a "generic" plan after some number of executions,
and there is no `plan_cache_mode`: the plan of an execution depends only on the statement, its
values, and the database — never on which values earlier runs happened to bind. `EXPLAIN` accepts
bound values and shows the plan they get.

## Cancellation

Go's `Query`, `QueryPrepared`, `Exec`, and `QueryRow` accept a `context.Context` on database,
session, and transaction handles. Keep that context alive while consuming the rows: cancellation
also interrupts engine work inside a long `Rows.Next()` after `Query` has returned. Check
`Rows.Err()` for SQLSTATE `57014`, and `defer rows.Close()` when you might stop early. The error
also supports `errors.Is(err, context.Canceled)` or
`errors.Is(err, context.DeadlineExceeded)`, while `errors.As` still finds its `*jed.EngineError`.
Waiting for the writer gate is cancelable too. Exhaustion
and terminal errors release the cursor automatically.

Cancellation remains best effort: it cannot interrupt a synchronous host callback or an
individual storage operation. Once commit work starts, cancellation cannot undo the commit or
turn its success into a cancellation error. Already-materialized results, including `RETURNING`
rows from a completed write, remain readable after cancellation.

In Rust, create a `CancellationToken` and pass a clone in `SessionOptions::cancel` or call
`session.set_cancellation(Some(token.clone()))`. Another thread can call `token.cancel()`.
A cursor keeps its token even after `session.set_cancellation(None)`. Cancellation during
iteration arrives as an `Err` item with SQLSTATE `57014`.

TypeScript's `run`, `get`, `all`, `query` and `queryValues` accept `{ signal }` after the parameter array, including
on prepared statements. Keep the signal alive while consuming rows: it also applies to later
batch fetches. For example, with an open `db` and the application's query in `sql`:

```ts
import { EngineError } from 'jed-ts'; // use 'jed-ts/browser' in a browser

const controller = new AbortController();
const timer = setTimeout(() => controller.abort(), 100);
try {
  const rows = await db.query(sql, [], { signal: controller.signal });
  for await (const row of rows) {
    console.log(row);
  }
} catch (e) {
  if (!(e instanceof EngineError) || e.code !== '57014') throw e;
  console.log('query canceled', e.cause);
} finally {
  clearTimeout(timer);
}
```

Async iteration closes the cursor on exhaustion, errors, or an early `break`. If you acquire a
cursor without iterating it, release it with `await rows.close()`. Node and isolated browsers can
signal atomic checkpoints; other browsers deliver cancellation when the execution worker yields.

Cancellation during execution fails an open transaction, which must then be rolled back. It is
best effort, checked periodically during scans, joins, and other execution loops rather than at
every expression. There is no fixed wall-clock response guarantee: sorting, individual scalar kernels,
host callbacks, and commit work can delay observation. Cancellation does not change completed-query
cost totals or deterministic cost limits.

## Go row mapping and application interfaces

`jed.MapRows(rows, mapper)` is a lazy, single-use iterator yielding `(value, error)`.
Use `jed.RowTo[T]` for a single column or `jed.RowToStructByName[T]` for struct fields.
Check each yielded error. Once iteration starts, completion, errors, and early loop exits
close the cursor. If you create the iterator but never consume it, close `rows` yourself.

```go
for issue, err := range jed.MapRows(rows, jed.RowToStructByName[Issue]) {
    if err != nil {
        return err
    }
    fmt.Println(issue.Title)
}
```

This is `iter.Seq2[T, error]`. The standard library's `slices.Collect` accepts
`iter.Seq[T]`, so it cannot consume this iterator directly. To build a slice, append values
in the loop after checking their errors. Jed does not provide an eager `CollectRows` helper.

Data-access helpers can define the smallest interface they use in the application's package:

```go
type rowQuerier interface {
    QueryRow(context.Context, string, ...any) *jed.Row
}

func projectName(ctx context.Context, q rowQuerier, id int64) (string, error) {
    var name string
    err := q.QueryRow(ctx, "SELECT project_name FROM projects WHERE id = $1", id).Scan(&name)
    return name, err
}
```

`*jed.Database`, `*jed.Session`, and `*jed.Transaction` all satisfy this interface.
`jed.Queryer` remains available for helpers that need all six ordinary and prepared query methods.
