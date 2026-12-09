<svelte:head>
	<title>Casts — jed</title>
	<meta name="description" content="CREATE CAST … WITH FUNCTION defines an explicit, assignment or implicit cast between two types through a function; DROP CAST removes it. Definitions are stored in the database file." />
</svelte:head>

# Casts

`CREATE CAST` defines a conversion between two types through a [function](../functions/), as in
PostgreSQL. The definition is stored in the database file.

The Go core implements this today; the Rust and TypeScript cores (and so the examples you can run in
this site) do not have it yet.

## CREATE CAST

```sql
CREATE CAST ( source_type AS target_type )
  WITH FUNCTION function [ ( source_type ) ]
  [AS ASSIGNMENT | AS IMPLICIT]
```

```sql
CREATE CAST (json AS i64) WITH FUNCTION json_size(json);
SELECT CAST('[1, 2, 3]'::json AS i64);
```

The function takes exactly the source type and returns the target type (`42P17`); a bare name with
several definitions is ambiguous (`42725`). The **context** says where the cast applies:

- by default, only in an explicit `CAST(x AS t)` or `x::t`;
- `AS ASSIGNMENT` also when storing a value into a column of the target type (`INSERT`, `UPDATE`);
- `AS IMPLICIT` also when a function or operator argument needs converting, as an application's
  implicit cast does.

A cast between two types that already have one (built in, preloaded by the application, or the
database's) is `42710`, and an implicit cast between two built-in types is `0A000`. The types may
be built-in or application (host) types, the database's own enums, composite types, domains and
table row types, or arrays of these. As in PostgreSQL, a cast to or from a domain is created but
never applied: a domain value converts as its base type does. The function must be one with a
callback (an application's) rather than one of jed's engine kernels (`0A000`). `WITHOUT FUNCTION` and `WITH INOUT` are `0A000`.

## DROP CAST

```sql
DROP CAST [IF EXISTS] ( source_type AS target_type ) [CASCADE | RESTRICT];
```

A missing cast is `42704`, and a built-in or preloaded one is the system's (`2BP01`). A cast that a
`CHECK` constraint, index, default, generated column or view resolves through cannot be dropped
(`2BP01`; `CASCADE` drops the views but not a table's constraint, index or default, `0A000`). This
differs from PostgreSQL, whose stored expressions point at the cast's function rather than the cast:
in jed they are stored as text and resolved again, so dropping the cast would silently change them.
A function a cast uses cannot be dropped (`2BP01`; `CASCADE` drops the cast) or renamed (`0A000`).

Cast DDL is transactional and needs the session's `allow_ddl` alone
([Authorization](../../api/authorization/)). `jed_casts` lists the database's casts
([Introspection](../introspection/)).
