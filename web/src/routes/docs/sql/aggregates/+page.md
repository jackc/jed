<svelte:head>
	<title>Aggregates — jed</title>
	<meta name="description" content="CREATE AGGREGATE defines an aggregate from a transition function, a state type, an optional final function and an initial condition, with PostgreSQL's strict-transition semantics; DROP AGGREGATE removes it." />
</svelte:head>

# Aggregates

`CREATE AGGREGATE` defines an aggregate from [functions](../functions/), as in PostgreSQL: a
**transition function** folds each row's arguments into a **state**, and an optional **final
function** turns the last state into the result. The definition is stored in the database file.

The Go core implements this today; the Rust and TypeScript cores (and so the examples you can run in
this site) do not have it yet.

## CREATE AGGREGATE

```sql
CREATE AGGREGATE name ( [argname] type [, …] ) (
  SFUNC = transition_function,
  STYPE = state_type
  [, FINALFUNC = final_function]
  [, INITCOND = 'initial_state']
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
- Both functions must be `STRICT` and `IMMUTABLE` (`0A000`). As in PostgreSQL, a row with a `NULL`
  argument is skipped; without `INITCOND` the first non-null argument becomes the state, so the
  first argument type must then be the state type (`42P13`); and a group that never gets a state
  is `NULL`, without calling the final function.
- `INITCOND` is read as a string literal of the state type, so a host type's input syntax works.
  A `timestamptz` without a zone reads as UTC.
- The argument and state types may be built-in or application (host) types, the database's own
  enums, composite types, domains and table row types, or arrays of these. A domain state's
  `INITCOND` must satisfy the domain's constraints (`23514`).

An aggregate works wherever a built-in one does: `GROUP BY`, `HAVING`, `FILTER (WHERE …)`
and `ORDER BY` inside the call. Each row charges the transition function's cost, and the final
function's cost is charged once per group. A function's name cannot also name an aggregate
(`42723`). `CREATE OR REPLACE AGGREGATE`, the old `BASETYPE` syntax, `*` and `VARIADIC` arguments,
ordered-set aggregates (`ORDER BY` in the argument list), and the moving-aggregate, combine,
serialization, `SORTOP` and `PARALLEL` options are `0A000`.

## DROP AGGREGATE

```sql
DROP AGGREGATE [IF EXISTS] name ( [argname] type [, …] ) [, …] [CASCADE | RESTRICT];
```

The argument list is required. A missing aggregate is `42883`, a built-in or preloaded one is the
system's (`2BP01`), and `DROP AGGREGATE` of a function (or `DROP FUNCTION` of an aggregate) is
`42809`. An aggregate a view uses cannot be dropped (`2BP01`; `CASCADE` drops the view). A function
an aggregate uses cannot be dropped (`2BP01`; `CASCADE` drops the aggregate) or renamed (`0A000`).
`ALTER AGGREGATE` is `0A000`.

Aggregate DDL is transactional and needs the session's `allow_ddl` alone
([Authorization](../../api/authorization/)). `jed_aggregates` lists the database's aggregates
([Introspection](../introspection/)).
