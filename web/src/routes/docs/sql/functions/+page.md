<svelte:head>
	<title>Functions — jed</title>
	<meta name="description" content="CREATE FUNCTION … LANGUAGE internal binds a SQL signature to one of jed's kernels or a kernel the embedding application registered by name; DROP FUNCTION and ALTER FUNCTION manage the definitions, which are stored in the database file." />
</svelte:head>

# Functions

`CREATE FUNCTION` defines a function in the database by binding a SQL signature to a **kernel**:
compiled code that is either one of jed's own (`int64_add`, `text_upper`) or one the embedding
application registered by name ([Host functions](../../api/host-functions/#named-kernels)). It is
PostgreSQL's `LANGUAGE internal`, in which every built-in is a row naming a compiled routine. The
definition is stored in the database file, so a migration can create a function over the enum,
composite and domain types it creates.

<span id="create-function"></span>

## CREATE FUNCTION

```sql
CREATE [OR REPLACE] FUNCTION name ( [ [VARIADIC] [argname] type [DEFAULT expr] [, …] ] )
  RETURNS type
  LANGUAGE internal
  AS 'kernel'
  [IMMUTABLE | STABLE | VOLATILE]
  [STRICT | RETURNS NULL ON NULL INPUT | CALLED ON NULL INPUT]
  [[NOT] LEAKPROOF]
  [COST n]
```

```sql
CREATE FUNCTION my_add(a i64, b i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add';
SELECT my_add(41), my_add(b => 10, a => 1);   -- 42, 11

CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE FUNCTION mood_label(mood) RETURNS text LANGUAGE internal AS 'myapp.mood_label';
```

A type is any built-in or host type (`i64`, `text`, `numeric`, `inet`, arrays of them), a database's
enum, composite or domain type, a table's name (its row type: a whole-row reference such as
`f(u) FROM users u` passes a row), or a polymorphic pseudo-type (`anyelement`, `anyarray`, …). An
argument passed to a domain-typed parameter is checked against the domain's constraints (`23514`),
as in PostgreSQL; a domain-typed result is not. A definition is checked when it is created, which
PostgreSQL does not do for `internal` functions:

- every named type exists (`42704`), and the kernel exists (`42883`);
- the signature meets the kernel's **contract** (`22023`): its arity, the types or classes each
  argument may have, its result, and for a database type the **shape** the kernel declares — an enum
  with exactly these labels, a composite with these fields, a domain over this base;
- a function's volatility, strictness, leakproofness and cost **are its kernel's**. The clauses may
  restate them, and then must match (`22023`), so `IMMUTABLE STRICT` in a migration is a check. An
  omitted clause takes the kernel's fact, where PostgreSQL would default to `VOLATILE`,
  `CALLED ON NULL INPUT`, `NOT LEAKPROOF` and `COST 1`. `LEAKPROOF` means the kernel never raises;
- a `DEFAULT` converts to its parameter's type (`42804`), may not name a column (`0A000`), and every
  parameter after one has a default too (`42P13`). A default is any expression, evaluated per call
  where the argument is omitted, so `DEFAULT now()` reads the transaction's clock.

Calls work as for any function: positional, named (`a => 1`) and mixed notation, defaults, and
`VARIADIC` spreading of trailing arguments into a last array parameter. A function whose signature
equals a built-in or preloaded one is allowed but never chosen: the database's definitions are
searched after the built-ins, and change how a call resolves only by a strictly better match.

`OR REPLACE` may rebind the kernel or change the defaults' expressions, but, as in PostgreSQL, keeps
the result type, the parameter names and the set of defaults (`42P13`). Without it, a second
definition with the same argument types is `42723`. Other languages (`sql`, `c`, `plpgsql`), a
SQL-standard body (`RETURN …`, `BEGIN ATOMIC`), `DO`, `LOAD` and `CREATE EXTENSION` are syntax errors
(`42601`); `SETOF` and `TABLE` results, `OUT` parameters and `SECURITY`, `SET`, `PARALLEL`, `ROWS` and
`SUPPORT` clauses are `0A000`.

<span id="drop-alter-function"></span>

## DROP FUNCTION and ALTER FUNCTION

```sql
DROP FUNCTION [IF EXISTS] name [ ( [type, …] ) ] [, …] [CASCADE | RESTRICT];
ALTER FUNCTION name [ ( [type, …] ) ] RENAME TO new_name;
```

Without an argument list the name must have one definition (`42725` otherwise); a missing function
is `42883`. A function a `CHECK` constraint, an index, a column default, a generated column, a view
or another function's default uses cannot be dropped (`2BP01`). `CASCADE` drops the views and
functions that use it, but not a table's constraint, index or default (`0A000`: drop those first),
as for `DROP TYPE`. `DROP TYPE` and `DROP DOMAIN` of a type a function's signature names are
`2BP01`, and `CASCADE` drops those functions; so is `DROP TABLE` of a table whose row type a signature
names. Adding a label to an enum, or an `ALTER TABLE` that changes the columns of a table, whose shape
a function's kernel declares is `2BP01`, and renaming such a table is `0A000`.

`RENAME TO` is refused (`0A000`) while anything stored uses the function, and is `42723` when the new
name already has a definition with the same argument types. `SET SCHEMA` is `0A000`. Function DDL is
transactional: a `ROLLBACK` undoes it.

<span id="who-may-define-functions"></span>

## Who may define functions

Function DDL needs the session's `allow_ddl`. Binding an application's kernel also needs
`allow_host_kernels`, which defaults to `allow_ddl`'s value (`42501` when off); binding one of jed's
own kernels does not, since those keep jed's guarantees for untrusted SQL. Only a kernel the
application registered **by name** is visible to SQL at all. Calling a defined function needs only
what calling any function needs. See [Authorization](../../api/authorization/).

<span id="missing-kernels"></span>

## Opening a file without its kernels

A database's definitions record their kernel's name and version. A file opens even when the
application opening it has not registered those kernels, or registered another version: everything
else works, and only a call of such a function fails (`XX002`). `DROP FUNCTION` still removes it.
