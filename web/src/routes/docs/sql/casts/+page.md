<svelte:head>
	<title>Casts — jed</title>
	<meta name="description" content="CREATE CAST … WITH FUNCTION defines an explicit, assignment or implicit cast between two types through a function; DROP CAST removes it. Definitions are stored in the database file." />
</svelte:head>

# Casts

`CREATE CAST` defines a conversion between two types through a [function](../functions/), as in
PostgreSQL. The definition is stored in the database file.

## CREATE CAST

```sql
CREATE CAST ( source_type AS target_type )
  WITH FUNCTION function [ ( source_type ) ]
  [AS ASSIGNMENT | AS IMPLICIT]
```

To track bounties on [sample issues](../../sample-database/), an application can register
a money type and a function that extracts its numeric amount.

```sql
-- money and money_amount(money) are registered by the application
CREATE CAST (money AS numeric) WITH FUNCTION money_amount(money);
CREATE TABLE issue_bounties (issue_id bigint REFERENCES issues, amount money);
SELECT issue_id, CAST(amount AS numeric) FROM issue_bounties ORDER BY issue_id;
```

The function takes exactly the source type and returns the target type (`42P17`); a bare name with
several definitions is ambiguous (`42725`). The **context** says where the cast applies:

- by default, only in an explicit `CAST(x AS t)` or `x::t`;
- `AS ASSIGNMENT` also when storing a value into a column of the target type (`INSERT`, `UPDATE`);
- `AS IMPLICIT` also when a function or operator argument needs converting, as an application's
  implicit cast does.

A cast between two of jed's own types (built-in scalars, or arrays and ranges of them) is `42501`
*must be owner of type …*, as PostgreSQL refuses a cast over types you do not own, so jed's types
convert the same way in every database. A cast between two types that already have one (preloaded
by the application, or the database's) is `42710`. The types may be built-in or application
(host) types, the database's own enums, composite types, domains and table row types, or arrays of
these, as long as one of them is not jed's. As in PostgreSQL, a cast to or from a domain is created but
never applied: a domain value converts as its base type does. `WITHOUT FUNCTION` and `WITH INOUT` are `0A000`.

Adding a cast affects new SQL. An existing index, check or generated column keeps the
conversion selected when it was defined. For example, if an index already converts a
host value to text using the type's output routine, adding a cast to text leaves that
index unchanged. Recreate the index to use the new cast.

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
