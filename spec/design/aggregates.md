# Aggregate functions, `GROUP BY`, and `HAVING` — design

> The reasoning behind aggregation. The **data + grammar are authoritative**
> ([../functions/catalog.toml](../functions/catalog.toml) — the `[[aggregate]]` rows;
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) — `function_call`, and later
> `group_by` / `having`); this doc is the *why* and — because there is no reference
> implementation (CLAUDE.md §2) — the precise **cross-core contract** every core must
> reproduce: result types, NULL / empty-set behavior, grouping, and cost. When a decision
> here changes, change the data/grammar and here in the same edit.

An **aggregate** collapses a *set* of rows into a single value: `COUNT(*)` counts them,
`SUM(x)` totals a column, `AVG(x)` averages it, `MIN`/`MAX` take the extremes. This is the
engine's first construct that is neither per-row (an expression) nor structural (a clause)
but a *fold over rows*, and the first **function-call** syntax ([grammar.md](grammar.md)
§17). PostgreSQL is the behavioral default (CLAUDE.md §1).

## 1. Role, scope, and staging

The five aggregates are `COUNT`, `SUM`, `MIN`, `MAX`, `AVG`
([catalog.toml](../functions/catalog.toml), `kind = "aggregate"`). They landed in **three
vertical slices** (CLAUDE.md §10/§11), each a commit across all three cores — all now landed:

1. **Scalar aggregates with no `GROUP BY`** — the function-call syntax and whole-table
   aggregation: the entire (post-`WHERE`) result is one group → exactly one result row.
   This is what §2–§9 below describe.
2. **`GROUP BY`** — one result row per distinct grouping-key combination, and the
   grouping-error rule (§10, [grammar.md](grammar.md) §18).
3. **`HAVING`** — a boolean filter over grouped rows (§10, [grammar.md](grammar.md) §19).

Locked scope decisions: **PostgreSQL widening** for `SUM`/`AVG` (§3); **`DISTINCT` inside an
aggregate** (`COUNT(DISTINCT x)`) has **landed** (§5) — the aggregate folds only the distinct
non-NULL argument values; **`FILTER (WHERE cond)`** has **landed** (§11) — the aggregate folds
only the input rows for which `cond` is TRUE; **`GROUPING SETS` / `ROLLUP` / `CUBE`** and the
**`GROUPING()`** function have **landed** (§12) — one `GROUP BY` names several grouping sets at once.

## 2. What an aggregate computes

An aggregate consumes the **post-`WHERE`** rows of its group and, for the
expression-argument forms, the argument evaluated **per row**. **NULL inputs are skipped**
— the one exception is `COUNT(*)`, which counts every row regardless of NULLs. Over an
**empty or all-NULL** group, `COUNT` returns `0` and `SUM`/`AVG`/`MIN`/`MAX` return `NULL`
(the PostgreSQL behavior). The per-aggregate contract:

| Aggregate | Argument | Result type | NULL inputs | Empty / all-NULL group |
|---|---|---|---|---|
| `COUNT(*)` | (none) | `i64` | counts every row | `0` |
| `COUNT(expr)` | any | `i64` | skipped (counts non-NULL) | `0` |
| `SUM(i16\|i32)` | integer | `i64` | skipped | `NULL` |
| `SUM(i64)` | integer | `decimal` | skipped | `NULL` |
| `SUM(decimal)` | decimal | `decimal` | skipped | `NULL` |
| `AVG(int\|decimal)` | numeric | `decimal` | skipped | `NULL` |
| `MIN`/`MAX` | any ordered | the input type | skipped | `NULL` |

`SUM`/`AVG` require a **numeric** argument (integer or decimal); a non-numeric argument is a
`42883` (no matching aggregate overload) — the catalog has no `SUM(text)`. `MIN`/`MAX` and
`COUNT(expr)` accept **any** scalar (`arg_families = ["any"]`): `MIN`/`MAX` order by the
argument family's comparison rule (integers numeric, text C-collation, decimal by value,
boolean `false < true`, bytea unsigned-byte — [../types/compare.toml](../types/compare.toml)),
and `COUNT` only tests NULL-ness.

## 3. The `SUM` / `AVG` widening (the PostgreSQL model)

Result types are a **function of the operand type**, the reason aggregates need the reserved
`sum_widen` / `same_as_input` result ids ([functions.md](functions.md) §8):

- **`SUM(i16)` and `SUM(i32)` → `i64`.** The running sum accumulates in `i64`; a
  sum that exceeds `i64` traps `22003`. The trap boundary is the **result** type, not the
  input width — `SUM` over many `i32`s that exceeds `i32` but fits `i64` does **not**
  trap, mirroring the arithmetic rule ([functions.md](functions.md) §7).
- **`SUM(i64)` → `decimal`.** Summing 64-bit values overflows `i64` readily, so PG
  widens to `numeric`; jed matches. The running sum accumulates in the exact `decimal`
  domain (each `i64` widened to `decimal` scale 0); it traps `22003` only when the **final**
  result exceeds the decimal cap — never an intermediate ([decimal.md](decimal.md) §2).
- **`SUM(decimal)` → `decimal`**, scale carried exactly (no rounding); traps `22003` at the
  cap of the **final** result only (the order-independent `add_uncapped` fold —
  [decimal.md](decimal.md) §2, [determinism.md](determinism.md) §7), never an intermediate sum.
- **`AVG(any numeric)` → `decimal`**, computed as **`sum::decimal / count::decimal`** — the
  running sum is **always** accumulated in `decimal` (even for integer input), then divided
  by the integer count widened to `decimal`. The quotient's scale follows the exact decimal
  division `select_div_scale` and **half-away-from-zero** rounding ([decimal.md](decimal.md)
  §4) — the single hardest cross-core function. Worked: `AVG` of integers `1, 2` is `3 / 2`,
  where `select_div_scale` gives `rscale = 16`, so the result renders `1.5000000000000000`;
  `AVG` of `10, 20, 30` is `60 / 3 = 20.0000000000000000`. `AVG` over an empty/all-NULL
  group is `NULL` (count `0`, no division). The numerator may exceed the
  numeric format cap even when the quotient fits. See [decimal.md §2](decimal.md)
  for the PostgreSQL difference at that limit.

`COUNT` is always `i64`. Every core must widen **identically** — this is a CLAUDE.md §8
divergence hotspot, asserted in the corpus.

### Multiple exact integer totals

A direct integer scan may reduce several independent exact sums in one
bounded window, with or without a filter. The same selected positions
and group ordinals apply to every operand. Apply each column's own NULL
bitmap. Keep an independent running coefficient and non-NULL count for
each distinct input and group. Identical inputs to SUM and AVG can
share that state. A missing WHERE selects the complete window.
For COUNT(*) alone, a decoded integer key can increment its group's
counter directly. No later operand needs the row's group ordinal.
Both reductions use the same per-window charges and group admission.

An integer input and its running sum have scale zero. The number of
base-10⁴ groups needed for addition is determined by the greater of
their absolute magnitudes **before** adding. A bounded representation
must handle carries, cancellation, and the most negative input exactly
or decline before committing the affected values. Retain each logical
aggregate's work and group payload transitions in the order specified
by [the columnar checkpoints](cost.md#61-the-columnar-lanes-under-a-ceiling).
The ordinary cost limits and operator profiles apply to these scans.

## 4. Whole-table aggregation (no `GROUP BY`) — the single-row result

When the select list contains an aggregate and there is **no `GROUP BY`**, the entire
(post-`WHERE`) result is **one group**, so the query produces **exactly one result row** —
*even over an empty table*. `SELECT COUNT(*) FROM empty` is `0` (one row), and `SELECT
SUM(x), MIN(x) FROM empty` is `NULL NULL` (one row), never the empty result. (This is the
key contrast with `GROUP BY` over an empty table, which produces **zero** rows — slice 2,
§10.)

Because there is exactly one output row and no grouping keys, **a non-aggregated column in
the select list is illegal**: `SELECT a, COUNT(*) FROM t` is `42803` (`grouping_error`) —
`a` has no single value over the group. This is the degenerate case of the general
grouping-error rule (§10): with no `GROUP BY`, the set of legal "grouping keys" is empty, so
*only* aggregates and constants may appear outside an aggregate. A literal is fine
(`SELECT 1, COUNT(*) FROM t`), and aggregates may be combined with constants and operators
(`SELECT SUM(x) + 1, COUNT(*) * 2 FROM t`).

This rule also covers the **FROM-less** aggregate ([grammar.md](grammar.md) §34): the input
is the one virtual row, so `SELECT COUNT(*)` is `1`; with a false `WHERE` the single group
still emits (`COUNT` → `0`, the others → `NULL`), exactly the empty-table case above.

## 5. Function-call syntax (see [grammar.md](grammar.md) §17 for the full rule)

The parser distinguishes a call from a column by the opening parenthesis. Aggregate names
are unreserved. A call's kind is known before its arguments are typed. For a host scalar and
plain aggregate sharing a name, the argument count determines the kind
([extensibility.md §4.2.3](extensibility.md)). An unknown name is **`42883`**.

### `f(*)` — the star argument

`*` stands for **no argument**, as in PostgreSQL (`ParseFuncOrColumn`), so `f(*)` is the call `f()`
and takes only a function whose zero-argument form is an aggregate or a window function: `count(*)`
(also with `FILTER` and `OVER`), a host or `CREATE AGGREGATE name(*)` aggregate
([extensibility.md](extensibility.md) §4.2.3; `CREATE AGGREGATE name(*) (KERNEL = 'star_count')`,
the `count(*)` accumulator under another name, §4.2.5), a window function of no arguments (`row_number(*)
OVER (…)`, `rank(*)`, a host one, §4.2.10), and an ordered-set aggregate with no direct argument
(`mode(*) WITHIN GROUP (…)`). On any other name the zero-argument call decides
(oracle-verified, [star_argument.test](../conformance/suites/expr/star_argument.test)):

- **no zero-argument form** is **`42883`** (*"function f() does not exist"*): `sum(*)`, `lower(*)`,
  `ntile(*) OVER ()`, `percentile_cont(*) WITHIN GROUP (…)`, an unknown name;
- **a zero-argument function that is not an aggregate** is **`42809`** (*"f(*) specified, but f is
  not an aggregate function"*): `now(*)`, `pi(*)`, `jsonb_build_object(*)`, a host scalar function
  of no arguments;
- **any other error of the zero-argument call stands**: a window function of no arguments without
  `OVER` is `42809` (*"window function f requires an OVER clause"*).

PostgreSQL looks the name up before it checks the modifiers, so this precedes them: `lower(*)
FILTER (…)` and `lower(*) OVER ()` are `42883`, `now(*) FILTER (…)` and `now(*) OVER ()` `42809`.
The same holds in `FROM`, where `name(*)` parses as a table function: `FROM generate_series(*)` is
`42883`, `FROM now(*)` `42809`, and `FROM count(*)` the aggregate-in-`FROM` `42803`. `*` with another
argument, and `DISTINCT *`, are `42601` (the grammar); `GROUPING(*)` is `42601` (§12, a grammar
form in PostgreSQL).

For `WITHIN GROUP`, lookup counts the fields in `ORDER BY` **after** the direct arguments.
`count(*) WITHIN GROUP (ORDER BY a)` therefore finds the ordinary one-argument `count`, then
fails with `42809` because it is not an ordered-set aggregate. `sum(a) WITHIN GROUP (ORDER BY a)`
finds no two-argument overload and fails with `42883`.

### `DISTINCT` inside an aggregate (`COUNT(DISTINCT x)`)

A leading `DISTINCT` makes the aggregate fold only the **distinct** argument values: `COUNT(DISTINCT
x)` counts how many distinct non-NULL values of `x` the group has; `SUM`/`AVG(DISTINCT x)` total /
average the distinct values; `MIN`/`MAX(DISTINCT x)` are unchanged (de-duplication does not move the
extremes, but the form is accepted for symmetry with PostgreSQL). De-duplication runs **before** the
fold, **value-canonically** — the same `Eq`/`Hash` the group-key bucketing uses, so `1.5` and `1.50`
are one value and `-0.0` and `+0.0` are one value — keeping the **first occurrence in scan order**.
NULL arguments are skipped exactly as without `DISTINCT` (so an all-NULL / empty distinct group is
`COUNT` `0` and `SUM`/`AVG` `NULL`) — except by `array_agg` (§23) and the JSON array aggregates
`json[b]_agg[_strict]`, whose transition functions are not strict in PostgreSQL: there one NULL is kept
as a distinct value (`jsonb_agg(DISTINCT x)` folds it as JSON `null`; the `_strict` variant then drops it in the fold but
the group is still non-empty, `[]` not NULL). The object aggregates de-duplicate the `(key, value)`
pair. It composes with `GROUP BY` (de-duplication is per group). De-duplication needs an equality,
so `DISTINCT` over a `json` argument is **`42883`** (*"could not identify an equality operator for
type json"*, PG — `jsonb` has one).

The deliberate restrictions, all matching PostgreSQL (oracle-verified):

- **`DISTINCT` on a window function** is **`0A000`** ("DISTINCT is not implemented for window
  functions") — a window aggregate folds over a *frame*, where per-frame de-duplication is undefined.
- **`DISTINCT` on a non-aggregate (scalar) function** is **`42809`** (`wrong_object_type`, "DISTINCT
  specified, but *f* is not an aggregate function").
- **`agg(DISTINCT *)`** and **`agg(DISTINCT)`** (no argument) are **`42601`** syntax errors —
  `DISTINCT` cannot combine with `*` and requires an argument.
- A wrong argument count stays **`42883`** (`COUNT(DISTINCT a, b)` matches no `count(a, b)` overload),
  `DISTINCT` or not.

**Cost** (the cross-core contract, §8): `aggregate_accumulate` is still charged per `(input row ×
aggregate)` — the argument is evaluated per row to *know* the value to de-duplicate — and only the
actual **fold** (and any `decimal_work` it would charge) is skipped for a duplicate. Each checked
input also charges `hash_key` × its arguments' payload ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"). Because the
first-occurrence set is deterministic (scan order is cross-core identical), the metered cost is
deterministic and identical across cores.

## 6. Where an aggregate may not appear (`42803`)

An aggregate is a fold over a *set* of rows, undefined for a single input row, so it is
rejected in any context that runs **before** grouping or per input row:

- **`WHERE`** — filters input rows before grouping; `SELECT COUNT(*) FROM t WHERE SUM(a) >
  0` is `42803`. (Filtering on an aggregate is `HAVING`'s job — slice 3.)
- **A `JOIN ON`** — same reason, same code.
- **Nested in another aggregate** — `SUM(COUNT(x))` is `42803`.
- **A `GROUP BY` key** (slice 2) — likewise.

PostgreSQL raises SQLSTATE class `42803` (`grouping_error`) for these; jed matches. Matching
is on the **code**, not the message ([conformance.md](conformance.md) §2), so the single
code covers all sites with site-specific message detail.

## 7. NULL handling — the contract

`COUNT(*)` counts rows; **every other aggregate skips NULL arguments**. Concretely, for a
column with some NULLs: `COUNT(c) < COUNT(*)`; `SUM`/`AVG` ignore the NULL rows (an all-NULL
column sums to `NULL`, not `0`); `MIN`/`MAX` ignore NULLs and return `NULL` only when **every**
input is NULL (or the group is empty). This is the standard SQL aggregate NULL rule and the
catalog's `null = "aggregate"` discipline ([functions.md](functions.md) §8). NULL skipping is
*not* three-valued logic — it is "is this argument NULL? then don't fold it."

## 8. Cost accrual (the cross-core contract — [cost.md](cost.md) §3)

An eligible whole-table reduction over a single-use inline relation folds
each row as it passes WHERE ([cost.md](cost.md#whole-table-aggregation-across-one-inline-relation)).
It still produces one group on empty input. The [grouped form](cost.md#group-by-across-one-inline-relation)
instead creates a group at the first surviving row of each key. Producer OFFSET and LIMIT restrict
the input, while outer OFFSET and LIMIT apply after finalization and HAVING.

A [chain of inline producers](cost.md#chains-of-inline-relations) feeds
the same fold in scan order after each stage applies its own window.

Aggregation adds one cost unit, `aggregate_accumulate` (weight 1,
[../cost/schedule.toml](../cost/schedule.toml)), and otherwise reuses the existing units:

- **`storage_row_read`** — per scanned input row, unchanged (the scan is upstream of the
  aggregation stage).
- **The aggregate argument's `operator_eval`s** — charged **per input row**, because the
  argument is evaluated once per row before being folded (a bare-column argument is a leaf
  and charges nothing, like any projection of a bare column). `COUNT(*)` has no argument and
  charges no argument eval.
- **`aggregate_accumulate`** — charged once per `(input row × aggregate)` folded into a
  group. A query with `M` aggregates over `N` post-`WHERE` rows accrues `N × M`.
- **Each written aggregate call is its own aggregate. Pin (artifact).** Identical calls count separately for
  metering. For example, `SELECT count(*), count(*)` counts `M = 2`, and so does a `count(*)` in the select list
  beside the same call in `HAVING` or `ORDER BY`, or an `ORDER BY` ordinal or output name that names
  an aggregate item (`ORDER BY 2`, `ORDER BY c`), which collects that aggregate again
  ([cost.md](cost.md) §3, the `ORDER BY` expression-key rule). Each one charges its argument's
  `operator_eval`s and its `aggregate_accumulate` per row. Physical execution can [share a reduction](go-typed-execution.md#repeated-group-aggregates)
  if every logical charge, reservation, spill point and error remains unchanged.
  PostgreSQL shares the state of identical calls. One accumulation per distinct call would be the less accidental behavior.
- **`row_produced`** — per **emitted group row** (one, for whole-table aggregation; one per
  surviving group with `GROUP BY`). Projection `operator_eval`s of the output expressions
  are charged **per emitted group row** (the synthetic row, §9).
- **Grouping keys**: each input row charges `hash_key` × the payload of its grouping keys, once per
  grouping set ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"). Fixed-width keys measure 0.
- **Unmetered**: the group table's probes, and the **finalize** step (including `AVG`'s
  division and the `SUM` widening) — like the `ORDER BY` sort's comparisons and the `DISTINCT`
  probes.

So whole-table `SELECT COUNT(*) FROM t` over `N` rows is `N` (`storage_row_read`) `+ N`
(`aggregate_accumulate`) `+ 1` (`row_produced`) = `2N + 1`. Over an empty table it is `1`
(the one produced row; no scans, no accumulate).

## 9. Determinism (CLAUDE.md §8/§10)

- **The synthetic row.** The resolver splits an aggregate query's select list (and, later,
  `HAVING`) into a flat list of **aggregate specs** plus output expressions that reference
  the computed aggregate results positionally — so the *existing* expression evaluator
  projects the result with no new node type. The aggregate results (and, with `GROUP BY`,
  the grouping-key values) form one synthetic row `[group_key…, agg_result…]` the output
  expressions resolve against by flat index.
- **`AVG` division scale** — the highest cross-core risk: it flows through `select_div_scale`
  + half-away rounding ([decimal.md](decimal.md) §4, §7.2), pinned by the corpus with exact
  rendered strings.
- **`SUM` overflow boundary** — at the **result** type (i64 for the i16/i32 case, the
  decimal cap for the i64/decimal cases); pinned with a value that widens without trapping
  and one that traps.
- **Group ordering / value-canonical keys** — with no `ORDER BY`, group **emission order is
  unspecified** (the corpus compares `rowsort` or adds an explicit `ORDER BY`); the grouping
  itself is deterministic, keyed by the **value-canonical** form so `1.5` and `1.50` share one
  group and `NULL` is its own group ([decimal.md](decimal.md) §5). No hash-map iteration order
  may leak into the *grouping* (which rows group together, the per-group aggregates) — every
  core iterates an explicit insertion-ordered list, never a map — so that result is
  byte-identical cross-core even though emission order is free.

## 10. Staging & deferred

- **`GROUP BY`** (landed) — partitions the post-`WHERE` rows by one or more grouping keys —
  a bare/qualified **column**, a select-list **ordinal**, an output **alias**, or a general
  **expression** (§15) — emitting one row per distinct key
  combination. The **grouping-error rule** ([grammar.md](grammar.md) §18): every
  non-aggregated column in the select list (and `ORDER BY`) must be a grouping key, else `42803`. A
  `*` / `t.*` expands into one item per column and each obeys the rule (reading its key's group
  value, whatever order the keys were written in); a correlated subquery in the select list /
  `HAVING` / `ORDER BY` / window keys runs over the group row, so an enclosing column it reads must
  be a grouping key too (`42803`, PostgreSQL's *subquery uses ungrouped column* —
  [grammar.md](grammar.md) §26). `NULL` forms its own
  group; decimal keys bucket value-canonically (the displayed key is the first occurrence's
  value). `GROUP BY` over an empty table → zero rows. **`ORDER BY` over the grouped output**
  resolves each key against the grouping keys — a grouping column sorts the group rows
  (after aggregation, before `LIMIT`/`OFFSET`); a non-grouping column is `42803`
  ([grammar.md](grammar.md) §18). **`SELECT DISTINCT` in an aggregate query** (landed) dedups the
  projected grouped output rows (§14).
- **`HAVING`** (landed) — a boolean predicate over grouped rows (§8), evaluated after
  aggregation and before `ORDER BY`; may reference aggregates (even ones not projected — they
  collect into the same synthetic row) and grouping keys; a non-grouped column is `42803`,
  non-boolean is `42804`. Allowed with no `GROUP BY` (filters the single whole-table group),
  and HAVING alone makes a query an aggregate query ([grammar.md](grammar.md) §19).
- **`FILTER (WHERE cond)`** (landed) — restricts which input rows feed an aggregate (§11), including
  on a **window** aggregate (§20, the passing frame rows fold); a pure non-aggregate window function
  with `FILTER` is `0A000` (PG's own).
- **`GROUPING SETS` / `ROLLUP` / `CUBE`** (landed) — one `GROUP BY` computes several grouping sets
  at once, and the `GROUPING()` function reports which columns a row was grouped by (§12).
- **Ordered-set aggregates** (landed) — `mode`, `percentile_cont`, `percentile_disc`, computed over
  the rows sorted by a `WITHIN GROUP (ORDER BY …)` clause (§13).
- **`GROUP BY` by ordinal / alias / expression** (landed) — a grouping key may be a select-list
  ordinal, an output alias, or a general expression, not just a column (§15).
- **Functional-dependency grouping** (landed) — `GROUP BY` a base table's full primary key lets any
  column of that table appear ungrouped (§16).
- **`FILTER` on a window aggregate** (landed) — folds only the passing frame rows (§20).
- **Hypothetical-set aggregates** (landed) — `rank`/`dense_rank`/`percent_rank`/`cume_dist`
  `WITHIN GROUP` (§19).
- **`GROUPING SETS` combined with window functions** (landed) — the window stage runs over the
  unioned grouping-set rows; `GROUPING()` and window functions coexist in one query (§21).
- **The in-aggregate `ORDER BY`** (landed) — `json_agg(x ORDER BY y DESC)` folds the input rows in
  key order (§22).
- **General-purpose aggregates** (landed) — PostgreSQL's boolean, bitwise, collecting, and
  statistical aggregates (§23).

## 11. `FILTER (WHERE cond)` — restricting an aggregate's input rows

`agg(args) FILTER (WHERE cond)` folds **only the input rows for which `cond` is TRUE** into that
aggregate (PostgreSQL / SQL-standard). It is a per-aggregate restriction: each aggregate in the
select list (and `HAVING`) carries its own optional filter, applied independently within each
group. `cond` is an ordinary boolean expression over the **input** row (the same scope an aggregate
argument resolves in), evaluated **per row**; a `FALSE` **or `NULL`** result excludes the row (only
`TRUE` keeps it — the WHERE-clause rule, §6 of [grammar.md](grammar.md)). A group whose every row is
filtered out is therefore `COUNT` `0` and `SUM`/`AVG`/`MIN`/`MAX` `NULL`, exactly like an empty
group (§4).

`FILTER` composes with everything aggregation already does: it works whole-table and per `GROUP BY`
group, inside `HAVING` (`HAVING count(*) FILTER (WHERE …) > 1`), and with `DISTINCT` — the **filter
applies first** (restricting the rows), **then** the `DISTINCT` de-duplication (§5), then the fold.

The restrictions, all matching PostgreSQL (oracle-verified):

- **A non-boolean `cond`** is **`42804`** (`datatype_mismatch`, "argument of FILTER must be type
  boolean") — like a non-boolean `WHERE`.
- **An aggregate inside `cond`** is **`42803`** (`grouping_error`, "aggregate functions are not
  allowed in FILTER") — `cond` is a per-input-row predicate, evaluated before aggregation, so the
  filter resolves with aggregates **forbidden**.
- **`FILTER` on a non-aggregate (scalar) function** is **`42809`** (`wrong_object_type`, "FILTER
  specified, but *f* is not an aggregate function").
- **`FILTER` on a window function** is **`0A000`**: a pure non-aggregate window function matches PG's
  own "FILTER is not implemented for non-aggregate window functions"; a window **aggregate** with
  `FILTER` is allowed by PostgreSQL but deferred here (a documented divergence — §10).

**Cost** (the cross-core contract, §8): the filter is evaluated **per input row** (like the
operand), so its own `operator_eval`s are charged per row; `aggregate_accumulate` **and** the
operand's own evaluation are charged **only for a row that passes** the filter (a filtered-out row
contributes nothing, so it accrues no accumulate — contrast `DISTINCT`, where every row accumulates
and only duplicates skip the fold, §5). Because the pass/fold decision is deterministic (scan order
is cross-core identical), the metered cost is deterministic and identical across cores.

## 12. `GROUPING SETS` / `ROLLUP` / `CUBE` and `GROUPING()` — multiple grouping sets

A plain `GROUP BY` partitions the rows by **one** set of columns. `GROUP BY GROUPING SETS (...)`
names **several** at once: each *grouping set* is grouped independently and the results are unioned
(PostgreSQL / SQL-standard). `ROLLUP` and `CUBE` are sugar for common families of sets:

- `GROUP BY GROUPING SETS ((a), (b), ())` → the per-`a` groups, the per-`b` groups, and the
  whole-table grand total, in one result.
- `GROUP BY ROLLUP (a, b)` ≡ `GROUPING SETS ((a, b), (a), ())` — the hierarchical subtotals: the
  prefixes of the column list, longest first down to the empty set (n+1 sets).
- `GROUP BY CUBE (a, b)` ≡ `GROUPING SETS ((a, b), (a), (b), ())` — **every** subset of the columns
  (2ⁿ sets).
- A plain term **cross-products** with the grouping-set forms: `GROUP BY a, GROUPING SETS ((b), (c))`
  ≡ `GROUPING SETS ((a, b), (a, c))`, and several grouping-set clauses multiply. `ROLLUP`/`CUBE` may
  also nest inside `GROUPING SETS`. Each element is a **column group** — a single grouping term
  (since §15 any expression, ordinal or alias), a parenthesized `(a, b)`, or the empty `()`.

**The master grouping columns.** The resolver expands the clause to a flat list of grouping sets and
takes the **ordered union** of every set's columns — a column is *groupable* if it appears in **at
least one** set. A non-aggregated select-list / `ORDER BY` / `HAVING` column must be one of these
master columns, else `42803` (the §6 grouping-error rule, widened to the union). In a row produced by
a grouping set that does **not** include a given master column, that column projects as **NULL** (it
was grouped away, not an actual data NULL — that ambiguity is what `GROUPING()` resolves).

**Empty input / empty set.** An **empty grouping set** `()` always emits **one** row (the grand
total — `COUNT` 0, others NULL, like whole-table aggregation §4), *even over an empty table*; a
**non-empty** set over an empty input emits **nothing**. **Duplicate** grouping sets are **kept**
(`GROUPING SETS ((a), (a))` emits each group twice — PG). With no `ORDER BY` the row order is
unspecified (the corpus uses `rowsort` or an explicit `ORDER BY` over the master columns); the result
**multiset** is deterministic and byte-identical across cores (sets iterated in expansion order, groups
in first-occurrence order — CLAUDE.md §8/§10).

**`GROUPING(c1, …, ck)`** returns an `integer` bitmask reporting, for the grouping set a row came
from, which of its arguments were **grouped away**: bit `(k − 1 − j)` is `1` iff `c_j` is **not** in
that set (so it is NULL by grouping, not by data), `0` if actually grouped. `GROUPING(a)` is `0`/`1`;
`GROUPING(a, b)` is `2·GROUPING(a) + GROUPING(b)`. Each argument must be one of the master grouping
columns, else `42803`. `GROUPING(*)` and `GROUPING()` (no args) are syntax errors (`42601`), and
`GROUPING(...)` does not take `OVER` (`42601`) — it is not a window function. Internally each
`GROUPING()` call is a synthetic trailing column of the grouped row, its value computed per set from
the set's membership mask (no new evaluator node).

**Cost** (the cross-core contract, §8): the post-`WHERE` rows are scanned **once**
(`storage_row_read` unchanged); each row is then folded into **every** grouping set it belongs to, so
`aggregate_accumulate` and the operand `operator_eval`s accrue per `(grouping set × row ×
aggregate)`. `row_produced` is charged per emitted group row across all sets. The `GROUPING()`
finalize is unmetered (like the other finalize steps). Deterministic and identical across cores.

**Bounded expansion.** `CUBE (a, b, …)` of n columns is 2ⁿ grouping sets — an exponential blow-up
from tiny input. The total expansion is capped at **`MAX_GROUPING_SETS` = 4096**; beyond it the
statement aborts `54001` (`statement_too_complex`), jed's structural-complexity gate (the untrusted-
query resource bound, CLAUDE.md §13). This is a **deliberate divergence** from PostgreSQL, which caps
each construct instead (`CUBE is limited to 12 elements`, `54011`, a code jed's registry does not
define); jed bounds the uniform total (`CUBE(12)` = 4096 is fine, `CUBE(13)` = 8192 trips it).

**Window functions** combined with `GROUPING SETS` / `GROUPING()` **landed** (§21): the window stage
runs over the unioned grouping-set rows, with the grouped row's trailing synthetic slots laid out as
`[master cols…, agg results…, GROUPING results…, window keys…, window results…]` so the two no longer
collide; a single-grouping-set `GROUP BY` with a window function is on the same path (§10).

## 13. Ordered-set aggregates (`WITHIN GROUP (ORDER BY …)`)

The five aggregates of §1–§9 are **order-independent** — `SUM`/`COUNT`/`AVG` fold commutatively and
`MIN`/`MAX` track an extreme — so a row's *position in a sort* never enters the result. An
**ordered-set aggregate** is the opposite: its result is *defined by* the sorted order of its input,
so the sort key is written explicitly as a `WITHIN GROUP (ORDER BY …)` clause attached to the call
(SQL-standard / PostgreSQL). jed ships PostgreSQL's three built-ins (a host or database may add its
own — `NewHostOrderedSetAggregate`, `CREATE AGGREGATE name (direct ORDER BY aggregated)` — folded
through §22's in-aggregate `ORDER BY`: [extensibility.md §4.2.11](extensibility.md)):

| Aggregate | Direct arg | `WITHIN GROUP` input | Result type | What it computes |
|---|---|---|---|---|
| `mode()` | (none) | any sortable | the input type | the most frequent input value |
| `percentile_cont(fraction)` | `f64` fraction | **numeric** | **`f64`** | the **continuous** percentile (interpolated) |
| `percentile_disc(fraction)` | `f64` fraction | any sortable | the input type | the **discrete** percentile (an actual input value) |

**Syntax** ([grammar.md](grammar.md) §17). `agg ( direct_args ) WITHIN GROUP ( ORDER BY sort_key )`,
where `sort_key` is a single key — a bare/qualified **column** *or* a general **expression**
(`ORDER BY a + b`, `ORDER BY abs(x)`) — with the ordinary `ASC`/`DESC` / `NULLS FIRST|LAST` suffix and
an optional **`COLLATE`** (`query.within_group_expr`, the same general-expression key as the query
`ORDER BY`, §10: a column key stays a leaf, any other expression is evaluated per row and the values
are sorted). The key's **collation** drives the sort (`query.ordered_set_collation`): an explicit
`COLLATE` (text operand only — else `42804`), else the key's **derived** collation (a column key's
frozen collation, an expression key's derivation — [collation.md](collation.md) §1; a key combining
two different implicit collations is `42P21`), else the default byte (`C`) order — so for `mode` / `percentile_disc` over text the collation chooses which
tied value is the mode and which value the discrete percentile lands on. One PG divergence
from the query `ORDER BY`: a bare **integer** here is a **constant** (every row sorts equal), *not* an
ordinal — PostgreSQL treats a `WITHIN GROUP` integer as a constant. The `WITHIN GROUP` clause comes
between the argument list and any `FILTER (WHERE …)` / `OVER (…)`. **Exactly one** sort key is allowed
for all three (PG: a second key produces *"function mode(…, …) does not exist"*); a second key →
**`42883`**. An **aggregate** nested in the order key is **`42803`** (aggregates cannot be nested).

**The direct argument vs. the aggregated argument.** A `percentile_*` call has **two** argument
lists. The parenthesized **direct argument** (the fraction) is evaluated **once per group** (§17): it
may be any numeric expression over the **grouping columns** (a literal is the common case), resolved
in the grouped context — so a non-grouped column in it is `42803` — and evaluated against the group's
key values at finalize. The **aggregated argument** is the `WITHIN GROUP` `ORDER BY` key — a column
or a general expression — evaluated **per row** (it is the aggregate's operand). `mode()` has no
direct argument.

**NULL handling.** NULL aggregated values are **skipped**, exactly as for the §7 aggregates: a group
whose every input is NULL (or that is empty) yields **`NULL`** for all three. A **NULL fraction**
yields `NULL` (checked before the range check). Over a non-empty group the aggregated input is the
sorted multiset of non-NULL values; let `N` be its size.

**`mode()`** returns the value that occurs most often; a tie is broken by the **sort order** (the
first such value under the `WITHIN GROUP` ordering, so `ORDER BY x DESC` flips which tie wins). The
result is the input column's own type — `mode()` over `text` is `text`, over `i32` is `i32`.

**`percentile_disc(p)`** returns an **actual stored value** — no interpolation, so it works for any
sortable type and returns that type. Over the `1`-based sorted values it returns the value at row
`K = ceil(p · N)` (and row `1` when `p = 0`), i.e. the smallest `K` with `K/N ≥ p` (PostgreSQL
`orderedsetaggs.c`). Zero-based: `idx = max(0, ceil(p·N) − 1)`.

**`percentile_cont(p)`** **interpolates** between the two bracketing values. Over a **numeric** input
— `i16`/`i32`/`i64`/`decimal`/`f32`/`f64` — each value is widened to `f64` (the correctly-rounded
`decimal→f64` cast, [decimal.md](decimal.md); matching PG's implicit `numeric→float8`) **before** the
sort and the result is **`f64`** (PostgreSQL `float8`). Over an **`interval`** input the interpolation
is done in the **interval domain** (PG `interval_lerp` = `lo + (hi − lo)·pct`, where `interval_mul`'s
field cascade + microsecond `rint` rounding is replicated **byte-identically** — `round_ties_even`,
not half-away) and the result is **`interval`** (`query.ordered_set_interval`). Any other input type
is **`42883`** (no overload), matching PG.
The formula is PostgreSQL's exactly, computed in `f64` so it is **bit-identical** to PG (the same
in-contract determinism exception the window `percent_rank`/`cume_dist` ratios use —
[float.md](float.md) §7, [determinism.md](determinism.md), the `R` render tag):

```
pos    = p · (N − 1)
first  = floor(pos)          second = ceil(pos)
result = (first == second) ? val[first]
                           : val[first] + ((pos − first) · (val[second] − val[first]))
```

The lerp keeps PG's operation order (`lo + (proportion · (hi − lo))`); since each IEEE operation is
individually correctly-rounded and the cores share the operation sequence, the `f64` result is
byte-identical across cores and to PG. `percentile_cont` over a **single** row returns that row's
value; `p = 0`/`p = 1` return the min/max.

**Out-of-range fraction.** `p < 0`, `p > 1`, or `NaN` raises **`22003`** (`numeric_value_out_of_range`,
*"percentile value … is not between 0 and 1"*). Matching PG, the range check fires **per group at
finalize**, *after* the NULL-fraction check but *before* the empty-group check — so a whole-table
`percentile_cont(1.5) FROM empty` (one group) raises `22003`, while `… GROUP BY g` over an empty
table (zero groups) raises nothing.

**Composition.** Ordered-set aggregates compose with `GROUP BY`/`HAVING` (the sort + percentile is
per group) and with `FILTER (WHERE cond)` (the filter restricts the collected rows first, PG —
§11). `DISTINCT` inside the call is rejected (`42601`, PG). **`OVER (…)` is `0A000`** — PostgreSQL
itself does not support an ordered-set aggregate as a window function (*"OVER is not supported for
ordered-set aggregate …"*), so this **matches** PG, not a divergence. An aggregate inside the
`WITHIN GROUP` `ORDER BY` is **`42803`** (*"aggregate function calls cannot be nested"*, PG). A
`WITHIN GROUP` clause whose combined argument list matches an ordinary aggregate or a scalar
function gives **`42809`** (§5). A missing overload (`sum(…, …)` or `mode()` without
`WITHIN GROUP`) gives **`42883`**.

**Cost** (the cross-core contract, §8). The aggregated argument is evaluated **per row**
(`operator_eval`s) and `aggregate_accumulate` is charged per `(passing input row × aggregate)` — the
identical shape as an ordinary aggregate (a single ordered-set aggregate over `N` whole-table rows is
`N` `storage_row_read` + `N` `aggregate_accumulate` + `1` `row_produced`). Each retained input's
`WITHIN GROUP` key charges by size as it enters the per-group sort ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"). The sort's
comparisons, the mode/percentile **finalize**, and the constant fraction evaluation are
**unmetered**, like the `ORDER BY` sort's comparisons, the `DISTINCT` probes, and `AVG`'s division
(§8).

**Determinism.** The collected values are sorted by the same total order `ORDER BY`/`MIN`/`MAX` use
([../types/compare.toml](../types/compare.toml); `percentile_cont` sorts in PG's `float8` total
order), so the sorted multiset — and therefore mode's tie-break, the discrete index, and the
continuous interpolation — is byte-identical across cores. No hash-map iteration order enters the
result. Result `f64`s are the in-contract correctly-rounded exception (above).

## 14. `SELECT DISTINCT` in an aggregate query

`SELECT DISTINCT` is normally a post-projection dedup of an ordinary query's output rows
([grammar.md](grammar.md) §11). In an **aggregate** query it dedups the *grouped* output: after
`GROUP BY` / `HAVING` / the window stage produce the grouped rows and the query `ORDER BY` sorts
them, the rows are **projected** and **deduplicated by equality** keeping the **first occurrence**,
then `LIMIT`/`OFFSET` is applied — the exact `project → dedup → window` pipeline the non-aggregate
`DISTINCT` uses (§11 of [grammar.md](grammar.md)). So `SELECT DISTINCT count(*) FROM t GROUP BY a`
collapses repeated per-group counts to the distinct multiset of counts.

The **`DISTINCT` `ORDER BY` restriction** applies unchanged ([grammar.md](grammar.md) §11): once
duplicates are collapsed, every `ORDER BY` key must be a **select-list item** (a projected
column/ordinal, a structurally-matching expression, or an output alias), else `42P10` — matching
PostgreSQL (*"for SELECT DISTINCT, ORDER BY expressions must appear in select list"*). This is why
the dedup may run **after** the sort and still be correct: two grouped rows that project to the same
output tuple agree on every select-list item, hence on every order key, so they are adjacent after a
stable sort and the first-occurrence rule keeps exactly one — a sorted, deduplicated result. A `json`
column in the select list is still `0A000` (`json` has no equality — the §11 of [grammar.md](grammar.md)
rule, shared with the non-aggregate path).

**Cost** (the cross-core contract, §8). Every grouped row is **projected** (its projection
`operator_eval`s charged — the §3 asymmetry the non-aggregate `DISTINCT` shares: dedup must see every
row's projected value), and only an **emitted** (post-`LIMIT`) row charges `row_produced`. Each
checked row charges `hash_key` × its projected values' payload ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"); the dedup probes are
unmetered. Deterministic and
identical across cores (the output order comes from the grouped-row iteration / sort, never set
iteration — CLAUDE.md §8/§10). New capability `query.aggregate_select_distinct`.

## 15. `GROUP BY` by ordinal / output alias / general expression

The first `GROUP BY` slice grouped only by a bare/qualified **column** (the same narrowing the query
`ORDER BY` started with). PostgreSQL allows three more grouping-key forms, all landed here:

- **Ordinal** — `GROUP BY 1` names the **1-based select-list position**. Only a *bare integer
  literal* is an ordinal; `GROUP BY 1 + 1` is a constant **expression** (PG). An out-of-range
  position is `42P10` (*"GROUP BY position N is not in select list"*). Under `SELECT *` the ordinal
  names the scope column at that position.
- **Output alias** — `GROUP BY s` where `s` is an `AS` alias (or an item's derived name, e.g.
  `GROUP BY abs` for `SELECT abs(x)`). A bare name resolves an **input column first**, and only if
  there is no such column is the output alias used — **the opposite of `ORDER BY`'s output-first
  rule** (PG). So `SELECT a AS b … GROUP BY b` groups by the table's column `b`, and the projected
  `a` is then a non-grouped column → `42803`.
- **General expression** — `GROUP BY a + b`, `GROUP BY lower(s)`. The expression is **materialized**:
  evaluated **per post-`WHERE` row** into a synthetic grouping column, and a select-list / `HAVING` /
  `ORDER BY` expression that **structurally matches** it resolves to that group's value (`SELECT a+b
  … GROUP BY a+b` projects the group key; `ORDER BY a+b` sorts by it even when it is not selected).
  An **aggregate operand stays per-row** — `sum(a+b)` under `GROUP BY a+b` is the per-row `a+b`
  folded, *not* the single group value (the operand resolves with grouping-expression matching
  **off**, since it is evaluated before the fold). A non-grouped column is still `42803`.
  Two constants match when they are the same constant, not merely equal values: a decimal's scale
  counts, so `d + 1.0` and `d + 1.00` are two expressions (PG). The clauses of
  [grammar.md](grammar.md) §10–§11.1 and the aggregate `DISTINCT … ORDER BY` match by the same test.

**Parentheses.** A grouping term is parsed as one ordinary expression, as PostgreSQL's `a_expr`:
`GROUP BY (a + b) % 4` and `GROUP BY (a) + 1` are single expression keys, and `(SELECT 1)` is a
scalar subquery. Only a **bare row constructor** that is the whole term — `(a, b)`, however
parenthesized (`((a, b))`) — is a column group, flattened into its members (PG's implicit-row rule);
an explicit `ROW(a, b)`, or a bare row continued by an operator (`(a, b) IS NOT NULL`), is one key.
The same holds for each element of `ROLLUP` / `CUBE` / `GROUPING SETS`.

All three forms compose with `ROLLUP` / `CUBE` / `GROUPING SETS` (the term may be an ordinal /
alias / expression in any grouping set). An expression grouping key that has type `json` is `42883`
(no equality), like a `json` column. `GROUPING(…)` arguments stay **columns only** this slice (a
`GROUPING(a+b)` over an expression key is a deferred sub-follow-on).

A key may also be, or contain, a column of an **enclosing** query (`query.group_by_correlated`,
[grammar.md](grammar.md) §26): it is materialized like an expression key, and a bare outer column key
is matched by the column it resolves to, so `x` and `t.x` read the same group value.

**Cost** (the cross-core contract, §8). A materialized grouping expression is evaluated **once per
post-`WHERE` row** (its `operator_eval`s charged, like an aggregate operand) and the value cached in
a synthetic column reused across grouping sets; a plain column key adds nothing. An
**uncorrelated** subquery in a key (`GROUP BY (SELECT 1)`, `GROUP BY a + (SELECT k FROM c)`) is
run at most once, on first use, like one anywhere else ([cost.md](cost.md) "Subqueries"): its cost
lands once and the node is then a leaf, so `GROUP BY (SELECT 1)` is a constant key that charges no
per-row work. A correlated one re-executes per row. The bucketing / finalize stay unmetered. Deterministic and identical across cores. New capability
`query.group_by_expr`.

**Substring keys in typed groups.** A typed fold may bind positional
`substr` / `substring` on a text column with a literal integer start and
an optional nonnegative literal integer count. Intersect the window with
the input in Unicode code points per [string-functions.md §3](string-functions.md).
A result can borrow the corresponding UTF-8 span through the current probe.
Keep independent views for repeated uses of one input, including the
unsliced column. A present empty span and NULL form different groups.
A new group owns its representative before the source can advance.

Charge one `operator_eval` per such key per surviving row, including NULL
inputs, and the normal hash work on the **result** bytes. Retained key
payload, group admission, spill and bounded cost checkpoints follow
the other typed keys. Dynamic bounds and potentially failing counts
keep ordinary expression semantics, including strict NULL propagation.

## 16. Functional-dependency grouping

The grouping-error rule (§6/§10) requires every non-aggregated select-list / `HAVING` / `ORDER BY`
column to be a grouping key. PostgreSQL **relaxes** it for a **functional dependency**: when the
`GROUP BY` includes every **primary-key** column of a base table T, the PK *determines* every other
column of T (one PK value ⇒ at most one T row), so any column of T — and expressions over them —
may appear ungrouped, with the single per-group value used. jed matches.

The dependency holds **across a join**: `GROUP BY t.id` (t's PK) over `t JOIN u` keeps every `t`
column constant within a group even when several `u` rows match, so `t`'s columns are groupable while
`u`'s (whose PK is *not* grouped) stay `42803`. A **composite** PK requires **all** its members to
be grouped — a partial PK confers no dependency. The relaxation is restricted to a **single grouping
set**: PG rejects the dependency when a `GROUPING SETS` / `ROLLUP` / `CUBE` element omits the PK (a
column grouped away in one set has no single value), so jed applies it only to a plain `GROUP BY`.

**Implementation.** When the (single) grouping set contains a base table's full PK, that table's
remaining columns are added as **extra master grouping keys** — the grouping is **unchanged**, since
each added column is constant within every group, so bucketing by `[pk…, others…]` yields the *same*
partition as by `[pk…]` alone. This makes them ordinary grouping-key slots, so the projection /
`HAVING` / `ORDER BY` resolve them through the normal column path with no new machinery. A CTE /
derived table / SRF has no real PK (a synthetic key), so only base tables contribute. New capability
`query.group_by_functional_dependency`.

**Physical key pruning.** After resolution and before computing touched
columns, drop unused *implicit* keys when the single grouping set uses
the master keys in order, all projection and materialized sort expressions
are resolved column slots, and no HAVING, window, GROUPING call,
expression grouping key or ordered-set, hypothetical or host aggregate
needs another grouped-row layout. Retain all explicit keys and the
implicit slots read by projection or ordering, in master order.
Renumber surviving slots, including aggregate results and appended sort
values. Aggregate operands and filters still use their original input
slots. The resulting key drives grouping work, memory and estimates
on every lane. A column used only in an aggregate operand or a join
remains a touched input without becoming part of the group identity.

## 17. A non-constant ordered-set-aggregate fraction

§13's first slice required the `percentile_*` direct argument (the fraction) to be a **constant**,
folded to an `f64` at plan time. PostgreSQL allows it to be any expression over the **grouping
columns** — evaluated **once per group** (a direct argument, *not* a per-row operand). jed matches:

- The fraction is resolved in the **grouped context** (like the projection), so a grouping column
  binds its synthetic key slot and a **non-grouped column is `42803`** (PG: *"direct arguments of an
  ordered-set aggregate must use only grouped columns"*). An **aggregate** inside the fraction is
  `42803` (PG forbids nesting). A non-numeric fraction is still `42883` (no overload).
- At **finalize** the fraction expression is evaluated against the group's synthetic row (its
  grouping-key values), yielding this group's fraction — so `percentile_cont(p) WITHIN GROUP (ORDER
  BY v) … GROUP BY p` uses each group's own `p`. A **constant** fraction is just the degenerate case
  (the expression ignores the row). The per-group `NULL → NULL` and out-of-range `→ 22003` rules
  (§13) are unchanged, now applied to the evaluated value.
- **Cost.** The fraction evaluation is part of the **unmetered** finalize (like the sort's
  comparisons), so the
  metered cost is unchanged from a constant fraction — deterministic and cross-core identical.

New capability `query.ordered_set_nonconstant_fraction`.

## 18. An array-valued `percentile_*` fraction

PostgreSQL's `percentile_cont` / `percentile_disc` accept an **array** of fractions, computing one
percentile per element and returning an **array** — `percentile_cont(ARRAY[0.25, 0.5, 0.75]) WITHIN
GROUP (ORDER BY v)` returns the quartiles as `float8[]`. jed matches:

- The direct argument may be a numeric **array** (any of the §17 forms, but array-typed); the result
  type becomes an **array** of the scalar result type — `float8[]` for `percentile_cont` over numeric,
  the input-type `[]` for `percentile_disc`, `interval[]` for `percentile_cont` over interval (§13).
  The result preserves the fraction array's dimensions and lower bounds, including the
  zero-dimensional shape of an empty fraction array.
- The group is sorted **once**; each array element yields one percentile, in element order. A **NULL
  element** yields a **NULL element** in the result (it is not the whole-result NULL of a scalar NULL
  fraction). Every **non-NULL** element is range-checked (`22003`) **before** the empty-group check
  (PG's order), so an out-of-range element fails the whole statement.
- An **empty / all-NULL** group yields **NULL** — the *whole* result, not an array of NULLs (PG).

The array fraction reuses the §17 per-group evaluation (the direct argument is evaluated against the
group's key values) and the same `percentile_disc` / `percentile_cont` / `interval_lerp` kernels, so
it composes with the non-constant fraction and the interval input. New capability
`query.ordered_set_array_fraction`.

## 19. Hypothetical-set aggregates (`rank` / `dense_rank` / `percent_rank` / `cume_dist`)

PostgreSQL's four **hypothetical-set** aggregates answer: *if this hypothetical row were inserted
into the group, what rank would it have?* They share the names of the window ranking functions, but
with a `WITHIN GROUP (ORDER BY …)` clause (and direct-argument values) they are ordered-set
aggregates, routed here rather than to the window path. jed matches:

| Aggregate | Result | Definition over the group sorted by `WITHIN GROUP` |
|---|---|---|
| `rank(args)` | `i64` | `1 +` rows that sort **strictly before** the hypothetical row |
| `dense_rank(args)` | `i64` | `1 +` **distinct** values strictly before |
| `percent_rank(args)` | `f64` | `(rank − 1) / N` |
| `cume_dist(args)` | `f64` | `(#rows ≤ hyp + 1) / (N + 1)` |

`N` is the group's row count (PG's `orderedsetaggs.c` formulas, exactly). Over an **empty** group:
`rank`/`dense_rank` are `1`, `percent_rank` is `0`, `cume_dist` is `1`.

- **Direct args ↔ ordering columns.** The hypothetical row is the parenthesized **direct
  arguments**; their count must equal the number of `WITHIN GROUP` ordering columns, else `42883`
  (PG models it as a missing overload, naming a flag-inflated arg count). Each direct arg is
  evaluated **per group** (like a percentile fraction — §17, so it may reference grouping columns)
  and **coerced to its key's type** (a literal adapts; an incompatible family is `42883`).
- **Ordering.** Each key's `ASC`/`DESC`, `NULLS FIRST|LAST`, and `COLLATE` (§13) are honored when
  comparing a group row's key tuple to the hypothetical row; the first non-equal key decides. NULL
  key values and a NULL hypothetical arg participate via the NULLS placement (no NULL-skip — every
  row counts toward `N`). `dense_rank`'s distinct count is value-canonical (the group-key equality).
- **Composition.** Works whole-table and per `GROUP BY` group, and with `FILTER (WHERE …)` (which
  restricts the counted rows). `DISTINCT` is `42601`; `OVER` (with `WITHIN GROUP`) is `0A000`.

**Cost** (the cross-core contract, §8). Each group row's key tuple is evaluated + buffered
(`aggregate_accumulate` per row, plus the key `operator_eval`s); the per-group hypothetical-row
evaluation, sort comparisons, and rank count are part of the **unmetered** finalize (like the OSA
sort's comparisons); each row's key tuple charges by size as it is compared ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"). Deterministic and cross-core identical. New capability `query.hypothetical_set_aggregate`.

## 20. `FILTER (WHERE cond)` on a window aggregate

§11's `FILTER` landed for the non-window aggregate paths; on a window function it was deferred. It now
works for a window **aggregate**: `agg(x) FILTER (WHERE cond) OVER (…)` folds only the **frame rows
for which `cond` is TRUE** into that window aggregate. A `FALSE`/`NULL` `cond` excludes the row, so a
frame with no passing row yields `COUNT` `0` and `SUM`/`AVG`/`MIN`/`MAX` `NULL` (like an empty frame).

`cond` is an ordinary boolean over the **input** row (a non-boolean is `42804`, a nested aggregate
`42803` — the §11 rule), evaluated **per frame row**. It composes with the default frame, explicit
`ROWS`/`RANGE`/`GROUPS` frames, `EXCLUDE`, and `PARTITION BY`. **`FILTER` on a non-aggregate window
function stays `0A000`** ("FILTER is not implemented for non-aggregate window functions" — PG's own).

**Cost. Pin (artifact).** A `FILTER` changes the frame fold ([window.md](window.md) §8) by whether the
window has a frame clause:
- **No frame clause** (the default frame, or `OVER ()`): the fold and its `window_frame_step`s are
  those of the unfiltered aggregate, and the filter is evaluated once per input row.
- **Any frame clause**, even one that spells out the default: each row's frame is re-folded from
  scratch (the naive path `EXCLUDE` uses), so `window_frame_step` is charged per frame row visited
  (the sum of the frame sizes), passing or not, and the filter is evaluated, charging its own
  `operator_eval`s, at every frame row visited.

In both, the aggregate's argument is evaluated at most once per input row, and only for a row that
passes the filter; only a passing row folds. Deterministic and cross-core identical. The less
accidental behavior is to evaluate the filter once per input row with the argument and keep the
sliding fold for an explicit frame, skipping the rows that fail (a row that never folded needs no
un-fold). New capability
`query.window_aggregate_filter`.

## 21. `GROUPING SETS` combined with window functions

§12 deferred (`0A000`) the combination of `GROUPING SETS` / `ROLLUP` / `CUBE` / `GROUPING()` with
window functions — both want the grouped row's trailing synthetic slots. It now **landed**: the window
stage simply runs over the **unioned grouping-set rows** (the rows §12 already produces), so a window
function ranks / aggregates / numbers the grouped rows across **every** grouping set at once.
`SELECT a, sum(v), rank() OVER (ORDER BY sum(v)) FROM t GROUP BY ROLLUP(a)` ranks the per-`a` subtotals
and the grand total together; `count(*) OVER ()` over `GROUP BY GROUPING SETS ((a), (b))` is the total
number of grouped rows; `GROUPING(a)` and `row_number() OVER (…)` coexist in one select list.

**The grouped-row layout.** The grouped row a grouping-set query builds is `[master cols…, agg
results…, GROUPING results…]` (§12); the window stage extends it to `[master cols…, agg results…,
GROUPING results…, window keys…, window results…]`. The `GROUPING()` columns precede the window
columns, so the two no longer collide — the window input width and the materialized-`ORDER BY` value
base both include the `GROUPING()` result count.

**The placeholder bases.** Each synthetic slot a window result, a materialized window key, or a
`GROUPING()` call carries during resolution is a *placeholder* base, rebased to its real trailing slot
once the final row layout is known (window result `1<<28`, window key `1<<29`, GROUPING `1<<30`). Each
base is **2× the previous**, and any one base's placeholder count is far below that gap, so the rebase
of one base must be **bounded to `[base, 2·base)`** — otherwise a window-result rebase (from `1<<28`)
would also rewrite a `GROUPING()` placeholder (at `1<<30`) that has not yet been rebased, corrupting
its slot. This bounded rewrite is what lets `GROUPING()` and window placeholders **coexist** in one
projection. (Before this slice they were mutually exclusive, so an unbounded `slot >= base` rewrite was
safe; it no longer is.)

**`GROUPING()` collection.** `GROUPING(…)` is collectable in a grouped+window query exactly as in a
plain grouped query (§12) — a grouped query that also has window functions is still a *grouping*
context — and a `GROUPING()` nested inside a window function's argument collects into the same shared
grouping-spec list.

**Cost / execution.** No new execution machinery: the grouping-set finalize already pushes each
`GROUPING()` value after the aggregate results into every grouped row (§12), and the window stage
already runs over the full set of grouped rows (the same code a single-set `GROUP BY` + window uses) —
only the slot layout / rebase change. The post-`WHERE` scan, the per-`(set × row × aggregate)`
accumulate (§12), and the window stage's `window_frame_step` (§20) are charged unchanged.
Deterministic and cross-core identical. New capability `query.grouping_sets_window`.

## 22. The in-aggregate `ORDER BY` — `agg(args ORDER BY keys)`

`agg(args ORDER BY key [ASC|DESC] [NULLS FIRST|LAST] [, …])` folds the aggregate's input rows **in
the key order** (PostgreSQL / SQL-standard; [grammar.md](grammar.md) §17 for the syntax). It is what
makes an order-sensitive aggregate deterministic without ordering its source: `json[b]_agg[_strict]`
and `json[b]_object_agg[_unique]` concatenate in fold order, so the clause *is* their result order
(and `jsonb_object_agg`'s last-wins duplicate key is the **last in key order**). PostgreSQL accepts the
clause on every ordinary aggregate, and so does jed: an order-insensitive one (`count`, `sum` over an
exact type, `min`/`max`, …) returns the same value, the fold order aside.

**Keys.** Each key is a general expression over the **input** row (the scope an argument resolves in,
aggregates forbidden — a nested aggregate is **`42803`**, as is a window function, PG's *"aggregate
function calls cannot contain window function calls"*), with the ordinary direction / NULL placement
(`ASC` default; `NULLS LAST` for `ASC`, `NULLS FIRST` for `DESC` by default) and an optional `COLLATE`
— or a text key's derived collation, exactly like a `WITHIN GROUP` key (§13/§19). A bare integer is a
**constant** key (every row ties), never an ordinal — PostgreSQL's reading here, as in `WITHIN GROUP`.
A `json` key is **`42883`** (*"could not identify an ordering operator for type json"*); `jsonb` sorts by
its btree order. Keys are evaluated per **passing** input row (after `FILTER`), after the argument.

**Order and ties.** The passing rows are stable-sorted by the keys: rows that tie on every key keep
their input order (PostgreSQL leaves a tie's order unspecified; jed's input order is itself
deterministic, so the fold — and any error it raises, such as `_unique`'s `22030` — is cross-core
identical). The fold then runs in that order at **finalize**, as PostgreSQL's ordered transition does.

**With `DISTINCT`.** Every key must be one of the aggregate's arguments — structurally (the same AST,
positions ignored) or as the same input column — else **`42P10`** (*"in an aggregate with DISTINCT,
ORDER BY expressions must appear in argument list"*, PG); so equal arguments never sort apart, and the
first occurrence of each distinct value (input order) is the one folded, in key order. The §5 NULL rule
applies (the JSON array aggregates keep one NULL, which then sorts by the key's NULL placement).

**Not here.** On a scalar function the clause is **`42809`** (*"ORDER BY specified, but f is not an
aggregate function"*); on a window call (`agg(x ORDER BY y) OVER (…)`) **`0A000`** (*"aggregate ORDER BY
is not implemented for window functions"* — the frame orders a window aggregate); together with a
`WITHIN GROUP` clause **`42601`** (*"cannot use multiple ORDER BY clauses with WITHIN GROUP"*). `count(*
ORDER BY x)` and `f(ORDER BY x)` are syntax errors (the clause follows a regular argument).

**Execution.** Each group holds one buffer per ordered aggregate: the passing rows' `[key…, argument]`
tuples (a collated text key replaced by its UCA sort key, so the sort is a plain value sort and an
unmapped code point fails per row, independent of the group's size). At finalize the buffer is
stable-sorted and the arguments are folded into the plan's ordinary accumulator, which then finalizes
as usual. On the bounded-spill lane the tuples are the group's retained collection rows, sorted by the
external sorter and refolded into a fresh collection of the plan's own shape ([spill.md](spill.md)).
The buffer is retained operator state — `row_bytes` per tuple ([memory.md](memory.md) §6.3) — and the
plan's own retention is charged on top as it refolds.

**Cost** (the cross-core contract, §8). Unchanged from the unordered aggregate except the keys: the
argument and each key's `operator_eval`s per passing row, `aggregate_accumulate` per passing row
(DISTINCT duplicates included, §5), and the fold's own charges (`decimal_work`, the JSON aggregates'
`generated_row`) when the sorted arguments are folded at finalize. Each passing input charges its
`ORDER BY` keys by size, as every sort's rows do ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"); the buffering and the sort's
comparisons are **unmetered**, like the query `ORDER BY` sort's. Deterministic and cross-core identical. New capability
`query.aggregate_order_by`.

## 23. General-purpose aggregates

PostgreSQL's everyday aggregates beyond the five of §1, each an ordinary aggregate: it folds the
passing input rows of its group, composes with `GROUP BY`/`HAVING`, `DISTINCT` (§5), `FILTER` (§11),
the in-aggregate `ORDER BY` (§22), and `OVER` (a window aggregate, [window.md](window.md) §6), and its
catalog row ([catalog.toml](../functions/catalog.toml)) names its overloads. A wrong argument type or
count is `42883`. Unless noted, NULL inputs are skipped and an empty or all-NULL group yields NULL.

**Cost** is the ordinary aggregate cost of §8 — the argument's `operator_eval`s and one
`aggregate_accumulate` per passing row — plus any per-aggregate charge stated below. Finalization is
unmetered.

**Multi-argument aggregates.** A catalog row with several `arg_families` slots takes that many
arguments. Its overload must match every argument's family; failing that, an untyped `NULL` or a bare
string literal is unknown-typed and adopts its slot's family — the scalar functions' rule
([functions.md](functions.md) §9.1), so `string_agg(b, ',')` reads `','` as `bytea` when `b` is, and
where several overloads remain, `text` wins at an unknown position (any other tie is `42725`). The
arguments travel to the fold as one row, built like `ROW(…)`: one `operator_eval` per input row, as
for `json_object_agg`. `DISTINCT` de-duplicates the whole argument tuple, and under `DISTINCT` each
in-aggregate `ORDER BY` key must be one of the arguments (§22).

| Aggregate | Argument | Result | Value |
|---|---|---|---|
| `bool_and(x)` | `boolean` | `boolean` | TRUE iff every non-NULL input is TRUE |
| `bool_or(x)` | `boolean` | `boolean` | TRUE iff some non-NULL input is TRUE |
| `every(x)` | `boolean` | `boolean` | the SQL-standard spelling of `bool_and` |
| `bit_and(x)` | `i16`/`i32`/`i64` | the input type | the bitwise AND of the non-NULL inputs |
| `bit_or(x)` | `i16`/`i32`/`i64` | the input type | the bitwise OR of the non-NULL inputs |
| `bit_xor(x)` | `i16`/`i32`/`i64` | the input type | the bitwise XOR of the non-NULL inputs |
| `array_agg(x)` | any | `T[]`, or the input array type | the inputs, NULLs included, as an array |
| `string_agg(x, d)` | `text, text` / `bytea, bytea` | `text` / `bytea` | the non-NULL values joined by the delimiters |
| `var_pop(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | the population variance |
| `var_samp(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | the sample variance |
| `variance(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | PostgreSQL's alias of `var_samp` |
| `stddev_pop(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | the population standard deviation |
| `stddev_samp(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | the sample standard deviation |
| `stddev(x)` | integer / `decimal` / float | `decimal` / `decimal` / `f64` | PostgreSQL's alias of `stddev_samp` |
| `covar_pop(y, x)` | any two numeric | `f64` | the population covariance |
| `covar_samp(y, x)` | any two numeric | `f64` | the sample covariance |
| `corr(y, x)` | any two numeric | `f64` | the correlation coefficient |
| `regr_count(y, x)` | any two numeric | `i64` | the number of pairs with both arguments non-NULL |
| `regr_avgx(y, x)` | any two numeric | `f64` | the mean of `x` |
| `regr_avgy(y, x)` | any two numeric | `f64` | the mean of `y` |
| `regr_sxx(y, x)` | any two numeric | `f64` | the sum of squared deviations of `x` |
| `regr_syy(y, x)` | any two numeric | `f64` | the sum of squared deviations of `y` |
| `regr_sxy(y, x)` | any two numeric | `f64` | the sum of products of the deviations |
| `regr_slope(y, x)` | any two numeric | `f64` | the least-squares slope |
| `regr_intercept(y, x)` | any two numeric | `f64` | the least-squares intercept |
| `regr_r2(y, x)` | any two numeric | `f64` | the square of the correlation coefficient |

**Boolean aggregates.** `bool_and` and `bool_or` are the running conjunction and disjunction of
their non-NULL inputs; `every` is the SQL standard's name for `bool_and`. They are order-insensitive
([determinism.md](determinism.md) §7). Their packed state on the bounded-spill lane is
`[bool or NULL]` ([memory.md](memory.md) §6.6).

**Bitwise aggregates.** `bit_and`, `bit_or`, and `bit_xor` fold their non-NULL integer inputs with
the two's-complement bitwise operator and return the input's own type, so they never overflow. They
are order-insensitive; `bit_xor` is not idempotent, so `DISTINCT` changes its result. Their packed
state on the bounded-spill lane is `[int or NULL]`. (PostgreSQL also defines them over `bit` strings,
which jed does not have.)

**`array_agg`.** `array_agg(x)` collects its inputs **including NULLs** in fold order: over a non-array
`T` the result is the 1-D `T[]` with lower bound 1; it is NULL only over an empty group (a group of
NULLs is `{NULL,…}`). `DISTINCT` keeps one NULL as a distinct value, as PostgreSQL's non-strict
transition does. Over an **array** input the result is the same array type with one more dimension,
the inputs stacked in fold order (PostgreSQL `accumArrayResultArr`): the outer dimension has lower
bound 1 and the inner dimensions keep the inputs' lengths and lower bounds. Each input is checked as
it is folded — a NULL input is `22004` (*"cannot accumulate null arrays"*); an empty first input is
`2202E` (*"cannot accumulate empty arrays"*); a first input of 6 dimensions is `54000` (the result
would pass `MAXDIM`); a later input whose dimension count, lengths, or lower bounds differ from the
first's is `2202E` (*"cannot accumulate arrays of different dimensionality"*). An untyped `NULL`
argument matches both forms and is `42725`, as in PostgreSQL. The catalog's reserved result id
`array_of_input` names this typing.

`array_agg` is **order-sensitive** ([determinism.md](determinism.md) §7): its result order is the fold
order, which the in-aggregate `ORDER BY` (§22) fixes. Without it the fold follows the input order —
deterministic in jed, unspecified in PostgreSQL — and `DISTINCT` keeps each value's first occurrence
(§5), where PostgreSQL's sort-based dedup yields sorted order. It retains every input as query-memory
operator state (`value_bytes(argument)` each, [memory.md](memory.md) §6.3); on the bounded-spill lane
its inputs are retained aggregate rows `[value]` and its packed state is `[bool seen]`, or over array
inputs `[bool seen, int ndim, (int length, int lower bound) per dimension of the first input]`.

**`string_agg`.** `string_agg(value, delimiter)` joins its non-NULL values in fold order: the first
value alone, then each later value preceded by **its own row's** delimiter (PostgreSQL
`string_agg_transfn`) — so a row's delimiter is used only when its value is non-NULL and some earlier
value was, and a NULL delimiter adds nothing. The result is NULL when no value is non-NULL (an empty
string value still counts). The two arguments share a family — `(text, text) → text` or
`(bytea, bytea) → bytea`; a mixed or other pair is `42883`. Like `array_agg` it is
**order-sensitive**: the in-aggregate `ORDER BY` fixes its result. It retains the
`[value, delimiter]` of every row with a non-NULL value as query-memory operator state
(`value_bytes(value) + value_bytes(delimiter)`); on the bounded-spill lane those are its retained
aggregate rows and its packed state is `[bool seen]`.

**Statistical aggregates.** Over **integer or decimal** input they are **exact** and return
`decimal`: the fold keeps the count `N` and the uncapped decimal sums `Σx` and `Σx²` (charging
`decimal_work` for the square and both additions by the `*` and `+` formulas, [cost.md](cost.md) §3),
and finalization is PostgreSQL's `numeric_stddev_internal`, so the result matches PostgreSQL's
`numeric` digit for digit:

```
rscale      = 2 · scale(Σx)
numerator   = mul_var(N, Σx², rscale) − mul_var(Σx, Σx, rscale)     -- exact
denominator = N · N          (population)        N · (N − 1)   (sample)
variance    = numerator / denominator   at select_div_scale(numerator, denominator), half away
stddev      = sqrt_var(variance, that same scale)
```

A numerator that is not positive yields `0` (scale 0). The result is NULL over no input, and over a
single input for the sample forms; past the decimal cap it is `22003`. Over **float** input (`f32`
widened to `f64`, as PostgreSQL's `float4_accum` does) they are PostgreSQL's `float8` algorithms and
return `f64`: the fold is `float8_accum`'s Youngs-Cramer update of `(N, Σx, Sxx)`

```
N' = N + 1;  Σx' = Σx + x
if N > 0:  t = x·N' − Σx';  Sxx' = Sxx + t·t / (N'·N)
           if Σx' or Sxx' is ±Inf: 22003 when Σx and x were finite, else Sxx' = NaN
else:      Sxx' = NaN if x is NaN or ±Inf
```

with each operation separately rounded (no fused multiply-add), and finalization divides `Sxx` by `N`
or `N − 1` (and takes `sqrt` for a standard deviation). The float fold's low bits depend on fold
order, which the determinism ledger records as `float-moment-order` (the same footing as float
`SUM`/`AVG`, [float.md](float.md) §7); the exact forms are order-independent. Packed state on the
bounded-spill lane: exact `[int N, decimal Σx, decimal Σx²]`, float `[f64 N, f64 Σx, f64 Sxx]`.

- `var_pop` is the population variance.
- `var_samp` is the sample variance; NULL over fewer than two inputs.
- `variance` is PostgreSQL's historical alias of `var_samp`.
- `stddev_pop` is the population standard deviation, the square root of `var_pop`.
- `stddev_samp` is the sample standard deviation, the square root of `var_samp`.
- `stddev` is PostgreSQL's historical alias of `stddev_samp`.

**Two-argument statistical aggregates.** `covar_pop` and the rest take `(Y, X)` — the dependent
variable first, as in PostgreSQL — and fold only the pairs whose arguments are **both** non-NULL; with
no such pair the result is NULL (`regr_count`: 0). PostgreSQL defines them only over `float8` and
casts other numeric arguments to it, and jed matches that: the catalog row is
`(numeric, numeric) → f64` (`regr_count → i64`), where the `numeric` pseudo-family is any integer,
decimal, or float type, in any mix. An integer or decimal argument takes its implicit cast to `f64`
(a cast node, as PostgreSQL places one: an integer to the nearest `f64`, a decimal by its correctly
rounded conversion — [float.md](float.md) §6), which charges one `operator_eval` per row beside the
aggregate's own costs (a constant's cast folds); an `f32` widens to `f64` inside the fold. The fold is PostgreSQL's `float8_regr_accum`, the two-variable
Youngs-Cramer update of `(N, Σx, Sxx, Σy, Syy, Sxy)`:

```
N' = N + 1;  Σx' = Σx + x;  Σy' = Σy + y
if N > 0:  tx = x·N' − Σx';  ty = y·N' − Σy';  s = 1 / (N'·N)
           Sxx' = Sxx + tx·tx·s;  Syy' = Syy + ty·ty·s;  Sxy' = Sxy + tx·ty·s
           a ±Inf among them is 22003 when its inputs were finite, else that sum becomes NaN
else:      Sxx' = Sxy' = NaN if x is NaN or ±Inf;  Syy' = Sxy' = NaN if y is NaN or ±Inf
```

with each operation separately rounded, and each finalizes as PostgreSQL's `float8` final function
below. Unlike the one-argument forms there is no exact variant: an integer or decimal argument yields
the same `f64` PostgreSQL returns. The fold order is ledgered with the one-argument float forms
(`float-moment-order`). Packed state on the bounded-spill lane: `[f64 N, f64 Σx, f64 Sxx, f64 Σy,
f64 Syy, f64 Sxy]`; `regr_count` keeps only the pair count, packed `[int N]`.

| Aggregate | Result (PostgreSQL's float8 final function) | NULL when |
|---|---|---|
| `covar_pop(y, x)` | `Sxy / N` | no pair |
| `covar_samp(y, x)` | `Sxy / (N − 1)` | fewer than two pairs |
| `corr(y, x)` | `Sxy / sqrt(Sxx·Syy)` | no pair, or `Sxx` or `Syy` is 0 |
| `regr_count(y, x)` | `N` (`i64`) | never (0 over no pair) |
| `regr_avgx(y, x)` | `Σx / N` | no pair |
| `regr_avgy(y, x)` | `Σy / N` | no pair |
| `regr_sxx(y, x)` | `Sxx` | no pair |
| `regr_syy(y, x)` | `Syy` | no pair |
| `regr_sxy(y, x)` | `Sxy` | no pair |
| `regr_slope(y, x)` | `Sxy / Sxx` | no pair, or `Sxx` is 0 |
| `regr_intercept(y, x)` | `(Σy − Σx·Sxy / Sxx) / N` | no pair, or `Sxx` is 0 |
| `regr_r2(y, x)` | `(Sxy·Sxy) / (Sxx·Syy)`; 1 when `Syy` is 0 | no pair, or `Sxx` is 0 |
