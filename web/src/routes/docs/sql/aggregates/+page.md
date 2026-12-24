<svelte:head>
	<title>Aggregates — jed</title>
	<meta name="description" content="CREATE AGGREGATE defines an aggregate from a transition function, a state type, an optional final function and an initial condition, with PostgreSQL's transition semantics, aggregates over *, moving-aggregate functions for sliding window frames, ordered-set and hypothetical-set aggregates called WITHIN GROUP, and KERNEL, which names one of jed's built-in aggregates as the whole aggregate; DROP AGGREGATE removes it." />
</svelte:head>

# Aggregates

`CREATE AGGREGATE` defines an aggregate from [functions](../functions/), as in PostgreSQL: a
**transition function** folds each row's arguments into a **state**, and an optional **final
function** turns the last state into the result. The definition is stored in the database file.

## CREATE AGGREGATE

```sql
CREATE AGGREGATE name ( { * | [argname] type [, …] } ) (
  SFUNC = transition_function,
  STYPE = state_type
  [, FINALFUNC = final_function]
  [, FINALFUNC_EXTRA]
  [, INITCOND = 'initial_state']
  [, COMBINEFUNC = combine_function]
  [, MSFUNC = moving_transition_function, MINVFUNC = inverse_transition_function,
     MSTYPE = moving_state_type [, MFINALFUNC = moving_final_function]
     [, MINITCOND = 'moving_initial_state']]
)
```

Group the [sample issues](../../sample-database/) by project. `s1` sums the priorities, while
`s2` starts at 10 and negates the total. The later examples reuse `add8` from this setup.

```sql
CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add';
CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg';
CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64);
CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10');

SELECT project_id, s1(priority), s2(priority) FROM issues GROUP BY project_id ORDER BY project_id;
```

- `SFUNC` takes the state followed by the arguments and returns the state type (`42883` when there
  is no such function, `42804` when it returns another type). `FINALFUNC` takes the state; its
  result type is the aggregate's.
- Each function's own strictness applies, as in PostgreSQL. With a strict transition function a
  row with a `NULL` argument is skipped; without `INITCOND` the first non-null argument becomes the
  state, so the first argument type must then be the state type (`42P13`); and a group that never
  gets a state is `NULL`, without calling a strict final function. A non-strict transition function
  is called for every row, starting from a `NULL` state when there is no `INITCOND`. A function with
  a prepare hook is `0A000`.
- `name(*)` defines an aggregate over no arguments, called as `count(*)` is (`name()` is `42809`).
- `INITCOND` is read as a string literal of the state type, so a host type's input syntax works.
  A `timestamptz` without a zone reads as UTC.
- The argument and state types may be built-in or application (host) types, the database's own
  enums, composite types, domains and table row types, or arrays of these. A domain state's
  `INITCOND` must satisfy the domain's constraints (`23514`).
- A transition function whose kernel keeps its inputs (the state it returns holds the row's
  arguments, as `||` on text does) charges each added row's arguments to the query's memory
  limit, as `array_agg` does. The fact is the kernel's; there is no attribute to spell it.

### Polymorphic aggregates

The argument types, the state type and the final function's result may be PostgreSQL's polymorphic
types (`anyelement`, `anyarray`, `anycompatible`, `anycompatiblearray`, `anyrange`, `anyenum`), with
functions defined over the same types. Each call binds them from its arguments, as in PostgreSQL:
`CREATE AGGREGATE collect(anycompatible) (SFUNC = append, STYPE = anycompatiblearray)` over a
polymorphic `append` gives `text[]` over text and `i64[]` over `i64`. A polymorphic state or result
needs a polymorphic argument that determines it (`42P13`, *cannot determine transition data type*),
and a polymorphic state's `INITCOND` is read at each call as the bound type, so a malformed one
fails there (`22P02`). `"any"` is not an aggregate type, and a polymorphic aggregate has no moving
implementation (`0A000`; PostgreSQL allows one).

An aggregate works wherever a built-in one does: `GROUP BY`, `HAVING`, `FILTER (WHERE …)`
and `ORDER BY` inside the call, and `OVER` as a window aggregate. Each row charges the transition
function's cost, and the final function's cost is charged once per group. A function's name cannot
also name an aggregate (`42723`). `CREATE OR REPLACE AGGREGATE`, the old `BASETYPE` syntax,
`VARIADIC` arguments, `FINALFUNC_MODIFY`, and the serialization, `SORTOP` and `PARALLEL` options
are `0A000`. `FINALFUNC_EXTRA` passes the final function one `NULL` per argument after the state, as
in PostgreSQL, so it is looked up over `(state, arguments…)`; a strict final function with it is
`42P13`.

### Moving aggregates

`MSFUNC`, `MINVFUNC` and `MSTYPE` give an aggregate a second implementation for window frames whose
start moves, as in PostgreSQL: rows enter the frame through `MSFUNC` and leave it through the
inverse `MINVFUNC`, so the frame is not folded again from scratch. `MFINALFUNC` and `MINITCOND`
are the moving implementation's final function and initial state. A frame starting at `UNBOUNDED
PRECEDING`, or a call with a volatile function in its arguments or `FILTER`, uses the plain
implementation instead, as PostgreSQL does. The checks are PostgreSQL's: the moving attributes need
`MSTYPE`, `MSTYPE` needs `MSFUNC` and `MINVFUNC`, and the forward and inverse functions must agree
on strictness (`42P13`). An inverse that returns `NULL` makes jed fold the frame again; a moving
transition that returns `NULL` is `22004`.

```sql
CREATE FUNCTION sub8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_sub';
CREATE AGGREGATE msum(i64) (SFUNC = add8, STYPE = i64, MSFUNC = add8, MINVFUNC = sub8, MSTYPE = i64);

SELECT id, msum(priority) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW)
FROM issues ORDER BY id;
```

`COMBINEFUNC` names a function over `(STYPE, STYPE)` returning `STYPE` (`42883`, `42804`). It is
checked and stored but never called: jed does not combine partial aggregate states.

<span id="ordered-set"></span>

### Ordered-set aggregates

`ORDER BY` in the argument list defines an **ordered-set aggregate**, called as `percentile_disc`
is: the arguments before `ORDER BY` are **direct** arguments, evaluated once per group, and the ones
after it are **aggregated**, given by the call's `WITHIN GROUP (ORDER BY …)`.

```sql
CREATE AGGREGATE name ( [ [argname] type [, …] ] ORDER BY [argname] type [, …] ) (
  SFUNC = transition_function,
  STYPE = state_type
  [, FINALFUNC = final_function]
  [, FINALFUNC_EXTRA]
  [, INITCOND = 'initial_state']
  [, HYPOTHETICAL]
)
```

```sql
CREATE AGGREGATE osa_sum(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = add8, INITCOND = '0');

SELECT project_id, osa_sum(100) WITHIN GROUP (ORDER BY priority DESC)
FROM issues GROUP BY project_id ORDER BY project_id;
```

- `SFUNC` takes the state and the aggregated arguments. jed calls it for the group's rows **in the
  `WITHIN GROUP` order** (PostgreSQL leaves the order to the final function, which sorts the rows
  itself), so a transition function sees sorted input. The rows are sorted, and spilled to disk
  when a query's memory limit needs it, as for `array_agg(x ORDER BY x)`.
- `FINALFUNC` takes the state and the direct arguments; with `FINALFUNC_EXTRA` it takes the state
  and every argument, the aggregated ones passed as `NULL`. Under a strict final function a `NULL`
  state or direct argument gives `NULL` without calling it.
- `HYPOTHETICAL` marks a hypothetical-set aggregate, as `rank(x) WITHIN GROUP (ORDER BY …)` is: the
  last direct arguments must have the aggregated arguments' types (`42P13`). As in PostgreSQL it
  changes nothing when the aggregate runs: the hypothetical row reaches the final function as its
  direct arguments.
- Without `WITHIN GROUP` an ordered-set aggregate is `42809`, as `WITHIN GROUP` on a plain one is;
  `OVER` is `0A000` and `DISTINCT` `42601`. A name is either a plain or an ordered-set aggregate,
  never both (`42723`; PostgreSQL allows both), and the moving-aggregate attributes on an ordered-set
  aggregate are `0A000`.
- `jed_aggregates` spells the arguments `i64 ORDER BY i64`, as PostgreSQL does.

<span id="kernel"></span>

### Kernel aggregates

`KERNEL` (a jed extension) names one of jed's **aggregate kernels** — the accumulator a built-in
aggregate runs — as the whole aggregate, so a database can reuse a built-in aggregate under another
name or over an [application type](../../api/host-types/) of the right layout class: `sum` over a
`money` stored as a 64-bit integer, `count(*)` under another name.

```sql
CREATE AGGREGATE name ( { * | [argname] type [, …] } ) ( KERNEL = 'kernel' )
```

```sql
CREATE AGGREGATE total(i64) (KERNEL = 'int64_sum');
CREATE AGGREGATE tally(*) (KERNEL = 'star_count');
CREATE AGGREGATE least_of(anyelement) (KERNEL = 'any_min');

SELECT project_id, total(priority), tally(*), least_of(title)
FROM issues GROUP BY project_id ORDER BY project_id;
```

- The kernel is the aggregate's implementation and its facts: a call runs exactly what the
  built-in aggregate runs — the same rows, errors and cost, grouped, with `DISTINCT`, `FILTER` and
  `ORDER BY`, and as a window function. There is no `RETURNS`: the result type is the kernel's
  (`int64_sum` returns `decimal`, as `sum(i64)` does; `any_min` the argument's type).
- The arguments must meet the kernel's signature: a type it accepts, or exactly the polymorphic type
  it names (`anyelement`; `"any"` for `any_count`, `count(x)`'s kernel). Otherwise, or for a kernel
  that is not an aggregate kernel, it is `22023`; an unknown kernel is `42883`, and one jed does not
  offer (the ordered-set and JSON object aggregates') `0A000`. A domain, enum, composite or array
  argument meets no kernel's signature.
- `KERNEL` is the whole aggregate: any other attribute beside it (`SFUNC`, `STYPE`, `FINALFUNC`,
  `INITCOND`, the moving ones, `HYPOTHETICAL`) is `42P13`, as is an `ORDER BY` argument list.
- An application registers the same aggregate with
  [`engineKernel`](../../api/host-functions/); the two are checked alike, with the same errors.
- `jed_aggregates` lists the kernel in its `kernel` column, with no transition function or state
  type.

## DROP AGGREGATE

```sql
DROP AGGREGATE [IF EXISTS] name ( { * | [argname] type [, …] | [ [argname] type [, …] ] ORDER BY [argname] type [, …] } ) [, …] [CASCADE | RESTRICT];
```

An ordered-set aggregate is named by its direct and aggregated arguments (`osa_sum(i64 ORDER BY
i64)`), all of them after `ORDER BY`, or all of them without it (`osa_sum(i64, i64)`), as in
PostgreSQL.

The argument list is required. A missing aggregate is `42883`, a built-in or preloaded one is the
system's (`2BP01`), and `DROP AGGREGATE` of a function (or `DROP FUNCTION` of an aggregate) is
`42809`. A [view](../views/#dependencies) blocks dropping the overload it currently uses
(`2BP01`), even if another overload would work. `CASCADE` drops that view. A function
an aggregate uses cannot be dropped (`2BP01`; `CASCADE` drops the aggregate) or renamed (`0A000`).
`ALTER AGGREGATE` is `0A000`.

Aggregate DDL is transactional and needs the session's `allow_ddl` alone
([Authorization](../../api/authorization/)). `jed_aggregates` lists the database's aggregates
([Introspection](../introspection/)).
