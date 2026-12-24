<svelte:head>
	<title>Operators — jed</title>
	<meta name="description" content="CREATE OPERATOR defines an infix or prefix operator over a function, with PostgreSQL's COMMUTATOR and NEGATOR links and a selectivity class; DROP OPERATOR removes it. Definitions are stored in the database file." />
</svelte:head>

# Operators

`CREATE OPERATOR` gives a [function](../functions/) an operator symbol, as in PostgreSQL. The
function may be one the database defines with `CREATE FUNCTION` or one the embedding application
preloads. The definition is stored in the database file.

## CREATE OPERATOR

```sql
CREATE OPERATOR symbol (
  {FUNCTION | PROCEDURE} = function,
  [LEFTARG = type,] RIGHTARG = type
  [, COMMUTATOR = symbol] [, NEGATOR = symbol]
  [, RESTRICT = match | matching | opaque]
)
```

In the [sample database](../../sample-database/), try an infix operator that adds to an
issue's priority and a prefix operator that negates it.

```sql
CREATE FUNCTION add_priority(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add';
CREATE OPERATOR ### (FUNCTION = add_priority, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###);
SELECT priority ### 1 FROM issues WHERE id = 8;   -- 2

CREATE FUNCTION negate_priority(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg';
CREATE OPERATOR !! (FUNCTION = negate_priority, RIGHTARG = i64);
SELECT !! priority FROM issues WHERE id = 14;     -- -3
```

The function must take exactly the operand types (`42883` otherwise). Leaving out `LEFTARG` makes a
prefix operator; a postfix operator (no `RIGHTARG`) is `42P13`, as in PostgreSQL since version 14.
The operand types may be built-in or application (host) types, the database's own enums,
composite types, domains and table row types, or arrays of these. A domain operand is checked
against the domain's constraints, as a function argument is. Dropping a type an operator names is
`2BP01` unless `CASCADE` drops the operator too.

- The symbol is any operator jed's lexer reads (`###`, `@~@`, `<->`). Comparison and pattern
  operators (`=`, `<`, `~~`, …) are closed (`0A000`), and so is a prefix form of a symbol the grammar
  reads only between two operands (`+`, `*`). Only the [host registration API](../../api/host-types/)
  can bind infix `~` and `~~` to predicates over application types.
- An operator already defined for the symbol and types, or a built-in operator that already accepts
  those operand types, is `42723`.
- `COMMUTATOR` names the operator that gives the same result with its operands swapped, and
  `NEGATOR` the one whose `boolean` result is always the opposite. The planner uses them as it uses an
  application's operator facts. A partner that does not exist yet is filled in when it is created,
  as PostgreSQL fills in a shell operator; one already linked to a different operator is `42P13`.
- `RESTRICT` names the selectivity class the planner estimates a `boolean` operator's condition with:
  `match` (1/200, LIKE's), `matching` (1/100, containment's) or `opaque` (1/3, the default). It
  is not an estimator function as in PostgreSQL (`22023` for another name).
- `NEGATOR` and `RESTRICT` need a `boolean` result, `COMMUTATOR` a binary operator, and an operator
  is not its own negator (`42P13`). `JOIN`, `HASHES`, `MERGES` and `CREATE OPERATOR CLASS` are
  `0A000`; an attribute PostgreSQL does not know either is a syntax error (`42601`).

## DROP OPERATOR

```sql
DROP OPERATOR [IF EXISTS] symbol ( {left_type | NONE}, right_type ) [, …] [CASCADE | RESTRICT];
```

`NONE` names a prefix operator's missing left operand. A missing operator is `42883`, and a
preloaded one is the system's (`2BP01`). An operator a `CHECK` constraint, index, default, generated
column or view uses cannot be dropped (`2BP01`); `CASCADE` drops the views but not a table's
constraint, index or default (`0A000`: drop those first). Dropping an operator clears its partners'
`COMMUTATOR` and `NEGATOR` links. A function an operator uses cannot be dropped (`2BP01`; `CASCADE`
drops the operator) or renamed (`0A000`). `ALTER OPERATOR` is `0A000`.
A [view](../views/#dependencies) depends on the overload it currently selects by symbol
and operand types. Other overloads of that symbol remain independent.

Operator DDL is transactional and needs the session's `allow_ddl`, and nothing more: an operator over
a function bound to an application's kernel does not need `allow_host_kernels`
([Authorization](../../api/authorization/)). `jed_operators` lists the database's operators, each
with a `definition` that recreates it ([Introspection](../introspection/)).
