# Column constraints — design

> The semantics of the column constraints in a `CREATE TABLE` column definition. The
> **grammar is authoritative** for the surface
> ([../grammar/grammar.ebnf](../grammar/grammar.ebnf) — `column_def` / `column_constraint`);
> the **error registry** ([../errors/registry.toml](../errors/registry.toml)) owns the codes;
> the **on-disk format** ([../fileformat/format.md](../fileformat/format.md)) owns how a
> constraint is persisted in the catalog. This doc is the *why* and the precise behavior the
> three cores must reproduce identically (CLAUDE.md §2, §8). When a decision here changes,
> change the data/grammar and here in the same edit.

A `column_def` is a name, a type, and zero or more **column constraints**; a `CREATE TABLE`
element may also be a **table constraint** — the composite-capable `PRIMARY KEY` list, or an
(optionally named) `CHECK`:

```
table_element     ::= column_def | table_constraint
table_constraint  ::= "PRIMARY" "KEY" "(" identifier ("," identifier)* ")"
                    | ["CONSTRAINT" identifier] "CHECK" "(" expr ")"
                    | ["CONSTRAINT" identifier] "UNIQUE" "(" identifier ("," identifier)* ")"
                    | ["CONSTRAINT" identifier] "FOREIGN" "KEY"
                          "(" identifier ("," identifier)* ")" references_clause
column_def        ::= identifier type_name column_constraint*
column_constraint ::= "PRIMARY" "KEY"
                    | "NOT" "NULL"
                    | "DEFAULT" expr
                    | ["CONSTRAINT" identifier] "CHECK" "(" expr ")"
                    | ["CONSTRAINT" identifier] "UNIQUE"
                    | references_clause
references_clause  ::= "REFERENCES" identifier ("(" identifier ("," identifier)* ")")?
                       ("ON" ("DELETE" | "UPDATE") referential_action)*
referential_action ::= "NO" "ACTION" | "RESTRICT" | "CASCADE" | "SET" "NULL" | "SET" "DEFAULT"
```

Constraints are **order-free** and idempotent: the parsers accept the keywords in any order
and a repeat is harmless (`x int NOT NULL PRIMARY KEY` ≡ `x int PRIMARY KEY NOT NULL` ≡
`x int NOT NULL NOT NULL`; repeated `CHECK`s all collect — each is a distinct constraint).
The constraint keywords are **not reserved** (grammar.md §3) — a column may be named `not`,
`null`, `primary`, `key`, `check`, or `constraint`; the parser distinguishes them
positionally.

This grows one constraint at a time (CLAUDE.md §11, [../../TODO.md](../../TODO.md)). The
composite `PRIMARY KEY` landed (§3), `CHECK` landed (§4), `UNIQUE` landed (§5 — backed by a
unique secondary index, [indexes.md §8](indexes.md)), and `FOREIGN KEY` landed (§6 — the
referential constraint, `format_version` 11). The `table_constraint` and `column_constraint`
grammar above show the full set.

## 1. `NOT NULL`

A `NOT NULL` column rejects a NULL value. Any attempt to store NULL into the column — written
directly, applied from a `DEFAULT NULL`, or left as NULL by an omitted column with no default
(§2) — traps **`23502`** (`not_null_violation`):

```
null value in column <name> violates not-null constraint
```

The check lives in the single value-coercion chokepoint (`store_value` in each core's
executor) that INSERT and UPDATE share, so it fires uniformly:

- **INSERT** — a NULL literal, or a NULL arrived at via a default/omission, into a `NOT NULL`
  column traps `23502`. As with the rest of INSERT this is part of the two-phase /
  all-or-nothing pass (grammar.md §12): the violation aborts the whole statement before any
  row is stored.
- **UPDATE** — assigning NULL (directly or via an expression that evaluates to NULL) to a
  `NOT NULL` column traps `23502` in UPDATE's own type-check pass, before any row is written.

**`PRIMARY KEY` implies `NOT NULL`.** A primary-key column is always non-nullable regardless of
whether `NOT NULL` is also written; the executor sets the stored flag to
`primary_key || not_null`. This is why a primary-key column never needs the NULL-key case at
storage time — an omitted or NULL primary-key value traps `23502` first.

**A column without `NOT NULL` is nullable** — it accepts and stores NULL, ordered as the
largest value (the PostgreSQL model; [types.md](types.md) §4).

**Persistence.** Nullability is one bit in the per-column catalog flags byte (`bit1 not_null`
— [../fileformat/format.md](../fileformat/format.md)); it needs no value bytes and was already
round-tripped before the explicit `NOT NULL` syntax existed (it carried the implicit
primary-key nullability).

**Cost.** Declaring or enforcing `NOT NULL` adds nothing to query cost — the check is a branch
inside an evaluation step that is already metered (CLAUDE.md §13).

## 2. `DEFAULT`

A `DEFAULT` gives a column the value to use when a row **omits** it. It is exercised through the
`INSERT` column list and the `DEFAULT` keyword (grammar.md §16): an unlisted column, or a
`DEFAULT` value slot, takes the column's default.

A `DEFAULT` takes any scalar `expr` (the full expression grammar — arithmetic, `CASE`, `CAST`,
scalar function calls), with the same structural restrictions a `CHECK` carries plus one more —
a default may **not reference a column** (it is computed before the row exists):

- a **column reference** is **`0A000`** (`cannot use column reference in DEFAULT expression`);
- a **subquery** is **`0A000`** (`cannot use subquery in DEFAULT expression`);
- an **aggregate** is **`42803`** (`aggregate functions are not allowed in DEFAULT expressions`);
- a **bind parameter** `$N` is **`42P02`** (`there is no parameter $N`).

(Like `CHECK` (§4.1), jed runs these structural rejections as a single pre-walk before
name/type resolution — a documented micro-order divergence from PostgreSQL recorded in the
oracle-override ledger.)

**Two representations, decided by syntactic form.** The default's *form* picks how it is stored
and when it is evaluated:

- **A constant `literal`** (a bare literal — int / decimal / text / bytea-as-text / boolean /
  `NULL`, with an optional leading `-`, which the parser folds into the literal) is
  **pre-evaluated + type-coerced once at `CREATE TABLE`** via the same `store_value` path INSERT
  uses, and the coerced value is stored in the catalog. This is the literal fast-path: applying
  it at INSERT evaluates no expression and costs zero.
- **Any other expression** (a function call like `uuidv7()`, arithmetic like `1 + 1`, a typed
  literal like `interval '1 day'`) is stored as **expression text** — the parsed token sequence
  re-rendered by the closed token table ([../fileformat/format.md](../fileformat/format.md)
  "Check-expression text"), exactly as a `CHECK` is (§4.5) — and **evaluated per row at INSERT**.

A **composite** column's default is always the second kind, even a bare string literal
(`DEFAULT '(q,3)'`): it is resolved by the column assignment rule a composite column's `INSERT`
value takes — a `ROW(…)` coerces field-by-field, a string parses through `record_in`, a bare `NULL`
field adapts ([composite.md](composite.md) §12) — and evaluated per applied row (`format_version`
44 persists it on the composite column entry). A bare `DEFAULT NULL` records nothing, as for every
column. An **array** or **range** column's default is the same second kind (`format_version` 92,
capability `ddl.container_default`): an `ARRAY[…]` constructor, an `array_in` / `range_in` string or any
expression assignable to the column, validated by the DDL statement (a malformed literal `22P02` /
`22000`, another type `42804`) and evaluated per applied row. Its typmod and element-domain checks are
made then, as a domain column's default is checked; PostgreSQL checks an element domain in the DDL.

**Validated once, at CREATE TABLE.** Either way a bad default fails *at CREATE TABLE*, not at the
first INSERT. For a literal the value is checked there (out of range **`22003`**, cross-family
**`42804`**, decimal rounded to the column's typmod — `DEFAULT 1.5` on `numeric(6,2)` stores
`1.50`). For an expression the default is resolved against an **empty scope** (no columns) and
its result type is checked for assignability to the column — a cross-family result traps
**`42804`** (`column <name> is of type <t> but default expression is of type <u>`); the
per-value range/rounding (`22003`) then happens at INSERT through `store_value` (its value is
unknown until evaluated).

**`NOT NULL` is *not* checked at CREATE TABLE.** A literal default is coerced with the NOT NULL
check disabled, so `DEFAULT NULL` on a `NOT NULL` column is **accepted at CREATE** and stored as
NULL (matching PostgreSQL); the `23502` fires only when it is *applied*. An expression default is
likewise not NULL-checked at CREATE — a default expression that evaluates to NULL into a
`NOT NULL` column traps `23502` only when applied.

**Applying a default.** At INSERT, the candidate value for each column is: the value the row
provides; or, for a `DEFAULT` slot, an omitted column, or every column of an `INSERT ... DEFAULT
VALUES` row, the column's default — the stored
constant, or the **expression evaluated for that row**; or NULL when the column has no default.
That candidate then goes through the one `store_value` chokepoint, which re-applies the column's
real `NOT NULL` (so an applied `DEFAULT NULL`, or an omitted no-default `NOT NULL` column —
including an omitted `PRIMARY KEY`, which is NOT NULL — traps **`23502`**), the per-value range
check (`22003`), and the table's `CHECK`s. A column with **no default** that is omitted is simply
NULL (allowed iff the column is nullable).

An expression default is evaluated through the **per-statement entropy/clock seam**
([entropy.md](entropy.md)), so a multi-row `INSERT` of `DEFAULT uuidv7()` produces **distinct,
monotonic, time-ordered** UUIDs — every default evaluation in one statement shares one `StmtRng`
(the statement clock is read once; the `uuidv7` counter advances across rows).

**Persistence.** A default is stored in the per-column catalog entry's flags byte
([../fileformat/format.md](../fileformat/format.md)): **`bit2 has_default`** for a constant
(the coerced value via the row value codec, after the typmod; a `DEFAULT NULL` is the lone
presence tag `0x01`), or **`bit3 default_is_expr`** for an expression (the expr-text as a
length-prefixed UTF-8 string, after the typmod, re-rendered by the same token table a `CHECK`
uses and re-parsed on load — stored text this binary cannot parse is kept, unparsed, and only a
statement that applies the default fails, with `XX003`, [unparsable-definitions.md](unparsable-definitions.md) §3.3).
The two bits are mutually exclusive. The default survives serialize→load and is applied to
inserts after a reload. (This is `format_version` **8**.)

**Host functions in a default** ([extensibility.md §7.1.1](extensibility.md)). A host
function of any volatility may appear in a default, and nothing beyond the expression text is
persisted: a default's value is ordinary stored data once written, so a changed implementation
affects only future rows. A statement resolves only the defaults it can apply, so a missing host
function is `42883` only for a statement that would call it.

**Cost.** A constant default is pre-evaluated, so applying one evaluates no expression tree — an
`INSERT` with only literal defaults accrues the same base write cost as one with literal values (a
general expression *slot*, grammar.md §16, charges like an expression default). An
**expression default** evaluates a tree per row, so each application accrues `operator_eval` per
interior node (and the function's own units) in addition to the ordinary write charge (§4.4, grammar.md §12, CLAUDE.md §13). The ceiling (`max_cost`) aborts
mid-evaluation deterministically.

**Explicit all-default INSERT.** `INSERT INTO t DEFAULT VALUES` inserts exactly one row with every
column omitted. It is the direct spelling of the existing omitted-column path: constant defaults
stay free, expression defaults evaluate once for the row through the statement seam, no-default
columns take NULL, and the ordinary `23502`/CHECK/uniqueness/FK validations apply before the write.
It composes with `ON CONFLICT` and `RETURNING`. Matching PostgreSQL's grammar, an explicit column
list or `OVERRIDING` cannot precede this source (`42601`).

**Resetting a column on UPDATE.** `UPDATE t SET x = DEFAULT [WHERE ...]` applies `x`'s declared
default once per matched row, or NULL when the column has no default. It uses the same resolved
constant/expression default and per-statement entropy/clock seam as INSERT; the resulting value goes
through UPDATE's ordinary storage coercion, `NOT NULL`, CHECK, end-state uniqueness/FK validation,
index maintenance, and primary-key re-keying. Multiple DEFAULT assignments share the statement RNG
and every assignment still reads the old row, just like an ordinary multi-assignment UPDATE. A
constant/no default adds no expression cost; an expression default accrues its ordinary per-row
evaluation cost. Privilege preflight includes every named function in the selected default expression,
so each still requires the session's ordinary `EXECUTE` privilege before any row is evaluated.
`INSERT … ON CONFLICT … DO UPDATE SET x = DEFAULT` applies the same rule to the conflicting row,
evaluating the default only for rows actually updated ([upsert.md](upsert.md) §5).

## 3. Composite `PRIMARY KEY` (the table constraint)

`PRIMARY KEY (a, b, …)` declares the table's key over **one or more** named columns. It is
the engine's first **table-level** constraint and may appear anywhere among the column
definitions, interleaved like any other element (PostgreSQL's shape). The single-column
forms are equivalent: `PRIMARY KEY (a)` ≡ a column-level `a … PRIMARY KEY`.

**Resolution (at CREATE TABLE, deterministic order):** each named column must exist —
**`42703`** (`column <name> named in key does not exist`) — and may appear only once —
**`42701`** (`column <name> appears twice in primary key constraint`). A table has **at most
one** primary key across *both* forms: a second table constraint, or a table constraint plus
any column-level `PRIMARY KEY`, traps **`42P16`** (`multiple primary keys for table <name>
are not allowed`). All three codes and messages match PostgreSQL (CLAUDE.md §1,
oracle-checked).

**Every member is a key column.** Each member is implicitly `NOT NULL` (§1) and must be of a
key-encodable type — the same per-column rule as the column-level form: the integer types,
`uuid`, `timestamp`, `timestamptz`; a `text`/`decimal`/`bytea`/`boolean` member is the same
documented `0A000` narrowing ([types.md](types.md) §9/§11/§12/§13). Assigning a member column
in an UPDATE is allowed and **re-keys** the row (CLAUDE.md §11 step 6, §6.5 below — the
storage key is recomputed from the post-assignment members and the row moves; a resulting key
collision traps `23505`, like an INSERT).

**The key bytes are the concatenation** of the members' bare encodings, in **key order**
([encoding.md](encoding.md) §2.3 — now exercised). Every keyable type is fixed-width, so the
concatenation is self-delimiting and `memcmp` over the composite key equals the tuple's
lexicographic logical order; the stored scan order is `ORDER BY a, b, …` for free, and the
`ORDER BY` full-tie break "by primary key" (grammar.md §10) is the composite tuple.
Uniqueness is over the **whole tuple**: a duplicate `(a, b, …)` traps **`23505`** in
INSERT's two-phase pass; two rows sharing a prefix are distinct rows.

**Key order is the list order — any order.** `PRIMARY KEY (b, a)` keys the table by `b`
then `a`, independent of declaration order (PostgreSQL's behavior). *History:* the original
slice required list order to match declaration order (`0A000`) because the catalog persisted
the key only as per-column flag bits — a member *set* with no independent order. The
secondary-index catalog reshape (`format_version` 5 — [indexes.md §6](indexes.md),
[../fileformat/format.md](../fileformat/format.md)) records the key as an explicit ordinal
list in key order, which lifted the narrowing.

**Planner.** Primary-key pushdown (cost.md §3) treats the key as its ordered member tuple. A
maximal equality prefix bounds the corresponding storage-key prefix; equality on every member is
an exact point lookup, and a range on the first non-equality member tightens that prefix interval.
Predicates on a non-leading member alone never seed a bound (there is no skip-scan). The rule is
shared by SELECT, UPDATE/DELETE, correlated scans, join-relation pushdown, and index-nested-loop
inner scans; every consumer retains the complete predicate as a residual recheck.

**Persistence.** Since `format_version` 5 the catalog records the primary key as an explicit
**ordinal list in key order** (`pk_count` + column ordinals — format.md); the old per-column
flag `bit0` is retired (reserved, written 0). The cross-core byte fixture is the
`composite_pk_table.jed` golden; the out-of-declaration-order case is pinned by
`index_table.jed`.

## 4. `CHECK`

A `CHECK` constraint is a **row predicate**: a boolean expression over the table's columns
that every stored row must not falsify. It is enforced at the two write paths (INSERT and
UPDATE) on each candidate row; a row for which the expression evaluates to **FALSE** traps
**`23514`** (`check_violation`):

```
new row for relation <table> violates check constraint <name>
```

**TRUE and NULL both pass** (the SQL-standard rule PostgreSQL follows: only FALSE violates —
so `CHECK (a > 0)` admits a NULL `a`; combine with `NOT NULL` to forbid it). Every behavior
in this section is oracle-checked against PostgreSQL (CLAUDE.md §1).

### 4.1 Surface

Both positions, same constraint: a **column-level** `CHECK` (among a column's constraints)
and a **table-level** `CHECK` (a table element) are semantically identical — either may
reference **any** of the table's columns, including columns defined later in the statement
(PostgreSQL's model). The position feeds only the constraint's *textual definition order*
(naming, §4.3). An optional **`CONSTRAINT <name>`** prefix names the constraint; the prefix
is accepted only immediately before `CHECK` this slice (PostgreSQL allows it before any
constraint — a relaxable jed narrowing).

The expression is a general scalar expression (the full `expr` grammar: arithmetic,
comparisons, `AND`/`OR`/`NOT`, `IS NULL`, `IS DISTINCT FROM`, `IN`, `BETWEEN`, `LIKE`,
`CASE`, `CAST`, scalar function calls), restricted at CREATE TABLE:

- it must be **boolean-typed** (NULL counts as boolean) — else **`42804`**
  (`argument of CHECK must be boolean`);
- a **subquery** is rejected — **`0A000`** (`cannot use subquery in check constraint`);
- an **aggregate** is rejected — **`42803`**
  (`aggregate functions are not allowed in check constraints`);
- a **bind parameter** `$N` is rejected — **`42P02`** (`there is no parameter $N`);
- column references resolve against this table only: an unknown column is **`42703`**, a
  qualifier other than the table's name is the resolver's usual **`42P01`**. A reference may
  be table-qualified (`CHECK (t.a > 0)` inside `CREATE TABLE t`).

All codes and messages match PostgreSQL (oracle-probed), with one documented divergence: jed
checks the **structural** rejections (subquery / aggregate / parameter, a single
depth-first pre-walk) before resolving names and types, while PostgreSQL interleaves them in
parse order — so a statement containing *both* kinds of error in one expression may report a
different (equally valid) error than PG. Recorded in the oracle-override ledger.

### 4.2 Validation order at CREATE TABLE (deterministic, PG-matched)

1. Columns are processed as before (duplicate name `42701`, type resolution, the PK gates,
   `DEFAULT` coercion — §2). Both `CHECK` forms are *collected* in textual order, not yet
   validated.
2. The table-level `PRIMARY KEY` constraints resolve (§3) — PK errors fire before any check
   expression is examined (PG's order: index constraints transform first).
3. Each check **validates** in textual definition order: the §4.1 pre-walk, then name/type
   resolution, then the boolean gate.
4. Each check is **named** in textual definition order (§4.3); a name collision traps
   **`42710`** (`constraint <name> for relation <table> already exists` — the template
   generalized to PG's wording when `UNIQUE` joined the per-table constraint namespace,
   §5). All validation (step 3) precedes all naming — a `42703` in a later check fires
   before a `42710` between earlier ones (oracle-probed).

**`DEFAULT` is not checked against `CHECK` at CREATE TABLE** (matching §2's `NOT NULL` rule
and PostgreSQL): `a int DEFAULT -5 CHECK (a > 0)` is accepted; the `23514` fires only when
the default is applied to an inserted row.

### 4.3 Naming

An explicit `CONSTRAINT <name>` is used as the name (names follow the engine's identifier
convention: bare spellings fold to lowercase, quoted spellings are exact, comparisons are
byte-exact — [grammar.md §3](grammar.md)). Otherwise the name
is **derived, PostgreSQL's algorithm**: let the *referenced columns* be the distinct columns
the expression mentions —

- exactly one → `<table>_<column>_check`;
- zero or several → `<table>_check`;
- if that name is taken (by any earlier-named check, explicit or derived, or by a constraint
  of another table in the same schema — below), append the smallest positive integer that
  frees it (`<table>_<column>_check1`, `…2`, …).

A name that would exceed the 63-byte identifier limit is cut to fit, PostgreSQL's way — the
longer of the table and column parts shortened first, the suffix applied to the label
(`check1`), never splitting a character ([grammar.md §3.1](grammar.md)).

Derived names are built from the **exact** table/column names (no case change — a quoted
`"Tab"` gives `Tab_…_check`, as PostgreSQL). Naming is a single pass in textual definition order — an
explicit name colliding with an *earlier* derived name is `42710` (derived names never
yield; oracle-probed).

**A derived name walks the whole schema.** PostgreSQL's `ChooseConstraintName` (and
`ChooseRelationName` for a constraint's index) skips a candidate that *any* constraint in the
table's namespace already holds, not only one of this table's. jed matches it: every derived
constraint name — `CHECK` (here), `UNIQUE` (§5.3), `FOREIGN KEY` (§6.2 step 7), and `EXCLUDE`
([gist.md §7](gist.md)), at `CREATE TABLE` and at `ALTER TABLE … ADD` — is suffix-walked past the
constraint names (checks, unique constraints, foreign keys, exclusion constraints) of **every
table of the same database domain**. A domain is jed's equivalent of a PostgreSQL schema:

- the **main database** is one schema;
- the session's **temporary tables** are another — PostgreSQL's `pg_temp` is its own schema, so a
  temp table's derived name never yields to a persistent table's constraint, nor the reverse
  (the relation namespace is still shared, [temp-tables.md §3](temp-tables.md));
- each **attached database** is its own — it is a separate database
  ([attached-databases.md §3](attached-databases.md)).

The other tables are read as the statement found them (an `ALTER TABLE` that cascades away
another table's FK does not free that name for its own later `ADD` — a corner PostgreSQL
resolves the other way). An **explicit** name still collides only within its own table (`42710`),
as PostgreSQL's per-relation `ConstraintNameIsUsed`, so two tables may hold the same explicit
constraint name. The table's primary key takes no part: its derived `<table>_pkey` is not
persisted (§5.4), and no derived name of another label can equal it.

### 4.4 Enforcement

At INSERT (both sources, including `INSERT … SELECT`) and UPDATE, **per candidate row**,
inside the existing two-phase / all-or-nothing pass (grammar.md §12): after the row's values
are coerced (`22003`) and `NOT NULL` is applied (`23502` — NOT NULL fires before CHECK,
PG's order), and **before** the storage key is built and checked (`23505` — CHECK fires
before a duplicate key, PG's order), every check constraint is evaluated against the
candidate row **in name order** (ascending byte order of the name — PostgreSQL
evaluates checks sorted by name, oracle-probed; `aa` fires before `zz` regardless of
definition order). The first FALSE aborts the statement with `23514`; nothing is written.

- **UPDATE** evaluates **every** check on each post-assignment row (not only checks
  mentioning assigned columns — same observable result as PG, and the deterministic-cost
  contract needs the fixed rule). Rows the WHERE does not match evaluate nothing.
- A runtime error inside a check expression propagates as itself (`22012` on a division by
  zero, etc.) — same as any expression evaluation.
- Checks reference at most the candidate row, so evaluation needs no storage reads; on
  UPDATE the row is already fully resident at evaluation time (the §14 large-values
  resolve-on-rewrite precedes it).

**Cost.** A check evaluation is ordinary expression evaluation through the metered
evaluator: `operator_eval` per interior node (and `decimal_work` where decimal arithmetic
fires), per check, per candidate row ([cost.md](cost.md) §3). An `INSERT … VALUES` into a
checked table therefore pays evaluation cost in addition to `row_write`. The ceiling (`max_cost`) aborts mid-validation deterministically like any other
expression work.

### 4.5 Persistence

A check constraint is stored in the table's catalog entry as its **name** plus its
**expression text**, under `format_version` **4** ([../fileformat/format.md
](../fileformat/format.md)): after the column entries, a `check_count` and per-check
`(name, expr_text)` pairs, ordered by the **evaluation order** (name byte order).
The expression text is the **re-rendered source token sequence** (format.md defines the
per-token rendering — a closed, recursion-free byte contract identical across cores; since
`format_version` 37 a bare word renders folded, i.e. lowercase, keywords included, and a quoted
identifier renders quoted, so `CHECK ("Qty" > 0 AND b IS NOT NULL)` persists as
`"Qty" > 0 and b is not null` — [grammar.md §3](grammar.md)); on
load each core re-parses the stored text with its ordinary expression parser, and a commit
writes the retained text back verbatim, so the catalog bytes are stable across
create → commit → load → commit. Stored text this binary cannot parse (a newer jed's syntax) is
not corruption: the check is kept, unparsed, and a statement that evaluates it fails with `XX003`
([unparsable-definitions.md](unparsable-definitions.md) §3.2).

**Host functions in a check** ([extensibility.md §7.1.2](extensibility.md), `format_version`
35). A host function in a `CHECK` must declare a `component_id` (`42P17`), and its
volatility is not gated. Each check entry gains a `check_flags` byte and, when it calls host
functions, persists their resolved `(signature, component_id, semantic_version)` dependency list. A
statement that evaluates the check refuses a mismatched registration with `XX002` before mutation.
Reads never evaluate a check and are unaffected. The rebuild is `ALTER TABLE t DROP CONSTRAINT c,
ADD CONSTRAINT c CHECK (...)`.

## 5. `UNIQUE`

A `UNIQUE` constraint forbids two rows from sharing a value tuple over its member columns.
**A UNIQUE constraint IS a unique secondary index** — jed materializes the constraint as
nothing but an [indexes.md](indexes.md) index with the `unique` flag, named per PG's
constraint convention. There is no separate constraint object: the index's name is the
constraint's name (it is what the `23505` message reports), and the enforcement semantics
live with the index ([indexes.md §8](indexes.md) — *NULLS DISTINCT*, the write-time checks,
`CREATE UNIQUE INDEX`). This section is the CREATE TABLE surface. Everything here is
oracle-probed against PostgreSQL 18 except the documented divergences.

`EXCLUDE (a WITH =, b WITH =)` — the all-`=` exclusion, btree by default
([gist.md §7.2](gist.md)) — enforces the same rule but is **not** a UNIQUE constraint: its backing
ordered index is not unique, a conflict is `23P01` with the exclusion `Detail`, and it is neither a
FOREIGN KEY target nor an `ON CONFLICT` column-list arbiter, as in PostgreSQL.

### 5.1 Surface and resolution

Both positions, same constraint: a **column-level** `[CONSTRAINT name] UNIQUE` is the
one-member form over its own column; a **table-level**
`[CONSTRAINT name] UNIQUE (a, b, …)` lists one or more members
([grammar.md §31](grammar.md)). Constraints are collected in **textual definition order**
(a column-level one at its column's position), like checks.

**Resolution** (per constraint, in textual order, after the table-level `PRIMARY KEY`
constraints and **before** any `CHECK` validates — PG's order, probed): each member must
exist — **`42703`** (`column <name> named in key does not exist`, the PK wording) — appear
once — **`42701`** (`column <name> appears twice in unique constraint`) — and be of a
key-encodable type — **`0A000`** (the same documented narrowing as a PK member / index key
column; *unlike* a PK member, a UNIQUE member stays **nullable**).

### 5.2 Dedup and the PK fold (PG-matched, probed)

A uniqueness requirement already guaranteed elsewhere is **folded away**, matching
PostgreSQL:

- a UNIQUE constraint whose member list is **identical to the primary key's** (same
  columns, same order) creates nothing — the PK already enforces it (`a int PRIMARY KEY
  UNIQUE` and `PRIMARY KEY (a, b) … UNIQUE (a, b)` each yield one index-free PK); a
  *differing order* (`UNIQUE (b, a)` against `PRIMARY KEY (a, b)`) is a distinct
  constraint and stays;
- two UNIQUE constraints with **identical member lists** fold into one. The surviving
  name is the **first explicitly-named** one's, if any (`a int UNIQUE, CONSTRAINT named
  UNIQUE (a)` keeps `named` — probed); with no explicit name the one auto-name derives.
  Identical lists with two *different* explicit names also fold (PG keeps the first —
  `CONSTRAINT x UNIQUE (a), CONSTRAINT y UNIQUE (a)` keeps `x`).

A repeated bare `UNIQUE` on one column is the trivial case of the same fold.

### 5.3 Naming the backing index

After the folds, each surviving constraint names its index, in textual order:

- an **explicit** `CONSTRAINT <name>` is used as the name; it is checked against the
  **relation namespace** first — tables (including the one being created) and indexes,
  `42P07` — then against the table's **constraint names** (its checks) — `42710`
  (`constraint <name> for relation <table> already exists`). Relation before constraint
  is PG's probed order;
- an **omitted** name derives PostgreSQL's choice: the exact-name
  `<table>_<col>_<col>…_key` (members in list order), suffix-walked past **both**
  namespaces (a check named `t_a_key` pushes the derived name to `t_a_key1` — probed) — the
  constraint namespace being the whole schema's (§4.3) — cut to fit 63 bytes
  ([grammar.md §3.1](grammar.md)).

The `_key` suffix (vs `CREATE INDEX`'s `_idx`) is the only naming difference from a plain
index; the walk rule is otherwise [indexes.md §2](indexes.md)'s.

### 5.4 Enforcement and the violation message

Enforcement is the unique index's ([indexes.md §8](indexes.md)): at INSERT and UPDATE,
inside the two-phase / all-or-nothing pass, **after** the primary-key duplicate check. A
violation traps **`23505`** (`unique_violation`):

```
duplicate key value violates unique constraint: <name>
```

`<name>` is the violated unique index's name. The **primary key's own** `23505` reports
the derived `<table>_pkey` (from the exact table name, cut to fit 63 bytes — PostgreSQL's
auto-name for the PK index, [grammar.md §3.1](grammar.md)). jed
does **not** persist or reserve that name: `CREATE INDEX t_pkey ON t (a)` is legal in jed
where PG would collide — a documented divergence (the PK has no index object here). The same
fact means the derived name never takes PG's collision suffix: where PostgreSQL would name a PK
`<table>_pkey1` because `<table>_pkey` is already a relation (an index so named, or another
table's PK whose 63-byte-cut name coincides), jed still reports `<table>_pkey`.

When one row violates several uniqueness constraints, the reported one is: the **primary
key first**, then the unique indexes in the catalog's **ascending name byte order**
(jed's standing deterministic order — checks fire in name order the same way, §4.4).
PostgreSQL reports in index *creation* order, which jed does not persist — a documented
divergence (the code is identical; only the choice of reported name differs).

### 5.5 Persistence and ownership

The backing index is stored like any other, with its **`unique` flag** in the per-index
catalog flags byte (`format_version` **6** — [../fileformat/format.md](../fileformat/format.md),
[indexes.md §6](indexes.md)), plus an **`is_constraint` flag** (`format_version` **50**, bit5)
that tells a UNIQUE constraint's index from a bare `CREATE UNIQUE INDEX`. Both enforce alike;
the flag decides only which is a *constraint*, as PostgreSQL's `pg_constraint` row does:

- `DROP INDEX` of a constraint's index is **`2BP01`** (*cannot drop index … because constraint …
  requires it*, hint *You can drop constraint … on table … instead.*); `ALTER TABLE … DROP
  CONSTRAINT` drops the constraint and its index together.
- `ALTER TABLE … DROP CONSTRAINT`, `RENAME CONSTRAINT` and `ON CONFLICT ON CONSTRAINT` naming a
  bare unique index are **`42704`**, and `jed_constraints` does not list one. A bare unique index is
  still a FOREIGN KEY target and an `ON CONFLICT` column-list arbiter, as in PostgreSQL.
- `DROP INDEX` of a bare unique index that is the **last unique key covering a FOREIGN KEY's
  referenced column set** (the parent's primary key or another unique index on the same set counts
  as a cover) is **`2BP01`** (*cannot drop index … because other objects depend on it: constraint
  … on table …*, the `DROP TABLE` shape of §6.10): the FK's existence probe (§6.4) walks that key,
  so removing it would leave the constraint unenforceable. Drop the constraint first. The dependency
  scan runs over the index's own domain only (an FK never crosses the temp/persistent line,
  [temp-tables.md](temp-tables.md) §8). **Divergence:** PostgreSQL binds the FK to one specific index
  at `CREATE` and refuses to drop *that* one even when a twin unique index remains; jed resolves the
  referenced set against any covering unique key (§6.2 step 4), so only the last cover is protected.
  A catalog that nonetheless holds an FK with no covering unique key (a malformed file) fails the
  probe closed with `XX001` rather than crashing.

A reloaded database enforces exactly as the creating session did. The byte fixture is the
`unique_table.jed` golden (`t_v_key` and `wv` are constraints, `uq` is not).

## 6. `FOREIGN KEY`

A `FOREIGN KEY` constraint is a **referential** constraint: the *referencing* (child) table's
foreign-key columns must, in every row, hold a value tuple that exists as a key of the
*referenced* (parent) table — or be (partly) NULL, which is exempt. It is the engine's first
**cross-table** constraint, so unlike `CHECK`/`UNIQUE` it is enforced at **four** write sites: a
child `INSERT`/`UPDATE` must find its key in the parent, and a parent `DELETE`/`UPDATE` must not
strand a child. A violation traps **`23503`** (`foreign_key_violation`). Everything here is
oracle-probed against PostgreSQL 18 (CLAUDE.md §1) except the documented divergences (§6.7).

### 6.1 Surface

Both constraint positions, same constraint:

- **column-level** `col type [CONSTRAINT name] REFERENCES parent [( refcol )] [MATCH …] [actions]` — the
  one-member form; the local column is the column being defined, and the referenced-column list is
  optional (defaults to the parent's primary key);
- **table-level** `[CONSTRAINT name] FOREIGN KEY (a, b, …) REFERENCES parent (x, y, …) [MATCH …] [actions]` —
  one or more local columns, paired positionally with the referenced columns.

Constraints are collected in **textual definition order** (a column-level one at its column's
position), like checks and uniques. The local-column and referenced-column lists reuse the
`PRIMARY KEY` list shape (bare names, non-empty). An optional `MATCH FULL | MATCH SIMPLE` follows
the referenced-column list (§6.3). `actions` is zero or more `ON DELETE` / `ON UPDATE
referential_action` clauses, each at most once, in either order, after the match type
(grammar.md §43).

### 6.2 Resolution (at CREATE TABLE, deterministic, PG-matched)

FK constraints resolve **after** the table-level `PRIMARY KEY`, the `UNIQUE` constraints, and the
`CHECK` constraints (PostgreSQL's order, probed), each in **textual definition order**:

1. **Local columns.** Each local column must exist in the table being created — **`42703`**
   (`column <name> named in key does not exist`, the PK wording) — and appear once — **`42701`**
   (`column <name> appears twice in foreign key constraint`). A local column may be of any type
   here; the type gate is the cross-check in step 5.
2. **Parent table.** Look it up by exact name ([grammar.md §3](grammar.md)). It may be the table being
   created — a **self-reference** — in which case it resolves against the in-progress definition
   (its columns, its just-resolved PK, its just-named unique indexes). A missing parent is
   **`42P01`** (`table does not exist: <name>`). A parent that is a **view** is **`42809`**
   (*referenced relation "v" is not a table*, PostgreSQL's code; [views.md](views.md) §2). The name
   takes the temp-first resolution walk, and the parent must be of the child's kind — a session-local
   temp table references only temp tables, a persistent table only persistent ones, else **`42P16`**
   (PostgreSQL's persistence rule; [temp-tables.md](temp-tables.md) §8). Every later step and all
   enforcement then stay within that one domain. The parent is a `qualified_table`
   ([attached-databases.md](attached-databases.md) §4): a `main.` / `temp.` qualifier pins the
   implicit scope, so the name is looked up there alone (a validation gate — preclude-overlaps keeps
   a name in one scope; a self-reference may spell its own table with its own scope's qualifier) and
   the persistence rule then applies as for a bare name; an attachment qualifier is a
   **cross-database foreign key**, which attached-databases.md §8 forbids — **`0A000`** (*a foreign
   key may not reference a table in another database*); an unknown qualifier is **`42P01`**
   (*database "x" is not attached*). The same resolution serves `ALTER TABLE … ADD FOREIGN KEY`.
3. **Referenced columns.** An omitted `(refcol …)` list defaults to the **parent's primary key**
   (in PK key order); a parent with no primary key is **`42704`**
   (`there is no primary key for referenced table <parent>`) — PG's code for the omitted-list case
   specifically (the default is the PK, so a parent UNIQUE does not satisfy it), distinct from the
   explicit-no-match `42830` in step 4. An explicit list resolves against the parent — unknown
   column **`42703`**, repeated **`42701`**. The referencing and referenced counts must **agree** —
   else **`42830`** (`number of referencing and referenced columns for foreign key disagree`).
4. **The referenced columns must be a unique key of the parent.** Their *set* must equal the
   parent's primary-key column set **or** the column set of one of the parent's UNIQUE constraints
   (a unique index, §5 / [indexes.md §8](indexes.md)) — else **`42830`** (`there is no unique
   constraint matching given keys for referenced table <parent>`). This is what makes the existence
   probe (§6.4) a point/prefix lookup rather than a scan, and matches PG (which requires a unique or
   primary-key constraint on the referenced columns). When several match, the **primary key wins**,
   then unique indexes in ascending name byte order (jed's standing deterministic order) — the
   choice only fixes which physical tree the probe walks; the result is identical.
5. **Types must be comparable.** Each local column and its paired referenced column must be one of
   these pairs — else **`42804`** (`foreign key constraint <name> cannot be implemented: key columns
   <local> and <ref> are of incompatible types`):

   - the **same** type (a typmod is not part of the type: `varchar(3)` pairs with `text`,
     `decimal(6,2)` with `decimal`; a container pairs only with the identical container);
   - **two integer types**, in either direction (`i16`, `i32`, `i64`);
   - an **integer** local column referencing a **`decimal`** column;
   - **`f32` with `f64`**, in either direction.

   PostgreSQL accepts a pair when the referenced column's btree operator family holds an equality
   from the referencing type, or the referencing type casts implicitly to the referenced one
   (`ATAddForeignKeyConstraint`). That is exactly the pairs above within jed's comparison matrix
   ([../types/compare.toml](../types/compare.toml)): `integer_ops` and `float_ops` hold the
   cross-width equalities, and integer → `numeric` is an implicit cast. `decimal` → integer is
   `42804` in both (no cast, no operator). PostgreSQL also accepts integer/`numeric` → float (an
   implicit cast to `float8`) and the `date`/`timestamp`/`timestamptz` pairs (`datetime_ops`); jed
   rejects them (§6.7): its matrix compares none of the datetime pairs, and an integer or `decimal`
   meets a float only through a many-to-one cast, not an exact equality. Every admitted local type is
   key-encodable, like the referenced PK/unique column, so no separate `0A000` type gate is needed.

   The pairing is derived from the two column types, so nothing about it is persisted (§6.9). A
   local column's value matches a parent key it **equals**: before a probe, each value is taken as its
   equal of the paired column's type — an integer as itself in another integer type when in range, an
   integer as the exact `decimal`, an integral in-range `decimal` as the integer, `f32` widened to
   `f64`, a `f64` as the `f32` holding exactly the same value. A value with no equal there (an
   integer outside a narrower type's range, `5.5` against an integer, the `f64` `0.1` against an
   `f32`) **matches no key** — child-side `23503`, and never a referencing row on the parent side.
   Equality is exact in every admitted pair, so the converted value encodes to exactly the key of every
   equal stored value, in either direction (§6.4, §6.5 step 3).
6. **Referential actions.** `NO ACTION` (the default), `RESTRICT`, `CASCADE`, `SET NULL`, and
   `SET DEFAULT` are accepted and stored. The three write actions are executed by the parent-side
   mutation closure described in §6.6.
7. **Naming.** An explicit `CONSTRAINT <name>` is used as the name; otherwise the name is derived,
   PostgreSQL's algorithm: exact-name `<table>_<localcol>_<localcol>…_fkey` (every local column in
   list order, joined by `_`, cut to fit 63 bytes — [grammar.md §3.1](grammar.md)), suffix-walked
   past the table's **constraint namespace** (its checks, its UNIQUE constraints — PostgreSQL
   creates a table's indexes before its FKs — and earlier FKs) and the constraint names of the
   schema's other tables (§4.3), with the smallest positive integer that frees it (`…_fkey1`,
   `…_fkey2`, …). An explicit name colliding with an existing check, UNIQUE, or FK name of the
   table is **`42710`** (`constraint <name> for relation <table> already exists`). The FK shares the per-table **constraint** namespace with
   `CHECK` (§4.3); it creates **no** relation object, so — unlike a `UNIQUE` constraint's backing
   index — its name is **not** in the relation namespace and never collides with a table/index name
   (a minor divergence, §6.7).

All resolution precedes any write; a failure aborts CREATE TABLE having created nothing.

### 6.3 MATCH SIMPLE and MATCH FULL (the NULL rule)

An FK carries a **match type**, written after the referenced-column list and before the actions
(`REFERENCES p (a, b) MATCH FULL ON DELETE CASCADE`; grammar.md §43). It governs only a referencing
tuple that contains a NULL — PostgreSQL's `ri_triggers.c` calls this "the only case that differs
between the three kinds of MATCH":

- **`MATCH SIMPLE`** — PostgreSQL's default, and jed's when the clause is omitted. A child row is
  **exempt** from the FK check if **any** of its foreign-key columns is NULL (the whole tuple passes,
  even when the non-NULL components match no parent).
- **`MATCH FULL`** — a child row is exempt only when **all** of its foreign-key columns are NULL. A
  tuple that mixes NULL and non-NULL values is a violation in itself, whatever the non-NULL values are:
  **`23503`** with the child-side message (§6.4) and PostgreSQL's DETAIL sentence `MATCH FULL does not
  allow mixing of null and nonnull key values.` in the structured `Detail` field
  ([error-fields.md](error-fields.md) §9.2). The sentence names no values, so the §9.4 privilege gate
  never degrades it (PostgreSQL emits it unconditionally too).
- **`MATCH PARTIAL`** — not implemented by PostgreSQL either; it is rejected at parse with PostgreSQL's
  **`0A000`** `MATCH PARTIAL not yet implemented`.

Either way a row whose FK columns are **all non-NULL** is checked against the parent. For a
single-column FK the two match types are indistinguishable. The MATCH FULL rule applies wherever
the child side is checked: INSERT, UPDATE of an FK column, the `ON CONFLICT DO UPDATE` arm, the
generated rows of a `SET NULL` / `SET DEFAULT` action (§6.6 — `SET NULL` nulls every member, so it
always passes; a `SET DEFAULT` whose defaults mix NULL and non-NULL fails), and `ALTER TABLE … ADD
FOREIGN KEY` validation of existing rows (PostgreSQL's `RI_Initial_Check` reports the mix rather than
the missing parent). Within that order a partly-NULL row is reported at the position its existence
check would have been. The **parent side** (§6.5) is unchanged: under MATCH FULL no partly-NULL child
row can exist, and an all-NULL one references nothing, exactly as under MATCH SIMPLE.

Mechanically the exemption reuses the [indexes.md §3](indexes.md) NULLS-DISTINCT machinery: a row's
**probe key** is built only when every FK component is present; a `None`/`null` probe (any NULL)
skips the check — the same primitive `indexPrefixKey` returns for a NULL unique-index member — after
a MATCH FULL FK has rejected a partly-NULL tuple.

### 6.4 Enforcement — the child side (INSERT / UPDATE of the referencing table)

Inside the existing two-phase / all-or-nothing pass (grammar.md §12), once **every** candidate row
has passed its own constraints (NOT NULL `23502`, CHECK `23514`, the PK/UNIQUE duplicate checks
`23505`, exclusion `23P01` — FK fires **last**, PG's order; §7 step 6), each candidate row is checked
against each FK on the table:

- build the probe tuple from the candidate row's FK-column values; if any is NULL, **skip**
  (§6.3) — unless the FK is `MATCH FULL` and the tuple is only partly NULL, which is `23503`;
- otherwise the key must exist in the parent — **either** in the parent's committed rows **or** in
  the **end state of this statement's own batch** (so a multi-row `INSERT` whose later rows supply
  the parent key for earlier rows succeeds, and a self-referential `INSERT` resolves within the
  batch — PG's end-of-statement semantics, probed). Absent → **`23503`**:

  ```
  insert or update on table <table> violates foreign key constraint <name>
  ```

The probe is a **point lookup** when the referenced columns are the parent's PK (encode the FK
values in the parent's PK key order — §6.8 — and `parentStore.get(key)`), or a **unique-prefix
range probe** when they are a UNIQUE index (build the index prefix in index-key order and probe the
parent's index store, [indexes.md §8](indexes.md)). The batch end-state is consulted by scanning the
statement's already-prepared candidate rows for a matching referenced tuple.

**Pin (artifact).** When several (row, FK) pairs fail, the one reported (its `ConstraintName`,
[error-fields.md](error-fields.md)) is the first in **FK-major** order: FKs in ascending name byte
order, and within one FK the candidate rows in candidate order. So if row 1 fails only `fk_b` and
row 2 fails only `fk_a`, jed reports `fk_a`. The SQLSTATE is `23503` either way. PostgreSQL queues
its RI triggers per row, so it is row-major and reports `fk_b` there (probed, PG 18). jed's order
came from the first core's loop structure; row-major (PG's) is the less accidental choice. The same
order applies to UPDATE, MERGE and `ON CONFLICT DO UPDATE`, and to the queue a data-modifying
`WITH` settles (each sub-statement enqueues in this order).

**UPDATE (child side).** An FK is re-checked on a row **only when the statement assigns one of its
local columns** (otherwise the value is unchanged and still valid — the same skip the index
maintenance uses, indexes.md §4). The check runs on the post-assignment row, in UPDATE's phase 1,
against the **committed parent state plus the statement's end state**, exactly as INSERT.

**Inside a data-modifying `WITH`.** Each sub-statement still validates its own batch, but the stored
probe — and a MATCH FULL rejection — is queued instead of settled, together with the parent-side
`NO ACTION`/`RESTRICT` searches of §6.5; the queue is settled in order once the whole statement has
run, against the working state every sub-statement produced (PostgreSQL's end-of-statement RI
triggers; [writable-cte.md](writable-cte.md) §7). Referential actions (§6.6) are not deferred.

### 6.5 Enforcement — the parent side (DELETE / UPDATE of the referenced table)

A parent mutation must not leave a child pointing at a key that no longer exists. The directly
targeted parent rows are written in phase 2; the action closure then visits each FK in any **other**
table (and the table itself, for a self-reference) that references this table:

- **DELETE.** For each deleted parent row, the referenced tuple **disappears** unless another
  (non-deleted) parent row still carries it — but the referenced columns are unique, so a deleted
  row's tuple is unique to it. A non-writing action rejects any child row that still references that
  tuple after the write actions finish → **`23503`**:

  ```
  update or delete on table <table> violates foreign key constraint <name>
  ```

- **UPDATE.** A referenced column — **primary-key** (now re-keyable, §11 step 6 / CLAUDE.md) or
  **UNIQUE** — may change. jed computes the set of referenced tuples that were present in the
  updated rows' **old** values but are **absent from the statement's end state** (`old_tuples −
  new_tuples`, over the updated rows; untouched rows keep their values and, by uniqueness, cannot
  hold a disappearing tuple). A non-writing action rejects each such **disappearing** tuple when a
  child still references it after write actions finish → **`23503`**. For a **self-referencing** FK
  the child *is* this table, so "references it" includes
  an updated row's **own new** local-column value: re-keying a row away from an id it still points
  at strands itself (`23503`). A referenced-value **swap** (or a key cascade) therefore succeeds
  (the end state still contains every referenced tuple) where PostgreSQL's per-row check fails on
  the transient — the same end-state divergence `UNIQUE` carries (§6.7, [indexes.md §7](indexes.md)).

Finding the children is the **reverse** of the child-side probe. PostgreSQL does not auto-index a
child's FK columns, and neither does jed; but, like PostgreSQL, jed **uses** such an index when one
exists. For each pending check (one per inbound NO ACTION/RESTRICT FK × disappearing parent tuple)
the engine picks a **reverse access path** on the child table, deterministically from the catalog:

1. **A usable child key.** A child B-tree is usable when its **leading `k` key columns** (`k` = the
   FK's width) are, as a **set**, exactly the FK's local columns, and every leading column whose type
   is `text` has the **same effective collation** as its paired referenced parent column and that
   collation is **not version-skewed** ([collation.md](collation.md) §8) — so a stored key and the
   probe agree on the parent's equality. The candidates are the child's **primary key** (its
   members in key order) and every **ordered B-tree secondary index**, unique or not, that is
   **not partial** and whose leading `k` keys are **plain columns** (an expression key, GIN, GiST,
   or a partial index never qualifies: a partial index can omit a referencing row). Every key
   column after the leading `k` must be a **fixed-width scalar** (a constant-key-width layout class,
   `interval` included — [layout-classes.md](layout-classes.md) §3), so an entry's storage-key suffix
   can be located by skipping fixed-width slots (the [indexes.md §5.1](indexes.md) rule); a child
   PK always qualifies on this point, since its tail is the rest of the storage key itself. A child
   key is usable whatever the paired types (§6.2 step 5): every admitted equality is exact, so the
   child rows equal to a parent tuple hold exactly one encoded key.
2. **Tie order.** When several qualify, the **primary key** wins, then indexes in ascending
   name byte order — the planner's canonical access-path tie order
   ([estimator.md](estimator.md)). Every qualifying path returns the same answer; the order only
   fixes which tree is probed, and so the cost.
3. **The probe.** The disappearing parent tuple's values are re-encoded in the **chosen child
   key's column order**, each first taken as its equal of the child column's type (§6.2 step 5) and
   then encoded with that type and the child column's collation (the parent's, by the collation gate
   above): bare member encodings concatenated for the PK, `0x00`-tagged slots for an index
   ([indexes.md §3](indexes.md)). A parent value the child type cannot hold (an `i64` beyond a child
   `i16`'s range, a non-integral `decimal` against a child integer) has no referencing row: the
   check passes with no probe. The child holds a
   referencing row iff the half-open prefix range `[P, prefix-successor(P))` holds **any** entry.
   No row is reconstructed: every member of `P` is non-NULL, so a matching key is a complete,
   non-NULL FK tuple (MATCH SIMPLE is satisfied by construction).
4. **Fallback — the full scan.** With no usable key, jed scans the child in storage-key order for a
   row whose FK tuple equals the disappearing parent tuple (MATCH SIMPLE: a child row with any NULL
   FK column references nothing and is skipped), stopping at the first match. This is O(child rows)
   per check, which is why the work is now **metered** (§6.11): indexing the FK columns turns it
   into O(log child rows).

Either path observes the statement's **end state** (the working snapshot after every generated
write, whose index stores are maintained in phase 2). The answer is identical on every path, so the
visible behavior — whether `23503` fires and which FK it names — does not depend on the choice. When
more than one FK is violated, the reported one is deterministic: referencing tables in ascending
name byte order, then FKs in name order.

The scan fallback resolves the child's FK columns through the child store before encoding a
probe. Persisted rows may defer even small inline values, as well as compressed or external
values ([lazy-record.md](lazy-record.md)); key encoders accept only materialized values.
Resolve only the local FK-column mask on a private row copy. Unrelated payloads stay deferred,
shared snapshots stay immutable, and decoding or I/O failures propagate normally.

### 6.6 Referential actions

The grammar and executor support the full `ON DELETE` / `ON UPDATE` action set:

- **`NO ACTION` / `RESTRICT`** reject a parent mutation whose final action-closure state would
  orphan a child (`23503`, §6.5). They are identical in jed: PostgreSQL distinguishes them through
  deferrability (`NO ACTION` may be deferred, `RESTRICT` is immediate), but jed has no deferred
  constraints and validates both at the statement boundary (the deferred design, awaiting
  decisions: [deferrable-constraints.md](deferrable-constraints.md)).
- **`ON DELETE CASCADE`** deletes every child row whose complete, non-NULL FK tuple matched a
  deleted parent tuple. Those child deletes recursively apply their own inbound actions.
- **`ON UPDATE CASCADE`** assigns each matching child FK tuple the parent row's new referenced
  values, positionally. Every changed parent row contributes an `old tuple -> new tuple` mapping.
  The mappings are applied as one child-table update, so a multi-row key swap does not visit an
  already-cascaded child twice. When the local column's type differs from the referenced one
  (§6.2 step 5), the new value is assigned with PostgreSQL's assignment cast: an integer is
  range-checked (`22003`), a `decimal` rounds half away from zero to an integer (`22003` out of
  range), a `f64` rounds to the nearest `f32` (`22003` on overflow), and an `f32` widens. The
  rewritten row is then checked like any other (§6.4), so a rounded value that names no parent is
  `23503`.
- **`SET NULL`** assigns SQL NULL to **every** local member column of the matching FK. Ordinary
  assignment validation follows: a `NOT NULL` member raises `23502` and the entire originating
  statement is rolled back.
- **`SET DEFAULT`** assigns each local member column its declared default, or NULL when the column
  has no default, once per affected child row. Expression defaults use the same host-injected
  clock/entropy/sequence seams as ordinary DML. The resulting row is validated normally; in
  particular, a default tuple that names no parent raises `23503`.

**Keyed target.** A generated write action is one child `UPDATE`/`DELETE` per (FK × parent
mutation batch), but it is not driven by a SQL predicate. It carries an internal **keyed target**:
the batch's distinct, complete (non-NULL) old parent tuples. Its rows are gathered through the same
reverse path §6.5 chooses for the FK:

- **With a usable child key**, each distinct tuple is one prefix probe `[P, prefix-successor(P))`
  of that key. On the PK the probe is a bounded scan of the child; on an index each admitted entry
  is followed by a point lookup of its child row. The gathered rows are de-duplicated and then
  visited in **storage-key order**.
- **Without one**, the child is scanned once in storage-key order.

Either way a row is a target iff its FK tuple, encoded in the parent's key space, is one of the
batch's tuples. That hash-set membership test replaces the former generated OR of tuple
equalities. `ON UPDATE CASCADE` likewise takes each target row's new FK values from the batch's
`old tuple -> new tuple` map. It no longer evaluates an N-arm `CASE`. The work is therefore
O(tuples × log child + targets) with a usable key and O(child + tuples) without, instead of
O(tuples × child). The mapped, NULL, or default value then enters the ordinary assignment
pipeline unchanged, including coercion, `varchar(n)` length, and `NOT NULL`. RETURNING and
`rows_affected` are unaffected.

Actions run inside the originating statement's all-or-nothing mutation closure. The directly
targeted parent rows are phase-2-written first; then inbound write actions run to a fixed point;
finally `NO ACTION`/`RESTRICT` checks observe that resulting state. This ordering lets a cascade
remove or repair a child before a sibling non-writing FK is checked. Generated UPDATEs and DELETEs
use the ordinary row pipeline: coercion / NOT NULL, CHECK, PK/UNIQUE/EXCLUDE, outgoing FKs, index
maintenance, and further inbound actions. A failure at any depth discards the whole statement (or
aborts the containing explicit transaction), including every already-staged parent/child write.

For one parent mutation batch, referencing tables are visited by ascending table name byte order,
then FK name. Within one FK, matching child rows use storage-key order. Write actions run in that
order; the non-writing checks run only after every sibling write action. A cycle terminates naturally
once its next generated mutation matches no current row. Cascading call depth is capped at 256;
exceeding it is `54001` (`statement_too_complex`) so an FK chain assembled across many DDL statements
cannot overflow a core's native stack.

`RETURNING` and the DML command tag remain those of the directly named statement: generated child
rows are not appended and do not increase `rows_affected`. Their deterministic scan, expression,
and compression work **does** accrue to the originating statement's cost and to its `max_cost` /
`lifetime_max_cost` ceilings, as does the deferred NO ACTION/RESTRICT reverse match (§6.11).

### 6.7 Divergences from PostgreSQL (documented per CLAUDE.md §1)

- **Fewer cross-type pairings.** jed admits the cross-type pairs PostgreSQL accepts whose equality
  its own comparison matrix defines (§6.2 step 5). PostgreSQL also accepts an integer or `numeric`
  referencing a float (through an implicit cast to `float8` — a lossy comparison under which many
  `i64` values equal one `f64`) and the `date` / `timestamp` / `timestamptz` pairs (its
  `datetime_ops` family — the `timestamp`↔`timestamptz` equality depends on the session `TimeZone`,
  so the same rows would satisfy the constraint under one setting and not another). jed's `date`,
  `timestamp`, and `timestamptz` are strict comparison islands, and an integer or `decimal` meets a
  float only through its implicit cast to `f64` ([float.md](float.md) §6), under which many values
  of one type equal a single key of the other, where every admitted pairing is an exact equality
  the key probes rely on (§6.5). So these FKs are `42804`. Likewise PostgreSQL pairs two *different* named composite
  types (its `record_ops` compares any two composites field by field); a jed composite compares
  only with its own type ([composite.md](composite.md) §5), so that FK is `42804` too. A range or
  array pairs only with the same element type, in both. The strict type system (CLAUDE.md §4) and
  determinism (§10) are the overriding reasons.
- **A cascaded row is always re-checked.** PostgreSQL skips the RI check of an updated row whose
  key value did not change. When an `ON UPDATE CASCADE` from a `decimal` parent rounds the new value
  back to the integer child's old value (parent `5` → `5.25`, child stays `5`), PostgreSQL commits an
  orphan; jed re-checks the rewritten row (§6.6) and raises `23503`.
- **End-state, not per-row, parent-side checks.** A parent UPDATE that swaps referenced unique
  values, or otherwise keeps every referenced tuple present in the end state, succeeds where PG's
  per-row check fails on the transient — the two-phase / all-or-nothing model (CLAUDE.md §11
  step 6), the same divergence `UNIQUE` carries ([indexes.md §7](indexes.md)).
- **Which failing FK is reported.** With several child-side failures jed reports the first in
  FK-major order and PostgreSQL the first in row-major order (§6.4, a pin marked artifact). Only
  `ConstraintName` and the message differ, never the SQLSTATE. The corpus cannot express this, so
  no oracle override records it.
- **NO ACTION equals RESTRICT.** PostgreSQL can defer `NO ACTION` while `RESTRICT` is immediate;
  jed has no deferred-constraint machinery, so both inspect the statement's final action closure
  (§6.6). Both use the same `23503` violation in jed; PostgreSQL 18 uses `23001` for a
  `RESTRICT` violation. This preserves the single validation/error path for the two actions.
- **No DETAIL line in the message.** The `23503` message is a single line in jed's house style. The
  PostgreSQL `Key (…)=(…) is not present in table "…".` / `is still referenced from table "…".` text is
  carried in the structured `Detail` field instead ([error-fields.md](error-fields.md) §9).
- **Constraint namespace only.** An FK name lives in the per-table **constraint** namespace (with
  CHECK), not the relation namespace — `CREATE TABLE fk_name (…)` does not collide with an FK named
  `fk_name`. PG keeps constraint names per-table too, so this matches PG; the note is only that, like
  the PK's `_pkey`, jed does not reserve FK names in the relation namespace.
- **Derived-name walks see the statement's starting schema.** A derived name avoids every
  constraint name in its schema, as PostgreSQL's does (§4.3); the one difference is that the
  schema's *other* tables are read as the statement found them, so a constraint an `ALTER TABLE`
  cascades away from another table frees its name only for later statements.
- **No PostgreSQL system-catalog surface.** FKs are observable through enforcement, the per-core
  host catalog, and jed's `jed_constraints` surface; there is no `pg_constraint`. `ALTER TABLE …
  ADD/DROP CONSTRAINT` supports FKs, while `DROP TABLE … CASCADE` remains outside the grammar
  (§6.10).

### 6.8 Key-order mapping

The referenced columns need not be listed in the parent's key order: `REFERENCES p (b, a)` against
`PRIMARY KEY (a, b)` pairs the FK's first local column with `b`, second with `a`. To probe, jed
rebuilds the tuple in the **parent key's order**: for each parent key position (a PK ordinal in key
order, or a unique index's column in index-key order) it finds the referenced-list slot naming that
parent column, takes the paired local column's value from the child row, and encodes it with the
parent column's type ([encoding.md §2.3](encoding.md)). The concatenation is exactly the parent's
storage key (PK case) or unique-index prefix (UNIQUE case), so the probe is `memcmp`-correct with no
special-casing.

### 6.9 Persistence (`format_version` 11; action encoding revised in version 30, match type in 40)

Each table's catalog entry has a **foreign-key list**, after the index list and before the
trailing root-page pointer ([../fileformat/format.md](../fileformat/format.md)): an `fk_count`
followed, per FK, by the **constraint name**, the **local-column ordinal list** (count + ordinals,
in declaration/list order), the **referenced table name**, the **referenced-column ordinal list**
(count + ordinals, in list order — ordinals into the *parent* table), and a **flags/action byte**.
Since `format_version` 30 each action occupies three bits (`NO ACTION = 0`, `RESTRICT = 1`,
`CASCADE = 2`, `SET NULL = 3`, `SET DEFAULT = 4`): `on_delete` uses bits 0–2, `on_update` bits
3–5. Since `format_version` 40 bit 6 is the match type (`1` = `MATCH FULL`, `0` = `MATCH SIMPLE`,
§6.3); bit 7 is reserved, written 0 and read-validated to `XX001`. This supersedes v11's
two-bit-per-action layout, which could represent only the two actions then implemented. The list is
held in **ascending name byte order** (the catalog's
standing deterministic order, like checks and indexes), which is also the §6.4 child-side
name-evaluation order. An FK creates no B-tree, so — unlike an index — it stores no root page. On
load the referenced-table/column names and ordinals are read back verbatim; a dangling reference in
an otherwise-valid file is `XX001` (`data_corrupted`). The column types are not stored with the FK:
the pairing of §6.2 step 5 is re-derived on load, and an incomparable pair is `XX001`, so cross-type
pairing changed no bytes and needed no version bump (a binary that predates it reports a file with
a cross-type FK as `XX001`, failing closed). The cross-core byte fixture is the
`fk_table.jed` golden (`rust == go == ts == ruby`).

### 6.10 DROP TABLE and dependencies

A table that is **referenced** by another table's FK cannot be dropped — **`2BP01`**
(`dependent_objects_still_exist`): `cannot drop table <name> because other objects depend on it`.
This reuses the `DROP TYPE` dependency machinery (§composite, error 2BP01): `DROP TABLE` scans every
*other* table's FK list for one whose parent is the target and rejects if found. A **self-reference
does not block** the drop (a table's own FK on itself disappears with it). There is no
`DROP TABLE … CASCADE` (the grammar has none — grammar.md §13); dropping the *referencing* table is
always fine and takes its FK with it. (`DROP TABLE` cost stays zero — a pure catalog edit.)

### 6.11 Cost

The **child-side existence probe** (§6.4) and the UPDATE path's re-probe of the parent (does the
old referenced tuple still exist?) are unmetered, like the primary-key duplicate check and the
uniqueness probes (cost.md §3 "What is NOT metered"): each is one point/prefix descent per metered
candidate row, so its work is bounded by the metered work that produced the row. A child
`INSERT`/`UPDATE` that only validates an FK accrues the same cost whether or not the constraint
exists.

The parent-side **reverse match** (§6.5) is different: its work is per (parent row × child table),
not per metered row, so a single cheap-looking `DELETE` could otherwise perform O(parents × children)
comparisons the ceiling never sees. It is therefore **metered**, charged to the originating
statement before the work it pays for, and `Guard`ed immediately, so `max_cost` /
`lifetime_max_cost` stop it deterministically (cost.md §3 "Foreign-key reverse match"):

- **Index probe** — `page_read` × the nodes of the chosen child tree that overlap the probe range
  `[P, prefix-successor(P))` (the bounded-scan overlap rule), as one block. No row is reconstructed,
  so no `storage_row_read`.
- **Full-scan fallback** — the child's full-scan block for the FK-column touched set (`page_read` ×
  node count plus those columns' overflow-chain pages, and `value_decompress` slabs), then one
  `storage_row_read` per child row pulled in storage-key order, up to and including a match.

(Before this slice the reverse match was unmetered, on the argument that the child table's size is
bounded by the metered work that filled it. That bounds the child, not the product with the number
of deleted parents.)

A referential **write action** charges the originating statement for its keyed target gather and
then for the ordinary row pipeline (§6.6):

- **Keyed gather, usable child key** — per distinct parent tuple, the bounded-scan block of its
  probe range. On the child PK that is the overlapping table-tree nodes plus the admitted rows'
  touched-column overflow/decompress units. On an index it is the overlapping index-tree nodes
  plus, per admitted entry, that row's root→row point-lookup pages and touched-column units, which
  is the index-bounded-scan block (cost.md §3). The blocks are summed and charged before the row
  loop.
- **Keyed gather, full-scan fallback** — the child's ordinary full-scan block for the touched set.
- **Rows** — one `storage_row_read` per gathered row (every child row, on the fallback), guarded
  per row like any mutation scan. The tuple-set membership test and the cascade value lookup are
  set membership, not evaluation, so they are unmetered, like `DISTINCT` dedup. The touched set is
  the FK's local columns: an `ON UPDATE CASCADE` reads them to find the mapping, while a
  `DELETE`/`SET NULL` reads them for the membership test.
- **The rest** — `SET DEFAULT` expression evaluation, CHECKs, compression of the rewritten rows,
  and every nested action charge exactly as in an ordinary statement.

Runtime errors in a `SET DEFAULT` expression propagate as themselves.

## 7. INSERT validation and write order

Plain `INSERT` uses the following canonical two-phase order. The order is observable through error
precedence and deterministic cost, so a specialized execution path must reproduce it exactly.

1. Build each declaration-order candidate row: apply `DEFAULT`/omission and coerce and range-check each
   value, in column order. Then enforce `NOT NULL` over the complete row, in column order. A later
   column's coercion or default error therefore wins over an earlier column's NULL, as in PostgreSQL,
   which forms the row before `ExecConstraints` ([error-fields.md](error-fields.md) §9.5). Stored
   generated columns are computed between the two, in column order, over the built row
   ([generated-columns.md](generated-columns.md) §3.1). UPDATE's new-row build uses the same order.
2. Evaluate `CHECK` constraints in their name order.
3. Encode and probe the primary key. For a multi-row statement, also reject a key claimed by an
   earlier candidate.
4. Probe unique indexes in catalog/name order. Building each uniqueness prefix evaluates that
   index's partial predicate and expression keys; for a multi-row statement, also reject a prefix
   claimed by an earlier candidate.
5. Compute the row's `value_compress` units, then evaluate every index's predicate/expression in
   catalog order to prepare its phase-2 entry prefix. A unique index is therefore evaluated once for
   its constraint probe and again for its maintained entry, as it is on the general path today.
6. After every candidate reaches that point, validate exclusion constraints in name order against
   stored rows and the other candidates, then foreign keys in name order against the statement end
   state. PostgreSQL checks an exclusion constraint as each row is inserted but a foreign key only at
   the end of the statement, so when one statement violates both it reports `23P01`, whichever row
   carries which; `UPDATE` and `ON CONFLICT` use the same order, and inside a data-modifying `WITH`
   the foreign keys wait for the whole statement (§6.4).
7. Charge the accumulated compression units and enforce the cost ceiling. Although the units are
   computed at step 5, this deferred guard is load-bearing: FK/exclusion errors win over `54P01`.
8. Evaluate `RETURNING` over the validated candidates while the pre-statement read pin is still
   visible.
9. Phase 2 writes table rows in candidate order, allocating synthetic rowids only now, then writes
   secondary-index entries in catalog order. A table- or unique-index collision hidden from phase 1
   by a writable-CTE read pin is still reported here as `23505`.

The single-candidate `INSERT ... VALUES (...)` fast path may replace within-batch sets and row-batch
buffers with local values, but it follows these same steps. `INSERT ... SELECT`, multi-row `VALUES`,
and `ON CONFLICT` retain the general batch paths. This is an in-memory execution choice only: it does
not change cost, affected-row counts, estimator revisions, sequence/default flushing, snapshots, or
persisted bytes.
