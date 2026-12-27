# EXPLAIN — design

> `EXPLAIN` renders jed's selected physical plan as a deterministic ordinary result set.
> `ANALYZE` executes that plan and reports deterministic meter cost, never wall-clock time. This is
> a jed-owned surface: PostgreSQL supplies behavioral precedent for planning and privilege checks,
> but jed does not reproduce PostgreSQL's plan text.

The grammar is canonical in [grammar.ebnf](../grammar/grammar.ebnf), estimator arithmetic in
[estimator.md](estimator.md), and execution units in [cost.md](cost.md). The shared corpus is the
cross-core contract; no core is the reference renderer.

## 1. Surface and options

Both spellings are accepted:

```sql
EXPLAIN [ANALYZE] <statement>
EXPLAIN (<option> [, ...]) <statement>
```

An option is `ANALYZE`, `VERBOSE`, `COSTS`, or `LANE`, optionally followed by `TRUE`, `FALSE`,
`ON`, or `OFF`. Omitting the value means true. Defaults are `ANALYZE FALSE`, `VERBOSE FALSE`,
`COSTS TRUE`, and `LANE FALSE`. A duplicate or unknown option, an empty list, or a malformed value
is `42601`. The legacy positional `EXPLAIN ANALYZE` remains equivalent to
`EXPLAIN (ANALYZE TRUE)`.

The option words are recognized positionally and remain non-reserved. The inner statement is a
query (`SELECT`, `VALUES`, a set operation, or `WITH`, including a data-modifying `WITH`) or DML
(`INSERT`, `UPDATE`, `DELETE`, `MERGE`), or a `CREATE TABLE … AS` / `SELECT … INTO`, which renders the plan of
the query it runs ([create-table-as.md](create-table-as.md) §7). Other DDL (the column-definition
`CREATE TABLE` included), transaction control, and nested `EXPLAIN` are rejected `42601`.

- Plain `EXPLAIN` plans and renders without executing. It is a read even when its inner statement
  is DML, but checks the inner statement's privileges.
- `ANALYZE` executes the inner statement. It is a write when the inner statement is a write, and a
  successful autocommit invocation commits that mutation.
- Bind values are accepted by plain EXPLAIN and EXPLAIN ANALYZE alike: the inner statement is then
  planned with them — its custom plan ([estimator.md](estimator.md) §6.1), so estimates and the
  selected access path reflect the values. A `$N` source always renders symbolically. Without
  values a `$N` is planned unbound (its generic estimate), and ANALYZE then fails to bind.
- With supplied values, infer and unify parameter types across the **entire** inner statement
  before binding ([api.md §5](api.md)). This includes every writable CTE and expressions that
  contribute no estimate, such as `VALUES` slots, `SET` assignments, `ON CONFLICT` actions and
  `RETURNING`. Use the same contexts and binding errors as the statement itself. The typing
  pass stops before execution, so it cannot write rows, advance a sequence or evaluate a subquery.

## 2. Output shape

The first three columns are always present:

| column | type | meaning |
|---|---|---|
| `depth` | `i32` | 0-based nesting in a pre-order DFS |
| `node` | `text` | fixed operator label (§4) |
| `detail` | `text` | canonical attributes, or `-` |

Options append columns in this fixed order:

| condition | appended column(s) | type | meaning |
|---|---|---|---|
| `COSTS TRUE` (default) | `est_rows`, `est_cost` | `i64`, `i64` | rows delivered to the parent and cumulative scheduled estimate |
| `ANALYZE TRUE` | `actual_cost` | `i64` | measured inclusive cost attributable through this node |
| both `ANALYZE` and `VERBOSE` | `actual_rows`, `input_rows`, `rows_removed`, `loops`, `hash_build_rows`, `hash_probe_rows` | six `i64` | observed cardinalities (§3.1) |
| `LANE TRUE` | `lane` | `text` | statement-wide `streaming`, `buffered`, or `deferred` execution lane |

Thus bare EXPLAIN preserves its five-column compatibility shape. `COSTS FALSE` leaves the three
structural columns; ANALYZE and LANE are independent of COSTS.

Every cell is non-empty and has no leading or trailing whitespace. Indentation is represented by
`depth`, not spaces. Rows are a deterministic pre-order traversal and are therefore asserted with
`nosort` even though no SQL `ORDER BY` is present.

Estimate cells are saturated non-negative `i64` values. They are heuristics, not safety limits and
not promises to equal execution. Complete arithmetic and semantic CTE attribution are specified in
[estimator.md §8.3/§11](estimator.md).

## 3. ANALYZE and actual attribution

ANALYZE prepends an `Analyze` row whose detail is `cost=<C> rows=<R>` and shifts the rendered plan
one level deeper. `C` is the inner statement's exact meter total. `R` is returned rows, or affected
rows for DML without `RETURNING`. The wrapper repeats the planned root estimate when COSTS is on and
has `actual_cost = C`.

ANALYZE uses the same operator checkpoints as [native plan capture](api.md#native-execution-statistics).
Capturing costs must never change plan selection, kernel eligibility, batching,
early exit within the query, or the budget checks. Record work on the chosen
path. Fused operators can partition a batch charge using its existing counters.
Discard speculative counters when a batch falls back. Never re-execute a
statement to recover attribution or allocate actual charges by estimated shares.

The inner total must match ordinary complete execution with the same inputs and
limits. ANALYZE drains the inner statement even when an application might stop
early. These are logical costs. They do not measure elapsed time.

A checkpoint includes each folded predicate exactly once. Where the cursor
already includes the fold in its initial meter, remove that starting balance
before adding folded charges to their owning stages. An intermediate left-deep
join excludes the preloaded scans of relations joined at later steps.
Render prepared estimates with the current bindings, including on cache hits.

Every plan row also has an inclusive `actual_cost`: the charges the node owns plus those of every
node rendered below it. Each meter charge is owned by exactly one node, the one whose stage incurs
it: a scan its access work and row reads (and a scan-pushed filter, §5); a join its ON evaluation and
its hash build and probe; `Filter` its residual; `Aggregate` grouping, accumulation and HAVING;
`Window`, `Sort` (its key evaluation) and `Distinct` their own stages; a DML node its assignments,
constraint work and `RETURNING`, its target WHERE belonging to the `Filter` below it. Which node
owns a charge is a pin ([spec-tiers.md](spec-tiers.md) §3); the corpus asserts it row by row. Points
that are easy to get wrong:

- a SELECT's output projection and every `row_produced` it emits belong to its topmost rendered
  node (the SELECT root), whatever that node is;
- a MERGE source's per-row `row_produced` belongs to the source's root (`Subquery s`), not to the
  matching loop that pulls it (the loop's inclusive cost still contains it);
- a DML node that is a data-modifying CTE's body owns its own `RETURNING`; the `CTE Scan` that reads
  the CTE owns the reading query's `row_produced`.

(Informative: one way is to record each leaf scan's sub-meter delta and an inclusive checkpoint after
each of the stages above, matched to the rendered rows; another is to attribute each charge to the
current stage's node as it happens and sum at render. Both comply.)

**Pin (artifact): repeated executions.** When a plan body runs more than once within one execution
of its parent — a LATERAL right side once per left row, a correlated parenthesized-join group once
per outer row (`joins/parenthesized_lateral_plan.test`) — the nodes inside the body report the cost
of its **first** execution only, and the work of every later execution is charged to the body's
wrapper node (the `Subquery` that renders it), whose inclusive cost therefore covers every execution.
This applies recursively to a re-run body nested in another. Keep at most one body's
checkpoints per invocation site. Later invocations must neither grow the profile nor
supply observations for a sibling with the same node names. An unreached body has
no checkpoints, even if a sibling ran. This rule records how the first profiler
matched checkpoints, not a choice; the less accidental behavior is for every node to report the sum
over all its executions (PostgreSQL instead reports a per-loop average and a `loops` count).

Metadata-shaped trees use execution semantics: an unexecuted definition
contributes no work, materialized work is charged once, and an inlined definition wrapper contributes
no separate work; its definition subtree and reference checkpoint expose the execution work. No
wall-clock, allocation, or host iteration value enters attribution. Query-plan frames are structural
identities, so equal labels in an outer query and derived/CTE/set-op child cannot exchange costs.
An uncorrelated expression subquery has no visible node after folding; its once-only work enters the
inclusive checkpoint of the containing visible operator (for example `Filter`) and every parent.

A [hash existence join](planner.md#332-existence-joins) belongs to the
`Filter` that tests the predicate. Append `; Hash Semi Join` for each
selected EXISTS and `; Hash Anti Join` for each selected NOT EXISTS, in
conjunct evaluation order, to both normal and verbose detail. This also
applies to native profiles. The filter owns both set construction and
probes. Its input and removal counts describe outer rows. Duplicates
among inner matches add build work without multiplying output rows.

For [indexed probes](planner.md#333-indexed-existence-joins), use
`Index Semi Join` or `Index Anti Join` in the same position, inserting
`Only` after `Index` when a secondary key alone decides the result.
The filter owns the index walk, any table lookups and residual checks.

The EXPLAIN statement has a separate outcome cost: one `row_produced` per displayed plan row. The
inner cost appears only in `actual_cost` and the Analyze detail; it is not added to EXPLAIN's own
outcome cost.

### 3.1 Actual cardinalities

Native plan capture and `EXPLAIN (ANALYZE, VERBOSE)` expose the same counters.
The verbose spelling keeps the ordinary ANALYZE result compact. These are
logical row counts over a completed execution. A count of zero is a measurement.
Use **−1** for a field that does not apply or could not be observed, including
an uninstrumented stage. Never substitute an estimate, divide charges by a
schedule weight, rescan input, or change dispatch to produce a count.

* `actual_rows` counts rows emitted by the operator. The root and the Analyze
  wrapper report rows delivered (affected rows for a command). Count only
  visited rows on early exit. A predicate pushed into a scan belongs to that
  scan. A separate Filter receives the scan's survivors. An Aggregate emits
  groups surviving HAVING, including the one row of a whole-table aggregate
  on empty input. A FROM-less SELECT starts with one logical `Result` row,
  even when a constant predicate rejects it. Sort reports the rows passed
  on by the sort, including a bounded top-k. Limit emits the final slice.
* `input_rows` counts scan candidates admitted by access bounds before a
  pushed predicate, or rows supplied to a unary operator by its child.
  At a join add both input counts (the two children's outputs, counting a
  materialized input once). This is independent of candidate pair counts.
  Set operations likewise sum their two inputs. WITH uses its main body.
  A materialized CTE definition reports the size of the completed buffer
  as `actual_rows`. An inline definition is metadata and reports −1.
  Count production and consumption at its physical reference.
  The Analyze wrapper has the statement root as its input. UPDATE and
  DELETE report the target scan candidates and the matches at their
  respective Scan and Filter stages. A write root reports its affected
  rows. Its input and unobserved write internals use −1.
* `rows_removed` counts rejected rows at a scan or Filter, including UNKNOWN.
  It is input minus output there. Do not attribute aggregation, LIMIT,
  duplicate elimination or join multiplicity to predicate rejection.
* `loops` counts logical invocations, normally one. An index-nested-loop
  inner has one invocation per outer row reaching the lookup, including
  misses. Its row counts sum over those invocations. Count a materialized
  scan once. An execution checkpoint is one invocation even if no
  charges accrued. Repeated subplans follow the attribution scope in §3.
* `hash_build_rows` and `hash_probe_rows` count the respective logical
  input rows reaching hash key processing, including NULL keys. Build is
  the right input and probe the left in the rendered physical tree. A
  batch, cached lookup or spill run does not start another invocation.
  If LIMIT stops probing a materialized left input, its size still counts
  toward `input_rows`. Only probes reached count toward `hash_probe_rows`.

Accumulate counts at the existing checkpoints or from batch sizes, offsets
and mask populations. A fused operation reports each represented stage.
For a standalone columnar projection, the completed gather supplies the
scan cost and candidate count. The optional Filter emits the rows delivered
at clean exhaustion. Those observations suffice to populate a snapshot
without allocating queues for nested operators. An abandoned gather
contributes neither counts nor charges to its replacement.
Publish counts only on clean exhaustion of the captured plan. Discard
declined attempts together with their cost checkpoints. The counters are
diagnostics and have no effect on planning, metering or resource limits.

## 4. Nodes, order, and lanes

The fixed node vocabulary is:

| source | node |
|---|---|
| base/catalog scan | `Scan <table>` / `Catalog Scan <name>` |
| SRF, CTE reference, derived relation, view reference | `SRF <name>` / `CTE Scan <name>` / `Subquery <alias>` (a bare `Subquery` for an unaliased derived table or parenthesized join; a view reference renders as its equivalent derived table, `Subquery <label>` — [views.md](views.md) §4) |
| joins | `Nested Loop` / `Hash Join` |
| SELECT pipeline | `Filter`, `Aggregate`, `Window`, `Distinct`, `Sort`, `Limit`, `Result` |
| relation/set wrappers | `Values`, `Union`, `Intersect`, `Except`, `WITH`, `CTE <name>` |
| DML | `Insert <table>`, `Update <table>`, `Delete <table>`, `Merge <table>` |
| ANALYZE wrapper | `Analyze` |

A SELECT renders outermost first in this order: Limit → non-elided Sort → Distinct → Window →
Aggregate → Filter → FROM tree. A `DISTINCT ON` query ([grammar.md](grammar.md) §11.1) dedups
after its sort, so its `Distinct` renders above the `Sort` (Limit → Distinct → non-elided Sort →
Window → …), with detail `on=N`, the number of dedup keys; when the scan order serves its sort
(planner.md §4) the `Sort` is omitted and `Distinct` sits on the ordered FROM root. Plain `DISTINCT` keeps detail `-`.
For direct-column DISTINCT (grammar.md §11), ANALYZE records the
Distinct checkpoint after all membership tests and before the first
sort charge. Other plain DISTINCT plans may sort the source rows before
projecting and deduplicating them. Keep the same displayed tree in this
case. Attribute the measured sort charges to Sort and exclude them from
Distinct. Sort includes the work of its Distinct child and reports the
number of unique rows it passes on, even if it physically sorted more rows.

The FROM tree is the selected left-deep physical join order. A sort
served by scan/join order is omitted and its `ordered:` note is placed on the FROM root: `pk ordered`
(`pk ordered (reverse)` for a reverse PK scan), `index order: <index>` (`index order: <index>
(reverse)` for a backward index walk, [indexes.md §11.1](indexes.md)), or `join pk ordered`.
For a full Window, `pk ordered (reverse)` describes traversal of the completed
rows ([window.md §5.2](window.md)). Neither direction incurs a final sort
charge, including with a Distinct parent.

`LANE TRUE` repeats one statement-level tag on every row:

- `streaming`: the selected simple bounded pull-scan path can deliver rows incrementally;
- `deferred`: a read-only top-level WITH or set-operation boundary performs its work on first pull; and
- `buffered`: every other shape, including DML and blocking query pipelines.

The tag describes the public lazy-query dispatch lane, not an estimate and not whether an
individual child happens to use a cursor internally. Public statement write classification takes
precedence: a SELECT containing `nextval`/`setval`, or a top-level WITH containing DML, is `buffered`.

## 5. Detail and expression spelling

Attributes are separated by `; `. A node with no attributes is `-`.

- Scans render `Full scan`, `PK bound: ...`, `Index bound: using <index>`, `Index scan: using
  <index>` (a full partial-index scan with no access predicate, [indexes.md](indexes.md) §9.2), `GIN bound: ...`,
  `GiST bound: ...`, or an interval-set form: `PK interval set: <key>; intervals=N` or
  `Index interval set: using <index>; intervals=N`, where `N` counts the set's structural disjuncts
  and a following `arrays=K` (only when `K > 0`) counts those that are `key = ANY(array)` arrays or
  uncorrelated `key IN (SELECT …)` / `key = ANY(SELECT …)` subqueries, whose points are known only
  at execution ([cost.md §3](cost.md)). An index-nested-loop set (a sibling source) takes the
  `Index-nested-loop ` prefix. For a composite-PK tuple set,
  `<key>` is the consumed members' names in key order joined by `, ` (`PK interval set: tenant, id;
  intervals=1; arrays=1`), and `N`/`K` sum over every member's set. A multi-column index tuple set
  that consumes more than its leading column follows the index name with the consumed members in
  key order, parenthesized and joined by `, ` (`Index interval set: using t_a_b (a, b); intervals=1;
  arrays=1`); one that consumes only its leading column keeps the plain spelling. Bound operators are `= <> < > <= >=`; sources are
  `$N`, `outer`, or canonical literals. A float bound is its PostgreSQL `float8out` text
  ([float.md](float.md) §9) rather than the old `<float>` placeholder.
- `touched=K` is the exact number of statically referenced stored columns. It is emitted for SELECT
  scans and UPDATE/DELETE target scans, including assignment sources and the storage-reading side of
  `RETURNING`; it is omitted when zero.
- A SELECT scan that runs a scan-pushed filter — WHERE or ON conjuncts ([planner.md](planner.md)
  §3.2–§3.3) — appends `filter:conjuncts=N` (VERBOSE: `filter=<expr>`, the left-deep AND in global
  column slots) after `touched=`; the filter's work is part of that Scan's estimate and actual cost.
  A `Subquery`, `CTE Scan`, or `SRF` node with a scan-pushed filter shows that same part as its whole
  detail in place of `-`; a `Catalog Scan` appends it after `db=…`. The `Filter` node then shows only
  the post-join residual and is omitted when nothing remains, and a join node's `on:conjuncts=N` /
  `on=<expr>` counts or spells only its residual ON, omitted when nothing remains. A conjunct moved
  into a derived body appears in the body's own plan (its Filter, a pushed filter on its Scan, or its
  access bound) — below a grouped body's `Aggregate` and below a `Window`, and once under each SELECT
  of a set operation, in that SELECT's own column slots; an arm the set operation widens shows the
  widening cast on its column (`cast(#2 as decimal)`, [planner.md](planner.md) §3.6).
- A CTE inlined at its reference ([planner.md](planner.md) §3.4) renders the body planned there as
  the children of its `CTE Scan` node, exactly as a `Subquery` node renders its body, and its actual
  cost is attributed there. Its `CTE <name>` definition node under `WITH` keeps its `inlined` detail
  and its definition's row estimate with zero cost, but renders no body. This applies to a write's
  source query as well. A reference inside an expression subquery follows that subquery's usual
  visibility and cost attribution (§3). A materialized or unreferenced CTE renders its body under
  its definition node, and its `CTE Scan` nodes have no children.
- A WHERE contradiction ([planner.md](planner.md) §3.1) keeps the complete WHERE on the `Filter` node
  and appends `; contradiction`; every relation below it estimates and charges zero. An UPDATE/DELETE
  contradiction renders the same way: its target `Scan` still names the selected path, and the
  `Filter`, `Scan`, and DML root estimate zero rows and zero cost (plus any uncorrelated WHERE
  subquery).
- A [host GiST nearest scan](gist.md#62-host-distance-ordering-knn) shows
  `GiST nearest: using NAME; touched=N` on the Scan. Its cost includes index
  traversal, row fetches and distance rechecks. The Filter still accounts for
  the residual predicate. There is no Sort.
- Sort details are `keys=N` and optionally `top-k=K`. Limit details are `limit=N` / `offset=N`; a
  parameter count shows its bound value (the custom plan's count), and a NULL count has no Limit node.
  Aggregate, Window, Values, set-op, CTE, and DML counts retain their established compact grammar.
  An Aggregate's is `groups=K aggs=M`, `K` the master grouping columns and `M` the aggregate calls,
  followed by `; sets=S` when the query has more than one grouping set ([aggregates.md](aggregates.md)
  §12, duplicates counted) and then the HAVING attribute.
- Without VERBOSE, residual filters, HAVING, and join predicates retain compact `conjuncts=N`
  counts for compatibility.
- With VERBOSE, those counts become `filter=<expr>`, `having=<expr>`, or `on=<expr>`; the outermost
  SELECT node also appends `output=[<expr>, ...]`.

The verbose printer consumes resolved expressions, not source text, after plan-time constant folding
([planner.md](planner.md) §3.7): a folded subtree prints as its literal (`x = 2 * 3` prints
`(#1 = 6)`; a folded array prints as its text literal, `'{1,5}'`), and a conjunct that folding drops
(`1 = 1 AND …`) is absent from both `filter=<expr>` and the `conjuncts=N` count. It uses zero-based column slots
(`#0`), `outer(level,index)`, one-based parameters (`$1`), lowercase function/operator names,
canonical quoted constants, and full parentheses around compound operators. An operator renders
infix with its symbol, `(<l> <op> <r>)`, whoever registered it: a host operator
([extensibility.md](extensibility.md) §4.2.2) prints `(#1 << '10.0.0.0/8')` as a built-in operator
does, and a host function call prints as `name(args)`. It prints every
resolved expression variant explicitly; adding a new resolved variant without a printer arm is a
core implementation error, not a generic fallback string. This makes aliases, whitespace, and
parser spelling irrelevant while keeping structure byte-assertable. SQL/JSON query functions spell
their resolved `RETURNING` type, wrapper and quotes mode where applicable, and `ON EMPTY`/`ON ERROR`
behaviors, including semantic defaults.

- **MERGE** ([merge.md](merge.md) §3). `Merge <table>` has detail `when=N` (its WHEN clause count).
  Its first child is the matching loop, a `Nested Loop` with detail `left; on:conjuncts=N`
  (VERBOSE: `left; on=<expr>`, the join condition in the `[target | source]` slots of merge.md §3),
  or in its hash form a `Hash Join` with detail `left; keys=K; on:conjuncts=N`, whose children are
  the source query's plan and then the target — for the nested loop the per-row probe, `Scan
  <table>` with the selected access path, whose bound reads the source row as `outer`; for the hash
  form the one full scan — with the statement's `touched=K`. With a NOT MATCHED BY SOURCE clause the root's second child is a `Scan <table>`
  (`Full scan; touched=K`). Estimates follow [estimator.md](estimator.md) §9.4. Under ANALYZE the
  probe `Scan` is the probes' (or the one full scan's) access work and row reads, the loop node adds
  the source's cost, every join-condition evaluation, and the hash form's build and probe work, and the second `Scan` is the full scan's access work and row
  reads; WHEN conditions, actions, and `RETURNING` are attributed only to the root.

- **Joined `UPDATE … FROM` / `DELETE … USING`** ([grammar.md](grammar.md) §64) render the MERGE tree
  above with an `Update <table>` or `Delete <table>` root whose detail is `joined`. The loop, its
  children, the estimates and the ANALYZE attribution are MERGE's.

## 6. Data-modifying WITH

Plain EXPLAIN plans a top-level data-modifying WITH without running any sub-statement. The `WITH`
root contains each `CTE <name>` in authored order. A data-modifying CTE is always `materialized` and
its complete Insert/Update/Delete/Merge subtree appears below its definition; the primary query or DML
subtree follows the definitions. Reference counts still determine read-only CTE modes. ANALYZE uses
the ordinary writable-CTE orchestrator, including its pre-statement read pin and last-write-wins
rules.

## 7. Determinism ledger

Plan traversal, names, counts, integer literals, and non-float constant rendering remain exact
cross-core contracts, and so does a float constant, which renders as PostgreSQL's `float8out`
text ([float.md](float.md) §9). One newly exposed presentation surface is separately audited in
[determinism_exceptions.toml](../conformance/determinism_exceptions.toml):

- `explain-expression-spelling` records the hand-written resolved-expression spelling contract. It
  drops no guarantee; exact corpus cells are the differential check.

No hashmap iteration, locale, clock, entropy, allocation, or wall time may reach plan text,
estimates, actual costs, or lane tags.

## 8. PostgreSQL divergences and remaining follow-ons

- The structured result format, node vocabulary, deterministic cost units, actual-cost column, and
  LANE option are jed-owned rather than PostgreSQL plan-text compatibility surfaces.
- jed supports only boolean ANALYZE/VERBOSE/COSTS/LANE options. PostgreSQL FORMAT, BUFFERS, TIMING,
  SUMMARY, WAL, SETTINGS, GENERIC_PLAN, MEMORY, and SERIALIZE are not accepted.
- ANALYZE reports deterministic logical work instead of timing.
- `EXPLAIN ANALYZE CREATE TABLE … AS` in a read-only transaction is `25006`, and under `WITH NO
  DATA` it runs nothing of the query ([create-table-as.md](create-table-as.md) §5).

Collation-name rendering in keys and additional physical operators remain follow-ons; none changes
the contracts above.
