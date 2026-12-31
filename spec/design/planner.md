# The planner: explicit optimizer-pass structure — design

> How a SELECT becomes an executable plan, and where each optimization lives. The planner
> is a **deterministic rule engine** whose cost-based single-relation and join choices have
> landed: it resolves
> the query into a **logical plan**, applies **rewrite rules** (WHERE contradiction detection and
> WHERE/ON predicate pushdown — §3), and then runs **physical/access-path selection** — a fixed, ordered list of discrete rules,
> each a single function owning its gate and its action. This doc is the contract all three
> cores implement in lockstep (CLAUDE.md §2). It exists because the passes used to be fused
> into one `planSelect` function per core; the observable behavior — which plan is chosen,
> what it costs ([cost.md §3](cost.md)), how it renders ([explain.md §4](explain.md)) — is
> **unchanged** by the split and stays pinned by the conformance corpus.

## 1. The pipeline

A query statement moves through these stages, per core:

```
parse                    → AST
resolve                  → the LOGICAL plan     (stage 1 — planSelect's body)
  constant folding       → each expression folded as it resolves (§3.7)
rewrite rules            → logical plan         (stage 2 — rewriteWhere, §3)
physical selection       → physical decisions   (stage 3 — optimizeSelect, §4)
—— the planner ends here ——
bind params              → values for $N
  (custom plan)          → stages 1–3 again with the values, when the plan read one (estimator.md §6.1)
fold uncorrelated        → subquery results as constants
execute                  → rows                 (exec-time lane selection, §6)
```

Entry points (each core spells the same decomposition in its own convention):

| stage | Go | Rust | TS |
|---|---|---|---|
| resolve → logical plan | `planSelect` (planner.go) | `plan_select` (executor/planner.rs) | `planSelect` (executor.ts) |
| WHERE rewrite | `rewriteWhere` (rewrite.go) | `rewrite_where` (executor/rewrite.rs) | `rewriteWhere` (rewrite.ts) |
| physical selection | `optimizeSelect` (optimize.go) | `optimize_select` (executor/optimize.rs) | `optimizeSelect` (optimize.ts) |
| access-path mechanisms | access_path.go | executor/access_encode.rs | executor.ts (`detect*`) |

**Virtual generated columns are expanded at resolve.** A reference to a virtual generated column
resolves to its generation expression over the same relation instance
([generated-columns.md §5](generated-columns.md)), so every stage below — folding, conjunct order,
contradiction detection, pushdown, the access-path and index-matching detectors, the estimator, the
touched set — sees an ordinary expression over stored columns, and none needs a rule of its own. A
predicate on one is matched against an expression index on its (uncoerced) expression; the NoREC
`virtual_column` scenario checks the expansion against the written-out expression.

Two stages that look planner-shaped deliberately are **not** in the planner:

- **`foldUncorrelatedInPlan` is not a rewrite rule.** It marks each uncorrelated subquery to
  run once, on first use, and runs the key-bound sources among them ([cost.md](cost.md) §3
  "Subqueries") — execution needs bound parameters, so it runs **after** bind, between the
  planner and the executor. A stage-2 rewrite rule is a
  pure plan→plan transform; it sees a parameter's value only as a custom plan's literal
  ([estimator.md](estimator.md) §6.1), never by executing anything.
- **Exec-time lane selection is not physical selection** (§6). The executor's dispatch
  (`execSelectEmit`) picks *how* to run the chosen plan — streaming vs. buffered vs.
  vectorized — from facts that are not plan properties: whether the meter is unmetered,
  whether the store is file-backed, the session's `work_mem`. The plan cache shares one
  plan object across sessions with different meters and stores, so these gates structurally
  cannot move to plan time. Lane choice never changes the rows **or the cost** (the
  streaming/spill invariance contracts — [streaming.md §6](streaming.md),
  [spill.md §6](spill.md)); plan choice changes both.

[Diagnostic plan requests](plan-replay.md) restrict stage 3's candidate
inventory for one root SELECT. Resolve and rewrite remain authoritative.
A position specified by the caller precedes connected-extension pruning,
driver selection and cost comparison. No forced plan can supply its own
predicates, bounds or estimates.

## 2. Stage 1 — the logical plan

Resolve builds the logical plan: the FROM scope (tables, CTEs, SRFs, derived tables,
LATERAL), join predicates, WHERE, GROUP BY / aggregates / grouping sets, window specs,
HAVING, projections, ORDER BY, DISTINCT, LIMIT/OFFSET — every clause bound to typed,
slot-indexed resolved expressions. The invariant that defines the stage boundary:

> **Resolve decides names, types, and errors — never an access path.** Every physical
> field of the plan is zero-valued when resolve hands it over; only stage 3 writes them.

The plan carries one **annotation** computed at the end of stage 1 that is not an
optimization: the per-relation **touched set** (`relMasks` — `computeRelMasks`), the
columns the query statically references. It is a **correctness** input to the lazy/masked
scan ([large-values.md §14](large-values.md)) and a cost input (cost.md §3 "the touched
set"); a wrong mask is a disk-mode NULL-folding bug, not a slow plan. It therefore lives
with resolution, not with the rules.

## 3. Stage 2 — rewrite rules

### 3.0 Filter conjunct order (`query.filter_conjunct_order`)

Before stage 2 sees a predicate, resolve **cost-orders** the top-level AND chain of every WHERE (of a
SELECT, UPDATE, or DELETE, at any nesting depth, and a view's WHERE read or written through), every
join's ON (MERGE's included), and every HAVING. The conjuncts are flattened through `AND` nodes only
and **stable-sorted** by a two-part key, ascending:

1. whether the conjunct contains a **correlated subquery** — a subquery whose plan references this
   query level or an enclosing one, which the uncorrelated fold leaves in place to test per row
   ([cost.md](cost.md) "Subqueries"); an uncorrelated subquery does not count, since it runs once;
2. the conjunct's estimated `operator_eval` count for one evaluation, the estimator's `nodes(c)`
   ([estimator.md](estimator.md) §8.2): every interior node, every short-circuit operand counted,
   plus a folded `IN` list's values and a quantified comparison's known elements. A call of host
   code counts its function's declared cost in place of its one node, as the meter charges it
   ([builtin-registration.md §3.3 item 5](builtin-registration.md); corpus
   `query/host_operator_facts_jed.test`).

Ties keep source order, and an already-ordered chain is left exactly as written; a reordered chain is
rebuilt left-deep. The key reads the resolved tree only, after constant folding (§3.7), and a
parameter's value only through the custom-plan frame, as the estimator does. A subtree that folded
is one constant leaf and counts no node (`d <> COALESCE(0, 1)` is `d <> 0`, one node); one whose
fold failed (`1 / 0`) keeps its nodes (`expr/conjunct_order_folding.test`,
`expr/conjunct_order_folding_explain.test`). The order is therefore deterministic and identical on
every core.
Because the tree is the resolved one, a positive `x BETWEEN lo AND hi` is already `x >= lo AND x <= hi`
([grammar.md](grammar.md) §21): its two comparisons are two conjuncts, each keyed on its own, while
`NOT BETWEEN` (a `NOT` over that AND) is one (pinned by `expr/between_conjunct_order.test`).

This is PostgreSQL's `order_qual_clauses`, which sorts a scan's, join's, or aggregate's quals by
`cost_qual_eval`, with jed's own per-row cost estimate in place of PostgreSQL's `procost` sums. Its
observable purpose is the guard idiom written either way round: `WHERE 10 / d > 1 AND d <> 0` runs the
one-node `d <> 0` first, and the filter's qual-list stop ([cost.md](cost.md) §3) keeps the division
off a `d = 0` or NULL row. With equal estimates the written order decides, so `10 / d > 1 AND
d + 0 <> 0` still divides first, as in PostgreSQL.

Two later points sort again with the same key, because they join conjuncts from different clauses
into one filter, as PostgreSQL's flattening does:

- a derived body's own WHERE together with the conjuncts §3.2 pushes into it (a view's, a derived
  table's, an inlined CTE's body), and
- a relation's scan-pushed filter, which joins pushed ON and WHERE conjuncts (§3.2–§3.3).

A pushed conjunct is non-trapping (§3.5), and a stable sort keeps the relative order of conjuncts
already sorted, so neither re-sort runs a conjunct that can trap on a row it did not reach before.

Not sorted, as in PostgreSQL, which evaluates them as written: a partial index's WHERE, `ON CONFLICT
… DO UPDATE … WHERE`, a view's WHERE evaluated as its check option, a MERGE `WHEN … AND` condition, and
every value context ([cost.md](cost.md) §3) — an `AND` under `OR`, `NOT`, or `CASE`, the select list,
`CHECK`. A deliberate difference remains where PostgreSQL's planner moves a qual elsewhere first:
it can reorder correlated `EXISTS` predicates with a join, while jed preserves the
conjunct's position even for [existence joins](#332-existence-joins). A `security_barrier` view lets PostgreSQL keep an
expensive (ten operators or more) outer qual after the view's quals, while jed's pushed conjuncts,
all non-trapping and pure, always sort with the body's.

The order is cost-visible — the short-circuit skips different conjuncts — and EXPLAIN renders every
filter in this evaluation order. Because the estimator folds AND selectivities left to right with a
ceiling at each step ([estimator.md](estimator.md) §7.1), it can also change an estimate and so a
selected plan.

Stage 2 sits at a fixed position in each core's `planSelect`, after the logical plan and its
`relMasks` annotation are complete and before `optimizeSelect`. Its one driver, `rewriteWhere`, runs
contradiction detection (§3.1) and, when that does not fire, predicate pushdown of the WHERE (§3.2)
and of each join's ON (§3.3) — including into the body of a CTE inlined at its reference (§3.4). It
records its decision in a `pushdown` annotation of the plan and **never rewrites `filter` or an
ON**: the complete WHERE and every complete ON remain the input every access-path detector,
index-nested-loop detector, hash-key detector, join-dependency walk, touched-set walk, and
selectivity rule reads, so bounds and estimates see exactly the predicates they saw before.
Execution reads the annotation: a contradiction reads nothing, a pushed filter runs inside its
relation's scan, and only the **residuals** (`postJoinFilter`, and each join's residual ON) are
evaluated over joined rows. The one rewrite that does change a predicate is §3.2's **body
pushdown**, and it changes only a derived table's (or an inlined CTE's, §3.4) *body*, which is
planned again as if the conjuncts had been written there.

The contract every rewrite rule meets:

- **Plan→plan and pure** — it transforms the logical plan; it never executes anything. It reads a
  parameter's value only as the estimator does — through the custom-plan frame
  ([estimator.md](estimator.md) §6.1), where a bound parameter is a literal and an unbound one is a
  literal of unknown value.
- **Results-identical, and never a new error.** The same rows on every core. A rewrite may
  evaluate an expression on rows the unrewritten plan would not reach only when that expression is
  unable to trap (§3.5); it may skip evaluations the unrewritten plan performs — exactly as a
  scan bound already does — so an error that plan would raise can go unraised. Error visitation, and
  the point where a cost ceiling aborts (54P01), are defined by the selected (rewritten) plan, as for
  every physical choice ([estimator.md](estimator.md) §1). This holds under the left-to-right
  `AND`/`OR` short-circuit ([cost.md](cost.md) §3), whose skips depend on conjunct order: a moved
  conjunct is non-trapping (§3.5), so running it ahead of an earlier conjunct cannot raise,
  and it only removes rows; the conjuncts left behind keep their §3.0 order. So every conjunct
  of the rewritten plan runs on a subset of the rows where the unrewritten AND would reach it —
  reordering by pushdown can skip an error, never introduce one.
- **Cost-identical, or an explicitly decided cost change.** Cost is an observable cross-core
  contract (CLAUDE.md §13, cost.md §1). Textbook rewrites — constant folding, CSE,
  short-circuiting — **drop `operator_eval` charges**, so each rule records its cost decision here
  and re-pins the affected `# cost:` corpus entries in the same change; never a silent apply.
- **A NoREC relation in the same change** ([conformance.md §8](conformance.md)) — the
  metamorphic sweep does not discover new optimizations on its own.

CSE and redundant-recheck elimination remain unimplemented; each would need its own cost decision
under this contract. Constant folding (§3.7) is implemented.

### 3.1 Contradiction detection (`query.where_contradiction`)

Flatten the WHERE's top-level AND-chain (nested ANDs included; an OR, NOT, or any other node is one
opaque conjunct). The WHERE is a **contradiction** when any of these plan-time proofs holds:

1. a conjunct is the literal `FALSE` or a literal `NULL`;
2. a conjunct is a comparison (`= < <= > >=`) between two literals that is never TRUE — either side
   NULL, or a same-kind literal pair whose order fails the operator; text literals are compared only
   by `=` (byte identity — every jed collation is deterministic, [collation.md](collation.md) §6),
   never by ordering, which a collation may decide;
3. among the conjuncts that compare a **bare column** with a literal, the estimator's contradiction
   inventory ([estimator.md](estimator.md) §7.1) finds a NULL literal or two comparisons on the same
   column with no common value (`x > 5 AND x < 3`, `x = 1 AND x = 2`, `x = 1 AND x > 1`), under the
   same literal comparison and text-equality restriction as rule 2.

Rule 3 deliberately admits only bare columns: a column has one value per row, while a structurally
equal expression may not (`random() > 0.9 AND random() < 0.1` can be TRUE). A bound parameter is a
literal here, so a custom plan ([estimator.md](estimator.md) §6.1) proves `x > $1 AND x < $2` with
contradicting values exactly as the literal query does, and a bare boolean parameter bound to
FALSE or NULL is a FALSE/NULL conjunct; an unbound parameter is never proven. Disjunctions and
non-column operands are never proven; a missed proof only forgoes the optimization. Contradictions
over a scan key's parameters that a plan does not prove remain the runtime empty-bound rule of
cost.md §3.

**Cost decision.** A contradictory SELECT reads **no relation**: no base table page or row, no SRF
generated row, no `cte_scan_row`, no derived or inlined-CTE body, and no FROM-less virtual row. Nothing
is charged for them. Everything above the FROM runs over the empty input exactly as it would over an
empty table: an ungrouped aggregate produces its one row (its `row_produced`), HAVING is evaluated
once on it, GROUP BY/window/DISTINCT/ORDER BY produce nothing. Uncorrelated expression subqueries run on
first use, as for any query, so only those the empty input's evaluation reaches run. Each set-operation arm and each subquery is its
own SELECT and is judged independently. The streaming pull lane keeps its lane and simply produces
nothing.

**UPDATE and DELETE** (`dml.where_contradiction`). The same three proofs apply to a mutation target's
resolved WHERE, taken **before** its uncorrelated subqueries fold: execution, DML EXPLAIN, and the
estimator then judge the identical predicate, and a folded subquery value — a data-dependent constant —
never feeds the proof (`x = (SELECT NULL)` is not proven, exactly as in a SELECT). A writable-CTE
mutation is judged the same way. The target access path is still selected (§5.5) and rendered, but
not executed.

**Cost decision (UPDATE/DELETE).** A proven mutation reads **no page or row of its target** and charges
nothing for them: no `page_read`, `storage_row_read`, WHERE, assignment, CHECK, or RETURNING
evaluation. No row is affected, so no per-row volatile assignment (`nextval`) runs, no referential
action fires, and RETURNING yields an empty result. Uncorrelated subqueries in the WHERE, SET list, and
RETURNING list still fold once and are charged, as for any mutation. Like any zero-row
DML, it leaves the target's statistics fresh and changes no persistent state, so it publishes nothing
([statistics.md](statistics.md) §2, [transactions.md](transactions.md) §2.1).
Previously such a mutation scanned its selected path and evaluated the WHERE per scanned row; a
provably empty key bound already charged nothing and is unchanged.

### 3.2 WHERE pushdown (`query.where_pushdown`, `query.derived_pushdown`)

With no contradiction, each top-level WHERE conjunct, in its §3.0 order, is **pushed** toward relation
`i` when all of these hold:

- it references at least one column, and every column it references belongs to relation `i` (an
  outer reference makes it unsafe, below);
- a **correlated LATERAL** relation accepts only the body form below. A conjunct over a
  table function, a `VALUES` body or a non-pushable output of a lateral relation stays outside;
- no outer join NULL-extends relation `i`: for the left-deep FROM, `joins[k]` LEFT marks
  `rels[k+1]`, RIGHT marks every `rels[0..k]`, FULL marks both;
- the conjunct is **pushdown-safe** (§3.5): a tree of AND/OR/NOT over comparisons (`= <> < <= > >=`,
  except a collated ordering comparison), IS [NOT] NULL, IS [NOT] DISTINCT FROM, [NOT] LIKE / ILIKE with
  a proven pattern, and boolean-valued operands, whose operands are **non-trapping value
  expressions**: bare columns, literals, parameters, and the casts and built-in functions the catalog
  classifies `traps = false`, applied to non-trapping value expressions. Every such node is unable to
  trap and reads only the current row, so evaluating it on a row the join would have discarded can
  neither raise an error nor change a value. Arithmetic, trapping casts and functions, CASE,
  subqueries, and outer references stay in the residual.

A pushed conjunct then takes the first of these forms that applies:

1. **Body pushdown** (`query.derived_pushdown`) — relation `i` is a derived table, or a reference to
   a CTE inlined at its reference (§3.4), whose body is **body-pushable** (below) and every column
   the conjunct references is a **pushable output column** (below). The conjunct is rewritten with
   each reference replaced by the body column that output reads, and moves *into* the body — into
   every SELECT of a set operation. Applies with any number of FROM relations, including one
   (`SELECT … FROM (SELECT …) d WHERE d.k = 5`).
2. **Scan pushdown** — the SELECT has at least two FROM relations. A base table (`query.where_pushdown`)
   or a derived table, CTE reference, set-returning function, or catalog relation
   (`query.derived_pushdown`) runs the conjunct over its own rows before they reach the join.
3. Otherwise the conjunct stays in the residual (a single-relation SELECT gains nothing from a scan
   pushdown: the filter would run on the same rows either way).

A derived body is **body-pushable** when it is

- a SELECT with no `LIMIT` or `OFFSET` that is either ungrouped or **grouped by exactly one grouping
  set with at least one key** — a plain `GROUP BY` (`HAVING` admitted), not `ROLLUP`, `CUBE`, several
  `GROUPING SETS`, or an aggregate without grouping keys — with or without window functions, and with
  or without `DISTINCT ON`; or
- a **set operation** (`UNION`, `INTERSECT`, `EXCEPT`, each with or without `ALL`, nested to any
  depth) with no `LIMIT` or `OFFSET` of its own, whose two arms are both body-pushable.

`VALUES` and a nested `WITH` are not. Output column `j` of a body-pushable body is **pushable** when

- for an ungrouped SELECT, its select-list item is a bare column of the body;
- for a grouped SELECT, its select-list item is a **grouping column**: a key of the grouping set that
  is a bare input column (a column grouped through its table's primary key, aggregates.md §16,
  counts; an expression key such as `GROUP BY k + 0`, an aggregate result, or an expression over a
  grouping column does not);
- for a SELECT with window functions, additionally, the item is a bare `PARTITION BY` key of **every**
  window function of the SELECT ([window.md](window.md) §3, §5.1): a window without `PARTITION BY`, or one
  that partitions by an expression (`PARTITION BY k + 0`) or by other columns only, blocks the column.
  In a grouped SELECT the key is the grouping column itself (window keys resolve against the grouped
  row);
- for a SELECT with `DISTINCT ON`, additionally, the item's column is one of the `ON` keys
  (grammar.md §11.1): an output that is not an `ON` key, or an expression key such as
  `DISTINCT ON (k % 2)` (whose output is computed, and whose input column is not itself a key), blocks
  the column. This matches PostgreSQL, which pushes a qual into a `DISTINCT ON` subquery only when it
  references `DISTINCT ON` columns alone;
- for a set operation, column `j` is pushable in both arms **and** each arm's column type reaches the
  set operation's unified output type by a **value-preserving widening** (§3.6), recursively: the same
  type, an integer width (`i32` under `i64`, and arrays or records that differ only in integer
  widths), `i16`/`i32`/`i64` under `decimal`, `f32` under `f64`, or an arm column of the NULL type. The
  conjunct was resolved against the unified type, so a widened arm receives it with the widening
  applied to the arm column (§3.6).

Each admitted shape preserves the answer because a pushdown-safe conjunct over bare output columns
gives the same answer for every row in one **equality class** (equal values compare equal under every
admitted comparison, NULLs are one class to IS [NOT] NULL / IS [NOT] DISTINCT FROM, and every jed
collation is deterministic):

- `DISTINCT` keeps or drops whole classes, so filtering before or after deduplication agrees.
  `DISTINCT ON` keeps one row of each `ON`-key class, so a conjunct over a non-key column could
  change which row survives; a conjunct over `ON` keys alone keeps or drops whole classes, so it
  moves (grammar.md §11.1);
  `ORDER BY` (without `LIMIT`) reorders only.
- A grouped body's groups are classes of its grouping keys, so a conjunct over grouping columns keeps
  or drops **whole groups** before they are aggregated; `HAVING` then judges the surviving groups as
  before. With several grouping sets a column is NULL in rolled-up rows whatever its input value, so
  filtering the input would change them; an ungrouped aggregate always produces its one row.
- A window function reads only its own partition, and partitions are equality classes of the
  `PARTITION BY` keys, bucketed by value-canonical form with NULL as one class exactly as grouping
  buckets ([window.md](window.md) §3). A conjunct over columns every window partitions by therefore
  keeps or drops **whole partitions** of every window, and each surviving row's window values — its
  rank, frame, running or whole-partition aggregate, `lag`/`lead` neighbors, `ntile` bucket — are
  computed over exactly the partition they were before. A column some window does not partition by
  would cut into that window's partitions and change its values; a window without `PARTITION BY` has
  one partition, the whole input.
- A set operation matches rows by NULL-safe equality of whole rows, so the left and right rows of
  any match judge the conjunct alike: `filter(A op B) = filter(A) op filter(B)` for every operator and
  multiplicity (an `EXCEPT ALL` right row the filter drops could only have cancelled a left row the
  filter also drops).

Every argument above needs the conjunct to give one answer for every member of an equality class.
Comparisons, null tests, LIKE over text (not over a `bpchar` subject, which reads the padding — [bpchar.md](bpchar.md) §7), and every function and cast classified `traps = false` with
`preserves_equality = true` do — a host function, operator or registered cast by its function's
declaration (§3.5): equal arguments give equal results. A cast classified
`preserves_equality = false` does not, nor a host call not declared to preserve equality: `decimal` and the floats have equal values that render
differently (`1.5 = 1.50`, `-0 = 0`), so `x::text = '1.50'` can separate rows `DISTINCT`, a grouping,
a window partition, or a set operation's match treat as one. A conjunct containing such a cast is
therefore body-pushed only into a **non-matching** body: every SELECT it reaches is ungrouped, has no
`DISTINCT` and no window function, and every set operation on the way is `UNION ALL`. Otherwise it
takes the scan form (when the SELECT has another relation) or stays in the residual. Scan and ON
pushdown filter a relation's rows before anything matches them, so they need no such condition.

**Body form.** A derived body's pushed conjuncts — the WHERE's, after any §3.3 ON conjuncts pushed
to the same relation — are appended to the body's own WHERE as a left-deep AND: `((W AND c1) AND c2)`,
or `(c1 AND c2)` when the body has no WHERE, and the whole chain is then cost-ordered again (§3.0). In a grouped body the WHERE is the
pre-grouping filter, so the conjuncts run **below the grouping**, over the input rows. A set-operation
body appends the same conjuncts, each rewritten to that arm's own columns, to the WHERE of every
SELECT of its tree, which keeps its operators, unified types, and `ORDER BY`. The body (each SELECT of
a set operation) is then **planned again from its syntax** with that WHERE, so its own stage 2
(contradiction; pushdown, including into its own derived tables) and stage 3 (access paths — the
pushed conjunct can now bound the body's key) treat it exactly as if it had been written in the body. Planning a body again has no other effect:
in particular the statement's CTE reference counts, and so every CTE's inline/materialize mode, are
unchanged. A conjunct that moved into a body is evaluated nowhere in the outer SELECT.

**Planning work.** Planning is unmetered, so its work must not grow faster than the statement.
Planning each body in full and then again with its pushed conjuncts doubles the work per nesting
level: a chain of `d` derived tables or views, each with a `WHERE` that pushes into the next, took
`2^d` plannings. Each core therefore plans a derived body (and the body of a CTE inlined at its
reference, §3.4) in two passes when the enclosing SELECT
has a WHERE, an ON, or pushed conjuncts of its own (the only SELECTs that can push into a body):

1. The body's **shape** is planned first. A shape is resolved like any body, through stage 2, but
   its own derived bodies are planned once, as shapes, and it skips the second pass below and
   stage 3. Stage 2 of the enclosing SELECT reads only the shape's output columns and the
   pushability above, never the plans of the shape's own relations. Inside a shape, a reference to
   a view already planned during the same outermost view expansion is therefore replaced by a
   row-less relation with that view's output columns.
2. After stage 2, every shaped body is planned for real from its syntax, with whatever stage 2
   pushed into it (possibly nothing). Rebuild a correlated LATERAL body's scope from the exact
   prefix of relations before it, with their flat offsets and visible inner join labels, chained to
   the same enclosing scope. Whole-row references see only NULL extension by joins within the
   prefix. A later RIGHT or FULL join cannot affect them. A parenthesized join keeps its lateral fence
   ([grammar.md §15](grammar.md)). The pushed conjunct reads only the lateral body's own outputs.
   The body's original references to earlier relations keep their outer levels and slots.

A SELECT with no WHERE, ON, or pushed conjunct plans each body once, for real. Every body is
therefore planned for real exactly once per real planning of its enclosing SELECT, and shapes are
linear in the size of the expansion, so a chain of `d` views plans in `O(d)` and `d` nested derived
tables in one statement in `O(d²)` (`d` is bounded by `MAX_EXPR_DEPTH`, [cost.md](cost.md) §7).
The passes change no result, cost, estimate, plan, or error. A shape counts each CTE reference its
body makes, and the real plan that replaces it restores those counts, so every CTE keeps its mode. A
shape's view expansions are discarded instead, and only the real plans count them toward
`MAX_VIEW_EXPANSIONS`, which bounds the expansion itself ([views.md](views.md) §4.1).

**Scan form.** The conjuncts scan-pushed to a relation form its **pushed filter**; all conjuncts that
were neither scan- nor body-pushed form the **residual**. Each is rebuilt as the **left-deep AND of its
conjuncts**, the pushed filter cost-ordered (§3.0) and the residual in its WHERE's order (so a filter of `n` conjuncts has `n − 1` AND nodes; the original WHERE's
AND nodes are not charged anywhere). Ordinary column slots are unchanged in the plan's copy; execution
evaluates a copy rebased to the relation's own row.

**Execution.** A base table's pushed filter runs wherever its rows are read — the materialized scan,
the per-outer-row index-nested-loop fetch, and the bounded spill lane — on each row the access path
admits, after its `storage_row_read` and before it is admitted to the query-memory row account or
reaches a join: a row that is not TRUE is dropped there. Any other relation is first produced exactly
as before (a derived or inline-CTE body runs, a materialized CTE's buffer is copied with its
`cte_scan_row` charges, an SRF or catalog relation generates its rows), with its rows reserved as
before; its pushed filter then runs over those rows in production order and releases each rejected
row's reservation before the join reads the relation. The residual, when present, is evaluated on
each joined row exactly where the complete WHERE used to be; when nothing remains there is no
post-join filter at all.

**Cost decision.** A scan-pushed conjunct charges its `operator_eval` (and size-scaled comparison
units) once per **admitted or produced row** of its relation — repeated per outer row for an
index-nested-loop inner — instead of once per **surviving joined row**; rows it rejects never reach
the ON predicate, hash build/probe, the residual, or (for a base table) the row account. A
body-pushed conjunct charges wherever the replanned body evaluates its WHERE — per body row, or per
admitted base row when the body pushes it further — and, when it bounds the body's access path, the
rows it excludes are never read, projected, or charged at all. In a grouped body that is per **input
row** below the grouping, instead of once per group row above it; the rows it rejects are never
grouped or aggregated (no aggregate-argument, `FILTER`, or `HAVING` work for a dropped group). In a set
operation it charges once per row of **each arm**, instead of once per combined output row; the rows it
rejects never reach the combine. Below a window it charges once per input row, before the window stage,
instead of once per window output row (the same number of rows for an ungrouped body); the rows it
rejects are never partitioned, sorted, or given a window value (no window argument, frame, or `FILTER`
work for a dropped partition). The residual charges as the old WHERE did, over joined rows. Both
rules are unconditional (PostgreSQL's choice), so the change is usually a reduction but is not
monotone: when a join discards more rows than it multiplies, evaluating the conjunct on every base row
can cost more than evaluating it on the few joined survivors — and likewise on every input row of a
grouped body that the conjunct cannot bound, rather than on its few groups, or on every arm row of a
deduplicating set operation, rather than on its distinct survivors. The
estimator models the split ([estimator.md](estimator.md) §8.3), so cost-based join search sees it, and
the actual meter remains authoritative. Because only non-trapping conjuncts move, pushdown never raises
an error the unrewritten plan would not; it can leave unraised an error on a row the moved conjunct
now rejects first — an ON-predicate error on a pair, a body's select-list error on a body row, or an
aggregate- or window-argument error in a group or partition the conjunct drops — the same narrowing a scan bound already
performs (PostgreSQL pushes the same quals, so it skips the same errors).

EXPLAIN renders a scan-pushed filter on its relation's node (`Scan`, `Subquery`, `CTE Scan`, `SRF`,
`Catalog Scan`), a body-pushed conjunct inside the body's own plan (below a grouped body's
`Aggregate` and below a `Window`; once under each SELECT of a set operation), and the residual as the
Filter node ([explain.md](explain.md) §5).

**Frequency.** A materialized CTE (§3.4) accepts only scan pushdown because references share
its buffer. A correlated LATERAL body stays a dependent join. It runs its new plan once per
left row, charging the body form above on each invocation. There is no separate scan filter
on a correlated relation.

### 3.3 ON pushdown (`query.on_pushdown`)

Each join `joins[k]` with an ON flattens the ON's top-level AND-chain. A conjunct that is
pushdown-safe and references exactly one relation `i` is pushed toward `i`
when the join kind allows it:

- **INNER**: `i` is either input — `rels[k+1]`, or any `rels[0..k]`;
- **LEFT**: `i` is the right input `rels[k+1]` (the NULL-extended side);
- **RIGHT**: `i` is one of the left inputs `rels[0..k]` (the NULL-extended side);
- **FULL**: never (both sides are preserved).

A conjunct that filters the *preserved* side of an outer join is never pushed: it decides which
preserved rows match, not which survive. A left input `i ≤ k` additionally must not be NULL-extended
by an earlier join `joins[0..k-1]` (the §3.2 rule applied to that prefix): filtering a NULL-extended
relation before its own outer join would manufacture NULL-extended rows that the ON — perhaps
`x IS NULL` — would then judge differently. A later join never matters: it consumes this join's output,
which pushdown does not change.

A pushed ON conjunct takes the same body or scan form as a WHERE conjunct (§3.2); unlike the WHERE,
ON pushdown always has at least two relations, so the scan form is available for any uncorrelated
relation. On a correlated LATERAL relation, only the body form applies. A relation's
pushed filter, and a derived body's appended conjuncts, collect the pushed conjuncts — each join's
ON conjuncts in join order, then the WHERE's — before the §3.0 re-sort. Each join's remaining ON conjuncts
form its **residual ON**, the left-deep AND in the ON's order; when none remains the join has no ON predicate at
all (an INNER join then pairs every surviving row, a LEFT/RIGHT join NULL-extends a preserved row only
when the other side has no surviving row).

**Execution and cost.** Exactly as §3.2: the pushed conjunct runs on each admitted or produced row of
its relation instead of on every candidate pair, and the residual ON is evaluated wherever the
complete ON was — nested loop, hash join (after key match), index nested loop, N-way step, streaming
and spill lanes. Hash keys, index-nested-loop bounds, and N-way ON ownership are still detected from
the complete ON; the hash keys are always cross-relation equalities and therefore always remain in
the residual. The cost decision is §3.2's: per relation row instead of per pair, unconditional, not
monotone, modelled by the estimator. EXPLAIN shows the residual ON on the join node (`on:conjuncts=N`
/ VERBOSE `on=<expr>`, omitted when none remains) and the pushed conjuncts on the relation, as §3.2.

### 3.3.1 Equality edges from WHERE

For a SELECT over two or more non-lateral base tables with only INNER and
CROSS edges, require every complete WHERE and ON conjunct to pass §3.5.
Skip this rewrite above 64 top-level WHERE conjuncts to bound the depth
of synthesized predicates even for a balanced input expression.
After contradiction detection, move eligible top-level WHERE equalities
into empty CROSS edges. Use the ordinary costed hash key eligibility
(same-type hashable bare columns of two distinct local relations). Assign
the equality to the edge introducing the later authored relation. For
each such edge take the first eligible earlier partner in WHERE evaluation
order and include all eligible equalities between that same pair in that
order. Leave other partners in WHERE. This keeps the edge ready as soon
as the pair is present, even in a cyclic graph.

Treat each filled edge as INNER with the left-deep conjunction as its ON.
Keep the complete original WHERE as an access proof (including replay of
`inl@where`), and omit moved terms from the post-join filter. Each moved
predicate is rechecked on candidate pairs exactly as for authored ON.
No changes to the touched set. No movement through an outer join, dependent
input or potentially trapping predicate. This makes hash joins available
without requiring them when a point probe or nested loop costs less.

**Shared hash key proof.** Ordinary hash joins and the existence rules below
use the same test for a pair of bare columns compared by exact equality.
Require the same resolved type, including nominal host identity, and
compatible key images. A host type must use the same layout class and
width on both sides, including inside an array. A type modifier alone
need not match. Admit key-encodable scalars, including comparable host
types with class or custom keys, arrays of those scalars, and supported
ranges. Use the declared equality key, including a host's custom key,
never a substitute based on storage width alone. Keep enums, records,
composites, types without equality or a hash key image (including the
jsonb class), and arrays of excluded elements out. Do not infer a key
through a cast or a host callback. A deterministic collation preserves
byte equality ([collation.md §7](collation.md)).
Other join-specific gates still apply.

### 3.3.2 Existence joins

After ordinary access selection, consider a top-level WHERE conjunct
`EXISTS (SELECT ...)` or its direct negation in a SELECT over one base
table without LIMIT or OFFSET. Preserve the position of the conjunct,
the original subplan, column masks, binding, validation and access choices.
This physical choice applies only to that occurrence. Keep the ordinary
correlated path outside the following proof.

* The inner body is a plain SELECT over one base table. Exclude WITH,
  lateral or derived sources, set operations, grouping, aggregates, HAVING,
  windows, DISTINCT, ordering, LIMIT and OFFSET. Require every resolved
  projected expression to be a literal or a bare local column, to avoid
  skipping effects. Exclude a proven empty inner or outer WHERE.
* Split at top-level AND in evaluation order (at most 64 inner terms).
  Take one or more equalities of bare columns between the local table
  and the immediately enclosing table in either orientation, each satisfying
  the shared hash key proof above. For a single inner table also allow
  a candidate predicate comparing a bare local column with a bare column
  of the immediately enclosing table, in either orientation, using
  `<>`, `<`, `<=`, `>` or `>=` without collation. The remaining terms
  must be local, pass §3.5 and contain no outer references. Rejoin the
  terms within each class in order with left-deep AND. No other outer
  references may affect the inner result.
* Let P be estimated rows read by the selected outer scan, before its
  residual filter. Require P ≥ 8. Compare the [estimated](estimator.md#existence-join-estimates)
  cost of one full inner scan, its local filter, a set build and P probes
  to P probes of the [first-match path](#333-indexed-existence-joins)
  when eligible and supported by statistics or index-only, using its
  search-cost floor, or P times the original inner plan cost otherwise.
  See the [residual evidence rule](estimator.md#existence-join-estimates).
  Use the set only on a strict
  win. Use saturated arithmetic throughout. Retain ordinary selective
  probes where the build would cost more.

On the first evaluation, stream the inner table once at the statement
snapshot. Retain the distinct non-NULL key tuples passing the local
filter in a spillable key set. The build can read just the touched columns
into a reusable row, provided the set owns each retained key. Probe once
per reached outer row. A NULL
component on either side cannot match. Return a two-valued boolean,
negating it for the anti-join. Preserve outer duplicates. This rule
does not change IN or NOT IN, which have different NULL semantics.
No results or spill state survive statement execution.

With a candidate predicate, a distinct key alone cannot establish
existence. Use the ordinary spillable hash join's candidate storage
instead. Preserve each qualifying inner row with its framed key, in
scan order, including duplicates. After verifying the complete key,
test the candidate predicate against that row and the current outer
row. Stop on the first TRUE. FALSE and UNKNOWN advance to the next
candidate. Preserve the same probe order and stop rule after spill.
The index alternative in §3.3.3 instead keeps all non-key terms in
authored order as its residual and can stop on the same proof. These
rules let ordinary, semi and anti joins share match enumeration while
each controls how many matches to consume.

An unsafe inner predicate can make the difference observable. PostgreSQL
may evaluate a division while scanning unmatched inner rows of a semi-join.
Jed keeps the correlated plan in this case. A preceding false equality can
skip that division under the ordinary evaluation order (§2). See
`subquery/existence_join.test` and the oracle override ledger.

### 3.3.3 Indexed existence joins

Consider specializing an existing indexed correlated plan at the same
conjunct before comparing its cost with a hash build (§3.3.2). Use it
whenever eligible unless the hash build wins. This path has no build cost.
Allow any outer scan size, including an outer ORDER BY, LIMIT or OFFSET.
Keep the other eligibility checks in §3.3.2 with these refinements.

* Require exactly one correlation equality on the first inner table,
  served by its selected secondary B-tree bound with one exact equality
  column, one source (the outer column) and no range. An unbound suffix
  is fine. Retain the ordinary proof of index eligibility.
* Optionally allow one further base table in an INNER JOIN in that order.
  Require a single bare-column equality in ON, in either orientation,
  of the same allowed types as the correlation. The selected inner probe
  must fix the second table's entire single-column primary key from the
  first table with just that source and no range. Keep the local WHERE
  terms in order as one residual.

For each non-NULL probe, walk matching secondary entries in physical key
order. A single table without residual needs just the first index key.
Otherwise fetch each candidate by its storage key. For a join, skip a
NULL join key or a missing target and evaluate the equality on each hit.
Test the residual on the resulting row. Stop immediately at the first
qualifying row. A NULL outer key or exhaustion means no match. Apply
the original NOT, if present. Do not change outer ordering, bounds,
duplicate handling or early termination.

Repeated probes may use the lower-bound descent to narrow the upper-bound
search. If the next separator excludes the high endpoint, only the first
child can contribute. Preserve inclusive and exclusive endpoints, including
at separator equality. Leaf searches may compare packed keys directly and
stop on the first excluded key. The resulting child and entry windows, page
charges, and first-match stop must be unchanged. [Prepared probe reuse](api.md)
never shares a search position between executions.

### 3.4 Inlined CTE bodies (`query.derived_pushdown`)

An inlined CTE runs in place at its reference, like a derived table ([cte.md](cte.md) §3), so a
conjunct over the reference can move into its body (§3.2 body form) — but only if the body is planned
at that reference. A CTE's inline/materialize mode is decided from its reference count after its
owning query is planned, while stage 2 of the SELECT holding a reference runs before then; so the
decision to plan a body at its reference is made from the statement's syntax instead, when the `WITH`
is planned.

**Inlined at its reference.** A CTE is **inlined at its reference** when all of these hold:

- it is a query CTE (not data-modifying), not recursive, and not marked `MATERIALIZED`;
- its **static reference count** across later CTE bodies and the primary is exactly 1. Later
  means later in **binding order**, which for `WITH RECURSIVE` is dependency order
  ([recursive-cte.md §3](recursive-cte.md)). A forward reference therefore counts. The
  writable-CTE count ([writable-cte.md §3](writable-cte.md)) follows nested-`WITH` shadowing
  and includes references in query and data-modifying parts alike. Count subqueries throughout
  each part, including `DISTINCT ON` and sort keys, aggregate `FILTER`, `WITHIN GROUP` and
  aggregate sort keys, inline and named window definitions, and `JSON_TABLE` inputs. A
  database-qualified relation names a catalog table and never contributes to a CTE's count;
- its definition (below) does not reference an enclosing query level — a correlated nested-`WITH` body
  stays an ordinary CTE.

`NOT MATERIALIZED` with one reference qualifies; with two or more it does not (each reference then runs
the definition, as before): planning a body at every reference of a multiply-referenced CTE would
re-plan a chain of them exponentially.

**Single-reader fence.** The limited, single-reader case in [cte.md §3](cte.md)
can also use the reference as its physical execution site. In this case the
consumer keeps its WHERE intact and the body receives no pushed conjuncts.

**Planning.** The CTE's **definition** is planned when the `WITH` is, as every CTE is, but with
**reference expansion off**: within it, a reference to another CTE inlined at its reference is not
expanded. The definition supplies the CTE's output columns and types and surfaces its errors at the
same point as before; it runs only if its reference is never expanded. (A candidate whose definition
turns out to be correlated is planned again with expansion on, and is not inlined at its reference.)

A FROM reference to such a CTE, planned for real (not as a shape, §3.2) with expansion on, is
**expanded**: the CTE's body is planned there, from its syntax, against the CTE bindings earlier than
it in scope and no enclosing scope — exactly as its definition was — with the derived-table machinery
of §3.2: its shape first when the referencing SELECT can push, then the real plan with whatever stage
2 pushed into it. The relation is then both a CTE reference and a derived body: stage 2 treats it as
a derived table (body pushdown when body-pushable, scan pushdown otherwise), and stage 3 as the same
fence. Expanding a body has no other effect: CTE reference counts are restored (as for §3.2's second
planning), so every other CTE keeps its mode.

A binding is **expanded at most once per statement**: the first expanded reference marks it, and any
later reference planned for real — which, for a correct static count, never occurs — keeps the plain
CTE reference. An expanded CTE is always **inlined** whatever its final reference count (a reference
without its own body then runs the definition in place), so a missed static reference can never make
the expanded body and a materialized buffer disagree. Together these bound the planning work: each
definition is planned once (twice for a correlated candidate) and each body is expanded at most once,
so a chain of `d` such CTEs plans in `O(d)`.

**Data-modifying parts.** A single reference from the source query of an `INSERT`, a `MERGE`
`USING` query or a subquery of a write uses this same rule. This includes an `UPDATE` assignment
and a `DELETE` predicate. The source list of an `UPDATE … FROM` or `DELETE … USING` is planned as a
`USING` query and follows it too ([grammar.md §64](grammar.md)). Static counts fix the modes before the writes execute.
Once a mode is fixed to materialize, no subsequent write plan can expand that binding: any
predicate moved into an expanded body would be lost when execution reads the shared buffer.
Resolving the `RETURNING` schema and typing parameters must leave the expansion available for
the write's real plan. The source is planned once per write, against the earlier bindings and
the same pre-statement read pin. A data-modifying CTE itself always runs to completion and
materializes its `RETURNING` rows.

**Execution.** An expanded reference runs its own body in place, exactly as an inlined CTE's body runs
at its reference today (in the declaring `WITH` node's frame, charging its intrinsic cost, its rows
re-measured under the reference's touched mask); its scan-pushed filter, if any, runs over those rows
as §3.2's. A CTE that is not expanded is unchanged.

**Cost decision.** An expanded reference charges what its body plan charges. With nothing pushed
into it the body plan is the definition's — so the cost is unchanged — except where its own references
to other CTEs inlined at their references are now expanded and take their pushdowns. A conjunct pushed
into the body charges as §3.2's body form: per body row (or per admitted base row when it moves
further), and not at all on rows a bound it enables excludes; it is no longer evaluated on the
reference's rows. Like every pushdown, the decision is unconditional, the estimator models it (the
reference's estimate is its own body's), and the actual meter is authoritative. Because only
non-trapping conjuncts move, no new error is raised; one on a body row the conjunct now rejects can go
unraised, as for a derived table.

**EXPLAIN.** An expanded reference's `CTE Scan` node carries its body plan as children, like a
`Subquery` node, and EXPLAIN ANALYZE attributes the body's actual work there. The `CTE` definition
node under the `WITH` node then renders no body (it would never run); its estimate is still the
definition's rows with zero cost, as for any inlined CTE. A CTE that is not expanded — materialized,
or unreferenced — keeps its body under the `WITH` node
([explain.md](explain.md) §5).

### 3.5 The safe-conjunct gate (`query.safe_conjunct_gate`)

A conjunct moves (§3.2–§3.4) only when it is **pushdown-safe**: evaluating it on any row of its
relation, in any order relative to the other conjuncts, raises no error and yields the value it would
have yielded where it was written. The gate is decided per node over the resolved expression:

- a **predicate** node is AND / OR / NOT over predicates; a comparison (`= <> < <= > >=`) between two
  non-trapping value expressions, unless it is an ordering comparison (`< <= > >=`) under a non-`C`
  collation (its sort-key kernel can fail on unloaded collation data); IS [NOT] NULL or IS [NOT]
  DISTINCT FROM over non-trapping value expressions; a proven LIKE or regular expression (below); or a non-trapping value
  expression itself (a bare boolean column, a boolean function such as `starts_with`, a cast to
  `boolean`);
- a **non-trapping value expression** is a bare column, a literal, a parameter, or one of these over
  non-trapping value expressions:
  - a **cast** whose row in [casts.toml](../types/casts.toml) is classified `traps = false`, without
    a `numeric(p,s)` typmod (whose rounding can overflow, `22003`); a `varchar(n)` length only
    truncates. The resolver records the classification on the cast node from the cast's source and
    target types, since the node itself carries only its target;
  - a call of a **built-in function** whose catalog name is classified `traps = false`
    ([functions.md](functions.md) §15) — the scalar function calls and the text case folders
    (`lower`/`upper`, collation.md §16). The classification is name-level, so the planner looks it up
    by the call's catalog name;
  - a call of a **host function**, a **host operator** or a **registered host cast** whose function
    declares `traps = false` and is not `volatile` ([builtin-registration.md](builtin-registration.md)
    §3.3 item 1, D2; Go `HostFunction.WithTraps(false)`). Its `preserves_equality` declaration
    plays the catalog field's part in §3.2's body rule. The declaration is the host's, trusted as
    declared (extensibility.md §2): a false one can raise an error the query as written avoids. A
    volatile function never moves, whatever it declares — moving it would change how often it runs;
    a `traps = false` built-in is immutable by definition. The resolver records the class on the
    call node from the function's declarations;
  - an **integer `/` or `%`** (both operands, and so the result, of an integer type) whose divisor is
    a **plan-time literal** (below) that is NULL or an integer outside {0, −1}: integer division and
    modulus trap only on a zero divisor (`22012`) and on `MIN / −1` (`22003`);
  - `substr` (also `substring`) on text or bytea with an omitted length, or a **plan-time
    literal** length that is NULL or a non-negative integer. Only a negative length can raise
    `22011`. The window never exceeds the input ([cost.md](cost.md) §8.1);
  - a proven `regexp_like` call (below). The `substr` and `regexp_like` proofs preserve equality
    and still require every argument to be non-trapping.

Everything else stays in place: `+ - *` and unary minus (overflow), a decimal or float `/` or `%`,
an integer one by a column or by 0 or −1, every trapping cast or function, `CASE` / `COALESCE` /
`GREATEST` / `LEAST`, array, range, and json operators, an unproven regular expression, subqueries,
outer references, and every host function, operator or cast whose function declares nothing (the
default: may trap, does not preserve equality) or is volatile. A
`traps = false` classification asserts that the kernel raises nothing for any argument values, is
immutable, and reads only its arguments and the handle's immutable Environment data; cost (`54P01`)
and the plan-defined query-memory aborts are not traps — their visitation is defined by the selected
plan (§3).

**Plan-time pattern proofs (LIKE).** `s [NOT] LIKE p` and `s [NOT] ILIKE p` trap (`22025`) only when
the pattern ends with an unpaired escape character. The gate admits one when `s` is a non-trapping
value expression and `p` is a **plan-time literal** whose value is NULL (the result is NULL, no
match runs) or text in which every `\` is followed by another character, read left to right in
pairs. The matcher only ever reads the pattern at the pair boundaries of that scan, so such a pattern
never reaches the error. ILIKE folds both sides 1:1 by code point and no character folds to `\`, so
the unfolded pattern decides. `LIKE … ESCAPE e` desugars to `like_escape(p, e)`, which traps, so it is
never admitted.

**Plan-time pattern proofs (regular expressions).** Once a pattern is available, `s ~ p`, `~*`,
`!~`, `!~*`, and `SIMILAR TO` trap only when it fails to compile (`2201B` malformed, `54001` too
large, regex.md §7). The match itself is a total Pike-VM run, bounded only by the cost meter.
The gate admits one when `s` is a
non-trapping value expression and either the pattern was a constant compiled at resolve (regex.md
§5 — a malformed constant fails the statement there), or it is a plan-time literal whose value is
NULL (no match runs) or text that compiles — for a case-sensitive match. A `~*` / `!~*` **parameter**
pattern is never proven: its case fold reads the Environment's casing table, which can change which
patterns compile (`[Z-a]` is valid, `[z-a]` is not). A `SIMILAR TO` pattern is proven in its
dot-all compile mode (regex.md §8f.2). The proof compiles
the pattern once at plan time (unmetered, bounded by `MAX_REGEX_PROGRAM`); execution compiles it
exactly as before, so no cost changes but the conjunct's placement.

For `SIMILAR TO p [ESCAPE e]`, a parameter can leave `similar_to_escape(p [, e])` in
the pattern slot. Require every argument to be a plan-time literal. NULL makes the strict
translation NULL. Otherwise, run the ordinary translation (including its escape and separator
checks) and dot-all compilation as the proof. A failure at either step keeps the predicate in
place. The executable tree keeps the translation and per-row compile. Its operands are constant
under [cost.md](cost.md) §8.1, so the translation cannot reserve scalar bytes.

`regexp_like(s, p [, flags])` uses the same proof for `p`. The optional flags must be a plan-time
literal. A NULL flag or pattern makes the strict result NULL. Otherwise only the empty string or
a string of `i` flags is valid. The latter requires a program precompiled at resolve, just as for
`~*`. A global flag or an unknown flag leaves the call where written. The proof never executes a
match and does not cover functions that amplify their input or validate further arguments.

A plan-time literal is a literal or a **parameter**, read through the custom-plan frame exactly as
contradiction detection reads it (§3.1, [estimator.md](estimator.md) §6.1): in the probe frame,
reading the parameter's value marks the statement parameter-sensitive and the proof fails, so the
probe plan keeps the conjunct in place; each execution then plans with its binding, where the bound
value decides. An unbound parameter is never proven. So `WHERE a.s LIKE $1` is pushed when `$1` is
bound to `'ab%'` and kept in the residual when it is bound to `'ab\'`, where it raises `22025` on the
first joined row it is evaluated on. The integer-divisor and regex proofs read a parameter the same
way (`WHERE a.k % $1 = 0` moves when `$1` is 2 and stays when it is 0;
`joins/safe_conjunct_proofs_explain.test`).

**Cost decision.** The gate decides only *which* conjuncts move; each moved conjunct is charged by its
form exactly as §3.2–§3.4 state, now including the casts and functions inside it: their
`operator_eval` (and any size-scaled or output-byte units, cost.md §8.1) are charged on every row the
pushed conjunct is evaluated on, instead of on the joined or combined rows. Conjuncts the old
structural gate admitted are unchanged; conjuncts with a `traps = false` cast or function, a proven
LIKE or regular expression, or a proven integer `/` / `%`, now move where they used to stay in the
residual, so their costs change as §3.2 describes (usually down, not monotone).

**NoREC relation:** `safe_conjunct_pushdown` in `scripts/norec_gen.rb` compares each pushed
spelling — the classified functions and casts, LIKE/ILIKE, literal regexes, `regexp_like`,
`SIMILAR TO … ESCAPE`, `substr`, `left`/`right`/`to_hex`,
integer `/` and `%` by a literal, and a hash join's gate-safe residual ON — with the same predicate
over `col || ''` / `col + 0`, which never moves. The estimator counts their nodes exactly as it counts a residual's
([estimator.md](estimator.md) §8.3).

### 3.6 Widened set-operation arms (`query.derived_pushdown`)

A set operation converts each arm's values to its unified column types when it combines them
([grammar.md](grammar.md) §25): an integer becomes a `decimal` of scale 0, an `f32` becomes the
exact `f64`, and every other unification (integer widths, alone or inside arrays and anonymous records,
and a NULL-typed column) leaves the value unchanged. A conjunct over the set operation's output was
resolved against the unified type, so body pushdown (§3.2) rewrites each reference for each arm: a
reference to an arm column whose type is unified without a value change becomes the bare arm column;
a reference to an `i16`/`i32`/`i64` arm column under a `decimal` output becomes `CAST(col AS decimal)`,
and to an `f32` arm column under an `f64` output `CAST(col AS f64)` — the very conversion the set
operation applies to that arm's values. The pushed conjunct therefore judges, in the arm, exactly
the value it would have judged above the set operation: NULL stays NULL, the conversion never traps
(both are `traps = false`, `preserves_equality = true` casts), and no text is converted, so collation
is unaffected. Any other type difference keeps the column unpushable. In a nested set operation the
conversion is decided from the leaf arm's column type and the outermost unified type; the
intermediate conversions compose to it.

**Cost decision.** A conjunct pushed into a widened arm charges as any body-pushed conjunct (§3.2),
per row of that arm; each inserted cast adds its `operator_eval` on every evaluation of the
reference, as an ordinary cast does (as the f32 → f64 widening casts `CASE` and `COALESCE` insert
do). An integer-width arm needs no cast and charges exactly what a
same-typed arm does. A bare arm reference can bound the arm's access path; a cast reference cannot,
but still filters the arm's rows before the combine. Previously such a conjunct stayed in the outer
SELECT and was charged once per combined row.

### 3.7 Constant folding (`query.constant_folding`)

Constant folding rewrites an expression in place, so unlike the rules below it does not record a
`pushdown` annotation. It runs as each expression finishes resolving, before conjunct ordering
(§3.0) and the stage-2 driver, so the conjunct order, contradiction detection, pushdown, every
access-path and join detector, the estimator, the touched-set walk, and EXPLAIN all see the folded
tree. It applies to every expression resolved as a
filter (a WHERE of a SELECT, UPDATE, or DELETE; a join ON; a partial-index predicate; a view filter,
read or written through; `ON CONFLICT … DO UPDATE … WHERE`), to HAVING, to each select-list item,
to each expression-index key, and to every other clause that evaluates an expression per row: each
UPDATE / `ON CONFLICT … DO UPDATE` / MERGE assignment, each `INSERT … VALUES` slot, each RETURNING
item (of INSERT, UPDATE, DELETE, and MERGE), each CHECK expression and column DEFAULT as a statement
resolves them, and each ORDER BY, GROUP BY, and window `PARTITION BY` / `ORDER BY` key. Partial-index
predicates and index keys fold by the same rules as queries, so structural matching between a query
and an index is unchanged in effect. The select list and the ORDER BY, GROUP BY, and window keys fold
**after** resolution has matched them against each other (a grouped select item against its GROUP BY
key, a `DISTINCT` query's ORDER BY key against its select list, windows that share a sort), so every
structural match sees the trees as written; each then folds by the same rules, so equal keys stay
equal. ORDER BY skip-sort matches only bare index columns, so a folded key gains or loses no access
path.

**The rule.** The tree is folded bottom-up. A node is folded when it is one of the **admitted
kinds** and every operand is a **constant of the fold domain**:

- admitted kinds: cast (to a scalar type), unary minus, NOT, the arithmetic operators `+ - * / %`
  (not `||`, which resolves to a function call), comparison (any collation), AND, OR,
  IS [NOT] NULL, IS [NOT] DISTINCT FROM, CASE (both forms), COALESCE, GREATEST/LEAST, the
  `ARRAY[…]` constructor, [NOT] LIKE / ILIKE, and a call of a built-in function whose registration
  is **`immutable`** — its catalog row's `volatility` for the overload the call resolved to
  ([builtin-registration.md](builtin-registration.md) D7): the scalar functions (`abs`, `round`,
  `sqrt`, `chr`, `encode`, `make_interval`, `to_char` over a non-timestamptz value, `age` of two
  timestamps, …), the text case folders, the array functions spelled as calls (`array_length`,
  `array_append`, `cardinality`, …; an array *operator* is excluded below), `num_nulls` /
  `num_nonnulls`, and the text and bytea `||`. A hand-resolved name with no catalog row takes
  PostgreSQL's volatility: `div`, `gcd`, `lcm`, both `width_bucket` forms, and `date_trunc` over a
  timestamp or an interval are immutable; `date_trunc` over a `timestamptz` is not. Whether the
  function may trap does not matter (`traps` is the conjunct-movement fact of §3.5, not a folding
  one): an evaluation that raises is simply not folded (below). An immutable kernel reads only its
  arguments and the handle's immutable Environment data (the casing tables), never the session, the
  clock or entropy. **Host code declared `immutable`** is admitted too ([layout-classes.md §4](layout-classes.md)): a call of a
  host function registered `immutable`, a host operator whose function is `immutable`, a registered
  host cast whose function is `immutable`, and a host type's I/O casts (text → host type runs its
  input, host type → text its output; both immutable, [host-types.md §5.1](host-types.md)), and a
  host type's typmod coercion (`x::H(3)`: its `typmod_apply`, pure like its I/O,
  [host-types.md §2.5](host-types.md)). A host
  kernel may raise; an evaluation that raises is simply not folded (below). Host code at plan time
  is called through the same row path execution uses (a batch kernel with one row), with the
  declared cost charged to the fold meter. A `stable` or `volatile` host function is never folded,
  as PostgreSQL's `eval_const_expressions` folds only immutable functions;
- the fold domain: NULL, the integer types, decimal, f32/f64, boolean, text, bytea, uuid, date,
  timestamp (without time zone), interval, a value of a registered, available host type, and a
  one-level array whose elements are all of those.
  There is one operand exception for `timestamptz`. Two already resolved instant constants can
  be compared (including `IS [NOT] DISTINCT FROM`) or subtracted. These operations compare or
  subtract UTC microseconds without consulting a zone. A failed difference stays in place, and
  the resolver's input-zone and cache rules for the original literals still apply. Other uses of
  `timestamptz` and host values using the `timestamptz_io` codec stay outside the fold domain.
  Rendering either reads the zone (STABLE, [builtin-registration.md](builtin-registration.md) §7
  step 6c item 6c). A cast admitted for folding moves between domain
  types only, and never from text to date, timestamp, or interval: those parse the clock-relative
  specials (`'now'`, `'today'`, …, [date.md](date.md) §6), so they read the transaction clock.

The node is evaluated once by the ordinary evaluator — no row, no parameter, and a fresh meter whose
ceiling is **10000** cost units — and replaced by the constant it produces, when that constant is
itself in the fold domain and, for a function call, its payload ([memory.md](memory.md) §3: UTF-8
bytes of a text, bytes of a bytea, element headers plus payloads of an array) is at most **1024**
bytes — the output-size bound, which keeps a constructed value out of the plan and EXPLAIN. If the
evaluation raises any error (including that ceiling), or its value is outside the domain or the
bound, the node stays as written and its error surfaces only where execution reaches
it, exactly as before. Nor is an evaluation folded that **reserved scalar bytes**
([cost.md](cost.md) §8.1: an amplifier such as `repeat`, `lpad`, `replace` or `array_replace`, a
decimal transcendental): the scalar allowance is the session's `max_scalar_bytes`, so its `54P04`
must surface where execution reaches the call, under the session that runs it, and a plan never
depends on the session that resolved it.

Then, whether or not the node folded, AND and OR drop a constant operand that cannot change the
value:

| shape | result |
|---|---|
| `TRUE AND x`, `x AND TRUE` | `x` |
| `FALSE AND x` | `FALSE` |
| `FALSE OR x`, `x OR FALSE` | `x` |
| `TRUE OR x` | `TRUE` |

An `IN (…)` list folds exactly as the left-deep OR chain it stands for folds bottom-up
([cost.md §7f](cost.md)). Each is exact under three-valued logic and in both filter and value contexts. A constant **left**
operand that decides the connective drops the right operand, which the left-to-right short-circuit
([cost.md](cost.md) §3) would never evaluate either. A constant **right** operand is dropped only
when it is the identity: a right operand that decides the connective (`x AND FALSE`) is kept, so in
a value context `x` still runs first, as written. (In a filter's top-level chain the conjunct order,
§3.0, then moves the zero-cost constant conjunct first, and the contradiction proof, §3.1, reads
nothing.)

**CASE and COALESCE arm pruning.** Whether or not the node folded, a CASE (either form; the
simple form's conditions are its `operand = value` equalities) drops each arm whose condition is a
constant FALSE or NULL, and the first arm whose condition is a constant TRUE ends it: that arm's
result becomes the ELSE and the later arms and the old ELSE are dropped. A COALESCE drops each
constant NULL argument, and the first non-NULL constant of the fold domain ends it: the later
arguments are dropped. A CASE left with no arm becomes its ELSE (the arm's result, or NULL for an
implicit ELSE); a COALESCE left with one argument becomes that argument, and with none becomes
NULL. A CASE or COALESCE of type decimal is left as written, because its node widens integer
results to decimal and a bare result would not. Each is exact: a dropped arm or argument is one
execution's lazy evaluation ([cost.md](cost.md) §3) never reaches, or a constant whose evaluation
changes nothing, so an error in a dropped result goes unraised exactly as it did. PostgreSQL's `eval_const_expressions`
prunes the same arms; it keeps a lone non-constant COALESCE argument as `COALESCE(x)`, which jed
reduces to `x` (identical results; the bare operand can then bound an access path).

**What is never folded.** Columns, outer references, parameters (a bound parameter is a literal to
the estimator — [estimator.md](estimator.md) §6.1 — but is not folded, so a cached plan never
depends on a bound value), subqueries (the uncorrelated ones still fold at execution, §1), every
built-in function call whose registration is `stable` or `volatile` (`now()`, `current_date`,
`age` of one timestamp, `concat`, `format`, `nextval`, `random()`, the enum functions, …), an
evaluation that raises or reserves scalar bytes (above), a host function, operator or cast that is
not `immutable`, a regular-expression match or regular-expression function (`regexp_replace` and
kin: its `regex_compile` / `regex_step` work and program limit are what a statement's cost ceiling
bounds, [regex.md](regex.md) §6), the JSON, range, and array operators other than the constructor
(an array `||`, `@>`, `<@`, `&&`, a subscript), array casts, a cast from text to a datetime type,
the grammar forms that are not calls (`EXTRACT`, `NULLIF`, `AT TIME ZONE`), and any value of type
timestamptz (except the instant pair above), json, jsonb, jsonpath, range, or composite (so a JSON, range or time-zone function
never folds: an argument or its result is outside the domain). These exclusions keep the pass free
of session state (the time zone, input zone, loaded zone data, and the scalar allowance), clock,
entropy, sequences, and every host code that is not declared `immutable`, and they keep folded
output O(query text): a folded call's output, built-in or host, is held to the 1024-byte bound (a
host value's payload is its body), and an amplifier never folds. Whether an immutable host kernel is pure is the host's promise
([extensibility.md §2](extensibility.md)); the fold calls it once, where execution would have
called it once per row. A persisted expression (a `DEFAULT`, `CHECK`, view, or index key) keeps its
text and its recorded host dependencies as written: folding happens when a statement resolves it,
never in what is stored ([extensibility.md §8.1](extensibility.md)). Date, timestamp, and interval
arithmetic, comparison, and rendering read none of them (jed has no `DateStyle` or `IntervalStyle`
setting; [interval.md](interval.md) §4).

**Contract (§3).**

- *Results-identical, and never a new error.* A folded subtree has the value execution would have
  computed, and a subtree whose evaluation fails is not folded. Dropping a connective's operand skips
  only what the short-circuit skips, except that an uncorrelated subquery inside a dropped operand,
  which would have run once at execution, now does not run; an error it would have raised (a 21000
  cardinality violation, say) goes unraised, as the planner contract allows.
- *Cost decision: folded work is free.* A folded node becomes a leaf, and leaves charge nothing
  ([cost.md](cost.md) §3), so every `operator_eval` and size-scaled unit (`decimal_work`,
  `varlen_compare`, `collate`, growth bytes) its subtree charged per evaluation is gone; the
  plan-time evaluation is not metered. A dropped connective operand charges nothing, and the
  connective node that carried it is gone too. A pruned CASE arm or COALESCE argument charges
  nothing (a constant condition was already a free leaf), and a CASE or COALESCE reduced to one
  operand loses its own `operator_eval` per evaluation (`SELECT CASE WHEN true THEN 100 … END FROM
  one` costs 3, not 4; `expr/case.test`, `expr/coalesce.test`). A folded function call or LIKE charges nothing per row, so
  `SELECT length('abc')` costs 1, the produced row (`expr/string_functions.test`), and
  `id = length('ab')` bounds the primary key like `id = 2`; an immutable call that may trap folds the
  same way when its evaluation succeeds (`SELECT abs(-5), round(2.5), chr(65)` charges nothing for
  the calls, `query/fold_immutable_calls_jed.test`), while `chr(-1)` stays a call that raises
  `22023` where it is reached. A folded immutable host call or cast
  charges neither its declared cost nor its `operator_eval` per row, so `addr << '10.0.0.0/8'::cidr`
  and `masklen('10.0.0.0/8'::cidr)` reach the operator as constants
  (`types/host_fold_jed.test`). Date, timestamp, and interval
  subtrees fold the same way (`SELECT INTERVAL '1 month 1 day' * 0.75` costs 1,
  `expr/interval_scale_cascade.test`). The same holds for two constant instants compared or
  subtracted. A calendar shift of an instant still charges, `timezone` units included. The same holds in every clause: a folded assignment,
  VALUES slot, RETURNING item, CHECK, DEFAULT, or sort / grouping / window key charges nothing for
  its folded part on each row it is evaluated on (`INSERT INTO c VALUES (2, 10 + 1)` costs what
  `VALUES (2, 11)` costs, 0; `dml/insert_values_expr.test`, `query/constant_folding.test`). A `WHERE` that folds to `FALSE` or `NULL` is a
  contradiction (§3.1), which reads nothing. Folded literals can also change access paths and
  estimates (`b = 1::i32` bounds an i16 key; `ARRAY[1, 2+1]` is a plan-time array to the interval-
  set path), and those changes are deliberate.
- *EXPLAIN shows the folded tree.* VERBOSE prints a folded constant as a literal (`(#1 = 6)`; a
  folded array prints as its text literal, `'{1,5}'`), as PostgreSQL's EXPLAIN VERBOSE does.
- *NoREC relation:* `constant_folding` in `scripts/norec_gen.rb` compares random constant
  arithmetic / CASE / COALESCE / NULL trees, in a WHERE comparison, in the select list, as
  AND/OR/NOT operands beside a column predicate, in an ORDER BY and a GROUP BY key, in an
  `INSERT … VALUES` slot, an UPDATE assignment, and a RETURNING item, and CASE / COALESCE trees
  whose constant conditions and arguments sit beside column arms (arm pruning), and non-trapping
  built-in calls (`length`, `strpos`, `sign`, `lower`, `left`, `md5`) and LIKE over constants,
  immutable calls that may trap (`abs`, `gcd`, `chr`, `ascii`) and a raising `chr(-1)` behind an
  unsatisfiable conjunct (left unfolded, never reached),
  date / timestamp / interval arithmetic and renders, comparisons and differences of instants,
  with the same trees
  whose every literal is bound as a parameter.

**PostgreSQL.** PostgreSQL's `eval_const_expressions` folds every immutable function and operator
of constant arguments, in every clause — the rule jed's function calls follow
([builtin-registration.md](builtin-registration.md) D7) — and more (the JSON, range and array
operators, values outside jed's fold domain, amplifiers), and it raises a folding error at plan
time, so `SELECT 1 / 0 FROM t WHERE false` fails there. jed folds a narrower set and never raises at
plan time: that query returns no rows, as it did before folding existed, and so does `SELECT
chr(-1) FROM t WHERE false`. The rows of every query that succeeds in both are the same.

### 3.8 Integer expressions in access predicates

For a SELECT join's explicit `ON` and for the WHERE of a SELECT whose sole
input is a derived SELECT with windows, after resolving and ordering the
conjuncts and before pushdown, simplify each direct operand of a top-level
equality. A bare signed integer column `x` under the built-in arithmetic
`x + 0`, `0 + x`, `x - 0`, `x * 1`, `1 * x` or `x / 1` becomes `x`
when the resolved result type equals the column type. Use the folded
integer constant, never a parameter value. The identity preserves NULL
and cannot overflow or divide by zero. This exposes the ordinary hash,
lookup and single-side filter choices. As with a constant fold, the removed
arithmetic costs nothing.

For the window case, apply §3.2 to the simplified predicate. An equality
such as `d.g + 0 = 500` can now filter the window input if every window
partitions on the exposed column. Keep the ordinary checks on LIMIT,
non-partition columns, potentially trapping operators and collations.

Also cancel matching injective transformations on both sides. Admit one
built-in integer cast or one addition, subtraction or multiplication by a
folded integer constant on either side of a column. Require the same signed
input type on both sides. Compute the image of its minimum and maximum
using checked arithmetic in the respective result types. Both endpoint
images must be representable and distinct, and the two ordered pairs
must agree. These operations are affine over the domain, so this proves
both injectivity and absence of overflow for every interior value. Thus
two matching widened offsets can join by the original columns. Never
assume data-dependent safety from statistics or cancel host operations.

For a primary-key range comparison, also recognize a signed integer
endpoint `$n + c` or `$n - c`, with a folded integer constant `c` and
built-in arithmetic whose result type matches the key. Keep the original
residual and all its evaluation charges on visited rows. The range term
counts toward structural selectivity, stays symbolic in EXPLAIN and
receives no statistical value from the offset. Compute the endpoint
once when opening the range, as part of the ordinary bound setup.
NULL means an empty interval. On arithmetic overflow discard just this
endpoint. The residual can then raise the original error if reached,
including through a prepared plan reused with different arguments.

## 4. Stage 3 — physical/access-path selection: the rule inventory

`optimizeSelect` applies the rules below **in this fixed order** (later rules read earlier
rules' output; the order is part of the cross-core contract). Each rule is one function
owning its **gate** (the structural pattern it requires) and its **action** (the physical
fields it sets). A rule that does not fire leaves its fields zero-valued — the executor
then takes the unoptimized path (full scan, eager sort), which is always correct.

| # | rule | gate (summary) | sets | cost contract |
|---|---|---|---|---|
| 1 | **scan bounds** | per base relation (not SRF/derived): inventory and estimate every legal path; one-base-relation and eligible cost-searched SELECT relations and UPDATE/DELETE targets consume the complete inventory, while fixed barrier inputs retain §5.1's explicit staged boundary | `relBounds[i]` | cost.md §3 "bounded scan", "index-bounded scan", "GIN-bounded scan", "GiST-bounded scan", "canonical interval sets" |
| 2 | **index-nested-loop** | a join inner base relation (INNER/CROSS/LEFT right side, not lateral/CTE) with a PK / leading B-tree comparison or GIN/GiST query operand from a bare **earlier sibling** column in ON or WHERE | `relINLBounds[i]` | cost.md §3 "JOIN" (per-outer-row seek/gather) |
| 3 | **hash join** | exactly two non-lateral inputs; INNER/LEFT ON contains one or more same-type, key-encodable bare-column equalities across the inputs; no inner INL; every remaining ON conjunct is an `=` or `<>` between leaves (columns or literals). This staged choice is not costed, so it keeps the leaf gate; the costed hash candidates of rules 6 and §5.3 admit any conjunct the safe-conjunct gate (§3.5) admits. The gate reads the complete authored ON (§3), so a conjunct §3.2 moved into a derived body still counts (`LEFT JOIN (SELECT …) d ON a.k = d.k AND d.w > 4` stays a nested loop) | `hashJoin` | cost.md §3 "hash JOIN" (`hash_build`/`hash_probe`; ON only for bucket candidates) |
| 4 | **ORDER BY via PK scan order** | single base relation, non-aggregate, column-only keys: the ORDER BY is a one-direction PK prefix (ASC) or the full PK (DESC ⇒ reverse scan), collation-matching the stored key | `pkOrdered`, `pkReverse` | cost.md §3 "ORDER BY satisfied by primary-key order" (sort elided; with LIMIT, a top-N) |
| 5 | **single-relation pipeline choice / ORDER BY via secondary-index order** | one base relation: first take an eligible integer MIN/MAX endpoint (indexes.md §11), otherwise compose every access candidate with its natural PK/index order (an ordered index's declared ASC/DESC + NULL placement, indexes.md §11), add every eligible order-only B-tree walk when LIMIT is present, and minimize cumulative scheduled cost through LIMIT/OFFSET; exact index-order shape/type gates remain | `relBounds[0]`, `pkOrdered`, `pkReverse`, `indexOrder` | estimator.md §9.1; cost.md §3 "ORDER BY satisfied by secondary-index order" |
| 6 | **bounded costed join search** | base INNER/CROSS islands use left-deep DP through 8 movable relations, then up to two greedy starts and one selective continuation for larger islands. A fixed step with an INL also compares ordinary nested loop and eligible hash (§3.5) in authored order | `relationOrder`, `joinSteps`, `relBounds`, `relINLBounds` | estimator.md §9.2/§10, cost.md §3 "JOIN" |
| 7 | **join sort-elision** | a selected fence-free left-deep INNER/CROSS tree, a LIMIT, forward driver-PK ORDER BY with no key beyond that PK, no eager non-PK bound on the driver; the materialized left subtree feeds a streaming final join step | `joinPkOrdered` | estimator.md §10.4; cost.md §3 "JOIN" (the join top-N) |
| 8 | **blocking ORDER BY top-k** | rules 4–7 did not elide the sort; plain SELECT (no DISTINCT or DISTINCT ON, aggregate/group, or window), ORDER BY + constant LIMIT; checked `K = OFFSET + LIMIT` (`LIMIT 0` ⇒ K=0) | `topK` | cost.md §3 "blocking ORDER BY top-k" (full scan/evaluation and cost retained; sort work reduced) |
| 9 | **GiST nearest** | From rule 8, a positive window with a matching host ordering operator, no access bound and a safe residual ([gist.md §6.2](gist.md)) replaces blocking top-k with a best-first GiST scan. |

Data-flow dependencies fixing the order: rules 2–3 first form the staged fixed join choice; rule 5
reads the complete rule-1 inventory and subsumes rule 4's provisional single-relation order decision;
rule 6 replaces the staged join fields for eligible cost-searched shapes and evaluates each
candidate's query-specific order property; rule 7 records the winning candidate's join sort-elision;
rule 8 reads
the three preceding sort-elision decisions. Rules 4–6 that select scan order remain mutually
exclusive by their gates; hash join preserves the same physical-outer then physical-inner candidate
enumeration and may compose with join sort-elision.

For `DISTINCT ON` on one base table without aggregates or windows, rules 4–5 see the
effective order (the `ORDER BY` with unmatched `ON` keys appended), `LIMIT` and `OFFSET`.
Rule 5 compares the complete pipeline, including order-only index walks when a limit is
present. A primary-key scan or exact ordered index walk can stream the deduplication.
After the residual filter, compare the leading keys with the previous run, skip duplicates
before applying the offset and project only the requested rows. Estimation counts key runs
([estimator.md §8.3](estimator.md)). A blocking sort must still see every qualifying row.
Rules 8 and 9 cannot truncate a `DISTINCT ON` input at the number of requested groups.
Other shapes keep their unordered, unlimited access and join search followed by sort and dedup.

The physical fields live in a dedicated sub-struct of the plan (`phys` — Go
`physicalPlan`, Rust/TS `PhysicalPlan`), so the stage boundary is visible in the type: the
logical fields plus the `relMasks` annotation are stage 1's output, `phys` is stage 3's.
`relationOrder` maps physical positions to source ordinals; it never rewrites resolved logical
column slots. `joinSteps[position - 1]` records the newly-ready authored `ON` ordinals and the
algorithm for appending that physical relation. The two-relation form is the smallest instance of
the same N-way shape.

The **mechanisms** the rules call — `detectScanBound`, `detectINLBound`,
`buildIndexAccessPredicate`, `orderSatisfiedByPK`, `orderSatisfiedByIndex`, interval-set
reduction — are shared pattern-matching/encoding machinery, not rules; they also serve
UPDATE/DELETE planning and exec-time eligibility checks, and live with the access-path
code, not in the optimizer pass.

**EXPLAIN** renders every rule's decision ([explain.md §4](explain.md)): rule 1 as the
scan's access-path detail, rule 2 as the `Index-nested-loop` prefix, rule 3 as `Hash Join`, rules
4–7 as the sort-elision note (`ordered: pk ordered` / `index order: <index>` / `join pk ordered`) —
rule 8 as `Sort keys=N, top-k=K` and rule 9 as `GiST nearest: using NAME` on Scan.

### Costed grouping before primary-key joins

Consider one additional physical alternative after ordinary access path and join
selection. Compare **whole plan** estimated costs in the existing units. Keep the
ordinary plan on ties, if an alternative cannot be built or if any proof below
fails. The comparison and the chosen plan are independent of host and limits.

- A standalone SELECT with two or three plain, separately labelled catalog
  tables, no parent scope, CTE, replay request, parameters, pushed predicates,
  DISTINCT, windows, HAVING or grouping extensions. Use explicit inner joins
  with one built-in equality per ON between qualified, like-typed integer
  columns. Exclude views, table column renames, lateral and computed inputs.
- One fact table supplies one **different** key to each other table. The other
  end is that dimension's entire, single-column primary key. Require a known
  fact population of at least 256 rows, strictly larger than each known
  dimension population. This determines the fact unambiguously. An optional
  WHERE is a built-in equality with a qualified integer fact column on
  the left and an integer literal on the right. Require stored fact columns
  for the keys, filter, selector and amount. A virtual column can expand
  to an expression that raises on an unmatched row or an unselected CASE
  arm. No expressions move across the join that can raise errors or depend
  on an external input.
- The select list contains qualified dimension columns and either one
  explicitly aliased built-in COUNT(*) or the exact sums below. Exclude
  aggregate FILTER, DISTINCT and ordering. GROUP BY
  contains only plain qualified dimension columns. ORDER BY admits explicit
  output aliases, ordinals and qualified dimension columns without COLLATE. Preserve ORDER BY,
  LIMIT, OFFSET and output metadata. Exclude an ambiguous synthetic column
  name (`__jed_partial_count` or `__jed_partial_sum` as applicable).
- For counts, replace the fact input in place by a derived SELECT of its join keys in
  join-clause order and COUNT(*) AS __jed_partial_count. Apply the original
  WHERE here. Group by exactly those keys. Preserve the fact label and the
  original join predicates. Each key tuple matches at most one dimension
  tuple, and unmatched and NULL keys still disappear at the inner joins.
  If the outer grouping includes **every** dimension key, the joined partial
  counts already have the final granularity. Project the partial count
  directly and remove the outer GROUP BY. Otherwise keep the grouping and
  replace COUNT(*) by CAST(SUM(partial_count) AS bigint). Every group is
  nonempty and a result cannot exceed the fact population.
- For sums, admit one or more explicitly aliased built-in SUMs of the
  **same** bigint fact column. An operand can also be
  `CASE WHEN category = integer_literal THEN amount ELSE 0 END`, with
  a single shared integer fact column as the category. An implicit or
  explicit NULL else arm is also valid. Fact columns in these operands
  can be qualified or unambiguous bare names. Allow a final bigint cast.
  Keep the original comparisons, result names and final casts.
- Apply the fact WHERE and group the input by the join keys followed by
  the category, if present and distinct. Admit at most two keys so the
  [integer grouping kernels](go-typed-execution.md#batched-integer-tuples-and-exact-operands)
  can reduce one bare `SUM(amount) AS __jed_partial_sum` on the large side.
  Join these partials and keep the outer GROUP BY, replacing each amount
  inside the original SUM with the exact partial. Each conditional now
  evaluates once per joined group. A false or unknown test contributes
  the original zero or NULL. A true test with only NULL amounts still
  contributes NULL. This distinction matters when every other partial
  is NULL. The partial is a scale-zero decimal, with no bigint cast
  before the final SUM. Even the largest possible fact population of
  bigint values sums within decimal's precision cap. Later cancellation
  or a discarded join key can therefore never cause an intermediate
  overflow.
- Build this alternative from syntax nodes and use the ordinary planner for
  both levels. The derived input prevents recursion. Charge and profile
  the selected physical operators normally, including grouping, spill,
  filtering and join work. A derived plan has the existing replay restriction
  for derived sources. An explicit replay still plans the requested base
  sources and bypasses this alternative.

## 5. Access-path inventory and staged selection (rule 1)

For each base relation, the access-path machinery inventories every legal candidate. The cost
selector chooses from the complete set for eligible one-base-relation SELECTs (§5.2) and for
UPDATE/DELETE targets (§5.5); every fixed-policy shape uses the structural selector, whose precedence
is:

1. **PK tuple bound** (maximal equality prefix plus optional next-member range) — the row's own key;
   no second tree.
2. **B-tree index access predicate** — the **lowest-name** (byte order) index yielding a
   non-empty equality-prefix (+ optional trailing range) predicate; column and expression
   keys; a partial index only when the WHERE implies its predicate ([indexes.md](indexes.md)
   §9.1). The single-relation cost selector also inventories a **full partial-index scan** for a
   partial index whose predicate the WHERE implies but whose keys it does not bound (indexes.md
   §9.2); the structural selector never sees that candidate.
3. **GiST bound** — a range/scalar operator conjunct over a GiST-indexed column.
4. **GIN bound** — an array-operator conjunct (`@>`, `&&`, `= ANY`, `=`) over a
   GIN-indexed column.
5. **OR / IN interval set** (normally last resort) — a pure same-key disjunction of equality/range
   leaves on a single-column PK or leading index column, runtime-canonicalized to disjoint key
   intervals. A `key = ANY(array)` over a constant array of the key's element type (or a promoted
   integer/decimal or float one) is one such disjunct,
   expanding to a point per element at execution ([cost.md §3](cost.md) "OR / IN-list"). A
   composite PK takes these sets member by member as a tuple interval set, probing the cartesian
   product of its point members ([cost.md §3](cost.md) "Composite primary keys"); it always replaces
   the contiguous PK bound it is contained in. A co-present direct range on that same key clips the set; this clipped set deliberately
   wins over the broader contiguous clip alone.
6. Else: **full scan**.

Whatever the bound, the WHERE stays the **residual filter** — a bound only narrows which
rows are scanned, so a superset bound is always sound. (In a join, the conjuncts §3.2 pushes to the
relation are rechecked by its scan and the rest after the join; every conjunct is still evaluated.)

### 5.1 Consumer policies over one bound inventory

Every core builds one complete, policy-free inventory, then applies an explicit **consumer policy**;
there are no separate SELECT, UPDATE, DELETE, and EXPLAIN detection ladders. This separation is
behavior-neutral and leaves the selected physical `ScanBound` union unchanged.

The inventory contains one candidate for each legal physical access path: PK tuple, every eligible
ordered B-tree index, every eligible GiST index, every eligible GIN index, PK interval set, every
eligible ordered-index interval set, and an explicit full scan. A host-attached relation has only the
full candidate until bounded attachment execution is scoped correctly. A relation without a WHERE
also has only the full candidate.

Each candidate carries these explicit planning facts:

- a collision-free identity `(kind, index_name)`, with an empty name for PK, PK interval,
  and full paths;
- the existing executor `ScanBound`, absent only for full scan;
- its scan-order capability: reversible table-storage-key order, or forward order in one named
  B-tree index; and
- the complete resolved WHERE as the required residual filter, absent only when there is no WHERE.

Inventory order is the canonical total access-path order: PK, ordered B-tree, GiST, GIN, PK interval,
ordered-index interval, full. Index-bearing candidates of the same kind sort by raw UTF-8 bytes of
their exact catalog name ([grammar.md §3](grammar.md)). Catalog container or map iteration must not affect this order.
This order is the cost selector's equal-estimate tie-break; the fixed barrier selector below
deliberately preserves one older precedence exception and does not simply take the inventory's
first element.

- **SELECT** admits PK, ordered B-tree, GiST, GIN, PK interval-set, and ordered-index interval-set
  candidates in the §5 order.
- **UPDATE/DELETE** admit the same candidates and select by cost (§5.5). A host-attached target's
  inventory admits only full scan and routes it through its scoped store, unchanged.
- **DML EXPLAIN** renders the same typed mutation physical plan execution consumes. It does not run
  a parallel detector.

The fixed selector, used only by SELECT barrier inputs, preserves one detail exactly: a same-key
interval set with a direct clipping range replaces the broader contiguous PK/B-tree bound. Otherwise
it takes PK, B-tree, GiST, GIN, PK interval, index interval, then full. Within every index-bearing
kind, the lowest name (byte order) wins. (UPDATE/DELETE used a variant of it, trying GIN before GiST,
until §5.5 replaced it.)
The planner inventories once per base relation and attaches one estimate per candidate: logical
output rows, access scan rows expressed through scheduled unit counts, weighted cost, and the
canonical tie key.
The cost selector consumes that vector as the base annotation for §5.2's complete pipeline set;
eligible joins use §5.3/§5.4, mutation targets use §5.5, and hard-fenced shapes retain the explicit
fixed policy rather than accidentally inheriting a partial cost selector.

### 5.2 Single-relation SELECT policy

For a SELECT with exactly one base relation and no join, rule 1 computes the complete inventory and
estimate vector once. Rule 5 then composes every access identity with the natural storage/index
order it can provide, adds every eligible order-only B-tree identity not already present when LIMIT
is present, and compares the complete scheduled estimate through residual filtering, projection,
ordering and LIMIT/OFFSET.
GiST, GIN, both interval-set kinds, PK, every ordered B-tree, and full scan all participate. Multiple
matching ordering indexes participate independently in canonical name order. Eligible
multi-relation SELECTs feed the same inventories into §5.3/§5.4's join search; UPDATE/DELETE targets
use §5.5.

Rules 4 and 5 consume each candidate's explicit scan-order property. Table-storage-order
candidates can satisfy PK order. A B-tree bound can supply its own index order,
including forward PK order within a single [fully fixed index key](indexes.md#equality-prefixes-and-extrema).
Report and replay this as a forward ordered walk of the selected index.
A boundless order-only candidate additionally requires LIMIT. The chosen bound
always retains the complete WHERE as its residual. A plain or ordered LIMIT may change the winner
only through scheduled work it avoids. A blocking sort pays the shared sort charges.

Access-path execution has a common key-preserving result: deterministic `(storage key, row)`
candidates plus the exact up-front `page_read` / `value_decompress` / access-method work block.
SELECT compatibility feeds may discard the storage keys; mutations retain them for their phase-2
writes. Per-row `storage_row_read`, residual-filter evaluation, projection, and mutation validation
remain downstream, so this normalization changes neither accrual order nor totals. A full or
contiguous-PK scan may realize the same contract as a pull source rather than an eager vector.

For a single-table LIMIT with no blocking operator, that pull source also covers ordered B-tree
bounds, canonical interval sets, and GIN/GiST candidate keys. Contiguous access paths retain their
up-front structural page block. An interval set charges each disjoint interval on first pull, so a
filled window never starts or charges later intervals. GIN/GiST complete and charge their opclass
gather before table fetch, then stop point-lookups and residual work at OFFSET+LIMIT. An ORDER BY
elides its sort only when the source emits the requested PK order or walks the exact ordering index.

### Necessary conditions for disjunctive joins

For a reorderable inner join, a safe WHERE term of the form
`(a.x = K AND b.y = L) OR (a.x = M AND b.y = N)` implies both
`a.x = K OR a.x = M` and `b.y = L OR b.y = N`. Apply the two conditions
to their respective input scans and **retain the complete disjunction** to
reject crossed pairs. Match by relation and column even when the second arm
reverses the terms. Restrict this inference to two distinct base inputs,
bare columns and compatible literals with safe equality. Never distribute an
arbitrary Boolean tree. Preserve the existing pushdown safety fences. Charge
each derived predicate where evaluated, as for a written scan predicate.
See [cost.md §3](cost.md) for the ordered join window.

After selecting a complete physical order of three or more such inputs,
check whether the sole remaining WHERE term is this proven two-input
disjunction. When the entire WHERE also passes §3.5, evaluate the term
at the first join that has both inputs if another join follows and this
step has an ON predicate. Append it after the step's last residual ON
as an ordinary AND, with the same evaluation order, metering, estimates
and profiling. Omit the final Filter. Keep the original access proofs,
join keys and choice of probes. All other residuals stay in place.

### 5.3 Two-relation SELECT policy

An eligible exactly-two-base-relation INNER/CROSS SELECT consumes both complete ordinary access
inventories and a sibling-bound inventory for each possible physical inner. It compares both source
orientations and all legal nested-loop, hash, and index-nested-loop candidates as complete pipelines.
A hash candidate needs a same-type bare-column ON equijoin key, and every ON conjunct must pass the
safe-conjunct gate (§3.5), since the hash form skips the ON on non-candidate pairs; deriving hash
keys from WHERE is a prior logical rewrite (§3.3.1). A sibling INL source must lie in the selected physical outer relation,
independent of its original FROM ordinal.

`relationOrder` is physical-position → source-ordinal. The executor materializes/scans by that map,
but combines each pair into the original source relation's global slot interval before evaluating
resolved expressions. EXPLAIN renders the selected physical child order. Exact ties compare source
ordinal sequences, then each physical relation's access identity, then join algorithm, as
[estimator.md §9](estimator.md) specifies.

Join-PK ordering is recalculated per candidate against the selected physical outer. Its deterministic
row-count-only prefix estimate discounts only skipped probe/ON/INL work; ordinary base scans and hash
build remain complete. When a LEFT join or a CTE/SRF/derived driver admits an INL, compare the
same algorithms in authored order only. VALUES and set operations are derived drivers. These
shapes retain the blocking sort. Other fences keep their staged choices.

### 5.4 N-way SELECT policy

The N-way policy generalizes §5.3 through the bounded state search in
[estimator.md §10](estimator.md). Each
authored `ON` tree is scheduled intact at its earliest dependency-complete physical step; every
selected step carries its own nested-loop/INL/hash choice. The executor places each appended base
row into its resolved source slot range before evaluating those source-ordered predicates, so a
physical permutation never changes expression slots.

Outer joins, LATERAL/correlation, SRFs, CTEs, and derived inputs are hard fences. The physical order
may change only inside maximal all-base INNER/CROSS islands and never moves an input or compound
subtree across a fence. At a fixed step with a sibling probe, price that probe alongside
ordinary nested loop and legal hash alternatives for the same prefix and authored ON. Keep
the cheapest step before appending the next input ([estimator.md §10.1](estimator.md)).
When a remaining relation offers a legal sibling probe or hash key, both
searches extend the prefix through such relations first ([estimator.md
§10.2](estimator.md#102-connected-extensions-and-partial-state-dp)).
DP retains the Pareto frontier required by access-dependent physical row
counts through eight movable relations. Larger islands compare greedy starts and
at most one [selective continuation](estimator.md#103-larger-islands).
The final selected tree alone feeds ORDER BY/LIMIT recomputation, with only
its final join step eligible for N-way streaming top-N.

A search extension can reuse its parent's cumulative estimate and charge just
the new step. The parent's estimate must be the full prefix without a final
LIMIT discount. Recompute the complete pipeline for final DP comparisons.
During subset search candidates may share a temporary prefix and go directly
to the destination frontier. Only a surviving state needs to own its lists.
The subset and ordering flag identify the destination, and the same dominance
test and structural tie order apply, independent of generation order. A partial
estimate needs its root work and both row counts. Child estimates for reporting
can be built when the selected plan is installed. This reuse ends with the
search. It changes no parameter, catalog or authorization cache lifetime.
The output metadata pass of a deferred WITH or set operation resolves and
validates the query but needs no physical plan. Its first pull still plans
against the frozen snapshot with the actual bindings.

A later comma item holding a `RIGHT`/`FULL` join reaches the planner as an unaliased parenthesized
join, so it is one derived input — a fence — that the island search orders as a unit (grammar.md
§15). A `LATERAL` item on the right side of a `RIGHT`/`FULL` join is never correlated to that join's
left side (`42P10`); one correlated only to relations outside the join is planned as an ordinary
derived input of its own FROM, materialized once per evaluation of that FROM (grammar.md §44), so it
adds no per-row dependency for the search to respect.

### 5.5 UPDATE/DELETE target policy (`dml.costed_access`)

A mutation target is one base relation with no join, ordering, or LIMIT, so its policy is §5.2
without composition: estimate every inventory candidate's access work plus the complete WHERE per
scan row over the snapshot the mutation scan reads, and take the minimum, keeping the first
candidate in canonical order on an exact tie ([estimator.md §9.3](estimator.md)). Mutation-only
work is per affected row and identical for every candidate, so it is not part of the comparison.
Execution and DML EXPLAIN both plan after marking uncorrelated WHERE subqueries, which EXPLAIN
does without running them; only a key-bound `IN` source can still estimate differently
([estimator.md §9.3](estimator.md)). A WHERE contradiction (§3.1) still selects and renders a path,
which is then not executed.

The selected path's natural emission order — storage-key order, or the named index's order for an
ordered B-tree or ordered-index interval set — is the phase-one visitation order. It therefore
decides which row's WHERE/assignment/CHECK error is reported first, where a cost ceiling aborts,
and the order of volatile per-row assignments such as `nextval`; phase two still validates and writes
the complete batch, and the affected rows and successful end state do not depend on the path. The
NoREC `cost_plan_dml` relation compares cost-selected mutations against forms that defeat every
bound.

**Filter before constructing mutation rows.** A sequential UPDATE or DELETE
can read just the predicate column to select rows, constructing complete
keyed old rows only for matches. This is a physical implementation of the
same scan. It preserves the original storage order, read snapshot and
two-phase write protocol. Use this for non-throwing, fixed-cost integer
comparisons, including comparisons of a signed remainder by a known safe
nonzero integer. Preserve SQL NULL handling and signed remainder semantics.
Leave unsupported expressions, spillable touched columns and assignments
requiring host batch prefetch on the ordinary path. Untouched variable
columns may still be needed for a matched row's indexes or stored version.

Count every visited row in the scan and only matches in the filter
output. Charge the full page block, row reads and reached expression
nodes as before ([cost.md §3](cost.md)). Input ordinals or counts of
rejected rows let the executor charge gaps before each match and at
scan end, even when no row matches. Keep the meter and cancellation
checks bounded and retain the order of assignment work between matches.
The physical shortcut is independent of profiling and resource settings.

## 6. Neutrality and determinism

- **Same plan everywhere.** For a given resolved query and visible estimator inputs every core
  must choose the same plan. Eligible SELECTs use the exact shared estimate and total candidate
  order in [estimator.md](estimator.md); staged barrier policies use their specified
  structural order. Neither path may depend on map iteration. Plan choice is observable
  through metered cost and EXPLAIN, both corpus-pinned — a divergent planner is a failing `.test`
  file, not a silent drift.
- **The pass structure is behavior-neutral scaffolding.** Splitting the stages changed no
  gate, no precedence, no tie-break; the corpus (cost pins, EXPLAIN suites, the NoREC/TLP
  sweep) passed unchanged across the refactor, which is the byte-identity proof.
- **The forward hazard is resolved by specifying the plan.** Path B keeps plan identity inside
  the cross-core contract: shared estimator facts, exact arithmetic, complete candidate order,
  and bounded search are specified in [estimator.md](estimator.md) and ratified in
  [determinism.md §8](determinism.md). The algorithms remain hand-written per core. Shared
  estimator vectors, complete-pipeline EXPLAIN rows, actual `# cost:` pins, and NoREC relations detect
  drift.

## 7. Where future passes plug in

- **Further stage-2 rewrites** (TODO.md) — pushdown into widened set-operation arms and through
  lateral relations; widening constant folding (§3.7) to the remaining immutable functions, regex,
  bound parameters, and the json, range, composite, and timestamptz types — each under the §3
  contract with its own cost decision (TODO.md records the open decisions).
- **New physical rules** (the hash join above and later access paths tracked in TODO.md) land as
  discrete rule functions in the §4 inventory, each with its NoREC relation.
