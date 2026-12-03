# `INSERT ... ON CONFLICT` (UPSERT) — design

> The `ON CONFLICT` clause turns a uniqueness violation from an error into a controlled
> action: skip the offending row (`DO NOTHING`) or update the existing conflicting row
> (`DO UPDATE`). The **grammar is authoritative** for the surface
> ([../grammar/grammar.ebnf](../grammar/grammar.ebnf) — `on_conflict`); the **error
> registry** ([../errors/registry.toml](../errors/registry.toml)) owns the codes (the
> feature reuses existing ones, plus `42P09` for the `AS excluded` case — §5); this doc is the *why* and the precise behavior
> the three cores reproduce identically (CLAUDE.md §2, §8). Everything here is
> oracle-probed against PostgreSQL 18 (CLAUDE.md §1) except the documented divergences
> (§9). When a decision here changes, change the grammar and this doc in the same edit.

`ON CONFLICT` sits between `INSERT`'s source and its `RETURNING` clause
([grammar.md §46](grammar.md)), building directly on the UNIQUE-index enforcement
([indexes.md §8](indexes.md), [constraints.md §5](constraints.md)) and the `INSERT`/`UPDATE`
two-phase machinery ([grammar.md §12/§32](grammar.md)). It adds **no on-disk format change**
(pure DML/execution — no catalog, value-codec, or `format_version` change; no golden/Ruby
move) and one new error code, `42P09` (§5, §8).

## 1. Surface

```sql
INSERT INTO t [ AS alias ] [(cols)] { VALUES ... | SELECT ... }
  ON CONFLICT [ conflict_target ] conflict_action
  [ RETURNING ... ]

conflict_target ::= ( element [, ...] ) [ WHERE index_predicate ]
                                               -- index inference (key SET)
                  | ON CONSTRAINT name          -- a named unique index, or <table>_pkey

element         ::= { col | func_call | ( expr ) } [ COLLATE "collation" ] [ opclass ]
                                               -- CREATE INDEX's index_element, §2 decorations

conflict_action ::= DO NOTHING
                  | DO UPDATE SET col = expr [, ...] [ WHERE condition ]
```

- `ON`, `CONFLICT`, `DO`, `NOTHING`, `EXCLUDED` are **not reserved** (grammar.md §3),
  recognized positionally. The clause follows the source and precedes `RETURNING`.
- Both INSERT sources take the clause (`VALUES` and `INSERT ... SELECT`).
- The conflict_action's `SET` assignments and `WHERE` reuse the `UPDATE` `assignment` /
  `where_clause` productions; **`excluded`** is a pseudo-relation naming the row *proposed
  for insertion* (after column-list / `DEFAULT` fill-in and coercion). A **bare** or
  **table-qualified** column reference in `SET`/`WHERE` names the **existing** (conflicting)
  row; `excluded.col` names the proposed row.
- An optional **`AS alias`** on the target renames it: the alias replaces the table's name as
  the qualifier for the existing row (and in `RETURNING`), and the table's own name is then no
  longer visible (§5).
- The target may be an automatically updatable **view**: the clause is then the base table's, with
  the conflict target, `SET` columns, the existing row, and `excluded` all written in the view's
  columns ([views.md](views.md) §15.7).

## 2. The arbiter (conflict target) and which conflicts it covers

The **arbiter** is the specific uniqueness constraint whose violation triggers the action.
A constraint here is a **unique index** ([indexes.md §8](indexes.md) — a `UNIQUE`
constraint *is* one, constraints.md §5) **or the primary key**. (A plain, non-unique index
is never an arbiter.)

**Resolution (at plan time, before execution — so an arbiter error precedes any `23505`):**

- **`( element [, ...] )` — index inference.** An element is a **column** or an
  **expression**, spelled like a `CREATE INDEX` key element ([indexes.md §1](indexes.md)): a bare
  column, a bare function call (`lower(email)`), or a parenthesized expression (`((a + b))`). A
  column must exist (`42703` otherwise). An expression resolves against the target table's
  columns like an index expression key: a subquery is `0A000`, a parameter `$N` `42P02`, an unknown
  column `42703`, `excluded.col` `42P01`, an aggregate `42803`, a window function `42P20`; its
  result type and mutability are **not** checked (PostgreSQL's — `(random()::i32)` merely matches
  nothing). An expression that is just a column (`((email))`) is a column element. A unique index
  or the primary key is **inferable** when (PostgreSQL's `infer_arbiter_indexes`, probed):
  - its plain-column keys are **exactly** the column elements, as a set (`ON CONFLICT (b, a)`
    matches `UNIQUE (a, b)`);
  - every expression element **equals** one of its expression keys, and every expression key
    equals some expression element — so `(lower(email))` matches `UNIQUE (lower(email))` and
    `(id, lower(email))` matches `UNIQUE (lower(email), id)`, while `(lower(email))` alone does not
    match the latter, nor `(lower(email), id)` the former. Equality is the planner's
    **structural** index-expression match ([indexes.md §5.1](indexes.md)) on the resolved,
    constant-folded trees: the same operators and functions over the same columns and constants.
    It is syntactic, as in PostgreSQL — `(b + a)` does not match a key on `a + b`, nor `(a + b +
    0)` one on `a + b`.

  The primary key has no expression keys, so an expression element rules it out. No inferable
  index → **`42P10`** (*there is no unique or exclusion constraint matching the ON CONFLICT
  specification*). **Every** inferable index is an arbiter (§3); jed folds identical-list unique
  indexes, so several arise only with partial indexes (below) or an index duplicating the
  primary key's columns. The arbiters are ordered **primary key first, then unique indexes in
  ascending name byte order** (the catalog's standing deterministic order, constraints.md §5.4).
- **`( col [, ...] ) WHERE index_predicate` — partial-index inference.** A **partial** unique
  index ([indexes.md §9](indexes.md)) is never inferred from a bare column list (`42P10` when it is
  the only match, as in PostgreSQL); restating its predicate makes it inferable. The
  `index_predicate` resolves against the target table's columns like a partial-index predicate,
  after the list's elements and their decorations are checked (their `42P10`/`42703`/`42704` first): a subquery is `0A000`, a parameter `$N`
  `42P02`, an unknown column `42703`, `excluded.col` `42P01`, an aggregate `42803`, a window
  function `42P20`; its type and mutability are **not** checked (PostgreSQL's — a non-boolean
  predicate is no error, it merely implies nothing). Among the unique indexes / primary key whose
  keys match the elements, a non-partial one is inferable whether or not a `WHERE` is given,
  and a partial one iff the `WHERE` implies its predicate under the [indexes.md §9.1](indexes.md)
  prover (`WHERE status = 'active' AND amt > 0` implies `status = 'active'`; `WHERE n > 3` implies
  `n > 0`; `WHERE deleted = false` implies `NOT deleted`). Where jed's prover proves what
  PostgreSQL's cannot — an integer column against a decimal constant — jed infers an arbiter
  PostgreSQL rejects with `42P10` ([indexes.md §7](indexes.md)). Several partial indexes over the same keys may all be implied (`WHERE b > 0 AND b < 10`
  implies both `… WHERE b > 0` and `… WHERE b < 10`); each is an arbiter. A proposed row whose
  predicate is **not TRUE** has no entry in that partial index, so its arbiter key there is
  NULL-like: it never conflicts on that arbiter and never counts as a duplicate proposal on it (§4);
  with no other arbiter claiming it, it is an ordinary insert (probed). Through an updatable view
  the `WHERE` is written in the view's columns ([views.md](views.md) §15.7).
- **Inference decorations** (PostgreSQL's `infer_collation_opclass_match`, probed). A target
  element may carry a **`COLLATE "name"`** and/or an **operator-class name** (`(name COLLATE
  "unicode")`, `(n int4_ops)`, `(name COLLATE "C" text_ops)`). A decoration does not change
  which columns are named; it *narrows* which unique indexes match: an index matches only if,
  besides the column-set rule above, every decorated element's column is keyed under that
  collation / operator class. Each element is checked in order — `ASC`/`DESC` (*ASC/DESC is not
  allowed in ON CONFLICT clause*) and `NULLS FIRST`/`LAST` (*NULLS FIRST/LAST is not allowed in
  ON CONFLICT clause*) are **`42P10`**, then the column (`42703`), then the collation name, which
  must be `"C"` or a loaded collation (**`42704`**, the `COLLATE` operator's rule —
  [collation.md](collation.md) §1), then the operator class, which must be one of jed's B-tree
  operator classes (**`42704`**, *operator class "x" does not exist for access method "btree"*).
  Only after every element resolves — and then the `WHERE index_predicate` — does the index search
  run, so a decoration no index satisfies is the ordinary **`42P10`**. The decorations narrow
  partial and non-partial candidates alike: a partial unique index is inferable iff its keys match,
  every decoration holds, and the `WHERE` implies its predicate.
  - **Collation.** jed keys a column under its frozen collation (a key element takes no
    `COLLATE` of its own, indexes.md §1), so an element's `COLLATE "x"` is satisfied iff the
    column is collatable (`text`, `varchar`, `text[]`) and its collation is `x`. `COLLATE` on a
    non-collatable column (`(n COLLATE "C")` over `i32`) is `42P10`, as in PostgreSQL (an index
    attribute of a non-collatable type has no collation, so none matches) — not the `42804` the
    `COLLATE` *operator* raises. On an **expression** element the decoration is satisfied iff an
    index expression key equal to it is keyed under that collation — the expression's own
    collation, derived by the storage rule ([indexes.md §4](indexes.md)), when its result is
    collatable.
  - **Operator class.** Every jed B-tree key uses its type's **default** B-tree operator class
    (there is no per-key opclass, indexes.md §1). The names are PostgreSQL's: each scalar's is
    data (`btree_opclass` in [../types/scalars.toml](../types/scalars.toml): `int2_ops`,
    `int4_ops`, `int8_ops`, `bool_ops`, `text_ops`, `numeric_ops`, `bytea_ops`, `uuid_ops`,
    `timestamp_ops`, `timestamptz_ops`, `interval_ops`, `float4_ops`, `float8_ops`, `date_ops`,
    `jsonb_ops`; `json` and `jsonpath` have none), and the containers take PostgreSQL's
    polymorphic classes — an array column `array_ops`, a range `range_ops`, a composite
    `record_ops`. `varchar_ops` is PostgreSQL's non-default alias of `text_ops` (same family,
    same input type) and is accepted as one. An element's opclass is satisfied iff it is the
    column's class (`(n int8_ops)` over an `i32` column is `42P10` — `int4_ops` and `int8_ops`
    share a family but not an input type, PostgreSQL's test); on an expression element, iff it is
    the class of the expression's result type. The decoration names the class
    *bare*; a schema-qualified name (`pg_catalog.text_ops`) is not in jed's grammar (`42601`).
  - Two elements may name the same column (`(name, name COLLATE "C")`); the target is still a
    set, and each decoration must hold.
- **`ON CONSTRAINT name`.** By exact name ([grammar.md §3](grammar.md)): the synthesized
  **`<table>_pkey`** names the primary key (jed does not persist that name but accepts it as
  an arbiter spelling — symmetric with the `23505` message, constraints.md §5.4); otherwise
  a **unique index** of that name; otherwise an **`EXCLUDE` constraint** of that name
  ([gist.md §7](gist.md)), which arbitrates `DO NOTHING` only — `DO UPDATE` with an exclusion
  arbiter is **`42809`** (*ON CONFLICT DO UPDATE not supported with exclusion constraints*,
  PostgreSQL's). A name matching none — including a *non-unique* index — is **`42704`**
  (*constraint "name" for table "table" does not exist*). An inference target never infers an
  exclusion constraint (its backing index is not unique, even an all-`=` btree one), so it is
  `42P10` as above.
- **No target.** Legal **only** with `DO NOTHING`, where the arbiter is **any** uniqueness
  or exclusion constraint: the row is skipped if it conflicts on the PK, *any* unique index, or
  *any* `EXCLUDE` constraint (an exclusion conflict is with a stored row or with an earlier row the
  statement already plans to insert — the §3 row-at-a-time visibility). `DO UPDATE`
  with no target is **`42601`** (*ON CONFLICT DO UPDATE requires inference specification or
  constraint name*) — PostgreSQL's message, raised at plan time.

**The arbiters only arbitrate their own constraints.** A conflict on a uniqueness constraint
that is not an arbiter is **not** caught by `ON CONFLICT` — it traps **`23505`** as a
normal violation (probed: `ON CONFLICT (id) DO UPDATE` on a row whose `email` duplicates an
existing row's still errors on `t_email_key`). This holds for `DO NOTHING` *with a target*
too (a non-arbiter conflict is `23505`, not a skip — probed). Only the no-target `DO NOTHING`
treats *every* constraint as an arbiter.

## 3. The conflict model — two-phase, sequential planning

`INSERT` is two-phase / all-or-nothing (grammar.md §12): every row is validated before any
is written. `ON CONFLICT` keeps that contract and adds a **sequential planning** pass so a
later proposed row observes earlier ones' effects — reproducing PostgreSQL's row-at-a-time
visibility while still writing nothing until all rows are planned and validated.

**Phase 1 walks the candidate rows in source order**, maintaining an overlay on the committed
snapshot that later rows' conflict probes consult:

- the **affected arbiter keys**, per arbiter — the arbiter key of every row this statement has
  already inserted or updated (an updated row's key as of its *new* values), the rows a later
  proposal may not affect again (§4);
- the **affected stored rows** — the storage keys of committed rows this statement has already
  updated (their committed arbiter-index entry no longer describes them);
- the planned **inserts** and **updates** (an update records the existing row's old storage key,
  its new storage key, and its old and new values).

For each candidate row `R` (built with defaults filled, coerced, `NOT NULL` `23502` and
`CHECK` `23514` applied first — the existing per-row order, constraints.md §4.4):

1. Compute `R`'s **arbiter key** `ak` on each arbiter (the arbiter index/PK prefix over `R`'s
   values). A **NULL-bearing** `ak` (a nullable arbiter column is NULL), or one on a partial
   arbiter whose predicate `R` does not satisfy, never conflicts on that arbiter (NULLS DISTINCT,
   indexes.md §8); an `R` with no such key on any arbiter is an ordinary insert, never a conflict.
   Steps 2–3 then visit the arbiters **in their §2 order**, and the first arbiter on which `R`
   conflicts (step 2 or 3) decides; one on which it conflicts with neither moves to the next
   arbiter, and with every arbiter passed `R` goes to step 4. (PostgreSQL checks its arbiter
   indexes one at a time the same way.)
2. **Look up `ak` in the committed snapshot**, ignoring a committed row this statement already
   updated (step 2 finds it, if at all, through its new key in step 3):
   - **Conflict with an unaffected existing row `E`:**
     - `DO NOTHING` → **skip** `R`.
     - `DO UPDATE` → evaluate the optional `WHERE` against `[E | excluded=R]`; if **not true**,
       skip the update (`E` unchanged, not returned by `RETURNING`, and still unaffected — a
       later proposal may conflict with it again); if true/absent, apply the `SET` to `E` (§5)
       → `E'`, plan an **update** of `E` (re-keyed to `E'`'s storage key when a primary-key
       column was assigned, §5), and record `E'`'s arbiter key on every arbiter (when not
       NULL-like) and `E`'s storage key as affected.
3. **Else, is `ak` an affected arbiter key of this arbiter?** (`R` conflicts with a row this
   statement inserted or updated):
   - `DO UPDATE` → **`21000`** (§4).
   - `DO NOTHING` → **skip** `R`.
4. **Else** → `R` is an **insert**; record its arbiter key on every arbiter (when not NULL-like)
   as affected. It still passes the ordinary
   PK + every-unique-index validation (against the end state), so a conflict on a
   **non-arbiter** constraint traps **`23505`** (§2). Plan an **insert**.

**Phase 2** applies the planned inserts and updates to the store and maintains every index,
exactly as `INSERT`/`UPDATE` phase 2 do. When an update re-keys its row, phase 2 first vacates
every re-keyed row's old storage key and index entries, then places the inserts and the
updated rows (the standalone re-keying `UPDATE`'s two-pass, so a chain or swap of keys never
collides transiently); without a re-key the order is unchanged (inserts, then in-place
replacements, then each index's new and moved entries). A ceiling abort (`54P01`) or any
validation error in phase 1 leaves the database untouched (all-or-nothing).

**End-state uniqueness (the documented divergence shared with `UPDATE`).** Planned updates
are validated for uniqueness against the **statement end state** — an index entry belonging
to a row being rewritten does not conflict with that row's new values, and a value *swap*
across two updated rows succeeds — exactly as `UPDATE` (indexes.md §8, the §9 divergence).
The primary key is validated the same way once a row can be re-keyed: the inserted rows' keys
and the updated rows' new keys must be distinct from each other and from every stored key that
is not an updated row's old (vacated) key (`23505` on `<table>_pkey`, inserts checked before
updates, each in phase-1 order). So `ON CONFLICT (id) DO UPDATE SET id = excluded.id + 100`
onto a key some other row holds is `23505`, as in PostgreSQL, while a proposal whose key an
earlier update vacated is inserted (probed: `VALUES (1, …), (1, …) … DO UPDATE SET id = 7`
moves row 1 to 7 and then inserts a new row 1).

**Exclusion constraints** ([gist.md §7](gist.md)) join the same model. An exclusion arbiter
(`ON CONSTRAINT <exclusion> DO NOTHING`) has no arbiter key: step 1–3 become "does any stored row,
or any insert this statement already planned, conflict with `R` under that constraint?" — skip if
so, else plan an insert. The no-target skip asks the same of every exclusion constraint, after the
PK / unique checks. Every remaining exclusion conflict — of a planned insert or an updated row's new
values, against stored rows the statement keeps or against each other — is validated against the
end state after the FOREIGN KEY checks, trapping **`23P01`**. A DO UPDATE that re-keys its row (§5) is
no exception: the row's vacated old version is not a stored row the statement keeps, and its new
values are checked like any other updated row's. A decorated or partial column-list target (§2) never
infers an exclusion constraint, so an exclusion conflict outside it is `23P01` whenever the arbiter
does not first claim the row.

## 4. The second-affect rule (`21000`)

PostgreSQL forbids a single `INSERT ... ON CONFLICT DO UPDATE` from affecting the same row
twice: when the conflicting row was **inserted or updated by this statement**, the update is
`21000` (*ON CONFLICT DO UPDATE command cannot affect row a second time*). jed detects this as a
proposal whose arbiter key is an **affected** key with no unaffected committed row holding it
(§3 step 3). Probed against PostgreSQL:

- two proposals sharing a key with none existing → `21000` (the first inserted the row the
  second conflicts with): `VALUES (5,…),(5,…)`;
- two proposals updating the same existing row → `21000`;
- a proposal hitting the key an earlier update **moved a row to** → `21000` (`VALUES (1,…),
  (5,…) … DO UPDATE SET id = 5`, the existing row 1 moved to 5);
- it fires **before** the `DO UPDATE` `WHERE` is consulted, so a `WHERE false` does not
  suppress it when the first proposal inserted the row; but a row whose update a `WHERE`
  **skipped** was not affected, so a second proposal for it is evaluated again (`VALUES
  (5,…),(5,…) … WHERE false` over an existing row 5 succeeds, changing nothing);
- a proposal for a key an earlier update **vacated** conflicts with nothing and is inserted;
- with several arbiters the rule holds per arbiter: over partial arbiters `UNIQUE (k) WHERE b > 0`
  and `UNIQUE (k) WHERE b < 10`, `VALUES (7,3,-1),(8,3,50),(9,3,5) ON CONFLICT (k) WHERE b > 0 AND
  b < 10 DO UPDATE …` inserts the first two rows (each lies in one arbiter only) and is `21000` at
  the third, which meets the second on the first arbiter.

Under `DO NOTHING` a conflict with an affected row is simply **skipped** (probed: `VALUES
(6,1),(6,2) ON CONFLICT (id) DO NOTHING` keeps `(6,1)`), which is why `DO NOTHING` needs no
target to be well-defined.

A NULL-bearing arbiter key is exempt (two `(NULL)` proposals do not "affect the same row").

## 5. `DO UPDATE` — the `SET`/`WHERE` scope and assignment

The `SET` assignments and `WHERE` resolve against a **two-relation scope** over the combined
row `[existing | proposed]`:

- the **target table** at offset 0 — a bare column (`v`) or table-qualified column (`t.v`)
  reads the **existing** conflicting row;
- the **`excluded`** pseudo-relation at offset *n* — **qualifier-only** (like `old`/`new` in
  `RETURNING`, grammar.md §32): `excluded.v` reads the **proposed** row; bare `excluded` is
  an ordinary identifier (never the pseudo-relation).

**The target alias** (`INSERT INTO t AS a …`, PostgreSQL semantics, probed). The alias
**replaces** the table's name as the target's label: `a.v` reads the existing row, and `t.v` is
**`42P01`** — PostgreSQL's *invalid reference to FROM-clause entry for table "t"*, with its hint
*Perhaps you meant to reference the table alias "a".* ([error-fields.md](error-fields.md) §11.2;
jed keeps its own message text). This holds in `SET`, in `WHERE`, inside their subqueries, and in
`RETURNING` (§6), with or without an `ON CONFLICT` clause. A subquery's own `FROM t` is a new
relation and is unaffected. `AS` is required: PostgreSQL has no implicit `INSERT` alias, so
`INSERT INTO t a VALUES …` is `42601`. For a write through an updatable view (views.md §15) the
alias hides both the view's name and the base table's; for a database-qualified target
(`INSERT INTO reports.t AS a`) the label is the alias, as for a FROM item. In a writable CTE the
alias labels the body's `RETURNING` the same way.

**A target labeled `excluded`.** When the target's label is `excluded` — `INSERT INTO t AS
excluded`, or a table literally named `excluded` without an alias — the `DO UPDATE` scope holds
two relations under one label, and `excluded.v` there is **`42P09`** (*table reference
"excluded" is ambiguous*, PostgreSQL's code and rule; probed). Aliasing such a table
(`INSERT INTO excluded AS e …`) frees the pseudo-relation. Without `DO UPDATE` (no `ON CONFLICT`,
or `DO NOTHING`) there is no pseudo-relation, so `excluded` is an ordinary alias; `RETURNING`
never sees the pseudo-relation, so there `excluded.v` reads the target. (`42P09` is raised only
here: every FROM rejects a duplicate label up front with `42712`.)

Each `SET col = expr` is resolved, type-checked assignable to `col` (`42804` otherwise),
evaluated against `[E | R]`, and coerced through the same `store_value` chokepoint `UPDATE`
uses (range `22003`, `NOT NULL` `23502`, decimal typmod). A **composite / range / array** column
takes the standalone `UPDATE` container rule: a bare string literal adapts through
`record_in`/`range_in`/`array_in`, a bare `NULL` is the typed NULL, and any other expression must be
of the column's own type (`excluded.col`, a scalar subquery, …) — composite.md §12. The
post-assignment row `E'` is then validated like any `UPDATE` row: every `CHECK` (`23514`),
end-state uniqueness over the non-arbiter unique indexes (`23505`), and the FK child-side
(`23503`).

**`SET col = DEFAULT`** (PostgreSQL semantics, probed) resets `col` of the existing row to its
declared default, or NULL when it has none — the standalone `UPDATE … SET col = DEFAULT` rule
(constraints.md §2), recognized by the same parse rule (`DEFAULT` as the complete RHS; grammar.md
§16). The default is resolved once per statement and **evaluated once per updated row**, after
the `WHERE` passes: an inserted row or a row the `WHERE` skips evaluates nothing, so a
`nextval`/identity default advances its sequence only for the rows actually updated (interleaved,
per row, after the proposed row's own default draws). The value takes the same storage coercion,
`NOT NULL`, `CHECK`, and end-state validation as any assignment. A constant/no default is free; an
expression default is metered like INSERT's application of it (`operator_eval` per node, §7).
Privilege preflight walks the selected default expression's named functions (session.md §5.3).
As in PostgreSQL, a `DO UPDATE` statement needs `UPDATE` on the target besides `INSERT`, and any
conflict target (`DO NOTHING` too) or column-reading `RETURNING` needs `SELECT` (session.md §5.3).

**Assigning a primary-key column re-keys the row** (PostgreSQL allows it; the standalone
re-keying `UPDATE`, CLAUDE.md §11 step 6 and [constraints.md](constraints.md) §6.5/§6.7, carried
onto the conflict path). `SET id = excluded.id + 100` (or `SET id = DEFAULT`, which draws the
default per updated row) recomputes the existing row's storage key from `E'`, and the row moves
in phase 2 with every secondary-index entry following it (an entry's suffix is the storage key,
so all of them move). The re-key is validated against the statement end state (§3): another row's
key is `23505` on `<table>_pkey`; a key this statement vacates is free. Foreign keys follow the
`UPDATE` rules exactly: a child-side FK whose local columns include an assigned key column is
re-checked (`23503`), and a parent-side reference to the old key takes its `ON UPDATE` action —
`NO ACTION`/`RESTRICT` is `23503` while a child still references the old key, `CASCADE` /
`SET NULL` / `SET DEFAULT` rewrite the children after the target rows reach their new state
(constraints.md §6.5). A row whose assignment leaves the key value unchanged is not re-keyed.
The arbiter may be any inferred one, a partial unique index included: the re-keyed row's partial
entries follow it like any index entry, and an update that also leaves the predicate takes the row
out of the partial index, so a later proposal with that key is an ordinary insert (probed).

**Narrowings on `SET` (each relaxable, §9):** assigning a
**`GENERATED ALWAYS AS IDENTITY`** column anything but `DEFAULT` is **`428C9`** (the standing
`UPDATE` rule, sequences.md §13.4 — `SET id = DEFAULT` is accepted and advances the owned
sequence). The standalone `UPDATE` container narrowings carry over: a `$N` parameter into a
container column, and an anonymous `ROW(…)` expression into a composite column, are `0A000`. An
unknown `col` is `42703`.

## 6. `RETURNING`

`RETURNING` binds to the outer `INSERT` and projects each **affected** row — the **inserted**
rows and the **updated** rows — using the ordinary returning scope (grammar.md §32). Rows
**skipped** by `DO NOTHING`, or by a `DO UPDATE` `WHERE` that evaluated false, contribute
**nothing** (probed). `excluded` is **not** visible in `RETURNING` (only in the
conflict_action) — there, the PG-18 `old`/`new` qualifiers apply: for an updated row
`old` is the pre-update existing row and `new` the updated row; for an inserted row `old` is
the all-NULL row and `new` the inserted row. With an `AS alias` the target is qualified by the
alias here too (§5); the alias occupies its label, so `INSERT INTO t AS old … RETURNING old.v`
reads the target and `WITH (OLD AS a)` under alias `a` is `42712` (grammar.md §32). Row order is
unspecified (`rowsort`).

## 7. Cost

`ON CONFLICT` adds no cost unit. The arbiter probe and the conflict lookups are **unmetered**
validation work, like the uniqueness probes they reuse (cost.md §3 "what is NOT metered").
`DO UPDATE`'s `SET`/`WHERE` expression evaluation is metered exactly as `UPDATE`'s
(`operator_eval` per interior node, `decimal_work` where decimal arithmetic fires), and
`RETURNING` charges `row_produced` plus its items' evaluation per returned row (grammar.md
§32, cost.md §3). The `max_cost` ceiling (`54P01`) bounds the `DO UPDATE` evaluation and the
`RETURNING` projection deterministically.

## 8. Error codes

Matching in the conformance corpus is by **code** (conformance.md §7), so reusing a code with
an `ON CONFLICT`-specific message needs no registry edit. Every code below predates the feature
except `42P09` (`ambiguous_alias`), added with the target alias (§5). The codes:

| Code | When |
|---|---|
| `21000` | `DO UPDATE` would affect a row a second time (§4). Message: *ON CONFLICT DO UPDATE command cannot affect row a second time*. |
| `42601` | `DO UPDATE` with no conflict target (§2). Message: *ON CONFLICT DO UPDATE requires inference specification or constraint name*. |
| `42P10` | An inference target matches no unique index / PK, including one whose `COLLATE` / operator-class decoration no index satisfies (§2). Message: *there is no unique or exclusion constraint matching the ON CONFLICT specification*. Also `ASC`/`DESC` or `NULLS FIRST`/`LAST` on a target element (*ASC/DESC is not allowed in ON CONFLICT clause*, *NULLS FIRST/LAST is not allowed in ON CONFLICT clause*). |
| `42704` | `ON CONSTRAINT name` names no unique or exclusion constraint (§2). Message: *constraint "name" for table "table" does not exist*. Also an element's unknown collation (*collation "x" does not exist*) or operator class (*operator class "x" does not exist for access method "btree"*). |
| `42809` | `ON CONSTRAINT` names an exclusion constraint with `DO UPDATE` (§2). Message: *ON CONFLICT DO UPDATE not supported with exclusion constraints*. |
| `23P01` | An exclusion conflict the arbiter does not cover (§3, [gist.md §7](gist.md)). |
| `42703` | An unknown column in the target list, an expression element, the `WHERE index_predicate`, or `SET` (§2, §5). |
| `0A000` / `42P02` / `42803` / `42P20` | A subquery / parameter / aggregate / window function in an expression element or the `WHERE index_predicate` (§2). |
| `42P01` | A `SET`/`WHERE`/`RETURNING` reference qualified by the table's name under an `AS alias` (§5); `excluded.col` in an expression element or the `WHERE index_predicate` (§2). |
| `42P09` | `excluded.col` in `DO UPDATE` when the target is itself labeled `excluded` (§5). |
| `23505` | A conflict on a **non-arbiter** constraint (§2), any conflict with no `ON CONFLICT` clause, or a `DO UPDATE` re-key onto another row's primary key (§3, §5). |
| `23502` / `23514` / `22003` / `42804` / `23503` / `0A000` / `428C9` | The ordinary `INSERT`/`UPDATE` per-row checks, applied to proposed and updated rows (§3, §5). |

## 9. Divergences from PostgreSQL (documented per CLAUDE.md §1)

- **End-state, not per-row transient, uniqueness** for planned updates and the overlay-based
  conflict probe — the same divergence `UNIQUE`/`UPDATE` carry (indexes.md §7), from the
  two-phase / all-or-nothing model. A value *swap* under `DO UPDATE` succeeds where PG's
  per-row check could fail on the transient — including a primary-key swap by re-keying
  (`VALUES (2,…),(101,…) … DO UPDATE SET id = CASE …` exchanging the keys of rows 2 and 101
  succeeds; PostgreSQL's first update collides with row 101, `23505`), as for the standalone
  re-keying `UPDATE` (constraints.md §6.5).
- **No PostgreSQL `"default"` collation in a decoration.** A jed column's collation (and so an
  expression's over it) is the concrete name frozen at `CREATE TABLE` (collation.md §1/§15 — the database default is a
  recorded name, not a distinct `"default"` collation object), so `ON CONFLICT (name COLLATE
  "C")` matches an un-annotated column of a `C`-default database, and `COLLATE "default"` is an
  unknown collation (`42704`). PostgreSQL keys such a column under its `"default"` collation,
  which only `COLLATE "default"` names, so there `COLLATE "C"` is `42P10`. A column declared with
  an explicit collation behaves identically in both.
- **Only jed's operator classes exist** (§2). PostgreSQL's B-tree classes for types jed lacks
  or orderings jed does not offer (`text_pattern_ops`, `varchar_pattern_ops`, `bpchar_ops`,
  `name_ops`, …) are `42704` in jed — PostgreSQL resolves them and then finds no matching index
  (`42P10`). A schema-qualified class name is `42601`.
- **Which constraint name a `23505` reports** when several are violated follows jed's standing
  deterministic order (PK first, then unique indexes by name byte order), not PG's
  index-creation order (constraints.md §5.4). The code is identical.
- **Arbiter order is name order, not creation order.** Both take every inferable index as an
  arbiter and check them one at a time (§3), but PostgreSQL visits its arbiter indexes in creation
  (OID) order, jed in the §2 order (primary key, then name byte order). The order matters only when
  a proposed row conflicts on two *partial* arbiters with two different existing rows — any
  conflict on a non-partial arbiter is with the one row that holds the key — and then `DO UPDATE`
  updates the row the first arbiter finds.
- **Expression elements match structurally**, by the planner's index-expression match
  ([indexes.md §5.1](indexes.md)), where PostgreSQL compares the analyzed trees. Both are
  syntactic; a key shape the structural match does not cover (a typmod-bearing cast such as
  `(x::varchar(5))`) never matches in jed (`42P10`) though PostgreSQL may infer the index.
- **No `DETAIL` line in the message.** jed's messages are single-line house style; the codes match.
  The `Key (…)=(…) already exists.` text is the structured `Detail` field
  ([error-fields.md](error-fields.md) §9).

## 10. Deferred (each its own later slice)

Multi-column `SET (a,b) = (...)`; and the GIN /
ordered-index acceleration of the arbiter probe (the probe reuses the unique-index point/range
lookup, which is already a probe, so this is a non-issue for unique arbiters).
