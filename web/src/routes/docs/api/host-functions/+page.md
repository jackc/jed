<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Host functions — jed</title>
	<meta name="description" content="Register your own scalar functions over jed's built-in types: registered on the immutable Environment supplied at open/create, resolved and evaluated beside the built-in catalog. Exact-typed and cost-metered, with single-row, batch or lane kernels, a call context for metering and session inputs, and host aggregates." />
</svelte:head>

# Host functions

jed's built-in function catalog is **pure and side-effect-free** — that is what makes an untrusted
query safe to run. But an embedding host often has domain logic the engine will never ship: a pricing
rule, a scoring formula, a company-specific transform. You register those as **host scalar
functions** — your own code, callable from SQL by name, resolved and evaluated **beside** the
built-in catalog.

Rust's `HostFunction::new` accepts an iterable of argument types and a closure that implements
`Fn + Send + Sync + 'static`. The closure returns `jed::Result<Value>`.

A host registers functions on an **environment builder**, builds the **`Environment`**, and passes it
in the options of any constructor: `create` and `open` take it among the open settings, and
`create_memory` / `CreateMemory` / `createMemoryDatabase` in `MemoryOptions`. An environment is
immutable — it also carries the loaded Unicode and time-zone data and the random and clock sources —
so the set of functions is fixed for the handle's lifetime and shared into every session. One environment can serve many databases. Registering code never mutates
schema, and the function itself is never written to the file: a reopening host brings its own. Only
an index, `CHECK`, stored generated column or domain check that uses a host function records which
implementation it was built against (below).

For TypeScript, register functions in a module that exports `configure(builder)`, as shown below.
Registration runs inside the database's worker. Node loads the module from the trusted file URL
passed as `extensionModule` to `await createDatabase(path, ...)`,
`await createMemoryDatabase(...)` or `await openDatabase(path, ...)`.
Browser applications import it into a custom worker, using the public helper shown below.
Application closures and `Environment` instances cannot cross the worker boundary.

For the examples, save [`issue-tracker.sql`](../../sample-database/) in your working directory.
Examples that add tables load it into memory first. Those that open `tracker.jed` use the file
from [Opening a database](../opening-a-database/) with the original priorities. The first
example adds a service charge to an issue, then calculates a discount.

For Node.js, save each registration module under the filename in its first comment.
Copy the commented Node application code into a second file alongside it, remove the
leading `//` from each line and run that file.

<CodeTabs topic="host-functions" />

<span id="browser-registration"></span>

## Browser registration

Import your registration module into a worker and call the startup helper at the module's top
level:

```ts
// database-worker.ts
import { startDatabaseWorker } from 'jed-ts/browser/worker';
import { configure } from './discount.ts';

startDatabaseWorker({ configure });
```

Supply a factory when creating or opening the database. Keep `new Worker(new URL(...))` directly
in the factory so your bundler can discover the worker entry point. The example creates
a fresh browser database. Serve `issue-tracker.sql` next to the application page.

```ts
import { createDatabase, openDatabase } from 'jed-ts/browser';

const workerFactory = () =>
  new Worker(new URL('./database-worker.ts', import.meta.url), { type: 'module' });

const seed = await fetch('issue-tracker.sql');
if (!seed.ok) throw new Error('Could not load the issue tracker');
const db = await createDatabase('tracker.jed', { workerFactory });
try {
  await db.executeScript(await seed.text());
  console.log(await db.get('SELECT discount(1250, 15) AS sale')); // { sale: 1063n }
} finally {
  await db.close();
}

// Bring the same registrations when reopening the file.
const reopened = await openDatabase('tracker.jed', { workerFactory });
await reopened.close();
```

The factory must create a **fresh dedicated worker** for each database handle. Jed owns it,
terminates it after close or initialization failure, and rejects reuse with `PROTOCOL`.
Omitting `workerFactory` uses the ordinary package worker with no custom functions.

Call `startDatabaseWorker` once, synchronously. It installs the message listener immediately and
awaits `configure(builder)` before building the environment and opening storage. Configuration
can load data asynchronously; scalar and batch SQL kernels remain synchronous. A configuration
error rejects `createDatabase`, `createMemoryDatabase` or `openDatabase` and releases the worker.

The `jed-ts/extension` entry point exports `EnvironmentBuilder`, `SessionKey`, `HostFunctionSpec`,
`HostKernel`, `HostBatchKernel`, `Value`, `intValue`, and `Decimal` for registration code. A module
using these imports can also serve Node's `extensionModule`, provided its other imports support
both hosts. Importing the entry point alone does not start a worker.

Functions can capture variables in their **worker module**. They cannot capture variables from
the application thread, and changing an application variable does not change worker state. Pass
per-query inputs as SQL parameters and per-session inputs as [session bindings](../session-bindings/).
Calls run directly in the worker, without a callback to the application thread.

## A function's shape

Each registered function carries a name, an **exact scalar argument signature** (or a
[generic one](#generic-signatures), optionally with [named parameters, defaults or
VARIADIC](#call-notation)), a scalar result type, a kernel, and four declarations:

- **`cost`** — a non-negative static weight, charged once per call. This is the load-bearing one: it
  is **guarded against a session's `max_cost`**, so a heavy host function aborts `54P01` *before its
  kernel runs*. The planner counts it too: a `WHERE` condition over an expensive function is checked
  after the cheaper conditions beside it, and plan estimates include it. This admits the declared work under the [cost ceiling](../resource-limits/); the host
  remains responsible for the kernel's actual work and memory use. (Defaults to `1`.)
- **`volatility`** — `immutable` / `stable` / `volatile` (PostgreSQL's notion). An **`immutable`**
  function may back a persisted index (below) and is computed once at planning when its arguments
  are constants; any but a `volatile` one is computed once per scan when its arguments are constants
  or parameters, so `addr << network($1)` can use a GiST index as a built-in call would. Any but a
  `volatile` function may also run inside jed's faster column-at-a-time paths, which can evaluate
  it on rows a later step discards. Defaults to `volatile` (the safe assumption).
- **`traps`** — whether the function may raise an error (defaults to `true`). Declaring it `false`
  (Go `WithTraps(false)`, Rust `.traps(false)`, TS `traps: false`) promises the kernel never fails
  for any arguments of its declared types, so the planner may run a `WHERE` or `ON` condition over
  it earlier — on one table's rows as they are read, or inside a subquery in `FROM` — as it does a
  built-in function that cannot fail. A `volatile` function is never moved.
- **`preserves_equality`** — whether equal arguments always give equal results (defaults to
  `false`). With `traps` false, declaring it (Go `WithPreservesEquality(true)`, Rust
  `.preserves_equality(true)`, TS `preservesEquality: true`) also lets such a condition move into a
  subquery that groups, uses `DISTINCT`, a window or a set operation.

A host operator and a registered cast take all four from their function. jed trusts the
declarations: a function declared unable to trap that does raise can fail a query that, as written,
would never have called it on that row, and a false `preserves_equality` can change which rows a
grouped or `DISTINCT` subquery returns. Neither affects constant folding, which reads only
`volatility`.

Two behaviors are guaranteed and free:

- **Strict by default.** A NULL argument makes the result NULL **without running the kernel** — the
  kernel never sees a NULL, so it can read its arguments as concrete typed values. Every argument is
  still evaluated first, as in PostgreSQL, so an error in a later argument is raised. A function
  declared **non-strict** (PostgreSQL's `CALLED ON NULL INPUT`; Go `WithStrict(false)`) receives
  its NULL arguments instead (below).
- **Result-type checked.** A kernel that returns a value not matching its declared result type is
  caught (`22000`), so a misbehaving host function cannot leak a wrong-typed value into jed's strict
  type system. An integer result must also fit its declared width: a function declared to return
  `i32` that returns `2^40` raises `22003` (`value out of range for type i32`) on that row.

<span id="call-context"></span>

## The call context

Every kernel receives a **call context** as its first parameter (Go `ctx *jed.HostContext`, Rust
`ctx: &mut HostContext`, TypeScript `ctx: HostContext`; the methods below are `charge`,
`reserve_scalar`/`reserveScalar` and so on there, and TypeScript's throw instead of returning). It is
how your code reaches what jed's own functions use, and nothing else — no catalog, no tables:

| Go | What it does | Who may call it |
|---|---|---|
| `ctx.Charge(units)` | adds `units` to the statement's [cost meter](../resource-limits/) and checks the ceiling: past it, returns `54P01` (or `54P02` for the session's lifetime budget) | any function |
| `ctx.ReserveScalar(bytes)` | reserves bytes against the statement's `max_scalar_bytes` before you build a large value: past it, returns `54P04` | any function |
| `ctx.CheckCancel()` | returns `57014` once the statement is canceled | any function |
| `ctx.TimeZoneOffset(micros)` | the session time zone's offset from UTC, in seconds, at an instant (a `timestamptz`'s microseconds); charges one unit, as jed's own zone lookups do | `stable` or `volatile` |
| `ctx.Collation()` | the call's input collation: the collation its text arguments carry (`"C"` when none, `""` when no argument is text); `42P22` when two arguments disagree | `stable` or `volatile` |
| `ctx.TransactionTime()` | the transaction's clock, the instant `now()` returns (microseconds since 1970) | `stable` or `volatile` |
| `key.Get(ctx)` | reads a typed [session binding](../session-bindings/) and runs the key's initializer on first use if needed | `stable` or `volatile` during execution |
| `ctx.RandomFill(buf)` | fills `buf` from the environment's random source, the one `uuidv4()` uses, so an injected seeded source makes the function reproducible | `volatile` |

Return any error a method gives you; a kernel that ignores one still fails with it. Charge as the
work proceeds and a long call stops part-way when it reaches the ceiling — the declared `cost` is
charged before the call, `Charge` during it. Use whole units that depend only on the arguments, so
the same call costs the same every time.

**Volatility** controls which inputs a kernel can read. An `immutable` function that reads a
session key, the time zone, the collation or the clock fails with `38004`
(`reading_sql_data_not_permitted`). Drawing random bytes requires `volatile`. These checks protect
index keys and constant folding, which rely on the `immutable` declaration. An aggregate defaults
to `immutable` (Go `WithVolatility`), and its step and final read under that declaration.

jed reuses the context across calls. Never keep it after the call returns. When computing a batch
ahead of time, jed switches to row-by-row execution if the kernel would charge work, reserve
memory, initialize a session key, read the time zone or draw random bytes. This keeps charges
and initialization in the same order as a single-row kernel.

**Cost by argument size.** A function whose work grows with its input can declare a cost per byte
of its arguments instead of charging as it goes (Go `WithSizeCost(perByte)`): jed charges
`perByte` units per byte of the argument values (a string's bytes, a fixed-width value's width),
on top of the declared `cost`, and checks the ceiling **before** the kernel runs. A NULL argument
contributes nothing.

**NULL arguments.** A non-strict function's row kernel receives the NULL value (`args[i].IsNull()`
in Go), and a batch kernel finds it in the column; every row is sent. A lane kernel receives the
type's zero in the lane and a NULL mask beside it (Go `Lane.Nulls`, Rust `ctx.lane_nulls(j)`,
TypeScript the kernel's fourth parameter `nulls[j]`: absent when no row is NULL, else set at each
NULL row). A lane kernel cannot return NULL: register a row or batch kernel for a
function that must. A registered cast stays strict whatever its function declares; an aggregate is
strict unless it declares otherwise (below). jed never treats a non-strict call as NULL for a NULL argument,
so `WHERE f(x) = 0` keeps the rows of an outer join's missing side when `f(NULL)` is `0`.

## Batch kernels

A kernel can take one row at a time, as above, or a **whole column of rows per call**. A batch
kernel receives its arguments **column-major** — `args[j][i]` is argument `j` of row `i`, never
NULL unless the function is non-strict — and appends one result per row, in order, to an output column. To fail, it stops at the
failing row and raises; the results it already appended mark which row that was, so the error is
reported for exactly the row a one-row kernel would have failed on.

Both forms behave identically from SQL — same rows, same cost, same errors in the same order. The
difference is how often your code is entered: jed calls a non-`volatile` batch kernel once per chunk
of rows, then replays the row-by-row evaluation against those results. It does this

- in a **projection** over a filtered, joined, grouped, or sorted result, up to 1,024 rows at a
  time;
- in a **streaming primary-key scan** — `SELECT f(x) FROM t ORDER BY id`, a key range, or a key
  `IN` list — for both the projection and the `WHERE` clause (jed reads up to 64 rows ahead of the
  scan to form the chunk);
- in the output of a **streaming sort** (`ORDER BY` a non-key column), also up to 64 rows at a time;
- over rows already in hand: `UPDATE … SET` and `MERGE … UPDATE SET` (a call that reads only the
  source row), `RETURNING`, a `WHERE` over rows already read (a join's included), an aggregate's
  argument (without `FILTER`), and a registered cast applied to many values.

A call is batched when it is a projection item or `WHERE` predicate itself, or sits beneath only
casts, arithmetic, comparisons, unary minus, `NOT`, or `IS [NOT] NULL` — `f(x) + 1` and
`WHERE f(x) > 10` batch — and its arguments are columns, constants, or parameters. A call under
`CASE`, `COALESCE`, `AND`/`OR`, or another function's arguments is called one row at a time. That
matters most when a call crosses a language boundary — a binding that wraps jed in another language
pays the crossing once per chunk instead of once per row. A single-row kernel is always called one row
at a time, exactly on the rows the query evaluates — batching it would save nothing — and so is a
`volatile` batch kernel, so its calls happen exactly as a one-row kernel's would. So is a function
with **no arguments**: its batch kernel receives no columns to learn a row count from, so jed always
hands it exactly one row, and it appends exactly one result.

Because jed may compute a chunk ahead of the rows it emits, a batch kernel can run on rows a query
never returns — the tail of a chunk after a `LIMIT` is satisfied, a row the `WHERE` clause rejects,
or a row after an earlier error. Your kernel must be a plain per-row map: result `i` depends only on
row `i`'s arguments; an error it raises for a row the query never evaluates is discarded. With a
`LIMIT`, the read-ahead never goes past the rows the limit can still return. On a session with a
cost ceiling, the chunk is capped at what the remaining budget could pay for at the declared `cost`,
so the speculation stays bounded.

jed reuses the argument and result storage it hands a kernel from one call to the next. Read the
arguments and fill the results during the call; do not keep a reference to either afterwards.

<span id="lane-kernels"></span>

## Lane kernels

A batch kernel still receives one boxed value per row. A **lane kernel** receives each argument as
a **typed column** instead — in Go, a `[]int64` for an `i64` argument, a `[]float64` for an `f64`,
one byte slice holding every row's bytes for a `text` or `bytea` — and writes each row's result
into a typed output column jed has already sized for the batch. The loop over plain slices is what a
compiler can optimize, with no value built per row.

The column's form follows the type's [layout class](../host-types/): `boolean` as booleans; the
integers, `date`, `timestamp`, `timestamptz`, `time` and integer host types as integers (a date is
its days since 1970-01-01, a timestamp its microseconds); `real` and `double precision` as floats;
`uuid` and fixed-width host types as bytes with a stride; `text`, `bytea` and other
variable-width types as one byte slice with the offset where each row ends. `interval`, `numeric`
and `jsonb` have no lane form: registering a lane kernel over one is `22023`.

To fail, a lane kernel names the row (`&jed.LaneError{Row: i, Err: err}` in Go): the rows before it
stand, and the statement fails at that row, exactly as with a batch kernel. Strictness, cost and
error order follow the batch rules above.

Write an `immutable` lane kernel so that its result depends only on its inputs. The number of
invocations can vary. For example, in `SELECT sum(ratio(x,y)), avg(ratio(x,y)) FROM readings`,
jed can compute a floating-point result once per chunk for both aggregates. Each occurrence
still pays its declared cost. This reuse requires a complete successful result and excludes
`stable` and `volatile` functions.

<CodeTabs topic="host-function-lanes" />

<span id="aggregates"></span>

## Aggregates

A host can also register an **aggregate**, the counterpart of PostgreSQL's `CREATE AGGREGATE`
(in Go, `NewHostAggregate` and `RegisterAggregate`). It declares its argument types, a **state
type**, a result type, and a **step** function `(state, row) → state`. Two parts are optional: an
**initial state**, and a **final** function `state → result`. The state is an ordinary SQL value
of its declared type. jed folds each group's rows into it, which is how it can store, measure and
spill a group's state like a built-in aggregate's.

By default the step is **strict**, with PostgreSQL's rules:

- A row with a NULL argument is skipped: the step is not called and nothing is charged.
- With no initial state, the group's first row becomes the state without a step. The first
  argument must then have the state type; registration rejects the aggregate otherwise (`22023`).
- A step may return NULL. The group's result is then NULL, and the step is not called again for
  that group.
- At the end, the result is final(state), or the state when there is no final function. A NULL
  state gives NULL without calling final. A group with no rows ends in the initial state, so
  `agg(x)` over no rows is final(initial), the initial state, or NULL.

A host aggregate is called anywhere a built-in aggregate is: a plain or grouped query, grouping
sets, `HAVING`, `FILTER`, `DISTINCT`, `ORDER BY` inside the call, and `OVER` as a window aggregate.
It resolves together with the built-in aggregates of its name, by the same rules as a host function
(an exact match first, then the cheapest conversion, a tie going to the built-in), so a host `sum`
over a [host type](../host-types/) of your own overloads the built-in `sum` without hiding it. Each
step charges the declared **cost**. An aggregate whose result depends on the order rows reach the
step declares that it is **order-dependent**. Give such an aggregate an `ORDER BY` inside the call,
or a window's `ORDER BY`, to fix the order. The step may also take lanes, as a lane kernel does (in
Go, `NewHostLaneAggregate`).

A **host scalar and a plain host aggregate can share a name** when they accept different
argument counts. In the example below, `tags('#', id::text)` prefixes one value and the outer
`tags(… ORDER BY id)` collects issue numbers by project. Only the outer call groups rows.
The same scalar can be used in `WHERE` or a `CHECK`.

jed checks every argument count that the scalar accepts, including defaults and variadic
calls. Overlap fails with `42723` in either registration order, even when the argument types
differ. For example, a two-argument scalar with a default for the second argument would
conflict with a one-argument aggregate. Built-in names, SQL definitions, window functions,
set-returning functions and ordered-set aggregates keep one kind per name.

A host aggregate whose result type is `text` carries its arguments' collation. A state or result
value of the wrong type raises `22000` or `22003`. A host aggregate cannot appear in `WHERE`, a
`CHECK`, a `DEFAULT`, an index expression or a generated column, so it never becomes part of a
stored dependency.

<CodeTabs topic="host-aggregates" />

### More aggregate options

A host aggregate also takes PostgreSQL's other aggregate options (shown with Go's names; Rust and
TypeScript use the same words in their own idiom, `.strict(false)` and `strict: false`):

- **Non-strict** (`WithStrict(false)`): the step is called for every row, NULL arguments included,
  starting from the initial state or, without one, from a NULL state; the final function sees the
  state the group ends in, NULL included; and `DISTINCT` keeps one NULL.
- **No arguments**: an aggregate declared with no argument types is called `name(*)`, as `count(*)`
  is; `name()` is `42809`.
- **Polymorphic** argument, state and result types (`anyelement`, `anycompatible`,
  `anycompatiblearray`, …), bound per call as a polymorphic function's are. A state or result type no
  argument binds is `42P13`.
- **Volatility** (`WithVolatility`): a `stable` aggregate's step and final can read the call's input
  collation, session bindings, the session time zone and the transaction clock through their context.
- **Keeps its inputs** (`KeepsInputs()`): an aggregate whose state holds every row it is given, as
  `array_agg`'s does, is charged for them against the query memory limit. A function or kernel a
  SQL `CREATE AGGREGATE` may use as its transition declares the same with `WithKeepsInputs(true)`
  (Go; on `HostFunction` or `Kernel`), so the SQL aggregate is charged alike.
- **A moving implementation** (`WithMoving(stateType, step, inverse)`, with `WithMovingInitial` and
  `WithMovingFinal`): over a window frame whose start moves (`ROWS BETWEEN 2 PRECEDING AND CURRENT
  ROW`), jed removes each row leaving the frame with the inverse instead of folding the frame again,
  as PostgreSQL's `MSFUNC`/`MINVFUNC` do. The results are the same; the work is less. An inverse that
  returns NULL makes jed fold the frame again, and a moving step that returns NULL is `22004`.

<CodeTabs topic="host-aggregate-extras" />

<span id="ordered-set-aggregates"></span>

### Ordered-set aggregates

An aggregate can also be an **ordered-set aggregate**, called as `percentile_disc` is:
`name(direct…) WITHIN GROUP (ORDER BY aggregated…)`. Go
`NewHostOrderedSetAggregate(name, directArgs, aggregatedArgs, state, result, step)` registers one
(Rust `HostAggregate::ordered_set`, TypeScript `orderedSet: true` with `directArgs`):

- The step folds the **aggregated** arguments, and jed feeds it each group's rows **sorted by the
  `WITHIN GROUP` keys** — ascending or descending, `NULLS FIRST` or `LAST`, collations included. The
  sort is the one `array_agg(x ORDER BY x)` uses: it counts toward the query's memory limit and
  spills to disk with the group. The step cannot tell the direction; a kernel that depends on it
  assumes one.
- The **direct** arguments are evaluated once per group and passed to the final function,
  `WithOrderedSetFinal(func(ctx, state, direct []Value) (Value, error))`. Under a strict aggregate a
  NULL state or direct argument gives NULL without calling it. Without one, the result is the state.
- `Hypothetical()` declares a hypothetical-set aggregate, as `rank(x) WITHIN GROUP (ORDER BY …)` is:
  the last direct arguments must have the aggregated arguments' types (`42P13`). As in PostgreSQL it
  is only a declaration: the hypothetical row reaches the final function as direct arguments.
- An ordered-set aggregate takes a row step, no `WithFinal` and no moving implementation (`22023`).
  Called without `WITHIN GROUP` it is `42809`, as `WITHIN GROUP` on a plain aggregate is; `OVER` is
  `0A000`. A name is a plain or an ordered-set aggregate, not both (`42723`).
- A state may be an array, as here, or a range type. SQL defines the same with `CREATE AGGREGATE
  name (direct ORDER BY aggregated)` ([Aggregates](../../sql/aggregates/#ordered-set)).

<CodeTabs topic="host-ordered-set-aggregates" />

<span id="engine-kernels"></span>

## Engine kernels

A function over a [host type](../host-types/) often computes exactly what a built-in does: adding
two `money` values held as cents is `i64 + i64`. Instead of a callback, such a function can **name
an engine kernel** — the compiled routine jed's own built-in runs (in Go,
`NewEngineKernelFunction("money_add", []string{"money", "money"}, "money", "int64_add")`; in Rust
`HostFunction::engine_kernel(…, "int64_add")`; in TypeScript `engineKernel: "int64_add"` in place of
a kernel). The call
is then evaluated as the built-in is: the same speed and cost, constant-folded the same way, with no
call into host code. An integer kernel over a host type returns that type, so an overflow is
*value out of range for type money*.

The kernels are listed by `jed.EngineKernels()` (Rust `engine_kernels()`, TypeScript
`engineKernels()`): the integer arithmetic for each width (`int16_add`,
`int32_mul`, `int64_div`, … for `add`, `sub`, `mul`, `div`, `mod`, `neg`, `abs`), the text
functions `text_lower`, `text_upper`, `text_length`, `text_concat`, `text_btrim`, `text_ltrim`,
`text_rtrim` and `text_substr`, and the kernels of jed's built-in scalar functions (`float_abs`,
`decimal_sqrt`, `text_lpad`, `timestamptz_to_char`, `uuid_v7`, …). The sequence functions and the
regular-expression `substring` stay unlisted. Each has a **contract**. An integer kernel takes host
types of its [layout class](../host-types/) (`int32_add` takes any `int16`- or `int32`-class type;
`int64_add` any `int16`-, `int32`- or `int64`-class type, widening a narrower operand exactly as
PostgreSQL's `int28pl` does). A text kernel takes `text` only. A parameter may also name a **family** the kernel accepts in every
member (`family:float` for `float_abs`), with a `promoted` result: the call computes at its
argument's type. Registering a function whose argument or result types break the contract fails
with `22023`; naming an unknown kernel fails with `42883`.

The function's volatility, strictness and planner facts are the kernel's. You may restate one, but
it must match: declaring a different fact fails with `22023`, whether it is weaker, such as
`WithVolatility(jed.VolatilityStable)` on the immutable `int64_add`, or stronger, such as
`WithTraps(false)` on `int64_add`, which can overflow. You may not declare a cost either, because
the kernel charges the built-in's (also `22023`). Bind an operator to the function as to any host
function.

An **aggregate** can name one of jed's aggregate kernels the same way (Go
`NewEngineKernelAggregate("total", []string{"money"}, "decimal", "int64_sum")`; Rust
`HostAggregate::engine_kernel("total", vec!["money"], "decimal", "int64_sum")`; TypeScript
`registerAggregate({ name: "total", args: ["money"], result: "decimal", engineKernel: "int64_sum" })`). The aggregate then
runs the built-in's accumulator: `total(m)` sums `money` exactly as `sum(i64)` does, with the same
cost, `DISTINCT`, `FILTER`, `ORDER BY` and window forms. The aggregate kernels are the built-in
aggregates' (`star_count`, `any_count`, `int64_sum`, `integer_avg`, `float_var_pop`, `any_min`,
`any_array_agg`, `text_string_agg`, …; `EngineKernels()` marks them `Aggregate`). A slot either
names a type the kernel's slot accepts, a **family** whose every member it accepts
(`family:integer` for `integer_avg`, as the built-in `avg` takes every integer width), or the kernel's own pseudo-type (`anyelement` for `any_min`, whose result is the argument's
type). An aggregate naming a kernel declares no step, initial
state, final function or cost (`22023`), and may not return a host type (`0A000`). A database
defines the same aggregate in SQL with
[`CREATE AGGREGATE total(money) (KERNEL = 'int64_sum')`](../../sql/aggregates/#kernel), checked
alike.

<CodeTabs topic="host-engine-kernels" />

<span id="generic-signatures"></span>

## Generic signatures

A function can take more than one exact type per argument, with the same signature language jed's
own functions use:

- **A family**: `family:integer` takes every integer width at no conversion cost, as a built-in such
  as `abs` does, and the kernel receives the argument as its own type. `family:float` takes `f32`
  and `f64`.
- **A polymorphic type**, PostgreSQL's: `anyelement` (any one type), `anyarray` (an array, binding
  its element type), `anyrange` (a range, binding its subtype), `anyenum` (an enum value),
  `anycompatible` and `anycompatiblearray`. Every `anyelement`, `anyarray`, `anyrange` and
  `anyenum` argument of a call must bind the same type; the `anycompatible` arguments are converted
  to their common type, as `COALESCE` does. An untyped `NULL` or string literal takes the bound
  type.
- **An array or range type**: `text[]`, `i64[]`, `int8range`. An `i32[]` argument fills an `i64[]`
  parameter, its elements widened.

The result is a fixed type (arrays and ranges too), `promoted` (the common type of the family
arguments), `same_as_input` (the first argument's type, or `same_as_input:2` the second's), or a
polymorphic type read back from the call: `anyelement` from an `anyarray` argument is its element
type, `anyarray` from an `anyelement` argument the array of it. As with any host function, the
result your kernel returns is checked against the type the call decided.

A call whose arguments bind inconsistently (`f(1, 'x'::text)` for `f(anyelement, anyelement)`)
finds no function, `42883`; a call whose polymorphic arguments are all untyped is `42804`
(*could not determine polymorphic type*). A result the arguments cannot decide, such as an
`anyelement` result with no polymorphic argument, is `42P13` at registration. When an exact and a
generic overload both fit a call equally well, the one whose parameters more of the arguments match
exactly wins. A generic function may back an index, a `CHECK`, a stored generated column or a domain
check under the same rules as any other (below): the file records it by its parameter spellings
(`family:integer`, `anyelement`, `i64[]`) and result rule, so a reopen matches it only against a
function registered with the same ones, and each call still binds its types per row.

A [host operator](../host-types/) can bind a function whose arguments and result
are all fixed scalar or array types. For example, `inet[]` fixes the element type
at registration, while `anyarray` leaves it to the call. Casts and lane kernels
require concrete scalar types. Engine kernels also accept family parameters as
described above.

<span id="checked-arrays"></span>

### Returning arrays with custom bounds

The `zero_based(anyarray)` function below keeps the array's dimensions and elements
and starts every subscript at zero. For a two-by-two grid holding `1, 2, 3, 4` in
row-major order, `[1][0]` selects the first element of the second row, `3`.

Use a checked constructor for multidimensional arrays or custom lower bounds.

| Core | Constructor |
| --- | --- |
| Go | `(jed.ArrayVal{Dims: dims, Lbounds: bounds, Elements: values}).Value()` returns a value and an error. |
| Rust | `Value::Array(ArrayVal::try_new(dims, bounds, values)?)` propagates any construction error. |
| TypeScript | `arrayValueWithShape(dims, bounds, values)` returns a value or throws an `EngineError`. |

Supply the lengths from the outermost dimension to the innermost, one lower bound
per dimension and a flat list of elements. Each length must be positive and their
product must equal the element count, including `NULL`s. For an empty array, pass
three empty lists. An inconsistent shape raises `2202E`.

Arrays can have up to six dimensions and 134,217,727 elements.
Each lower bound and its sum with the length must fit in a signed 32-bit integer.
Exceeding these limits raises `54000`.

The constructor checks the shape. When you bind the value to a parameter or
return it from a function, jed checks its elements against the expected type.
Treat shared inputs as immutable after construction.

In [`tracker.jed`](../opening-a-database/), issue 8 has two assignees. The example passes
their IDs to `last_item` in ascending order and gets back `18`, a `bigint`.

<CodeTabs topic="host-generic-functions" />

<span id="call-notation"></span>

## Named parameters, defaults and VARIADIC

A function can take PostgreSQL's call notation, as jed's own `make_interval`, `jsonb_set` and
`concat` do:

- **Parameter names** (Go `WithParamNames`, Rust `.param_names`, TypeScript `paramNames`): a call may pass arguments by name, `f(b => 2, a => 1)`, or
  mix the two, positional ones first. An empty name leaves its parameter positional-only.
- **Defaults** (Go `WithDefaults`, Rust `.defaults`, TypeScript `defaults`): constant values for the last parameters. A call may omit those
  arguments — trailing positional ones, or any named one — and the kernel receives the default.
- **`VARIADIC`** (Go `WithVariadic`, Rust `.variadic()`, TypeScript `variadic: true`): the last parameter is an array (`T[]`, `anyarray` or
  `anycompatiblearray`). A call passes one or more trailing arguments, which the kernel receives
  collected into one array of their element type, or an array directly with the `VARIADIC` keyword:
  `csv(1, 2, 3)` or `csv(VARIADIC ARRAY[1, 2, 3])`.

The kernel always receives its parameters in declared order. Registration checks the declarations as
`CREATE FUNCTION` does: a name list of the wrong length, a repeated name, or a `VARIADIC` parameter
that is not an array is `42P13`; a default of another type is `42804`, and a default for a family or
polymorphic parameter `0A000`. A call follows PostgreSQL's rules: a repeated name or a positional
argument after a named one is `42601`; a name the function lacks, or a required argument left out,
finds no function (`42883`); a named call never reaches a variadic function; and when two functions
take a call alike — `f(i64)` beside `f(i64, i64 DEFAULT 1)` called `f(1)` — it is ambiguous
(`42725`), except that a function taking the arguments as declared wins over a variadic one.

A bare string literal is read by an array or range parameter's input, as PostgreSQL reads it:
`f('{1,2,3}')` for an `i64[]` parameter, `g('[1,5)')` for an `int8range` one.

The example formats the `bug` label in [`tracker.jed`](../opening-a-database/) three
ways with the same function. It also combines label names into a comma-separated list.

<CodeTabs topic="host-call-notation" />

<span id="typed-kernels"></span>

## Typed kernels, prepare hooks and VARIADIC "any"

**Argument types.** A kernel can ask what types its call resolved to, as a PostgreSQL C function asks
with `get_fn_expr_argtype`: `ctx.ArgType(i)` and `ctx.ResultType()` return a `TypeInfo` with the
type's `Kind()` (scalar, array, range, composite, enum), its `Name()` (`i64`, `text[]`, `i64range`,
an enum's or composite's name), a host type's `ComponentID()`, an array's element or a range's
subtype (`Elem()`), a composite's fields (`NumFields`, `FieldName`, `FieldType`) and an enum's labels
(`NumLabels`, `Label`). For a generic parameter (`anyelement`, a family, `"any"`) that is the type
the call bound, so a `NULL::mood` argument still tells the kernel its enum. A domain reads as its
base type. Reading types allocates nothing. The methods are named in each core's idiom: Rust
`ctx.arg_type(i)` / `result_type()` / `variadic()` and `TypeInfo::kind()`, TypeScript
`ctx.argType(i)` / `resultType()` / `variadic()` and `typeInfo.kind()`.

**Prepare hooks** (Go `WithPrepare`, Rust `.prepare(…)`, TypeScript `prepare:`). A hook runs once per call per statement, before any row, with the
call's types and its constant arguments (`ctx.ConstArg(i)`: a literal, `NULL` or default; a column
or bind parameter is absent), and returns a state the kernel reads with `ctx.Prepared()` — a pattern
compiled once instead of on every row. The hook may `Charge`; its units reach the statement's cost
once, when the call first runs, so a call no row reaches costs nothing. Its error is raised there
too, never while the statement is planned: `SELECT f(s, 'bad') FROM t WHERE false` succeeds. A hook
cannot reserve memory, read the clock or draw random bytes (`0A000`).

**`"any"` and `VARIADIC "any"`.** An `"any"` parameter takes an argument of any type as it is, with
no conversion; a bare string literal or `NULL` arrives as `text`, and an untyped bind parameter is
`42P18`. A last `"any"` parameter with `WithVariadic` takes one or more trailing arguments, each
passed to the kernel as its own argument of its own type — PostgreSQL's form for `concat` and
`format`. With the `VARIADIC` keyword the kernel receives one array instead, and `ctx.Variadic()`
reports it; the argument must be an array (`42804`).

<CodeTabs topic="host-typed-kernels" />

<span id="named-kernels"></span>

## Named kernels and CREATE FUNCTION

Everything above **preloads** a function: it exists in every database the environment opens, and its
signature is fixed before any database does, so it cannot name a database's own enum, composite or
domain types. A **named kernel** is the other way. `RegisterKernel` registers code under a
component-qualified name (`myapp.status_label`) with a **contract** — each slot a type (`i64`), a
family (`family:integer`), a polymorphic pseudo-type (`anyelement`), a layout class, or a **shape** a
database type must have: `KernelEnum` (exactly these labels), `KernelComposite` (these fields by name
and type) or `KernelDomain` (a domain over this base) — and with the same facts as a host function
(volatility, strictness, traps, cost) plus a version. SQL then defines functions over it, stored in the
database file:

```sql
CREATE FUNCTION status_label(order_status) RETURNS text
  LANGUAGE internal AS 'myapp.status_label' IMMUTABLE;
```

The definition is checked against the contract when it is created (`22023` if the enum's labels are
not the kernel's), and its facts are the kernel's: a clause may restate one and must match. One kernel
may back several definitions, reading its bound types from the [call context](#typed-kernels). A
definition binding an application kernel needs the session's `allow_host_kernels` as well as
`allow_ddl`; one binding a jed kernel (`AS 'int64_add'`) needs only `allow_ddl`. A file opens without
its kernels, and a call of a function whose kernel is missing, or registered at another version, is
`XX002`. A function registered with `RegisterFunction` has no kernel name SQL can use, so registering
by name is the opt-in. See [Functions](../../sql/functions/) for the DDL. Rust registers one with
`builder.register_kernel(Kernel::new(…))` and TypeScript with `b.registerKernel({ … })`.

<CodeTabs topic="host-named-kernels" />

<span id="set-returning"></span>

## Set-returning functions

A host function can return a **set of rows** and be used as a table in `FROM`, as PostgreSQL's
`RETURNS SETOF` and `RETURNS TABLE` functions are. Its kernel returns a **row stream**
(`HostRows`): jed calls `Next` for one row at a time, only as far as the query needs, and `Close`
exactly once when it is done — so a `LIMIT`, or a reader that stops early, stops the work, and the
kernel never has to build its whole result. A nil stream is an empty set.

- `NewHostSetFunction(name, args, "t", k)` returns `SETOF t`: one column, named by the table alias
  or the function. `t` may be polymorphic (`anyelement`), decided by the call.
- `NewHostTableFunction(name, args, []HostColumn{{Name: "a", Type: "t"}, …}, k)` returns
  `TABLE(a t, …)`: the named columns, in order.
- A result of `"record"` lets each call declare its columns:
  `FROM f(1) AS r(a i64, b text)`. The kernel reads them from `ctx.ResultType()`.

A set function is called only in `FROM` — implicitly `LATERAL`, so `FROM t, f(t.x)` calls it once
per row of `t` — and takes a column alias list (`AS r(x, y)`). Like jed's own `generate_series`, it
is not called in the select list (`42883`) or under `WITH ORDINALITY` (`42601`). A strict function
with a `NULL` argument returns no rows without calling the kernel.

Each row charges the function's declared **cost** (`WithCost`, default 1) on top of jed's own
per-row charge, and the statement can be cancelled between rows. `WithRows(n)` declares how many
rows a call usually returns (PostgreSQL's `ROWS`, default 1000), the planner's estimate shown by
`EXPLAIN`. A row of the wrong width or with a value of the wrong type is an error (`22000`).
`NewSetKernel` registers a set-returning [named kernel](#named-kernels), which SQL binds with
`CREATE FUNCTION … RETURNS SETOF t` or `RETURNS TABLE (…)` and an optional `ROWS n` (Rust
`HostFunction::set_returning` / `Kernel::set_returning`, TypeScript `setKernel`).

<CodeTabs topic="host-set-functions" />

<span id="window-functions"></span>

## Window functions

A host function can be a **window function**, called with `OVER` as `row_number` or `lag` is.
`NewHostWindowFunction(name, args, result, k)` registers one: jed calls the kernel once for each
row of each window partition, in the window's order, and the kernel reads the partition through a
`HostWindow` — PostgreSQL's window API:

- `PartitionRowCount()` and `CurrentPosition()` (0 for the first row);
- `ArgCurrent(arg)`, and `ArgInPartition(arg, offset, seek)`: an argument's value `offset` rows
  from the current row (`WindowSeekCurrent`), the partition's first row (`WindowSeekHead`) or its
  last (`WindowSeekTail`) — `NULL` and `ok == false` past either end;
- `PeerGroup()` and `RowsArePeers(a, b)`: rows equal on the window's `ORDER BY` (every row, without
  one);
- `PartitionState()` / `SetPartitionState(v)`: a value kept across the partition's rows.

A function declared `WithFrameSensitive(true)` may also read the current row's frame —
`ArgInFrame(arg, offset, WindowSeekHead | WindowSeekTail)`, which skips the rows `EXCLUDE` drops,
and `FrameBounds()`; any other function ignores the frame clause, as `row_number` does, and
reading its frame is `0A000`. A bad argument index or position is `22023`.

Without `OVER` a window function is `42809`, and the window clause's own rules apply as for jed's
window functions. Its strictness has no effect (as in PostgreSQL): `NULL` arguments reach the
kernel. Each row charges the declared **cost** on top of jed's per-row window charge, and each
argument value the kernel reads one frame step; the values it reads are kept for the rest of the
partition and count toward the query's memory limit. A prepare hook or size-scaled cost on a
window function is `0A000`. `NewWindowKernel` registers a window [named kernel](#named-kernels),
which SQL binds with `CREATE FUNCTION … WINDOW` (Rust `HostFunction::window` / `Kernel::window`,
TypeScript `windowKernel`).

<CodeTabs topic="host-window-functions" />

## Resolution: built-ins win

A host name — or a host **overload** of a built-in name over a *new* argument signature — resolves
**after** the built-in catalog. So a built-in always wins an exact-signature collision (registering a
host `abs(i64)` is accepted but never reached), and overloading is by signature: `discount(i64, i64)`
and `discount(text, text)` are two different functions under one name.

That holds for the built-in names with their own typing rules too (`lower`, `upper`, `mod`,
`date_trunc`, `timezone`, the JSON and jsonpath functions): jed's own rules run first, and only when
they reject the arguments are your overloads tried. A host `lower(my_type)` is called for
`lower(my_type_col)`, while `lower(text_col)` stays the built-in's; when no overload of yours
matches either, the built-in's error is raised.

A call that matches no signature exactly goes through the same implicit argument coercion built-ins
use. jed picks the host function (or built-in) whose arguments need the cheapest conversions:

- an integer widens to a wider integer (`i16 → i32 → i64`), the nearest width first;
- an integer becomes `numeric` (cost more than any integer widening);
- an integer or `numeric` becomes a float, as PostgreSQL casts it to `double precision` (costlier
  than becoming `numeric`, so a `numeric` overload wins over a float one);
- an `f32` widens to `f64`.

So a host `discount(i64, i64)` also takes `i32` columns, and a host `scale_by(numeric)` takes
`scale_by(3)`. Your kernel always receives values of the types it declared: jed converts the
arguments first. A built-in wins a tie, two host functions of one component (below) that tie are
`42725`, and a call no conversion can reach is `42883`, exactly as an unknown built-in.

A bare `NULL` or an untyped `$1` fits any parameter and takes its declared type: with `discount(i64,
i64)` registered, `discount($1, 10)` binds `$1` as an `i64` and `discount(NULL, 10)` is `NULL`. When
several overloads fit, a `text` parameter wins, and overloads that disagree on any other type are
`42725` (add a cast). A bare string literal that no overload takes as `text` is read as the input of
the parameter's type, so a host `f(bytea)` accepts `f('\x01')`. Built-in functions are tried first:
if a built-in overload of the same name fits the call, the built-ins decide it.

The registered name is used exactly as given. SQL folds a bare name to lowercase, so register names
in lowercase: a function registered as `discount` is called as `discount(…)` or `DISCOUNT(…)`, but
one registered as `Discount` can only be called with quotes, as `"Discount"(…)`.

A function whose result type is `text` carries its arguments' collation, as a built-in's does:
`ORDER BY my_text_fn(name)` sorts by `name`'s collation, and `my_text_fn(name COLLATE "x")` by `"x"`.

Registration itself rejects these mistakes up front: a **negative cost** or an **empty
`component_id`** (the empty identity is reserved for jed's own functions) is `22023`, an **unknown
type name** is `42704` (Go and TypeScript name argument types by string), and a **second function
with an identical `(name, arg-types)` signature**, or a scalar taking the name of a built-in aggregate or window
function (`count`, `rank`), is `42723`, as is a scalar function under a set-returning function's
name (`generate_series`) or the reverse. A host window function may take a built-in window
function's name (`row_number(i64)`), as a set function may take a set-returning one's.

<span id="extensions-component-order"></span>

## Extensions: component order

When an environment combines several extensions, register each one inside its own **component** so a
later extension cannot change how calls of an earlier one resolve. In Go (Rust:
`b.component("com.example/geo", |b| { …; Ok(b) })?`; TypeScript:
`b.component("com.example/geo", (b) => { … })`):

```go
b := jed.NewEnvironmentBuilder()
err := b.Component("com.example/geo", func(b *jed.EnvironmentBuilder) error {
	// types, kernels, functions, aggregates, operators and casts of the extension
	return b.RegisterFunction(jed.NewHostFunction("distance", []string{"i64", "i64"}, "i64", k))
})
```

Components rank in the order of their first registrations, after jed's built-ins; whatever you
register outside every `Component` call is your default component, ranked the same way, and the
functions a database defines with `CREATE FUNCTION` come last. Every component's candidates are
scored together, so an exact match in a later extension still beats one an earlier extension reaches
only by a conversion. But a tie between extensions goes to the earlier one (within one extension it
stays `42725`, as in PostgreSQL), and a call with a bare `NULL` or untyped `$1` is decided by the
first extension that has a candidate: a later `f(text)` never takes `f(NULL)` from an earlier
`f(i64)`. A bare string literal is `text` first, so `f('5')` is an exact match of a later `f(text)`.

A component also owns its types: a cast or GiST operator class over a host type is registered in the
component that registered the type (`42501` otherwise). An empty component name is `22023`. The
component is not the function's `component_id` (below): that names one implementation for a stored
index or `CHECK`, while the component groups an extension's registrations for resolution.

<span id="backing-an-index"></span>

## Backing an index

An `immutable` host function may be the key (or partial-`WHERE` predicate) of an index —
`CREATE INDEX ON t (geo_hash(location))` — so a derived value is indexed without any extra machinery.

jed remembers the function signature and the operator symbol that selected it. Suppose an
index calls `sqrt(n)` on an `i32` column. If you later register `sqrt(i32)`, new SQL can
choose it while the index keeps the original built-in square root. Checks and generated
columns also keep their original overloads. The planner uses an expression index only
when the query matches its resolved expression.

For example, an index on `discount(price_cents, 10)` can serve
`WHERE discount(price_cents, 10) = 360`. Changing the discount to `15` changes
the expression. The same rule applies when a built-in wraps a host call or a
host call wraps a built-in.

To identify the implementation on reopen, an index-backing function declares two more things.

- **`component_id`** — a stable string naming the *implementation* (e.g. `"com.example/geo_hash"`),
  independent of the SQL name.
- **`semantic_version`** — a number you bump whenever a change to the results would invalidate keys
  built from the old code.

The file records that dependency. On reopen, if your environment supplies a **different `component_id`**,
a **bumped `semantic_version`**, or **no such function**, the index is treated as **unusable**:
reads simply skip it (you still get correct rows from a heap scan) and any write that would maintain
it is refused (`XX002` on a mismatch, `42883` when the function is missing) — never a silently stale
result. A non-`immutable` or unversioned host function used in an index is rejected up front with
`42P17`. To adopt the new version, rebuild the index with
[`REINDEX`](../../sql/indexes/#reindex) — `REINDEX INDEX geo_idx` (or
`REINDEX TABLE`, `REINDEX DATABASE`) refreshes the implementation and rebuilds the
keys atomically. To switch to a newly added overload, drop and recreate the index.

jed also records the identity of each concrete host type in the function's arguments
and result. Suppose `parse_email(text)` returns a host type called `email`.

```sql
CREATE INDEX by_email ON contacts (parse_email(raw_address));
```

Changing how `email` builds its keys requires a new **type version**, even if
`parse_email` stays the same. On reopen, a change to the type's component, version,
kind or layout makes this index unusable even though the table stores only text.
If this index is the only use of `email`, `REINDEX INDEX by_email` rebuilds it
with the new keys. Table and domain checks and stored generated columns also
verify concrete host types when evaluating a stored expression.

## In `DEFAULT` and `CHECK`

A host function can supply a column default or enforce a check:

```sql
CREATE TABLE issue_items (
  issue_id i64 REFERENCES issues(id),
  id  i64 PRIMARY KEY DEFAULT next_item_id(),
  sku text CHECK (valid_sku(sku))
);
```

The two are treated differently, because they relate differently to stored rows:

- **A `DEFAULT`** runs once, when a row is written, and the value it produces is ordinary data.
  Changing the function later affects only new rows. So any host function may be a default (any
  volatility, no `component_id` needed), and nothing about it is recorded in the file. A statement
  calls the function only if it actually uses the default: an `INSERT` that supplies the column, or
  an `UPDATE` that doesn't assign `DEFAULT`, works even when the host hasn't registered it. One
  that needs the default gets `42883`.
- **A `CHECK`** is a promise about every stored row, so a changed function could leave old rows
  silently violating it. A check's host function must declare a **`component_id`** (`42P17`
  otherwise), and the file records each one's identity and `semantic_version`, as for an index. Any
  volatility is allowed. On reopen with a **different `component_id`** or **bumped
  `semantic_version`**, every statement that would evaluate the check (`INSERT`, `UPDATE`, a
  foreign-key action that updates the table) is refused with `XX002` before writing anything. With
  the function missing, those statements get `42883`. Reads and `DELETE` never evaluate a check,
  so they keep working.

To adopt a new version, re-add the check in one statement. It re-checks every existing row with the
current code (failing with `23514`, and changing nothing, if one no longer passes) and records the
new version:

```sql
ALTER TABLE issue_items DROP CONSTRAINT issue_items_sku_check, ADD CONSTRAINT issue_items_sku_check CHECK (valid_sku(sku));
```

## In generated columns and domains

A **stored generated column** may call a host function (directly, or through a host operator or
cast). Its stored values are derived from the function as an index's keys are, so it takes the
index's rule: the function must be `immutable` and declare a **`component_id`** (`42P17`
otherwise), and the file records its identity and `semantic_version`. On reopen with a different
identity or a bumped version, a write that would compute the column — an `INSERT`, or an `UPDATE`
assigning a column the expression reads — is refused with `XX002` before writing anything (`42883`
with the function missing). Reads, `DELETE` and an `UPDATE` touching neither keep working, reading
the values as stored. To adopt the new version, recompute every row:

```sql
ALTER TABLE items ALTER COLUMN cell SET EXPRESSION AS (geo_hash(location));
```

A **virtual** generated column cannot call a host function (`0A000`, as PostgreSQL refuses an
extension's function there).

A **domain's `CHECK`** follows a table check's rule — a `component_id` is required, any volatility
is allowed — and is verified wherever the domain applies (a write or a cast to it): `XX002` on a
mismatch, `42883` with the function missing. Re-add it to adopt a new version, in one transaction:

```sql
BEGIN;
ALTER DOMAIN sku DROP CONSTRAINT sku_check;
ALTER DOMAIN sku ADD CONSTRAINT sku_check CHECK (valid_sku(VALUE));
COMMIT;
```

A **domain's `DEFAULT`** is a default: any host function, nothing recorded.

Registration stays a **host-API act, never SQL** — there is no `CREATE FUNCTION` statement, so an
untrusted query surface can never register or redefine host code. The environment itself is a host
input a reopening host brings; only the *dependency* of an index, check or generated column on a
function is written to the file.

## The boundary

A host kernel is **opaque** to the engine — it may compute anything, and jed cannot know whether it
touches the filesystem, the network, or burns CPU. So host functions are deliberately **outside** the
built-in untrusted-query safety guarantee: a host that exposes them to an adversarial query surface
owns that decision. The engine's one mechanical defense is the **cost gate** above — and it binds
only a function that declared its cost. That is the whole trade: jed gives you a clean, first-class
extension seam and a legible line where your code takes over.

The surface is still deliberately narrow — functions and aggregates over **scalar signatures** only. [Host types](../host-types/) are registered beside functions; batching at the remaining sites (a
join's `ON` condition, streaming joins, scans driven by a secondary index, index builds — today
they call a batch kernel with one row) comes later.
