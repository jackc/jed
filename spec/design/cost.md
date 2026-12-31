# Cost accounting — design

> The reasoning behind the deterministic cost-accounting seam (CLAUDE.md §13). The
> canonical **data** is [../cost/schedule.toml](../cost/schedule.toml) (the unit
> weights); this doc is the *why* and — because cost is a cross-core contract with no
> reference implementation (§2) — the precise **accrual rules** every core must obey.
> The schedule is validated by [../cost/verify.rb](../cost/verify.rb) (`mise run verify`).
> The separate, unmetered plan-time consumer of these units is specified in
> [estimator.md](estimator.md); it owns no private cost weights.

Cost protects hosts from runaway queries, whether accidental or hostile. **Design and measure
the fast path with statement and session limits enabled.** Cost units approximate work. They
do not measure elapsed time or provide exact billing. Finishing a small, bounded chunk before
detecting exhaustion is fine. A delay that grows in proportion to a large budget is not.
For example, noticing a 100,000-unit ceiling after a batch worth 102,000 units in total
can be appropriate. Allowing a fixed percentage extra on a ten-minute workload could waste
minutes. Neither number sets a time guarantee or a universal batch size.

The guarantee is deterministic protection. Given the same inputs and settings, every core
must agree on results, errors, visible charges and session balances. The unit weights,
batch boundaries and accounting conventions are replaceable pins. Change them together
when they obstruct efficient execution. Never disable a fast path, duplicate a scan or
replay a query merely to reproduce a historical abort point. See §6 for the current rules.

### Calibration after native profiling

The cost suite exposed uncharged bound inserts, array traversal, ordering,
group cardinality and materialization. Bulk counts and wide repeated keys
were expensive in units relative to both native calibration targets. These
changes are accounting pins. They apply with either ceiling enabled, regardless
of kernel, capture, residency or spill. Use the weights in schedule.toml.

- Charge `row_write` for each logical row mutation before applying a batch.
  Count inserted, updated and deleted rows once, including MERGE actions.
  A skipped conflict incurs no write charge. Ordinary index maintenance
  is included in the base price. Batched GIN edits check the meter at
  window boundaries ([gin.md §5.1](gin.md)). The number of intermediate
  encodings or tree rewrites adds no units. Incremental GiST work is separate.
  Commit and durability remain outside this deterministic charge.
- For length(text) and length(bpchar) use the character work schedule.
  Let B be the original UTF-8 byte length and K the Unicode scalar count
  before trimming. Charge `floor(B / 32) + floor((B − K) / 8)` value blocks.
  B − K counts continuation bytes. Trimming trailing ASCII spaces removes
  the same amount from both terms of that difference. The byte term
  includes padding. A NULL or a binary length has no traversal work.
  Use the same rule for [direct operands](large-values.md#21-character-counts-on-stored-text)
  and ordinary evaluation. Keep the scan's page and decompression charges.
  The lower base rate reflects cheap ASCII scans. The second term prices
  multibyte validation and counting using information the result already
  provides. Both are proxies. Charging for an implementation's actual
  decoder choice would make budgets depend on whether the value happened
  to be packed, already resolved or still in a writer's working set.
  For non-null array containment or
  overlap charge 4(a+b)+ab value_block units before matching, where a and b
  count all elements including nulls. This bounds pairwise comparison work
  without walking elements just to measure them. Keep expression charges.
- For an exact secondary-index COUNT(*) over a range, count storage visits and
  accumulator work once per 32 entries rounded up across the range. Continue
  to pay for the actual pages. Folds that read an operand still pay per entry.
- Charge three units per materialized buffer row read. For a SELECT's
  blocking ORDER BY charge order_work per input before slicing. Use 8 units
  per row for full ordering, 2 for a planned top-K of up to 32, 4 for larger
  top-K. An unpartitioned row_number with the same uncollated order
  already provides that order. Waive the additional order_work in that
  case on every core, even if an implementation actually sorts twice.
  Charge all candidates including rejected ones, in batches during a
  streaming scan or at handoff of a buffered input. This proxy excludes
  comparisons, physical spill passes and internal sorts such as aggregate
  argument ordering. Key payload charges are separate.
- Charge state_entry once per nonempty grouping key admitted to a grouping
  set and per new SELECT DISTINCT or aggregate DISTINCT entry. A scalar
  aggregate has no grouping key. Grouped lanes can charge the cardinality
  at the handoff to finalization before HAVING. In particular, a repeated
  probe can pay the creation cost once even when other work is weighted by
  its multiplicity. Spill and hash collisions do not change cardinality.
- Group and dedup key work uses a short byte prefix and coarser subsequent
  blocks. Repeated wide keys otherwise dominate the budget even when the
  number of groups stays tiny.

### One model of logical work

**Decision.** Metered work should track relative execution expense reasonably closely
across the workload. The planner predicts that work and the executor accounts for it
using the same [schedule](../cost/schedule.toml). Check prediction against measured
units separately from checking units against elapsed time. When a substantial class
of work is systematically underpriced, improve the shared model. Prefer cheap
deterministic proxies computed in bounded batches over counting implementation
steps such as comparisons in a particular library sort.

Calibrate shared weights offline against **Go and Rust**, the performance targets.
Check the fit for each separately on representative machines. Use relative
work and plan crossover points within each core so differences in absolute
speed don't give one implementation more influence. TypeScript uses the same
weights and remains in correctness, resource protection and performance checks.
Report its timing fit separately and investigate expensive implementation paths
there without tuning shared weights to TypeScript overhead.

Given identical SQL, bindings, logical session inputs, database snapshot and statistics,
the plan, estimates and charges must be reproducible. Cache hits, physical spills,
available RAM, I/O latency, allocation, scheduling, language, previous timings and
machine-specific calibration cannot affect them. An implementation may choose a
faster kernel transparently. A better logical accounting convention can change the
pins across all cores together. Measure overhead with the limits enabled.

A **second**, independent untrusted-query gate guards the *native call stack* rather than
accrued cost: a fixed maximum expression/query **nesting depth**, checked in the parser,
aborting with `54001` (`statement_too_complex`) before deeply-nested input can overflow the
stack — a hazard the cost ceiling structurally cannot catch (it strikes before metering). See
§7.

## 1. Why cost is a shared contract, not an implementation detail

> **Tiers** ([spec-tiers.md](spec-tiers.md)). The decisions in this section and §6–§7g are that cost is
> metered, deterministic, identical across cores, and enforced by the ceiling. The accrual rules of
> §3 and the unit weights are compatibility pins: change them whenever a better accounting exists,
> in every core at once. Paragraphs labelled **Decision.** or **Pin (artifact).** override that.

Because there is no reference implementation (CLAUDE.md §2), the only thing that says two
cores agree is that they produce identical results on the same shared tests. Cost is no
different: the cost of a given `(query, database state)` is **fully deterministic** and
**byte-identical across every core**. This makes it a CLAUDE.md §8 divergence hotspot,
and so it is **asserted in the conformance corpus** (the `# cost:` directive —
[conformance.md](conformance.md)), not merely in per-core tests. A divergence in any
core's counting is a failing corpus entry the day it appears.

That identity includes **plan identity**. A different access path or join order accrues different
runtime events even when it returns the same rows. Path B therefore specifies estimator inputs,
exact arithmetic, candidate ordering, and bounded search as a shared contract
([estimator.md](estimator.md); [determinism.md §8](determinism.md)). Independent cores implement the
planner by hand but must select the same physical plan; plan divergence is a bug, not a sanctioned
cost exception.

## 2. The unit schedule is data

The cost units and their weights live in [../cost/schedule.toml](../cost/schedule.toml)
(data over code, CLAUDE.md §5), emitted into each core as `@generated` constants by
[../../scripts/gen_costs.rb](../../scripts/gen_costs.rb) — the same codegen "middle path"
as the operator catalog ([codegen.md](codegen.md)). The accrual **sites** (which line in
the executor/evaluator/storage fires which unit) are hand-written per core; §5 forbids
codegenning the evaluator. Only the **weights** are shared data.

The planner's mechanical defaults and tie orders live separately in
[../cost/estimator.toml](../cost/estimator.toml). They control estimates, not runtime accrual.
Estimated cost is a saturated weighted sum over this schedule; it never increments the real meter,
weakens a ceiling, or replaces actual cost as the enforcement value.

The core seam units, all weight `1`:

| unit | fires when |
|---|---|
| `storage_row_read` | one row is read from a table store during a scan |
| `page_read` | one B-tree node (page) is touched while scanning a store |
| `constraint_check` | one candidate tuple or row pair tested by ALTER constraint validation |
| `row_produced` | one row is emitted into a query result set |
| `operator_eval` | one interior expression node is evaluated |

(`page_read` was **added** in P6.3 when the store became a page-backed B-tree — §3
"`page_read`" — *alongside* `storage_row_read`, not a rename; the later
`aggregate_accumulate` unit, [../cost/schedule.toml](../cost/schedule.toml), is metered in
the aggregates path, the `value_compress`/`value_decompress` units — §3 "the compression
units" — in the large-value codec paths, the `decimal_work` unit — §3 "`decimal_work`"
— in the decimal arithmetic/comparison evaluations, the `gin_entry` unit — §3
"GIN-bounded scan" — in the GIN index gather, the `index_fetch` unit — §3 "`index_fetch`" — in
every secondary-index table point fetch, the `collate` unit — §3 "`collate`" —
in a collated comparison's sort-key build, and the `varlen_compare` unit — §3
"`varlen_compare`" — in a text/bytea comparison's byte scan.) Most weights are uniform on
purpose — phase 1 proved the seam reads cost from **data**; tuning the numbers later is a
data-only change touching no executor code. The per-operator `cost` field (functions.md §8) is
that hook made live: an operator charges its own base if catalog.toml authors one, else the
uniform `operator_eval` (§3).

An indexed integer extremum ([indexes.md §11](indexes.md)) charges the
index height in page reads for a nonempty probe interval, including a miss.
A hit adds the normal single table point fetch, scan, residual and
accumulator units. An impossible equality charges nothing for the scan.
Estimate one index descent and cap the estimated scan at one fetched row.

## 3. Accrual rules (the cross-core determinism contract)

These rules are the contract. They must be implemented **identically** in Rust, Go, and
TS; any deviation diverges the count and fails the corpus.

The estimator selects among full, PK, ordered B-tree, GiST, GIN, both interval families, and
secondary-index ORDER-BY/top-N alternatives by comparing the complete scheduled single-relation
pipeline. A plain LIMIT can therefore change the access winner when early-out changes metered work;
a sort's unmetered comparisons still contribute no private planner weight. Bounded join search selects eligible
multi-relation SELECT pipelines, and UPDATE/DELETE choose their target scan from the same estimate;
hard-fenced inputs retain their staged policies ([estimator.md §9–§10](estimator.md)).

- **`storage_row_read`** is charged once per row pulled from a store, at the top of the
  executor scan loop, **before** the filter runs — in `SELECT`, `DELETE`, and `UPDATE`.
  It is charged in the **executor loop, not inside the storage iterator**: the Rust store
  returns a lazy iterator while Go/TS materialize a sorted slice, so charging in storage
  would diverge the (future) abort *point*. The executor loop is the one place all three
  cores agree.
- **`page_read`** is charged once per B-tree node (page) in a table's store when that store
  is scanned, as a block **before** that table's `storage_row_read`s — the dedicated
  subsection below gives the rule (a full scan touches every node, so the charge is the
  tree's structural node count).
- **`row_produced`** is charged once per row that survives the filter and is projected
  into a `SELECT` result set, at projection time (post-filter, post-`ORDER BY`, **and
  post-`LIMIT`/`OFFSET`**). `LIMIT`/`OFFSET` slice the sorted rows *before* the projection
  loop, so a row skipped by `OFFSET` or excluded by `LIMIT` charges **no** `row_produced`
  or projection cost — only the windowed rows do.
  For grouped results this also suppresses projection errors outside the window. PostgreSQL
  can evaluate the projection earlier (see `aggregates/ordered_groups.test`).
  Whether such an excluded row still pays
  `storage_row_read` + its filter `operator_eval`s depends on the plan: with a blocking
  operator (an `ORDER BY`, `DISTINCT`, aggregate, or join) the scan must read every row
  first, so it does; without one, the **LIMIT short-circuit** (subsection below) stops the
  scan once the window is filled, so it does **not**. `DELETE` / `UPDATE` emit no rows and so
  charge no `row_produced`.
- **`operator_eval`** is charged once per **interior** expression node — `cast`, `neg`,
  `not`, `arith`, `compare`, `and`, `or`, `is_null`, `distinct`. **Leaf nodes — `column`
  and the constants (`int`/`bool`/`null`) — charge nothing.** Charging leaves would make
  cost track how many literals the parser happened to fold, an accidental property; cost
  must track genuine evaluation work. A subtree of constants that plan-time constant folding
  ([planner.md](planner.md) §3.7) evaluates once becomes such a leaf, so it charges nothing at
  run time either — in every clause it folds in (assignments, `VALUES` slots, `RETURNING`,
  `CHECK`, `DEFAULT`, sort / grouping / window keys), including a folded immutable function
  call, `LIKE`, and a date / timestamp / interval subtree. A `CASE` or `COALESCE` that arm pruning
  reduces to one operand loses its own `operator_eval` too (planner.md §3.7 states each decision and
  its corpus pins). A **decimal** arithmetic/comparison node additionally
  charges size-scaled `decimal_work` — the dedicated subsection below. A reference to a **virtual
  generated column** is not a leaf: it is its expansion, charged like the written-out expression,
  plus one `operator_eval` for an assignment coercion to the column type and two for a
  NULL-extension guard when present ([generated-columns.md §5.5](generated-columns.md)).
- **Mixed-width floats.** A comparison operator (`=`, `<>`, `<`, `<=`, `>`, `>=`, `IS [NOT]
  DISTINCT FROM`, and the `IN`-list / `BETWEEN` / simple-`CASE` comparisons that desugar to them)
  and an arithmetic operator over an `f32` and an `f64` operand are PostgreSQL's per-pair operator
  (`float48eq`, `float84pl`, …): **one node** that widens its `f32` operand exactly inside and
  charges one `operator_eval`, like a same-width pair ([builtin-registration.md](builtin-registration.md)
  §8 item 14). The `f32 → f64` widening ([float.md](float.md) §2) is an implicit **`cast` node**
  only where the resolver builds an expression over an `f32` value that must be `f64`: a float
  function whose result is `f64` (every one but `abs`, which keeps its operand's width), a `CASE` /
  `COALESCE` / `GREATEST` / `LEAST` arm (§ "Set operations" below), and an element of a flat
  `ARRAY[…]` constructor whose element type is `f64` ([array.md](array.md) §1); the cast charges
  one `operator_eval` each time it is evaluated. A comparison made **inside one node** against
  values the resolver did not take as operands — `NULLIF`, a row or record comparison, `= ANY` /
  `ALL` over an array or a subquery, `IN (subquery)` — widens those values inside the node and
  charges nothing extra, as do the set-operation and `VALUES` unifications. A mixed-width pair
  bounds a scan, an index or an index-nested-loop inner like a same-width one: the source is
  converted to the key's width exactly (an `f32` is the equal `f64`; an `f64` is that `f32` when it
  is exactly one, else it equals no key — an empty equality, a dropped range endpoint).
  The integer tower and the integer → `decimal` promotion are value conversions inside the
  comparison, arithmetic, `CASE` / `COALESCE` / `GREATEST` / `LEAST` or `ARRAY[…]` node (no cast,
  nothing charged); a promoted *column* source of a key bound
  is converted to the key's type as § "Bounded scan / index-nested-loop" states.
- **Integer / decimal into float.** An integer or `decimal` value that meets a float — an operand
  of a comparison or arithmetic beside a float, a function argument in a float slot, a `CASE` /
  `COALESCE` / `GREATEST` / `LEAST` arm or a flat `ARRAY[…]` element whose common type is a float,
  an assignment to a float column — is wrapped in its implicit **`cast` node** to `f64` (or `f32`),
  as PostgreSQL places one ([float.md](float.md) §6, [builtin-registration.md](builtin-registration.md)
  §8 item 19). The cast charges one `operator_eval` each time it is evaluated, and `EXPLAIN` shows
  it as the explicit cast would; a constant's cast folds at resolve time, so it charges nothing
  and, against a float key, bounds the scan like a float literal
  (`expr/float_implicit_cast_index.test`). Conversions made **inside one node** — the set-operation
  and `VALUES` unifications, a row or record comparison, `= ANY` / `ALL` and `IN (subquery)` over
  the other operand's values, the element-wise array unification — charge nothing extra, as for
  the mixed-width floats above.
- **Eager operands, except the sanctioned short-circuits.** Both operands of every other binary
  node (`compare`, `arith`, `distinct`, …) are **always** evaluated, and so is every argument of a
  function call: a strict call evaluates all its arguments before a NULL one makes the result NULL
  (a decision, [functions.md](functions.md) §3). A core **must not introduce**
  a short-circuit anywhere this section does not sanction one: skipping an operand in one core
  would drop that core's operand evals and diverge the count. The sanctioned forms are `AND`/`OR`,
  `CASE`, and `COALESCE` (below); each fixes *which* operands run by a left-to-right rule that every
  core applies identically, so the skipped work — and the errors it would have raised — is itself
  deterministic.
- **`AND` / `OR` short-circuit left to right.** An `and` node charges its own `operator_eval`, then
  evaluates its **left** operand; if that is **FALSE** the result is FALSE and the **right operand is
  not evaluated** — it charges nothing and raises nothing. A TRUE or NULL left operand continues to
  the right operand and the Kleene combination (`TRUE AND x = x`, `NULL AND FALSE = FALSE`, `NULL AND
  TRUE = NULL`). `or` is the mirror image: a **TRUE** left operand decides it and skips the right; a
  FALSE or NULL one continues. The node's own `operator_eval` is charged **whether or not** the right
  operand runs (the node was evaluated — the same rule as `CASE`/`COALESCE`, which charge their node
  once). So the guard idiom `WHERE d <> 0 AND 10 / d > 1` never divides on a `d = 0` row. A
  left-deep chain `a AND b AND c` (the parser's shape, `(a AND b) AND c`) therefore charges every
  `and` node — they all sit on the left spine — and evaluates the conjuncts left to right up to
  the first FALSE; `IN (list)` (an `or` chain, grammar.md §20) stops at the first TRUE element, and
  `BETWEEN` (an `and` of two comparisons, §21) skips its upper bound when the lower one is FALSE.
  **PostgreSQL** documents the evaluation order of `AND`/`OR` operands as unspecified; its planner
  sorts a filter's top-level conjuncts by estimated cost, and so does jed's
  ([planner.md](planner.md) §3.0), so the guard idiom also holds written the other way round
  (`WHERE 10 / d > 1 AND d <> 0`). Every other `AND`/`OR` evaluates left to right as written. An
  **uncorrelated** subquery operand the short-circuit skips is not run either: it runs on its first
  use (§"Subqueries" below), so one no row reaches never runs, exactly as inside a `CASE` arm.
- **A filter's top-level `AND` chain also stops at NULL.** A **filter context** is a predicate whose
  value is used only to keep a row when it is TRUE: a `WHERE` (of a `SELECT`, `UPDATE`, or `DELETE`,
  at any nesting depth, and a view's `WHERE` read or written through — views.md §15), a join's `ON`,
  `HAVING`, a partial index's `WHERE` ([indexes.md](indexes.md) §9), `ON CONFLICT … DO UPDATE …
  WHERE`, and a view's `WHERE` evaluated as its check option (views.md §15.6). There, the predicate's **top-level `AND` chain** — the `and` nodes reached from its root
  through `and` nodes only — evaluates its conjuncts in order — cost-ordered for a WHERE, ON, or HAVING
  ([planner.md](planner.md) §3.0), as written elsewhere — and stops at the first one that
  is **not TRUE**, FALSE *or NULL*: the predicate can no longer be TRUE, so the row is rejected
  without evaluating or charging the rest. Each top-level `and` node reached charges its
  `operator_eval` on entry as usual (the whole left spine of a left-deep chain, before its first
  conjunct). Every other node — a conjunct itself, and an `AND` under an `OR`, `NOT`, `CASE`, or
  function — evaluates with the value semantics above. This is PostgreSQL's executor: a `WHERE`,
  `ON`, `HAVING`, or partial-index predicate becomes an implicit-AND qual list whose evaluation stops
  at the first FALSE or NULL qual. The **value contexts** keep the value rule, as in PostgreSQL: the
  select list, `RETURNING`, assignments, `CASE` conditions, aggregate and window `FILTER (WHERE …)`
  (evaluated as a value, then tested), and `CHECK` constraints, where NULL passes and so the exact
  value matters. So `WHERE g > 0 AND 10 / d > 1` never divides on a row whose `g` is NULL, while the
  same expression in the select list does.
- **`CASE` and `COALESCE` short-circuit too.** A `CASE`
  ([grammar.md](grammar.md) §23) charges its own `operator_eval` for the node, then evaluates
  its `WHEN` conditions **in source order, stopping at the first one that is TRUE** — a FALSE
  or NULL/UNKNOWN condition falls through. Only the conditions tested **up to and including the
  match**, plus the **selected** result (the matching `THEN`, or the `ELSE`, or nothing for an
  implicit `ELSE NULL`), are evaluated and charged; later arms are **not** evaluated. This
  short-circuit is *required* by PostgreSQL semantics — `CASE WHEN a = 0 THEN 0 ELSE 1 / a END`
  must not divide by zero on the `a = 0` rows — so it is a sanctioned exception, not a seam
  violation. It stays deterministic per `(query, db state)` because the evaluation order (first
  match wins, conditions left to right) is fixed across cores, so which arms accrue is itself
  deterministic. (A consequence, like `DISTINCT`'s, is observable: `CASE WHEN true THEN 0 ELSE
  1/0 END` succeeds and costs *less* than the eager form would, because the `1/0` arm is never
  reached. The simple form `CASE x WHEN v …` desugars each branch to `x = v`, so the operand is
  evaluated once per tested branch — the same per-branch model as `IN`'s LHS.) `COALESCE`
  ([grammar.md](grammar.md) §51) is the same sanctioned exception in argument form: one
  `operator_eval` for the node, then its arguments **in source order, stopping at the first
  non-NULL** value — each evaluated argument charges its own evals exactly once, and later
  arguments charge nothing (`COALESCE(1, 1/0)` succeeds). The same fixed left-to-right order
  keeps which arguments accrue deterministic. (`GREATEST`/`LEAST` ([grammar.md](grammar.md) §52),
  by contrast, are the variadic min/max but are **eager**, *not* a short-circuit exception: one
  `operator_eval` for the node, then **every** argument is evaluated and charged — all must be, to
  be compared — so `GREATEST(1, 1/0)` traps. Their internal min/max comparisons are **metered like
  an explicit `<` chain**: each comparison after the first non-NULL argument charges the same
  size-scaled `decimal_work` / `varlen_compare` / `collate` a binary comparison would, so a fold
  over many large values cannot do unbounded comparison work under the ceiling — §6/§13.
  `NULLIF(a, b)` ([grammar.md](grammar.md) §58) is likewise eager: one `operator_eval` for the
  node, then both operands in source order, then the size-scaled `decimal_work` /
  `varlen_compare` its `=` comparison charges — `NULLIF(1, 1/0)` traps.
  `width_bucket(operand, thresholds)` meters each step of its binary search the same way: one
  `operator_eval` plus the comparison's size-scaled work per step, at most `⌈log₂(n + 1)⌉` steps —
  [array-functions.md](array-functions.md) §14.)
- **Pre-order, LHS-before-RHS.** A node charges itself, then evaluates its left operand,
  then its right. For an eager node the order does not change the **total** (a sum is
  order-independent), but it fixes the deterministic **abort point** for the cost ceiling (§6)
  identically across cores; for `AND`/`OR` it also decides which operand may be skipped.
- **Helpers are not separately charged.** `eval_arith`/`evalArith`, and the `<=`/`>=`
  comparisons' internal `lt3 OR eq3` combinators, are covered by their owning node's
  single `operator_eval`. They are not `RExpr` nodes.

### `page_read` — the pages a scan touches

The store is a **page-backed copy-on-write B-tree** (P6.1, [storage.md](storage.md) §6): each
table's rows live in a tree of fixed-size pages, and the node boundaries are a §8 byte contract
— *the same tree shape in every core* (the in-memory B-tree **is** the on-disk one, node-for-page).
So the number of pages a scan touches is **deterministic and byte-identical across cores**,
exactly the property cost requires.

- **A full table scan walks the whole tree**, so it charges `page_read` once per **node**
  (interior *and* leaf) in that table's tree — its structural **node count**. A scan with no
  usable primary-key bound (a predicate on a non-key column, an OR, or no WHERE) reads the entire
  store (the same loop that charges `storage_row_read` per row), so it touches every page. An
  **empty table** (no root) has zero nodes and charges no `page_read`. A scan whose WHERE bounds
  the primary key touches **fewer** pages — see "bounded scan / point lookup" below.
- **`page_read` is charged as a block, before that table's `storage_row_read`s** — read the
  pages, then the rows within them. Charged at the **same three sites** as `storage_row_read`
  (the `SELECT`/JOIN materialization, the `DELETE` scan, the `UPDATE` phase-1 scan), once per
  table-scan *execution*. The total is order-independent, but fixing the block-before-rows order
  pins the cost-ceiling abort point (§6) identically across cores.
- **It composes exactly like `storage_row_read`.** A **JOIN** materializes each base table
  once, so it charges each table's node count once (Σ over the relations — a self-join counts
  the table twice, once per alias) — *except* an **index-nested-loop** inner relation (the
  "bounded scan / index-nested-loop" rule below) or a **correlated `LATERAL`** item, which is
  re-materialized **per outer row** and charges its (bounded) node count each time, like a
  correlated subquery. A **set operation** charges each operand's scans (`lhs + rhs`). An
  **uncorrelated** subquery (run once, on first use) charges its tree once; a **correlated** subquery
  re-scans its inner table **per outer row**, charging that node count each time — identical to
  how those forms already compose `storage_row_read`.
- **Logical, not physical.** `page_read` counts the tree's structural node count — a *logical*
  page access — **not** a physical disk fetch. A future buffer pool / demand-paging cache for
  larger-than-RAM files (CLAUDE.md §9) serves a page from memory or disk transparently; the
  cost is identical either way, so the deterministic cost stays cache-independent (§13).
- **Overflow chains count too — for the columns the query references**
  ([large-values.md](large-values.md) §8.1/§12/§14). A record whose values spilled out-of-line
  stores them on a chain of overflow pages (`page_type 4`), and materializing such a value reads
  its chain — so the scan's `page_read` block also counts **one per overflow chain page of every
  record the scan's bound admits, for every spilled column in the query's *touched set*** (the
  full table when unbounded; the in-range records for a bounded scan, so a point lookup pays only
  *its* record's chains and a miss pays none — and a query that never references the spilled
  column pays nothing for it, however many records it admits). The touched set is **static**
  (below), so the charge normally stays an up-front block (see blocking top-k
  and streaming lateral aggregation below)
  that does **not** short-circuit under `LIMIT`
  (see "LIMIT short-circuit"; tightening to the rows actually emitted is a possible later
  refinement, exactly like the leaves-actually-faulted note there). The chain page count is
  `ceil(stored / C)` per externalized value, where `stored` is the bytes the chain actually
  carries — the content payload for an external-plain value, the **compressed** block for an
  external-compressed one (large-values.md §13) — a function of the §8-contracted disposition
  rule and chain layout, so it is byte-identical across cores; a fully-inline table charges
  exactly the structural node count as before (existing costs do not move). The charge stays
  *logical* (§13): it models the lazy read-on-touch executor (large-values.md §7/§14) whether or
  not the engine physically reads eagerly today, the same way `page_read` predates the buffer
  pool.

### The touched set — which columns a scan "reads"

> **Since bplus-reshape.md B4 the touched set is the COST BASIS + the scan layer's resolve
> prefetch, not the definition of correctness:** a deferred value the static set missed is
> resolved **on demand** at the evaluator's column access (the demand-fault backstop) —
> deterministic rows, never a NULL-fold. The backstop fetch is deliberately **unmetered**
> (metering it would make cost depend on prediction quality rather than this spec'd static
> set); a touched-set miss is an engine defect, not something a query can construct, and the
> backstop reads only pages the query's own leaf/overflow set already bounds (CLAUDE.md §13
> holds).

The **touched set** of a relation is the set of its columns the query **statically references**,
collected at plan time from the resolved expression trees (a §8 contract — every core collects
identically): the WHERE filter, every JOIN `ON`, and — for a non-aggregate query — the
projections and `ORDER BY` keys, or — for an aggregate query — the `GROUP BY` keys and every
aggregate's argument (an aggregate query's projections / `HAVING` / `ORDER BY` reference the
synthetic group row, whose inputs those keys and arguments already are). A **correlated
subquery's outer reference** into the relation counts (collected depth-aware through nested
plans). The set is per `(query, relation)` and purely syntactic: a column referenced only in a
never-taken `CASE` branch is still touched. Consequences worth naming:

- `SELECT small_col FROM t WHERE pk = $1` touches neither a spilled `body` column's chain nor a
  compressed value's slabs — the large-values headline case (large-values.md §7). The **same static
  mask** governs the planned [lazy-record.md](lazy-record.md) reshape (decode *only*
  touched columns of a faulted leaf, not just resolve touched large values) — and because cost
  meters **no per-column-decode unit**, that reshape moves no charge: it is cost-neutral by
  construction.
- `SELECT count(*) FROM t` and `EXISTS (SELECT 1 FROM t …)` touch **no** columns of `t`: they
  charge the structural node block and row reads only.
- **`DELETE`** touches only its filter's columns — dropping a row never reads its chains.
- **`UPDATE`** touches its filter's columns plus every assignment **source**'s columns. The
  rewrite itself does not *read* an untouched stored value: an unassigned large value keeps its
  stored form and its overflow chain ([large-values.md](large-values.md) §15). The write side stays
  metered by `value_compress` per stored row version, unchanged — every attempt of the record's
  plan, including one whose outcome a kept value's stored form already records.

### `value_compress` / `value_decompress` — the compression units

Transparent LZ4 compression (large-values.md Slice B, [../fileformat/lz4.md](../fileformat/lz4.md))
is real CPU work in both directions, metered by two units so the §6 ceiling can bound it. Both are
quantized in **`C`-byte slabs of the *decompressed* (raw) payload** — `ceil(raw_len / C)` with
`C = page_size − 16`, the same slab size the overflow chains use — proportional to the work yet
computable from the stored lengths alone, so the charge never requires re-running the codec.

- **`value_decompress`** follows the same schedule as chain `page_read`s. For
  every record the scan's bound admits, each **compressed** stored value (inline-compressed `0x03`
  or external-compressed `0x04`) **in a touched column** (the touched set above) charges
  `ceil(raw_len / C)`. The same composition rules apply verbatim — per JOIN base table, per
  correlated re-scan, no `LIMIT` short-circuit, nothing for a missed bound, nothing for an
  untouched column, and a table with no compressed value charges nothing. A
  [metadata read](large-values.md#20-reads-from-stored-metadata) still touches
  its column. Reading its uncompressed length without fetching the body leaves
  the logical chain and slab charges intact, just like a skipped expression.
- **`value_compress`** is the write side: an `INSERT`/`UPDATE` or table rewrite (for example `ALTER
  TABLE … ADD/DROP COLUMN`) whose replacement record exceeds `RECORD_MAX` runs the disposition
  decision's compress pass, and **every attempt** (adopted or rejected by
  *store-smaller* — the encoder ran either way) charges `ceil(raw_len / C)`. The unit counts the
  plan's logical attempts: an attempt on a value whose stored form records the outcome (large-values.md
  §15) charges the same although the encoder is skipped, so cost never depends on whether a row was
  read from disk or is still resident. Charged once per
  stored row version at the statement's write site, never for the B-tree's internal re-encodes.
  A record that fits inline-plain attempts nothing, so existing costs do not move.

### `decimal_work` — size-scaled decimal arithmetic

A decimal value can now reach PostgreSQL's format caps — 131072 integer + 16383 fractional
digits ([decimal.md](decimal.md) §2) — so a single multiplication can be ~10⁹ limb operations.
A flat `operator_eval` would let an untrusted query buy that CPU for one unit (§1, CLAUDE.md
§13), so decimal arithmetic and comparison evaluations charge an **additional**
`decimal_work × (W − 1)`, where **W is the operation's work in base-10⁴ digit groups** — the
on-disk digit unit ([format.md](../fileformat/format.md)), deliberately **not** a core's
internal limb base (Rust/Go use base-10⁹, TS base-10⁴; the group count is computed from the
logical digit counts, identical everywhere).

Definitions, with each operand taken **after** `int → decimal` promotion: `d` = significant
digits of the coefficient (`0` for zero), `s` = display scale, and `q(n) = max(1, ceil(n/4))`.
For the scale-aligning operations let `s* = max(s1, s2)` and `aᵢ = dᵢ + (s* − sᵢ)` (the digit
count after the lower-scale coefficient is multiplied up). Then:

| operation | W |
|---|---|
| compare (`=` `<>` `<` `<=` `>` `>=`, `IS [NOT] DISTINCT FROM`, one `IN`-list element) | `max(q(a1), q(a2))` |
| `+` `−` | `max(q(a1), q(a2))` |
| `*` | `q(d1) · q(d2)` |
| `/` | `q(d1 + E) · q(d2)` when `E ≥ 0`, else `q(d1) · q(d2 − E)`, with `E = rscale + s2 − s1` (`rscale` per `select_div_scale`, decimal.md §4 — `E < 0` only when `s1` exceeds the 1000-digit clamp, and the shift then widens the divisor, exactly the operands the division uses) |
| `%` | `q(a1) · q(a2)` |
| `SUM`/`AVG` fold | the `+` formula, accumulator vs. input |

The rules:

- **Charged before the work runs, and immediately guarded.** The W − 1 units accrue *before*
  the limb loop executes, and the charge is **immediately followed by a §6 ceiling guard** —
  a new enforcement point alongside the per-node/per-row/per-fold guards — so a ceiling
  aborts ahead of the expensive operation, not after it. The abort point stays deterministic
  (the charge+guard is a single block at the owning node, after the node's `operator_eval`
  and its operand evaluations, mirrored identically across cores).
- **W − 1, not W.** The first group rides the operation's flat `operator_eval`. Operands of
  ≤ 4 aligned digits — every int-promoted small constant, money, ordinary literals — have
  W = 1 and charge **nothing**, so costs predating this unit are unchanged.
- **A NULL operand charges nothing** (the operation short-circuits to NULL before any limb
  work — same as its result rule). A **zero divisor/modulus charges nothing** and traps
  `22012` (the trap precedes the work). A zero **dividend** still charges by the formula
  (uniform, no special case; `d = 0` keeps it small).
- **Comparison nodes charge once**, even where a core's `<=`/`>=` decomposes into
  `lt3 OR eq3` internally (the "helpers are not separately charged" rule above).
- **Aggregate folds**: each `SUM`/`AVG` accumulate over decimals charges the `+` formula
  against the running accumulator (deterministic — rows fold in scan order, which is key
  order). A `MIN`/`MAX` fold over decimals is a direct `Value` compare like the sort's and stays
  unmetered (the boundary below). A `MIN`/`MAX` fold over `text`, `bpchar` or `bytea` is metered
  as `GREATEST`/`LEAST` meter theirs (2026-12): each comparison after the group's first non-NULL
  input charges `varlen_compare · (W − 1)`, or under a collation `collate` over both operands' code
  points (the collated comparison of § "`varlen_compare`"), then checks the ceiling. The batched
  and columnar folds charge the same. Integer, float and other fixed-width folds charge nothing.
- **Linear single-pass work stays flat**: unary `−` / `abs`, casts and `round`/typmod
  rescale, literal parse, rendering, and the key-canonicalization in GROUP BY/DISTINCT are
  all O(digits) one-pass over a value the scan already paid for (`page_read` chains +
  `value_decompress`), with no quadratic blow-up — they keep their single flat charge (or
  none, where they were already unmetered). The quadratic operations are the attack
  surface; they are what scales.

### `regex_compile` / `regex_step` — regular-expression compile and match

Regular expressions ([regex.md](regex.md)) are a hand-written **Pike-VM** NFA simulation — the
RE2-style design chosen precisely so matching is **linear in the input with no backtracking**, an
untrusted-query safety property that holds *independent of* the cost meter (§13). But the work is
still real and an attacker can still drive it (a large pattern, a long subject, a deeply-unrolled
`{n,m}`), so it is metered by two units, both accrued like `decimal_work` (charge, then guard):

- **`regex_compile`** fires once per NFA instruction **emitted** while compiling a pattern, so the
  charge equals the program length `|program|`. `{n,m}` is **unrolled** at compile (regex.md §3.3),
  so a quadratic-expansion pattern (`(a{1000}){1000}`) accrues `regex_compile` proportional to the
  expansion and a ceiling aborts it. A **constant** pattern (the `col ~ 'literal'` case) compiles
  **once** — charged `|program|` units at statement-execution start, *not* per row (the
  precompilation contract, regex.md §5); a per-row pattern charges `|program|` per compile.
- **`regex_step`** fires once per Pike-VM **thread-step** — each instruction dispatched in the main
  consume loop or the epsilon-closure. The per-position **dedup-by-pc** bounds the threads at any
  input position to `≤ |program|`, so total `regex_step ≤ |program| × (|input| + 1)` — linear, the
  RE2 bound. Guarded once per input position, so a runaway match aborts `54P01` deterministically.
  A step stands for bounded work: a `Save` makes a new version of the thread's capture slots by
  copying at most four 16-entry nodes, however many groups the pattern has, and a search reuses the
  program's dedup set rather than clearing one per search (regex.md §4.1–§4.2).

The `~`/`~*`/`!~`/`!~*` node charges **one** `operator_eval` for the whole match (the LIKE
precedent), and `regex_step` on top — which is the per-step work LIKE's matcher leaves unmetered
(LIKE is linear in the input *alone*; regex in program × input, so it needs the explicit unit). A
**well-formed but too-large** program — one exceeding `MAX_REGEX_PROGRAM` (32768 instructions) — is
the third structural-complexity trigger of `54001` (§7/§7b), checked *projectively* at compile so
the *unlimited* handle (`max_cost = 0`) is protected where the ceiling cannot reach. The two units'
counts are pinned cross-core by `spec/regex/{program,match}_vectors.toml` and the `# cost:` corpus
directives, so the accrued cost and abort points are identical in every core (§8/§13).

### Bounded scan / point lookup — the pages a primary-key predicate touches

A **single-table** WHERE on the **primary key** does not need the whole tree. Because the key
encoding is **order-preserving** ([encoding.md](encoding.md) — raw byte order *is* value order),
a primary-key comparison maps to a contiguous range of storage keys, and the scan visits only the
B-tree nodes that range can intersect. This is the engine's first index-style access path; it is a
deliberate, cost-visible optimization, gated by the `query.point_lookup` capability.

For a composite primary key `(pk1, pk2, ...)`, the same candidate consumes a **maximal equality prefix**
in key order and optionally the ordering comparisons on the next member. Each equality member may
have several conjuncts, but all runtime values must encode to the same non-NULL key; disagreement,
NULL, or an unrepresentable value is provably empty. Equality on every member produces the exact
tuple point `[P, P]`. A proper equality prefix produces `[P, prefix-successor(P))`; comparisons on
the next member tighten that interval using the concatenated `P || member-key` endpoint. `>` skips
the complete endpoint subtree with `prefix-successor(P || member-key)`, and `<=` includes it by
using that successor as the exclusive upper endpoint. This byte rule works identically for fixed-
and variable-width/self-delimiting members and for Full collated text keys. The first member without
an equality ends the prefix: its range may bind, but a later member cannot (no skip-scan).

- **Which predicates bound.** Flatten the WHERE's top-level **AND-chain** (an `OR` is never
  descended — a disjunction is not one contiguous range) and collect every conjunct of the form
  `pk <cmp> const-source` (`=`, `<`, `<=`, `>`, `>=`; the primary key on either side; `BETWEEN`
  desugars to `pk >= a AND pk <= b`, so it falls out for free). The `const-source` must be of the
  **primary key's own type** — a promoted comparison (e.g. `intpk = 2.5`) does **not** bound — and
  is one of: a **literal**, a **bind parameter** `$N`, or (the correlated case below) a bare
  **enclosing-query column**. Every other conjunct stays in the **residual filter** (the whole
  WHERE, re-applied to each scanned row), so the bound is always a *superset* of the matching rows
  and the result is unchanged. A no-PK relation is **not** bounded (it keeps the full-scan cost
  above). In a **JOIN** each base table is bounded *independently* by the WHERE conjuncts on **its
  own** primary key against such a const-source (`query.join_pushdown`, "/ JOIN" below); a
  cross-relation `b.pk = a.x` is **not** bounded by this once-materialized path (see the
  per-outer-row index-nested-loop rule below). For a composite key, these tests apply member by
  member in key order; a correlated or sibling source may participate in any consumed leading
  member.

  **Pin (artifact).** Against a `decimal` key an integer literal is a promoted source and never
  bounds: `b = 7`, `b > 495`, `b = 7 OR b = 0`, `b IN (7, 0)`, and `b = 7::i32` all scan the whole
  key range, with the comparison as the residual filter. The same values written as decimals do
  bound (`b = 7.0`, `b > 495.0`, `b = 7::decimal`), and so does `b = ANY(ARRAY[7, 0])`, whose
  promoted elements convert exactly to the key's type (§ "Bounded scan / OR / IN-list"). Against an
  `f64` key an integer literal takes the key's type and bounds. The less accidental behavior is to
  convert an integer literal exactly to a `decimal` key, as the `= ANY` path already does.
- **`page_read` = the nodes the bound's key range intersects.** A scan visits the root, then
  descends only into a child subtree whose separator span can overlap the range — so a **point
  lookup** (`pk = c`) charges the root→leaf path (the tree height), and a **range** charges the
  path plus the contiguous run of leaves the range spans. The unbounded range (`−∞..+∞`, the full
  scan) intersects every node, so it reduces to the node count above — **existing full-scan costs
  do not move.** The overlap is computed from the resident interior separators **without faulting**
  a leaf, so it stays a *logical* count (the buffer-pool-invisible property holds). It is
  byte-identical across cores because the tree shape and the descent rule are both a §8 contract.
- **`storage_row_read` = the rows in range.** Only the rows whose key lies within the bound are
  read and charged (and then filtered) — a point lookup reads 0 or 1 row, not the whole table.
  The residual filter's `operator_eval`s therefore accrue only over the in-range rows.
- **A complete-PK equality uses the direct point primitive.** The streaming/prepared lane encodes
  the full tuple once (not duplicate `[lo, hi]` endpoints), performs one counted root→leaf descent,
  reconstructs a hit once, and emits no storage-key copy. The same fused `get_with_units` primitive
  supplies secondary/GIN/GiST candidate table fetches. This changes no units: a hit still pays tree
  height + one `index_fetch` (none in a one-leaf table, "`index_fetch`" below) + its actual touched
  overflow/decompression units + one `storage_row_read`; a miss pays the tree height and the
  `index_fetch` and reconstructs no row. General ranges and incomplete composite-key prefixes retain
  the range cursor.
- **A provably empty range charges nothing.** A `pk = NULL` (3VL-unknown) or contradictory bounds
  (`pk > 5 AND pk < 5`) admit no key, so the scan reads no page and no row — `page_read` 0,
  `storage_row_read` 0, and a mutation deletes/updates nothing. For a SELECT, UPDATE, or DELETE, a
  WHERE whose literals contradict on any bare column (key or not) is proven at plan time and reads no
  relation at all ([planner.md](planner.md) §3.1); a mutation's uncorrelated subqueries still fold and
  are charged. (A point-lookup *miss* on an
  existing key range — `pk = 99` where 99 isn't stored — still visits the leaf it would live in,
  so it charges that path's `page_read` but reads no row.)

`spec/conformance/suites/query/point_lookup.test` pins these costs cross-core; the bounded forms in
`expr/cost.test`, `query/distinct.test`, `query/limit_offset.test`, and `query/select_list.test`
exercise them in context.

### Bounded scan / OR / IN-list — canonical interval sets

The point-lookup bound above flattens the top-level **AND-chain** and *never descends an `OR`* — a
disjunction is not one contiguous range. But a disjunction of **equalities on ONE key column** —
`pk = a OR pk = b OR pk = c`, or the equivalent `pk IN (a, b, c)` (which PostgreSQL and jed both
**desugar to that OR-chain**, grammar.md §20) — is exactly a **union of point lookups**. This lowers
it to a **merged point-set** bound: a de-duplicated, sorted set of encoded keys (a *bitmap-OR*), each
key a point probe. The generalized form also admits `<`/`<=`/`>`/`>=` leaves and BETWEEN
conjunctions on that same key, producing a union of ranges. It applies to a **single-column primary
key** and to a **leading B-tree secondary-index column**; it is a deliberate, cost-visible
optimization gated by `query.or_in_point_lookup` (points) and `query.interval_set` (range unions and
point-set/range intersection).

- **Which predicates lower.** The top-level AND-chain is flattened, and the **first** conjunct that
  reduces to a pure disjunction of same-key intervals is the bound. An OR node reduces iff both
  operands reduce; a leaf is one same-type comparison, or an AND of comparisons on that key
  (BETWEEN's resolved shape) with at most one `key = ANY(array)` among them (below). Direct same-key comparison conjuncts outside the OR clip every
  disjunct, so `key IN (...) AND key > c` probes only surviving points. A `NOT`, non-bound
  expression, promoted comparison, unsafe collation, or comparison on a different column makes a
  disjunct non-reducing, so a **mixed**
  disjunction (`pk = 1 OR x = 2`) correctly does not lower — it stays a full scan. Normally
  the whole WHERE remains the **residual filter** for this superset of the matching rows.
- **Exact primary-key membership.** After selecting an access path for
  a single-table SELECT, drop the Filter if the entire WHERE is an IN list
  of built-in equalities from the bare single integer primary key to
  integer literals and the selected PK interval set has one point source
  per operand. Every row reached is a match, including when repeated
  points or adjacent keys merge. The interval scan retains its normal
  charges. There is no per-hit OR or equality work. Other paths, including
  forced full scans, keep the predicate. This rule does not apply to DML.
- **Precedence.** An interval set is normally the same last resort as the old point set: it is chosen
  only where no contiguous PK / index / GIN /
  GiST bound already applies, so it never displaces an existing plan and no already-bounded cost
  moves. The one deliberate exception is a same-key OR/IN set with a co-present clip: that canonical
  intersection wins over the broader contiguous clip alone. UPDATE/DELETE admit PK and secondary-
  index interval sets through the same path.
  Mutation execution retains each fetched storage key and defensively de-duplicates candidates in
  first-probe order before residual evaluation, so one row can never be rewritten twice even if a
  future index generalization makes probe result sets overlap.
- **Canonicalization and cost.** Runtime sources are encoded first, then each disjunct is clipped;
  empty intervals disappear, and the remainder sort by encoded lower endpoint and merge when they
  overlap or touch. Fixed-width closed intervals also merge when `prefix-successor(left.hi) ==
  right.lo`; this is the shared byte-adjacency rule, never host integer arithmetic. Rows therefore
  emit once in key order even for overlapping source disjuncts. Cost is the **sum of canonical
  disjoint intervals'** bounded scans, not source leaves. Each surviving isolated point is one point
  probe and charges one `index_fetch` ("`index_fetch`" below; a merged run of adjacent points is a
  range and charges none, and no probe of a one-leaf table charges one), and
  the probes' `page_read` (each probe's root→leaf path — for a secondary index, the index-tree path
  **plus** each admitted row's PK point lookup) and `storage_row_read` (the rows each probe admits)
  **add up**. So an *N*-key IN-list over a single-leaf table charges *N* × `page_read` (each probe
  visits the leaf, hit or miss) — which can exceed a full scan's single `page_read` on a tiny table,
  but drops far below it on any real multi-leaf tree (a few root→leaf paths vs. a walk of every
  leaf). The residual filter's `operator_eval`s accrue over the admitted rows only. This
  sum-of-probes rule is the cross-core §8 contract — a core that full-scans instead computes a
  different cost.
- **De-duplication and NULLs.** Duplicate list elements merge to one probe (`IN (3, 3, 3)` probes
  `{3}` once — though the residual OR-chain keeps all three `Eq` nodes, so the *bound* merges but the
  *filter* cost does not). A **NULL** element (3VL-never-true) and an out-of-range constant (no
  stored key can equal it) contribute no probe and are skipped; an all-NULL / all-out-of-range set
  reads nothing. Because the key encoding is order-preserving, byte-dedup is value-dedup and the
  sorted probes yield rows in ascending key order (for the PK, the same order a full scan would).

- **`key = ANY(array)` — the array spelling of IN.** An ANY equality whose left operand is the bare
  key (`query.any_array_point_lookup`) is one disjunct of the same interval set, so it may be the
  bounding conjunct itself, a leaf of a same-key OR (`key = ANY(a) OR key = 7`), be clipped by a
  same-key range (`key = ANY(a) AND key > 3`), or sit under an AND leaf of a same-key OR
  (`(key = ANY(a) AND key > 3) OR key = 1`), where the leaf's other comparisons clip its points
  before the set's clip does. A leaf holds at most one array; a second ANY in it is not a bound, so
  the leaf does not reduce. It qualifies only when (a) it is `= ANY`/`= SOME` — not
  `ALL`, not another operator, not the row-valued subquery form; (b) the array's resolved element type
  is the key's scalar type (a bare `ARRAY[…]` and a `$N` adapt to the key's type), or a **promoted**
  type whose every value either converts exactly to the key's type or equals no key value: an integer
  of another width against an integer key, an integer against a decimal key, a decimal against an
  integer key, or the float pair (an `f32` element against an `f64` key, an `f64` element against an
  `f32` key); (c) its comparison collation is the key's (as for a comparison leaf); and (d) the array
  is constant for the scan and readable without evaluation: a bind parameter, a folded array constant
  (a cast literal such as `'{1,2}'::i32[]`), a correlated outer column, or — for an exact element type
  only — a one-dimensional `ARRAY[…]` whose every element is itself a constant key source (a literal,
  `$N`, or outer column). A promoted `ARRAY[…]` is a source only once it folds to an array constant at
  plan time ([planner.md](planner.md) §3.7; `ARRAY[1::i32, 3::i32]` against an `i64` key does). An uncorrelated
  membership subquery is a source too — `key IN (SELECT …)` or `key = ANY(SELECT …)` whose single
  column is of the key's type or one of the promoted types above, including the other float
  width (an `IN`, which compares by byte identity, only on a key with no collation). The fold
  runs it once before the scan opens, and its value list is the array. One inside a derived-table,
  view, `LATERAL`, CTE or nested `WITH` body runs when the body's block is set up, before the
  body's scan opens (§ "Subqueries — Key-bound sources"). A subquery reading a local CTE of
  an enclosing nested `WITH` has no values when the scan opens, so its disjunct widens to every
  key. NOT IN and a correlated subquery do not bound. A mutation plans over its already-folded `IN` list. At
  execution, the disjunct contributes **one point per element**, over all of a multidimensional array's elements in
  storage order; a NULL element, an element no key can equal, and a NULL or empty array contribute
  none. A promoted element is first converted to the key's type: an integer of another width is the
  same integer when the key's width holds it; an integer against a decimal key is the equal decimal
  (the decimal key encodes the value, not its scale, so `1` finds a stored `1.0`); a decimal against
  an integer key is that integer when it has no fractional part and lies in the key's range; an `f32`
  element against an `f64` key is its exact widening; an `f64` element against an `f32` key is the
  `f32` that holds it exactly (a NaN is the NaN). Any other
  element — out of range, fractional, not exactly an `f32` — equals no key and contributes no point, exactly as an
  out-of-range IN-list constant does. The points are then canonicalized with every
  other disjunct exactly as an IN-list's equalities are — clipped, sorted, de-duplicated, merged — so
  `key = ANY('{1,3}')` and `key IN (1, 3)` read the same intervals and charge the same access cost
  (only their residual filters differ, per §11.4 of [array-functions.md](array-functions.md)).
  Building the points is unmetered, like encoding an IN-list's literals. ANY over a correlated array
  bounds the inner scan per outer row (the correlated-pushdown seam above); an array that is a column
  of the scanned relation, or any other expression, does not bound.

- **Composite primary keys — tuple interval sets** (`query.composite_key_set`). A composite PK
  `(k1, …, kn)` takes the same set forms member by member, so `tenant = 1 AND id = ANY($1)`,
  `a IN (1, 2) AND b = 7`, and `a = 1 AND (b < 3 OR b > 8)` probe only the matching key tuples
  instead of the whole `tenant = 1` / table subtree. Members are walked in key order; a member whose
  column is not a key-encodable scalar or whose collation cannot push ends the walk before it. For
  each member, the WHERE's top-level AND-chain gives the member's **set** — the first conjunct that
  reduces to a pure same-member disjunction, exactly as for a single key above (IN, OR, `= ANY`) —
  and its **clip**, every direct comparison conjunct on the member (equalities included).
  - A **point member** has a direct equality, or a set whose every disjunct is an equality
    conjunction or an `= ANY` array. Its points are every disjunct's encoded point (one per array
    element; with no set, the single point its equalities agree on), dropped when outside the clip,
    then sorted and de-duplicated by encoded bytes. Points are **never merged** into ranges, even
    when byte-adjacent. The walk continues past a point member.
  - A direct equality beside a set that is **not** all points (`a = 5 AND (a = 1 OR a > 0)`) discards
    the set: the equality already gives the exact point, a range disjunct has no points to
    contribute, and the OR stays in the residual filter. The member then has no set, for the
    candidate's existence below as for its points.
  - The first member that is not a point member but has a set or a clip is the **final member**. It
    contributes the canonical interval set of a single key above (its set clipped by its clip, or just
    the interval its clip describes), and the walk stops after it.
  - The candidate exists only when some consumed member has a set; with none, the ordinary PK
    candidate is the same bound.

  At execution each consumed member is evaluated in key order. A member with no points (or no
  intervals) makes the set empty: it reads nothing. The point members' keys form the cartesian
  product of **prefixes** `P`, in lexicographic member order — which is byte order, since each member
  encoding is fixed-width or self-delimiting. To keep this unmetered expansion input-linear, the
  running product is capped at `MAX_KEY_SET_PROBES = 65536`: the first member is always consumed, and
  a later member with more than one point (or final interval) whose count would take the running
  product over the cap is **not consumed, and nor is any member after it**. The set simply widens to the shorter prefix — a
  superset, like every bound — with the same result rows. Each prefix then gives intervals:

  - all `n` members consumed as points: the tuple point `[P, P]`;
  - no final member consumed: `[P, prefix-successor(P))` (a proper prefix, as in the point-lookup rule);
  - a final interval `[lo, hi]`: the lower endpoint is `P` (none), `P || lo` (inclusive), or
    `prefix-successor(P || lo)` (exclusive); the exclusive upper endpoint is `prefix-successor(P)`
    (none), `prefix-successor(P || hi)` (inclusive), or `P || hi` (exclusive). An empty `P` leaves an
    absent endpoint unbounded.

  The resulting tuple intervals are canonicalized exactly as a single key's: sorted, and merged when
  they overlap or touch, or when closed and byte-adjacent under `prefix-successor` with every PK
  member fixed-width. Cost is again the sum of the canonical intervals' bounded scans. SELECT and
  UPDATE/DELETE share the path, LIMIT streaming pulls the intervals in order, and the PK's storage
  order makes `ORDER BY` on a PK prefix elidable as for a single key. Wherever the legacy
  fixed-policy selector still applies (the initial per-relation bounds of a join), a tuple set
  replaces the contiguous PK bound, which it is always contained in.
- **Multi-column secondary indexes — index tuple interval sets** (`query.composite_key_set`). A
  B-tree secondary index whose keys are all plain columns `(c1, …, cn)` — a partial one only when the
  WHERE implies its predicate (indexes.md §9.1; for an index-nested-loop inner, §9.3) — takes
  the same member walk over its key columns instead of its leading column's set alone, so on an index
  over `(a, b)`, `a = 1 AND b = ANY($1)` probes `(1, b)` for each element instead of the whole `a = 1`
  index prefix. Point members, the final member, the candidate's existence (some consumed member has
  a set), the `MAX_KEY_SET_PROBES` cap, and the per-prefix intervals are the composite-PK rules above,
  spelled in the index's nullable-slot key space (indexes.md §3): a member's point is the present
  slot `0x00 || key`, a prefix `P` concatenates them, and a final interval maps to the present-value
  range of its slot under `P` exactly as a leading-column interval does (never the member's NULL
  slot). Three rules differ from the PK:
  - **No tuple point.** An index entry's key is the member slots followed by the row's storage key,
    so even with every member consumed as a point the prefix gives `[P, prefix-successor(P))`.
  - **Suffix eligibility.** Each admitted entry's row storage key is recovered by skipping the
    probe's known prefix and then stepping over every remaining key slot by its self-delimiting slot
    rule — the one rule the index bound uses ([indexes.md](indexes.md) §5.1): a lone `0x01` NULL tag,
    or `0x00` and a body whose length its own encoding fixes (a fixed width, `interval`'s 16 bytes,
    the C `text`/`bytea` terminator, the `decimal` class byte or terminator, or a collated `text`
    sort key's three weight levels and its terminated identical level). Every scalar key type is
    steppable, and so is a container or enum column by its structural rule (indexes.md §5.1); only
    the unkeyed JSON types are not. Let `t` be the position of the first consumed member after the
    leading one that has a set or is the final member (the number of consumed members if none):
    every key column at position `t` or later must be steppable, and a leading member whose set or
    clip holds a non-equality comparison must be steppable too. Otherwise the index has no
    interval-set candidate. Any member before `t` is fine: its probe bytes are known. With only the
    leading member consumed this is the leading-column rule.
  - **Canonicalization.** When every key column is fixed-width (a constant-key-width class,
    `interval` included) the tuple intervals are sorted and
    merged as the PK's are, byte-adjacent closed intervals included. Otherwise they are not merged
    across prefixes: the prefixes are distinct self-delimiting byte strings, so their interval groups
    are already disjoint and in byte order, and each group's final intervals are already canonical.

  Each admitted index entry point-fetches its table row, as for any index bound, and cost is the sum
  of the canonical intervals' bounded index scans plus those fetches. The probes run in index-key
  order, so a same-index `ORDER BY` stays elidable; SELECT, UPDATE/DELETE, and LIMIT streaming share
  the path; and the legacy fixed-policy selector prefers an index tuple set over the same index's
  contiguous bound, which contains it. A set that consumes only the leading column is the
  leading-column interval set above, with the same intervals and cost.

A canonical interval-set bound takes the **eager materialize path** — the single-table streaming / columnar
/ vectorized-aggregate fast paths (which each interpret only a single contiguous bound) gate **off**
it, exactly as they do an index / GIN / GiST bound. `spec/conformance/suites/query/or_in_point_lookup.test`
pins point costs cross-core; `query/interval_set.test` pins clipping, range union, overlap merging,
and fallbacks. Secondary-index range intervals recover row-key suffixes by the suffix rule above,
so a `text` leading range union, C-collated or collated, steps over its own slot.
`query/composite_key_set.test` pins the PK and index tuple sets.

### Index-bounded scan — a secondary index narrows a base-relation scan

A **secondary index** ([indexes.md](indexes.md)) gives another bound kind at the same
per-relation pushdown seam. Every eligible B-tree contributes an access candidate: a maximal
**equality prefix** on the leading key columns plus an **optional range** on the next column
(indexes.md §5.1; the same const-source rule as above — literal / `$N` / correlated outer / sibling
column, type-matched). For a one-base-relation SELECT, P6a compares all such candidates against the
PK and full paths by estimated scheduled cost; exact ties use PK, then index name (byte order), then
full scan. UPDATE/DELETE use the same comparison ([estimator.md §9.3](estimator.md)); joins search
their own candidates. Gated by the
`ddl.secondary_index` capability (a leading/trailing-column **range** by
`query.index_range`, a **multi-column equality prefix** by `query.index_prefix`), pinned
cross-core in `spec/conformance/suites/query/index_scan.test` (and `index_range.test` /
`index_prefix.test`).

For an exact index-only count ([indexes.md §5.1](indexes.md)), omit the
table descent and `index_fetch` from the scan and its estimate. Charge the
overlapping index pages and one `storage_row_read` plus one
`aggregate_accumulate` per count occurrence for each block of 32 entries.
Round up once over the interval. For each leaf window debit the difference
between the rounded cumulative block counts before and after the window. The bound
proves the filter, so there is no per-entry predicate evaluation. Check
cost and cancellation before each nonempty leaf window. A window can
finish before an overage is observed. Never replay it.

A **covered B-tree hit** pays one `index_cover` (16) for reading an
integer operand or reconstructing a row from an index entry. Replace the
table descent, `index_fetch` and table overflow work. Keep the index
pages, one `storage_row_read` and all downstream work. This applies to
integer folds, successful extremum endpoints, covered SELECT gathers
(including join inputs), streaming single intervals and ordered walks. Charge once per hit before residual rejection,
regardless of the number of operands consumed. A missed endpoint pays
only its index pages. Pure COUNT(*) retains the block rule above.

The weight is a coarse calibration. At 128–512 hits on analyzed integer
keys, decoding directly typically cost about half as much as fetching
the same values in Go and Rust. Omitting the table charge alone would
price five reductions at 6 units per hit versus about 40 fetched, an
excessive discount. The fixed charge gives 22 versus 40. Small probes
also pay statement overhead. Use the same price across layouts and
hosts. A table lookup still incurs the logical descent even when a
leaf hint succeeds. Never consult timings, caches or hint success.

For an exact integer index fold over a shared operand (MIN, MAX,
COUNT(column), SUM) the interval also proves the filter.
For each fetched hit charge the logical table descent (table height in
pages), one `index_fetch` and one `storage_row_read`. For a covered hit
apply the rule above. Both pay one `aggregate_accumulate` per aggregate,
including accompanying COUNT(*) calls. Only a pure COUNT(*) uses the block
rate above. Each exact decimal SUM occurrence adds the ordinary
`decimal_work` for each non-NULL transition in entry order, even when
its state is shared. All fold work belongs to Aggregate, including that decimal work.
Check cost and cancellation before each group of up to 32 hits within
a leaf. The debits within one group can be combined. On an error, debit
the successful prefix before propagating it. Charge the overlapping
index pages after the walk as for COUNT.
Charge the aggregate row as usual, with no materialized input rows.

A SELECT gather over a single secondary interval (excluding extremum
probes and the exact aggregates above) charges the index page block once per opened interval. This
includes join inputs, even when the bound depends on a left row.
Check the meter at each index entry. Charge its fetch or covered decode
and `storage_row_read` before evaluating a scan-local predicate, and
admit only survivors. The gather can stop on a
resource limit without fetching the rest of the range.

The index-bounded scan accrues, in place of the full-scan block:

- **`page_read` × the index-tree nodes** overlapping the access-predicate range (the same
  overlap rule as the PK bound, applied to the index tree — a logical count, never faulted; an
  equality prefix narrows the range, a trailing-column range widens it, exactly as a PK point
  vs. range).
- **Per admitted entry requiring the table, the row fetch**: `page_read` × the **table-tree** nodes overlapping
  the *point* bound of that entry's row storage key (the root→row descent), plus that row's
  touched-column `value_decompress` slabs, plus one **`index_fetch`** — i.e. each row fetch costs
  what a PK point lookup of that row costs, its one `index_fetch` included (below), even in a
  one-leaf table, where the PK lookup itself charges none.
- **`storage_row_read` per fetched row**, and the residual filter / projection /
  `row_produced` unchanged. The WHERE stays the residual filter; the bound only narrows
  which rows are fetched.
- **A provably empty bound charges nothing**: a prefix equality against NULL (3VL),
  contradictory equalities (`a = 1 AND a = 2`), a range against NULL, a contradictory range
  (`a > 5 AND a < 5`), or an out-of-range integer admit no entry — no page, no row.

For UPDATE/DELETE this scan block replaces the full-scan block exactly: the bare mutation omits
SELECT's final `row_produced`, while RETURNING adds its ordinary projection/production units;
GiST edits add the traversal below regardless of the scan bound. Deterministic and byte-identical across cores: the
index tree shape, the entry-key encoding, and the overlap rule are all §8 contracts. With a
non-blocking `LIMIT`, the index range is pulled in entry order: its structural index-tree page block
is charged up front, while admitted-row point-lookups, `storage_row_read`, residual evaluation, and
projection stop at `OFFSET+LIMIT` survivors. An `ORDER BY` can elide its sort only when it is exactly
this same index order; an incompatible order keeps eager gather + sort. Every scalar key element
may follow the equality prefix — fixed-width or variable-width, its slot skipped by its own
encoding (indexes.md §5.1, `query.index_variable_width_tail`), and so may a container or enum
element, stepped over by its structure (`query.index_container_tail`). A **full partial-index scan** (indexes.md §9.2) is this
same block over the whole index range: the index's full node count, then one point fetch per entry.

**DDL costs.** `CREATE INDEX` charges its build scan over the existing rows: `page_read` ×
the **table's** full node count + `storage_row_read` per row (the build's touched set — the
indexed columns — is fixed-width, so its chain/decompress terms are structurally zero); an
empty table charges 0. `CREATE UNIQUE INDEX` charges **exactly the same** — its duplicate
verification (indexes.md §8) is unmetered validation, like the uniqueness probes below.
`DROP INDEX` charges 0 (a pure catalog edit, like DROP TABLE). `REINDEX` charges, for each index it
rebuilds, exactly that index's `CREATE INDEX` build scan, summed in target order; a target with no
index charges 0 (indexes.md §10). The base `row_write` price includes
ordinary index maintenance at INSERT/UPDATE/DELETE ("What is NOT metered" below).
`CREATE TABLE … AS` charges exactly what `INSERT INTO t <query>` charges for its fill — the query's
accrued cost plus logical writes (grammar.md §24) — and `WITH NO DATA` charges 0
([create-table-as.md](create-table-as.md) §3).

### GIN-bounded scan — an inverted index narrows an array-column scan

A **GIN index** ([gin.md](gin.md)) gives a third bound kind at the same per-relation seam (after
the PK bound and the ordered-index equality bound). For a base relation of a **`SELECT`, `UPDATE`,
or `DELETE`** scan whose WHERE has a conjunct `col @> Q` (contains), `col <@ Q` (contained by),
`col && Q` (overlaps), `c = ANY(col)` (membership), or `col = Q` (exact array equality) where `col` is
GIN-indexed and the
query operand is a **constant** — which may read an enclosing query's outer columns, evaluated once per
execution of a correlated subquery (`query.gin_correlated`) — (or, for the join-INL form below, an
earlier-sibling column or expression), the
scan gathers candidates from the index instead of full-scanning. Gated by the `query.gin_scan`
capability (with `query.gin_any_eq` for `= ANY`,
`query.gin_array_eq` for array `=`, `query.gin_contained` for `<@`, and `query.gin_mutation` for the
`UPDATE`/`DELETE` bound), pinned
cross-core in `spec/conformance/suites/query/gin_scan.test` (and `gin_any_eq.test` /
`gin_array_eq.test` / `gin_mutation.test`).

A GIN-bounded scan accrues, in place of the full-scan block:

- **`page_read` × the entry-tree nodes** each posting read overlaps — the same overlap-node rule as
  the ordered index. A union (`&&`, `<@` — whose last term is the empty item, gin.md §4 — `?|`) or
  a single-term gather reads each term's prefix range
  whole. An intersection of two or more terms (`@>`, array `=`, `?&`) first peeks every term whose
  posting range lies in one leaf. If the two shortest spans both equal
  height + 1, peek just those first two terms instead ([gin.md §6.2](gin.md)).
  Charge the overlapping nodes on every peek and reuse the driver's
  range without charging its pages again. Decode the driver, then probe
  each other term at the surviving candidates, charging the nodes each leaf group's run range overlaps
  (its root-to-leaf path when the group's runs share a leaf), and stops once none survive (the
  skip-scan, gin.md §6.2). A posting is a storage key inside a run record (gin.md §4.5), so one leaf
  holds several times as many postings as it did single entries.
- **`gin_entry` × the postings decoded** across those reads, plus the skip-scan's probes (one per
  candidate of each leaf group) — the per-posting combine work that the per-node `page_read` under-meters when a
  posting list is long. The skip-scan's term ordering and leaf grouping read only the resident tree
  skeleton and are unmetered.
- **Per candidate row** (post-combine, point-looked-up in storage-key order): `page_read` × the
  table-tree nodes on its descent + its touched-column `value_decompress` slabs + one
  **`index_fetch`** + **`storage_row_read`** — each candidate fetch costs a PK point lookup of that
  row, its one `index_fetch` included even in a one-leaf table.
- **The residual filter** — the original `@>` / `<@` / `&&` / `= ANY` / `=` predicate stays the residual
  WHERE filter, so one `operator_eval` per candidate — and **`row_produced`**, unchanged.

For an exact covering read ([gin.md §6](gin.md)), retain the posting
page and entry charges and one `storage_row_read` per candidate pulled
(including OFFSET). The key provides the output and the gather proves
the filter. Omit the table read, decompression, `index_fetch` and
residual work. Charge output as usual. Keep the filter in the logical
profile with zero exclusive predicate work. The ordinary full-scan
fallback and non-covering paths retain all of their charges.

A **provably-empty** bound charges nothing — a NULL `Q` (or array-`=` against NULL), an `@>` whose
`Q` holds a NULL element (never TRUE under strict equality), an `&&` whose `Q` has no non-NULL
element, a NULL `<@` query, or a NULL `= ANY` scalar. Three **full-scan fallbacks** charge the full
scan: `@> '{}'` (every non-NULL array contains the empty array) and array `=` whose non-empty `Q` has
no non-NULL element (`col = ARRAY[NULL,…]`), whose rows the index cannot enumerate, having no entry;
and a composite query element whose field values are not of the column's field types (an anonymous
record, gin.md §4.6), whose key the stored keys need not share; `col = '{}'` reads the empty item's posting list alone. An `IN` list or `OR` of GIN arms (gin.md
§6.3) charges each arm's gather as above, in source order, then one candidate fetch per storage key
of the union; a multi-arm bound whose arms use different GIN indexes or key columns
(`query.gin_bitmap_or`) charges each arm against its own index. Deterministic and
byte-identical across cores: the term extraction, the term encoding, the entry-tree shape, and the
overlap rule are all §8 contracts (gin.md §8). With a non-blocking `LIMIT`, term scans and posting
combine remain complete and charge every `page_read`/`gin_entry`; only candidate table point-lookups,
`storage_row_read`, residual evaluation, and output after the window disappear. **Narrowings this
slice** (gin.md §6): ordinary bounds require a constant (possibly correlated) query operand; join INL
additionally admits an earlier-sibling column or expression; the array operators are `@>`/`<@`/`&&`/`= ANY`/`=`. A **GIN-bounded
`UPDATE`/`DELETE`** accrues this same scan block in place of its full-scan block when the costed
mutation selector ([estimator.md §9.3](estimator.md)) chooses it; so a
`DELETE … WHERE col @> Q` costs the matching non-covering `SELECT`'s scan minus the `row_produced` a bare mutation
omits (a `RETURNING` clause restores it plus its projection units), plus any GiST edit traversal. Other
index maintenance is included in the base row_write rate ("What is NOT metered" below).
**DDL cost:** `CREATE INDEX … USING gin` charges its
build scan — `page_read` × the table's node count + `storage_row_read` per row, plus the array
column's overflow-chain `page_read` / `value_decompress` if its values spilled (the build's touched
set is the array column, which **can** be large — unlike the fixed-width ordered build); an empty
table charges 0, `DROP INDEX` charges 0.

### GiST-bounded scan — an R-tree narrows a range- or scalar-column scan

A `range_col && Q` / `range_col @> Q` over a **GiST-indexed** range column
([gist.md §5](gist.md)), or a `scalar_col = Q` over a **GiST-indexed** fixed-width scalar column
(the scalar `=` opclass, [gist.md §6](gist.md)), bounds the scan when `Q` is constant, or a bare
earlier-sibling column in the join-INL form below. The planner **descends the index's
R-tree**, visiting only the children whose bounding union is `consistent` with the query (for
`=`, whose `[min,max]` key-byte interval brackets the query key). In place of the full-scan block it
accrues:

- **`page_read` × the tree nodes visited** (interior + leaf) — the logical node-touch count, like a
  B-tree scan's per-node `page_read`;
- **`gist_descent` × the entries of the nodes visited** — one per bound tested, the work a bare node
  count leaves implicit, since a page holds hundreds (weight 1, [schedule.toml](../cost/schedule.toml));
- per **candidate** leaf hit, the table point-lookup's `page_read` + `index_fetch` +
  `storage_row_read` (+ its touched-column chain/decompress units);
- the residual `operator_eval` of the always-rechecked `&&`/`@>`/`=` per candidate, and `row_produced`
  per emitted row.

The count depends on the tree built by the statement history ([gist.md §4.1](gist.md)).
All cores visit the same nodes for that history. Copying, closing and reopening the
tree preserve visit counts. A `REINDEX` can change them by repacking the entries.
**Incremental GiST edits** charge separately for each insertion and removal on
an established tree, including exclusion indexes. An opaque cover or overlapping
bounds can turn a single removal into an index-wide search. Charge `page_read`
before visiting each node and `gist_descent` per entry of each interior, with
an immediate guard after each charge. Include promoted children during root
collapse. See [gist.md §4.1](gist.md) for order and [memory.md §5](memory.md)
for scratch. Building a fresh tree, splitting and serializing pages add no visits.
With a non-blocking `LIMIT`, the R-tree descent still completes
and charges all visited nodes/interiors, then storage-key-ordered candidate table point-lookups and
residual work stop at the window. **Narrowings** (gist.md §5/§6): ordinary bounds require a constant
query operand; join INL additionally admits a bare earlier-sibling operand;
`range_ops` accelerates `&&`/`@>` (an empty `&&` query is provably empty → 0, an empty `@>` query falls
back to the full scan); the scalar `=` opclass accelerates `=` over the **fixed-width** keyables and is
the **fallback bound** — a `col = const` over a PK or B-tree-indexed column takes the cheaper bound, so
the GiST `=` block fires only when a GiST index is the column's only index. A **GiST-bounded
`UPDATE`/`DELETE`** accrues this same block in place of its full-scan block (the scan-bound precedence
PK → ordered index → GiST → GIN), plus the edit traversal above.
The **`EXCLUDE`-constraint conjunction probe** (gist.md §7, GX3) likewise runs on the
(trusted) write path inside the two-phase INSERT/UPDATE pass and is **unmetered** — like the
UNIQUE/FK duplicate-and-existence probes (the descent over the backing multi-column tree, the leaf
recheck, and the in-batch pairwise check accrue no cost), since a write is not the untrusted
surface. `ALTER TABLE … ADD CONSTRAINT` is different: its validation scan can be driven over an
arbitrarily large existing table by one DDL statement. Its self-referential FK candidate loop and
EXCLUDE unordered-pair loop charge one **`constraint_check`** before each candidate comparison and
guard immediately. Thus the reported cost includes the actual potentially quadratic work and
`max_cost` bounds it before the comparison runs. Non-self FK validation retains the existing bounded
index probe. **DDL cost:** `CREATE INDEX … USING gist` charges its build scan (`page_read` × the table
node count + `storage_row_read` per row + the bounding-key work); an empty table charges 0,
`DROP INDEX` charges 0.

### `index_fetch` — a point descent to one table row

A secondary B-tree, GIN, or GiST scan finds a candidate in the index and then locates the table row
by a fresh root→leaf descent on its storage key. **`index_fetch`** (weight 32,
[schedule.toml](../cost/schedule.toml)) fires **once per table row so fetched**, beside that
descent's `page_read`s and the row's `storage_row_read`. It is charged at exactly the point the
fetch's `page_read`s are: inside the scan's up-front block for an eager gather (index
key set, GIN, GiST, an UPDATE/DELETE/MERGE target, a keyed referential action's child
gather through a child index), or with each fetched row's point-lookup block on a
streaming path (a SELECT over a single B-tree interval including an index-nested-loop
probe, a LIMIT-pulled bound, the secondary-index `ORDER BY` walk).

A **PK point descent** is the same work and charges it too: a read of the table's own B-tree over one
whole storage key (`lo = hi`, both inclusive — every PK column fixed by an equality) fires
**one `index_fetch` per descent**, whether or not a row is there, beside that descent's `page_read`s.
That is a PK point bound (`WHERE id = 5`, a composite PK with every member fixed), each point interval
of a PK interval set (an `IN` list, `= ANY`, an OR of whole-key equalities, a composite tuple set
whose members are all points), and each probe of a correlated PK point bound (an index-nested-loop
inner, a MERGE target probe, a correlated subquery). It is charged where that descent's page block
is: up front for an eager gather, with each interval a streaming scan starts. A PK range interval —
including adjacent fixed-width points the interval set has merged into one range — a composite-PK
prefix bound, and a full scan charge none: each is one descent amortized over the rows it walks.
A point descent into a table whose B-tree is **one leaf** (height 0 or 1: the root is its only node)
charges none either: it reads the one page a full scan reads, and its binary search in that leaf
costs less than the scan's per-row decode and filter. The height is the tree's at the moment of the
charge — the same skeleton fact the descent's `page_read` count uses — so every core agrees.

It does **not** fire for a GIN/GiST full-scan fallback, a keys-only probe (the FK existence probe,
UNIQUE/EXCLUDE checks, a keyed referential action's prefix probe of the child's PK — unmetered or a
prefix range), a provably empty bound (it reads nothing), or a candidate or interval a LIMIT never
reaches.

For [repeated indexed joins](layout-classes.md#common-aggregate-consumer),
count logical descents even when an execution reuses a verified leaf
or position. The same applies to the index interval's overlapping
pages and each admitted row. Physical reuse changes neither the cost
schedule nor the reported probe count.

**Why a separate unit.** `page_read` and `storage_row_read` price a row read by a full or PK-range
scan and a row point-fetched through an index almost alike (1 + its share of a leaf, versus 1 +
`table_height`), but the wall-clock cost is not alike: a scan amortizes one leaf decode over every
row of the leaf, while a fetch pays a whole descent — binary searches at every level and a leaf
decode — for one row. Measured on a 1M-row table (Rust core, data resident), a fetched row cost
about 1.1 µs against about 50 ns for a scanned-and-filtered row, so the estimator, which minimizes
exactly the metered units ([estimator.md](estimator.md) §2), chose a secondary-index range up to
~50% selectivity, 2–20× slower than the full scan it rejected. With `index_fetch` at 32, a
`count(*)` range breaks even near 8% selectivity. The weight is the tuning knob
(§2: a data-only change); it is not a wall-clock promise.

**Why PK points too.** A PK point lookup pays the same whole descent for one row. Priced by
`page_read` alone, a large PK `IN` list or a PK index-nested-loop inner looked far cheaper than it
runs against a full scan or a hash join. With every multi-level point descent at 32, point sets and
index-nested-loop probes compete with scans and hash joins on the same footing as secondary-index
fetches. The one-leaf exemption keeps a lookup on a small table a point descent: there the scan the
fetch would tip the estimate toward measured 20–36% slower than the descent in every core
([benchmarks.md](benchmarks.md) "Cost as a plan input follow-ons", `pk_point_tiny`).

### `collate` — a non-`C` collation's per-code-point sort-key work

A non-`C` collation ([collation.md](collation.md)) orders text by its **UCA sort key** rather than
raw bytes; building that key is per-code-point work the byte comparator does not do. The **`collate`**
unit (weight 1) is charged at the **comparison-operator evaluation** site — the deterministic,
cross-core-identical metering point:

- A collated **ORDERING** comparison (`< <= > >=`, i.e. `RExpr::Compare` whose derived collation is a
  loaded non-`C` table) over two **non-NULL text** operands charges `collate × (codepoints(lhs) +
  codepoints(rhs))` — code points, **not** UTF-16 units or bytes (the cross-core count, collation.md
  §6 / CLAUDE.md §8) — *in addition to* the node's one `operator_eval`. The charge is guarded
  immediately, so a cost ceiling aborts a runaway collated comparison (54P01).
- **`=`/`<>` charge no `collate`** even under a collation: deterministic-collation equality **is**
  byte-identity (collation.md §7), so they take the plain `eq3` path. A `C` / default comparison
  (collation `None`) charges nothing here either. (Both of those paths instead charge `varlen_compare`
  for the byte/code-point scan — the subsection below; `collate` and `varlen_compare` partition the
  text/bytea comparison surface, never both on one node.)
- A **NULL** operand charges no `collate` (the comparison is Unknown before any sort key is built).
- **A collated sort charges `collate` once per row.** A collated `ORDER BY` materializes its
  survivors and sorts them with a **decorate** sorter that builds each row's sort key **exactly
  once** (no `O(n log n)` recompute). Building that key charges `collate` per code point, and the
  sort's comparisons over the decorated keys stay unmetered; every other sort on a collated key does
  the same (§ "`sort_key` / `hash_key`" below, pinned by `resource/key_metering.test`). An **`ORDER BY` *expression* key** (`ORDER BY
  a + 1`, `ORDER BY abs(b)` — grammar.md §10) is the one ORDER-BY cost beyond the scan/produce
  block: its value is **materialized once per pre-sort row** (every post-`WHERE` row in a plain
  query, every group surviving `HAVING` in an aggregate query — *before* `LIMIT`),
  so it charges an `operator_eval` per expression node per row exactly like a projection or filter
  expression. For a plain grouping set, finish HAVING first, then evaluate expressions in
  group creation order and within each group in key order. This fixes error precedence across
  cores when two groups raise different errors. PostgreSQL can visit groups in a different
  order (see `aggregates/ordered_groups.test`). The sort *comparisons* over the materialized
  values stay unmetered. A bare-column key,
  or an ordinal or output name that names a bare-column item, materializes nothing; like every key,
  it is charged by size as the sort receives it (§ "`sort_key` / `hash_key`" below). **Pin
  (artifact).** An ordinal or output name that names an *expression* item (`SELECT a + 1 … ORDER BY
  2`, `… AS k ORDER BY k`) is materialized exactly as if the expression were written as the key: its
  `operator_eval`s are charged per pre-sort row on top of the projection's, an uncorrelated subquery
  in it runs per row (§ "Subqueries"), and an aggregate item is collected a second time
  ([aggregates.md](aggregates.md) §8). Reading the item's projected value would be the less
  accidental behavior.

### `varlen_compare` — a text / bytea comparison's length-scaled byte scan

A comparison node charges **one** `operator_eval` regardless of operand size, but comparing two long
`text` or `bytea` values is **O(length)** work — and an untrusted query can multiply that length work
by **fan-out**: a join or correlated re-scan runs the same comparison `|A| × |B|` times, while the
scan's one-time `value_decompress` / `page_read` paid for each value only **once**. So a flat charge
lets `SELECT … FROM big a JOIN big b ON a.t = b.t` do length × N² comparison work for an N²-flat cost.
The **`varlen_compare`** unit (weight 1) closes that gap — the text/bytea analog of `decimal_work`,
charged at the **comparison-operator evaluation** site (the deterministic, cross-core-identical
metering point, like `collate`):

- A comparison (`= <> < <= > >=`) over two **non-NULL** `text`, two **non-NULL** `bytea`, or two
  **non-NULL** values of one host type ([host-types.md §10](host-types.md): a host value is a `bytea`
  body, its layout class `varbytes`, [layout-classes.md §10](layout-classes.md)) charges
  `varlen_compare × (W − 1)`, where **W = max(1, min(len(lhs), len(rhs)))** — the **shorter**
  operand's length, counted in **code points** for `text` (the cross-core count, **not** UTF-16 units
  or UTF-8 bytes — CLAUDE.md §8) and in **bytes** for `bytea` and a host body — *in addition to* the
  node's one `operator_eval`. A host pair is charged exactly where a `bytea` pair is — every site
  below (`NULLIF`, `GREATEST`/`LEAST`, the `MIN`/`MAX` fold, `width_bucket`'s search, a span atom) —
  and nowhere else (`IS [NOT] DISTINCT FROM` charges no `varlen_compare` for either). The charge is guarded immediately, so a cost ceiling aborts a runaway comparison
  (54P01) **before** the byte scan.
- **Why `min`, not the `max` decimal-compare uses.** A byte / code-point comparison stops at the first
  differing position or the end of the **shorter** operand (equality of unequal lengths is O(1); an
  ordering compare never reads past the shorter string), so `min` is a true upper bound on the work.
  Equally important, `min` keeps a legitimate `WHERE body = $short` against one large-`text` row
  **cheap** (a length mismatch costs ~1), which a `max`-based charge would wrongly inflate to the big
  value's length. Decimal compare uses `max` because magnitude comparison has no length short-circuit;
  the divergence is principled, not an inconsistency.
- **W − 1, like `decimal_work`.** The first unit rides the flat `operator_eval`; operands of ≤ 1 unit
  (one code point / one byte, or an empty string) have W = 1 and charge **nothing**, so small-string
  costs predating this unit are unchanged.
- **It complements `collate`, never doubles with it.** The collated **ORDERING** path (a non-`C`
  collation, `< <= > >=`) charges `collate` and returns *before* this charge, so `varlen_compare`
  covers exactly the rest of the text/bytea comparison surface: **`=`/`<>`** (byte-identity under any
  collation), **`C` / default-collation ordering**, and **all `bytea`** comparison (bytea has no
  collation). The two units partition the surface.
- A **NULL** operand, or a non-`text`/`bytea` pair (integers, decimals — `decimal_work` handles those),
  charges no `varlen_compare`.
- **Comparisons inside one node.** A comparison of two arrays, two composites, or a containment
  operator (`@>`, `<@`, `&&`) is one node over non-text operands: its element and field comparisons
  charge neither `varlen_compare` nor `decimal_work`. **Pin (artifact).** The per-element walk of
  `= ANY` / `= ALL` (over an array or a subquery) and of `IN (subquery)`, correlated or folded,
  charges one `operator_eval` per element compared plus `decimal_work` for a decimal pair
  ([array-functions.md](array-functions.md) §11.4), but **no** `varlen_compare` for a text or bytea
  pair. A literal `IN (list)` desugars to `=` nodes (grammar.md §20), so it charges both. Charging
  `varlen_compare` on every element comparison, as an explicit `=` does, would be the less
  accidental behavior.
- A **sort's comparisons** charge no `varlen_compare`: the unit lives at the expression-evaluation
  site, and a sort instead charges each row's keys once by size (`sort_key`, the subsection below). Pinned cross-core by `spec/conformance/suites/expr/varlen_compare.test`
  (and the join `# cost:` baselines in `joins/inner.test` / `joins/left.test`), with the ceiling-abort
  amplification in `resource/dos_amplification.test`.

### `sort_key` / `hash_key` — per-row key work in sorts, grouping, and dedup

> **Status: implemented** in all three cores (the `resource.key_metering` capability), pinned by
> `spec/conformance/suites/resource/key_metering.test`.

A sort, a grouping or dedup table, and a window's partitioning do work on every row's **key values**
in proportion to their size. The comparisons inside a sort and the probes inside a hash table stay
unmetered (§ "What is NOT metered"), because how many of them run depends on each core's algorithm.
What every core does identically is take each row's keys once, and that is what these units charge.

**Why.** Without these units a value charged once could be sorted or hashed once per row. One
`repeat('a', 1048576)` cross joined with `generate_series(1, 20000)` charges its million bytes once
(`scalar_byte`, §8.1), but a sort or `DISTINCT` over those rows reads the value in every row: measured
before this rule, the Rust core spent 9 s sorting them at a cost of 1.1 million, and a collated sort of
a 64 KiB value over 2000 rows took the Go core 6 s at a cost of 73,540. The work grew with rows ×
value length while the cost grew with rows + value length, so `max_cost` did not bound it. Charging
each row's key size closes that: a sort makes `O(log n)` comparisons per row, each reading at most
the key, so its comparison work is within a `log n` factor of the charge; a hash table reads each key
once per insert or check.

**The measure.** A key value is measured by **`payload(v)`**, the shared logical size of the
query-memory account ([memory.md](memory.md) §3): UTF-8 bytes for `text`, `json`, and `jsonpath`;
bytes for `bytea`; 4 bytes per base-10⁴ digit group for `decimal`; the recursive container measures for arrays,
composites, and ranges; `value_bytes(v) − VALUE` for `jsonb`. NULL and every fixed-width type measure
**0**, so integer, date, timestamp, uuid, and boolean keys charge nothing and their costs do not
change. The value is measured as the operator compares it: a large value the operator reads is
measured fetched. Every core already computes this measure, pinned by
`spec/cost/memory_sizes.toml`.

**Sorts.** Every row a sort **receives** charges, for each sort key in key order:

- a non-NULL key under a non-`C` collation (a collated `text` or `text[]` key, the keys a sort
  decorates with their UCA sort key): **`collate` × the code points of the text** (for `text[]`, of
  its non-NULL elements), the same per-code-point unit a collated comparison charges. It charges no
  `sort_key` as well: `collate` and `sort_key` partition the keys, as `collate` and `varlen_compare`
  partition comparisons;
- every other key: **`sort_key` × `payload(v)`**.

The charge is taken where the row's sort key is built, before the row enters the sort, and each
nonzero charge is guarded at once, so a ceiling aborts (`54P01`) before the sort does the work; a
key that charges nothing adds no guard, so no existing abort point moves. Within a row the keys are
charged in key order, each just before a collated key is decorated, so a decoration error (`0A000`)
and a ceiling abort are ordered the same way in every lane. A blocking `ORDER BY`
builds its keys after every pre-sort row's `ORDER BY` expressions are evaluated (expression keys
charge their `operator_eval`s first, as above), in input order, the order its collated keys are
decorated in. A sort receives every row presented to it, including the rows a top-k heap discards and,
under `LIMIT 0`, every row, so `LIMIT` never lowers the charge. A sort the plan does not perform
receives nothing: an `ORDER BY` served by primary-key or index order (§ "ORDER BY satisfied by
primary-key order", and its index and join variants) and a `DISTINCT` streamed in scan order charge no
`sort_key`.

| Sort | Rows it receives | Keys |
|---|---|---|
| Query `ORDER BY`: the eager sort, the external sorter, the collated survivor buffer, the top-k heap, and the bounded-spill lane | each pre-sort row (post-`WHERE`; in a grouped query each group surviving HAVING; for direct-column DISTINCT only first occurrences reach the sort, as defined in grammar.md §11) | the `ORDER BY` keys |
| A set operation's trailing `ORDER BY` | each combined output row | its `ORDER BY` keys |
| `DISTINCT ON` (unless the scan order serves it, planner.md §4) | each pre-sort row | the `ON` expressions, then the remaining `ORDER BY` keys |
| A window, once per shared partition/sort group with an `ORDER BY` ([window.md](window.md) §5.2) | each input row | the group's `ORDER BY` keys |
| An in-aggregate `ORDER BY` ([aggregates.md](aggregates.md) §22) | each input that passes the aggregate's `FILTER`, as its keys are evaluated (before a `DISTINCT` check) | its `ORDER BY` keys |
| An ordered-set aggregate's `WITHIN GROUP` sort (`mode`, `percentile_disc`, `percentile_cont`) | each retained (non-NULL) input, as it is retained | the `WITHIN GROUP` key, as it is sorted: numeric `percentile_cont` sorts its inputs widened to `f64`, which measure 0 |
| A hypothetical-set aggregate (`rank`, `dense_rank`, `percent_rank`, `cume_dist` with `WITHIN GROUP`) | each passing input, as it is compared with the hypothetical row | the `WITHIN GROUP` key tuple |

Window definitions that share a partition/sort group are charged once for the group, not once per
definition, because they share one sort.

Define `hashWork(n)` as n through eight payload bytes, then
`8 + ceil((n-8)/8)`. Apply independently to each value. Memory reservations
continue to use full payload sizes.

**Grouping and dedup tables.** A key known to have no logical payload needs
neither a size calculation nor a meter call. This includes inline host scalars.
Every row a table **receives** charges **`hash_key` × `hashWork(payload(v))`**
for each of its key values, in key order, before the row is inserted or checked, each nonzero charge
guarded at once:

| Table | Rows it receives | Keys |
|---|---|---|
| `GROUP BY`, once per grouping set (eager and vectorized group tables alike) | each input row, after `WHERE` | that set's grouping keys (the empty set `()` has none) |
| `SELECT DISTINCT` (eager, grouped, and streaming-scan dedup) | each projected row it checks | every projected value |
| A `DISTINCT` aggregate's value set | each input that passes the aggregate's `FILTER` | its arguments |
| `UNION`, `INTERSECT`, `EXCEPT`, and `INTERSECT ALL` / `EXCEPT ALL` | each row of both operands | every output column |
| A recursive CTE's `UNION` | each row of the non-recursive term and of every iteration, before its duplicate check | every column |
| A window's `PARTITION BY`, once per shared partition/sort group with one | each input row | the partition keys |

For a grouping set, use the resolved key positions, including repetitions.
An executor may share a decoded value or a lookup between identical positions.
It still charges the logical tuple, so changing the input path or spilling
cannot change its cost.

`UNION ALL` and a recursive CTE's `UNION ALL` build no table and charge nothing. A set operation
charges every row of its left operand, then every row of its right, before it combines them, on a
meter that starts from the two operands' cost so its guard sees the statement's total; its trailing
`ORDER BY` then charges on the same meter. A recursive CTE charges each row's keys before that row's
duplicate check and guards the CTE's running total. A hash join keeps its
own `hash_build` / `hash_probe` units (§ "JOIN"), which measure the canonical key encoding, and a
`MERGE` that uses the hash join does too; neither is also charged `hash_key`. The window stage charges
a group's partition keys for every row in input order, then its sort keys for every row in input
order, matching when its partition entries and collated decorations are built
([memory.md](memory.md) §6.2, §6.8).

**Spill and lanes are invisible.** Each row is charged once, where it logically enters the operator.
Writing it to a sort run, merging runs, partitioning a hash table to disk, and reading spilled rows
back charge nothing more, so cost stays independent of `work_mem` and of whether an operator spilled
([spill.md](spill.md) §6). A vectorized lane charges exactly what the row-at-a-time path does.

**The estimator** counts `sort_key`, `hash_key`, and sort-site `collate` as zero, as it does
`varlen_compare` and `collate` without admitted value-size facts ([estimator.md](estimator.md) §8), so
these units change no plan and no `est_cost`. A plan the estimator prefers can therefore cost more
in actual units than one it rejected: a full scan and sort of a text column now charges its keys,
while an index walk that elides the sort does not (`query/order_by_index_scan.test`). Pricing them
from analyzed average widths is a follow-on under [estimator.md](estimator.md) §2's rule that a newly
metered event is re-pinned before the estimator counts it.

**Still unmetered, and still open.** The comparisons inside a sort, a hash table's probes and
collision checks, and sort merge passes remain unmetered; the per-row charge bounds them. One
amplifier of the same kind stays open: an index build sorts its entries as unmetered maintenance
(§ "What is NOT metered"). An aggregate `MIN`/`MAX` fold over `text`, `bpchar` or `bytea` was the
other; it is metered since 2026-12 (§ "`decimal_work`", "Aggregate folds").

**Existing costs.** A query that sorts, groups, dedups, or partitions on a variable-width key costs
more under these units. A core that implements them re-pins the affected `# cost:` directives in the
same change (`collation/collate.test`, among others); integer-keyed costs do not move.

**Bounded scan / JOIN — each base table bounded by its own PK predicate.** In a multi-table FROM
each base table is materialized independently (see "JOIN" below), so each is bounded **on its own**
by the WHERE conjuncts on **its** primary key against a const-source — exactly the per-relation form
of the rule above. `SELECT … FROM a JOIN b … WHERE a.pk = 5` materializes a's matching row (a seek)
and full-scans b; `WHERE a.pk = 5 AND b.pk = 10` seeks both. A point-lookup **miss** on a join key
(`a.pk = 999`) materializes **zero** rows for that table, so the nested loop has nothing to drive —
the join collapses to the other tables' scan cost. The bound's source here is a constant
(literal/param/outer). A **cross-relation** `b.pk = a.x` — binding b's key to a **sibling** column's
value per outer row — is the separate **index-nested-loop** bound below. This constant-bound path
takes bounds only from the **WHERE**, never an `ON` (an ON failure NULL-extends rather than drops, so
it is not a post-join filter). **Sound for outer joins:** a non-NULL PK conjunct in WHERE is unknown
for a NULL-extended row, so it discards every NULL-extension of that relation — the LEFT/RIGHT/FULL
join degenerates to INNER on the bounded side, and any surviving output row has that PK in range, so
bounding the table cannot drop it. Gated by `query.join_pushdown`, pinned cross-core in
`spec/conformance/suites/joins/pushdown.test`.

**Bounded scan / index-nested-loop — the inner bound from a sibling column.** The join analog of the
correlated bound below. When a join **inner** relation's **primary key** (or a leading B-tree
secondary-index column) is compared to a **sibling** column of an **earlier** join relation —
`a JOIN b ON b.pk = a.x` (or `<`, `<=`, `>`, `>=`), taken from the join's **`ON`** predicate or the
**WHERE** — that relation is **re-materialized once per outer row** (like a correlated `LATERAL`),
its scan bounded to the current combined left-hand row's sibling value. So the inner **seeks** instead
of full-scanning for every outer row: across N outer rows the inner's `storage_row_read` drops from
`N × |inner|` to `N ×` (rows in range, 0/1 for a point lookup) and `page_read` from `N × node_count`
to `N ×` the access-path nodes — **O(N·M) → O(N·log M)**, the single highest-leverage plan change.
It is the **same bounded-scan mechanism** as the correlated bound below; the only difference is the
source is a *sibling* row column rather than an *enclosing-query* column, so the whole `ON`/WHERE stays
the residual filter (the bound is a **superset** of the matching rows) and the **rows are unchanged** —
only the inner re-scan cost drops. A constant term co-occurring on the same key (`b.pk = a.x AND
b.pk = 5`) rides along and tightens the per-outer seek. It is fully deterministic and byte-identical
across cores (the outer rows, the key codec, and the overlap rule are all shared); a NULL sibling
value gives a 3VL-empty bound (the inner reads nothing). A sibling (or correlated outer) column of
a **promoted** numeric type is converted to the key's type per outer row, as a promoted `= ANY`
element is (above): an integer of another width is range-checked, an integer against a `decimal`
key is the equal decimal, and a `decimal` against an integer key is that integer when it is
integral and in range — otherwise it equals no key, so an equality bound is empty and a range
endpoint is dropped (a wider, still-sound scan; the full predicate is the residual). A float source
of the other width converts the same way (§ "Mixed-width floats"). **Reading the `ON` is sound here** (unlike the
constant path): the inner is re-materialized per outer row, so a LEFT join's NULL-extension is driven
per outer row by whether *its* bounded scan (re-checked against the full `ON`) yields a match — an
empty bound NULL-extends that outer row, exactly as a full scan with no match would. **Gated to the
RIGHT/nullable side of an INNER/CROSS/LEFT join**: a RIGHT/FULL **preserved** side must emit rows that
match *no* outer row, so it cannot be bounded per outer row (it keeps the full scan). For eligible
cost-searched INNER/CROSS islands, INL competes against ordinary and hash alternatives, so a tiny
inner can retain its cheaper ordinary scan. Hard-fenced LEFT shapes retain the staged structural INL
policy, and actual cost honestly reflects that re-scan. Gated by `query.index_nested_loop` and
pinned cross-core in `spec/conformance/suites/joins/index_nested_loop.test` (and it re-pins the affected
`joins/pushdown.test` / `self_join.test` / `comma.test` / `qualified*.test` cross-relation cases).
EXPLAIN surfaces the access path as `Index-nested-loop PK bound` / `Index-nested-loop Index bound`.

The same rule admits **interval and tuple sets with a sibling source** (`query.any_array_point_lookup`,
`query.composite_key_set`): the PK / index interval sets and tuple sets of "OR / IN-list",
"Composite primary keys", and "Multi-column secondary indexes" above, detected over the `ON` and WHERE
conjuncts together, where a source may also be a bare earlier-sibling column — an `= ANY` array
operand (`b.id = ANY(a.ids)`, one point per element of the current outer row's array, a promoted
element type converted as above), an `ARRAY[…]` element, or a member's equality or range source
(`b.tenant = a.tenant AND b.id IN (1, 2)` probes `(a.tenant, 1)` and `(a.tenant, 2)`). Such a set is
an index-nested-loop candidate only when some source is a sibling column; one with constant sources
only is the relation's ordinary once-materialized bound. Its intervals are built per outer row and
charged as the same sum of bounded scans; EXPLAIN shows `Index-nested-loop PK interval set` /
`Index-nested-loop Index interval set`. Pinned in `query/inl_key_set.test`.

The same rule admits **opclass sibling bounds** after the cheaper PK and ordered-B-tree checks:

- GIN `@>` / `<@` / `&&` / array `=` and scalar `= ANY(array)` (and the `jsonb_ops` shapes) evaluate
  an earlier-sibling query operand — the bare column or, with `query.gin_sibling_expression`, an
  expression over earlier-sibling columns (gin.md §6.1) — once per outer row, unmetered, then charge the ordinary posting-list `page_read` + `gin_entry` gather
  and candidate point-lookups for that value.
- single-column GiST range `&&` / `@>` and fixed-width scalar `=` form one query per outer row, then
  charge the ordinary visited-node `page_read` + `gist_descent` + candidate point-lookups. A
  multi-column exclusion GiST is never a read bound.

Every degenerate value keeps the access method's ordinary semantics **per outer row**: a provably
empty value reads nothing, while GIN no-term and GiST empty-containment fallbacks full-scan that inner
once for the current outer row. Candidate rows stay in storage-key order and the complete ON/WHERE is
residual-rechecked; therefore lossy candidates, misses, and LEFT NULL extension are results-identical
to nested loop. An unsupported runtime value yields the specified empty/fallback behavior, never an
unsound prune. A GiST operand must be the bare earlier column; a GIN operand may be an expression
over earlier siblings. The inner's own column and a later sibling are rejected. A usable sibling bound takes precedence over the relation's once-materialized
constant bound; within INL the fixed order is PK → ordered B-tree → GiST → GIN → PK interval set →
index interval set. Gated by
`query.gin_index_nested_loop` / `query.gist_index_nested_loop`, with cross-core costs pinned in the
three `joins/*index_nested_loop.test` opclass suites. EXPLAIN uses `Index-nested-loop GIN bound` /
`Index-nested-loop GiST bound`.

**Bounded scan / correlated — the inner PK bound from an outer column.** A correlated subquery is
re-executed once per outer row (see "Subqueries" below). When its inner query is a **single table**
whose WHERE compares the inner **primary key** to an **enclosing-query column** — `inner.pk = o.col`
(or `<`, `<=`, `>`, `>=`) — the bound's `const-source` is that outer column, resolved to **the
current outer row's value** each time the inner runs. So the inner **seeks** (a per-outer-row point
lookup/range) instead of re-scanning the whole inner table for every outer row: across N outer rows
the inner's `storage_row_read` drops from `N × |inner|` to `N ×` (rows in range, 0/1 for a point
lookup), and `page_read` from `N × node_count` to `N ×` the access-path nodes. It is the **same
bounded-scan mechanism** — the only addition is that the source is read from the outer row rather
than a literal/param — so soundness is identical (the whole WHERE stays the residual filter) and the
**rows are unchanged**; only the inner re-scan cost drops. The bound is still fully deterministic per
`(query, db)`: the outer rows are deterministic, so each per-outer-row bound — and its cost — is too,
and it is byte-identical across cores (the outer value, the key codec, and the overlap rule are all
shared). A NULL outer value gives a 3VL-empty bound (the inner reads nothing). This is gated by the
`query.correlated_pushdown` capability and pinned cross-core in
`spec/conformance/suites/subquery/correlated_pushdown.test`. The join counterpart — an inner relation
bounded by a **sibling** column per outer row — is the index-nested-loop bound above
(`query.index_nested_loop`); a no-PK / no-usable-index inner stays unbounded (a full scan per outer row).

### LIMIT short-circuit — stopping the scan when the window is filled

A `LIMIT` normally windows *after* the scan, so every scanned row pays `storage_row_read` even when
the window excludes it (above). But when the query is a **single table with no blocking operator** —
no join, aggregate, `DISTINCT`, or `ORDER BY` — there is nothing that needs to see all the rows, so
the engine **streams** scan→filter→project and **stops the scan the instant the `LIMIT`/`OFFSET`
window is filled.** This is the engine's first early-out, gated by the `query.limit_short_circuit`
capability.

- **`storage_row_read` counts only the rows actually read.** A full/PK scan reads in primary-key order;
  an ordered-index bound reads index-entry order; GIN/GiST read their storage-key candidate order;
  skipping `OFFSET` passing rows and producing `LIMIT` rows, then **stops** — so it charges
  `storage_row_read` (and the filter's `operator_eval`s) only for the rows up to that point, not the
  whole table. `SELECT v FROM u LIMIT 2` over a 5-row table reads 2 rows, not 5. This is the
  deliberate cost change; it is genuine, not a post-hoc truncation. An ordered B-tree walk never
  faults leaves past the stop point; GIN/GiST complete only their opclass gather and leave later table
  candidates unfetched, so the cost honestly bounds the work (CLAUDE.md §13).
- **OFFSET precedes projection even on a correlated point lookup.** The skipped
  hit incurs its read and residual evaluation only. In
  [the correlated example](../conformance/suites/subquery/correlated_pushdown.test)
  PostgreSQL evaluates a skipped division and raises 22012. jed skips it to
  keep evaluation and charges aligned.
- **Contiguous-bound `page_read` does NOT short-circuit** — it stays the full block (the scan bound's node count
  plus the bound's overflow chain pages and `value_decompress` slabs, charged up front), so a
  `LIMIT` does not lower it. Keeping
  `page_read` the structural count preserves its "logical, buffer-pool-invisible" definition and one
  accrual model across all scans; the row reads are where the early-out shows. (Tightening
  `page_read` to the leaves actually faulted is a possible later refinement; it would only matter
  for a very large multi-leaf table.)
- **A *blocking* `ORDER BY` (or any blocking operator) keeps the full scan.** A sort the scan does
  **not** already satisfy — a non-PK key no index walk serves, or a strict `DESC` PK prefix — must
  materialize every row before windowing, so it charges `storage_row_read` for all of them (the rule
  at the top of this section). But an `ORDER BY` the scan **does** satisfy is *not* blocking: see
  "ORDER BY satisfied by primary-key order" below, which short-circuits exactly like the no-`ORDER
  BY` case. `query/limit_offset.test` pins both sides — `ORDER BY id` (the PK) short-circuits while
  `ORDER BY val` (a non-PK) scans all rows.
- **Composes with every bound kind.** A contiguous PK/index bound short-circuits within its range.
  A canonical PK/index interval set starts disjoint intervals in key order and charges an interval's
  page block only on first pull; once the window fills, later intervals are neither started nor
  charged. GIN/GiST still complete and charge candidate gathering, but stop candidate table fetches.
- **ORDER BY compatibility is structural.** PK bounds, PK interval sets, and storage-key-sorted
  GIN/GiST candidates can serve matching PK order (including reverse iteration). An ordered-index
  bound/set can serve the same index's order, walked forward or backward.
  This includes forward PK order when a [single equality prefix fixes every index element](indexes.md#equality-prefixes-and-extrema).
  The bound pays its usual interval block and per-entry work, with no sort charge.
  Any other ORDER BY is blocking and retains the eager materialize
  + sort path.
- **The rows are identical** to the eager path: the `offset..offset+limit` slice of the chosen
  access path's filtered order. With a compatible `ORDER BY`, that is the requested order. Without
  `ORDER BY`, the result set is SQL-unspecified (CLAUDE.md §8), but all cores make the same
  deterministic access-path choice and order.

`query/limit_offset.test` pins the full/PK cases; `query/bounded_limit_streaming.test` pins ordered
index, interval-set, GIN, GiST, compatible-order, and blocking-order cases cross-core.

### LIMIT across one inline relation

A finite outer LIMIT can bound the work **inside** a derived table or inline CTE.
This lets a small prefix avoid both the cost and the memory of a complete intermediate.
Apply this rule after planning and pushdown, under all of these conditions.

- The consumer is a SELECT with a LIMIT and no ORDER BY. Its sole input is a
  non-lateral derived SELECT or a single-reference inline CTE planned at the reference
  ([cte.md §3](cte.md)), including the single-reader MATERIALIZED fence there.
  There is no separate scan-pushed relation filter. Use the
  residual WHERE, so a predicate moved into the body runs only there.
- The producer reads one base table through a full scan or one contiguous primary-key
  bound. Its optional ORDER BY must be served by primary-key order in either direction.
  It can have its own WHERE, OFFSET and LIMIT.
- Neither block has a join, grouping, aggregate, window, DISTINCT (including ON),
  nearest scan or proven WHERE contradiction. Both blocks' filters and projections
  must pass the aggregate attempt's discard-safety test and contain no host kernel
  calls. This keeps volatile effects and batched host calls on their existing paths.

The consumer opens the producer on demand. Outer LIMIT 0 skips producer setup
including its block-local bound initializers and page block. Earlier planning and
statement initialization still apply. On open run the producer's bound initializers
and charge the usual full contiguous scan block, even for an inner LIMIT 0.
Use one running meter. Each input row takes the streaming scan checkpoint,
storage charge and WHERE. After the inner OFFSET, charge inner `row_produced` and
evaluate **all** producer projections in order, even on rows the consumer rejects.
Apply the residual filter, count passing rows towards the outer OFFSET, then take
the output checkpoint, charge outer `row_produced` and project. Stop before the next
read at either limit or on cursor close. There is no `cte_scan_row` or second
charge for the producer total. Only reached evaluations can raise row errors.
A consumer error can consequently precede an error in a later producer row.

ANALYZE uses the same pulls. The producer subtree includes only its own work,
the relation node includes that producer total, the consumer Filter adds its
predicate work and Limit includes output work. The plan and estimates are unchanged.
See `subquery/pipeline.test`.

### Whole-table aggregation across one inline relation

A whole-table aggregate can consume the same single-use producer as the
[LIMIT pipeline](#limit-across-one-inline-relation). It needs the producer's
complete output but only one group of running values. Apply the same producer,
reference, pushdown and consumer WHERE restrictions. Replace the outer LIMIT
requirement with one empty grouping set, no grouping keys or `GROUPING()`,
and at least one aggregate, all eligible under the columnar aggregate operand
rules ([memory.md §5.4](memory.md)). This admits plain COUNT, SUM, AVG, MIN
and MAX, including safe expression operands. The consumer has no joins, DISTINCT,
windows or proven contradiction. Its final projection must contain no host
kernel calls. Projection, HAVING, ORDER BY and the window of result rows
follow the ordinary post-aggregation rules.

Open and charge the producer as above, then reserve the empty group before
reading any rows. Even an outer LIMIT 0 windows the **result**, so aggregation
runs to completion or error. For each inner output apply the residual WHERE.
For each survivor take the fold checkpoint and, in aggregate list order,
evaluate any aggregate `FILTER` as a Boolean value. Only for an accepted
input charge `aggregate_accumulate`, evaluate the operand if present and
update that state. An unfiltered aggregate accepts every survivor. Apply
this order before reading the next row, including on reverse scans. Thus an
operand error can precede an error in a later producer row. A speculative batch
may commit only if it preserves this order of observable effects. On an
expression trap continue in order from the first uncommitted input,
consuming any callback answers already available for those positions.

Finalize even on empty input, release the group entry, then admit its synthetic
row. ANALYZE attributes producer and filter work as above. Aggregate includes
the folds, finalization and HAVING. No intermediate result or spool is charged.
See `subquery/pipeline_aggregate.test` and `subquery/pipeline_aggregate_limits.test`.

### GROUP BY across one inline relation

Use the [inline aggregate](#whole-table-aggregation-across-one-inline-relation)
rules with one nonempty grouping set in synthetic key order, no `GROUPING()`
and the columnar key eligibility of [memory.md §5.4](memory.md). Check
bare keys against the producer's resolved output types. This avoids retaining
an entire scan when only the groups need to survive.

Start with no groups. At each survivor's fold checkpoint evaluate key
expressions in grouping order, charge hash work on the tuple, then find or
reserve the group before the first operand. Fold in aggregate order and
complete any hand-over before pulling again. This fixes the precedence of
key, reservation and operand errors relative to later inputs. A speculative
batch must also preserve the first key representative, each group's input
order and the reservation sequence. Resume ordered pulls at the first
uncommitted row if the batch could cross a spill or error boundary.

Charge `state_entry` for the inline map at handoff to finalization.
An operand error before handoff still pays for the reached scan,
projections, keys, filters and transitions. This includes the failing
operand and excludes later positions in its window. A materialized
reader follows the ordinary buffered schedule instead. Its input is
already charged, including any filtering projection, and it owes
`state_entry` for the groups admitted before the error, including a
new key on the failing row. These charges affect the remaining session
budget. See `session/lifetime_aggregate_jed.test`.

Finalize groups in creation order. Empty input gives zero groups. Use the
ordinary grouped HAVING, sort, result window and ANALYZE attribution in
both resident and spilling execution. No input spool is needed.
See `subquery/pipeline_group.test` and `subquery/pipeline_group_limits.test`.

### Chains of inline relations

The three rules above compose through any number of single-input filter
and projection SELECTs. This lets multiple transformations share a scan
without retaining their intermediate results. Test the entire path from
the consumer to the base scan after planning. Each edge must be an
eligible non-lateral derived SELECT or single-reference inline CTE with
no separate scan-pushed filter. Each intermediate block follows the
LIMIT producer restrictions except that its input is another such edge
and it has no ORDER BY. Its LIMIT and OFFSET are optional. Only the
base scan may supply PK order. A barrier ends eligibility for this
consumer. Independently eligible subplans can still pipeline.

Open as for one edge. Run block-local bound initializers from the
outermost producer inward, then charge the scan block once, even for a
zero intermediate limit. A non-aggregate outer LIMIT 0 skips the entire
open. Keep the declaring outer frame at each CTE edge. Start each
producer with its own window. For each projected scan row, visit the
intermediate blocks from inner to outer. Apply the residual WHERE once,
skip the block's OFFSET among passing rows, then take the output checkpoint,
charge `row_produced` and evaluate all projections left to right. Count
that output against this block's LIMIT even if a later block rejects it.
Finish the current row through the consumer before pulling another.
Any exhausted producer stops all further reads. Aggregate result windows
still apply after finalization.

ANALYZE records a frame per block. Its relation includes the complete
child cost, Filter adds the local predicate work and the root includes
the block's projections. A speculative batch commits all window positions
together with the scan and the folds. On a trap or spill boundary resume
from the first uncommitted row with every window intact, including
answered callback positions. See
`subquery/pipeline_chain.test` and `subquery/pipeline_chain_limits.test`.

### GiST distance ordering

A [nearest scan](gist.md#62-host-distance-ordering-knn) charges for the
nodes it visits, lower bounds it evaluates, candidates fetched and exact
distances rechecked. It can stop when all pending bounds exceed the worst
retained distance. An unfilled window may also read the table in storage
order for NULL distances. The visit, memory and guard order in gist.md §6.2
applies in every core regardless of page residency.

### Blocking ORDER BY + LIMIT — bounded top-k, unchanged cost

When an ORDER BY remains blocking but a plain SELECT has a constant LIMIT, the planner records
`K = OFFSET + LIMIT` (checked in i64; `LIMIT 0` records K=0). The executor retains the best K rows
with the exact ORDER BY comparator plus input position as a stable tie-break, then sorts only those
rows. The full-drain cost stays the same:

- the blocking scan still reads and filters every input row, so `page_read`, `storage_row_read`, and
  filter/operator costs are unchanged;
- every expression ORDER BY key and collated sort-key decoration runs at its former pre-sort point,
  including on LIMIT 0, so trapping errors and their preceding cost are unchanged, and every row's
  key charge (§ "`sort_key` / `hash_key`") is taken whether the heap keeps the row or not;
- only the windowed rows are projected and charged `row_produced`, exactly as before; heap and sort
  bookkeeping remain unmetered;
- for a single-table streaming sort without a filter or collation and with
  positive K, charge structural pages and point fetches up front. Charge
  touched overflow pages and decompression slabs for each admitted row
  immediately after `storage_row_read`. Check a nonzero charge before
  resolving the payload. This includes losers and continues after a handoff.
  Inline bare values cost zero. This schedule avoids walking the table twice
  and lets a small cost ceiling stop a large scan early.
- a full heap can reject a strictly worse leading integer before reconstructing
  inline payloads when all keys have zero variable cost and the filter has
  already passed. A tie still needs the remaining keys. Keep this optimization
  with both cost and memory limits enabled, including for variable payloads
  ([spill.md §4.1](spill.md#41-bounded-top-k-before-spill)).
- DISTINCT, aggregate/group, window, set-operation and checked-K-overflow
  keep their full/external sorter.

The capability is `query.order_by_topk`; `query/order_by_topk.test` pins values, errors, and zero
cost drift, while `query/order_by_topk_explain.test` pins the physical gates. The spill/no-spill
boundary is an internal per-core unit test because temporary run files are not SQL-observable.

### ORDER BY satisfied by primary-key order — eliding the sort

An `ORDER BY` is normally a **blocking** operator: the engine must read every row, sort, then window
(the rule at the top of this section). But when the requested order is *already* the order the scan
produces, the sort is a no-op and is **elided** — the scan streams rows straight to the window, and
(with a `LIMIT`) short-circuits exactly like the no-`ORDER BY` case above. Gated by the
`query.order_by_pk_scan` capability.

The base-table scan walks the table tree in **storage-key (primary-key) order** — **forward** for an
`ASC` order, **backward** (a reverse scan) for a `DESC` one — so an `ORDER BY` is satisfied by the
scan when it is a single-table, non-aggregate, non-`DISTINCT` `SELECT` whose `ORDER BY` keys are a
**prefix of the PRIMARY KEY columns** (in key order), each:

- **all one direction** — every PK-prefix key `ASC` (a forward scan) or every one `DESC` (a reverse
  scan); a *mixed* `ASC`/`DESC` order is no single scan direction and keeps the blocking sort. The
  direction is taken from the first key.
- sorting by the **same order the stored key realizes** — for a collated key, the column's frozen
  collation (the tree stores the UCA sort key, so its byte order *is* the collation order —
  [encoding.md §2.12](encoding.md), [collation.md §8](collation.md)); a mismatching explicit
  `COLLATE` keeps the blocking sort. A **version-skewed** collated key (collation.md §12) is never
  used for order — the stored keys are at the file's pinned version, so the scan order would be wrong
  for the loaded one; it keeps the blocking sort, which recomputes against the loaded collation.

The PK columns are `NOT NULL`, so a key's `NULLS FIRST|LAST` is a no-op (no NULLs to place).

**Coverage differs by direction**, because the eager sort the scan replaces is a **stable sort that
breaks ties in input = PK-ascending order**:
- **`ASC` (forward)** admits a strict **prefix** of the PK — its remaining PK columns tie-break
  ascending, exactly the input order the stable sort preserves, so the forward scan's continuation
  matches — *and* an order that runs **past** the full (unique) key, whose extra keys are redundant
  (no ties remain).
- **`DESC` (reverse)** requires the **full PK** (the order is at least as long as the key). A strict
  `DESC` prefix of a *composite* PK would have the eager sort break ties in PK-**ascending** input
  order, which a reverse scan inverts — so reverse is restricted to the unique full key, where no
  ties remain. (An order running past the full `DESC` key is still fine — the extra keys are
  redundant.)

- **Cost — no `LIMIT`.** The scan reads every row either way. Eliding the sort removes its per-row
  work and any key payload charge (§ "`sort_key` / `hash_key`"). `query/order_by_pk_scan.test` pins
  the composite-key order.
- **Full window stage.** A window can retain this order through plain `DISTINCT`, including when it
  must read the whole input ([window.md §5.2](window.md)). Only the final sort charges disappear.
  The short-circuit below requires the additional conditions in [window.md §5.2a](window.md).
- **Cost — with `LIMIT`.** The deliberate change: the scan short-circuits once the window is filled,
  so `storage_row_read` (and the filter `operator_eval`s) drop to the rows actually read — a top-N
  early-out, the same drop as the no-`ORDER BY` `LIMIT` short-circuit. A **reverse** scan
  short-circuits identically, reading from the **high end** of the key (the leaves past the stop
  point — here the *low* keys — are never faulted). `query/limit_offset.test` pins `ORDER BY id
  LIMIT 2` and the full-PK `ORDER BY id DESC LIMIT 2` at the same short-circuited cost (and the
  non-PK `ORDER BY val LIMIT 2` at the full-scan cost, the contrast); `query/order_by_pk_scan.test`
  pins the composite-PK `ORDER BY a DESC, b DESC LIMIT 2` reverse scan and the strict-prefix
  `ORDER BY a DESC` that does *not* qualify.
- **The collation payoff.** A collated PK (or any collated key the scan walks) is stored in collation
  order, so a collated `ORDER BY` is satisfied **without** the in-memory collated decorate-sort (and
  with **no** `collate` units — there is no ordering *comparison*, just the scan emitting in stored
  order). This holds in **both directions**: a reverse scan of a collated key emits reverse-collation
  order. `collation/collated_pushdown.test` pins `ORDER BY name LIMIT 2` and `ORDER BY name DESC
  LIMIT 2` over a `unicode` PK.
- **Composes with the PK bound** the same way the `LIMIT` short-circuit does: a `WHERE pk <range>`
  range walk is already PK order (forward or reversed), so the bound narrows *which* rows are scanned
  and the `ORDER BY` still streams within it.

Narrowings (each a follow-on optimization slice): `DISTINCT` and multi-table joins keep the blocking
sort / eager path. **Secondary-index order** is the next subsection.

### ORDER BY satisfied by secondary-index order — the top-N index walk

An **order-only** walk is available when a secondary B-tree satisfies an
`ORDER BY` that the PK scan cannot supply and the query has a `LIMIT`.
The engine walks the index in key order and decodes covered rows directly or looks them up by primary key. This
is the general non-PK (and collated) `ORDER BY` payoff: a `unicode`-collated index is stored in
collation order, so `ORDER BY name LIMIT 10` reads only the first ten index entries and looks up only
those ten rows, with **no** in-memory collated sort and **no** `collate` units. Gated by the
`query.order_by_index_scan` capability.

The index store holds its entries as `(indexed columns, storage key)`, so a forward walk delivers
`ORDER BY <indexed columns> ASC NULLS LAST` (the index stores a `NULL` as the `0x01` tag, which sorts
*after* a present `0x00` — exactly NULLS-LAST), ties broken by the PK suffix — precisely the eager
stable sort's tie-break. It engages when:

- the leading `ORDER BY` keys are **exactly** the index's columns (same count, same order), each
  matching its index element's declared order — **direction and effective NULL placement** (`ASC NULLS LAST`
  for a plain index; `DESC` ⇒ `NULLS FIRST` unless written; [indexes.md §11](indexes.md)), or each
  inverting it (the backward walk below), any further keys being a leading `ASC` PK prefix — and
  sorting by the column's stored key collation (a `Skewed` collated index
  is never walked — the §12 read-safety rule). *Exactly*, because a strict prefix of a *multi*-column
  index would tie-break by the remaining index columns rather than the PK, diverging from the eager
  sort (the composite-PK reverse trap again);
- the table's **PK is fixed-width** (each column's layout class has a constant key width, `interval`
  included — [layout-classes.md](layout-classes.md) §3), so the row's storage key is a known fixed length **peeled off the
  END of each index entry key** (the "key-suffix skip" — this is what lets the indexed column itself
  be variable-width `text`/collated without parsing the index prefix);
- there is a **`LIMIT`**. Without one, walking the whole index + one point lookup per row costs *more*
  than a full scan + sort, so a no-`LIMIT` `ORDER BY` keeps the eager sort.

- **Cost.** The index tree's `page_read` is charged up front as the **full block** (like the streaming
  PK scan — only the per-row work short-circuits). Covered rows pay one `index_cover` and one
  `storage_row_read`. Each other scanned entry charges its table
  point-lookup's `page_read`/`value_decompress` + one `index_fetch` + one `storage_row_read`, with the
  `LIMIT` stopping the walk once the window is filled — so `storage_row_read`, `index_fetch`, and the
  point-lookup `page_read`s drop to the rows actually looked up. `row_produced` and projection `operator_eval`s accrue per produced row.
  The rows match the eager sort exactly. `query/order_by_index_scan.test` pins the top-N, the residual
  filter, the OFFSET, and the no-`LIMIT` / non-indexed-column contrasts that keep the eager sort.

**The backward walk** ([indexes.md §11.1](indexes.md)) serves an `ORDER BY` that inverts every
element's declared order (direction and NULL placement): it walks the index backward by tie group
and forward within each, so ties still break PK-ascending — no reverse-PK trap — and its cost and
estimate are the forward walk's. In either direction the `ORDER BY` may also run past the index
elements into a leading `ASC` prefix of the PK columns (the walk's own tie-break), so `ORDER BY a
DESC, id LIMIT n` walks an `a` index backward. A strict-prefix-of-a-multi-column-index `ORDER BY`
keeps the eager path. A WHERE pushdown bound over this exact index composes with the walk in either
direction (the bounded LIMIT rule above; a key-set bound's probes are taken high to low backward).

### Windowed top-N — a backward window served from the LIMIT prefix

A **window function** is normally a *blocking* operator (it materializes the whole partition — the
"LIMIT short-circuit" note above lists it among the operators that keep the full scan). But when the
window is **backward over the primary-key scan order** and the outer query has a `LIMIT`, the first
`OFFSET+LIMIT` output rows depend only on the first `OFFSET+LIMIT` scan rows — so the stage reads only
that prefix, folds the window over it, and stops. This is the window analog of the `LIMIT`
short-circuit; it matches PostgreSQL/SQLite on `sum(x) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED
PRECEDING AND CURRENT ROW) … ORDER BY id LIMIT 100`, which touches ~100 rows over a million-row table
rather than a million. The full eligibility gate is in [window.md §5.2a](window.md); the cost-relevant
shape is a single-table PK scan, a plain (non-grouped) window, an outer `ORDER BY` the PK satisfies
(`pk_ordered`) with a `LIMIT`, and every window function backward (`row_number`/`rank`/`dense_rank`/
`lag` with a non-negative constant offset, or an aggregate / `first_value` / `last_value` / `nth_value` whose frame end never looks
forward). `cume_dist` / `percent_rank` / `ntile` (need the total partition size N) and `lead` (looks
forward) disable it and keep the whole-table stage.

- **Cost.** `storage_row_read`, the `WHERE`/window-argument `operator_eval`s, `window_result`, and
  `window_frame_step` are charged over the survivor prefix (`min(N, OFFSET+LIMIT)` rows), not the whole
  table; `row_produced` + projection over the emitted rows are unchanged. `page_read` stays the full
  bound block up front (only per-row work short-circuits, like the streaming PK scan). The rows are
  byte-identical to the eager whole-table fold — each emitted row's window value was computed from
  exactly the rows it depends on. `window/topn.test` pins the lowered cost (and the `cume_dist`
  fallback's higher, whole-table cost) cross-core.

Narrowings (each a follow-on): a top-N served by a **secondary index** rather than the PK, a
`PARTITION BY` whose keys are a scan-order prefix, and a fully **pipelined** (non-buffering) backward
window all keep the eager whole-table stage for now.

### `SELECT DISTINCT` — the projection-vs-produce asymmetry

`DISTINCT` ([grammar.md](grammar.md) §11) deduplicates the **projected** output, so it must
project *every* filtered row to compute its dedup key — there is no way to know a row is a
duplicate without evaluating its select list. That splits two charges the un-`DISTINCT` path
keeps together:

- **Projection `operator_eval` is charged per *filtered* row**, not per windowed row — for
  each filtered row, every interior projection node fires once. This is independent of
  `LIMIT`/`OFFSET` and of how many rows turn out to be duplicates; the work is genuinely
  done. (Leaf `column`/constant projections still charge nothing, so a bare-column
  `SELECT DISTINCT a` adds no projection cost at all.)
- **`row_produced` is charged per *emitted* row** — the rows surviving dedup **and** the
  window — unchanged from its "one per row in the result set, post-`LIMIT`/`OFFSET`"
  definition (now also post-`DISTINCT`). So `row_produced` always equals the output row
  count.
- **Dedup charges each checked row's key once** using the hash work of every projected value
  (§ "`sort_key` / `hash_key`"). The set probes themselves stay unmetered, like the `ORDER BY` sort's
  comparisons and the `LIMIT` slice.

For [direct-column DISTINCT](grammar.md#11-distinct) with a blocking sort,
complete all projection and hash charges in filtered input order. Charge
`sort_key` only on the surviving projected tuples, in first-occurrence order,
once per ORDER BY slot in key order. Guard each nonzero charge as usual.
Even LIMIT 0 completes both passes. A duplicate contributes its
hash work and no sort work. An early cost or
memory error in that pass precedes any sort work. Active limits, spill
and EXPLAIN ANALYZE use this same order. All other blocking ordered
DISTINCT shapes charge the sort first on every input.

A consequence worth stating because it is observable and is a cross-core abort-point contract
(§6): because all filtered rows are projected, a projection that traps fires **even under a
`LIMIT` that would exclude the offending row** — *in the eager `DISTINCT` path*.
`SELECT DISTINCT 1/a FROM t LIMIT 1` traps `22012` if *any* filtered row has `a = 0`, whereas
un-`DISTINCT` `SELECT 1/a FROM t LIMIT 1` windows first and does not. The trapping row is
deterministic (primary-key scan order), so all three cores trap identically.

**Exception — streaming DISTINCT without windows.** When the primary-key scan serves the
`ORDER BY` (the `query.order_by_pk_scan` cases above), a `DISTINCT` query without window functions
keeps the first occurrence of each key in scan order. Deduplication preserves that order,
so the sort is **elided**. With a `LIMIT` it therefore **short-circuits a top-N**, exactly like the
non-`DISTINCT` case: projection and `storage_row_read` drop to the rows actually scanned (the trap
consequence above then narrows to *scanned* rows, not *all* filtered rows — `SELECT DISTINCT 1/a … 
ORDER BY pk LIMIT 1` over a `pk`-ordered scan stops after the first distinct row). Without a `LIMIT`
every filtered row is still scanned, projected, and checked for duplicates, so eliding the sort removes
only the sort charges. The rows are byte-identical to the eager `DISTINCT`-then-sort (the deduped set in `ORDER BY`
order). `query/distinct.test`'s composite-PK section pins the streaming top-N (and the reverse-scan
`DESC` variant). A `DISTINCT` whose `ORDER BY` the scan does *not* satisfy — or a no-`ORDER-BY`
`DISTINCT` — keeps the eager project-all-then-dedup path. With a full window,
PK order elides the sort but the query still projects and deduplicates
all filtered rows before slicing ([window.md §5.2](window.md)).

### `SELECT DISTINCT ON` — dedup over the sorted rows, no asymmetry

`DISTINCT ON` ([grammar.md](grammar.md) §11.1) dedups by its `ON` keys, which are sort keys, so
it needs no projection to decide a duplicate. Its charges are the plain `ORDER BY` query's. An
expression key is materialized once per sorted row and charges its `operator_eval`s. The sort charges
each row's keys, the `ON` expressions first (§ "`sort_key` / `hash_key`"); the sort's comparisons and the dedup
compare are unmetered. Projection `operator_eval` and `row_produced` are charged only for
emitted rows, after `LIMIT`/`OFFSET`. A `DISTINCT ON` query never takes the `ORDER BY` top-k.

When a scan yields the effective sort order (planner.md §4) by primary key, by a bounded ordered
index or by an order-only index walk under `LIMIT`, the sort is **elided** and charges no
`sort_key`; each scanned row that passes the `WHERE` is compared with the previous kept row's `ON`
key (unmetered) and, when equal, dropped unprojected. With a `LIMIT` the scan **stops** once
`OFFSET + LIMIT` rows are kept, so `storage_row_read` and the `WHERE` charges cover only the rows
read up to the last kept row; the rows skipped by `OFFSET` are kept but never projected. Rows are
byte-identical to the sort-then-dedup answer. `query/distinct_on_streaming.test` pins the
primary-key, reverse and index-walk cases. Otherwise every filtered row is scanned whatever the
`LIMIT`.

### JOIN — nested-loop and deterministic hash contracts

A multi-table `SELECT` ([grammar.md](grammar.md) §15) is logically left-deep. Nested loop is the
fallback physical operator; an eligible INNER step in a searched P8 island, or the established
authored two-input INNER/LEFT shape, may use the deterministic in-memory hash operator below. Cost
is pinned here because, with no reference implementation, the count is a cross-core contract (§1).

- **`storage_row_read` is charged once per physical row as each ordinary base table is
  materialized** — for non-INL inputs, total = the **sum of admitted table rows**, independent of
  join order or fan-out. Each such row is pulled from its store exactly once (the table is scanned
  into memory in primary-key order); a physical join then reads that **in-memory** buffer, which is
  not a store and charges nothing. An INL relation is deliberately not materialized up front: each
  physical-left row opens its bound and charges the rows admitted by that seek/gather. This keeps
  the existing rule verbatim ("once per row pulled from a
  store, in the executor loop not the storage iterator" — so the Rust lazy-iterator vs Go/TS
  materialized-slice split stays neutralized) and keeps single-table cost identical (one table →
  its cardinality). When a table is **bounded** by a WHERE predicate on its own primary key
  (`query.join_pushdown`, "Bounded scan / JOIN" above), only its in-range rows are materialized, so
  its `storage_row_read` (and `page_read`) is the bounded count, not the full cardinality — a miss
  materializes zero. The bound never changes the result, only which rows are scanned.
- Charge one **`nested_pair`** when visiting a real pair in an ordinary SELECT nested
  loop. Check the budget, charge the pair, then test ON. Count rejected pairs, CROSS products and lateral pairs.
  A LIMIT counts only visited pairs. Neither an unmatched null extension nor an
  empty inner produces a pair. This covers navigating the pair and assembling
  its evaluation context even if there is no predicate. It applies equally to
  streaming, resident and spilled loops. Hash and index nested-loop probes already
  pay for their candidate access and are excluded. MERGE is a separate operation.
  The weight of two covers traversal and row assembly. It is the smallest integral
  weight at which even the five-by-five estimate with one match prefers hashing
  an eight-byte key (74 units versus 75). A 20 × 20 loop with a one-node ON
  costs 1,200 units beyond its inputs.
  With 52 matches on a single eight-byte key, hashing instead costs 488 for build,
  probe, verification and ON. Previously the loop was priced at 400 even though
  both native cores ran the hash join faster.
- **Nested-loop fallback `ON` cost is per candidate combination** — for an `INNER JOIN`, once per
  (running-row × right-row) pair, the `ON` tree's
  interior nodes firing pre-order with `AND`/`OR` short-circuiting left to right, exactly like a
  WHERE. A `CROSS JOIN` has no `ON` and charges no join `operator_eval` (it keeps every pair). So
  `ON` cost is at most |running| × |right| × (interior nodes in the `ON`) — less by the right
  operands a FALSE `AND` / TRUE `OR` left operand skips — deterministic and fan-out-explicit. The
  iteration order — running/left side outer in PK order, right side inner in PK order, left-deep —
  is fixed so the per-combination evals accrue in the same sequence in every core (a §8 surface;
  it fixes the cost-ceiling abort point even though only the total is asserted today).
- [Equality edges](planner.md#331-equality-edges-from-where) moved from
  WHERE incur the ordinary ON charges and no second post-join check.
  For [indexed chains](memory.md#resident-hash-aggregation-and-indexed-join-chains)
  use depth-first probe and ON order. Keep the ordinary checks on each probe
  and candidate. Accumulate work and counts by physical step for native
  profiles and EXPLAIN ANALYZE. At completion, each prefix includes its
  driver, scans and ON work through that step. Capturing a profile does
  not change traversal or require a second execution.
- **WHERE and ON `operator_eval`** are split by the stage-2 pushdown ([planner.md](planner.md)
  §3.2–§3.5). A **scan-pushed** conjunct — single relation, non-trapping (planner.md §3.5), from the WHERE
  on a side no outer join NULL-extends or from an ON on a side its join allows — is charged per row
  its relation delivers: for a base table per row its access path admits (after that row's
  `storage_row_read`; per fetched row of each per-outer-row INL probe), for a derived table, CTE
  reference, SRF, or catalog relation per produced row, after that relation's own charges. It is the
  left-deep AND of that relation's pushed conjuncts (each join's ON conjuncts in join order, then the
  WHERE's), cost-ordered as planner.md §3.0 states; a row it rejects reaches no ON, hash, residual, or row-account work. A
  **body-pushed** conjunct moved into a derived table's body is charged by the body's plan exactly as
  if it had been written in the body's WHERE. A correlated LATERAL body incurs that work per
  left row. A single-use query CTE expanded in a write's source or subquery likewise charges
  the pushed body plan at its reference ([planner.md §3.4](planner.md)).
  Each join charges only its **residual ON** — the
  left-deep AND of its remaining conjuncts, or the original ON when none moved, or nothing when all
  moved — over its candidate pairs. The WHERE **residual** — the left-deep AND of every unmoved
  conjunct in the WHERE's order, or the original WHERE when none moved — is charged per **surviving
  combined row** (post-join); with no residual there is no post-join WHERE charge.
  **`row_produced`** is per emitted output row (post-`LIMIT`/`OFFSET`); the combined row is simply
  wider. The pair charge covers loop control and context assembly. There is no
  additional charge for the physical representation of a combined row.

**Nested-loop worked example.** Tables `a` (3 rows), `b` (2 rows), each small enough to be a single
leaf page; `SELECT * FROM a JOIN b ON a.k + 1 = b.k`, with 2 pairs surviving. The expression key
keeps nested loop. Materialize `a` → 1 `page_read` + 3 `storage_row_read`; materialize `b` → 1 + 2;
the `ON` has two interior nodes (`+`, `=`) over 3 × 2 = 6 candidate pairs → 12 `operator_eval`; no
WHERE; `*` is bare-column projection; 2 emitted rows → 2 `row_produced`. **Total =
(1 + 3) + (1 + 2) + 6 × 2 + 12 + 2 = 33.** A
`CROSS JOIN` of the same tables emits all 6 pairs and evaluates no `ON`: 1 + 3 + 1 + 2 + 6 × 2 + 0 + 6 =
**25**.

**Pushdown worked example.** Add `WHERE a.v > 0` to the INNER join above, where one of `a`'s three
rows has `v ≤ 0` and both surviving pairs pass. The conjunct is pushed to `a`: each of `a`'s 3 rows
charges its one node (3), the rejected row never joins, so the `ON` runs over 2 × 2 = 4 pairs (8), and
no residual remains: (1 + 3 + 3) + (1 + 2) + 4 × 2 + 8 + 2 = **28**. Without pushdown the `ON` would run over
6 pairs (12) and the WHERE over the 2 survivors (2): 4 + 3 + 6 × 2 + 12 + 2 + 2 = 35. Writing the same
conjunct in the `ON` instead (`ON a.k + 1 = b.k AND a.v > 0`) gives the same 28: it is pushed to `a`
([planner.md](planner.md) §3.3) and the join's residual ON is the original 2-node key comparison.

**Nested-loop OUTER joins charge identically — only the produced-row count grows.** `LEFT`/`RIGHT`/
`FULL [OUTER] JOIN` ([grammar.md](grammar.md) §15) evaluate the `ON` over the **same**
`|running| × |right|`
candidate set (so the `ON` `operator_eval` count is unchanged from an INNER join of the same tables);
a row that matches nothing is then **NULL-extended on the absent side and added to the surviving set
without re-evaluating `ON`** — the NULL-extension itself is unmetered, like row concatenation. Those
NULL-extended rows are ordinary surviving combined rows, so they incur residual WHERE `operator_eval` and
`row_produced` exactly like matched rows. For the expression-key example with one match and two
unmatched left rows: materialization is 7, pairs cost 12, ON is 12, and 3 rows emit → **34** (the INNER form emits
one row → **32**; the +2 is the preserved-left rows).

**Deterministic in-memory hash JOIN.** For the established exactly-two-input path, a non-lateral
INNER or LEFT `ON` predicate with one or more same-resolved-type bare-column equalities across the
inputs may build the physical inner and probe the physical outer. P7 made both legal INNER
orientations, INL, and nested loop separate costed candidates. P8 applies the same hash alternative
at an INNER island step when a newly-ready authored `ON` tree supplies equality keys between the
accumulated physical prefix and the appended relation. Every newly-ready tree remains an
authoritative residual recheck in authored order.

Where the hash form is a costed candidate — the two-relation and N-way searches (planner.md §5.3,
§5.4) and MERGE's hash form — the complete newly-ready predicate set must pass the safe-conjunct gate
of planner.md §3.5: every conjunct unable to trap (an ordering comparison, a proven integer `/` or
`%`, a classified function, a proven LIKE or regex, …), because the hash form skips the ON on every
non-candidate pair. A trapping predicate (overflowing arithmetic, a trapping cast or function, a
subquery) retains the nested loop at that step, as do expression keys. The staged fixed choice
(planner.md §4 rule 3), which takes the hash form whenever it applies — an outer join, or an inner
join over a derived, CTE, or SRF input — keeps the narrower leaf gate (each other conjunct an `=` or
`<>` between columns or literals), so it never trades a cheap nested loop for a hash join with a
richer residual. **Cost decision:** a costed hash candidate's residual ON charges its
`operator_eval` (and size-scaled units) on exact-key candidates only, as for the leaf gate; queries
whose ON the wider gate newly admits may now select the hash form when the estimate prefers it
(`aggregates/blocking_spill.test` 484 → 369).
RIGHT/FULL retain their fixed operator. A LEFT step or a join driven by a CTE, derived table or
SRF with a legal index probe now compares that probe with nested loop and eligible hash in
authored order, including fixed steps of a wider join. The winner pays its own existing units,
so a hash build can replace repeated multi-leaf point descents. Keys admit the
existing key-encodable scalars plus scalar-element arrays/ranges; composite and
json/jsonb/jsonpath keys retain nested loop. Equality keys are selected in authored predicate and
source-conjunct order, never map order.

The build table uses the canonical order-preserving key bytes for each component, framed in key-list
order. SQL NULL never matches: every component is inspected and metered, but a tuple with any NULL is
not inserted/probed. Define `blocks(n) = max(1, ceil(n / 4))`. Charge `hash_build` for
`blocks(encoded_key_len)` per selected component of every build row and `hash_probe` the same
per component of every probe row. A NULL or empty component counts as one block. For each bucket entry
charge another `blocks(min(probe_key_len, bucket_key_len))` before comparing the complete
framed keys. Round each component independently during encoding and the whole framed key once
during verification. Physical keys, framing, collision checks and memory charges stay byte-based.

The four-byte quantum reflects native Go and Rust hash-join measurements. Per-byte charges
dominated the cost of repeated fixed-width probes, particularly the taxi dimension joins.
Rounding retains a minimum per inspected part and per collision and scales with long keys.
The build weight is six per block and the probe weight is one. Build work
includes retaining keys and populating buckets. Pricing it like a probe made
selective issue-tracker queries build full lookup tables and more than doubled
native search times. Neither the quantum nor the selected plan depends on
host features or runtime measurements.

The full `ON` predicate is then reapplied to exact-key candidates, charging its ordinary
`operator_eval` and size-scaled comparison units only there. This is a deliberate cost change from
nested loop: the new hash units represent key construction/lookup/collision verification, while
comparisons against provably nonmatching buckets disappear. A guard at each component and bucket
entry makes `max_cost` bound build/probe work deterministically.

Buckets retain physical-build input order and probes consume accumulated physical-left order, so
emitted matches reproduce that step's nested-loop sequence exactly. A LEFT edge remains a P8 hard
fence and keeps its authored unmatched-left behavior (the exactly-two-input legacy hash path keeps
its authored build/probe roles). Hash collisions compare the full canonical bytes before admitting
a candidate, and the executor never iterates the map to emit rows. WHERE, ORDER BY, LIMIT/OFFSET,
projection, and `row_produced` remain downstream and unchanged. The table is deliberately in-memory;
grace-hash spill is the remaining storage slice ([spill.md](spill.md) §7).
A `MERGE` whose target probe would be a full scan uses the same table, with the target as the build
side and the buffered source as the probe side, when its estimate is cheaper ([merge.md](merge.md)
§3, [estimator.md](estimator.md) §9.4).

**ORDER BY satisfied by the DRIVER relation's PK scan order — the join top-N.** The selected
fence-free INNER/CROSS tree preserves its physical **driver** relation's primary-key order through
every left-deep nested-loop, INL, or probe-left hash step. If `ORDER BY` is a prefix of that driver
PK and the query has a `LIMIT`, no sort is needed. The initial N-way executor fully materializes and
joins the selected left subtree, then **stops only the final join step** once the
`LIMIT`/`OFFSET` window is filled. The two-table case is the smallest instance: its left subtree is
just the driver.

**Two-table ordered point probes.** When the outer is an unrestricted base
scan with no pushed filter and the inner is a primary-key point lookup, consume the driver in
forward order only until the window fills. Charge its structural scan work
up front and charge row reads only for visited rows. Misses, NULL keys and
rejected pairs consume no position in the window. Keep scanning after a
miss. Never assume that the requested LIMIT bounds the number of probes.
Use the same schedule with spill enabled and on memory backings. The
unvisited suffix needs neither storage nor cost.

For the remaining shapes, ordinary base inputs and every earlier join step therefore retain their complete work. An ordinary
final inner is still materialized in full. A final hash step builds its complete physical inner,
then may stop `hash_probe`, bucket verification, and candidate `ON` work. With a final
PK/B-tree/GIN/GiST INL relation, the bound opens per materialized-left row; every started bound is
gathered completely in storage-key order, while later bounds never open after the window fills.
The selected order is byte-identical to the blocking-sort result under the gate below. The rule is
gated by `query.order_by_join_scan` plus `query.order_by_join_inl` for the combination and engages
only when:

- the complete physical tree is a fence-free set of non-lateral base relations joined by
  **INNER/CROSS** edges, with a **`LIMIT`**;
- the `ORDER BY` is a **pure prefix of the driver PK** (forward/`ASC`, collation-matching) with **no
  trailing key** — that PK is unique over the driver table but not over join output, so an extra key
  (`ORDER BY a.id, b.x`) is a real tie-break the driver scan order does not satisfy;
- the driver carries **no non-PK bound** (a PK bound / no bound keeps it in PK order); and
- a final INL bound, if selected, emits storage-key order: PK, ordered B-tree, GIN, or GiST.

P8 estimates the stopped final-step work with [estimator.md §8.2](estimator.md): from estimated
post-ON/post-WHERE fanout it computes how many materialized-left rows are needed for
`OFFSET + LIMIT`. Only final candidate visits/ON evaluation, hash probes and bucket verification,
or final repeated INL work are reduced. The entire left subtree, every ordinary base scan, and a
final hash build remain complete, matching the executor rather than assigning an optimistic private
saving.

`joins/order_by_outer_pk.test` pins the top-N (with the ON-eval drop), the OFFSET, the inner-PK-bound
composition, the CROSS form, and the `ORDER BY a.id, b.id` case that finishes all hash probes
before sorting. `joins/order_by_inl_topn.test` pins PK hit/miss/NULL probes, residual rejection, OFFSET,
secondary-index fanout, LIMIT 0, EXPLAIN composition, and the blocking inner-key contrast.
`query/cost_plan_join_p8.test` pins the N-way materialized-left estimate and physical result order.
Narrowings (follow-ons): `DESC` (a reverse driver scan), per-level recursive streaming/discount,
a driver non-PK bound, `LEFT`/`RIGHT`/`FULL`, and `DISTINCT`.

### FROM-less `SELECT` — the virtual row charges no scan units

A `SELECT` with no `FROM` clause ([grammar.md](grammar.md) §34) evaluates its select list over
**one virtual zero-column row**. There is no relation, so **no scan units accrue** — zero
`page_read`, zero `storage_row_read`, zero `value_decompress`. The virtual row then flows
through the ordinary clause rules above: the `WHERE` predicate charges its `operator_eval`s,
aggregation charges `aggregate_accumulate` per (input row × aggregate) over the single row, and
each emitted row charges `row_produced`. So `SELECT 1` costs exactly **1** (one `row_produced`;
a literal projection is a leaf), `SELECT 1 + 2` costs **2**, `SELECT 1 WHERE false` costs **0**
(a constant filter is a leaf and no row is produced), and `SELECT count(*)` costs **2**
(1 `aggregate_accumulate` + 1 `row_produced`). As a set-operation operand, a subquery, or an
`INSERT … SELECT` source it composes by the rules below with no special case.

### `generated_row` — a table function's computed rows

A scalar function in `FROM` charges its ordinary expression cost, then one guarded
`generated_row` per invocation, even when the result is NULL. A correlated call repeats
both charges for each input row.

A set-returning function in the `FROM` clause (`generate_series` — [functions.md](functions.md)
§10, [grammar.md](grammar.md) §35) is a **computed** row source, not a scanned table: it touches
no page and reads no stored row, so it charges **no** `page_read` and **no** `storage_row_read`.
Instead each element the generator emits charges one **`generated_row`**, accrued **at the source**
(before the row enters the join/WHERE pipeline) with a `guard()` first — so a runaway
`generate_series(1, 10^18)` aborts deterministically with `54P01` once accrued cost reaches the
ceiling, **mid-generation**, never materializing the whole series (CLAUDE.md §13). The arguments
are evaluated once up front, each charging its own `operator_eval`. The numeric `generate_series`
([functions.md](functions.md) §10) also charges `decimal_work × (W − 1)` for the bound compare
before each element (guarded) and for the step add after it, W per the compare / `+` rows below;
it is zero for values of at most four aligned digits. So `generate_series(100000.5, 100002.5)`
costs 3 `generated_row` + 3 `row_produced` + 4 compares × 1 + 3 adds × 1 = **13**.

For [streaming lateral aggregation](array-functions.md#9-af3--the-unnestanyarray-set-returning-function)
charge the full scan's structural pages up front from the resident tree.
After each guarded `storage_row_read`, charge that record's touched overflow pages
and decompression slabs from the stored tags. Check any nonzero charge before
fetching or decompressing the array. This avoids a separate unguarded pass to
count the units. The scan owns all of these costs, with the same total as the
ordinary full scan. The generation guard and debit operate on bounded batches
within a single array.

`generated_row` meters **generation**; `row_produced` meters **emission** into the final result.
They are deliberately distinct and **diverge under `WHERE` / `LIMIT`**: a generated row that a
`WHERE` filters out, or that an enclosing join/limit never emits, still charged `generated_row`
but charges no `row_produced`. Worked examples (all asserted in the corpus):

- `SELECT * FROM generate_series(1, 5)` — 5 `generated_row` + 5 `row_produced` = **10**.
- `SELECT * FROM generate_series(1, 5) WHERE generate_series > 2` — 5 `generated_row` + 5
  `operator_eval` (the `>` per generated row) + 3 `row_produced` = **13**.
- `SELECT * FROM generate_series(1, 5) ORDER BY generate_series DESC LIMIT 2` — 5 `generated_row`
  + 2 `row_produced` = **7** (the SRF takes the eager path; its i64 sort key charges no `sort_key`, and the sort's comparisons
  and the limit are unmetered).
- `SELECT * FROM regexp_matches('abc', 'b*', 'g')` — the call node's `operator_eval` +
  `regex_compile` + `regex_step` + the capture arrays' `scalar_byte` (what `regexp_match` charges,
  [regex.md](regex.md) §8c, §8.1 below) + 4 `generated_row` + 4 `row_produced` = **244**.
- `SELECT * FROM t CROSS JOIN generate_series(1, 3)` over a 3-row `t` — `t`'s scan block
  (`page_read` + 3 `storage_row_read`) **+ 3 `generated_row`** (the series is materialized once,
  like any join operand) + 9 `nested_pair` at two units each + 9 `row_produced` for the product.

**A host set-returning function** ([extensibility.md](extensibility.md) §4.2.9) charges the same
unit plus its **declared cost per row** (PostgreSQL's `COST` of a set-returning function is per
row): opening the call charges its arguments, its size-scaled cost and its prepare hook's charge;
each row its kernel returns then charges `generated_row` + the declared cost, guarded, after a
cancellation check before the kernel is asked for it. A lone call with no blocking operator streams,
so under `LIMIT` the rows past the window are never generated or charged: `SELECT * FROM series(1,
10^15) LIMIT 3` over the `layouts` extension's `series` (cost 2) costs 3 × (1 + 2) + 3
`row_produced` = **12** (`types/host_set_returning_jed.test`).

**A host window function** ([extensibility.md](extensibility.md) §4.2.10) charges, per row of its
partitions, `window_result` **plus its declared cost**, guarded before its kernel runs, and **one
`window_frame_step` per argument value the kernel reads** through its window accessor — the first
read of an argument at a row also evaluates the argument there (its `operator_eval`s). Over six rows
the `layouts` extension's `win_row_number()` (cost 1) costs `row_number()`'s 19 + 6 = **25**, and
`win_lag(n)` (cost 1; it reads its offset at every row and its value at the five rows with one
before them) 19 + 6 + 11 = **36** (`types/host_window_jed.test`).

**A host or SQL ordered-set aggregate** ([extensibility.md](extensibility.md) §4.2.11) charges what
an in-aggregate `ORDER BY` charges (aggregates.md §22: each row's keys and aggregated arguments
evaluated and buffered, the group's sort) plus a host aggregate's per-row step cost for each row its
step folds; its direct arguments are evaluated once per group, uncharged as a percentile fraction
is. Over seven rows (two `NULL`) the `layouts` extension's `pct_disc(0.5) WITHIN GROUP (ORDER BY x)`
(strict, cost 1) costs `array_agg(x ORDER BY x)`'s and `percentile_disc`'s 16 + 5 = **21**
(`query/host_ordered_set_jed.test`).

**The catalog relations ride the same unit** ([introspection.md](introspection.md) §5, slices I1 –
I3): `jed_tables` / `jed_columns` / `jed_indexes` / `jed_constraints` / `jed_sequences` /
`jed_types` / `jed_type_fields` are computed relations — rows
derived at execution from the qualified database's pinned catalog snapshot, which is **resident by
construction** ([pager.md](pager.md)'s catalog residency) — so a catalog scan charges one
`generated_row` per produced row (guarded, at the source) and **zero** `page_read` /
`storage_row_read`. This holds regardless of a row's shape: a `jed_indexes` / `jed_constraints` row
carries a `text[]` member-list column, but building that array is part of generating the row (like
the `text` columns) and adds nothing beyond the one `generated_row`. A `jed_columns` row for a view
column is generated after planning the view's body to learn its type (introspection.md §5); that
planning is unmetered like all planning, so the row still costs one `generated_row`. Everything downstream meters as
usual: `row_produced` per emitted row, `operator_eval` (+ `varlen_compare` for a text comparison)
per `WHERE` evaluation, `aggregate_accumulate` per folded row. Worked examples (asserted in
`suites/introspection/`): `SELECT name FROM jed_tables` over 2 tables — 2 `generated_row` + 2
`row_produced` = **4**; `SELECT count(*) FROM jed_columns` over 37 columns — 37 `generated_row` +
37 `aggregate_accumulate` + 1 `row_produced` = **75**; `SELECT name FROM jed_indexes` over 4
indexes — 4 `generated_row` + 4 `row_produced` = **8** (the same for a 4-constraint
`jed_constraints` scan); `SELECT name FROM jed_sequences` over 3 sequences — **6**;
`SELECT count(*) FROM jed_type_fields` over 4 fields — 4 `generated_row` + 4 `aggregate_accumulate`
+ 1 `row_produced` = **9**.

`jed_statistics` uses the same model: one `generated_row` for each collected column summary and no
page/storage-row units. Its values come from the pinned resident snapshot facts, never a collection
scan; `ANALYZE`, below, owns that scan's cost.

### `statistics_value` — deterministic ANALYZE collection

`ANALYZE table [(columns)]` ([statistics.md](statistics.md)) scans each requested column separately.
Each scan charges the ordinary full one-column `page_read`, `storage_row_read`, overflow-page, and
`value_decompress` block. Before hashing/sampling each row it additionally charges
`statistics_value × max(1, canonical_width)`: comparison-key bytes for a distribution-eligible
value, ordinary canonical value-body bytes otherwise, one for NULL. The charge occurs before the
work and guard, so a ceiling aborts at the same value/byte boundary in every core and statement
rollback discards partially collected facts. Sampling/sorting is fixed at at most 30,000 rows, so it
is absolutely bounded and adds no second variable unit.

A term-eligible column — an array with a GIN element type, or `jsonb` ([statistics.md §4.5](statistics.md))
— then charges `statistics_value × max(1, term_bytes)` for each term of the row's GIN term set, in
ascending term order, before counting it. Term extraction is proportional to the value, so this
bounds the counting work the same way.

For an inline `i32` one-column table with `N` rows and `P` B+tree nodes, `ANALYZE t` costs
`P page_read + N storage_row_read + 4N statistics_value`; it emits no result rows and therefore no
`row_produced`. An ineligible NULL value still costs one `statistics_value`.

### `sequence_advance` — a sequence mutation

`nextval('s')` (and, from S2, `setval`) advances a sequence's catalog tuple, more than a pure
value→value map, so it charges one **`sequence_advance`** unit **in addition** to the one
`operator_eval` every function call rides ([sequences.md](sequences.md) §8). The catalog-tuple
read+rewrite is schema-bounded (a fixed `SequenceDef`), so a flat per-call weight is a sound bound;
it keeps a runaway `nextval` (e.g. `SELECT nextval('s') FROM generate_series(1, 10^18)`) bounded by
`max_cost` — the `54P01` ceiling aborts deterministically. `currval('s')` reads only per-session
state and charges nothing beyond its `operator_eval`. Worked example:

- `SELECT nextval('s')` — 1 `operator_eval` (the call) + 1 `sequence_advance` = **2** (plus 1
  `row_produced` for the result row).

A correlated SRF argument (`generate_series(1, o.n)` inside a subquery) re-evaluates its arguments
and re-generates per outer row, exactly like a correlated subquery's inner re-scan (the Subqueries
subsection) — so the generated rows accrue per outer row.

### `cte_scan_row` — a materialized CTE's buffered rows, and the inline path

A common table expression ([cte.md](cte.md)) is a named, statement-local relation backed by a
planned query. jed evaluates it by PostgreSQL's **hybrid rule**, and the rule *is* the cost
contract: it decides whether a CTE's body runs once-and-is-buffered or runs in place.

- **Inlined** (referenced exactly once, not `MATERIALIZED`): the body runs **in place** at the
  FROM position, like a derived table. It charges exactly its **intrinsic** cost — the
  `page_read` / `storage_row_read` / `operator_eval` / `generated_row` / `row_produced` its plan
  accrues — once per scan of that relation. Under a correlated subquery it re-runs per outer row
  (the body re-executes), exactly like an inlined subquery's inner re-scan. No new unit; a single
  reference costs the same as writing the body inline. A **derived table** (`FROM (SELECT …) AS t`,
  [grammar.md §42](grammar.md#42-derived-tables-from--query_expr--as-t)) takes this same inline path
  — it has no name to reference twice, so it is always inlined and never charges `cte_scan_row`.
  A **view reference** is that derived table, `( <definition> ) AS <label> ( <columns> )`, so it
  costs exactly the same and adds nothing for the view itself ([views.md](views.md) §4). `CREATE
  VIEW` and `DROP VIEW` cost zero, like the other DDL.
- **Materialized** (referenced ≥ 2 times, or `MATERIALIZED` outside the
  [single-reader fence](cte.md) described above): the body runs **once**, accruing its
  full intrinsic cost into a row buffer, and **each reference** charges one **`cte_scan_row`** per
  buffered row — accrued **at the source** (before the row enters the join/WHERE pipeline) with a
  `guard()` first, so a runaway scan aborts `54P01` deterministically. The buffer is a computed
  source, not a table store, so a buffer scan charges **no** `page_read` and **no**
  `storage_row_read` — the `generated_row` precedent: stored tables charge page+row, computed
  sources charge their own per-row unit.

`cte_scan_row` meters a **buffer read**; `row_produced` meters **emission** into the final result —
distinct and divergent under `WHERE`/`LIMIT`, like `generated_row`. The whole formula:

> `cost(WITH … main) = Σ_referenced cost(body, once) + Σ_each_materialized_reference (|buffer| ×
> cte_scan_row) + cost(main pipeline)`

A CTE **body is a query** — it runs through the ordinary query pipeline, so its result rows charge
`row_produced` exactly as a scalar subquery's folded result does (the Subqueries subsection: a
`(SELECT max(k) …)` charges `row_produced` for its one result row). The outer query then charges
`row_produced` again for **its** final rows. This layering is deliberate and deterministic — an
inlined CTE costs *more* than the same query written without the `WITH`, by the body's
`row_produced`; jed's cost is its own cross-core contract, not PG's. An **unreferenced** CTE is
planned and type-checked but **not executed** — it adds **0** exec cost. A CTE referenced *k* times
(materialized) charges its body cost **once** but `k × |buffer|` `cte_scan_row`. Worked examples
(asserted in the corpus), over a 3-row `t` whose B-tree is a single node:

- `WITH c AS (SELECT * FROM t) SELECT * FROM c` — **inlined** (one reference): body = `page_read`
  (1) + 3 `storage_row_read` + 3 `row_produced` = **7**; the outer scans the computed relation `c`
  (no store, no `cte_scan_row`) and emits 3 rows = 3 `row_produced`. Total **10**.
- `WITH c AS (SELECT * FROM t) SELECT * FROM c a CROSS JOIN c b` — **materialized** (two
  references): body once = **7**, then `(3 + 3) × 3 = 18` units of `cte_scan_row` for the two buffer scans,
  then 18 units for nine pairs and 9 `row_produced`. Total **52**.
- `WITH c AS (SELECT * FROM t) SELECT 1` — `c` unreferenced: **0** cost for `c`; only the
  FROM-less `SELECT 1` (1 `row_produced`). Total **1**.

The materialization runs **between plan and exec**, accruing into the **running statement cost** (a
seed carried forward, the same accrued-seed mechanism set operations use below) — never a per-CTE
meter that resets the ceiling, so the `54P01` abort point during materialization is cross-core
identical (CLAUDE.md §8/§13). When parts execute on separate meters,
check the accumulated statement cost after each completed binding and
when combining the primary result, before returning rows or committing
writes. For writable WITH also check before and after deferred foreign-key
work. This closes a gap where several individually affordable parts
could complete at or above the ceiling. Within each part its ordinary
guards remain in force. These boundary checks add no session charge.

A **data-modifying CTE** ([writable-cte.md](writable-cte.md)) charges no new unit: it accrues its
**intrinsic DML cost** once into the running total (the rows it scans / its expressions / one
`row_produced` per `RETURNING` row — exactly a standalone `INSERT`/`UPDATE`/`DELETE`), and each
reference to its buffer charges `cte_scan_row` per buffered row, like any materialized CTE. It is
**always** materialized and runs to completion (even unreferenced — its scan/write-validation cost
still accrues, so a side-effect-only one is not free); the meter stays continuous across every
sub-statement of the `WITH`, so a `54P01` ceiling trips at the identical accrued cost in every core.

### Set operations — `lhs + rhs`, plus the combine's keys

A set operation ([grammar.md](grammar.md) §25) — `UNION`/`INTERSECT`/`EXCEPT`, each with an
optional `ALL` — combines the result sets of two operand queries. Its cost is the **sum of the
operand costs plus the combine's key charge**:

> `cost(a ⊕ b) = cost(a) + cost(b) + keys(a ⊕ b)`

where `keys` is `hash_key` × the hash work of every output column of every row of both operands for
`UNION`, `INTERSECT`, `EXCEPT`, `INTERSECT ALL`, and `EXCEPT ALL` (§ "`sort_key` / `hash_key`"), and 0 for `UNION
ALL`, which builds no table. It is 0 whenever every column is fixed-width.

Each operand is a full `select_core` (or a nested set operation) run through the ordinary query
path, so it **already** charges `storage_row_read` per scanned row, the `operator_eval`s of its
own clauses, and `row_produced` per row it emits (its *pre-combine* output). The set-operation
layer then consumes those materialized rows and does **only set-membership work** — match rows by
the NULL-safe value-canonical key, take the multiset union / intersection / difference, emit the
representative rows. Beyond each row's key charge that work is **unmetered**, exactly like
`DISTINCT` dedup (above), the `ORDER BY` sort's comparisons, and the `LIMIT`/`OFFSET` slice. A set
operation's trailing `ORDER BY` charges its keys like any sort (`sort_key`), and its `LIMIT`/`OFFSET`
is unmetered (§ "What is NOT metered"). The integer→`decimal` and
`f32`→`f64` value conversions that type unification may apply before keying (grammar.md §25) are
structural, like a JOIN's NULL-extension, and charge nothing — as do the same conversions on a
`VALUES`-body column, and an array's element-wise conversion to the common array type at any
common-type site ([types.md](types.md) §4). (A `CASE`/`COALESCE`/`GREATEST`/`LEAST` mixed-width float arm, and an `f32` element of a flat
`ARRAY[…]` of `f64`, is instead wrapped in an ordinary `f32 → f64` cast, whose `operator_eval` is
charged when that arm or element evaluates.)

The output count can differ from `row_produced` for set operations because the operands charge `row_produced` for their *pre-combine* rows, and the combine that
drops/duplicates rows charges no `row_produced`, so the accrued `row_produced` reflects what the operands
produced, not the set operation's final output. This is correct and intended: cost composes from
the independently-metered subqueries.

An INSERT fed by a set operation pays for both operands, key processing
and each logical row inserted, as in [grammar.md §24](grammar.md).

A **`VALUES` query** (grammar.md §25) — a statement, a set-operation operand, or a subquery body — is
the query `SELECT * FROM (VALUES …)`, so it costs exactly that: each row's value `operator_eval`s and
`row_produced` in the `VALUES` relation, then one more `row_produced` per row from the wrapping
query's scan (plus any `ORDER BY` / `LIMIT` it carries, charged as for any query). `VALUES (1, 'a'),
(2, 'b')` costs **4**; as a set-operation operand it is one more independently metered `cost(a)`. An
INSERT's own plain `VALUES` list (also parenthesized) is not a query and keeps its slot costs.

**Worked example.** Tables `a` (3 rows) and `b` (2 rows), each a single leaf page, with an integer
column `x`; `SELECT x FROM a UNION SELECT x FROM b`. The left operand materializes `a` → 1 `page_read` +
3 `storage_row_read` and emits 3 rows → 3 `row_produced` (a bare-column projection is a leaf,
charging no `operator_eval`): 7. The right operand: 1 + 2 + 2 = 5. The `UNION`'s keys are an
integer column, payload 0, so `keys` is 0. **Total = 7 + 5 = 12**, whatever the number of distinct
output rows. `UNION ALL` (no dedup) costs the **same** 12 here. Over a `text` column the `UNION`
would add each of the 5 rows' payloads and `UNION ALL` would not. The cross-core contract is
identical: the sum of two independently-deterministic operand costs and a per-row key measure.

### Subqueries — initplan once on first use, correlated per outer row

A subquery ([grammar.md](grammar.md) §26) — scalar `(SELECT …)`, `ARRAY(SELECT …)`, `x IN (SELECT …)`, or
`EXISTS (SELECT …)` — composes its operand query's cost into the enclosing query with **no new
cost unit**. The subquery runs through the ordinary query path, so it **already** charges its
own `storage_row_read` / `operator_eval` / `row_produced` exactly as any `SELECT` does. The
fold and cardinality checks add no charge of their own. Membership has a separate probe cost.

The [session total](session.md#54-session-lifetime-cost-budget) already
includes a child query's live charges. Transfer them only to the parent
statement. Membership element conversions computed separately accrue to
both meters on successful conversion, once per execution of the operand,
including a first-use or bound-producing initplan. A failed conversion
leaves the conversion sum uncharged.

**Hash existence joins.** A [selected semi-join or anti-join](planner.md#332-existence-joins)
replaces the per-row inner runs below. Charge the EXISTS node its usual
`operator_eval` before accessing the set. The first reached evaluation
charges an ordinary full table scan (structure, storage reads and the
local filter on each row). For each passing row, including duplicates,
charge `hash_build` for each key component as in a hash join. Charge
`hash_probe` the same way on every reached outer row, including the
first. Inspect all components even for a NULL key. Use ordinary per-key
checkpoints and charge no bucket comparison, inner projection, inner
`row_produced` or removed equality. Preserve the normal NOT charge.
Use the same encoded length as the ordinary join for each component,
including escapes, custom key images, array shape and range bounds.
The set may compute that length without allocating an encoded copy.
The owning Filter accrues this work directly, including during profiling.

For a hash existence join with an additional correlated predicate,
use the ordinary hash join's framed key and bucket verification charges
for each candidate visited. On an exact match charge the candidate
predicate as evaluated, through the first TRUE. The key equalities
need no additional expression charge. Charge the build's local terms
once per inner input and the index alternative's combined residual only
on fetched candidates. Keep the existing cancellation and cost
checkpoints, including within long runs of rejected candidates.

**Indexed existence joins.** Charge the [streaming probe](planner.md#333-indexed-existence-joins)
to the Filter. An empty bound costs no I/O. Charge one secondary tree
height in `page_read` per search, then checkpoint and charge one
`storage_row_read` per visited entry. This prices continuation by entries
without walking the whole prefix to count pages. An index-only hit ends
here. For each actual driver fetch and optional target lookup charge
ordinary point pages, slab work, `index_fetch` (always for driver, for
target height above one) and `storage_row_read` on a hit. Charge actual
ON and residual evaluation, EXISTS and NOT as usual. Omit the proven
correlation, inner projection and inner `row_produced`. Stop charging
with the probe, including under profiling and resource limits.

**Membership prefix (pin).** Finish the operand and any required element conversions at their
usual evaluation sites. For each probe, count comparisons in result order through the first
decisive comparison, inclusive. For `IN`, `NOT IN` and `ANY` that is the first true comparison.
For `ALL` it is the first false one. UNKNOWN never stops the fold. Count every position if none
decides it, including duplicates and NULLs, and zero for an empty result. This replaces the
full walk for subquery IN so it can stop at the same position as `= ANY`. It applies to both
scalar and row comparisons, correlated or folded. Each position costs one `operator_eval`
plus the existing decimal surcharge where applicable, with the usual guard at each position.

A core may index a reusable result during these probes. For example, a set for equality can
store the first ordinal of each non-NULL value and track NULL separately. Charge the same
logical prefix even on a hash hit or miss. This keeps ceilings, abort positions and ANALYZE
independent of cache admission and reuse. Index maintenance within visited positions has
no separate charge. The cost bound remains conservative for repeated lookups.

In the formulas below, `cost(query)` includes the left operand and the prefix charge for
each probe, and the node charge for folded membership. Correlation determines how often
to add the cost of producing the result.

- **Uncorrelated** (an "initplan") — executed **at most once**, on its **first use** (grammar.md
  §26, a decision), at every position except those listed under "Where an uncorrelated subquery is
  not folded" below. Its cost is added **once**, at that first use, and the node is then a **leaf**
  (charges no `operator_eval` when an outer row evaluates it); an `IN` / quantified one charges as
  the folded value-list membership it stands for, one `operator_eval` plus one per element
  compared. A subquery no evaluation reaches costs nothing:

  > `cost(query with uncorrelated s) = cost(query) + cost(s)` if any evaluation reaches `s`,
  > else `cost(query)`

  A globally-uncorrelated subquery runs once **even when it is nested inside a correlated one**
  (its value never changes), so it too is counted once. The nested run counts its own cost toward
  the session's cumulative gauge (session.md §5.4); the statement adds it to its own total once.

  This holds in **every expression the query evaluates**: join `ON`, `WHERE`, `HAVING`, the
  select list, a `GROUP BY` key, an `ORDER BY` key, a window `PARTITION BY` / `ORDER BY` key, a
  window function's arguments and `FILTER`, an aggregate's operand, `FILTER`, in-aggregate
  `ORDER BY` keys, ordered-set fraction and hypothetical-set direct arguments and keys, and a
  set-returning function's arguments. So `GROUP BY (SELECT 1)` costs its subquery once and groups
  by a constant leaf key, exactly as `WHERE k = (SELECT 1)` does (PostgreSQL makes each an
  initplan). The cost lands on the statement wherever the first use falls, including where the
  surrounding evaluation is itself unmetered: an ordered-set or hypothetical-set direct argument
  is evaluated per group at finalize without charge (aggregates.md §13, §19), and a GIN or GiST
  query operand is evaluated without charge when its terms are extracted (§3), but a subquery
  either runs there still adds its cost (`subquery/index_operand_first_use.test`). Which subquery runs first, and so which error a statement with
  two failing subqueries raises, follows the evaluator's order (*When it runs* below). Two written
  copies of one subquery are two subqueries and run twice, unless the second resolves to the first
  by structural match (a `HAVING` or select-list expression matching a `GROUP BY` key reads the
  group value — aggregates.md §15). Corpus: `subquery/fold_clauses.test`.

- **Other correlated subqueries** — re-executed once **per outer row** that reaches the expression node, reading
  the enclosing-row values its plan references. Each execution adds that execution's full
  operand cost (which can vary per outer row, since the correlated values filter the inner scan
  differently), and the subquery node itself — being a real interior operator now, not a folded
  leaf — charges **one `operator_eval`** each time it evaluates. For a correlated subquery
  `s` reached by outer rows `R`, the total is

  > `cost(query with correlated s) = cost(query) + Σ_{r ∈ R} (operator_eval + cost(s | r))`

  When the inner query is a single table whose WHERE bounds its **primary key** by an enclosing
  column (`inner.pk = o.col`), each `cost(s | r)` is the **bounded** inner scan for that outer
  row's value — a per-outer-row point lookup/range, not a full re-scan (see "Bounded scan /
  correlated" above; `query.correlated_pushdown`). The Σ shrinks accordingly, but the formula is
  unchanged — only each term is smaller.

Both are fully deterministic and identical across cores: the same `(query, database)` always
visits the same outer rows in the same order and runs the subquery the same number of times.

**Where an uncorrelated subquery runs once.** In a `SELECT`: every expression slot listed above,
`VALUES` rows, each set-operation arm, the body of another subquery, and the body of a derived
table, a `LATERAL` subquery, a view reference, or a statement-level CTE (inlined or `MATERIALIZED`,
its recursive term included) — however many body rows reach it and however many times the body runs
(a `LATERAL` body per outer row, an inlined CTE per reference, a recursive term per iteration). The
DML positions are below. A subquery that plan-time constant folding removes
([planner.md](planner.md) §3.7 — `WHERE false AND …`) never runs.

**When it runs. Decision.** At its first use: when an evaluation first reaches it, in the
evaluator's own order (operands left to right, the sanctioned short-circuits of §3 skipping what
they skip), so the first failing subquery evaluation reaches is the one whose error the statement
raises. An `IN` / quantified subquery runs before its left operand is evaluated, as PostgreSQL's
hashed subplan builds its table first.

**Key-bound sources run when the block is set up. Pin.** An uncorrelated `col IN (SELECT …)` or
`col = ANY (SELECT …)` over a bare column, not negated, not row-valued, whose values are
point-capable for that column (the condition of [memory.md](memory.md) §5.4 *Folded membership
lists*), and reached from the root of a `WHERE` or join `ON` through `AND` / `OR` alone, runs when its
query block is set up — before the block's scans open, in `ON`-then-`WHERE` order, left to right —
whether or not a row reaches it. A key bound reads its values when its scan starts (§ "Bounded scan
/ OR / IN-list"), and an `UPDATE` / `DELETE` / `MERGE` chooses its target's access path from them
(estimator.md §9.3). The positions are structural, so the rule does not depend on which plan wins.
In a derived-table, `LATERAL`, view, or CTE body (above) the block is the body's, so such a source
runs when the body's block is first set up, before the body's scans open — not with the statement's
block, whose CTE context the body may not see yet: a body never run never runs it, and the body's key
set reads its values on every run.
A better rule would run such a subquery only when a chosen bound reads it. A mutation's estimate
reads a run `IN` / `= ANY` source as its value list. Every other uncorrelated subquery has not run
when the access path is chosen, so the estimate treats it as an unknown value, as a `SELECT`'s
does (planned before any subquery runs).

**Where an uncorrelated subquery is not folded. Pin.** A subquery that reads a local CTE of an
enclosing nested `WITH` ([cte.md §7](cte.md)) runs each time its node is evaluated, charging one
`operator_eval` plus its full cost each time, exactly as a correlated one does. The CTE's rows
may change each time the `WITH` runs. This check covers references anywhere in the subquery,
including deeper subqueries, derived tables and CTE definitions. It uses the resolved binding,
so a shadowing CTE declared inside the subquery itself does not count.

Check each subquery separately. An independent one inside the same expression, the nested
`WITH` body or any of its CTE bodies folds once for the statement. It can read a statement-level
CTE. Its key-bound sources run at block setup, and every other folded subquery runs on first use
(`subquery/fold_bodies.test`).

A **row-valued** subquery (grammar.md §26 "Row-valued subqueries" — a row constructor on the left)
costs exactly as its single-column form: packaging each body row into an anonymous composite is
unmetered, each per-row comparison is still one `operator_eval`, and the left-hand `ROW(…)` / bare
`(a, b)` constructor charges its ordinary one `operator_eval` each time it is evaluated (once per
`IN` / `ANY` / `ALL` node evaluation, once per comparison).

The same accounting applies when the enclosing statement is a **`DELETE` / `UPDATE`** (a
subquery in its `WHERE`, or an `UPDATE` assignment RHS — grammar.md §26): an uncorrelated
subquery runs at most once, on first use (a key-bound source in the `WHERE` before the target's
access path is chosen), and a correlated one re-runs
per **scanned** row that reaches its node, adding `operator_eval + cost(s | r)` each time —
identical to the `SELECT` case, since both mutations drive the same per-row evaluator. The
phase-2 writes add no subquery work.

An **`INSERT … VALUES` expression slot** (grammar.md §16) has no outer row, so every subquery in
it is uncorrelated: each runs at most **once**, on its first use as the rows materialize (rows in
`VALUES` order, slots in column order), and before any row is written. The slot's remaining tree then charges its `operator_eval`s
(and its functions' own units) **per row**, under a ceiling guard before each slot — the
expression-default rule (constraints.md §2). Only after every row materializes are the `RETURNING`
sublinks first used (then `ON CONFLICT`'s), so a VALUES evaluation error or ceiling abort precedes them,
as in PostgreSQL. Literal,
`$N`, `DEFAULT`-constant, and literal-field `ROW(…)`/`ARRAY[…]` slots stay free, so
`VALUES (2, 10 + 1), (3, 10 + 2)` costs **2**.

### `RETURNING` — DML that produces rows

A DML statement's `RETURNING` clause ([grammar.md](grammar.md) §32) is metered as a
**`SELECT` projection over the affected rows**, with no new cost unit:

- **Per returned row**: one `row_produced` plus the item expressions' metered evaluation
  (`operator_eval` per interior node; `decimal_work` composes) — exactly the charge a
  `SELECT` makes when it emits a row. `RETURNING *` and bare column references are leaves
  (`row_produced` only). The statement's existing charges (scan block, per-row
  `storage_row_read`, filter/assignment/check evaluation, `value_compress`) are unchanged,
  and a statement that affects zero rows charges nothing for its `RETURNING`.
- **The touched set** (the subsection above) **grows by the items' column references** for
  the statements that read stored rows, and the `old.`/`new.` qualifiers (grammar.md §32)
  distinguish the sides:
  - a `DELETE`'s touched set becomes `WHERE ∪ RETURNING(old side)` — bare and `old.`
    references read the dropped row; a `new.col` is the constant NULL row and reads
    **nothing**;
  - an `UPDATE`'s becomes `WHERE ∪ assignment sources ∪ (new side ∖ assigned columns)
    ∪ old side` — an **assigned** column's new value is the freshly computed one (not a
    storage read), but its `old.col` is **always** a storage read, assigned or not;
  - an `INSERT`'s `RETURNING` reads no stored row at all (the new side is the statement's
    own candidates, the old side the constant NULL row), so it never adds scan units; an
    `INSERT ... SELECT`'s source charges through its own query path as before.
- **Subqueries in the list** follow the subsection above: uncorrelated runs once, on first use
  (cost added once, evaluated against the pre-statement snapshot — grammar.md §32), correlated
  re-runs per **returned** row (`operator_eval + cost(s | r)` each).
- **Ordering / the ceiling**: projections evaluate after the statement's validation
  completes and **before any write**, charging per returned row in scan order with the
  per-row ceiling guard — so a `54P01` abort mid-`RETURNING` has written nothing
  (all-or-nothing is preserved; §6).

### Foreign-key reverse match — a parent mutation's search for referencing children

A parent `DELETE`/`UPDATE` whose referenced tuple disappears must confirm, for every inbound
`NO ACTION`/`RESTRICT` FK, that no child row still references it ([constraints.md](constraints.md)
§6.5). That search is metered, because one statement issues one search per (disappearing parent
tuple × inbound FK). Unmetered, a `DELETE` of N parents over a child of M rows would do N × M work
that `max_cost` never sees. The search observes the statement's end state and charges the
originating statement, after every generated referential write action, in the deterministic
deferred-check order (referencing table, then FK name, then parent-row order). Each charge is
`Guard`ed before the work it pays for.

- **Index probe** (the child's PK, or a non-partial plain-column ordered B-tree whose leading
  columns are the FK columns, chosen by constraints.md §6.5's canonical order): `page_read` × the
  chosen tree's nodes overlapping `[P, prefix-successor(P))`, charged as one block. It is the same
  logical overlap count as a bounded scan, computed without faulting a leaf. A miss on a resident
  tree charges its root→leaf path; an empty child tree charges 0. The probe reads keys only, so it
  charges no `storage_row_read` and no decompression.
- **Full-scan fallback** (no usable child key): the full-scan block for the touched set **{the FK's
  local columns}**: `page_read` × the child's node count plus those columns' overflow-chain pages,
  and their `value_decompress` slabs. Then one `storage_row_read` per child row pulled in
  storage-key order, up to and including the first match.

So a `DELETE` of 1,000 childless parents over an unindexed 100,000-row child charges about
1,000 × (child pages + 100,000). The ceiling now stops it. Indexing the FK columns brings the cost
down to about 1,000 × the index's height. The child-side existence probe and the UPDATE re-probe of the parent
stay unmetered: each is a single descent per metered row (below). `suites/ddl/foreign_key_child_index.test`
pins both paths and the ceiling cross-core.

Generated `CASCADE` / `SET NULL` / `SET DEFAULT` statements gather their target rows through the
same reverse path, as a **keyed target** ([constraints.md](constraints.md) §6.6/§6.11). With a
usable child key, each distinct parent tuple charges its probe range's bounded-scan block: the
PK-bounded block, or the index-bounded block including each admitted row's point lookup and its
`index_fetch`. Without
one, the gather charges the child's ordinary full-scan block. Then each gathered row charges one
`storage_row_read`. The parent-tuple membership test and the `ON UPDATE CASCADE` old→new lookup are
unmetered set membership, so an action over N parents no longer accrues the N-way OR and N-arm
`CASE` `operator_eval`s per child row. `suites/ddl/foreign_key_keyed_actions.test` pins the keyed
costs.

### What is NOT metered (defined boundary)

Metering covers **execution** — per-row scans, per-row produced, per-row expression
evaluation. It deliberately does **not** meter:

- **Parse / plan / resolve** — these are per-statement (and the literal range-checks,
  type resolution, etc. happen once), not per-row execution. The Path-B estimator and candidate
  search are therefore unmetered; [estimator.md §10](estimator.md) supplies a deterministic bound
  on join search so untrusted SQL cannot request unbounded exponential planning work.
- **`ORDER BY` sort-internal comparisons** — the sort compares `Value`s directly, not
  through the expression evaluator, so they are outside the `operator_eval` unit (and the
  `decimal_work` unit — a decimal `MIN`/`MAX` fold is the same direct compare and shares this
  boundary; a `text`/`bpchar`/`bytea` one is metered, § "`decimal_work`" "Aggregate folds"). This holds for a **multi-key** sort too (each key's comparison is the same
  direct `Value` compare), so adding keys or `NULLS FIRST|LAST` placement changes no cost. It
  also holds when the sort **spills to disk** under `work_mem` ([spill.md](spill.md)): the
  external merge sort's run-spill / k-way-merge comparisons and its temp-file I/O are
  sort-internal, so a larger-than-RAM `ORDER BY` charges exactly what the in-memory sort did —
  cost is invariant to whether and how often it spilled (spill.md §6). The sort does charge each
  row's keys once by size where it receives them (§ "`sort_key` / `hash_key`"), which spilling does not change
  either.
- **`LIMIT` / `OFFSET` slicing** — selecting the output window is an index slice over the
  already-sorted rows, not evaluation work; like the sort's comparisons it is unmetered. Its only cost
  effect is *fewer* `row_produced`/projection charges (the excluded rows are never
  projected — see the `row_produced` rule above).
- **`DISTINCT` set probes** — testing whether a projected tuple has been seen is set membership,
  not evaluation, so the probes are unmetered like the sort's comparisons and the slice; each checked
  row's key is charged once (`hash_key`, § "`sort_key` / `hash_key`"). Its cost effect is the
  asymmetry above: projection `operator_eval` is charged for every filtered row, but
  `row_produced` only for the surviving distinct, windowed rows.
- **Physical rewrites** of pages and tree splits have no separate charge beyond the logical
  `row_write` and any compression or incremental GiST work.
- **Secondary-index maintenance** — computing and writing/removing index entries at
  DML time is included in `row_write`, except for incremental
  GiST traversal (§3). The *build* scan of `CREATE INDEX` over
  existing rows **is** metered (the index-bounded-scan subsection above), and so is the same build
  scan when `REINDEX` rebuilds an index; `DROP INDEX` charges 0.
- **Uniqueness validation** — the primary-key duplicate check and the unique-index probes
  (indexes.md §8) at INSERT/UPDATE, and `CREATE UNIQUE INDEX`'s build verification, are
  constraint validation like NOT NULL (a branch, not expression evaluation): unmetered. An
  INSERT into a uniquely-indexed table costs the same as into a plainly-indexed one. The
  foreign-key **forward** probes (a child row's parent-existence check, and a parent UPDATE's
  re-probe of its old key) share this boundary; the parent-side **reverse** match does not (the
  subsection above).
- **JOIN nested-loop control flow** — buffering each materialized table, iterating the
  Cartesian/left-deep combinations, and concatenating left+right rows are bookkeeping, not
  evaluation; only `storage_row_read` (per materialized row), the `ON`/WHERE/projection
  `operator_eval`s, and `row_produced` accrue (see the JOIN subsection above).
- **Set-operation combine** — matching rows by the NULL-safe value-canonical key, the multiset
  union/intersection/difference, the integer→`decimal` unification conversion, and the trailing
  `ORDER BY`/`LIMIT`/`OFFSET` are all set-membership / bookkeeping, not evaluation; a set
  operation accrues only its operands' costs (`lhs + rhs`, see the set-operations subsection
  above).

## 4. Counter representation — exactness across cores (CLAUDE.md §8)

Cost counters have signed 64-bit integer semantics. Use `i64` in Rust and Go,
and expose `bigint` in TypeScript. Internally a core may use a cheaper exact
representation over a proven range. For example, TypeScript may use `number`
for safe integers and switch to `bigint` before losing precision. Never recover
an integer from a rounded sum. Apply the same rule to remaining budgets and
batch totals. Cost renders as a plain shortest-decimal integer, matching the
`# cost: N` corpus directive.

## 5. The seam shape (so enforcement is additive)

The statement meter owns the execution counters and budget checks. A single
debit can cover several units of work. Implementations may fuse a debit and
check, and keep saturation and error construction off the common path.
Read the live session balance whenever admitting work. A nested execution
or another cursor can have spent part of the shared budget. Expose the
accrued total on both statement and query outcomes.

## 6. Enforcement — the cost ceiling (landed)

The metering seam (§5) exists so that bounding an untrusted query is a small, local addition.
It is now built:

- **Caller-set ceiling.** The handle carries a `max_cost` setting (spec/design/api.md §8),
  `0` (the default) ⇒ **unlimited**, a positive value ⇒ the ceiling. Each statement's `Meter`
  is constructed with that limit. It is a handle setting, not stored in the file — the host
  configures the budget for whatever handle serves untrusted queries.
- **Host session bindings.** A [key lookup](session.md#61-typed-host-session-bindings) is
  covered by the function's declared cost. A speculative call must defer first initialization
  until execution. Host code owns any additional work and storage, as for other callback inputs.
- **Decision.** Bound the work between checks independently of input size and budget.
  Check when a loop, batch or expensive operation is about to do more work.
  Do not add a final check merely to reject a completed query. An empty scan
  that spent its budget on the last page can return its result ([streaming.md](streaming.md) §6).
  Write admission, rollback, resource reservation and host calls retain their own checks. Scalar loops
  can check each row or expression. Vector kernels can combine charges across a bounded
  batch. Charge and guard expensive size-dependent work such as decimal limb operations,
  long comparisons and host calls before doing it. A bounded row count alone cannot bound
  arbitrary per-row work. Keep cancellation checks and memory admission independent.
- **Pin.** At a checkpoint, a reached or exceeded limit stops further work. For a direct nonnegative charge,
  debit the smaller of the charge and the remaining room under every active ceiling.
  Add that debit to both statement and session counters with saturating arithmetic.
  Once exhausted, further direct charges before the guard debit zero. A nested execution
  already debited the session. Its parent incorporates the nested cost only in its
  statement counter, capped at its own ceiling, without refunding the child's work.
  An unlimited counter still saturates at the signed 64-bit maximum.
- At a checkpoint, include outstanding batch work when testing remaining room. If it
  reaches a limit, settle the charge and stop. The error and session balance reflect the
  debit, regardless of the physical work completed inside the final chunk. The smaller
  remaining budget wins, with statement first on a tie (54P01, lifetime 54P02).
  For example, a 100,000-unit statement limit and 150,000 remaining lifetime units leave
  50,000 lifetime units after the over-budget batch above. A 99,999-unit statement succeeds.
  No failed statement may publish writes. The normal statement and transaction rollback
  rules apply, and spent session cost survives rollback.
- **Cost-ceiling error code — `54P01` `cost_limit_exceeded`.** Authored in
  [../errors/registry.toml](../errors/registry.toml), class `54` *program_limit_exceeded* (a
  caller-imposed limit was exceeded). jed-specific — PostgreSQL has no execution-cost ceiling,
  so it is a documented divergence (CLAUDE.md §1/§13), the `P` subclass marking it as jed's,
  like the existing `22P02`/`42P18`/`25P02`.
- **Conformance.** The `# max_cost: N` directive (mirroring `# cost:`) runs the next record
  under a ceiling of N. A checkpoint abort is `statement error 54P01`. A completed
  statement may assert its `# cost:`.
  [../conformance/suites/resource/cost_limit.test](../conformance/suites/resource/cost_limit.test)
  pins both directions cross-core, gated by the `resource.cost_limit` capability — the single-table
  scan / point-lookup / DELETE / UPDATE / RETURNING cases include both a checkpoint abort and a completed empty scan.
  [../conformance/suites/resource/dos_amplification.test](../conformance/suites/resource/dos_amplification.test)
  extends it to the **work-amplifying shapes** an untrusted query reaches for — a cartesian product
  (`row_produced` per emitted row, so N-way self-joins are bounded), a correlated subquery (the inner
  relation re-scanned per outer row), and a big-decimal multiply (the `decimal_work` guard aborts
  *before* the limb loop, §3) — each stopped by the same 54P01 abort. (The runaway set-returning
  function — `generate_series` over a giant range — is pinned mid-generation in
  [../conformance/suites/query/generate_series.test](../conformance/suites/query/generate_series.test).)

### 6.1 The columnar lanes under a ceiling

The aggregate and projection lanes ([packed-leaf.md](packed-leaf.md) §11) accumulate
scan and fold charges in bulk. Include pending row reads, overflow pages, decompression
and applicable accumulator work in the checkpoint test at least every 256 input rows.
Check the pending charges after each complete 256-row prefix, before evaluating
a filter on the following row. An exhausted prefix takes precedence over a division
by zero on that later row, even if an implementation that filters every row before
folding would have reached the division first. Live charges such as filter evaluation
already count toward the limit. Settle deferred charges once at completion or
when the checkpoint trips. A final partial batch pays its charge even when no
more work follows. A cost failure is terminal, including one raised inside a kernel. Release temporary state and propagate the error directly.
Never rewind a meter or fall back to find a finer crossing.

**Fixed work inside a checkpoint.** The planner still prices each operation
using the shared schedule. The executor need not update two counters or
test two ceilings at every node to deliver that protection. In a bounded
[numeric fold expression](layout-classes.md#74-host-lane-kernels), bind the
fixed charges once. If the selected row has ready callback results and the
combined work fits the live budgets, one debit can cover all reached
operators and declared call costs. Include both operands of eager arithmetic.
On a SQL failure charge only reached work, using the expression's ordinary
progress. Never repeat the calculation to determine a debit.
For floating-point reductions, include each explicit widening cast and
each occurrence of the arithmetic or immutable callback, even if several
accumulators share a computed result. Keep the accumulate charge per input and aggregate
as in [float.md §7](float.md).

Keep size charges, first-use preparation, context-dependent work and actual
host invocation behind their own safeguards. A combined debit consumes
already prefetched outcomes and cannot authorize extra calls. If the bound
cannot be established, choose the ordinary checks before consuming anything.
Keep cancellation, memory admission, profile attribution and the surrounding
scan checkpoints independent. This optimization changes no planner weights.

**Accumulating across rows.** Within a scan checkpoint an executor can
keep a local total for a run of bounded work. This includes selection,
consumption of prefetched results, fixed arithmetic and the work of
adding integer inputs to a scale-zero decimal sum. The latter has at
most ten groups of four digits even for a sum of 64-bit inputs over
a signed 64-bit row count. Use the actual transition work for the debit.
The upper bound is only for admission.

Check once that a conservative bound for the run fits both live budgets
and the counter representation. Count at most 256 input rows, including
rejections, and never cross the scan's next global checkpoint. Count a
predicate only where reached and attribute its units to the filter.
Account for each reached operand even when it produces NULL. A missed
prefetch or an unbounded charge can end a run early. Settle before
admitting another prefetch, entering ordinary evaluation, yielding control
to a different budget user, or checking the scan budget. Settle the
reached prefix on any exit, including SQL errors and cancellation. Keep
the existing memory checks, ordered transitions and cancellation polling.
If the proof fails, use the usual checks from the next unconsumed input.
No reservation, refund, replay or additional callback invocation is needed.

**Aggregate filters.** Charge each aggregate's `FILTER` as a
Boolean value on every input reaching it after `WHERE`. Attribute this
work to the aggregate, independently of any scan predicate. Charge
the operand and `aggregate_accumulate` only for TRUE, including a
selected NULL operand. Keep group admission and key charges independent
of these selections. The same bounded debits and scan checkpoints apply.
The [common aggregate consumer](layout-classes.md#common-aggregate-consumer)
preserves each producer's own scan, projection and materialization charges.
An inline consumer uses its ordinary streaming checkpoints. A sealed reader
uses the existing materialized reference schedule. Filtering an aggregate
does not reduce the charged number of producer rows or group lookups.
Treat a filtered fold as an expression attempt even without a ceiling,
since its condition can fail before a later scan predicate.

**Stored-length filters.** A [length predicate](packed-leaf.md) may share
the header read used to compute overflow and decompression units. Keep
the full touched-column charge even on a miss. A bounded count reduction
can accumulate filter charges from the number of records reaching each
comparison. Count both the comparison and the length function, including
on NULL, and preserve the cost of each reached argument. For a conjunction
charge the right side only for left-hand survivors. Keep the same scan
checkpoints, memory admission and cancellation checks. Attribute these
charges to the original operators in native profiles.

**Grouped integer reductions.** A batch may resolve each surviving key
to a group ordinal once and reuse it across the aggregate columns. Assign
ordinals in first-appearance order, admitting each new group under the
usual memory and spill rules. Check the complete key on a lookup collision
and keep NULL separate. Share a column's non-NULL count, total and extrema
across consumers. COUNT(*) still counts every survivor. Charge each
logical aggregate on every survivor and retain the filter's short-circuit
charges, scan checkpoints and operator attribution. Preserve overflow
checks for every prefix of an integer SUM.

For bare integer operands with exact decimal totals, decoding and group
lookup may be shared. Apply the decimal transition in input order,
including each occurrence's work and payload change before admitting
the next row's group. NULL operands contribute no decimal transition.
Batching these reads does not change the ordinary scan checkpoints.

For a grouped WHERE, reuse the selected positions and any decoded integer
operands within the batch. With two comparisons joined by AND or OR, charge
the connective and left comparison for every candidate. Charge the right
comparison only for rows that reach it (left TRUE for a top-level AND,
left FALSE or UNKNOWN for OR). Reading a plain integer for an aggregate
does not imply its comparison ran. Exclude rejected rows before admitting
groups and apply each operand's own NULL bitmap to the survivors.

**Whole-table reductions.** A leaf range can supply its row count, the
population of a fixed column's null bitmap, and shared integer totals and
extrema. Count each aggregate occurrence on each surviving row even when
several use one reduction. `COUNT(*)` includes NULL rows. COUNT(column),
SUM, MIN and MAX ignore NULL inputs. An empty reduction contributes no
value to SUM or either extremum. Split ranges at the scan's global
256-row checkpoints, including when a range starts partway through a
batch. Keep the ordinary scan's page faults, cost attribution and group
reservation. A batch may combine integer additions when every intermediate
sum fits. Otherwise continue in row order from the first unconsumed input.
Charge a fused comparison for every tested row, including NULLs. When
one comparison selects inputs for several columns, share the selected
positions in the batch. Apply each column's own NULLs at those positions.
A reduction may use a comparison immediately for both columns, or retain
the matching positions within the batch. A NULL in the second column
does not remove the row from the first column's aggregates or COUNT(*).
Reading packed slots and comparing integer extrema directly leaves the
logical filter and aggregate charges unchanged.

**Other typed operators.** Once a typed scan, materialized CTE reader, group or
sort has established a batch's work and admission, debit and check it directly.
Do not restart a successful prefix for cost accounting. A speculative kernel that
cannot establish the work (for example, a width miss or a trapping expression)
can decline before commit. A lazy cursor must still stop on the correct output row.
Keep guards before expensive comparisons and host callbacks.

**Semantic fallback.** An attempt can still decline a shape, run out of space for a
speculative representation or encounter a SQL trap whose precedence depends on evaluation
order. Only in those cases can the ordinary path be needed to determine the result.
Cancellation propagates immediately. A retry for a semantic conflict must be safe to
discard and restore provisional charges, scalar allowance, memory reservations, tooling
peak and any initialized subqueries. The successful total and the final emitted row
boundary remain the same. Physical checkpoint placement is private wherever it changes
no observable. When a checkpoint can change which error wins, pin the order in all cores.

**Eligibility: the lane's work must be safe to discard.** A discarded attempt must leave nothing
behind, so an attempt additionally requires that the expressions the lane evaluates (its `WHERE`,
any aggregate filter, expression operand or grouping key, its `HAVING`, and any `ORDER BY` expression over its groups)
contain:

- no volatile call — entropy (`uuidv4`, `uuidv7`), `clock_timestamp()`, a sequence
  function, or a volatile host function — by the function catalog's volatility, the data index
  admission already reads ([index-dependencies.md](index-dependencies.md)). Entropy and the clock live
  in the environment and cannot be rewound; a stable call (`now()`, a session setting) is fine,
  because the transaction clock is resolved once and kept;
- no correlated subquery, and no uncorrelated one whose body could leave such an effect (below).
  An uncorrelated subquery the attempt runs is forgotten if the attempt is discarded, so the row
  path that replaces it runs it again at its own first use, with the same cost and result.

Everything else a discarded attempt touches is restored or is unobservable (page cache, read-ahead,
scratch files).

The contract applies this as an **allowlist** of resolved expression nodes, narrower than the rule
and identical in every core. An expression is safe to discard exactly when it is built only from:

- a column reference, a bind parameter, or a constant of type integer, boolean, text, decimal,
  float, `bytea`, `uuid`, `timestamp`, `timestamptz`, `date`, `interval`, or `NULL`;
- `NOT`, `AND`, `OR`; unary minus and binary arithmetic; a comparison; `IS [NOT] NULL`;
  `IS [NOT] DISTINCT FROM`; `[NOT] LIKE` / `ILIKE`;
- a scalar cast (the plain scalar-to-scalar cast node — not an array or composite cast);
- a folded array constant, a flat `ARRAY[...]` constructor, `cardinality`,
  or the built-in array operators `@>`, `<@` and `&&`. Every argument,
  including each constructor element, must itself pass this test.
  Retain all operator, constructor, growth and traversal charges. A
  constant operand prepared once for a scan still pays its logical
  charges on every evaluation, including evaluations on NULL rows.
- `CASE`, `COALESCE`, `NULLIF`, `GREATEST`, `LEAST`;
- a call to a built-in scalar function whose resolved overload the function catalog does not mark
  `volatile` (`spec/functions/catalog.toml`'s `volatility`; the volatile ones are `uuidv4` /
  `gen_random_uuid`, `uuidv7`, `clock_timestamp`, `nextval`, `currval`, `setval`, `lastval`) —
  `now()` and the other transaction-clock reads included, since the transaction clock is resolved
  once and survives a discarded attempt;
- a call to a host function, host operator or registered host cast whose function is not declared
  `volatile` ([builtin-registration.md §3.3 item 4](builtin-registration.md)): its kernel may run
  on the rows of an attempt that is then discarded, wasted host work of the kind the batch prefetch
  already allows ([extensibility.md §4.2.1](extensibility.md));
- the datetime nodes: `EXTRACT`, `date_trunc`, `AT TIME ZONE`, a datetime-family conversion, and a
  clock-relative date literal (`'today'`); and `upper` / `lower`;
- an uncorrelated scalar or `EXISTS` subquery, and `[NOT] IN` over an uncorrelated subquery with
  an allowlisted left operand, when the body resolved no volatile call (a built-in or a host
  function's), host aggregate, or precompiled regex (a regex charges its compile once per node). The `IN` form is excluded when its
  values are also a key's point source (cost.md §3 "OR / IN-list"; the exact rule is
  [memory.md](memory.md) §5.4 *Folded membership lists*). A literal
  `IN` list resolves to comparisons and is covered by them.

Outside it: a regex match or regex function (its compile is charged once per node, so a second
run would charge differently), a volatile host function, the remaining array, range, JSON and jsonpath constants,
operators and function families that have their own nodes, a correlated reference, and any
subquery still present at execution. An uncorrelated scalar or
`EXISTS` subquery that the planner folds to a constant before execution qualifies, since the lane
sees only the constant. A statement outside the
allowlist keeps the row path wherever its lane run would be an attempt.

The [streaming grouped hash join](memory.md#streaming-grouped-hash-joins)
runs directly under either or both ceilings. Charge every driver row as it is read.
Check each distinct partial before probing and check again before handing off groups.
A weighted charge covers logical repetitions of a single physical probe. Even a very
large weight requires only one probe and one update, never a loop over the weight.
The bounded partial table does not defer the charge for reading the driver. On exhaustion
release the table and stop. HAVING, windows, sorting and projection follow successful
group finalization.

For the conditional integer sums in this path, charge the CASE node,
equality and `aggregate_accumulate` once per sum per driver row during the
scan, including unmatched rows. The fixed-width subtotal and its merge
are covered by this charge. No variable decimal prefix work is required
for bounded integer inputs. Keep the weighted probe, grouping and
`COUNT(*)` costs. Use this schedule even with no partial table. Check at
each scan step and before each probe. Flush after at most 4096 driver rows
so a hot key cannot defer an arbitrarily large amount of join work.

For ANALYZE, record each scan in physical order. Each join checkpoint includes
all scans and the builds and weighted probe work through that step, excluding
grouping.

The remaining preconditions: the lane's shape rules hold ([memory.md](memory.md) §5.4), and the
guard passes when the attempt starts.

**With a query-memory budget.** The lane choice decides which buffers a statement reserves
([memory.md](memory.md) §5.4), so every core applies this rule identically: the attempt reserves
what the lane reserves; an accepted attempt keeps those reservations; a rejected one returns them
all — the account's balance goes back to its value when the attempt started — and the row path
reserves its own. A `54P05` raised inside the attempt is a rejection like any other. One consequence
is deliberate: a statement the lane fails `54P05` with no ceiling may complete with one, through the
row path, which spills on a file. Treating the lane's `54P05` as final instead would make the
outcome depend on what the lane had accrued when the reservation was rejected, and so on its
internal charge order. The
conformance harness's per-record memory peak excludes a rejected attempt.

**Expression operands: always an attempt.** An aggregate over an expression (`sum(a * b)`) takes the
lane only when that expression is on the allowlist ([memory.md](memory.md) §5.4), and such a run is
an attempt **even with no ceiling**. The lane evaluates each survivor's operands as it filters,
where the row path filters every row before it folds any; so when both an operand and a later row's
filter would raise, the row path reports the filter's error and the lane would report the
operand's. Running it as an attempt makes that unobservable: a competing SQL error discards the run and the row
path reports its own. With no ceiling the acceptance guard always passes, so a statement that
completes still runs once. This ordering can differ from PostgreSQL.
In [the operand corpus](../conformance/suites/query/operand_packed.test),
a late filter division by zero takes precedence over an earlier aggregate
operand overflow. PostgreSQL reports the overflow first.

**Expression keys always require an attempt.** Each grouping expression
in a tuple must have an eligible result layout and be safe to discard
([memory.md](memory.md) §5.4). The row path evaluates keys after all
rows pass through `WHERE`. The aggregate lane may evaluate keys as it
filters. An overflow in `GROUP BY 1000000 * a` could therefore surface
before a later filter error. Treat the run as an attempt even with no
ceiling. A completed run charges each reached expression once per
survivor, including when a dictionary lets it reuse a computed value.

**`HAVING` needs no attempt of its own.** Both paths evaluate it after every group is finalized, over
the group rows in creation order (memory.md §5.4), and the lane has charged its whole blocking total by
then. So a `HAVING` error is the row path's error at the row path's accrued cost, and a statement with
a `HAVING` and no other reason to attempt runs once. Under a ceiling its run is an attempt as any other,
which is why the `HAVING` must be on the allowlist.

**The projection lane.** A bare-column projection with no `ORDER BY`, `LIMIT`, or `OFFSET` runs under
a ceiling by the same rule. Its row path is the eager lane, which also scans and filters every row
before it emits any, so the two differ only in how they accrue on the way, and emission is lazy in
both. One guard point is part of the rule: the row path evaluates each projected column as it emits
a row, and the evaluator's entry guard runs after that row's `row_produced` charge; the columnar
emission guards at the same point, so both stop at the same row.

**Not covered.** Shapes neither lane takes still run on the row path.

**Verification.** Sweep both limits including equality, lifetime ties and the final
partial batch. Check successful costs, SQLSTATEs, session debits and the absence of
fallback on exhaustion. Exercise spill, grouped joins, predicates and expression traps.

### 6.2 What a failed statement has accrued

A session's cumulative cost keeps a failed statement's partial cost (session.md §5.4), so what a
statement has accrued when it raises is observable, with or without a ceiling. Cost exhaustion follows §6 even if a vector batch ends past the limit.

- For other errors that need semantic fallback (§6.1), the ordinary path determines
  the error and its accrual.
- Otherwise a columnar lane that stops on a **filter error** settles to what the row path has accrued
  when it raises the same error. The row path scans its whole bound, then filters, then folds, so at a
  filter error it owes the whole scan block (`page_read` and `value_decompress` for the bound), one
  `storage_row_read` for every row in the bound, and the filter's own charges up to the error — and
  nothing for folding. The lane therefore gives back whatever its folds charged for earlier
  survivors (decimal work, long comparisons) and charges the block and the row reads for the whole
  bound.
- An error at finalize (a decimal sum past its cap) comes after every charge on both paths.

Example: `SELECT count(*) FROM t WHERE 1000 / (id - 400) > 0` over 600 rows accrues 1806 at its
`22012` on every path (6 for the block, 600 row reads, 1200 for the filter up to row 400); the lane
used to leave 1200.

Other items recorded against the seam:

- **A real `page_read` unit — ✅ landed (P6.3).** The store is now a page-backed B-tree
  ([storage.md](storage.md) §6), so a distinct `page_read` unit was **added** to the schedule
  (not a rename of `storage_row_read` — both fire on a scan) and is charged per node a scan
  touches. It counts a **logical** page access (the tree's structural node count), **not** a
  physical disk fetch, so the future buffer pool / cache for larger-than-RAM files
  (CLAUDE.md §9) cannot perturb the deterministic, cache-independent cost (§13). Accrual
  rules: §3 "`page_read`".
- **Per-operator `cost` weights — ✅ live.** The per-operator `cost` field in
  [../functions/catalog.toml](../functions/catalog.toml) ([functions.md](functions.md) §8) is now
  codegen'd into `OperatorDesc` and **read by the evaluator**: an operator node charges
  `operator_cost(name)` — the operator's own `cost` base if authored, else the uniform
  `operator_eval`. It is a **name-level, size-independent** base — the size-scaled units
  (`decimal_work` / `varlen_compare` / …) carry argument-dependent cost. **No built-in sets a
  non-default `cost`**, so every weight is still the uniform `operator_eval` and cost is unchanged;
  but tuning a built-in's base (or a host function's static weight, below) is now a **pure data
  change** in catalog.toml. The evaluator reads it at the arithmetic / comparison / logical arms; the
  override lookup is empty-fast-pathed so the all-default case adds no per-node work. (The per-core
  unit tests — `operator_cost_reflects_catalog` and the catalog cross-checks — pin the data-driven
  lookup the uniform-weight corpus cannot observe.)
- **Host-defined functions must contribute cost.** Host functions are **opaque to the meter** by
  default — host code does not route through `charge` — which would break both the
  untrusted-query bound (§6/§13: an unmetered call burns unbounded CPU past `max_cost`) and
  the **cross-core cost identity** §8 demands (a wrapped core and a native core must compute
  the *same* cost for the same call). The host-function registration API must therefore carry
  a cost contract, one of: (a) a **declared static weight** (charged once per call, like
  `operator_eval` — the host-function generalization of the now-live per-operator `cost` field,
  [functions.md](functions.md) §8); (b) a **declared deterministic cost function of the argument
  values/sizes**, charged up front and guarded *before* the call (the `decimal_work` /
  `varlen_compare` / `value_compress` model above); or
  (c) a **deterministic metering callback** — a narrow `charge(n)` handle into the `Meter`
  that the host calls as it works, enabling a chunk-boundary **mid-call abort** (the per-chunk
  model). Whichever is chosen, it must be deterministic and cross-core identical — **no
  wall-clock**, no allocation/iteration-order basis (§10, [storage.md](storage.md)). A host
  function supplying none of these is admissible only on a handle with `max_cost = 0`
  (unlimited), never the untrusted-query surface. Host scalar functions implement (a), a declared
  per-call `cost` ([extensibility.md](extensibility.md) §4.2, §9), and (step 2a of
  [builtin-registration.md](builtin-registration.md)) (b) as a
  declared cost per argument payload byte and (c) as the kernel context's `Charge`, guarded at each
  charge, with `ReserveScalar` against the §8.1 allowance ([extensibility.md](extensibility.md)
  §4.2.4). A charge a speculative batch prefetch would make abandons the prefetch, so every charge
  lands where the one-row call's would.

## 7. Native-stack safety — the expression nesting-depth limit (landed)

The cost ceiling (§6) bounds *accrued cost*, but it does **not** bound **native call-stack
depth** — and that is a second, independent §13 untrusted-query hazard. The parser is
recursive-descent and the downstream walks (resolve `Expr`→`RExpr`, evaluate, constant-fold,
the touched-column / structural-validation passes) recurse to a statement's **nesting depth**.
So deeply-nested untrusted input — `1 + 1 + … + 1` thousands deep, or nested
parens / `ARRAY[…]` / subscripts / `CASE` / scalar subqueries — can **overflow the call
stack during parse or resolve, *before any cost is metered***. The cost ceiling cannot catch
this: such a statement SIGABRTs (or, in the TS core, throws a V8 `RangeError` — catchable, but
not an engine error with a SQLSTATE) **even at `max_cost = 1`**, because the overflow happens before the meter runs.
Memory-safety (§13) does not catch it either — a stack overflow is an abort, not a memory
error the safe language prevents. So it needs its own gate.

**The fix — a fixed maximum nesting depth, checked in the parser.** A single shared
**depth counter** is threaded through the recursive-descent expression grammar and incremented
once at each point the AST gains a level: every binary-operator chain step (`OR`/`AND`/
additive/multiplicative loops), every unary (`NOT`, unary `-`), every postfix
(`::`cast / `[…]`subscript / `.field`), every re-entry into a fresh expression (parenthesized
sub-expression, `ARRAY`/`ROW`/function-argument/`CASE`/subscript-index operand), every nested
**scalar subquery / `EXISTS` / `IN (SELECT …)`**, every **set-operation** branch
(`UNION`/`INTERSECT`/`EXCEPT` chain), and every **`JSON_TABLE … NESTED PATH … COLUMNS`** level
([json.md §6.4](json.md)). When the counter exceeds **`MAX_EXPR_DEPTH = 256`** the
parser aborts with **`54001` `statement_too_complex`** ([../errors/registry.toml](../errors/registry.toml)).

Why enforce in the **parser** and not the evaluator: the parser is the *first* pass and the
*producer* of the tree. Bounding the depth there means **no `Expr`/`RExpr` taller than the
limit is ever constructed**, so every downstream walk (resolve, eval, fold, the structural
`CHECK`/`DEFAULT` validators, the touched-column collector) is transitively safe with **zero
extra guard sites** — one mechanism, one place. (`BETWEEN`, `LIKE`, `CASE` resolve to a bounded
number of nodes per source level, so bounding source-AST depth bounds the resolved tree to within
a constant — the bound is tight. `IN (list)` is parsed flat and resolves to one flat node, so it
adds one level however long the list is; its own bound is on the copies of its left operand, §7f.)

**Why `256`, and why a fixed number rather than PG's probe.** PostgreSQL raises this same
`54001` from `check_stack_depth()`, which compares the *actual* stack pointer against
`max_stack_depth` — a value that depends on the build, the platform, and the per-frame size, so
it is **non-deterministic and not cross-core reproducible**. jed instead counts **logical
nesting depth** against a **fixed** limit: deterministic, identical in every core, independent
of build mode (debug vs. release) and platform — exactly the §8 cross-core-identity contract
(the same `(statement)` is accepted or rejected with `54001` in Rust, Go, and TS alike). The
constant was chosen for **native-stack headroom in the *weakest* core** — the TS core on a
default Node/V8 call stack — while remaining **far** above any realistic query: hand-written or
ORM-generated SQL does not nest expressions hundreds deep. The headroom the limit actually leaves
each core is stated and measured in §7.1; it is a per-core obligation, not a property of the
constant. It is a deliberate, documented divergence from
PG's effectively-larger limit (the *overriding reason*: cross-core determinism + the weakest
core's stack, CLAUDE.md §1/§8/§13), recorded here at the point it is taken.

**Determinism + cost.** The check is **free of cost units** — it is a structural bound on the
statement, not metered work, and it fires identically regardless of `max_cost`. The depth
counter resets per statement (a fresh parser per `parse_sql`). Surfacing follows each core's
idiom like every other engine error (Rust `Result`, Go `error`, TS `throw`), aborting at the
same logical depth.

**Resolution work stays linear in the depth.** The limit bounds the tree, not the work done on
it: resolve and planning are unmetered, so a walk that visits a subtree more than once per level
would cost `2^depth` within the limit, which `max_cost` cannot stop. Two-pass operand
resolution is where this arises. `-` peeks at its left operand's type (a jsonb left operand is the
delete operator); `||`, the containment and range operators, `x = ANY(ARRAY[…])`, and the
polymorphic array functions resolve an operand with no hint, then again with the element type its
sibling fixed. Each core keeps the first resolution and, in the second, resolves again only what
the hint can change: an integer, decimal, or string literal or a bind parameter, reached through
`ARRAY[…]` items, `COLLATE`, and unary minus. Every other node resolves its children with hints of
its own, so its first resolution is reused unchanged (the same node, type, errors, and parameter
types; a repeated parameter inference is an idempotent join). An aggregate in such an operand is
therefore collected once (`sum(c) - 1` evaluates one `sum`).

**Conformance.** [../conformance/suites/resource/depth_limit.test](../conformance/suites/resource/depth_limit.test)
pins both directions cross-core (a just-under-limit statement runs; an over-limit one is
`statement error 54001`), gated by the `resource.depth_limit` capability.
[../conformance/suites/resource/operand_resolution.test](../conformance/suites/resource/operand_resolution.test)
nests each two-pass operator up to ~200 levels deep; the exponential form would not finish. Because the trigger
is jed-specific (not PG's runtime probe), it is **not** oracle-checked.

**Composite-chain follow-on — ✅ landed (§7b).** One recursion vector is *not* bounded by the
expression/query-nesting counter **or** by the input-size limit below: **deeply-nested `CREATE
TYPE` composite chains** resolved at DDL time. The chain is built across *many* cheap, individually
short statements (`CREATE TYPE a AS (…)`, `CREATE TYPE b AS (x a)`, …), so the per-statement
input-size cap never sees it, and the depth is a property of the *catalog graph* (resolved at
use/codec time), not a single statement's AST — so the nesting counter never sees it either. It has
its own catalog-resolution depth gate — the composite-type nesting limit in §7b. Any future grammar
that recurses outside the expression / query-expression / set-op cascade is the same shape; both are
noted so the seam's coverage boundary stays explicit. **View bodies** are a third such vector: each
body is parsed on its own, but planning recurses through every view a statement reaches. A view
reference therefore adds its body's parsed depth to the depth at which it is written, and the sum
counts toward `MAX_EXPR_DEPTH` as if the statement were written with every view replaced by its
parenthesized body ([views.md §4.1](views.md), conformance
[../conformance/suites/resource/view_depth_limit.test](../conformance/suites/resource/view_depth_limit.test),
gated by `resource.view_depth_limit`). (A literal-field `ROW(…)` / `ARRAY[…]` nest in
an `INSERT … VALUES` slot is parsed outside `parse_expr`, so it counts one nesting level per
constructor itself and aborts `54001` like the expression form — grammar.md §16.)

## 7.1 The native-stack budget each core owes the depth limit

`MAX_EXPR_DEPTH` bounds how many levels the parse / plan / execute recursions go. It does not by
itself bound the native stack: that is the depth times the size of the frames on each recursive
path, and a large enough frame overflows a host's thread below the limit. A host runs the engine on
whatever thread it has (a tokio worker has 2 MiB; a macOS secondary pthread has 512 KiB), so each
core states the stack a statement at the limit may need and keeps to it.

**Rust: 1 MiB, optimized builds.** Every statement the parser accepts parses, plans, and executes,
and every statement it rejects is rejected, within 1 MiB of thread stack. A host must give the
engine at least that much plus its own usage. Unoptimized builds have frames several times larger
and are not held to this budget. impl/rust/tests/depth_limit.rs enforces it on a thread of exactly
1 MiB. That test runs every nesting vector at the deepest depth the parser accepts and just past
it. The vectors cover expressions, subqueries, derived tables, set operations, CTEs, views, DML,
CHECK/DEFAULT, and EXPLAIN. The bound is therefore tested independently of `RUST_MIN_STACK` and of
the thread the test harness provides. Measured worst cases on x86_64 at the limit: nested
`BETWEEN` ~930 KiB, nested `WITH` ~910 KiB, nested derived tables under EXPLAIN ~830 KiB, scalar
subqueries ~700–770 KiB, and nested parentheses ~510 KiB. Before this budget, nested derived
tables needed ~5.9 MiB.

The budget is kept by keeping frames on recursive paths small, not by counting stack:

- A function that dispatches over node kinds reserves one frame large enough for its largest arm,
  and every recursion through it pays that size. The arm bodies therefore run out of line, via
  `crate::stack::outline`, a never-inlined call. Only the arm taken pushes its locals.
- A function that recurses and then does heavy work recurses first in a small frame, then runs the
  rest out of line. Examples: building a SELECT's FROM before planning its clauses, and
  materializing relations before joining and projecting them.
- Large values travel boxed: `EngineError` and `QueryPlan::Select` are boxed, and a regex program
  inside an `RExpr` is boxed. A `Result<T>` is then the size of `T`, not of the error.

Keep temporary state for overload selection and specialized SELECT execution
outside recursive operand resolution and input materialization. Even a path
that a nested query never uses can enlarge every recursive frame if inlined.

On glibc, a thread requesting 1 MiB can reuse a larger cached stack from
an earlier test. This can mask a failure seen when the depth tests run
alone. The Rust unit task disables the glibc thread stack cache for that
process so the depth tests exercise the requested budget in the full suite.

**Go: unbounded in practice.** Goroutine stacks grow on demand up to the runtime maximum (1 GB by
default), so the depth limit is the only bound needed.

**TS: 512 KB of V8 stack.** Every statement the parser accepts parses, plans, and executes, and
every statement it rejects is rejected, within 512 KB of V8 stack (`node --stack-size=512`). V8's
default is ~984 KB, nearly twice the budget. A host running the engine on a
`Worker` gets that thread's `resourceLimits.stackSizeMb`, which must cover the budget plus its own
usage. impl/ts/tests/depth_limit.test.ts enforces the budget in a child `node --stack-size=512`
process. That child (tests/depth_stack_child.ts) runs the Rust test's nesting vectors and a chain of
views, each at the deepest depth the parser accepts and just past it. Measured worst cases on
Node 26 at the limit, each shape in a fresh process: nested `WITH` ~410 KB, nested function calls
~390 KB, nested comparisons ~380 KB, nested derived tables ~370 KB, correlated scalar subqueries
~350 KB, and the other expression shapes (`ARRAY`, `ROW`, `CASE`, `CAST`, `COALESCE`, parentheses)
~330 KB. Before this budget, the expression shapes needed ~950 KB, nested `WITH` ~865 KB, and
nested derived tables ~775 KB. An overflow is a catchable `RangeError` rather than a process
abort, but it is still not a structured engine error.

V8's interpreter gives each local of a function its own register for the whole call, so a frame is
the sum of every branch's locals, not the largest branch's. The budget is kept the Rust way, by
keeping frames on recursive paths small:

- A function that dispatches over node kinds returns a call to a separate function for each large
  arm, so only the arm taken pushes its locals. `evalExpr` (whose frame was ~3.4 KB),
  `resolveNode`, and `parsePrimary` are thin `switch`/`if` dispatchers, and each arm function
  takes the narrowed node (`type Of<K> = Extract<RExpr, { kind: K }>`).
- A function that recurses and then does heavy work recurses first in a small frame, then runs
  the rest out of line. Each parser precedence level parses its first operand, then passes any
  operator chain to a `*Chain` method. The SELECT planner plans the FROM clause, joins, GROUP BY,
  and ORDER BY in separate methods, and runs the slot rebasing on the assembled plan. The executor
  tries its fast paths, and joins its materialized relations, outside the frame that materializes a
  derived or CTE body.
- Each call is a frame, and V8 frames are large (a fixed part plus the arguments), so recursive
  paths avoid pass-through levels: `parseExpr` absorbs the OR level, `planQuery` calls
  `planSelectPushed` directly, and a derived body is planned without the closure-taking wrappers
  it used to pass through.

`node --print-bytecode` reports each function's register file as its "Frame size". The budget
test fails, reporting the shape, when a change grows a frame on one of these paths.

## 7a. Input-size and identifier-length limits (landed)

The nesting-depth gate (§7) bounds the parse tree's **height**; two sibling gates — in the same
§13 family, all checked *before any cost is metered* (the §6 ceiling cannot catch parse-time
work) — bound its **breadth/total size** and its **identifier length**. Together with §7 they
close the input-hardening vectors for untrusted SQL: a hostile statement can be neither too tall,
nor too wide/long, nor name anything unboundedly.

**Input-size limit — `max_sql_length` (a per-handle setting).** A statement whose input text
exceeds the handle's `max_sql_length` (in **bytes**) is rejected with **`54000`
`program_limit_exceeded`** at the handle's parse entry, *before* lexing — so an adversarial 1 GB
query cannot exhaust parse memory/CPU (parsing is O(input), and the parse tree is O(input)). It is
a **per-handle setting** like `max_cost` ([api.md](api.md) §8): the default is **1 MiB**
(`DEFAULT_MAX_SQL_LENGTH = 1 << 20`), generous for hand-written / ORM SQL yet bounding the tree to a
few MB; **`0` is unlimited**, a trusted caller's opt-out (e.g. a bulk load). The cap is the
**maximum allowed** length — a statement of exactly `max_sql_length` bytes runs, one byte over
aborts (inclusive max, like §7's "exceeds the maximum"). The byte length is the **UTF-8 byte
count** — Rust `&str::len`, Go `len(string)`, and the TS core's `TextEncoder`-measured length all
agree, so the cap accepts/rejects identically across cores (§8); a core counting UTF-16 units would
diverge on multi-byte input.

*This single cap subsumes the parse-tree-breadth / node-count vector.* jed is **single-statement
per call** (`parse_sql` parses one statement, then `expect_eof`), and nothing in the grammar
desugars super-linearly (`BETWEEN` → 2 nodes, `IN (list)` / `CASE` stay flat `RExpr` nodes — §7),
so the AST node count is `O(input bytes)`: every node consumes ≥ 1 token consuming ≥ 1 input byte.
Bounding the input bytes therefore bounds the node count to within a constant — a 1 M-column
`SELECT`, a 200 k-element `IN` list, or a giant `VALUES` is just *bytes*, stopped by the same gate,
**without a separate node counter**. (Identifier length, below, is likewise ≤ the input size, but
gets its own tighter gate because identifiers persist to the catalog and keys.)

**Identifier-length limit — `MAX_IDENTIFIER_LENGTH = 63` bytes (a fixed constant).** A single
identifier — table / column / type / alias / function name — longer than 63 bytes is rejected with
**`42622` `name_too_long`**. The check sits in the **lexer**, at the identifier-token *producer*
(the same "bound at the producer" reasoning as §7's parser gate), so it bounds **every** identifier
on **every** parse path and fires during tokenization, before the parser dispatches. It bounds a
**bare** identifier (ASCII-only, so 63 bytes = 63 characters) and a **quoted** identifier alike —
for a quoted one the limit is on the decoded name's UTF-8 bytes (after `""` collapses to `"`, without
the delimiters), so `"café"` counts 5 bytes ([grammar.md](grammar.md) §3); a collation name after
`COLLATE` is a quoted identifier and is bounded the same way. A name taken from a text argument
(`nextval('…')`) or the host API is not length-checked — an over-long name simply names nothing.
A name the engine derives (a constraint, index, or owned-sequence auto-name) is cut to fit the
same 63 bytes, PostgreSQL's way ([grammar.md](grammar.md) §3.1), so it stays nameable from SQL.
**63** matches
PostgreSQL's `NAMEDATALEN − 1` boundary, but jed **errors** where PG silently *truncates* — jed has
no notices, and a silent truncation could collide two distinct names (a documented PG divergence,
CLAUDE.md §1). A fixed, cross-core-identical constant (§8), like `MAX_EXPR_DEPTH`.

**Conformance.** [../conformance/suites/resource/input_size_limit.test](../conformance/suites/resource/input_size_limit.test)
pins the input-size boundary cross-core via the `# max_sql_length: N` directive (a small cap makes
the boundary testable with tiny inputs; the 1 MiB default would need a > 1 MiB file), including a
multi-byte case that pins UTF-8 byte counting; gated by `resource.sql_length_limit`.
[../conformance/suites/resource/identifier_length.test](../conformance/suites/resource/identifier_length.test)
pins the 63/64-byte identifier boundary in several positions; gated by
`resource.identifier_length_limit`. Both are jed-specific, so **not** oracle-checked.

## 7b. Composite-type nesting-depth limit (landed)

§7's nesting counter and §7a's input-size cap both bound a **single statement** — its AST height
(§7) and its total byte size (§7a). One native-stack vector escapes both: a **composite-type chain**
built across *many* cheap statements (`CREATE TYPE c1 AS (x i32)`, `CREATE TYPE c2 AS (x c1)`, …).
Each statement is tiny (under the input cap) and shallow (under the nesting counter), but the chain's
**nesting depth grows without bound**, and that depth is a property of the *catalog graph* — resolved
at use/codec time, not visible in any one statement's AST. Every recursive walk **derived** from a
composite type (the value codec, the `eq3`/`lt3`/`gt3` comparator, `record_out`/`record_in`,
`resolve_col_type`) recurses to this depth, so a long enough chain overflows the native call stack —
the same hazard §7 guards for expressions, reached by a different door.

**The gate — a fixed `MAX_COMPOSITE_DEPTH = 32`, enforced at the two producers of catalog types.** A
composite type's *depth* is the length of its deepest chain of nested composites, counting itself: a
row of scalars is depth 1, and `cN AS (x c{N-1})` is depth N. An **array field counts as its element
type** — array levels are not composite levels (`composite_ref` looks through one array level the
same way the dependency-tracking and two-pass-load paths do), so `c31[]` contributes depth 31, not
32. The two producers:

- **`CREATE TYPE` (the in-scope §13 query gate) → `54001` `statement_too_complex`.** A new composite
  references only *existing* types (an unknown field type is `42704` — no forward references, so no
  runtime cycle), each of which already satisfies depth ≤ `MAX_COMPOSITE_DEPTH` (the invariant this
  gate maintains). So the new type's depth is `1 + max(field depths)`, computed by a small memoized
  recursion bounded by the limit; if it would exceed `MAX_COMPOSITE_DEPTH` the statement aborts. This
  is the **"bound at the producer"** rule §7 also follows: no over-deep type ever enters the catalog,
  so every later derived walk is transitively stack-safe with zero per-walk guards.
- **On-disk load (defense-in-depth) → `XX001` `data_corrupted`.** A conformant engine never *writes*
  an over-deep type (creation rejects it), so an over-deep chain in a file means tampering/corruption
  — treated like the existing dangling/cyclic-reference `XX001`. The two-pass load's acyclicity DFS
  is **extended into one pass that enforces acyclicity *and* depth**: it tracks a memoized absolute
  depth per type plus a descent guard. Both are needed — the descent guard (`levels_above >= MAX`)
  bounds the native recursion so the DFS itself cannot overflow on a deep tampered chain, while the
  post-compute `depth > MAX` value check catches an over-deep type reached through a memoized
  (already-`done`) shortcut, which the descent guard alone would miss when the catalog is colored
  bottom-up. The check runs **before** any store is built, so the subsequent `resolve_col_type` (and
  every later codec/comparator) walk is over a depth-bounded catalog.

**Why `32`, and why a fixed number.** Like `MAX_EXPR_DEPTH` (§7) it is a deterministic, cross-core
constant — the same `CREATE TYPE` is accepted or rejected with `54001` in Rust, Go, and TS alike (§8)
— rather than PG's runtime stack probe (PostgreSQL bounds composite nesting only by `check_stack_depth`,
a build/platform-dependent `54001`). `32` sits far above any real schema (composites nest a handful
deep in practice) yet well under the weakest core's native-stack limit for the derived codec/`record_in`
recursion, whose per-level frames are heavier than a parser level — so a tighter cap than §7's `256`
is the deliberate, defensible choice. It is a documented divergence from PG (the *overriding reason*:
cross-core determinism + the weakest core's stack, CLAUDE.md §1/§8/§13).

**Conformance.** [../conformance/suites/resource/composite_depth.test](../conformance/suites/resource/composite_depth.test)
pins the boundary cross-core: the chain `c1`…`c32` is accepted (depth 32 is declarable as a column,
exercising `resolve_col_type` 32 levels deep), `c33` aborts `54001`, depth is **max over fields not
sum** (two depth-31 fields are still depth 32), and an **array field counts as its element** (a
`c32[]` field is depth 33, rejected). Gated by `resource.composite_depth_limit`; jed-specific, so
**not** oracle-checked.

## 7c. Regex compiled-program size limit (landed)

The **third** structural-complexity trigger of `54001` ([regex.md](regex.md) §6). A regular
expression compiles to a flat NFA bytecode program (§ "`regex_compile` / `regex_step`" above), and
**bounded repetition `{n,m}` is unrolled** at compile (regex.md §3.3) — so a small *pattern* can
describe a very large *program* (`(a{1000}){1000}` ≈ 10⁶ instructions). The `regex_compile` cost
unit bounds this on a cost-limited handle (the ceiling aborts `54P01`), but the **unlimited** handle
(`max_cost = 0`, the trusted path) has no ceiling — so, exactly like `MAX_EXPR_DEPTH` (§7) and
`MAX_COMPOSITE_DEPTH` (§7b), a fixed **`MAX_REGEX_PROGRAM = 32768`** instruction cap is enforced at
the producer (the pattern compiler), aborting `54001` *projectively* — before the oversized program
is allocated, by checking the projected size of each `{n,m}` unroll rather than overrunning memory
and counting after. `2201B` (`invalid_regular_expression`) remains for a *malformed* pattern;
`54001` is for a *well-formed but too-large* one. `32768` sits far above any real pattern yet bounds
both the native allocation and the per-input-position O(|program|) match work. A deterministic,
cross-core constant (§8) — pinned in `impl/go/spec_constants_test.go` and the
[../conformance/suites/resource/regex_program_limit.test](../conformance/suites/resource/regex_program_limit.test)
boundary entry (gated by `resource.regex_program_limit`; jed-specific, **not** oracle-checked).

## 7d. JSON document and jsonpath nesting-depth limit (landed)

The **fifth** structural-complexity trigger of `54001`. JSON documents nest arbitrarily, and every
core walks them recursively (parser, `jsonb` codec, comparator, renderers, containment, mutators).
A 400 KB string like `rpad(repeat('[', 200000), 400000, ']')` crashed the Rust core and raised an
uncoded `RangeError` in TS. Neither §7 nor §7a sees it, because the depth lives inside a *value*,
not in the statement's syntax tree. The full design is [json.md §6.4](json.md): a fixed
**`MAX_JSON_DEPTH = 256`** is enforced where documents are produced. The text parser and every
constructor that nests values in a new container raise `54001`. A stored `jsonb` body deeper than
the limit is `XX001` (a crafted file, like §7b's catalog check). The jsonpath compiler counts its
own nesting against the same 256 (`54001`). The decoder applies that check to stored path text
as a structural guard, without evaluation charges, reporting corruption as `XX001`.
A deterministic cross-core constant (§8), pinned by
[../conformance/suites/resource/json_depth_limit.test](../conformance/suites/resource/json_depth_limit.test)
(gated by `resource.json_depth_limit`; jed-specific, **not** oracle-checked).

## 7e. View expansion limit (landed)

The **sixth** structural-complexity trigger of `54001`. Planning is unmetered, and a view expands like
a macro: views that each name the previous view twice expand to `2^d` view bodies, and each costs a
planning pass. §7 does not see this, because the expansion lives in the catalog, built by many small
`CREATE VIEW` statements, as §7b's composite chains do. A fixed **`MAX_VIEW_EXPANSIONS = 1024`**
bounds the views one view reference written outside any view body may expand to, itself included
(full rule: [views.md §4.1](views.md)). The planner's own repeated planning of pushed-down bodies
is kept linear separately ([planner.md §3.2](planner.md), *Planning work*), so with this limit a
statement's planning work is bounded by its text and the catalog it reads. A deterministic,
cross-core constant (§8), pinned by
[../conformance/suites/resource/view_expansion_limit.test](../conformance/suites/resource/view_expansion_limit.test)
(gated by `resource.view_expansion_limit`; jed-specific, **not** oracle-checked).

## 7f. IN-list expansion limit (landed)

`x IN (v1, v2, …)` is parsed **flat** — the parser collects the elements in a loop, one nesting
level for the whole list — so the §7 counter never sees it. It resolves to **one flat node** whose
operands are the per-element `x = vi` resolutions, in list order ([grammar.md §20](grammar.md)). The
node *is* the left-deep OR chain PostgreSQL defines `IN` as, `((x = v1 OR x = v2) OR …) OR x = vn`,
in every observable, and each core implements every consumer against that chain:

- **Value and cost** — the chain's `n − 1` `or` charges before any operand, then the operands left
  to right with the Kleene OR, stopping at the first TRUE (grammar.md §20).
- **EXPLAIN** — the chain's fully parenthesized rendering, `((((#1 = 1) or (#1 = 2)) or …)`.
- **Constant folding** ([planner.md §3.7](planner.md)) — the chain's bottom-up fold: while the folded
  prefix is a single operand, the next chain node folds as an `OR` does (evaluated when both
  operands are constants, else the connective rule); once the prefix is a chain, a node drops only a
  FALSE right operand. A list folded to one operand is that operand.
- **Estimates** ([estimator.md §7](estimator.md)) — the OR rule over the flattened equalities; the
  operator-node count (`n − 1` OR nodes plus the operands'); the owning relation of a join filter
  merged left to right, a prefix that a single relation owns being priced by its statistics exactly
  as the chain's node for that prefix is.
- **Point extraction** — the chain's disjuncts, in order, for the PK / index interval sets, tuple
  sets and GIN disjunctions of §3 "OR / IN-list".
- **Structural equality** (index-expression and partial-index matching) — an OR node and a list
  compare by their left spines: the same disjuncts in the same order. So `x IN (1, 2)` still matches
  a predicate written `x = 1 OR x = 2`.
- **The partial-index prover** ([indexes.md §9.1](indexes.md)) is the one consumer that visits the
  list as an *n*-ary OR rather than through its prefixes. Its answer is the chain's — OR is
  associative and every prefix match is also an element match — except where its step budget runs
  out, which now counts one step per element rather than per chain node. A compatibility pin,
  re-pinned in every core.

So no walk below the parser descends once per element, and the native stack a list needs does not
grow with its length.

**Before (the element cap).** The list used to *desugar* into the binary chain itself, as deep as
the list was long, and the recursive walks below the parser descended it: a 50 000-element list
overflowed the native stack in every core. A cap of 1000 elements (`MAX_IN_LIST_ELEMENTS`, `54001`)
bounded that depth, and the deepest passes walked the chain's spine iteratively to fit the §7.1
budgets. The flat node removes the cap's reason; the cap is gone.

**What is still bounded, and how.** Each operand `x = vi` holds its **own copy of `x`** — the
OR-chain model evaluates the left operand once per element compared (§3), so the resolved tree
carries it per element. The resolved size, and the resolve work, therefore grow as the size of `x`
times the element count: the one place a statement's resolved size is not linear in its text. The
gate: **`MAX_IN_LIST_EXPANSION = 1 048 576`, checked in the parser.** A list of two or more elements
whose left operand's **token count** times its **element count** exceeds it aborts with **`54001`
`statement_too_complex`** at parse time, with no position (a program limit — [error-fields.md
§10.2](error-fields.md)), identically in every core: the lexers produce the same tokens
([grammar.md §3](grammar.md); a negative literal `-1` is two). A one-element list is its single `=`
and copies nothing, so it is never rejected. A bare-column list takes up to 1 048 576 elements —
more than a statement under the default `max_sql_length` (1 MiB, §7a) can hold — so for the common
shape the input-size limit binds first; a trusted caller who lifts `max_sql_length` gets lists of a
million keys. Everything else a list costs is linear or `n log n` in its text: parsing, resolving
each element, the point set's canonicalization (sorted, de-duplicated — §3), the estimator's
duplicate-equality test (bucketed by literal), and EXPLAIN's rendering; evaluation is metered per
element (`or` and `=` charges, §3). The `IN (subquery)` form is a separate shape and is not bounded
by this gate (its folded list is a value list, §3); `x = ANY(ARRAY[…])` is a flat node with one copy
of `x` and needs no gate.

**Conformance.** [../conformance/suites/resource/in_list_expansion.test](../conformance/suites/resource/in_list_expansion.test)
pins the chain's costs on a 1 000-element and a 5 000-element list, the merged point lookup, and the
expansion boundary on two operand shapes (`statement error 54001` one element past it), gated by
`resource.in_list_expansion`; [../conformance/suites/query/in_list_flat_explain.test](../conformance/suites/query/in_list_flat_explain.test)
pins the chain's rendering, folding, estimates and join-prefix pricing. jed-specific (PostgreSQL
bounds a list only by memory), so not oracle-checked. Each core's stack-budget test (§7.1) runs a
200 000-element list on the budgeted stack.

## 7g. Bind-parameter index limit (landed)

A statement's parameter table is sized by the **largest** index it names, so `SELECT $4294967295`
allocated four billion slots before any cost was metered — a fatal out-of-memory, not an engine
error. The lexer bounds the index at **`MAX_PARAM_INDEX = 65535`** (PostgreSQL's wire-protocol
limit on the parameters of one statement); a larger index is `42601` ([api.md §5](api.md),
[grammar.md §5](grammar.md)). Pinned cross-core by
[../conformance/suites/resource/param_index_limit.test](../conformance/suites/resource/param_index_limit.test)
(`resource.param_index_limit`); jed-specific in its trigger, so not oracle-checked.

## 8. Result-amplifying scalars and decimal transcendental work

`repeat`, `lpad`, and `rpad` retain their one `operator_eval`. After strict NULL
handling and the existing structural limit checks, they charge `scalar_byte` for
input UTF-8 bytes (`s`, plus `fill` for padding), guard, determine the exact output
UTF-8 bytes without allocating a character array or result, charge those output
bytes, and guard again **before** allocating. Non-positive lengths/counts and an
empty repeat input return empty without byte charges. Padding still rejects a
requested character length above `0x3fffffff`, even with empty fill. All three
also reject output UTF-8 bytes above that cap (`54000`). Products are checked
before multiplication. Truncation and empty fill charge their actual output,
not the requested length. Default fill is one ASCII space. Strict NULL and
unselected CASE arms perform no byte work. These rules include nested calls,
projections, predicates, writes, RETURNING, and prepared execution.

Decimal `sqrt`, `exp`, `ln`, `log`, `log10`, `power`, and `pow` retain their
`operator_eval` and charge `decimal_transcend` inside their exact kernels.
Each charged step uses `D = 32 + sum(precision(arg) + scale(arg)) + abs(rscale)`
and `W = ceil(D/4)^2`; square-root steps multiply W by the bit length of D.
The arguments are the step's current operands, not the original SQL operands.
Charge and guard before the kernel entry's work and before each series or
repeated-squaring iteration. Range-reduction square roots and preliminary
logarithm estimates use the same meter. This deliberately conservative logical
work measure is independent of the host limb representation and wall clock.
The exact charge sites are specified alongside the kernels in decimal.md.

### 8.1 Output-constructing kernels

> **Status: S1–S5 implemented** in all three cores (`resource/scalar_output.test`,
> `resource/scalar_output_json.test`, `resource/scalar_output_render.test`,
> `resource/scalar_output_regexp.test`, `resource/scalar_output_extract.test`). S5 closed the last
> constructing kernels a survey of the function catalog found unclassified: the text forms of jsonb
> extraction, which render an object or array member with escapes.

The `repeat`/pad rule generalizes. A kernel that **builds** a variable-width value
can produce bytes that no earlier charge paid for. It can combine operands
(`s || s` doubles a value that was read once), or expand one
(`replace(s, 'a', s)`). A recursive CTE, or a chain of CTEs, applies such a kernel
over and over, so a few cost units can grow a value geometrically. Before this
rule, 20 recursive steps of `replace(s, 'a', 'aa')` built a 512 KiB string for 159
units, and 30 steps would build 512 MiB for about 240. Covered kernels therefore
charge `scalar_byte` for each byte of their **output**, measured as
`payload(result)` from the memory schedule ([memory.md](memory.md) §3). That is
UTF-8 bytes for text (the measure `repeat` and the pad functions already charge),
the byte length for `bytea`, element headers plus element payloads for arrays,
and node headers plus contents for `jsonb`. Every core already implements this
measure for the query-memory account, and `spec/cost/memory_sizes.toml` pins it.

Covered kernels fall into two classes.

**Growth kernels: charge after construction.** The result is at most a small
constant multiple of the operands' payloads, so building it before measuring it is
bounded overshoot. After the kernel builds a non-NULL result, it charges
`scalar_byte × payload(result)` and guards before returning. Growth kernels
reserve **nothing** against the scalar allowance. They are the bulk constructors
of ordinary work, such as `UPDATE t SET tags = array_append(tags, x)` over a large
table, and the allowance is a cumulative per-statement total with a finite
default, so it would reject that work by default. The values they leave in
buffered rows are counted by the query-memory account ([memory.md](memory.md)
§2).

**Amplifiers: size, charge, and reserve before construction.** A single call can
multiply its input by a factor that an operand controls. The kernel charges its
input scan, guards, computes the exact output size without building the output,
applies any structural cap, charges `scalar_byte × size`, guards, reserves `size`
against the scalar allowance ([memory.md](memory.md) §1), and only then builds.
`repeat`, `lpad`, `rpad` (above) and the decimal transcendental kernels are the
existing members. The amplifiers below include `regexp_match` and `regexp_matches`: nested
groups capture the same text once each, so the pattern multiplies the subject by its group
count (up to about 16k groups under `MAX_REGEX_PROGRAM`, [regex.md](regex.md) §6).

| Kernel | Class | Slice | Input charge | Output size |
|---|---|---|---|---|
| `ARRAY[…]` constructor | growth | S1 | — | `payload(array)` |
| array `\|\|`, `array_append`, `array_prepend`, `array_cat` | growth | S1 | — | `payload(array)` |
| bytea `\|\|` | growth | S1 | — | byte length of the result |
| text `\|\|` | growth | S1 | — | UTF-8 bytes of the result |
| `overlay` (text, bytea) | growth | S1 | — | UTF-8 bytes (text) or byte length (bytea) of the result |
| `replace(s, from, to)` | amplifier | S1 | UTF-8 bytes of `s` | UTF-8 bytes of the result |
| `regexp_replace` | amplifier | S1 | `regex_step`, plus UTF-8 bytes of the replacement once per match | UTF-8 bytes of the result |
| `array_replace(a, old, new)` | amplifier | S1 | `payload(a)` | `payload(result)` |
| `array_to_string(a, sep [, null_string])` | amplifier | S1 | `payload(a)` | UTF-8 bytes of the result |
| `regexp_match`, `regexp_matches` | amplifier | S4 | none beyond `regex_step` | Σ `payload` of the capture arrays |
| `concat` (spread or `VARIADIC`) | growth | — | — | UTF-8 bytes of the result |
| `concat_ws` (spread or `VARIADIC`) | amplifier | — | — | Σ UTF-8 bytes of the non-NULL arguments' text + (count − 1) × UTF-8 bytes of the separator |
| `format` | amplifier | — | UTF-8 bytes of the format string | UTF-8 bytes of the literal text plus each conversion's text and padding |
| jsonb `\|\|`, `jsonb_set`, `jsonb_set_lax` (its set branches), `jsonb_insert`, `json[b]_build_array`/`_object` (spread or `VARIADIC`), `json[b]_object(text[] [, text[]])`, `to_json`, `to_jsonb`, `array_to_json`, `row_to_json`, `JSON_SCALAR`, `JSON_SERIALIZE`, `jsonb_path_query_array`, `JSON_QUERY` when a wrapper builds an array | growth | S2 | — | `payload(result)` |
| `jsonb_pretty` | amplifier | S2 | `payload(jsonb)` | UTF-8 bytes of the result |
| `encode`, `quote_literal`, `quote_ident`, `quote_nullable`, `like_escape`; casts from an array, `bytea`, or `jsonb` to `text`, and from `jsonb` to `json` | growth | S3 | — | UTF-8 bytes of the result |
| element-wise `bytea[]` → `text[]` cast | growth | S3 | — | `payload(array)` |
| `to_char` (every overload) | growth | — | — | UTF-8 bytes of the result |
| jsonb `->>`, `#>>`, `jsonb_each_text`, `jsonb_array_elements_text`, when the member they return is an object or array | growth | S5 | — | UTF-8 bytes of the rendered member |

The amplifiers' exact sizes:

- `replace`: `len(s) + count × (len(to) − len(from))` in UTF-8 bytes, where `count`
  is the number of non-overlapping leftmost matches of `from`. An empty `from`
  matches nothing, so the size is `len(s)`. Counting the same matches in UTF-16 (TS)
  gives the same `count`, because matches of well-formed strings fall on code-point
  boundaries in both encodings.
- `regexp_replace`: the kernel first runs its whole search, recording every match's
  capture slots. That is the search the kernel already performs, and it charges the
  same `regex_step`s. Sizing and building expand the template once per match, and a
  reference to an unset or absent group (`` with fewer groups) expands to nothing, so
  the output does not pay for that walk. The kernel therefore charges `scalar_byte` for
  the replacement's UTF-8 bytes once per match, and guards, before it sizes. The size is the UTF-8 length of the unmatched spans plus each
  match's expanded replacement (literal characters, `\1`–`\9`, `\&`, `\\`). The
  build then splices from the recorded matches without searching again, so
  regex cost is unchanged.
- `regexp_match`, `regexp_matches`: the kernel first runs its whole search (`regexp_match`'s
  first match, or every non-overlapping match for `regexp_matches` with `g`), recording each
  match's capture slots, exactly as `regexp_replace` does. Each match's one-dimensional `text[]`
  is `ARRAY_DIM + Σ (VALUE + UTF-8 bytes of the group's span)` over the reported groups (groups
  1..n, or the whole match when the pattern has no group); an unset group is a NULL element, a
  bare `VALUE`. A core measures each span in O(1) from a prefix of UTF-8 offsets over the subject,
  so sizing never walks the output. Sizing does read every group of every match, so the kernel
  charges each match's array as it sizes it and guards after each; a pattern with thousands of
  groups cannot size many matches past the ceiling. It reserves the sum once, before any row is
  built or produced. No match charges nothing.
- `array_replace`: `payload(a) + Σ (value_bytes(new) − value_bytes(e))` over the
  matched elements `e`. Elements that compare equal can still differ in payload, for
  example decimals of different scale.
- `array_to_string`: `Σ len(item) + (k − 1) × len(sep)` in UTF-8 bytes over the `k` printed items
  (each non-NULL element's output text, plus `null_string` for each NULL element when it is
  given), or 0 when `k = 0`. A core renders each element to measure it, since each is bounded by
  its input; a finite `timestamptz` element also charges one `timezone` unit, as the array → text
  cast does. Separator and null string repeat per element, which is why this kernel is an
  amplifier ([array-functions.md](array-functions.md) §15).
- `jsonb_pretty`: the UTF-8 length of the rendering, computed by walking the tree
  with the renderer's exact whitespace rules. A container contributes its brackets,
  a newline plus `4 × depth` spaces before each member and before the close, a
  comma between members, and `": "` plus the escaped key for each object member.
  Each scalar contributes its own rendered length; a core may render scalars one at
  a time to measure them, since each is bounded by its input. Indentation makes the
  output grow with depth times node count (depth ≤ `MAX_JSON_DEPTH`,
  [json.md](json.md) §6.4), which is why this kernel is an amplifier.
- `concat_ws`, `format` ([string-functions.md](string-functions.md) §6): each argument the
  function uses is rendered to its output text first, which is bounded by its input (a
  `timestamptz` charges its `timezone` unit then). `concat_ws` sizes the joined text;
  `format` parses its whole format string in one pass, reporting a malformed specifier in scan
  order, and sizes the literal spans plus each conversion's (quoted) text and its padding
  spaces. Padding is never materialized before the reservation.

`replace`, `regexp_replace`, `array_to_string`, `jsonb_pretty`, `concat_ws`, and `format` also reject a size above
`MAX_RESULT_CHARS` with `54000`, before the output charge, like `repeat`. The array
amplifiers (`array_replace`, `regexp_match`, `regexp_matches`) have no structural cap; the
cost ceiling and the scalar allowance bound them.

Rules for both classes:

- A NULL result, whether from strict NULL short-circuiting or from the kernel
  itself, charges nothing. So do unselected `CASE` arms.
- A growth kernel whose operands are all **constant** charges nothing. Constant
  means built only from literals, parameters, and pure operations over them: no
  column, outer column, subquery, clock read, or host function. This is the
  `rexpr_is_constant` predicate that GIN admission ([gin.md](gin.md) §6) and the
  estimator already share. Such a result is fixed by the statement and its
  parameters, the way a literal is, so it cannot grow from row to row. Without
  this rule, `x = ANY(ARRAY[1, 2, 3])` would pay for the array's 112 bytes on every
  row it filters. Each kernel decides on its own operands: in
  `array_append(ARRAY[1], col)`, the inner constructor is free and
  `array_append` is charged. Amplifiers are charged even with constant operands,
  because `replace('aaaa', 'a', '<long literal>')` multiplies the statement text.
- The charge comes on top of the kernel's existing `operator_eval` (and
  `regex_step`, and so on). It applies wherever the kernel runs: projections,
  predicates, writes, `RETURNING`, index expressions, generated actions, and
  prepared execution.
- Cost wins. Every charge is guarded before the amplifier reserves, so when both
  gates reject a step, `54P01`/`54P02` is reported, not `54P04`.
- A cast to `varchar(n)` is charged for the full render, before the length
  truncates it, since the render is what was built.
- The estimator counts no `scalar_byte` for these sites, as for `repeat` and the
  pad functions: they are size extras without admitted value-size facts
  ([estimator.md](estimator.md) §8.2).

**Not covered**, and why:

- `ROW(…)`: a composite is a named type with a fixed field list, so growth by
  nesting needs a deeper type for each level. That requires DDL, and the composite
  nesting limit (§7b) bounds it. Row-value comparisons build transient rows on
  every evaluation, and charging them would tax keyset predicates such as
  `(a, b) > (1, 'x')` for no protection.
- Results that are an operand or part of one, or an operand-sized copy:
  substrings (including `regexp_substr` and the regex `substring`), trims, `split_part`, `set_byte` / `set_bit`,
  subscripts and slices, jsonb extraction that returns jsonb (`->`, `#>`, `jsonb_each`,
  `jsonb_array_elements`) or a member's own text (a string, number, or boolean through
  `->>`, `#>>`, and the `_text` set-returning functions), `json` extraction (its members'
  verbatim text), `jsonb_strip_nulls`, `array_remove`, jsonb `-`, `CASE`, `COALESCE`,
  `GREATEST`/`LEAST`, and range set operations (`range_merge`, `*`, `+`, `-`), whose bounds
  are operand bounds.
- Kernels whose output stays within a constant multiple of the original input no
  matter how often they are applied: `translate` (each character maps to at most
  one character of at most 4 bytes), `upper`/`lower`/`initcap`, `reverse`,
  `decode`.
- Renders of fixed-width or decimal values (casts to `text` from integer, float,
  decimal, boolean, uuid, and date/time/interval types, and the element-wise array
  casts from them, `to_hex`, `chr`): bounded by a constant or by a digit count that
  `decimal_work` already charges. A `timestamptz` render additionally charges one
  `timezone` unit per finite instant for its session-zone lookup.
- The digest functions `md5`, `sha224`, `sha256`, `sha384`, and `sha512`: the
  output is a constant 28 to 64 bytes whatever the input, so no chain of them
  can grow a value. They read their operand once, as `upper` or `length` do.
- Casts that return their input's text unchanged (`json` and `jsonpath` to `text`),
  and renders that jed does not implement yet (casts to `text` from composites and
  ranges). The missing renders join the table when they land: each escapes its
  input, so each can grow it.
- `to_timestamp`, `to_date`, `to_number`: they build a fixed-size value (a decimal bounded by the
  template's digit count) from one scan of their input ([formatting.md](formatting.md) §9).
- Parsing text into an array, `json`, `jsonb`, composite, or range: the result is
  bounded by the input text, and getting back to text for another round needs a
  covered renderer. `string_to_array`, `regexp_split_to_array`, and `regexp_split_to_table` are the same
  case: their pieces partition the subject, so their text never exceeds it, and the
  array adds at most one element header per character.
- Aggregates (`json_agg`, `jsonb_object_agg`, `array_agg`, `string_agg`, …): each input came from a
  charged row, and the retained inputs are Q2 operator state ([memory.md](memory.md) §6).
- Set-returning functions: each row they produce charges `generated_row`. The
  exceptions are `regexp_matches`, whose rows are capture arrays, and the jsonb `_text`
  forms, whose container members are renders (above).
- Host functions: outside the engine's guarantees (CLAUDE.md §13).

**Follow-ons.** New constructing kernels (`concat`, `format`, `array_fill`) join this table when
they land. Path evaluation
inside jsonpath (`jsonb_path_query`, `@?`, `JSON_QUERY`) is metered separately by the
`jsonpath_compile` and `jsonpath_step` units ([jsonpath.md](jsonpath.md) §7). The S2
charge on `jsonb_path_query_array` covers only the collected result.

Cost is a work budget, **not a memory limit**. Independent allocation budgets —
the cumulative scalar allowance (`54P04`) and the live query-memory account
(`54P05`) — are specified in [memory.md](memory.md). Both cost counters saturate at i64 MAX;
no amount of charged work can wrap a counter and disable a ceiling.
