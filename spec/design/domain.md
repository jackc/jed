# Domains — design

> `CREATE DOMAIN name [AS] base [COLLATE "c"] [DEFAULT expr] [[CONSTRAINT n] NOT NULL | NULL |
> CHECK (expr)]…`, `ALTER DOMAIN`, `DROP DOMAIN`: a **domain** is a named, user-defined type that is
> its base type plus constraints (PostgreSQL's `pg_type.typtype = 'd'`). Its values are the base
> type's values; every place a value is assigned to the domain — an `INSERT`/`UPDATE`/`MERGE`/upsert
> slot, a default, a generated column, an `ALTER TABLE` rewrite, a cast, a composite field, an array
> element — checks the domain's `NOT NULL` and `CHECK` constraints. This doc is the contract all three
> cores implement in lockstep (CLAUDE.md §2). The grammar is in
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) + [grammar.md](grammar.md) §60, the catalog bytes
> in [../fileformat/format.md](../fileformat/format.md) (`format_version` 58). PostgreSQL semantics
> were pinned against the live `postgres:18` oracle (CLAUDE.md §1). Status: **built** in all three
> cores (capability `types.domain`, corpus `suites/types/domain.test`, `suites/ddl/domain_ddl.test`).

A domain is the third user-defined type after the composite ([composite.md](composite.md)) and the
enum ([enum.md](enum.md)). It shares their type namespace, their by-name references from columns,
fields and array elements, and their `DROP` dependency rules. What is new is that a domain adds **no
value representation** and **no operators**: it is a set of constraints attached to a declaration
site. The design follows from that (§2).

## 1. Surface

```sql
CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)
CREATE DOMAIN email AS text COLLATE "C" NOT NULL CHECK (VALUE LIKE '%@%')
CREATE DOMAIN small AS posint CONSTRAINT lt100 CHECK (VALUE < 100) DEFAULT 1
CREATE DOMAIN posints AS posint[] CHECK (cardinality(VALUE) <= 3)

CREATE TABLE t (id i32 PRIMARY KEY, n posint, e email, s small[])
SELECT n + 1, n::text FROM t WHERE n > 5             -- a posint is an i32 in every expression
SELECT '-1'::posint                                   -- 23514

ALTER DOMAIN posint ADD CONSTRAINT lt1000 CHECK (VALUE < 1000) [NOT VALID]
ALTER DOMAIN posint VALIDATE CONSTRAINT lt1000
ALTER DOMAIN posint DROP CONSTRAINT [IF EXISTS] lt1000 [RESTRICT | CASCADE]
ALTER DOMAIN posint RENAME CONSTRAINT posint_check TO positive
ALTER DOMAIN posint { SET DEFAULT expr | DROP DEFAULT }
ALTER DOMAIN posint { SET | DROP } NOT NULL
ALTER DOMAIN posint ADD [CONSTRAINT n] NOT NULL
ALTER DOMAIN posint RENAME TO positive_int
DROP DOMAIN [IF EXISTS] posint [, …] [CASCADE | RESTRICT]
```

- **The base** is any type a column may name — a built-in scalar with its type modifier
  (`varchar(10)`, `numeric(8,2)`, `timestamp(3)`), a composite, an enum, a range, an array `T[]`
  (whose element may itself be a domain), or another **domain** (constraints stack, §3). A type
  modifier on a domain itself (`posint(3)`) is `42601` *type modifier is not allowed for type
  "posint"*. An unknown base is `42704`. `AS` is optional. A `serial` pseudo-type is not a type here
  (`42704`), as in PostgreSQL; `jsonpath` is accepted as a base, and a column of such a domain
  stores its values as a `jsonpath` column does ([jsonpath.md](jsonpath.md) §1).
- **The type namespace is shared** with composite and enum types: a name any type has is `42710`
  *type "…" already exists*, for `CREATE DOMAIN` and `CREATE TYPE` alike. A built-in type name is not
  taken (the name resolves to the built-in first, as PostgreSQL's `pg_catalog` precedes `public`). The
  `jed_` prefix is reserved (`42939`).
- **Constraints.** `NOT NULL` and `CHECK (expr)`, each optionally named `CONSTRAINT n`; a bare `NULL`
  is accepted and means nothing. `NULL` together with `NOT NULL` is `42601` *conflicting NULL/NOT NULL
  constraints*; `NOT NULL` twice is `42P17` *redundant NOT NULL constraint definition*; `DEFAULT`
  twice is `42601` *multiple default expressions*; `COLLATE` twice is `42601`. `NOT VALID` is not
  part of `CREATE DOMAIN` (`42601`, PostgreSQL's grammar).
- **The check expression** names the value being checked as **`VALUE`** — an identifier, so
  `"value"` is the same name and `posint.value` is `42P01`. It is validated as a table `CHECK`
  ([constraints.md §4.2](constraints.md)): a subquery is `0A000`, an aggregate `42803`, a window
  function `42P20`, a parameter `42P02`, any other column name `42703`, a non-boolean result `42804`
  *argument of CHECK must be type boolean*. A volatile function is allowed (PostgreSQL allows it);
  the check is evaluated at each assignment.
- **Host functions** ([builtin-registration.md](builtin-registration.md) §7 step 7a, format v84).
  A domain check may call a host function, operator or cast that declares a component identity —
  the table `CHECK` rule ([extensibility.md §7.1](extensibility.md)), `42P17` otherwise, with no
  volatility gate — and records one dependency per signature in the domain entry. A file reopened
  where one is missing raises `42883` wherever the check applies (a write or cast to the domain);
  where its component or version differs, `XX002` *check constraint "c" of domain "d" depends on
  host function f whose registered component/version no longer matches the file; the constraint must
  be re-added*, before any mutation. `DROP CONSTRAINT` then `ADD CONSTRAINT` (validating every
  value) re-records it, as does `VALIDATE CONSTRAINT`, which checks every value under the current
  function. A domain default may call any host function: it is resolved when a row takes it and
  records nothing, as a column default.
- **Constraint names** are unique per domain (`42710` *constraint "c" for domain "d" already
  exists*). An unnamed `CHECK` is named `<domain>_check`, then `<domain>_check1`, `…2`, the first
  free — PostgreSQL's `ChooseConstraintName` with the table-check truncation rule
  ([constraints.md §4.3](constraints.md)); an unnamed `NOT NULL` is `<domain>_not_null`.
- **`DEFAULT expr`** is validated as a column expression default
  ([constraints.md §2](constraints.md)): no column reference (`0A000` *cannot use column reference
  in DEFAULT expression*, `VALUE` included), no subquery (`0A000`), assignable to the base type
  (`42804`); a constant that does not convert is its conversion error at `CREATE` (`'x'` for an
  integer base is `22P02`). The default is **not** checked against the domain's constraints at DDL —
  only when it is applied. A domain over a domain with no `DEFAULT` of its own **copies the base
  domain's default as of `CREATE DOMAIN`** (PostgreSQL's `DefineDomain`); a later change to the base
  domain's default does not reach it.
- **`COLLATE`** is allowed only on a collatable base (`text`, `varchar`, `text[]`, or a domain over
  one) — else `42804` *collations are not supported by type i32* — and names a known collation
  (`42704`). A domain without `COLLATE` over a domain inherits the base domain's collation.
  A cast to a collated domain takes that collation implicitly, including for a domain over
  an array or an array of domains. An explicit `COLLATE` on the operand prevails.
  Without a domain collation the cast follows its base type ([collation.md §1](collation.md)).
- **Introspection.** `jed_types` lists a domain with kind `domain`. `jed_columns.type` and
  `jed_type_fields.type` render the declared name (`posint`, `posint[]`).
- A domain is usable wherever a type name is: a column, a composite field, an array element
  (`posint[]`), a cast target (`'5'::posint`, `CAST(x AS posint)`), a typed literal (`posint '5'`),
  a parameter cast (`$1::posint`), and another domain's base. Like composite and enum types, a domain
  lives in main's catalog: a temporary table may use it, an attached database's table may not
  (`0A000`, attached-databases.md §8).

## 2. Representation: the domain is erased from expressions

PostgreSQL types a domain-typed expression as the domain, but resolves every operator and function
call on its base type (the domain is "stripped"), so `n + 1`, `n = 5`, `n::text`, `ORDER BY n`, an
index on `n`, a hash join on `n` all behave exactly as on the base. jed makes that rule structural:
**a domain never appears in an expression's type**. The resolver reads a domain name as its fully
resolved base type — the innermost non-domain type with its type modifier — plus a **domain use**
recorded at the declaration site:

- a column, composite field, or domain base declared `d` records `Direct(d)` and takes `d`'s base
  type, type modifier, and (absent its own `COLLATE`) collation;
- one declared `d[]` records `Element(d)` and takes the array of `d`'s base type, with the base's
  type modifier as the array's element typmod ([array.md](array.md) §13): `d[]` over a
  `numeric(3,1)` domain rounds each element, then checks it. `d[]` is `0A000` when `d`'s base is
  itself an array (jed has no array-of-array type, array.md §2).

Values, the value codec, key encodings, comparison, hashing, statistics, `EXPLAIN` types and host
result types are therefore the base type's, with no new code — a domain column's leaf slot and key
bytes are byte-identical to a base column's. The only new runtime work is the **domain check** (§3)
at the assignment sites (§4).

An output column carries its declaration separately from the expression type. A bare column
(including a star expansion) or a domain cast keeps its domain use through a derived table, CTE,
view or `CREATE TABLE … AS` ([create-table-as.md](create-table-as.md) §2). A host sees the base type.
A domain over an enum compares with that enum (`'ok'::dm < 'sad'::mood`), where PostgreSQL's
polymorphic enum operators reject the pair.

## 3. The domain check

Assigning value `v` to a domain use runs that use's **check plan**, after `v` has been converted to
the base type (an assignment conversion with its typmod rule — `22001`, `22003`, rounding — comes
first, so `'abcd'` into a `varchar(3)` domain is `22001` before any domain check):

- **`Direct(d)`**, where `d` is the outermost domain and `d₁ … dₖ` its chain down to the innermost
  (`d = d₁`):
  1. if the innermost base is an array of a domain (`Element(e)`) or a composite with domain-typed
     fields, that structure's plan runs on `v` first — the elements or fields are checked while the
     base value is built (PostgreSQL's `array_in` / `record_in` call the element's domain input);
  2. **`NOT NULL`**: if any level of the chain is `NOT NULL` and `v` is NULL, **`23502`** *domain d
     does not allow null values*;
  3. **`CHECK`s**, the innermost level's first, outward; within a level in ascending byte order of
     the constraint name (PostgreSQL's `load_domaintype_info` order). Each check evaluates its
     expression with `VALUE` bound to `v`; TRUE and NULL pass, FALSE is **`23514`** *value for domain
     d violates check constraint "c"* — naming the outermost domain `d` and the failing constraint
     `c`, whichever level owns it. A constraint added `NOT VALID` is checked like any other (it is
     "not valid" only for rows stored before it).
- **`Element(d)`**: a non-NULL array runs `Direct(d)` on each element in storage order (a NULL
  element is checked too — `NOT NULL` rejects it).
- **A composite type** with domain-typed fields (directly, or through nested composites and arrays
  of them): a non-NULL composite runs each such field's plan in field order. A NULL composite is not
  descended into (`NULL::c` is a valid `c` even when a field is `NOT NULL`, PostgreSQL's rule).

A plan is built per statement from the catalog of the statement's snapshot, so an `ALTER DOMAIN`
reaches the next statement. A type with no domain anywhere in it has no plan and costs nothing.
Building a plan compiles each level's checks; a check that casts to a domain compiles that domain's
checks inside its own, so checks that cast to each other in a cycle would never finish. Such nested
compiles are bounded at 32 (`MAX_COMPOSITE_DEPTH`): one more is `54001` *domain check plans nest more
than 32 levels deep* ([cost.md §7b](cost.md)), where PostgreSQL recurses to its stack depth limit
(also `54001`). Only check compiles count: the walk over a type's composites, arrays and domain
chain is already bounded by the composite depth gate, so a column of a depth-32 composite with a
domain-typed field at the bottom plans like any other.

**Cost.** Applying a plan charges exactly its check expressions' evaluation as the evaluator meters
any expression ([cost.md §3](cost.md)); the plan itself (the NULL test, the walk over elements and
fields) is free. A cast to a domain is one more expression node — `cast(x as d)` — and charges one
`operator_eval` like any cast node, plus its plan.

## 4. Where a domain is checked

1. **`INSERT`** (every source: `VALUES`, `SELECT`, `DEFAULT VALUES`, upsert, a writable CTE, the host
   batch insert): **every** target column, in column order, after its value is built — an omitted
   column's default (or NULL) included, so an omitted `NOT NULL`-domain column with no default is
   `23502`. A column's domain check runs where its assignment conversion runs, before the column's
   own `NOT NULL` and the table's `CHECK`s (PostgreSQL's target-list order).
2. **`UPDATE`, `ON CONFLICT DO UPDATE`, `MERGE … UPDATE`**: only the **assigned** columns (and
   stored generated columns recomputed from them). A stored row is never re-checked because an
   unrelated column changed — the case a `NOT VALID` constraint leaves behind. `MERGE … INSERT` is an
   insert (1).
3. **Defaults.** A column's own `DEFAULT` wins; a column with none takes its domain's default
   (`Direct(d)` only — an array or composite field takes no domain default). The default is checked
   when applied, so `ALTER DOMAIN d SET DEFAULT -5` on a `CHECK (VALUE > 0)` domain succeeds and the
   next insert relying on it is `23514`.
4. **Stored generated columns** of a domain type: the computed value is checked.
5. **`ALTER TABLE … ADD COLUMN c d`**: every existing row takes the column's default (or the
   domain's, or NULL) and is checked — so adding a `NOT NULL`-domain column with no default to a
   non-empty table is `23502`, and to an empty table succeeds. **`ALTER COLUMN … TYPE d`** checks
   every converted value.
6. **Casts** — `x::d`, `CAST(x AS d)`, `d 'lit'`, `$1::d`, `x::d[]`, and a cast to a composite type
   with domain fields (`ROW(…)::c`, `'(…)'::c`): the base conversion, then the plan. A cast is the
   value-level assignment site, so a domain-typed expression is checked even outside any table.
7. **Composite fields and array elements** are checked as part of the value they belong to (§3), at
   whichever of 1–6 builds that value.
8. **Record columns** declared with a domain in a function's column-definition list, including
   `json[b]_to_record[set]`, and domain fields of `json[b]_populate_record[set]` check each
   assignment in field order. A missing member with no base field assigns NULL, even when the domain
   has a default. A missing member that keeps an existing base field makes no assignment.
   `JSON_TABLE` checks a regular or `EXISTS` column at the level where it is evaluated. The SQL/JSON
   behavior clauses and the NULLs supplied by a nested outer join follow
   [json-table.md](json-table.md) §§2–3.

A domain cast is **immutable** when its base cast and every check expression are, so it may appear
in an index expression or a generated column (PostgreSQL allows both).

`IDENTITY` on a domain column is `22023` *identity column type must be smallint, integer, or
bigint*, as in PostgreSQL.

## 5. `ALTER DOMAIN`

Every form names an existing domain: a missing type is `42704` *type "x" does not exist*, a
composite or enum type `42809` *x is not a domain*. Each is DDL: it changes the writer's pending
catalog and commits or rolls back with its transaction.

- **`ADD [CONSTRAINT n] CHECK (expr) [NOT VALID]`** — validated as in §1; a taken name is `42710`.
  Without `NOT VALID`, every stored value of the domain is checked first: each column of a main or
  session-temporary table whose use is `Direct(d')` with `d` in `d'`'s chain, tables in name order,
  columns in ordinal order, rows in storage order; a FALSE row is **`23514`** *column "a" of table "t"
  contains values that violate the new constraint*. With `NOT VALID` nothing is scanned and the
  constraint applies to new assignments only.
- **`ADD [CONSTRAINT n] NOT NULL`** and **`SET NOT NULL`** — a domain that is already `NOT NULL` is
  unchanged (it keeps its constraint's name). Otherwise the same scan rejects a NULL with **`23502`**
  *column "a" of table "t" contains null values*. `NOT NULL NOT VALID` is `0A000` *NOT NULL
  constraints cannot be marked NOT VALID*.
- Both, and `VALIDATE CONSTRAINT`, first refuse (**`0A000`** *cannot alter type "d" because column
  "t.a" uses it*) when any table column holds the domain **inside** an array or a composite (an
  `Element` use, or a composite field reaching `d`), table or no rows — PostgreSQL's
  `find_composite_type_dependencies`, which cannot scan inside a container. `ADD … NOT VALID`
  scans nothing and is never refused.
- **`VALIDATE CONSTRAINT n`** — scans as `ADD` would and marks the check valid; an already valid
  check is a no-op; a missing name is `42704`; the `NOT NULL` constraint's name is `42809` *constraint
  "n" of domain "d" is not a check constraint*.
- **`DROP CONSTRAINT [IF EXISTS] n [RESTRICT | CASCADE]`** — removes the check, or the `NOT NULL`
  when `n` is its name. A missing name is `42704` unless `IF EXISTS` (then nothing; PostgreSQL's
  `NOTICE` is not reported — jed has no notice channel). `RESTRICT`/`CASCADE` change nothing (no
  object depends on a domain constraint).
- **`RENAME CONSTRAINT a TO b`** — `42704` for a missing `a`, `42710` for a taken `b`.
- **`SET DEFAULT expr`** — validated as in §1; **`DROP DEFAULT`** — none is a no-op.
- **`DROP NOT NULL`** — removes it, if any.
- **`RENAME TO new`** — `42710` when any type has the name `new`. Every by-name reference (columns,
  composite fields, array elements, other domains' bases) follows the new name. Because jed persists
  expressions as canonical text, a rename is **`0A000`** while a view depends on the domain, or while
  a stored expression — a table's `CHECK`, `DEFAULT`, generation expression, expression index key or
  partial-index predicate, or any domain's check or default — names the domain **as a type** (a cast
  target or typed literal: the dependency walk of [composite.md](composite.md) §7). A column or
  function that merely shares the name does not block it. PostgreSQL stores parse trees by OID and
  has no such limit; this is ledgered.
- `OWNER TO`, `SET SCHEMA`, and every other form are `0A000`.

## 6. `DROP DOMAIN`

`DROP DOMAIN [IF EXISTS] d [, …] [CASCADE | RESTRICT]` and `DROP TYPE d` (PostgreSQL drops a domain
through either). A missing name is `42704` unless `IF EXISTS`; `DROP DOMAIN` of a composite or enum
type is `42809` *"x" is not a domain*. With the default `RESTRICT`, a domain is `2BP01` while a table
column (main or temporary), a composite field, an array column or field (`d[]`), another domain's
base, or a view depends on it — dependents that the same statement also drops excepted (`DROP DOMAIN
outer, inner`). `CASCADE` drops dependent views and is `0A000` while a column, field, or domain uses
the domain — the rule `DROP TYPE … CASCADE` has (composite.md §7); PostgreSQL drops those columns.

A stored expression that names a domain in a cast or typed literal (a table `CHECK (a::d > 0)`, a
column `DEFAULT 1::d`, an index key `(a::d)`, another domain's `CHECK (VALUE::d > 0)`) depends on it,
as for composite and enum types ([composite.md](composite.md) §7): `RESTRICT` is `2BP01` naming the
first dependent, and `CASCADE` is `0A000` (PostgreSQL drops the default, constraint, or index). A
domain the same statement drops is no dependent (`DROP DOMAIN p2, pos` where `p2`'s check names
`pos`).

## 7. Catalog bytes (`format_version` 58)

Full byte layout in [../fileformat/format.md](../fileformat/format.md); the shape:

- **Domain entry — catalog group `9`**, keyed by the domain's name. Its body: the base type
  reference ([format.md *Type reference*](../fileformat/format.md), `format_version` 74 — a scalar's
  `26 ‖ u16 type_index ‖ i32 typmod`, a composite's or enum's code and name, an array's element
  descriptor, a range's element reference, or **code `22`** + the base domain's name), a `flags`
  byte (bit0 `not_null`, bit1 `has_default`, bit2 `has_collation`), the `NOT NULL` constraint's
  name when bit0, the default's expression text when bit1, the collation
  name when bit2, then `check_count u16` and per check (ascending name order) its name, a `check_flags`
  byte (bit0 `not_valid`) and its expression text. Expression texts are canonical token text
  ([format.md *Check-expression text*](../fileformat/format.md)), `VALUE` rendering as `value`.
- **Type code `22` = domain**, followed by `u16 name_len` + the domain's name, wherever a type is
  persisted: a column (after the flags byte, where a scalar's index and typmod sit), a composite
  field, an array element descriptor, and a domain's base. A domain column's `flags` follow the enum
  column's: bit1 `not_null`, bit3 `default_is_expr` with the expression text (a default on a domain column is always an expression
  default), bit6 `has_collation` with the collation name, bit7 `is_generated` with bit3. The column
  stores no typmod — it is the domain's.
- **Load.** Domain entries are read with the composite and enum entries, before any table: every
  domain's base is resolved to its erased type (following domain references, a cycle or a dangling
  name being `XX001`), then composite fields and columns resolve their domain references. A reader
  rejects (`XX001`) a domain whose name is also a composite or enum type's, a base code-`22` reference
  with a typmod, an `Element` use of a domain whose base is an array, a collation
  on a non-collatable base, check names not strictly ascending, a `NOT NULL` name equal to a check's,
  a set reserved flag bit, and trailing bytes. A check or default text that does not parse is kept
  ([unparsable-definitions.md](unparsable-definitions.md)): applying the domain is then `XX003`.
- Domain **values** have no bytes of their own: a domain column stores and keys as its base.

## 8. Deliberate PostgreSQL divergences

Recorded in [../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml) where the
corpus exercises them:

1. **Erasure** (§2). A host sees the base type and a domain over an enum compares with the enum.
   Expressions outside the output rules of [create-table-as.md](create-table-as.md) §2 use the
   base type even where PostgreSQL can infer a common domain. A materialized view uses the base type
   because its stored table cannot carry constraints ([materialized-views.md](materialized-views.md)
   §5). A domain in an anonymous-record `unnest` list accepts a matching base field and checks
   the value ([composite.md](composite.md) §13).
2. **A same-domain value re-checks** — a cast `x::d` or an assignment `SET a = a` where the value is
   already a `d`: PostgreSQL adds no domain coercion when the expression's type is already the
   domain. Observable only on a value stored before a `NOT VALID` constraint.
3. **`RENAME TO` is `0A000`** while a view or a stored expression names the domain as a type (§5).
4. **`DROP … CASCADE` does not drop dependent columns, defaults, constraints, or indexes**
   (`0A000`), as for every user-defined type.
5. **`d[]` of a domain over an array** is `0A000` (jed has no nested array types); PostgreSQL
   creates an array of the array domain.
6. **No `NOTICE`** for `DROP CONSTRAINT IF EXISTS` / `DROP DOMAIN IF EXISTS` of a missing name.
7. **Host functions** in a domain check must declare a component identity (`42P17`, §1); PostgreSQL
   has no counterpart.

## 9. Follow-ons

- `RENAME TO` rewriting the stored expressions and view bodies that name the domain (§5).
- `DROP … CASCADE` dropping the defaults, constraints, indexes, and columns whose stored expressions
  name the domain (§6), shared with every user-defined type ([composite.md](composite.md) §7).
- An array of a domain whose base is an array (§2), with nested arrays. (One whose base carries a
  type modifier landed with array element typmods, [array.md](array.md) §13.)

## 10. Errors

| Failure | Code |
|---|---|
| `CREATE DOMAIN` / `CREATE TYPE` of an existing type name; a duplicate constraint name | `42710` duplicate_object |
| `NULL` with `NOT NULL`; `DEFAULT` or `COLLATE` twice; a type modifier on a domain | `42601` syntax_error |
| `NOT NULL` twice in `CREATE DOMAIN`; a host function without a component identity in a check (§1) | `42P17` invalid_object_definition |
| Applying a check whose recorded host function is registered at another component or version (§1) | `XX002` |
| A missing base type, domain, or constraint | `42704` undefined_object |
| `ALTER DOMAIN` / `DROP DOMAIN` of a composite or enum; `VALIDATE` of the `NOT NULL` | `42809` wrong_object_type |
| `COLLATE` on a non-collatable base; a non-boolean check; a default not assignable to the base | `42804` datatype_mismatch |
| A subquery in a check or default; a column reference in a default; `NOT NULL NOT VALID`; `ADD`/`SET NOT NULL`/`VALIDATE` while a container column uses the domain; `RENAME TO` blocked (§5); `DROP … CASCADE` with column or stored-expression dependents; `OWNER TO` / `SET SCHEMA`; `d[]` over an array or typmod domain | `0A000` feature_not_supported |
| A NULL assigned to a `NOT NULL` domain; `SET NOT NULL` over a stored NULL | `23502` not_null_violation |
| A value failing a domain check; `ADD CHECK` / `VALIDATE` over a failing stored value | `23514` check_violation |
| An identity column of a domain type | `22023` invalid_parameter_value |
| `DROP DOMAIN` with dependents | `2BP01` dependent_objects_still_exist |
| A corrupt domain entry or reference in a file | `XX001` data_corrupted |
