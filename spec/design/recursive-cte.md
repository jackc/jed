# Recursive common table expressions (`WITH RECURSIVE`) — design

> The reasoning behind `WITH RECURSIVE`. The grammar is authoritative
> ([../grammar/grammar.ebnf](../grammar/grammar.ebnf) `with_clause` / `cte`); the non-recursive
> foundation this lifts is [cte.md](cte.md); the cost contract lives in [cost.md](cost.md) §3.
> This doc is the *why*. When a decision here changes, change it in the grammar / corpus in the
> same edit, and update [CLAUDE.md](../../CLAUDE.md) / [TODO.md](../../TODO.md) if it revises a
> load-bearing commitment.

`WITH RECURSIVE` lets a common table expression **reference itself**, turning the named relation
into an iterate-to-fixpoint computation — graph reachability, hierarchy walks, running series:

```sql
WITH RECURSIVE c(n) AS (
    SELECT 1                              -- the non-recursive (anchor) term
  UNION ALL
    SELECT n + 1 FROM c WHERE n < 5       -- the recursive term (references c)
)
SELECT n FROM c          -- → 1, 2, 3, 4, 5
```

This builds directly on the non-recursive CTE slice ([cte.md](cte.md)). Everything there still
holds — a CTE is a named, statement-local relation; the column-rename list; the buffer/scope
machinery — and `WITH RECURSIVE` lifts exactly **one** rule: the forward-only visibility that made
a self-reference a `42P01` ([cte.md](cte.md) §2). The rest of this doc is the recursion on top.

## 1. Surface

```
with_clause ::= "WITH" "RECURSIVE"? cte ("," cte)*
```

`RECURSIVE` is a flag on the whole `WITH` list (PostgreSQL). It does **not** force any CTE to be
recursive; it *enables* self-reference. A CTE in a `RECURSIVE` list that does not reference its own
name is an ordinary non-recursive CTE, planned and run exactly as in [cte.md](cte.md). A CTE that
*does* reference itself is **recursive** and must take the well-formed shape below.

A **recursive** CTE's body must be a top-level `UNION` or `UNION ALL`:

```
( non_recursive_term UNION [ALL|DISTINCT] recursive_term )
```

- The **non-recursive term** (the `UNION`'s left side) does **not** reference the CTE. It seeds the
  computation. It may itself be any non-self-referencing query — including a further `UNION` (a
  left-deep `a UNION ALL b UNION ALL <recursive>` makes `a UNION ALL b` the combined anchor).
- The **recursive term** (the `UNION`'s right side) references the CTE **exactly once**. It is
  re-evaluated against the rows the previous iteration produced. The reference may be a direct
  `FROM`/`JOIN` relation, or sit inside a `FROM` derived table (`LATERAL` or not, at any depth) or
  a nested `WITH`; and the recursive term may itself be a **set operation** whose operands are
  queries — `anchor UNION (SELECT … FROM c … UNION SELECT 10)`. Each iteration evaluates the whole
  recursive term, so an operand that does not read the CTE contributes its rows on every iteration
  (the outer `UNION`'s de-duplication drops the repeats; under `UNION ALL` they make the working
  table non-empty forever, as in PostgreSQL). Where the reference may sit is §6.
- **`UNION ALL`** keeps every row; **`UNION`** (≡ `UNION DISTINCT`) discards rows that duplicate any
  row already emitted (which is also what makes a cyclic graph walk terminate).

The optional **column-rename list** (`c(n)`) and `[NOT] MATERIALIZED` hint are parsed as for any
CTE. The hint is **accepted but inert** on a recursive CTE: a recursive CTE is **always
materialized** (the working-table algorithm requires it), matching PostgreSQL, which honors neither
`MATERIALIZED` nor `NOT MATERIALIZED` as a behavior change there.

## 2. The column types come from the non-recursive term

A recursive CTE's output column types are fixed by the **non-recursive term alone**. The recursive
term must produce columns **assignable to** those anchor types — a literal adapts, an exactly-equal
type passes, and a *wider* type is rejected. This is **not** the symmetric type unification a plain
`UNION` does (where `int UNION bigint` widens to `bigint`): the anchor type is the fixed target.

| Anchor | Recursive term | Result | Why |
|---|---|---|---|
| `int` | `int` | `int` | equal |
| `decimal` | `int` | `decimal` | `int` is assignable to `decimal` |
| `int` | `bigint` | **`42804`** | `bigint` does not fit the fixed `int` column |
| `date` | `'2020-02-02'` (a bare literal) | `date` | the literal adapts (types.md §5) |
| an enum | `'sad'` | the enum | the literal adapts |
| `int` | `'2'` | **`42804`** | a bare string never becomes a number (types.md §5); PostgreSQL adapts it |
| `'ok'` (a bare literal, so `text`) | `'sad'::mood` | **`42804`** | the anchor fixes `text`, as in PostgreSQL |
| `inet` (a host type) | `'10.0.0.2'`, or a `cidr` | `inet` | read by `inet`'s input; `cidr` by the implicit cast ([host-types.md](host-types.md) §5.3) |
| `bigint` | `2` | `bigint` | a bare integer literal in a `UNION` arm is `bigint` (types.md §6) |
| `int`, `double precision` | `2` | **`42804`** | the literal is `bigint` (below); PostgreSQL's is `int4` and passes |

The `42804` message matches PostgreSQL: *recursive query "c" column 1 has type integer in
non-recursive term but type bigint overall*. Mechanically jed unifies each column of the two terms
exactly as a `UNION` of them would — the same function, so a bare literal in the recursive term
takes no part in choosing the type and adapts as at any common-type site ([types.md](types.md) §5),
and a bare numeric literal is typed as it is in a `UNION` arm — and requires the result to **equal**
the anchor type; any widening of the anchor is the error. A literal that adapts is read once, when
the statement is resolved, as a set-operation arm's is: a malformed one is its type's input error
(`22P02` / `22007`) at the literal, even when the recursion produces no rows. A host implicit cast
converts each value the recursive term produces, charged as in a set operation. Types the `UNION`
cannot match at all are its own `42804` (*UNION types integer and boolean cannot be matched*), at the
recursive term's column, as in PostgreSQL.

**The typmod is fixed too** (PostgreSQL compares type *and* typmod). An anchor column that keeps a
`numeric(p,s)` / `varchar(n)` typmod ([create-table-as.md](create-table-as.md) §2) — a base-table
column, a typmod cast — fixes it, and a recursive term whose common typmod with the anchor differs is
`42804` *recursive query "r" column 1 has type decimal(10,2) in non-recursive term but type decimal
overall*: `SELECT price FROM src UNION ALL SELECT n + 1 FROM r` over a `decimal(10,2)` `price`
widens the typmod away. A recursive term of the same typmod (`SELECT n FROM r`) passes, as does an
anchor with no typmod (`SELECT 1.5 UNION ALL SELECT price …`). The self-reference's columns carry the
anchor's typmod.

> jed's bare integer literal defaults to `i64` (a pre-existing documented divergence —
> [types.md](types.md) §6), so `SELECT 1` seeds an `i64` column where PostgreSQL would use
> `integer`. This affects only the render *width* of an all-literal recursion, never a value or a
> row count; a recursion seeded from a typed base-table column takes that column's exact type. The
> one observable consequence is a bare integer literal in the recursive term beside an `i32`, `i16`
> or `f64` anchor column: the literal is `i64` there as in any `UNION` arm, so the column widens
> (`42804`) where PostgreSQL's `int4` literal fits (ledgered; cast the literal, `2::i32`).

## 3. Visibility — self, not forward

`WITH RECURSIVE` changes one thing in the [cte.md](cte.md) §2 scope rules: a recursive CTE's own
name **is** in scope inside its own body (so the recursive term resolves the self-reference to the
CTE's synthetic relation, whose columns are the anchor's). Every other rule is unchanged — earlier
CTEs are visible, the catalog is shadowed, a body is not correlated to its reference site (a nested
`WITH RECURSIVE` body may still correlate to an enclosing query level — [cte.md](cte.md) §7).

**The list is planned in dependency order** (PostgreSQL's). In a `RECURSIVE` list every CTE name is
visible to every body, so a CTE may read one declared *after* it: `WITH RECURSIVE a AS (SELECT n
FROM b), b AS (…) SELECT * FROM a` reads `b`, which shadows a same-named table in every body. Each
CTE depends on the other CTEs of the list its body names (a self-reference is recursion, not a
dependency; a name an inner `WITH` rebinds is not the list's). The list is sorted by PostgreSQL's
`TopologicalSort`: for each position in turn, the first remaining CTE whose dependencies are all
placed is swapped into it. That order is the planning order and the materialization order — so it
is also the order the CTEs' costs accrue in — and a list with no forward reference keeps its
written order. Duplicate names (`42712`) are checked first, in written order.

**Mutual recursion is not supported.** When no remaining CTE is free of unplaced dependencies, the
list has a cycle between CTEs (`a` reads `b` and `b` reads `a`, recursive or not): **`0A000`**
*mutual recursion between WITH items is not implemented*, PostgreSQL's code and message, raised
before any body's well-formedness check (§6). Without `RECURSIVE` a forward reference stays out of
scope (`42P01`, [cte.md](cte.md) §2).

## 4. The fixpoint algorithm

A recursive CTE is materialized by iterating to a fixpoint, the PostgreSQL working-table method:

1. Evaluate the **non-recursive term**. These rows are the initial **result** and the initial
   **working table**. For `UNION` (distinct), de-duplicate them and seed a **seen** set.
2. While the working table is **non-empty**, repeat:
   a. Evaluate the **recursive term** with the CTE's self-reference bound to the **current working
      table** (not the full result). 
   b. Coerce the produced rows to the anchor column types.
   c. **`UNION ALL`**: append all produced rows to the result; the produced rows become the next
      working table. **`UNION`**: keep only rows not already in *seen*; append those to the result
      and to *seen*; the kept rows become the next working table.
   d. Accrue cost and check the ceiling (§5).
3. The CTE's materialized buffer — what the main query and later CTEs scan — is the full
   **result**.

The crux, and the one place a recursive CTE differs from a plain materialized one: **the
self-reference inside the recursive term reads the working table** (the previous iteration's
output), while references **everywhere else** (the main query, a later CTE, even a non-recursive
reference in the recursive term — there is none, by the once-only rule) read the full accumulated
result. jed implements this by pointing the CTE's buffer slot at the working table for the duration
of each recursive-term evaluation, then restoring it to the full result for the outer scans. Because
the self-reference is, mechanically, a materialized-CTE buffer scan, it charges `cte_scan_row` per
working-table row through the existing cost path — no new cost unit (§5).

## 5. Termination is the cost ceiling

jed sets **no fixed iteration cap**. A recursion with no terminating condition (a `UNION ALL` whose
recursive term always produces a row) runs until the **per-statement cost ceiling** (`max_cost`)
trips `54P01` — exactly the §13 untrusted-query mechanism *doing real work*. On an unlimited handle
(`max_cost = 0`) such a recursion loops forever, precisely as PostgreSQL does. The host serving
untrusted SQL sets a ceiling; that is what bounds the recursion.

For this to be safe and cross-core-identical, the meter is **continuous across iterations**: each
iteration's cost accrues into one running total and the ceiling is checked at the iteration
boundary (and within an iteration by the ordinary per-row guards). A non-terminating recursion of
cheap iterations therefore still trips `54P01` — at the **same accrued cost and the same iteration
in every core** (the iteration count and per-iteration working-table sizes are deterministic, so the
accrued total is too). The abort is the deterministic-cost contract (cost.md §6, CLAUDE.md §13)
applied to recursion.

**Cost is reused, not invented.** A recursive CTE's cost is: the anchor's intrinsic cost, plus, per
iteration, the recursive term's intrinsic cost (its working-table scan charges `cte_scan_row` per
working row; its output charges `row_produced`; any base-table reads charge `page_read` /
`storage_row_read`), plus, per outer reference, `cte_scan_row` per result row. The `# cost:` corpus
directive pins these cross-core ([cost.md](cost.md) §3).

## 6. Errors

The structural well-formedness of a recursive CTE is validated on the parsed AST before planning,
the way PostgreSQL's `checkWellFormedRecursion` does. A CTE that does not reference itself skips all
of this (it is non-recursive). For one that does, after the top-level checks (the `UNION` form,
then `ORDER BY` / `LIMIT`), each term is **walked once with a context**, PostgreSQL's walker:

- The non-recursive term is walked in the *non-recursive* context, the recursive term in the *ok*
  one; only *ok* admits the reference, and a second reference in it is *more than once*.
- A set operation in the *ok* context: `UNION [ALL]` and `INTERSECT` walk both operands *ok*;
  `INTERSECT ALL` walks both in the *within INTERSECT* context; `EXCEPT` walks its left operand *ok*
  and its right *within EXCEPT*; `EXCEPT ALL` both *within EXCEPT*. In any other context the
  operands inherit it.
- A SELECT is walked in PostgreSQL's order: the select list, the `FROM` items left to right (each
  join's right operand, then its `ON`), `WHERE`, `GROUP BY`, `HAVING`. A `FROM` item on the
  nullable side of an outer join (a `LEFT` join's right, everything left of a `RIGHT` join, both
  sides of a `FULL` one) is walked *within an outer join* when the SELECT's context is *ok*. A
  derived table, and a nested `WITH`'s bodies and main query, are walked in their item's context.
- An expression reaches the CTE only through a sublink, and a reference there is *within a
  subquery* whatever the context — in the non-recursive term too.

The first offending reference in that order is the one reported. Then, as PostgreSQL's parse
analysis does, an **aggregate** in the query level that reads the reference *directly* is `42P19`;
an aggregate at a level that reads it only through a derived table is allowed (`SELECT max(n) + 1
FROM (SELECT n FROM c) s`).

| Condition | Code | Notes |
|---|---|---|
| Body is not a top-level `UNION [ALL]` | `42P19` | *recursive query "c" does not have the form non-recursive-term UNION [ALL] recursive-term* |
| Self-reference in the non-recursive (anchor) term | `42P19` | *recursive reference to query "c" must not appear within its non-recursive term* |
| Self-reference appears more than once | `42P19` | *recursive reference to query "c" must not appear more than once* |
| Self-reference inside an expression subquery (sublink) | `42P19` | *…must not appear within a subquery* |
| Self-reference on the nullable side of an outer join | `42P19` | *…must not appear within an outer join* |
| Self-reference under `INTERSECT ALL` | `42P19` | *…must not appear within INTERSECT* |
| Self-reference under `EXCEPT ALL`, or in `EXCEPT`'s right operand | `42P19` | *…must not appear within EXCEPT* |
| Aggregate in the query level that reads the self-reference | `42P19` | *aggregate functions are not allowed in a recursive query's recursive term* |
| `ORDER BY` / `LIMIT` / `OFFSET` on a recursive body | `0A000` | Not implemented (PostgreSQL also `0A000`). |
| Mutual recursion (a cycle between CTEs of the list) | `0A000` | *mutual recursion between WITH items is not implemented* (§3); PostgreSQL's. |
| Recursive-term column wider than the anchor's | `42804` | §2; matches PostgreSQL. |

`42P19` (`invalid_recursion`) is registered in [../errors/registry.toml](../errors/registry.toml).

## 7. Cross-core determinism

The same three contract points as [cte.md](cte.md) §5, plus recursion-specific ones:

1. **Result order** is the concatenation of the anchor rows then each iteration's rows in body-plan
   output order — deterministic and byte-identical cross-core, like any materialized buffer. The
   *main query's* row order is still defined only by its own `ORDER BY` (CLAUDE.md §8).
2. **`UNION` de-duplication** uses the NULL-safe row equality every `DISTINCT`/`UNION` uses, against
   the full accumulated *seen* set (a row equal to any earlier result row, in any iteration, is
   dropped) — identical across cores.
3. **Iteration count and abort point** are functions only of the data and the body plan, so a
   `54P01` abort fires at the identical accrued cost in every core (§5).

## 8. Delivery & deferred follow-ons

**This slice:** `WITH RECURSIVE` for a single self-referencing CTE of the form *anchor UNION [ALL]
recursive-term*, the recursive self-reference as a direct `FROM`/`JOIN` relation (joinable to base
tables and earlier CTEs), `UNION`/`UNION ALL` semantics, the anchor-fixed column types (`42804`),
the structural `42P19` checks, cost-ceiling termination, and ordinary (non-self-referencing) CTEs in
a `RECURSIVE` list. No on-disk format change (a CTE is a query-plan construct — no `format_version`
bump). **Since landed:** the `SEARCH` / `CYCLE` clauses (§9).

**Since landed (no format change):** a set-operation recursive term, a self-reference inside a
`FROM` derived table or nested `WITH`, PostgreSQL's context-carrying well-formedness walk (§6), and
the `RECURSIVE` list's dependency order with PostgreSQL's `0A000` for mutual recursion (§3).

**Not planned:** `ORDER BY` / `LIMIT` in a recursive query and mutual recursion are `0A000` in
PostgreSQL too, so there is no behavior to follow.

## 9. `SEARCH` and `CYCLE`

A recursive CTE may carry PostgreSQL's SQL-standard ordering and cycle-detection clauses, after its
body (grammar: `search_clause`, `cycle_clause`; corpus `suites/cte/search_cycle.test`,
oracle-clean against `postgres:18`, capability `query.cte_search_cycle`):

```sql
WITH RECURSIVE r(id) AS (
    SELECT id FROM tree WHERE parent IS NULL
  UNION ALL
    SELECT tree.id FROM tree JOIN r ON tree.parent = r.id
) SEARCH DEPTH FIRST BY id SET ord          -- ord: {(1)}, {(1),(2)}, …
  CYCLE id SET is_cycle USING path           -- is_cycle: false/true; path: {(1)}, {(1),(2)}, …
SELECT * FROM r ORDER BY ord;
```

### 9.1 The added columns

PostgreSQL defines the clauses by a rewrite of the CTE (`rewriteSearchCycle.c`); jed adds the same
columns with the same values. They follow the CTE's own columns, the search column first:

| Clause | Column | Anchor row | Recursive-term row |
|---|---|---|---|
| `SEARCH DEPTH FIRST BY c… SET s` | `s` — `record[]` | `ARRAY[ROW(c…)]` | `parent.s \|\| ARRAY[ROW(c…)]` |
| `SEARCH BREADTH FIRST BY c… SET s` | `s` — `record` | `ROW(0, c…)` | `ROW((parent.s).f1 + 1, c…)` |
| `CYCLE c… SET m [TO v DEFAULT d] USING p` | `m` — the mark type | `d` | `CASE WHEN ROW(c…) = ANY (parent.p) THEN v ELSE d END` |
| | `p` — `record[]` | `ARRAY[ROW(c…)]` | `parent.p \|\| ARRAY[ROW(c…)]` |

and `CYCLE` keeps a recursive-term row only when `parent.m <> v` is TRUE — a row whose parent closed
a cycle is not expanded. The depth is `i64` (PostgreSQL's `int8`). `ORDER BY s` is then depth- or
breadth-first, because record arrays and records order lexicographically
([composite.md](composite.md) §13, [array.md](array.md) §5). A `UNION` (not `ALL`) compares the
added columns too, as in PostgreSQL. A `NULL` mark (`TO NULL`) never compares `<>` TRUE, so nothing
past the anchor is expanded.

**The mark constants** (`cycle_mark_constant`, PostgreSQL's `AexprConst` — a number, string,
`TRUE`/`FALSE`/`NULL`, or typed literal; no sign) default to `TRUE` / `FALSE`. They are typed before
the body is planned, PostgreSQL's order: a bare string literal takes the other constant's type, read
through that type's input (`TO 1 DEFAULT 'N'` is `22P02`); the pair takes the common type of the
set-operation rule ([grammar.md](grammar.md) §25 — `TO 1.5 DEFAULT 0` is `decimal`), else `42804`
*CYCLE types X and Y cannot be matched*; and the type needs an equality operator (`json` is `42883`).
Two untyped `NULL`s are `text`.

### 9.2 How jed computes them

Rather than rewrite the SQL, jed resolves the table's expressions once at plan time and evaluates them
per produced row — the clean fit for jed's recursive term, which (unlike PostgreSQL's rewrite) cannot
be wrapped in a derived table (§6):

- **Anchor rows.** After the non-recursive term runs, each row's added columns are the anchor
  expressions over its own columns.
- **Recursive-term rows.** The recursive term is planned with hidden trailing outputs — the
  self-reference's added columns, `self.s`, `self.m`, `self.p` (the parent row's) — so each produced
  row carries its parent's. After the produced rows are coerced to the anchor's column types (§4
  step 2b), `CYCLE`'s filter drops a row whose parent closed a cycle, and the recursive-term
  expressions replace the carried parent columns with the row's own. The record fields therefore
  have the anchor's column types, as in PostgreSQL, whose recursive term is coerced the same way.
- **Visibility.** The recursive term may reference the added columns by name (`r.is_cycle`,
  `cardinality(r.path)`); `*` and `r.*` over the self-reference expand only the CTE's own columns, so
  `SELECT * FROM r` keeps the anchor's arity. Every other reference — the main query, a later CTE, a
  subquery — sees all of the columns.

**Cost.** Each produced row is a cost-ceiling check point, and the expressions charge their ordinary
evaluation cost — notably the path arrays, growth kernels charged by the bytes each step builds
([cost.md](cost.md) §8.1), so a deep walk's quadratic path building is bounded by the ceiling. Rows
`CYCLE` drops were charged by the recursive term that produced them and are released from query
memory. The corpus pins the totals cross-core (`# cost:`).

### 9.3 Errors

PostgreSQL's checks, codes, and messages:

| Condition | Code |
|---|---|
| `SEARCH` / `CYCLE` on a CTE that does not reference itself | `42601` *WITH query is not recursive* |
| The `UNION`'s left side is itself a set operation | `0A000` |
| The `UNION`'s right side is a set operation | `42601` |
| A column list names a column the CTE does not have | `42601` |
| A column list repeats a column | `42701` |
| An added column's name is one of the CTE's, or two added columns share a name | `42601` |
| Mark constants with no common type / no equality operator / a malformed string | `42804` / `42883` / `22P02` |
| A signed mark constant (`TO -1`) | `42601` |
| The self-reference is not a relation of the right-hand SELECT's own `FROM` / `JOIN` list | `0A000` |

The added columns are carried through the self-reference, so it must be a direct `FROM` / `JOIN`
relation of the right-hand SELECT — of the SELECT a `WITH` wraps when the right side is `(WITH …
SELECT …)` (and that `WITH` does not itself define the name) — not inside a derived table or a nested
`WITH` body, which §6 otherwise admits (PostgreSQL's *with a SEARCH or CYCLE clause, the recursive
reference to WITH query "r" must be at the top level of its right-hand SELECT*). PostgreSQL raises it
in the rewriter; jed raises it with the §6 shape checks, right after the recursive term's walk.

### 9.4 Deliberate divergences

- **`*` in a later CTE or a subquery expands the added columns.** PostgreSQL hides them from `*`
  wherever the CTE is referenced from a deeper query level than the `WITH` itself — inside the
  CTE's own body, but also in a later CTE of the same list or any subquery (`SELECT * FROM (SELECT
  * FROM r) s` has no `ord` in PostgreSQL). jed hides them only for the recursive term's
  self-reference, the case that keeps the term's arity; tracking PostgreSQL's query levels for every
  CTE reference would plumb a level through every planning path for a quirk. Named references agree.
- **The clause checks run before the recursive term is planned.** jed needs the added columns'
  types to plan the term, so a body that also has an error reports the clause error first; in
  particular an added column named like one of the CTE's (`SET n` with a column `n`) is the clause's
  `42601` even when the body also references `n`, where PostgreSQL reports the body's ambiguous
  reference (`42702`).
- **Field access on the breadth-first column works.** `(ord).f1` reads the depth; PostgreSQL fails
  with an internal error (`XX000`, *CTE r does not have attribute 2*). jed's record column is
  statically typed ([composite.md](composite.md) §13).

