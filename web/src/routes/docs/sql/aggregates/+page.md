<svelte:head>
	<title>Aggregates — jed</title>
	<meta name="description" content="CREATE AGGREGATE defines an aggregate from a transition function, a state type, an optional final function and an initial condition, with PostgreSQL's transition semantics, aggregates over *, and moving-aggregate functions for sliding window frames; DROP AGGREGATE removes it." />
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
  [, INITCOND = 'initial_state']
  [, COMBINEFUNC = combine_function]
  [, MSFUNC = moving_transition_function, MINVFUNC = inverse_transition_function,
     MSTYPE = moving_state_type [, MFINALFUNC = moving_final_function]
     [, MINITCOND = 'moving_initial_state']]
)
```

```sql
CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add';
CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg';
CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64);
CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10');

SELECT g, s1(x), s2(x) FROM t GROUP BY g;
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
`VARIADIC` arguments, ordered-set aggregates (`ORDER BY` in the argument list), and the
serialization, `SORTOP` and `PARALLEL` options are `0A000`.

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

SELECT msum(x) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM t;
```

`COMBINEFUNC` names a function over `(STYPE, STYPE)` returning `STYPE` (`42883`, `42804`). It is
checked and stored but never called: jed does not combine partial aggregate states.

## DROP AGGREGATE

```sql
DROP AGGREGATE [IF EXISTS] name ( { * | [argname] type [, …] } ) [, …] [CASCADE | RESTRICT];
```

The argument list is required. A missing aggregate is `42883`, a built-in or preloaded one is the
system's (`2BP01`), and `DROP AGGREGATE` of a function (or `DROP FUNCTION` of an aggregate) is
`42809`. An aggregate a view uses cannot be dropped (`2BP01`; `CASCADE` drops the view). A function
an aggregate uses cannot be dropped (`2BP01`; `CASCADE` drops the aggregate) or renamed (`0A000`).
`ALTER AGGREGATE` is `0A000`.

Aggregate DDL is transactional and needs the session's `allow_ddl` alone
([Authorization](../../api/authorization/)). `jed_aggregates` lists the database's aggregates
([Introspection](../introspection/)).
