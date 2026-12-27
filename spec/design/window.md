# Window functions (`OVER`) — design

> The reasoning behind window functions. The **data + grammar are authoritative**
> ([../grammar/grammar.ebnf](../grammar/grammar.ebnf) — `over_clause`, `window_definition`,
> `window_clause`, `frame_clause`; [../functions/catalog.toml](../functions/catalog.toml) — the
> `[[window]]` rows, landing with slice S0); this doc is the *why* and — because there is no
> reference implementation (CLAUDE.md §2) — the precise **cross-core contract** every core must
> reproduce: the window stage's position in the pipeline, partition/order/peer determinism,
> result types, NULL / empty-frame behavior, frames, and cost. When a decision here changes,
> change the data/grammar and here in the same edit. PostgreSQL is the behavioral default
> (CLAUDE.md §1); the deliberate divergences are the ledger in §10.

> **Status: COMPLETE (S0–S10, all three cores).** Every function below is landed — row_number,
> rank, dense_rank, percent_rank, cume_dist, ntile, lag, lead, the aggregates as window functions
> (running + explicit `ROWS`/`RANGE`/`GROUPS` frames, including value-based `RANGE` offsets over an
> integer or decimal ordering key, with `EXCLUDE CURRENT ROW`/`GROUP`/`TIES`/`NO OTHERS`),
> first_value/last_value/nth_value, and named windows — **window functions combine with GROUP BY
> / aggregates in one query** (S8): the window stage runs over the grouped rows, an aggregate may sit
> inside a window argument (`sum(sum(x)) OVER ()`), and a window's column keys must be grouping
> columns — and a window definition may **extend a named base window** (S9): `OVER (w ORDER BY …)`
> and `WINDOW w2 AS (w …)` inherit the base's `PARTITION BY` (and its `ORDER BY` if any) and supply
> their own frame (§5) — and a window `ORDER BY` **honors collation** (S10): a per-key `COLLATE` and a
> text column's frozen implicit collation order text by the collation's UCA sort key, driving both the
> per-partition sort and peer determination (§3/§5) — and a window's `PARTITION BY` / `ORDER BY` keys
> are **general expressions** (S11): `PARTITION BY a + b`, `ORDER BY a % 2`, and — in a grouped query —
> an aggregate *as* a key (`ORDER BY sum(x)`), resolved against the grouped row exactly as a
> projection (a non-grouping column is `42803`); a compound key is materialized into a synthetic
> window-key column before the window stage, so the slot-based machinery is unchanged (§5.1). The
> window stage is also **optimized** (cost-lowering only, never correctness — §5.2/§5.2a/§8): specs
> sharing an identical `PARTITION BY` + `ORDER BY` are partitioned and sorted **once**; a no-`EXCLUDE`
> aggregate **slides** its frame accumulator (an expanding frame folds each row once for every
> aggregate; a moving `count` un-folds the left edge) instead of re-folding each frame; and a
> **backward** window over the PK scan order with an outer `LIMIT` serves a **top-N** from the first
> `OFFSET+LIMIT` scan rows (§5.2a) instead of reading the whole table — the window analog of the
> streaming `LIMIT` short-circuit, matching PostgreSQL/SQLite on `sum(x) OVER (ORDER BY id ROWS …) …
> ORDER BY id LIMIT 100`. The remaining
> `0A000` items — `RANGE` offsets over a timestamp / date ordering key (the deferred D4 follow-on,
> §6/§11; a float key is now supported, the former D3) and a **correlated** window key (an
> enclosing-query column in a `PARTITION BY` / `ORDER BY` — §11) — are deferred follow-ons, not gaps.

A **window function** computes a value for **each row** from a *set* of related rows — its
**window frame** — without collapsing the rows the way an aggregate does. `row_number() OVER
(ORDER BY x)` numbers rows 1, 2, 3…; `sum(x) OVER (ORDER BY t)` is a running total; `rank()
OVER (PARTITION BY g ORDER BY x)` ranks within each group. This is the engine's first construct
that is **per-row *and* a fold over rows** at once — it neither stays per-row (an expression)
nor collapses to one row (an aggregate). It reuses the aggregate resolver's "fold → synthetic
row" machinery ([aggregates.md](aggregates.md) §9) and extends it with a new pipeline stage.

## 1. Role, scope, and staging

A window function is a `function_call` carrying an `OVER` clause
([grammar.md](grammar.md) §51, [grammar.ebnf](../grammar/grammar.ebnf) `over_clause`). The
surface lands in **six vertical slices** (CLAUDE.md §10/§11), each one commit across **all three
cores in lockstep** (Rust + Go + TS), spec-first, with corpus entries + a capability:

0. **S0 — `OVER` + the window stage + `row_number()`.** The "it's alive" milestone: the
   `OVER ([PARTITION BY cols] [ORDER BY …])` clause, the window operator (§5), and the single
   frame-independent function `row_number()`. `PARTITION BY` is narrowed to **columns** (the
   `GROUP BY`/`ORDER BY` narrowing); general expressions are a follow-on. Capability
   `query.window`.
1. **S1 — ranking.** `rank()`, `dense_rank()` (peer-aware, §4), `percent_rank()`, `cume_dist()`
   (→ `decimal`, §10), `ntile(n)` (→ `i64`, `22023` on `n ≤ 0`). All frame-independent.
   Capability `query.window_ranking`.
2. **S2 — offset (frame-independent).** `lag(expr [,offset [,default]])`, `lead(…)` — positional
   within the partition. Capability `query.window_offset`.
3. **S3 — aggregate windows (default frame).** The catalog aggregates `count`/`sum`/`min`/`max`/
   `avg` with an `OVER` clause, under the **implicit default frame only** (running aggregate),
   reusing the existing `Acc` kernels; plus `first_value()`. Explicit frame syntax is still
   `0A000`. Capability `query.window_aggregate`.
4. **S4 — explicit `ROWS` frames.** `ROWS BETWEEN frame_start AND frame_end` (physical row
   offsets, non-negative integer literals), generalizing the frame; `last_value()`,
   `nth_value(expr, n)` (genuinely frame-sensitive). `RANGE`/`GROUPS` and `EXCLUDE` parse but are
   `0A000` at resolve. Capability `query.window_frame`.
5. **S5 — named windows + sharing** *(follow-on)*. The `WINDOW w AS (…)` clause + `OVER w`
   reuse/extension, and the shared partition/sort pass (multiple windows, one sort — a
   cost-relevant optimization, so it carries a NoREC relation — `window_share` — and a benchmark —
   `window_shared_named`). The whole-clause rules (a duplicate name, validation of unreferenced
   entries, `OVER name` in a disallowed clause, named windows in the query `ORDER BY`) are §5.3.
   Capability `query.window_named`.
6. **S6 — explicit `RANGE`/`GROUPS` frames + value offsets.** `GROUPS BETWEEN …` (peer-group
   integer offsets, requires an `ORDER BY` → `42P20`); `RANGE BETWEEN …` with `UNBOUNDED`/`CURRENT
   ROW` bounds over any ordering (peer/edge based), and value-based `n PRECEDING`/`FOLLOWING`
   offsets over a **single** integer, decimal, or float ordering key (else `42P20`/`0A000`).
   `CURRENT ROW` spans the current peer group in both modes; a NULL ordering key frames only its
   NULL peers for offset/CURRENT bounds. `RANGE` offsets over a timestamp / date key stay `0A000`
   (the deferred D4 follow-on; a float key is supported, the former D3).
   Capability `query.window_frame_range`.
7. **S7 — frame `EXCLUDE`.** `EXCLUDE CURRENT ROW | GROUP | TIES | NO OTHERS` on any explicit frame:
   after the `[lo, hi)` frame is computed, drop the current row (`CURRENT ROW`), its whole peer
   group (`GROUP`), its peers but not itself (`TIES`), or nothing (`NO OTHERS`, the default). Only
   rows already in the frame are dropped; `first/last/nth_value` pick over the survivors; an
   empty-after-exclusion frame is `NULL` (count `0`). Capability `query.window_frame_exclude`.
8. **S8 — combined with `GROUP BY` / aggregates.** A window function in the SELECT list of a grouped
   (or whole-table aggregate) query: the window stage runs over the *grouped* rows (§2). A window
   function's **arguments** resolve against the grouped row, so a nested aggregate is legal
   (`sum(sum(x)) OVER ()`, `sum(count(*)) OVER ()`); its **`PARTITION BY`/`ORDER BY` column keys must
   be grouping columns** (`42803` otherwise). `HAVING` runs *before* the window stage (a window
   function there is `42P20`); a window function nested in an aggregate argument is `42803`.
   General-expression window keys (an aggregate/expression as a key, `ORDER BY sum(x)`) stay deferred
   (§11). Capability `query.window_grouped`.
9. **S9 — base-window-extending definitions.** A window definition may begin with the name of an
   earlier `WINDOW`-clause entry to **extend** it: `OVER (w ORDER BY …)` and `WINDOW w2 AS (w …)`.
   The extending definition inherits the base's `PARTITION BY` (and its `ORDER BY` if the base has
   one) and supplies its own frame; the rules (all `42P20`, in PostgreSQL's priority order
   PARTITION → ORDER → frame): the extender may not add a `PARTITION BY`, may add an `ORDER BY` only
   if the base has none, and the base must not carry a frame. A base that does not exist — including
   a self- or forward-reference within the `WINDOW` clause — is `42704`. Capability
   `query.window_base_extend`. (See §5 for the full merge contract.)
10. **S10 — collated window `ORDER BY`.** A window `ORDER BY` key honors a per-key `COLLATE` and a
   text column's **frozen implicit collation** (the same `sort_key` production and vendored collations
   as the query `ORDER BY`), ordering text by the collation's UCA sort key; `COLLATE "C"` and an
   uncollated key keep raw-byte / code-point order. The collation drives **both** the per-partition
   sort **and** peer determination — ranking peer groups, the running aggregate default frame, and
   `RANGE`/`GROUPS` frame peer groups (§3/§5) — so a collated window orders, ranks, and frames
   identically cross-core. Because the vendored collations are **deterministic** (collated-equality is
   byte-identity, [collation.md](collation.md) §7), collated peer groups coincide with byte-equal
   groups; only the order changes. `COLLATE` on a non-text key is `42804` (the query `ORDER BY` rule).
   Capability `query.window_collation`.
11. **S11 — general-expression `PARTITION BY` / `ORDER BY` keys.** A window key is a general
   expression, not just a column reference: `PARTITION BY a + b`, `ORDER BY a % 2`, and — in a grouped
   query — an aggregate *as* a key (`ORDER BY sum(x)`, `PARTITION BY g % 2` over a grouping column).
   The keys resolve against the grouped row **exactly as a projection does** (the tie to the GROUP BY
   expression-key): in a plain window query against the input row (`Forbidden`), in a grouped one
   against the grouped row (`Collect`, sharing the query's aggregate specs) — a bare grouping column
   or aggregate is valid, a **non-grouping column is `42803`**; an aggregate inside a window key makes
   the query a whole-table aggregate even with no `GROUP BY` (so `SELECT rank() OVER (ORDER BY sum(x))
   FROM t` is one group, rank 1). A **bare column / aggregate** key keeps its real row slot (so a
   column-only window is byte-identical to before); a **compound** key is materialized into a
   synthetic window-key column evaluated per row before the window stage (`WINDOW_KEY_BASE` placeholder
   → `input_width + k` after rebase), leaving the slot-based partition / sort / frame machinery
   unchanged (§5.1). The materialized key expression is metered like any expression (`operator_eval`
   per node) — new, deterministic, cross-core-identical work that exists only for an expression key.
   A key referencing an **enclosing-query column** (a correlated window) is `0A000` (§11). Capability
   `query.window_expr_keys`.

Locked scope decisions: **the within-partition order is always fully resolved** (§3,
deterministic — a divergence-adjacent strictness, §10); **`percent_rank`/`cume_dist` →
`f64`** (PG's `float8`, §4 — the in-contract correctly-rounded division); **`PARTITION BY` columns
only** in S0; **explicit `ROWS` frames in S4, `RANGE`/`GROUPS` + value offsets in S6** (S0–S3 use
the implicit default frame, §6).

## 2. Pipeline position — where the window stage runs

Window functions evaluate over the result of grouping and *before* the final presentation
clauses — the PostgreSQL order (CLAUDE.md §1):

```
scan → WHERE → GROUP BY / HAVING → ★ WINDOW ★ → DISTINCT → ORDER BY → LIMIT / OFFSET
```

Two consequences are load-bearing:

- **Window functions see post-aggregation rows** (S8). In a grouped query, a window function runs
  over the grouped synthetic rows, so its arguments resolve against `[group_keys…, agg_results…]` —
  an aggregate *inside* a window argument is legal (`sum(sum(x)) OVER ()`, `sum(count(*)) OVER ()`),
  and its `PARTITION BY`/`ORDER BY` **column** keys must be **grouping columns** (a non-grouping
  column anywhere in a window construct is `42803`). An aggregate or general expression *as* a window
  key (`rank() OVER (ORDER BY sum(x))`) is the deferred general-expression-key follow-on (§11). A
  window function may **not** appear in `WHERE`, a `JOIN ON`, `GROUP BY`, `HAVING`, or another window
  function's `PARTITION BY`/`ORDER BY`/frame bound (those run *before* the window stage) — that is
  `42P20` (§7), the windowing analog of the aggregate's `42803` ([aggregates.md](aggregates.md) §6);
  a window function nested in an *aggregate's* argument is `42803` (an aggregate cannot fold a window
  result, since the window stage runs after aggregation), and in a *window aggregate's* argument
  (`sum(row_number() OVER ()) OVER ()`) PostgreSQL's `42P20` "window function calls cannot be nested".
- **`DISTINCT`/`ORDER BY`/`LIMIT` see post-window rows**, so a query may `ORDER BY` or filter on
  a `row_number()` (via a wrapping subquery; a window function in the *same* query's `WHERE` is
  still `42P20` — push it down a level, exactly as PostgreSQL requires).

The window stage is a **blocking operator** (it must see every input row before emitting any),
like `ORDER BY` and the aggregate bucketer — so its partition + per-partition sort are
**unmetered** ([cost.md](cost.md) §3, §8 below). Under the spill follow-on it becomes a
spilling sort (the [spill.md](spill.md) external-merge `Sorter` is reusable). The window stage
adds **no on-disk format change** (`format_version` unchanged — all state is in-memory, the
temp-table precedent) and **no key encoding**.

**Exception — the windowed top-N** (§5.2, cost-lowering only). "Blocking" is the general case; when
a `LIMIT` is answerable from a *bounded prefix* of the partition, the stage does **not** read the
whole table. Concretely, when the window is **backward over the primary-key scan order** — no
`PARTITION BY`, a window `ORDER BY` the PK satisfies (so scan order = partition order), a frame that
never looks forward, and every function's value at scan position `k` depending only on rows at
positions `≤ k` — and the outer query is `pk_ordered` with a `LIMIT`, then the first `OFFSET+LIMIT`
scan rows determine the first `OFFSET+LIMIT` output rows exactly. The stage scans only that prefix,
folds the window over it, and stops (the window analog of the streaming-scan `LIMIT` short-circuit,
[cost.md](cost.md) §3). Rows are byte-identical to the full-table fold; only the metered cost drops,
identically across cores. See §5.2.

## 3. The window definition — partition, order, and resolved order

A `window_definition` is `[name] [PARTITION BY …] [ORDER BY …] [frame]`
([grammar.ebnf](../grammar/grammar.ebnf)). Its three parts:

- **`PARTITION BY`** splits the input into **partitions** that share a value on every partition
  key. Partitions are independent — a window function restarts at each partition boundary.
  Keys bucket by **value-canonical** form (so `1.5` and `1.50` partition together,
  [decimal.md](decimal.md) §5), `NULL` is its own partition (`NULL` partitions with `NULL`, not
  three-valued), and the partition list is **insertion-ordered, never a hash-map iteration** —
  the aggregate-grouping discipline (no §8 iteration-order leak). With no `PARTITION BY` the
  whole (post-group) result is one partition.
- **`ORDER BY`** orders rows *within* each partition. It is the same `sort_key` production as the
  query `ORDER BY` (per-key `ASC`/`DESC`, `NULLS FIRST|LAST`, `COLLATE`), narrowed in S0 to
  columns. A `COLLATE` and a text column's frozen implicit collation are **honored** (S10): text
  orders by the collation's UCA sort key, both in the sort and in peer determination (§5.2);
  `COLLATE "C"` / an uncollated key keep raw-byte order, and `COLLATE` on a non-text key is `42804`.
- **The frame** (§6) — deferred to S4; S0–S3 use the implicit default.

**The resolved within-partition order (the determinism rule).** A window function's per-row
value can depend on row sequence (`row_number`, `lag`, frame position), so the sequence must be
**fully determined**. jed defines the effective within-partition order as **the window `ORDER
BY` keys, then the primary key** (the same stable PK tie-break the query `ORDER BY` uses,
[order_by.test](../conformance/suites/query/order_by.test)). Absent a window `ORDER BY`, the
order is **primary-key (storage scan) order**. So `row_number() OVER ()` is deterministic and
byte-identical cross-core. PostgreSQL leaves this *unspecified*; jed pins it — a deliberate
strictness consistent with the §8 "no iteration-order leak" rule and the value-canonical grouping
of aggregates (§10, ledger D1).

**Peer rows vs. sequence (the one subtle point).** Two rows are **peers** when they are equal on
the window `ORDER BY` keys **only** — the PK tie-break orders peers into a sequence but does
**not** split a peer group. The distinction matters:

- `row_number()` uses the **sequence** (PK-tie-broken): every row gets a distinct number, peers
  ordered by PK.
- `rank()`/`dense_rank()`/`percent_rank()`/`cume_dist()` use **peers**: peers share a rank.
- `RANGE`/`GROUPS` frames (§6) treat peers as one unit; `ROWS` frames use the sequence.

With no window `ORDER BY` every row is a single peer group, so `rank()` = `1` for all rows, and a
`RANGE` default frame spans the whole partition.

## 4. The window-function contract

Each function's result type, frame sensitivity, and NULL behavior, as data in the `[[window]]`
catalog array (S0+) and reused `[[aggregate]]` rows (S3):

| Function | Args | Result | Frame? | Needs order? | NULL / empty | Slice |
|---|---|---|---|---|---|---|
| `row_number()` | — | `i64` | no | no | never | S0 |
| `rank()` | — | `i64` | no | no | never | S1 |
| `dense_rank()` | — | `i64` | no | no | never | S1 |
| `percent_rank()` | — | `f64` | no | no | never | S1 |
| `cume_dist()` | — | `f64` | no | no | never | S1 |
| `ntile(n)` | `n int` | `i64` | no | no | never (`n ≤ 0` → `22014`†) | S1 |
| `lag(e [,off [,def]])` | any | input type | no | no | NULL if offset leaves partition (no default) | S2 |
| `lead(e [,off [,def]])` | any | input type | no | no | NULL if offset leaves partition (no default) | S2 |
| `count`/`sum`/`min`/`max`/`avg … OVER` | (aggregate) | (aggregate widening) | **yes** | no | aggregate rule over the frame | S3 |
| `first_value(e)` | any | input type | **yes** | no | NULL if frame empty | S3 |
| `last_value(e)` | any | input type | **yes** | no | NULL if frame empty | S4 |
| `nth_value(e, n)` | any, int | input type | **yes** | no | NULL if frame has `< n` rows (`n < 1` → `22016`) | S4 |

A **host window function** (a host's registration or a `CREATE FUNCTION … WINDOW` definition,
[extensibility.md](extensibility.md) §4.2.10) declares its arguments, result and frame sensitivity;
its kernel computes each row's value through a window accessor (positions, argument values at other
rows, peer groups, the frame), runs as one more plan of the window operator (§5.2), and is never
top-N eligible (§5.2a). None needs an order: as for the built-ins, a partition without `ORDER BY` is
one peer group.

† `ntile(0)`/`ntile(-1)` raise **`22023`** (`invalid_parameter_value`) — PG's
`invalid_argument_for_ntile`; jed reuses the existing `22023` (no message match, [conformance.md](conformance.md) §2).

**Result-type notes.**

- **Ranking counters** (`row_number`/`rank`/`dense_rank`/`ntile`) → `i64`, exact, matching PG's
  `bigint`/`int4` (jed widens `ntile` to `i64` — its own integer narrowing rule).
- **`percent_rank`/`cume_dist` → `f64`** (PG's `float8`). They are ratios —
  `percent_rank = (rank − 1) / (N − 1)` (`0` when `N = 1`, per PG: a lone row has `percent_rank`
  `0`), `cume_dist = (# rows ≤ current peer) / N` — computed as **one IEEE correctly-rounded `f64`
  division**. The numerator and denominator are small partition counts that convert *exactly* to
  binary64 (≤ 2^53), and binary64 `/` is IEEE-mandated correctly-rounded, so the result is
  **bit-identical across cores and to PostgreSQL** — the in-contract float kernel
  ([float.md](float.md) §5), no exemption and no oracle override. (This formerly returned `decimal`
  via the exact division — divergence D2 — kept solely to keep binary floats out of the value path;
  with the `f64` type landed, returning `float8` removes the divergence at no determinism cost.)
- **Value functions** (`lag`/`lead`/`first_value`/`last_value`/`nth_value`) → **the value
  expression's type** (the `same_as_input` reserved id, [functions.md](functions.md) §8). `lag`'s
  `default` argument, if present, must be assignable to that type (`42804` otherwise — stricter
  than PG, which promotes `lag(i32_col, 1, 1.5)` to `numeric`; recorded in §6).
- **Aggregate windows** inherit every aggregate widening *and divergence* unchanged: `SUM(i16|i32)`
  → `i64`, `SUM(i64)` → `decimal`, `AVG` → `decimal`, the order-independent canonical float fold
  for `SUM(float) OVER` ([float.md](float.md) §7), and the empty-frame → `NULL` rule
  ([aggregates.md](aggregates.md) §2).

## 5. The executor stage — resolver split + the window operator

### 5.1 Resolver split (a `WindowCtx`, layered after `AggCtx`)

The model generalizes `AggCtx::Collect { group_keys, specs }` and its synthetic row
`[group_keys…, agg_results…]` ([aggregates.md](aggregates.md) §9). The window pass runs **after**
the aggregate pass and **extends** the synthetic row:

```
synthetic row  =  [ group_keys… , agg_results… , window_results… ]
                  └────────── post-GROUP-BY ─────┘└── post-WINDOW ──┘
```

- A `WindowCtx::Collect { specs }` collects each `FuncCall` carrying an `OVER` clause into a
  `WindowSpec` and resolves the call to a **synthetic slot** at
  `group_keys.len() + agg_specs.len() + window_index`. The projection then evaluates positionally
  with the *existing* expression evaluator — **no new expression node** (the exact aggregate
  trick).
- A `WindowSpec` carries: the `WindowPlan` (an enum paralleling `AggPlan` —
  `RowNumber`/`Rank`/`DenseRank`/`PercentRank`/`CumeDist`/`Ntile`/`Lag`/`Lead`/`Agg(AggPlan)`/
  `FirstValue`/`LastValue`/`NthValue`), the resolved `partition_keys`, the resolved `order_keys`
  (with the PK tie-break appended, §3), the resolved frame (§6), and the resolved argument
  `RExpr`s.
- **Argument *and key* resolution scope** (S8 / S11). A window function's arguments **and its
  `PARTITION BY` / `ORDER BY` keys** resolve in the *same* sub-context: against the raw scan row
  (`Forbidden`) in a non-grouped query, or against the grouped synthetic row `[group_keys…,
  agg_results…]` (`Collect`, sharing the query's agg specs) in a grouped one. So an aggregate nested in
  an argument collects (`sum(sum(x)) OVER ()`), a bare non-grouping column is `42803`, and — S11 — a
  **key is a general expression** resolved the same way: `PARTITION BY a + b`, `ORDER BY a % 2`, and an
  aggregate *as* a key (`ORDER BY sum(x)`, collected like any aggregate → its agg slot). A window
  function in `WHERE`/`HAVING`/`GROUP BY`/another window's key, or nested in another window function,
  is `42P20`; a window function nested in an *aggregate's* argument is `42803`; a key referencing an
  enclosing-query column (a correlated window) is `0A000`.
- **Window-key materialization** (S11). Each resolved key is mapped to a window-stage slot: a **bare
  column / aggregate** (an `RExpr::Column`) keeps its real row slot — so a column-keyed window is
  byte-identical to before, no extra column, no extra cost; a **compound** key (`a + b`, `a % 2`,
  `sum(x) + 1`) is collected into a query-global `window_keys` list at a `WINDOW_KEY_BASE`
  placeholder slot. Before the window stage each row evaluates the `window_keys` and **appends** the
  values, so a materialized key reads slot `input_width + k` and the slot-based partition / sort /
  frame machinery is unchanged; the key evaluation is metered like any expression (`operator_eval` per
  node). The synthetic row therefore grows to `[group_keys… , agg_results… , window_keys… ,
  window_results…]`.
- Because neither the materialized-key count nor (in a grouped query) the final aggregate count is
  known until resolution finishes, both a window result and a materialized window key are resolved to
  a **placeholder slot** (`WINDOW_RESULT_BASE + w` / `WINDOW_KEY_BASE + k`) and rebased once the row
  layout is final — results to `input_width + window_keys.len() + w`, keys to `input_width + k`. With
  no compound keys `window_keys` is empty and a result lands at `input_width + w`, exactly as before.

### 5.2 The window operator

A blocking stage between projection/aggregation and `DISTINCT`/`ORDER BY`:

1. **Materialize** the input rows (post-WHERE/GROUP-BY/HAVING) into a buffer — the stage is
   blocking by nature; under the spill follow-on it becomes a spilling sort
   ([spill.md](spill.md)). Then **materialize the compound window keys** (S11): for each buffered row,
   evaluate every `window_keys` expression and append the values, so a materialized key reads slot
   `input_width + k`. Empty (a no-op) for a column-only window.
2. For each **distinct window definition** (`partition_keys` + `order_keys` + frame): **partition**
   the buffer (value-canonical keys, an insertion-ordered partition list — §3), and **sort** each
   partition by `order_keys` with the PK tie-break. **Specs that share an identical `partition_keys`
   + `order_keys` are partitioned and sorted ONCE** (`group_window_specs` — the shared partition/sort
   pass), and each then computes its own results over the shared sorted partitions; the partition
   probes and sort comparisons are the expensive, **unmetered** step (§8), and each row's keys are
   charged once per group, so sharing them lowers wall-clock and the key charge without changing the
   rows (`group_window_specs` groups only identical definitions — PostgreSQL's
   prefix-compatible sharing is declined, §11).
   When an `order_key` is **collated** (S10), the spec's collated UCA sort-key bytes are decorated
   **once per row up front** (the query `ORDER BY`'s decorate-sort pattern; an unmapped code point is
   `0A000` at that deterministic per-row point), and one collation-aware comparator drives the sort
   **and** every peer determination below — ranking peer groups, the running aggregate default frame,
   and `RANGE`/`GROUPS` frame peer groups — so the collation never diverges between ordering and
   peering. Building a row's collated key charges `collate` per code point, once per group (§8).
3. For each spec, walk each partition in resolved order and write the per-row result into the
   spec's synthetic slot:
   - **`RowNumber`** → 1-based sequence position.
   - **`Rank`** → 1 + (# rows in earlier peer groups); **`DenseRank`** → 1 + (# earlier peer
     groups). Peers per §3 (`order_keys` equality only).
   - **`PercentRank`/`CumeDist`** → the `f64` ratios (§4, the in-contract correctly-rounded
     division); `Ntile(n)` → the bucket index by the PG distribution rule (larger buckets first).
   - **`Lag`/`Lead`** → the value-expression of the row `offset` positions back/forward in the
     partition sequence, else the `default` (or `NULL`). The offset and the default are evaluated
     **for each current row**, over that row (`lag(v, n)` with a column `n`); a NULL offset gives NULL,
     not the default. The default is evaluated only when it is used.
   - **`Agg(plan)`** → reuse the existing `Acc` ([executor.rs `Acc`]) folded over the row's
     **frame** (§6) rather than the whole group. S3: the implicit default frame; S4+ the explicit
     frame. For a no-`EXCLUDE` explicit frame the accumulator is **carried** across rows (the
     sliding-window optimization, §6/§8) — an expanding frame folds each row once, a moving
     `count`/`count(*)` additionally un-folds the left edge (`Acc::unfold`) — instead of re-folding
     each frame; a moving `sum`/`avg`/`min`/`max`/float and any `EXCLUDE` frame re-fold from scratch.
   - **`FirstValue`/`LastValue`/`NthValue`** → the value-expression of the first/last/nth row of
     the **frame**. `NthValue`'s `n` is evaluated for each current row: NULL gives NULL, and `n <= 0` is
     `22016` for that row. The row is found by position, not by walking the frame, so a large or per-row `n`
     does no unmetered work. A bare `$N` offset, `n` or `ntile` argument is an integer. `Ntile`'s argument alone is read once per partition, from its first row.
4. The per-spec **finalize** (the `percent_rank`/`cume_dist`/`avg` division, the `Acc` finalize)
   is **unmetered**, like `AVG`'s division today.

A resident executor may keep a window result in a private column indexed by
input position. The input order remains available for projection and for ties.
For an unpartitioned window, an identical final order can reuse the complete
sorted position vector. Match slots, direction, NULL placement, collation and
tie order. Charge the keys at both logical stages and compute all window results
before slicing the final output. This reuse has no effect on prefix eligibility.

When the planner proves primary-key order for the final `ORDER BY`
([planner.md §4](planner.md)), the full window stage needs no final sort.
Partition ordering assigns results to the original input positions. Keep
the forward storage order for an ascending PK prefix. For a descending
order covering the full unique PK, reverse the completed rows **after**
evaluating all windows so input order still breaks window ties. Plain
`DISTINCT` keeps the first occurrence in this order before `OFFSET` and
`LIMIT`. This applies equally to resident and spooled rows. Charge the
window keys as usual and omit all final sort work. Only §5.2a permits
reading a prefix, which already arrives in the requested direction.

### 5.2a The windowed top-N (a `LIMIT` short-circuit)

The stage above materializes the whole partition. When the query has a `LIMIT` and the window is
**backward over the primary-key scan order**, that is wasteful: the first `OFFSET+LIMIT` output rows
depend only on the first `OFFSET+LIMIT` scan rows, so reading the rest is pure overhead. PostgreSQL
and SQLite pipeline this — a `sum(x) OVER (ORDER BY id ROWS …) … ORDER BY id LIMIT 100` over a
million-row table touches ~100 rows, not a million. jed matches them with a **top-N short-circuit**
(`exec_window_top_n`), the window analog of the streaming-scan `LIMIT` short-circuit ([cost.md](cost.md)
§3).

**Eligibility** (`window_top_n_eligible`, all required): a single base-table full/PK-bounded scan (no
join / SRF / CTE / derived, no index/GIN/GiST bound — those read the full admitted set), a plain
(non-grouped) window (`has_window && !is_agg`), **not** `DISTINCT`, a `LIMIT`, an outer `ORDER BY` the
PK scan already satisfies (`pk_ordered` — so the scan order **is** the output order and no post-window
sort reorders rows), no compound (materialized) window key and no general-expression outer `ORDER BY`
(both append synthetic columns), and **every** window spec **prefix-safe**
(`window_spec_prefix_safe`): no `PARTITION BY` (the whole scan is one partition, so scan order =
partition order); a window `ORDER BY` the PK satisfies in the same direction as the `pk_ordered` scan
(so the window's "preceding" is the scan's preceding — the per-partition sort is a no-op); and a
**backward** plan —

- `row_number` / `rank` / `dense_rank` (position or earlier-peer count) → always backward;
- `lag` → backward **iff** its offset is absent, a NULL literal or a non-negative integer literal: a
  negative offset looks forward, and any other expression might;
- an aggregate / `first_value` / `last_value` / `nth_value` → backward **iff** its frame never looks
  forward: the frame **end** is `UNBOUNDED PRECEDING` / `PRECEDING` / `CURRENT ROW`, and a
  `RANGE`/`GROUPS` `CURRENT ROW` end (which spans the current **peer group**, so it pulls in later rows
  when the ordering key is not unique) is admitted only when the window `ORDER BY` covers the **full
  (unique) PK** — a `ROWS` `CURRENT ROW` end is the physical row, always safe; the default frame
  (`RANGE UNBOUNDED PRECEDING TO CURRENT ROW`) is safe under the same uniqueness condition;
- `percent_rank` / `cume_dist` / `ntile` (need the **total** partition size N) and `lead` (looks
  **forward**) → **never** eligible; such a query falls through to the whole-table stage above.

**Execution.** Stream the PK scan (respecting `pk_reverse`), apply `WHERE`, and collect survivors into
a buffer until it holds `OFFSET+LIMIT` of them — then stop (a genuine early-out). Run the ordinary
window stage (§5.2) over that prefix, and — since the buffer is already in the outer `ORDER BY` order —
emit the `OFFSET..OFFSET+LIMIT` slice with **no sort**. The result is **byte-identical** to the eager
whole-table path (each emitted row's window value was computed from exactly the rows it depends on);
only the accrued cost is lower (§8): `storage_row_read`, the `WHERE`/window-argument `operator_eval`s,
`window_result`, and `window_frame_step` are charged over the prefix, not the whole table — the same
deliberate, cross-core-identical short-circuit the streaming `LIMIT` scan already makes. `page_read`
stays the full bound block up front (only per-row work short-circuits, like the streaming scan).

### 5.3 Named windows and base-window extension (S5 / S9)

The `WINDOW name AS ( … )` clause names reusable window definitions; an `OVER name` reference reuses
one (S5), and a definition may **extend** an earlier one by naming it as a leading **base** (S9).
Both are handled **before resolution**, by rewriting the AST into all-inline definitions — the
window operator (§5.2) never sees a name or a base. Two passes, in this order:

1. **Resolve the `WINDOW` clause** (`resolve_window_clause`). Each entry is processed left-to-right;
   an entry that names a base extends an **already-resolved earlier** entry. Every entry is resolved,
   **even one no `OVER` references** — matching PostgreSQL's whole-clause check. The output is a list
   of inline definitions (no remaining base).
2. **Desugar the select-list references** (`desugar_named_windows`) against that resolved list: a
   pure `OVER name` copies the named definition **whole, frame included** (no merge rules); an inline
   `OVER (base … )` is **merged** onto its named base.

**The merge contract** (`extend_window`, PostgreSQL `transformWindowDefinitions`). An extending
definition inherits the base's `PARTITION BY`, and the base's `ORDER BY` when the base has one, and
supplies its **own** frame. The three rules fire in PostgreSQL's priority order and all raise
`42P20` (`windowing_error`):

| # | Condition | Error |
|---|---|---|
| 1 | the extender adds a `PARTITION BY` (even one identical to the base's) | `cannot override PARTITION BY clause of window "<b>"` |
| 2 | the base has an `ORDER BY` **and** the extender adds one | `cannot override ORDER BY clause of window "<b>"` |
| 3 | the base carries a frame (even for a bare `OVER (b)`) | `cannot copy window "<b>" because it has a frame clause` |

A base that does not exist — including a **self- or forward-reference** within the `WINDOW` clause,
since the base must be an *earlier* entry — is `42704` (`undefined_object`), the same code as a
missing `OVER name`. The crucial distinction: the merge rules apply only to the **parenthesized
extend** form (`OVER (b … )` / `WINDOW w AS (b … )`). A bare **`OVER b`** is a pure reference that
copies `b` whole, so a framed `b` is fine via `OVER b` but `42P20` via `OVER (b)` — oracle-verified.

**The whole-clause rules** (PostgreSQL `transformWindowDefinitions` / `transformWindowFuncCall`,
oracle-verified in `window/named_rules.test`):

- **A name defined twice** in one `WINDOW` clause is `42P20` (`window "w" is already defined`),
  checked before that entry's base lookup.
- **Names are identifiers scoped to one query level.** An unquoted name folds to lower case like any
  identifier; a quoted one keeps its case. A subquery cannot see its enclosing query's `WINDOW`
  clause, so an `OVER w` there that its own clause does not define is `42704`.
- **Every entry is validated, referenced or not** (`validate_window_clause`). After the select list
  resolves, each resolved entry's `PARTITION BY`/`ORDER BY` keys and frame are resolved exactly as a
  referenced window's are — under the query's grouped context when it groups, else with aggregates
  forbidden — and the result is discarded (any aggregate it collected is truncated away), so the check
  changes no plan, row, or cost. An unknown column is `42703`, a window function inside a key `42P20`,
  a non-grouping column in a grouped query `42803`, `COLLATE` on a non-text key `42804`. A negative
  frame offset (`22013`) is the one exception: PostgreSQL checks it only when an active window runs,
  so an unreferenced entry carrying one is accepted. An aggregate in any entry's keys makes the query
  an aggregate query (`windows_have_aggregate`), as in PostgreSQL: `SELECT 1 FROM t WINDOW w AS (ORDER
  BY sum(v))` returns one row, and a bare non-grouped column beside it is `42803`.
- **`OVER name` outside the select list and query `ORDER BY`** — in `WHERE`, `HAVING`, `GROUP BY`, or
  a `JOIN ON` — is `42P20`, the same context error an inline `OVER` gets (PostgreSQL checks the context
  before it looks the name up). The desugar pass rewrites the select list **and the query `ORDER BY`**
  keys, so `ORDER BY row_number() OVER w` and `ORDER BY sum(v) OVER (w ORDER BY id)` work, and an
  ordinal or alias naming a named-window item resolves through the desugared item.

**Divergence D5 — an unreferenced entry's keys are not evaluated.** PostgreSQL adds every `WINDOW`
entry's keys to the target list as hidden columns and evaluates them for each row even when no
function uses the window, so `SELECT id FROM t WINDOW w AS (ORDER BY 1/(v-10))` raises `22012` on a
row with `v = 10`. jed validates such an entry but never evaluates it, so the query succeeds. Matching
PostgreSQL would mean computing and charging cost for values nothing reads; no corpus entry exercises
the difference.

## 6. Frames

A frame restricts the rows a frame-sensitive function (the aggregates, `first/last/nth_value`)
folds over, *per current row*. The frame is `{ROWS | RANGE | GROUPS} frame_extent
[frame_exclusion]` ([grammar.ebnf](../grammar/grammar.ebnf) `frame_clause`).

- **The default frame** (S3+, the only frame in S0–S3). With a window `ORDER BY`:
  `RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW` — every row from the partition start
  through the current row's peer group (a **running** aggregate). With no `ORDER BY`:
  the **whole partition** (`ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING`). This is
  PG's default and what makes `sum(x) OVER (ORDER BY t)` a running total but `sum(x) OVER ()` a
  partition total.
- **`ROWS`** — physical row offsets in the partition sequence (`ROWS BETWEEN 2 PRECEDING AND
  CURRENT ROW` is a 3-row sliding window).
- **`RANGE`** — logical offsets on the *single* `ORDER BY` key value (`RANGE BETWEEN 5
  PRECEDING AND 5 FOLLOWING`). `CURRENT ROW` in `RANGE` means the current row's **peer group**;
  with only `UNBOUNDED`/`CURRENT ROW` bounds (no value offset) it is peer/edge based and works over
  **any** number of `ORDER BY` keys (or none → one peer group). A value offset (`n PRECEDING`/
  `FOLLOWING`) frames the rows whose key is within `n` of the current key and requires **exactly
  one** `ORDER BY` key (else `42P20`) of an **integer** (integer offset), **decimal** (integer/
  decimal offset), or **float** (integer/decimal offset converted to `f64`) type; an integer key
  with a decimal offset, a timestamp/date key (deferred D4), or any other type is **`0A000`**. Over
  a **float** key the bound `key ± offset` and the comparison are computed in `f64` (PG's
  `in_range_float*_float8` — the offset is `float8` for both an `f32` and an `f64` key, the `f32`
  widening to `f64`) via the in-contract correctly-rounded kernel ([float.md](float.md) §5) and the
  PG float total order, so it is bit-identical cross-core and to PG; the total order gives PG's
  `in_range` NaN/±Infinity rule for free (a NaN current key → a NaN bound, NaN sorts after every
  non-NaN). A **NULL** current key frames only its NULL peers for offset/`CURRENT ROW` bounds, while
  `UNBOUNDED` bounds still reach the partition edge (matching PG). For a **non-NULL** current key a
  NULL row never satisfies the value test; its position is fixed by **NULL placement** instead,
  exactly as PG's `update_frameheadpos`/`update_frametailpos` (nodeWindowAgg.c): with `NULLS LAST`
  (the `ASC` default) the trailing NULLs sort *after* every bound — a start bound that overshoots
  every non-NULL key stops **at the first NULL row**, not the partition end, so an `UNBOUNDED
  FOLLOWING` end then still frames the NULLs while an offset end never reaches them; with `NULLS
  FIRST` (the `DESC` default) the leading NULLs sort *before* every bound — an `UNBOUNDED PRECEDING`
  start includes them under any offset end, and an offset start skips them
  (`window/frame_range_nulls.test`, oracle-checked). Integer bound arithmetic is exact
  (i128 / bigint, so it never
  overflows — matching PG's saturating frame edge).
- **`GROUPS`** — peer-group offsets (`GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW`). A bound `g
  PRECEDING`/`FOLLOWING` lands on the `cg ∓ g`-th peer group's start/end. `GROUPS` requires an
  `ORDER BY` (else `42P20`).
- **`EXCLUDE CURRENT ROW | GROUP | TIES | NO OTHERS`** — frame exclusion (S7). Computed *after*
  `[lo, hi)`: it drops the current row, its whole peer group, its peers but not itself, or nothing
  (the default). It removes only rows already inside the frame, so `EXCLUDE CURRENT ROW` on a frame
  the current row is not part of is a no-op. `first/last/nth_value` pick over the survivors;
  an empty-after-exclusion frame is `NULL` (count `0`). The metered `window_frame_step` is charged
  only for surviving folded rows. Works with every frame mode and the default (`None`) frame is
  always `NO OTHERS` (no clause ⇒ no exclusion).

S4 shipped explicit `ROWS BETWEEN frame_start AND frame_end`; **S6** added `RANGE`/`GROUPS` and
value-based `RANGE` offsets (integer/decimal keys); **S7** added `EXCLUDE`; a later slice added
**float**-keyed `RANGE` offsets (the former D3). `RANGE` offsets over a timestamp / date key stay
`0A000` (the deferred D4 follow-on). A frame bound that contains a window function, an aggregate, a
column reference, or a negative offset is rejected (`42P20`/`42803`/`0A000`/`22013` as appropriate,
matching PG); a malformed `EXCLUDE` is `42601`.

**Frame-extent errors (`42P20`, PG's parse-time checks, in PG's order and with PG's messages).** A
reversed or impossible extent is rejected before any bound offset is validated and in every mode,
so it precedes the mode checks above and the `22013`/`0A000` offset checks
(`window/frame_invalid.test`):

| Extent | Message |
|---|---|
| start `UNBOUNDED FOLLOWING` | `frame start cannot be UNBOUNDED FOLLOWING` |
| end `UNBOUNDED PRECEDING` | `frame end cannot be UNBOUNDED PRECEDING` |
| start `CURRENT ROW`, end `n PRECEDING` | `frame starting from current row cannot have preceding rows` |
| start `n FOLLOWING`, end `n PRECEDING` or `CURRENT ROW` (`BETWEEN` form) | `frame starting from following row cannot have preceding rows` |
| single-bound `n FOLLOWING` (its end defaults to `CURRENT ROW`) | `frame starting from following row cannot end with current row` |

A merely *empty* extent (`1 FOLLOWING AND 0 FOLLOWING`, `3 PRECEDING AND 2 PRECEDING`) is legal and
yields the empty-frame result, as in PG. Two deliberately **stricter** jed rules, recorded here
(not divergences in results, only in what is accepted): a `ROWS`/`GROUPS` offset must be a
non-negative **integer literal** — PG casts a non-integer offset (`ROWS BETWEEN 1.5 PRECEDING …` →
`2`), jed raises `0A000`; and `lag`/`lead`'s `default` must be assignable to the value type — PG
promotes the pair to a common type (`lag(i32_col, 1, 1.5)` → `numeric`), jed raises `42804` (§4).

Frame evaluation **slides** for a no-`EXCLUDE` aggregate (§5.2/§8): the sorted partition makes the
frame bounds `[lo, hi)` monotonic non-decreasing, so the accumulator is carried across rows — an
**expanding** frame (start `UNBOUNDED PRECEDING`) folds each row once (every aggregate, byte-identical
because the fold order is the sorted-prefix order the naive path uses), a **moving** frame additionally
un-folds the left edge for the invertible `count`/`count(*)`; a moving `sum`/`avg`/`min`/`max`/float
re-folds from scratch when `lo` advances (the naive O(partition²) — decimal scale, the
intermediate-overflow trap order, and float non-associativity make them unsafe to invert), as does
any frame with `EXCLUDE`. The cost meter (§8) still bounds the work so an untrusted running-window
query aborts on `max_cost`.

## 7. Where a window function may not appear (`42P20`)

A window function runs in the dedicated window stage (§2), so it is rejected anywhere that runs
before it or per input row — PostgreSQL's SQLSTATE `42P20` (`windowing_error`):

- **`WHERE`, a `JOIN ON`, `GROUP BY`, `HAVING`, a `CHECK`/`DEFAULT`** — these run before (or
  without) the window stage.
- **Nested in another window function**, or in another window's `PARTITION BY`/`ORDER BY`/frame
  bound.
- **A window-only function used without `OVER`** — `row_number()` with no `OVER` is **`42809`**
  (`wrong_object_type`, "window function row_number requires an OVER clause" — PG's code here,
  oracle-verified, *not* the `42P20` PG uses for a window function in WHERE/HAVING); an *aggregate*
  without `OVER` is simply an ordinary aggregate. Lookup comes first. A call with no matching
  arity (`lag()`, `ntile()`, `first_value()`, `row_number(1)`) gives `42883`. A hypothetical-set
  name such as `rank(1)` without `WITHIN GROUP` gives `42809`.
- **`OVER w` naming a non-window** (a `WINDOW` name that doesn't exist) — `42704`.
- **`OVER` on a scalar function** — `42809` for a matching call (`lower('a') OVER ()`),
  `42883` for no such overload (`lower() OVER ()`).

Matching is on the **code**, not the message ([conformance.md](conformance.md) §2), so one code
covers every site with site-specific message detail. (The aggregate analog is `42803`,
[aggregates.md](aggregates.md) §6.)

## 8. Cost accrual (the cross-core contract — [cost.md](cost.md) §3)

Two new units, plus the per-row key charge every sort and hash table takes ([cost.md](cost.md) §3 "`sort_key` / `hash_key`"). The
partition probes and the per-partition sort's comparisons are **unmetered** (the `ORDER BY`/`GROUP BY`
precedent):

- **`window_result`** (weight 1) — once per `(input row × window function)` result materialized
  into the synthetic row; the window-stage analog of `aggregate_accumulate`.
- **`window_frame_step`** (weight 1) — once per frame row folded **or un-folded** in a
  frame-sensitive function's accumulator. The **sliding-window optimization** (§5.2/§6) lowers it:
  a no-`EXCLUDE` aggregate carries one accumulator across the sorted partition, charging one step
  per row **entering** the frame on the right (`fold`) plus, for the invertible `count`/`count(*)`,
  one per row **leaving** on the left (`unfold`) — so an expanding frame is O(n) (each row folded
  once) and a moving `count` is O(n) (each row folded + un-folded once). A host or SQL aggregate
  with a moving implementation (extensibility.md §4.2.3 *Moving frames*) slides as `count` does,
  un-folding with its inverse, plus a refold of the frame when the inverse returns NULL. A moving
  `sum`/`avg`/`min`/`max`/float (re-fold from scratch when `lo` advances) and any frame with
  `EXCLUDE` keep the naive per-row re-fold (O(partition²) worst case). The optimization only
  **lowers** this count — and the operand's `operator_eval`, since each folded row's operand is
  evaluated once and cached — never raising either and never changing the result. Charged at the
  identical per-fold/un-fold point in every core, so the count stays cross-core identical (§8/§13)
  and a `max_cost` ceiling still aborts an untrusted running-window query deterministically (`54P01`).
- **`FILTER`** on a window aggregate changes which fold runs and how often the filter is
  evaluated: with a frame clause it forces the naive per-row re-fold ([aggregates.md](aggregates.md)
  §20, a pin marked artifact).
- **Reused unchanged**: `storage_row_read` per scanned input row; the window arguments' `operator_eval`s
  per input row; `row_produced` per emitted row; the projection's `operator_eval`s per emitted row.
- **Window-key materialization** (S11, §5.1): a **compound** `PARTITION BY`/`ORDER BY` key
  (`a + b`, `a % 2`) is evaluated once per input row and charges `operator_eval` per node, like any
  expression — so an expression key adds metered work that a bare-column key does not. Deterministic
  and cross-core identical (the same `RExpr` evaluated the same way in every core); a bare-column key
  materializes nothing and is byte-identical to before.
- **Per-row keys** (`resource.key_metering`): once per shared
  partition/sort group, every input row charges `hash_key` × the payload of its partition keys, then
  `sort_key` × the payload of its order keys (`collate` per code point for a collated one), in input
  order. Fixed-width keys measure 0, so the counts below are unchanged for them.
- **Unmetered**: the partition table's probes, the per-partition sort's comparisons, and each spec's
  finalize (the ratio/`avg` division) — like the `ORDER BY` sort's comparisons and the `DISTINCT`
  probes.

So a `row_number()`-only query over `N` rows accrues `N` (`storage_row_read`) `+ N`
(`window_result`) `+ N` (`row_produced`) `+ page_read` — pinned in the corpus with the `# cost:`
directive. A `sum(x) OVER (ORDER BY t)` running total over `N` rows adds the frame fold:
`N` (`window_result`) `+ Σ frame sizes` (`window_frame_step`) — for the running default frame,
`1 + 2 + … + N` per partition.

**The windowed top-N (§5.2a) lowers all of the per-row units** — for an eligible query with `LIMIT
L` / `OFFSET O`, `N` above becomes `min(N, O+L)` (the survivor-prefix count): `storage_row_read`, the
`WHERE`/argument `operator_eval`s, `window_result`, and `window_frame_step` are charged over the
prefix, not the whole table, and `row_produced` + projection over the emitted `L` rows are unchanged.
`page_read` stays the full bound block (only per-row work short-circuits). This is a **deliberate,
cross-core-identical** cost change (every core caps at the same `O+L`), exactly like the streaming
`LIMIT` short-circuit — pinned in `window/topn.test`. It only **lowers** the count and never changes
a row.

## 9. Determinism (CLAUDE.md §8/§10)

- **Fully resolved order** (§3): the within-partition sequence is `order_keys` then PK, always
  total, so every window value is byte-identical cross-core even with no window `ORDER BY`
  (ledger D1).
- **Insertion-ordered partitions**: no hash-map iteration order leaks into which rows partition
  together or the per-partition results — every core iterates an explicit insertion-ordered list
  (the aggregate-grouping discipline). Emission order with no query `ORDER BY` stays unspecified
  (the corpus compares `rowsort` or adds an `ORDER BY`); the *values* are deterministic.
- **The `f64` ratios** (`percent_rank`/`cume_dist`) are one IEEE correctly-rounded division of
  small exactly-representable integer counts ([float.md](float.md) §5), so the value is
  bit-identical across cores and to PostgreSQL — in-contract, no exemption, and so is its text
  ([float.md](float.md) §9).
- **Aggregate-window reuse** inherits the aggregate determinism contract unchanged (the
  order-independent float fold, the widening overflow boundaries).

## 10. Divergence ledger (CLAUDE.md §1/§8 — recorded, oracle-overridden)

Deliberate divergences from PostgreSQL, each registered in
[../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml):

- **D1 — within-partition order is pinned, not unspecified.** Absent a window `ORDER BY`, jed
  orders a partition by primary-key/scan order (§3); PG leaves it unspecified. jed is deliberately
  stricter on determinism (the §8 no-iteration-leak rule). Observable only for functions sensitive
  to peer/row sequence with no `ORDER BY` (e.g. `row_number() OVER (PARTITION BY g)`).
- **~~D2 — `percent_rank`/`cume_dist` → `decimal`, not `float8`~~ (RESOLVED — no longer a
  divergence).** These now return `f64`, matching PG's `float8` exactly (§4): the ratio is one IEEE
  correctly-rounded division of small exactly-representable integer counts, so jed's value is
  bit-identical to PostgreSQL's and `window/ratio.test` is oracle-clean (no override). The original
  divergence existed only to keep binary floats out of the value path before the `f64` type landed;
  with `f64` available, removing the divergence costs no determinism (D-numbering kept stable —
  D1/D3/D4 unchanged).
- **~~D3 — `float`-keyed `RANGE`-offset frames are `0A000`~~ (RESOLVED — no longer a divergence).**
  A `RANGE BETWEEN n PRECEDING` over a `float` ordering key now computes the bound `order_key ± n`
  and the comparison **in `f64`** — PG's `in_range_float*_float8`, where the offset is `float8` for
  both an `f32` and an `f64` key (the `f32` key widens to `f64` for the arithmetic). The `±` is the
  in-contract correctly-rounded kernel ([float.md](float.md) §5) and the comparison is the PG float
  total order, so jed is bit-identical cross-core and to PostgreSQL; `window/frame_range.test`'s
  float cases are oracle-clean (no override). The float total order reproduces PG's `in_range`
  NaN/±Infinity handling for free (a NaN current key makes the bound NaN, NaN sorts after every
  non-NaN, and an infinite key ± a finite offset stays that infinity). An offset that overflows
  `f64` traps `22003` (jed's float-cast rule — a negligible micro-divergence from PG's
  accept-infinite-offset). The original divergence existed only to keep binary floats out of the
  comparison path before the `f64` type landed; with `f64` available, removing it costs no
  determinism. (D-numbering kept stable — D1/D4 unchanged.) `ROWS`/`GROUPS` frames over a float key
  were always fine (no key arithmetic).
- **D4 — `timestamp`/`timestamptz`/`date`/`time`-keyed `RANGE`-offset frames are `0A000` (deferred).** PG
  supports an `interval` offset over a timestamp key (and the standard's `'1 day' PRECEDING`); jed
  defers the timestamp/date families (only integer/decimal ordering keys take a value offset this
  slice), so they are `0A000` — a deferred follow-on, not a permanent refusal like D3. (A `date`
  key with an *integer* offset is `0A000` in PG too, so only the interval-offset shapes diverge.)
- **D5 — an unreferenced `WINDOW` entry's keys are validated but not evaluated** (§5.3). PostgreSQL
  evaluates them per row, so a run-time error in one (`ORDER BY 1/(v-10)`) fails the query there and
  not in jed. No corpus entry exhibits it, so it has no override entry.

## 11. Deferred / out of scope

- **`FILTER (WHERE …)`** on an aggregate window function — ✅ **landed** ([aggregates.md](aggregates.md)
  §20): the window aggregate folds only the passing frame rows (a non-aggregate window function with
  `FILTER` stays `0A000`). Ordered-set / hypothetical-set aggregates with `WITHIN GROUP` are
  aggregate-stage features (`OVER` on one is `0A000` — aggregates.md §13/§19), not window functions.
- **General-expression `PARTITION BY`/`ORDER BY`** — ✅ **landed (S11).** `PARTITION BY a + b`,
  `ORDER BY a % 2`, and — in a grouped query — an aggregate *as* a window key (`ORDER BY sum(x)`),
  resolved against the grouped row like a projection (§5.1). The one remaining piece is a **correlated**
  window key — an enclosing-query column in a `PARTITION BY`/`ORDER BY` (`(SELECT … OVER (PARTITION BY
  outer.k) …)`) — which stays `0A000` (the general-expression-key follow-on stops at the current query
  level; PG supports a correlated window inside a subquery, an oracle-overridden divergence in
  `window/expr_keys.test`).
- **`RANGE` value offsets over a timestamp/timestamptz/date key** (an `interval`/integer offset, D4)
  — deferred; integer, decimal, and **float** ordering keys take a value offset (float was the former
  D3, now landed). Non-literal/expression frame offsets are also out (literals only, like the `ROWS`
  narrowing).
- **Wider sharing / sliding** — *cost-lowering only, never correctness; the landed core is §5.2/§8.*
  The shared partition/sort pass groups specs with an **identical** partition+order. PostgreSQL's
  prefix-**compatible** sharing (a shorter `ORDER BY` reusing a longer one's sort) was considered and
  **declined**: jed pins the order of rows that tie on a window's `ORDER BY` to primary-key order (D1),
  and a longer sort orders those ties by its extra keys instead, so reuse is sound only for functions
  that ignore the order within peer groups (`rank`, `dense_rank`, `percent_rank`, `cume_dist`, and a
  fold whose result does not depend on input order) and needs a per-function check. Since the sort's
  comparisons are unmetered (§8), the gain would be wall-clock plus one definition's per-row key
  charge, too small for that check in every core.
  Partitioning once for specs with the same `PARTITION BY` but different `ORDER BY` is sound but
  would change the deterministic query-memory charge for the partition tables.
  The frame slide carries the accumulator for an expanding frame (every aggregate) and a moving
  `count`/`count(*)` (the invertible un-fold); a **moving `sum`/`avg`/`min`/`max`/float still re-folds
  from scratch** — a safely-invertible decimal/float sum (guarding the result scale, the
  intermediate-overflow trap order, and float associativity) is the open follow-on.
- **Windowed top-N** — ✅ **landed (§5.2a).** *Cost-lowering only, never correctness.* A backward
  window over the PK-ordered scan with an outer `LIMIT` reads only the first `OFFSET+LIMIT` scan rows
  (the window analog of the streaming `LIMIT` short-circuit) instead of the whole table. The **open
  follow-ons** (all sound extensions of the same idea, not gaps): a top-N when the window `ORDER BY` is
  served by a **secondary index** (not just the PK; the `index_order` scan's window twin); a
  `PARTITION BY` whose keys are a **prefix of the scan order** (so partition boundaries are detectable
  in the stream and each partition's top-N short-circuits); and a genuinely **pipelined** (row-at-a-time,
  early-stopping) window operator for the backward case, rather than buffering the `OFFSET+LIMIT`
  prefix. The current gate is deliberately conservative — no `PARTITION BY`, PK order only.
- **`IGNORE NULLS`** on `lag`/`lead`/`first_value`/… (SQL:2011, PG does not support it) — out.
