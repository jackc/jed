# Plan-time cardinality and cost estimator — design

> The ratified Path-B contract for making cost a physical-plan input. The mechanical constants
> and total tie orders are canonical data in [../cost/estimator.toml](../cost/estimator.toml); the
> runtime unit weights remain canonical in [../cost/schedule.toml](../cost/schedule.toml). This
> document specifies the algorithms every core implements independently.
>
> **Status: implemented in all three native cores.** The landed contract includes exact row counts,
> relation-scoped prepared-plan validity, complete candidate inventory, base and whole-plan
> estimates, EXPLAIN columns, complete single-relation pipeline selection, hard-fenced N-way join
> search with Pareto-frontier DP through eight movable relations and bounded greedy
> search above the cap (§10.3), the retained transactional `ANALYZE` facts specified in
> [statistics.md](statistics.md), and costed UPDATE/DELETE target selection (§9.3).

### Work calibration

Price logical writes using estimated affected rows. Scale eligible exact
secondary COUNT(*) ranges in the same blocks as execution. Include blocking
order work and group or duplicate elimination state in cumulative estimates.
Use public cardinality facts and deterministic estimates only. Never sample
cache residency or timings to select a plan. Check the same query shape on
both sides of an access path crossover when adjusting weights.

## 1. Decision and scope

Path B resolves [determinism.md](determinism.md) §8's plan-dependent-observable fork by
**specifying the plan**. For a fixed `(resolved query, visible database snapshot, estimator data)`,
Rust, Go, and TypeScript must:

1. inventory the same legal physical candidates;
2. compute the same integer cardinality and per-unit cost estimates;
3. compare candidates with the same total order; and
4. select the same physical plan.

Plan identity therefore remains inside G1/G2/G3 rather than becoming a class-P exception. Actual
cost stays byte-identical because the selected plan and the runtime meter are both shared contracts.
EXPLAIN makes the selected plan and estimates corpus-assertable.

Cost-based selection applies to **SELECT** and to the target scan of **UPDATE** and **DELETE**
(§9.3), which share the behavior-neutral candidate inventory and the same estimate. DDL is outside
the selector.

The estimator is a planner heuristic, **not a safety gate**. An underestimate cannot weaken
`max_cost` or `lifetime_max_cost`: execution still accrues the actual units and aborts through the
runtime meter. Planning itself remains unmetered, as [cost.md](cost.md) §3 defines.

## 2. Objective: the runtime schedule, and nothing private

The selected candidate minimizes an estimate of the **same units the runtime meter charges**. Each
estimate contains:

```
Estimate {
    rows:  non-negative i64,
    units: one non-negative i64 count per schedule.toml unit, in schedule order,
    cost:  saturated Σ(units[i] × schedule[i].weight),
}
```

The unit vector is useful even though v1 EXPLAIN exposes only `rows` and the weighted `cost`: shared
fixtures can identify which event diverged rather than reporting one opaque total. The schedule's
authored order is canonical; no map iteration participates in the sum or rendering.

There are **no planner-only performance weights**. Work that the runtime schedule deliberately does
not meter — sort comparisons, DISTINCT/set membership, nested-loop control flow and row
concatenation, LIMIT slicing, buffer residency, physical I/O latency — contributes zero directly to
`est_cost`. It can still change estimated cost indirectly by changing how many scheduled events a
plan performs, for example an ordered LIMIT stopping a scan early. If an unmetered operation should
become a plan objective, add a runtime unit to `schedule.toml`, specify and re-pin its actual accrual
first, then let the estimator count it. The optimizer cannot grow a shadow wall-clock schedule.

Use [the shared model](cost.md#one-model-of-logical-work) for plan comparisons.
Planning can estimate event counts from logical properties including key widths,
cardinality, statistics and expected probe multiplicity. An estimate may differ
from the actual charge, as in §10.1. A newly observed timing discrepancy is evidence
to investigate the estimates and schedule, never a runtime input to selection.
Remember that a host-specific plan decision would also change the meter events.

## 3. Representation and exact arithmetic

All public estimate values lie in `0..MAX_ESTIMATE`, where
`MAX_ESTIMATE = 9_223_372_036_854_775_807` (`i64::MAX`). Rust and Go carry `i64`; TypeScript computes
with `bigint` and clamps to the same maximum. Floats are forbidden in estimator arithmetic.

The primitive operations are:

- `sat_add(a, b) = min(MAX_ESTIMATE, a + b)`;
- `sat_mul(a, b) = min(MAX_ESTIMATE, a × b)`;
- `scale_ceil(n, p/q)`, for reduced `0 ≤ p ≤ q`, equals `ceil(n × p / q)` with saturation.

`scale_ceil` is implemented by quotient/remainder so Rust/Go need no wider integer:

```
whole = sat_mul(n / q, p)
tail  = ceil((n % q) × p / q)   # both factors are < q; checked + saturated
result = sat_add(whole, tail)
```

`estimator.toml` caps authored selectivity denominators at `1_000_000`, so the tail product is
strictly below `10^12` and fits i64. An implementation may use a wider temporary where its language
supplies one, but the result and overflow boundary above are authoritative. A positive fraction over
a non-empty input estimates at least one row. Only a structural proof — an empty table, constant
FALSE/NULL, contradictory bound, NULL equality endpoint, or an impossible unique lookup — produces
zero directly.

Subtraction is clamped at zero. Counts render as shortest unsigned decimal even though their SQL
type is signed `i64`. Every fold has a specified order below; algebraic reassociation is forbidden
because intermediate ceiling and saturation are observable.

## 4. Canonical data

[../cost/estimator.toml](../cost/estimator.toml) schema version 1 owns:

- `MAX_ESTIMATE`, ceiling rounding, and the custom-per-execution parameter strategy (§6.1);
- PostgreSQL-derived no-statistics selectivities expressed as exact rationals;
- deterministic fallbacks for boolean and opaque predicates;
- the default distinct count, SRF cardinality, and variable-width hash-key work;
- the eight-relation dynamic-programming limit and larger-island strategy; and
- access-path and join-algorithm tie orders.

`mise run verify` runs `estimator_verify.rb` to reject missing/duplicate facts, unreduced or invalid
fractions, changed approved defaults, incomplete tie orders, and incoherent estimator vectors. The
generated constant tables and shared fixture matrix live at `spec/cost/estimator_vectors.toml`; the
verifier validates its input, per-unit-count, row, cost, and tie-key fields. Codegen may copy
mechanical facts into each core; it must never generate candidate enumeration, selectivity
traversal, cost propagation, or join search.

The initial selectivities are:

| structural class | fraction | source/rationale |
|---|---:|---|
| equality | `1/200` | PostgreSQL `DEFAULT_EQ_SEL` |
| one-sided inequality | `1/3` | PostgreSQL `DEFAULT_INEQ_SEL` |
| paired lower+upper range | `1/200` | PostgreSQL `DEFAULT_RANGE_INEQ_SEL` |
| `IS NULL` | `1/200` | PostgreSQL `DEFAULT_UNK_SEL` |
| LIKE/regex-style match | `1/200` | PostgreSQL `DEFAULT_MATCH_SEL` |
| other matching operator | `1/100` | PostgreSQL `DEFAULT_MATCHING_SEL` |
| bare boolean expression | `1/2` | jed fallback |
| unsupported/opaque predicate | `1/3` | jed conservative fallback |

These are planner facts, not claims about real data. Collected statistics replace a default only
under [statistics.md](statistics.md)'s exact applicability rules; fallback values remain stable.

## 5. Inputs and the no-planning-I/O rule

An estimate is a pure function of:

- the resolved logical plan and its source-order expression trees;
- catalog facts already resolved for planning: types, keys, indexes, collations, partial-index
  predicates, access-method metadata, and relation kind;
- transactional statistics visible in the query's snapshot, beginning with exact table row count;
- storage-structure facts available from the resident skeleton without faulting a leaf: node count,
  leaf count, height, index equivalents, and literal-bound overlap counts; and
- the shared estimator and runtime cost data.

It must not depend on buffer-cache residency, whether a page is physically fetched, allocation,
wall-clock time, host iteration order, map layout, a filesystem probe, or a planning-time scan of
table/index leaves. Planning may inspect already-resident interior separator bytes to compute a
literal bound's overlapping node count; it may not fault a leaf to count matching rows or large
values.

Statistics are snapshot state. Pending mutations change the writer's working statistics and
rollback discards them; readers keep the statistics pinned with their data snapshot. Since v28, the
exact row count is persisted in the table catalog, so reopen does not restore the former full-leaf
count walk. Since v29, explicit `ANALYZE` persists per-column facts; later DML retains them, marks
them stale, and rescales them deterministically against the current exact row count
([statistics.md](statistics.md) §2/§5).

Every relation also owns a transactional **estimator revision** used only for cache validity. A
successful statement that may change any admitted estimator input advances that relation's revision
once in the working snapshot; rollback restores it. It need not be persisted because a reopened
database has a new cache identity. Conservatively advancing after any successful row mutation is
valid; failing to advance after an input change is not.

Database identity and estimator revision are opaque, non-persisted equality tokens,
not counters or hashes. A snapshot clone shares the tokens; the first successful row mutation of a
relation in a statement replaces that relation's working token exactly once. Commit publishes the
replacement and rollback discards it. A fresh create/open/attachment receives a fresh database token,
so detach/reattach and reopen cannot alias an old cache entry. The tokens are cache metadata only:
they are never estimator arithmetic inputs, serialized bytes, EXPLAIN values, or runtime cost.

## 6. Parameters, literals, and prepared-plan caching

A literal is available to planning and may select a structural class or a histogram bucket. So is a
bound parameter: every execution is planned with its values, the *custom plan* of §6.1. A `$N` whose
value is unavailable — the probe pass of §6.1, or a plain EXPLAIN given no values — receives the
generic estimate: statistics-aware NDV average density for eligible equality, otherwise the generic
structural selectivity. It never receives an MCV/histogram bucket.

A prepared-plan cache entry is reusable only when an exact, collision-free, relation-scoped input
signature still matches. For every referenced persistent relation, in source ordinal order, the
signature contains:

```
(database identity, catalog generation, table name, estimator revision)
```

The database identity is an equality token, never a value read by the estimator or EXPLAIN. An
attachment contributes its own identity/generation/revision, so the main database's generation
cannot validate a plan against a changed attachment. Temp, SRF, CTE, and derived-relation plans keep
their existing uncacheable status until their cache identity is separately specified.

The signature is stored and compared field-for-field; it is not compressed into a hash. Catalog
generation is currently database-scoped, so unrelated DDL within the same database remains a safe,
conservative invalidation. Row/statistics invalidation is relation-scoped: an unrelated table's
revision change does not invalidate the entry. A cache entry may be filled only from committed state;
a pre-existing committed entry may be consulted inside a transaction, but working revisions can only
cause a miss and never replace that committed entry.

This is a relation-scoped invalidation contract: a write to an unrelated table does not evict a
prepared point lookup. A relevant revision change forces re-planning even if row count happens to
return to its prior value, because structure or future distribution statistics may differ. Cache
hits must be plan-, estimate-, result-, and actual-cost-identical to fresh planning over the same
snapshot.

### 6.1 Parameter-sensitive plans

Embedded hosts bind parameters almost everywhere, and the one-shot `query(sql, params)` is
prepare-then-run ([api.md](api.md) *Plan cache*). If `$N` always took the generic estimate,
statistics would reach a parameterized query only through NDV averages: an MCV, a histogram bucket,
or a GIN term fact ([statistics.md §6.1](statistics.md)) would never apply.

**PostgreSQL's rule, and why jed does not copy it.** A PostgreSQL named prepared statement is
custom-planned with its bound values for its first five executions. On the sixth it also builds a
generic plan, and if that plan's *estimated* cost is no higher than the average estimated cost of
the custom plans (each charged a fixed planning-overhead constant), it switches to the generic plan
and stops custom planning until the plan is invalidated. `plan_cache_mode` (`auto` /
`force_custom_plan` / `force_generic_plan`) overrides the choice. The plan of an execution therefore
depends on which values the first five executions happened to bind and on per-backend cache
history: a statement can turn slow on its sixth run, two connections can run one statement with
different plans, and the switch compares a default-selectivity estimate against custom estimates,
never against observed behaviour. jed's plan and cost must be a pure function of the statement and
the database state (§1, CLAUDE.md §8/§13), and a cache hit must equal fresh planning (above), so a
history-dependent switch is excluded.

**Rule.** The plan of every execution is the plan physical selection produces when each bound value
is available as a plan-time constant of its parameter's resolved type, at exactly the sites where a
literal of that type would be read: the estimator (§7, §7.2, [statistics.md §6](statistics.md)), the
stage-2 contradiction proof, and the safe-conjunct gate's LIKE pattern proof ([planner.md](planner.md)
§3.1, §3.5). Call it the *custom plan*.
Resolution (parse, name binding, parameter types, errors) does not depend on values; only physical
selection and estimation see them. Results never depend on the plan; the cost of an execution may,
deterministically, through the values, exactly as the cost of the equivalent literal query does. A
`$N` still renders symbolically in EXPLAIN and still binds at execution, so a custom plan executes
the same expressions as the generic one.

**Probe, then custom.** Each plan→bind boundary (a query, an INSERT/UPDATE/DELETE, a writable
`WITH`, an EXPLAIN given values) first plans in a *probe* frame, where a parameter is a plan-time
literal of unknown value. The estimator follows a literal's path; the first read of a parameter's
*value* answers "unknown" — the generic estimate above — and marks the statement
*parameter-sensitive*. A NULL test of a parameter answers "not NULL" and is recorded separately.
After binding, the boundary plans again in a *custom* frame, where each parameter reads as the
constant a literal of its resolved type would be — but only when the probe read a value, or assumed
a parameter non-NULL that the binding makes NULL. Otherwise the probe plan already is the custom
plan: nothing in it depended on a value. An INSERT/UPDATE/DELETE plans its target scan after binding,
with the values; one whose resolution planned a value-reading subquery (or an `INSERT ... SELECT`
source) restarts from resolution in a custom frame. A plain `INSERT ... VALUES` is a boundary too: a
subquery in one of its value slots is planned during resolution, so a probe that read a value
restarts it in a custom frame. A VALUES list with no subquery plans nothing and reads no value, so
its cached entry ([api.md](api.md) *Prepared INSERT cache*) is value-blind.

**Sensitivity** is therefore exact with respect to the estimator: a statement is parameter-sensitive
when its probe read a value. The reads are:

- an ordered byte or bit length comparison with usable analyzed width
  statistics, or a direct aggregate needing a surviving width (§11.2).
  The unanalyzed population estimate alone does not read a parameter.
- a column statistics estimate for a comparison, `IN` (equality disjunction), or paired range /
  `BETWEEN` with a parameter operand ([statistics.md §6](statistics.md)) — except an equality or
  `<>` over facts that hold no MCV list and no complete-MCV absence proof, on a column without a
  collation, whose NDV average is the literal estimate for every value in the column type's range;
- a GIN-served operand on a column with GIN term facts ([statistics.md §6.1](statistics.md)),
  including an `ARRAY[...]` of parameters and eligible scalar casts such as
  `ARRAY[$1::bigint]`. Probe the binding even when its fit can only be checked after binding;
- the whole-array operand in a standalone GIN containment candidate (`col @> $1`
  or its commutator, §9.1), even without term facts. An empty array requires
  a table scan. Scalar parameters and elements of a flat array need no new
  binding read to price coverage;
- the array operand of an `x = ANY(array)` (§7), and so of a `key = ANY(array)` interval set: its
  element count shapes every such estimate, so a bound list always plans per execution;
- a contradiction proof that compares two literals: two comparisons on one operand, a comparison
  between two literals, or two scan-bound sources of one key (§7, [planner.md](planner.md) §3.1);
  and a bare boolean parameter conjunct;
- the bounds of `generate_series` (§7.2) and parameterized `LIMIT` or
  `OFFSET` counts, including their NULL and negative-count rules;
- a premise of the partial-index implication prover ([indexes.md §9.1](indexes.md)): a comparison
  atom's parameter, an `x = ANY($N)` array, or a `$N` element of `ARRAY[…]`, read only when the
  predicate being proven mentions the premise's operand — so a parameter on a column no partial
  predicate mentions stays value-blind.

Full primary-key or unique-key equality is not a read: it estimates `min(N, 1)` whatever the value,
so `SELECT … WHERE id = $1` stays value-blind — also on an analyzed table, by the MCV-free equality
exception, unless the whole table fits a complete MCV list (at most 100 distinct values), where a
literal can be proven absent. Neither is a single comparison without statistics (its structural
fraction ignores the value), literal `LIMIT`/`OFFSET`, nor an ordered-index
bound's page estimate (§8.1's skeleton overlap count is permitted for a literal but not implemented;
implementing it would make it a read). Structural `IN`/`OR` de-duplication (§7) compares parameters
by position, never by value, and neither they nor the value-blind equality above range-check an
integer parameter against a narrower key — a custom plan, like the probe, assumes the bound value
fits. A statistics estimate that does read the value applies the out-of-range rule of
[statistics.md §6](statistics.md). Sensitivity is a function of the
resolved statement and the snapshot's catalog, statistics, and structure facts, so a prepared
statement re-derives it exactly when its cache signature changes.

**Caching.** A prepared statement's cache entry keeps its probe's two observations. A value-blind
statement keeps today's single cached plan, which is the custom plan for every value, so a point
lookup pays no extra planning; a binding with a NULL that the probe assumed non-NULL takes its
custom plan without disturbing the entry. A sensitive statement keeps its parameter types and
signature. A miss plans once with the values (no probe). Keep up to 8 custom plans, oldest
evicted first. Exact bindings may reuse the corresponding plan. The memo is discarded with its
entry. The one-shot `query(sql, params)` has no entry and plans probe-then-custom.
Planning stays unmetered ([cost.md](cost.md)).

**Reusing resolution on a custom miss.** Separate the reusable output of name
and type resolution from the binding-dependent rewrite and physical search.
A prepared SELECT may retain one immutable logical input under the same
relation signatures and cache exclusions as the probe. Start with one
persistent base relation, plain column outputs and parameters confined to
supported WHERE expressions. Reject value-dependent resolution (including
parameterized row counts), nested plans, mutable expression state and plan
requests. An implementation may always decline and resolve afresh.

For each new binding, use a private planning frame and the current catalog.
Repeat the ordinary logical rewrites, including contradiction detection,
then run the same physical selection and finalization as fresh planning.
Eligibility of partial indexes, competing scan and order alternatives,
selectivity, and any estimate shown to the caller must reflect the new
values. Never use the previous winner as a restriction on the search.
Neither a bound constant nor a mutable planning frame belongs in the
shared logical input. An open cursor keeps its own chosen plan.

Within a planning pass, repeated estimates may share the same scaled
column statistics for the same facts, column and population. Keep this
scratch bounded and discard it when planning ends. The same access
inventory may serve multiple rules when built from identical inputs.
These shortcuts change no estimator arithmetic, tie rules, or observations
needed to prove a custom-plan hit. Test misses against independent fresh
plans across selectivity changes, NULLs, schema and statistics changes,
and different binding orders, with and without profile capture.

**Reuse across bindings.** A hit must reproduce fresh planning, including all estimates, the
physical plan, error behavior and charges. For a single non-NULL integer binding, a core may
record the observations made while constructing a custom plan and share it when the next
binding makes all the same observations. This is an internal optimization. It does not
change the eight-plan bound or cache invalidation. The execution expressions still read
the new binding. No probing or planning decision may depend on timing or cache history.

Besides NULL checks, the observations eligible for sharing are

- equality or inequality (`=`, `<>`) against an integer column where only the equality row
  estimate is read. Listed keys must match the same **scaled** MCV row count. All unlisted
  keys take the same residual estimate, including proven absence on a complete list.
- a single integer term in an array containment or overlap predicate. Listed terms must match
  the same term count. Unlisted terms share the column's untracked estimate. This applies
  to direct parameters and casts that already fit the element type (§6.1 of
  [statistics.md](statistics.md)). The one term fully determines both rows and posting work.

Keep listed and unlisted values separate and check the integer range. A different observation,
any other read of the bound value (including LIMIT, contradiction or partial-index proofs,
range endpoints and multi-term deduplication), or missing proof requires exact binding reuse.
Apply the same rule to any captured estimates reused with the plan. A core can always
recompute estimates with the current binding. The only extra data needed per plan is bounded
by the existing MCV or term list.

**EXPLAIN** with bound values (plain or ANALYZE) probes the whole statement for parameter types,
including DML expressions outside the estimate tree ([explain.md §1](explain.md)). It then
estimates and renders the custom plan. ANALYZE executes it. Without values a `$N` is planned
unbound. **Divergence:** PostgreSQL may switch a sensitive statement to a generic plan after five
executions; jed never does, and offers no `plan_cache_mode` (CLAUDE.md §1: determinism is the
overriding reason).

**Conformance.** The shared corpus binds parameters ([conformance.md §1.2](conformance.md)) to
compare custom plans with their literal twins and check DML binding. Each core's host-API tests assert that a
prepared statement's EXPLAIN and actual cost with bound values equal the literal query's (an MCV
versus a rare value, a histogram range, a GIN tag, `generate_series` bounds, a NULL key, DML target
scans, an `INSERT ... SELECT` source, a subquery inside DELETE); that a key lookup is planned once;
that a sensitive statement re-plans as its value moves between classes and that a memo hit equals
fresh planning; and that every statement a core classifies value-blind has an unbound EXPLAIN equal
to its bound EXPLAIN. Two sound classifications cannot differ observably, so a core may be more
conservative than another without breaking the cross-core contract.

## 7. Base cardinality

Let `N` be a base relation's exact row count.

- No predicate: `N`.
- Constant TRUE: `N`; constant FALSE or NULL: `0`.
- Full unique/primary-key equality: `min(N, 1)`; a literal NULL equality endpoint: `0`.
- Other equality: `scale_ceil(N, equality)`.
- `IN (v1, …, vk)`: apply §7.1's OR rule to equality entries in authored order. A literal NULL
  contributes zero true rows. Canonically equal resolved literals are de-duplicated with the first
  occurrence retained; parameters are compared by position, never by value (§6.1). `NOT IN`
  uses the NOT rule, except that a known literal NULL anywhere in the list proves zero true rows.
- `x = ANY(A)` (or `= SOME`) over an array operand constant for the relation — a parameter, an
  array constant, a correlated outer column, or a one-dimensional `ARRAY[...]` of literals,
  parameters, and outer columns: §7.1's OR rule over one equality entry per *estimator element* of
  `A`, in order. A one-dimensional `ARRAY[...]`'s elements are its element expressions; an array
  readable at plan time (a literal, or a bound parameter in its custom plan, §6.1) has its elements,
  flattened in storage order, as literals; a NULL array has none; any other array — an unbound
  parameter, an outer column, an uncorrelated membership subquery acting as a point source (its
  values are known only after the fold) — has `default_array_elements` entries of unknown value
  (`estimator.toml`; PostgreSQL's assumed length for a non-constant array). A NULL element contributes
  zero true rows, and an empty array gives zero. Over an interval set, and in column statistics, a
  known element of a promoted element type ([cost.md §3](cost.md)) is first converted to the key's
  type exactly as execution converts it; an element no key value can equal is read as NULL and
  contributes zero rows. Unlike an IN list, elements are not de-duplicated
  structurally (column statistics de-duplicate known values by key, [statistics.md §6](statistics.md)).
- `x <> ALL(A)` (the array spelling of `NOT IN`) over the same array operands: the NOT rule applied
  to the `x = ANY(A)` estimate, except that a NULL array, or a NULL element among `A`'s estimator
  elements, proves zero true rows. An empty array keeps every row.
- A folded uncorrelated `x [NOT] IN (SELECT ...)` (its value list, known after folding): the
  `= ANY` / `<> ALL` rule over the list's values as literals. Before the subquery runs — at plan
  time, and in EXPLAIN, which never runs it — an uncorrelated `x [NOT] IN (SELECT ...)` or
  `x = ANY (SELECT ...)` has `default_array_elements` entries of unknown value, the same stand-in
  its key-set point source uses above, so the WHERE and the access path it bounds agree. A correlated
  membership subquery, a row-valued one, and every other subquery form keep `opaque`.
- Other `ALL` forms, other operators, and other array operands keep `opaque`.
- `<>`: `N - equality_rows`.
- One-sided `<`, `<=`, `>`, or `>=`: `scale_ceil(N, inequality)`.
- A lower and upper comparison on the same resolved operand in one AND chain:
  `scale_ceil(N, paired_range)`; consume the pair once. For this structural rule the
  opposite sides must be independent of input columns. They can be expressions
  such as `$1 + 15` on either side of the comparison. This test neither evaluates
  those expressions nor proves them usable as access bounds or histogram probes.
  **Pin (artifact).** A scalar subquery is such an expression only once it is known to be
  uncorrelated. A SELECT is planned before that, so an end that reads one is not paired
  there. The target scan of an UPDATE or DELETE is planned after it, and pairs them.
  Pairing them in both would be the less accidental behavior.
- Positive `BETWEEN` is that paired-range rule. `NOT BETWEEN` is the §7.1 OR of its two
  one-sided inequalities. A known literal NULL bound proves zero true rows for positive BETWEEN;
  for NOT BETWEEN the remaining non-NULL bound contributes its one outward inequality, or zero if
  both bounds are NULL.
- A structurally contradictory range or conflicting equality: `0`.
- `IS NULL`: `scale_ceil(N, null_test)`; `IS NOT NULL`: its complement.
- An operator with a selectivity class: that class's fact. A built-in operator's is its function
  catalog row's `selectivity` field (`LIKE`, `ILIKE`, `~` and `~*` are `match`;
  [functions.md](functions.md)); a host operator's is the class it declared at registration
  (`match`, `matching` or the default `opaque`, [builtin-registration.md §3.3 item 5](builtin-registration.md)),
  read the same way for `const OP col` as for `col OP const`. Absent a class, `opaque`.
- A bare boolean column/expression: `boolean`.
- An otherwise supported predicate with no specialized rule: `opaque`.

An access candidate has two row counts:

1. **scan rows** — rows admitted/fetched by its access predicate; and
2. **output rows** — scan rows after residual predicate selectivity.

The two counts deliberately have different bases. **Output rows are estimated once from the complete
WHERE against the base relation's `N`, independently of the physical candidate.** Scan rows are
estimated from the candidate's access predicate. The executor still rechecks the complete WHERE for
every fetched row, so `operator_eval` uses scan rows even though logical output cardinality does not
apply the predicate a second time. In particular, a lossy/superset GIN or GiST bound does not square
the same selectivity merely because it has a residual recheck: current statistics do not collect
access-method false-positive statistics, and inventing a second reduction would make one logical
predicate's output cardinality depend on its physical path. This separation is deliberate.

The initial access-method classifications are canonical data in `estimator.toml`: scalar GiST `=`
uses `equality`; range GiST and every GIN strategy use `matching` (a multi-column GiST bound,
[gist.md §5.2](gist.md), ANDs its components' classes in key order) — unless the column has GIN term
facts and a literal query operand (or a bound one, §6.1), when [statistics.md §6.1](statistics.md) supplies the GIN
candidate's rows, `gin_entry`, and pages. Ordered/PK bounds derive their
program from their equality prefix, optional trailing range, and interval disjunction; with column
statistics, several bounds on one side of a key reduce to the tightest readable one
([statistics.md §6](statistics.md)). Unsupported
access predicates use `opaque`.

A **partial** B-tree or GiST index holds only its qualifying rows ([indexes.md](indexes.md) §9,
[gist.md §5.1](gist.md)), so a bound or interval set over one (and the full partial-index scan,
indexes.md §9.2) further ANDs into its
scan-row program, after the access predicate's own (statistics-refined) program, each top-level
conjunct of the index predicate — in predicate order, each estimated as a WHERE conjunct of the
same relation is: the structural rules above, refined by the table's column statistics where
[statistics.md §6](statistics.md) applies (so an un-analyzed table keeps the structural estimate,
and an analyzed one prices `WHERE hot` from `hot`'s TRUE MCV; conjuncts apply one at a time, never
paired as a range) — that reads no column of the key
elements the access predicate constrains (the equality
prefix and range element; for an interval set, its consumed members; for a GiST bound, its key
columns). A skipped conjunct usually
restates the access predicate's own range (an index `ON t (amt) WHERE amt > 0` bounded by
`amt > 50`). A `zero` or unique access program is unchanged. Output rows are unaffected.

### 7.1 Boolean composition

Top-level AND/OR nodes flatten in the predicate's order (a WHERE's, ON's, or HAVING's conjuncts are
already cost-ordered, [planner.md](planner.md) §3.0). Before ordinary AND folding, the estimator performs
the same deterministic contradiction and paired-range inventory the access detector uses.

- **AND:** begin with `N`; apply each remaining conjunct's exact fraction to the current row count,
  left to right with `scale_ceil`.
- **OR:** estimate every disjunct against the original `N`, add the parts in source order with
  saturation, and cap at `N`. This disjoint-union upper estimate deliberately has no overlap model.
  Column statistics refine individual disjuncts but retain this upper fold.
  `N = 0` yields zero.
- **NOT:** `N - estimate(predicate, N)`.

The formulas approximate SQL 3VL when NULL-distribution facts are absent; they never change SQL
evaluation. An exact NULL fraction makes supported column complements subtract from non-NULL rows
under statistics.md §6. Syntactically equivalent but
differently associated predicates may estimate differently because source-order ceiling is part of
the plan contract; the chosen plan still returns identical rows.

### 7.2 Other row-producing nodes

- A FROM-less `Result`: one virtual row before WHERE; the ordinary predicate may reduce it to zero.
- Literal `VALUES`: exact authored row count.
- A scalar function in FROM: one row per invocation, one `generated_row` plus the call expression.
- `generate_series` with plan-time literal bounds/step: exact checked cardinality; unnest uses the array length rule below. Other SRFs and
  non-literal bounds: `default_srf_rows`. For the numeric overload ([functions.md](functions.md)
  §10) the bounds and step are taken at the largest of their scales: when every unscaled integer
  fits `i64`, the integer rule applies to those unscaled values (`generate_series(1, 3, 0.5)` → 5);
  otherwise `default_srf_rows` (no big-decimal division at plan time).
- A host set-returning function or set definition ([extensibility.md](extensibility.md) §4.2.9): its
  declared `ROWS` (`default_srf_rows` unless declared), each row counting `generated_row` plus the
  function's declared cost as `operator_eval` work. A lone call that streams under a `LIMIT` (no
  join, aggregate, window, `ORDER BY` or `DISTINCT`) estimates only the rows the window pulls:
  `OFFSET + LIMIT`, raised through a `WHERE`'s selectivity to the input rows it needs as a streaming
  scan's cap is, and at most `ROWS`.
- Built-in catalog relations: the exact count of matching resident catalog entries in the visible
  database/attachment snapshot; they require no storage leaf reads.
- Derived table / scalar subquery / CTE body: its recursively estimated output.
- Materialized CTE reference: the body's rows; its scan work is counted separately (§8).
- A recursive CTE's self-reference estimates zero rows/work at that recursive edge;
  the visible seed/nonrecursive body still estimates normally. Iteration cardinality needs a later
  recursive-growth model rather than an implementation-dependent planning loop.
- CROSS JOIN: `sat_mul(left_rows, right_rows)`.
- INNER equality join without NDV facts: equality selectivity over the saturated product; multiple
  equality keys apply left to right. Other ON predicates use their structural fractions.
- For an unbound join step with analyzed column equality, use the filtered
  populations in §7.3. A bound inner has already applied its lookup restriction.
- A hash key covering every member of a base table's nonempty primary key proves at most
  one match per opposite row. Cap the estimated matches and logical matches by that opposite
  population before applying outer preservation. Apply both caps when both inputs qualify.
  Only a single base input can supply this proof, since a joined prefix may duplicate a key.
  A prefix of a composite key proves nothing. Key order and repeated key columns do not matter.
- LEFT/RIGHT outer join: at least the preserved side's rows. FULL JOIN: at least the larger input.
  Until cost-based outer reordering exists these are EXPLAIN estimates, never reorder permission.
- Aggregate without GROUP BY: exactly one row, including empty input.
- For each nonempty grouping set multiply the estimated bucket counts of its
  different columns, capped by input rows. A full primary key on a single base
  relation preserves every surviving row. For a single-set inner join, remove
  dependent columns of a fully grouped primary key from the cardinality product.
  Keep the complete slots for execution and key costs. Count each set separately,
  adding one row and no keyed state for each empty set, even on empty input.
- Each analyzed column contributes its current NDV plus one for observed NULLs.
  Keep these facts when some keys lack statistics. A boolean without statistics
  has two values plus a possible NULL. Use `default_distinct_values` for the
  first unknown key and `additional_key_buckets` for each further unknown
  (rounded square root of the default). This discounts the independence
  assumption for correlated keys. An integer remainder by a small positive
  literal divisor D has at most 2D buckets including NULL (signed residues).
  Use that bound when 2D fits the first unknown key budget. Other grouping
  expressions lack NDV facts except for the bounded text projection in §7.3
  and the conditional integer key in §7.4.
  Refine the product for skewed keys as described there.
- Plain DISTINCT over bare input columns uses the grouping rule. With a
  computed projection use the default product capped by input rows.
- DISTINCT ON with `K` dedup keys: the same group-count rule over the keys, capped by input rows.
  When every key is a bare input column of a non-grouped query, the statistics rule for simple
  DISTINCT applies to those columns (§11).
- Sort and Window preserve input row count.
- OFFSET `O`: `max(0, input_rows - O)`. LIMIT `L`: `min(input_rows, L)` after OFFSET. A non-literal
  LIMIT/OFFSET, if later admitted, uses the unchanged input estimate.
- UNION ALL: saturated sum. DISTINCT set operations: capped by the saturated sum and estimated with
  the DISTINCT rule over unified output columns. INTERSECT is at most the smaller side; EXCEPT at
  most the left side, with `opaque` selectivity until statistics give a stronger rule.

`sat_pow` multiplies left to right with `sat_mul`; zero keys are handled by each node's semantic rule,
not by the generic power.

### 7.3 Filtered joins and joint grouping estimates

At the start of an unbound join step let `M` be the larger estimated input
row count, before repetition, multiplication, ON selectivity or outer preservation.
For an equality of bare columns from different relations with NDV facts,
let D be the usual maximum NDV denominator. If the larger domain fits
both base populations (`D <= min(N_left, N_right)`), use `min(D, M)`
when M is positive. Otherwise retain D. This avoids a sudden change in
the estimate when M reaches the size of a much smaller table with a
different key domain. Use the same M for each equality
in the top-level AND of residual ON clauses at this step, including
N-way extensions. Retain the ordinary non-NULL fractions, key uniqueness
caps and outer preservation. Other predicate contexts keep the ordinary rule.
This estimates overlapping surviving domains when both inputs have shrunk,
including a join prefix restricted by prior steps. A full fact table
joined to a filtered dimension keeps its ordinary selectivity. Even two
small inputs may have independent or disjoint keys. This heuristic cannot
prove membership, remove a recheck or establish uniqueness.

For a three-argument text `substr` grouping expression over a bare analyzed
column, use known positive integer start and nonnegative integer length
within the statistics value byte limit. Project the persisted MCV values
and histogram bounds by Unicode character position and count distinct
projected strings using byte equality. Use the count, capped by current
non-NULL NDV, plus one for observed NULLs, if the MCVs cover the column or
a histogram exists. Require at least one non-NULL observation. For an
incomplete MCV list require two different source strings that project to
the same result, so repeated histogram bounds alone cannot qualify.
Only use ordinary uncollated text and
known integer literals after the usual estimator unwrapping. This is a
bounded estimate for projections with repeated values. It never evaluates
SQL functions or reads table rows during planning.

For a product with at least two different slots, partition the first two eligible bare
keys in key order into common and remaining values. A key qualifies with
current statistics, nonempty MCVs, at least one remaining bucket, and
positive scaled mass on both sides. Split only when all participating
keys belong to the same base relation (a substring with a known estimate
above counts as its source). Preserve the single-table full primary key rule first.
Start with all input rows in one partition. For each qualifying key
split every partition of R rows into `min(R, ceil(R × common_rows / N))`
and its complement. Common rows are the sum of the current MCV counts,
and N is the current table population. Multiply the corresponding
bucket products by MCV count and remaining bucket count, respectively.
Other keys multiply every partition by their ordinary bucket count.
Sum the smaller of rows and buckets in each partition. Use saturating
products throughout. There are at most four partitions. This keeps
rare combinations from borrowing rows from frequent ones while retaining
the unsplit estimate for uniform data. The approximation assumes independent
frequencies across columns and cannot recover an arbitrary joint distribution.

### 7.4 Conditional integer keys and correlated HAVING

Consider a single base table with one grouping set and a sole key of
the form `CASE WHEN v op C THEN K ELSE NULL END`. An implicit NULL
else qualifies. Use ordinary signed integer columns, a comparison with
an integer constant, and a different column `k` for K, either bare or
divided by a positive integer constant D. Use D = 1 for the bare column.
Require built-in operations and resolved integer literals. Keep the
ordinary estimates for other shapes. This rule estimates group counts
only. It never changes execution, removes a predicate or proves a bound.

1. For N input rows, estimate the number T taking the THEN arm by the
   ordinary statistics-aware comparison rule on N. Treat the columns as
   independent. Estimate A non-NULL results among T by scaling T by the
   current non-NULL fraction of k, rounding up. Without statistics use A = T.
   Zero input produces zero groups.
2. Estimate distinct non-NULL keys B, capped at A. For D = 1 a single-column
   primary key contributes A. With a current NDV, start with that count.
   For D > 1 project the bounded MCV values and histogram endpoints with
   signed truncation toward zero. When the MCVs cover the population, cap
   by the number of distinct projected values. Otherwise, if a histogram
   exists, cap by the inclusive span of the projected observations, including
   the MCVs. Use a wide temporary for the span and saturate. These bounds
   from a sample or retained statistics are estimates.
3. Without NDV or uniqueness information, the number of distinct keys
   could range from one to U for a nonempty arm. U is the smaller of A
   and the inclusive quotient span of the source layout's signed extrema.
   Use the midpoint rounded down, `ceil(U/2)`, or zero when A is zero.
   This scale-dependent fallback can overestimate repeated values or
   underestimate nearly unique ones. Prefer ANALYZE for skewed data.
4. Count B plus one NULL group if A < N. Use this pre-HAVING estimate
   for group state and HAVING evaluation. For a strict `v > 0` guard
   and a sole `HAVING sum(v) > 0`, each non-NULL key necessarily passes.
   The same holds with both comparisons reversed to `< 0`. Match the
   resolved aggregate slot, the same input column and an ordinary unfiltered,
   non-DISTINCT integer sum. Use B survivors plus one if A < T (selected
   rows with a NULL key might make the mixed NULL group pass). With no
   selected NULLs the NULL group contains only rejected rows and cannot
   pass. For every other HAVING apply its usual selectivity to the full
   group count. Sort and LIMIT use the resulting survivor count.

## 8. Estimating runtime units

The estimator counts only events in `schedule.toml`. A unit not reachable in a SELECT candidate is
zero. A value-dependent extra with no admitted statistic is also zero rather than a made-up private
weight; the owning base unit still counts the operation. Runtime metering remains authoritative.

### 8.1 Scans and access paths

- Full table/index scan `page_read` is the exact resident-skeleton node count.
- A literal contiguous bound may use the exact skeleton overlap count without leaf I/O (not
  implemented; a bound parameter would then read its value here, §6.1).
- Every other bound (today, every bound) applies the access predicate's same ordered selectivity
  program to `node_count`, then clamps a non-empty result to `[height, node_count]`; an empty row
  estimate is zero. This avoids a second rounded `estimated_rows / table_rows` division.
- A table point fetch after a secondary-index hit estimates `table_height` pages and one
  `index_fetch` per fetched row ([cost.md](cost.md) §3 "`index_fetch`"). The fetch count follows the
  candidate's fetched rows: its scan rows, capped by a streaming `OFFSET + LIMIT` prefix exactly as
  its `storage_row_read` is; an order-only B-tree walk fetches one row per hit unless covered.
- For a covered secondary B-tree read, retain index pages and storage
  reads and charge one `index_cover` per scanned entry in place of
  table pages and `index_fetch`. Apply the proof to the complete SELECT
  pipeline, both during trials and when reporting a selected plan.
  Extremum endpoints already prove coverage. Integer folds and ordinary
  single-interval gathers require the integer decoder in [indexes.md
  §5.1](indexes.md), including its complete touched-column mask. In a
  join, count decoded hits before any pushed predicate and scale by
  estimated reads across probes. Include streaming single intervals and unbounded
  ordered walks. Cap their decodes by the streaming prefix, keeping the
  index page block. Interval sets and mutation targets retain fetch costs.
  A raw access inventory without a consumer assumes ordinary fetches.
- An exact secondary-index COUNT(*) alone ([indexes.md §5.1](indexes.md)) fetches no
  table rows. Keep its estimated index pages and row count, and remove the
  table-height and `index_fetch` terms when comparing complete pipelines.
  The logical Filter estimate stays conservative. A widened endpoint still
  requires a residual check at execution.
- A PK candidate estimates one `index_fetch` per point descent it will make ([cost.md](cost.md) §3
  "`index_fetch`"), with no extra `page_read` (the descent's pages are its bound's pages). A table
  whose tree is one leaf (`table_height` below 2) estimates none, as it charges none. Otherwise: `1`
  for a whole-key equality bound that is not structurally impossible. For an interval set every one
  of whose sources is readable at plan time — each equality, comparison and array operand of its
  disjuncts, members and clips is a literal, a parameter read in its custom plan (§6.1), a folded
  membership subquery's values, or an `ARRAY[…]` of those — the count is exact: the set's canonical
  intervals are built exactly as execution builds them (de-duplicated, clipped, adjacent fixed-width
  points merged into ranges) and each whole-key point interval left is one descent, so
  `id IN (1, 2, 3)` estimates none. For any other single-column interval set, the count is the
  number of its estimator disjuncts (§7, an array expanded to its elements) that are non-empty and
  made only of equalities; for any other composite tuple set, the product of the member counts when
  the member walk below consumes every PK member as a point member, else `0`. Any other PK bound — a
  range, a composite prefix, a disjunct mixing an equality with a range comparison — estimates none.
  A streaming PK interval set under an `OFFSET + LIMIT` prefix caps this count at the capped
  `storage_row_read`, as it starts only the intervals the prefix needs.
- `storage_row_read` equals the candidate rows fetched from table storage, before residual filter.
- Overflow-chain `page_read` and `value_decompress` are zero until persisted size statistics exist;
  planning never scans leaves to discover them.
- GIN `gin_entry` defaults to the estimated candidate/posting rows (term facts refine it to the
  skip-scan's expected entry reads, [statistics.md §6.1](statistics.md)); GiST `gist_descent`, one per
  bound tested, is `min(table rows, estimated bound pages × default_gist_node_entries)`. Both retain
  ordinary table-fetch and residual costs outside the exact covering case below.
- **Covering GIN.** When pricing a complete single-table streaming SELECT
  candidate (§9.1) or reporting its selected plan, use the same structural
  proof as [gin.md §6](gin.md). Assume scalar bindings in those positions
  fit their integer context, including plain parameter casts. Execution
  still checks the actual values. For containment require a known
  positive operand length (§8.2). An empty array, SQL NULL or an
  unavailable whole-array parameter gets no discount. Leave term statistics and
  structural cardinality rules unchanged.
  Retain the entire estimated posting page and `gin_entry` counts. Charge
  one `storage_row_read` per key pulled and ordinary output work. Estimate
  zero table pages, `index_fetch`, and residual expression work, including
  traversal. Keep the Filter node with the Scan's row count. The proof
  requires the complete physical pipeline, so it cannot discount general
  base access, a mutation, or a join input.
- Interval sets sum disjoint interval page estimates in canonical interval order with saturation.
  A `key = ANY(A)` disjunct contributes one equality disjunct per estimator element of `A` (§7),
  each conjoined with the comparisons of the AND leaf the array sits in, so
  an interval set estimates exactly as the IN-list of its points; the OR fold over many elements is
  evaluated as a balanced tree (halves split at `len / 2`), which the OR rule's capped sum makes
  shape-independent.
  A composite-PK tuple set ([cost.md §3](cost.md)) first applies the execution's member walk to
  *estimated* counts: a member's count is its number of structurally non-empty estimator disjuncts
  (1 for a member with no set), and a later member with a count above 1 that would take the running
  product over `MAX_KEY_SET_PROBES` is dropped with every member after it. If any consumed member is
  structurally empty the estimate is `0`. Otherwise it is the AND, in key order, of each consumed
  member's estimate: an equality-only member is `equality`, a member with a set is its interval-set
  estimate clipped by its clip, and a final member with no set is its clip's range estimate — each
  refined by that member's column statistics exactly as a single-key bound is. If every PK member is
  consumed as a point member, §7.1's OR of `K` full-key equalities is then applied to that AND's
  rows, `K` the product of the point counts, so the estimate is `min(AND, K)`: never above the
  contiguous prefix bound the set narrows, nor above its probe count.
  A multi-column index tuple set applies the same walk and AND over the index's key columns, each
  member refined by its own column's statistics. The OR of `K` full-key equalities applies only to a
  `UNIQUE` index with every key column consumed as a point member; a non-unique index keeps the AND.
  A set that consumes only its leading column estimates as the leading-column interval set
  (`uniquePoints` only for a single-column `UNIQUE` index).
  A LIMIT-aware candidate estimates only intervals it expects to start, in execution order.

### 8.2 Expressions and size-dependent work

`operator_eval` counts each interior resolved expression node for each estimated invocation,
following [cost.md](cost.md)'s pre-order rule. The estimator does not predict which branch a row
takes, so it counts every node of a short-circuit form as evaluated — an `AND`/`OR` right operand,
every `CASE` arm, every `COALESCE` argument. The actual meter charges only the operands that run,
so this expression work is an upper bound; the left-to-right `AND`/`OR` short-circuit therefore
left every estimate (and so every plan choice) unchanged. An access predicate
still executes as residual and therefore retains its expression charges. Projection/order
expressions use the row count at their real pipeline stage; final projection is after LIMIT/OFFSET.

The following rules cover additional units:

- fixed structural calls such as `timezone` and `sequence_advance` count once per estimated
  invocation when the corresponding built-in runs;
- a call of a host function, host operator or registered host cast counts its function's declared
  cost in place of the call's one `operator_eval`, as the meter charges it
  ([extensibility.md](extensibility.md) §4.2); its arguments count as usual. A declared size-scaled
  cost (§4.2.4) is a size extra and, like a built-in's, counts zero without value-size facts; what a
  kernel charges through its context is not estimated;
- a quantified comparison (`x op ANY/ALL(A)`) counts one more `operator_eval` per element of `A`
  when the estimator knows the element count — an `ARRAY[...]` constructor's elements, or a
  plan-time-readable array's flattened elements (a NULL array has none) — matching the per-element
  charge of the membership walk ([cost.md](cost.md) §3); an array of unknown length (an unbound
  parameter, a column) adds none. A folded `IN` list counts one per value;
- `decimal_work`, `collate` (at a comparison or a sort key), `varlen_compare`, `sort_key`,
  `hash_key`, regex size extras, and `scalar_byte` (the output-constructing kernels of
  [cost.md](cost.md) §8) are zero without admitted value-size facts; constant operands may compute their exact structural work;
- constant regex compilation may count its exact compiled-program work; a parameter pattern uses
  no extra until statistics/model data define one;
- `hash_build`/`hash_probe` use exact encoded bytes for fixed-width keys (a constant-key-width layout
  class, `interval`'s 16 included — [layout-classes.md](layout-classes.md) §3) and
  `default_variable_key_bytes` for a variable-width or unknown key, never less than the runtime
  minimum of one per inspected key. Apply the four-byte block rule in [cost.md](cost.md)
  §3 to each estimated component before multiplying by rows. For verification add the
  four-byte frames to the original byte widths, round the whole key once and multiply by
  estimated join candidates;
- `aggregate_accumulate` is `input_rows × aggregate_count`. An exact secondary
  COUNT(*) without other aggregates bills visits and folds per 32 entries
  rounded up. Keep logical row counts intact. All [exact index aggregates](indexes.md)
  omit residual filter work. Folds over an integer column retain the
  per-entry visit and aggregate charges, plus either a covered decode
  or the logical table fetch.
- `state_entry` counts estimated keyed groups before HAVING, estimated
  distinct output before slicing, and estimated non-NULL distinct arguments
  per DISTINCT aggregate. A grouped DISTINCT uses the joint grouping and
  argument keys, capped by input rows per set. An unknown argument uses the
  default cardinality per estimated group.
- `order_work` counts SELECT ordering inputs at the [execution rate](cost.md#calibration-after-native-profiling).
  See [§11.1](#111-payload-and-array-estimates) for blocking SELECT key and traversal work.
- `cte_scan_row` is materialized rows per reference;
- `generated_row` is the SRF cardinality (a declared cardinality for a host set-returning function
  waits for host set-returning functions, [builtin-registration.md §3.3 item 5](builtin-registration.md));
- `window_result` is output rows per window function; a host window function
  ([extensibility.md](extensibility.md) §4.2.10) adds its declared cost per output row as
  `operator_eval`, as a host call's cost is counted. The current model has no
  partition-size/distribution statistic for `window_frame_step`, so that size-dependent extra is
  zero (a host window function's argument reads included);
- `constraint_check` and `value_compress` are zero in current SELECT selection.

Join candidates count their different repetition shapes explicitly:

- the current materializing nested loop scans each base input once, evaluates its ON expression for
  every candidate pair, charges one `nested_pair` per visited pair even without ON, and emits
  the §7.2 join-row estimate. Count the saturated product, scaled for an ordered prefix.
  For a lateral inner, count the repeated inner rows once. Hash and index probes have their
  own charges and never add this unit. Unmatched outer rows add no pair.
- an index nested loop multiplies the inner access candidate's structural reads, access-method
  units, fetched rows, and residual/ON invocations by outer rows, in outer-row order; and
- a hash join scans each input once, charges `hash_build` for build rows/bytes and `hash_probe` for
  probe rows/bytes, then reapplies and charges the full ON expression for estimated
  bucket-verification candidates. Use §7.2's capped match estimate before adding unmatched LEFT
  rows. A null-extended row costs a probe but requires no matched entry check. For an ordered
  prefix, scale the matches by the same visited outer fraction as the delivered rows.

For an eligible ordered join top-N, let `T = OFFSET + LIMIT`, let `J` be the estimated post-ON,
post-residual-WHERE rows before the window (pushed filters already shaped the inputs, §8.3), and let `L` be the rows in the physical left subtree presented
to the final join step. When `T > 0` and `J > T`, the estimated number of left rows whose final join
runs are started is `min(L, ceil(T * L / J))`; `J = 0` conservatively starts all `L`, and `T = 0`
starts none. The multiply/divide uses quotient/remainder saturation, never float arithmetic. This
is the current row-count-only uniform-fanout model; column statistics leave it unchanged because
per-join fanout correlation is not a collected fact. It discounts only final-step work the executor
actually skips: nested-loop
candidate/ON visits, hash probes and bucket verification, or repeated INL inner scans. The selected
left subtree and ordinary base scans remain complete, as does a final hash build,
except for the two-table ordered PK point-probe path ([cost.md](cost.md) §3).
That path charges the unrestricted driver scan's structure up front and estimates
one driver row read per started probe. Keep its full logical population.

An uncorrelated scalar, EXISTS, or IN subquery contributes its subplan once. Except for the
existence joins below, a correlated subquery
contributes its subplan and owning predicate work once per estimated invoking outer row, using
saturated multiplication. EXISTS reduces its child pull to at most one row when the physical plan
can short-circuit; IN uses the materialized subquery rows and the current source-order membership
evaluation contract. CTE bodies/references follow the same once-versus-per-reference distinction.

#### Existence join estimates

For [existence joins](planner.md#332-existence-joins), start with the
ordinary unbounded inner scan estimate without output or predicate.
For N rows read, add N times the local residual's operator count and
the estimated number of passing rows times the sum of ordinary hash
build blocks for the inner columns.
Use each inner column's ordinary estimated hash width for both build
and probe. Add one such sum of hash probe blocks per invocation.
If the residual has statistical support (below), estimate passing rows
with its ordinary relation-aware selectivity on N. Otherwise budget
all N. The scan and filter still visit every inner row.
The exact-key set needs no candidate recheck. When an additional
correlated comparison requires candidate rows, estimate one candidate
per probe as a first-match approximation. Add the candidate predicate's
operator count and hash probe blocks for the framed key (sum all
estimated component widths plus four bytes per component, then round
once) per invocation. Apply this both for ranking and reporting. Index
probes use the existing residual estimate on all non-key terms. The EXISTS node and any
NOT stay in the enclosing filter. At selection use the outer scan's
estimated rows read. In the selected plan use the existing expression
invocation count and charge the build once when it is positive. Keep
existing selectivity. Attribute all these units to the Filter, like
other hidden expression work.

For [indexed existence joins](planner.md#333-indexed-existence-joins)
estimate the work of a **first qualifying match**. Apply the same
prefix model as a filtered LIMIT 1 (§8.3) inside each invocation.

1. Let N be the selected driver scan's estimated entries per equality
   probe. The access estimate already includes the correlation. An
   index-only probe visits `min(N, 1)` entries.
2. For a joined target estimate the PK probes P among N entries by
   scaling N by the source column's non-NULL fraction when available.
   Estimate hits H as P, capped at `ceil(P × target_rows / source_ndv)`
   when the source NDV is positive and target size known. A known empty
   target gives zero hits. With no join use H = N. As elsewhere take
   exact products before ceiling division and saturate the result.
3. Apply the ordinary statistics-aware predicate selectivity of the
   remaining local WHERE to H to obtain S. Use the inner SELECT's
   column offsets for both tables. There is no further equality factor
   for ON or the outer key. Without statistics retain §7's structural
   fallbacks. Assume random order within a prefix. Visit
   `V = min(N, ceil((N + 1) / (S + 1)))` entries, saturating both
   additions. Zero survivors require the full prefix, including the
   empty case. For a join scale P and H by V/N, rounding each up
   (both zero when N is zero). The position of a qualifying value
   within a prefix is unknown even with accurate marginal statistics.
4. Price one index height in pages per invocation and one storage read
   per visited entry. For every non-covering entry add one table-height
   descent, one index fetch and one storage read. Add the target height
   in pages and an index fetch if its height exceeds one per reached
   PK probe, and a storage read and ON work per target hit. Count the
   residual operators on hits only, or on V entries for a single table.
   Multiply by the enclosing invocation count using saturated arithmetic.
   Keep EXISTS, NOT, output selectivity and Filter attribution as above.

When comparing repeated indexed probes with a hash build, use the
indexed estimate in place of the ordinary inner plan for index-only
probes and statistically supported residuals. A single-table residual
has support when each top-level AND term has a direct statistics leaf
estimate (§7, before fallback). Use the ordinary conjunction rules
including paired ranges to estimate the whole residual. If support
is missing, keep the ordinary inner cost in this comparison. The
structural defaults cannot distinguish a common value at the start
of every prefix from a rare value at the end, where abandoning the
hash build could mean fetching every candidate. The selected indexed
path still reports the first-match estimate described above.

For ranking alone, floor the number of index fetches at one per
invocation in this comparison. Even a key-only miss searches a B-tree for every
outer row. The [existence diagnostic](benchmarks.md#join-and-reuse-diagnostics)
measured similar times for a 256-probe key-only walk and a 482-row
hash build in Go and Rust despite a sixfold difference in charged work.
As with §10.1's repeated probes, keep this adjustment out of the
reported charge estimate and the runtime meter.

### 8.3 Per-node and statement totals

For EXPLAIN, a node's `est_rows` is the rows it emits to its rendered parent. Its `est_cost` is the
saturated cumulative cost of the rendered subtree through that node. A SELECT's outermost rendered
node additionally owns the top-level projection and final `row_produced` units because the v1 plan
tree has no separate Project node. A lone Scan/Result is outermost when no wrapper exists.

LIMIT/ordered-stream short-circuit is a physical-plan property: eligible single-relation scans and
backward-safe window top-N plans reduce their child scan to the rows/pages expected to be pulled,
not an eagerly estimated full input sliced only at the Limit node. With `T = OFFSET + LIMIT`, an
unfiltered stream pulls `T` rows. A filtered one pulls `min(N, ceil(T * (N + 1) / (S + 1)))`, where
`N` is the rows its access path delivers and `S` its survivors: the WHERE applied once to the logical
population and capped by `N`, exactly as the Filter node's rows are. That is the expected position of
the `T`-th of `S` survivors placed at random among `N` rows; `S < T` pulls all `N`, and the
multiply/divide is exact (each `+ 1` saturating). Survivors are a count over the whole input, not a
fraction re-applied to a prefix: a selectivity whose estimate does not scale with its input — a
unique-key equality's one row — would otherwise claim the first rows read all survive. The model
departs from PostgreSQL's LIMIT fraction `T / S` of a path's cost and from §8.2's join prefix
`T * L / J` only for a few survivors: PostgreSQL clamps a row estimate to at least one, so a
`LIMIT 1` over one estimated survivor prices the whole scan, while the order statistic prices half of
it, which keeps a PK-ordered `LIMIT 1` scan ahead of an index whose survivors the default
selectivity undercounts (`query/index_scan.test`). An unbounded secondary-index
order prices the expected index prefix plus table point fetches. Bound index/GiST/GIN paths retain
their conservative structural descent and reduce admitted table fetches.
For a covering GIN scan every key qualifies. Cap the pulled keys directly
at `OFFSET + LIMIT` (zero when LIMIT is zero) while retaining the entire
posting gather, even for a zero-row prefix. A join-PK-ordered
stream applies §8.2's deterministic final-step prefix model while retaining its complete left
subtree, base materialization, and hash-build work. Consequently estimates are computed over a
complete candidate pipeline rather than by blindly adding immutable logical-node estimates.

#### Ordered existence filters

For a streaming LIMIT over a full, single-table scan ordered by its
single signed-integer primary key, use key positions when the following
evidence is available. Exclude DISTINCT, grouping, aggregation and windows.
This refines the selected pipeline's estimates only. The scan has no
other restriction from which to derive an alternative bound.

* Require a fresh, whole-population ANALYZE of the outer key. If its
  most-common-values (MCV) list contains every key, rank the sorted keys
  directly. Otherwise require the histogram endpoints to span exactly
  the current row count in consecutive integer values. The primary key
  is unique and non-NULL, so the one-based position is key minus minimum
  plus one. Use overflow-safe comparisons and ignore out-of-domain keys.
  Reverse ranks for descending scans.
* Require the whole WHERE to be a conjunction of at most 64 selected
  [indexed existence joins](#existence-join-estimates) on that key.
  Each driver correlation column needs a fresh complete MCV list,
  covering every non-NULL row of the table. A key-only predicate can
  be positive or negative. For a probe with a residual or a joined
  target, admit only positive EXISTS. Apply the first-match model's
  PK coverage and residual selectivity to the **smallest** non-NULL
  frequency instead of the average prefix. Require more than one
  estimated survivor even there before treating all listed keys as
  likely matches. This avoids inferring coverage from a single rounded-up
  survivor. Empty lists give no matches. Within-key correlations are
  unknown. Use these predictions only for estimates, never for pruning.
* If any condition fails, retain the ordinary filtered LIMIT model.
  Otherwise intersect positive ranks and exclude negative ranks in
  conjunct evaluation order. Gaps require no enumeration. Charge a
  search for each reached predicate and the remaining per-invocation
  index work only for a listed key. A rejected row skips later probes.
  Charge one outer operator evaluation for each reached EXISTS and
  one more for its NOT, if present. Retain the ordinary estimate of
  one evaluation per AND node per scan input.
* Pull through the rank of survivor `OFFSET + LIMIT` (saturated), or
  the entire input if there are too few. With LIMIT zero pull nothing.
  The Filter's physical rows are the survivors in that prefix and its
  logical count is the whole intersection. Apply OFFSET and LIMIT once
  to the physical output as usual. Keep the computation bounded by the
  statistics lists, independent of key distance or table size.

#### Other streaming and attribution rules

For an ordered scan feeding `DISTINCT ON`, take the estimated rows surviving the filter
`S` before capping the scan and the §7 group count `G` on those rows. For a positive
limit the requested group count `T` is the saturated sum of offset and limit. A zero
limit needs zero rows. When `T > G`, price the full scan. Otherwise, assuming uniform
runs, the first row of run `T` needs `1 + ceil((T - 1) × S / G)` survivors. Apply the
filtered prefix calculation above to that target. The Distinct node delivers
`min(T, G)` groups. With a blocking sort or no limit, estimate the full input.

A [host GiST nearest scan](gist.md#62-host-distance-ordering-knn) uses the streaming
prefix for its point fetch count. For each estimated candidate, add one `index_fetch`
and the ordinary distance-expression estimate on Scan. Use the capped table page
estimate as a proxy for locality. We lack statistics for the distance lower bounds
and for the possible extra pass over NULLs. This rule prices the chosen path for
EXPLAIN and adds no Sort node.

The following attribution rules close the remaining current-plan shapes:

- except for [ordered existence filters](#ordered-existence-filters), a residual `Filter` applies
  the complete predicate once to the logical input population, caps the
  result by rows physically delivered by its child, and adds expression work for the child rows. In
  a join with a stage-2 pushdown ([planner.md](planner.md) §3.2) the Filter's predicate is the
  residual only (no Filter node when it is empty);
- a scan-pushed filter `F` ([planner.md](planner.md) §3.2–§3.3, WHERE and ON conjuncts alike)
  belongs to its relation's node. On a base relation's Scan, with the selected access path's scan
  rows `S` and logical rows `N`, the Scan adds `nodes(F) × S` `operator_eval`, its logical rows become
  the statistics-aware selectivity of `F` applied to `N`, and its delivered rows become
  `min(that, S)` — except an index-nested-loop inner, whose per-call `S` is bounded by the join key
  rather than by `F`, so its delivered rows are `F`'s selectivity applied to `S`. For analyzed
  equality probes §10.1 replaces that per-call rounding with one estimate over all calls.
  On a derived table, CTE reference, SRF, or catalog
  relation with produced rows `P` and logical rows `N`, the node adds `nodes(F) × P` `operator_eval`
  and its logical and delivered rows become `F`'s selectivity applied to `N`, capped by `P`. A
  conjunct moved into a derived body is simply part of the body's own WHERE, estimated there (below a
  grouped body's grouping or a window, and in each SELECT of a set operation);
- the access path estimate of a base relation reads the **access predicate**: the complete WHERE
  plus every ON conjunct scan-pushed to a relation, so a pushed ON conjunct can bound, and shape the
  candidate estimate of, its relation exactly like a WHERE conjunct;
- a join's ON selectivity, `operator_eval`, and subquery work use its **residual ON** (the complete
  ON when nothing moved; no ON work when everything moved);
- a WHERE contradiction ([planner.md](planner.md) §3.1) estimates every relation subtree — base
  scans, SRFs, CTE references, derived bodies — at zero rows, zero logical rows, and zero units, and a
  FROM-less `Result` at zero rows; the pipeline above estimates normally over that empty input. An
  UPDATE/DELETE contradiction estimates its target scan the same way, so its Filter adds only its
  uncorrelated subqueries. **Pin (artifact).** Candidate selection (§9) compares these zeroed
  estimates too, so every access and join candidate ties at zero cost and §9's structural order
  alone picks the rendered plan: the first source orientation, the lowest-rank access per relation,
  and index nested loop before hash before nested loop (`a JOIN b ON a.k = b.k WHERE b.w = 1 AND
  b.w = 2` renders an index nested loop when `b.k` is indexed and a hash join otherwise). The plan
  is never executed, so the choice only shapes EXPLAIN; selecting it as though the contradiction were
  absent would be the less accidental behavior;
- a nested-loop join adds both input scans once and ON work over its saturated candidate pairs; an
  index-nested-loop repeats the selected inner access work by outer rows; a hash join adds its fixed
  build/probe work and ON recheck work over estimated bucket candidates;
- `Aggregate`, `Window`, `Distinct`, `Sort`, and `Limit` transform rows in executor pipeline order
  (a `DISTINCT ON` `Distinct` follows its `Sort`);
  unmetered bookkeeping adds no private unit. Projection work uses its real invocation population
  (`Distinct` projects before dedup; an ordinary projection, including a `DISTINCT ON` query's,
  is after the final window), while
  `row_produced` uses final emitted rows;
- a set-operation node owns the saturated sum of operand unit vectors. Its combine, trailing sort,
  and trailing limit are unmetered even when they change `est_rows`;
- a derived-table `Subquery` owns its recursively estimated body. Literal `Values` owns exact rows
  plus expression work; an SRF owns argument work plus `generated_row`; and a FROM-less `Result`
  starts from one virtual row and owns no scan work;
- a materialized CTE body contributes once and each reference adds `cte_scan_row`; an inlined body
  contributes at each reference — a reference that planned the body itself ([planner.md](planner.md)
  §3.4) owns that body's estimate, exactly as a derived-table `Subquery` does, and its definition
  subtree is not displayed; an unreferenced read-only body contributes zero. Definition
  subtrees remain intrinsically estimated for display, but a `WITH` root sums semantic execution
  contributions rather than blindly summing those metadata edges; and
- subqueries inside expressions contribute once when uncorrelated and once per estimated invoking
  row when correlated, except for [existence joins](#existence-join-estimates).
  Unknown value-size extras remain zero under §8.2's existing fallback.

### 8.4 DML estimates

The estimator covers every node in the DML shapes plain EXPLAIN currently renders, while the fixed
DML access-path policy remains authoritative:

- `INSERT ... VALUES` starts with the exact authored candidate count; `INSERT ... SELECT` owns its
  rendered source-query estimate;
- `UPDATE`/`DELETE` own the selected (§9.3) mutation scan plus residual-filter estimate, including
  a filter expression's scalar subplans; and
- a DML root adds one `row_write` per estimated affected row. Its `est_rows` is affected rows. `ON CONFLICT DO NOTHING` / `DO UPDATE` keeps the source
  candidate count until conflict-frequency statistics exist.

Mutation-only work with no current rendered node — VALUES/default/assignment/check/`RETURNING`
expressions, uniqueness probes, compression and page rewrites — uses the initial zero fallback.
That is an explicit precision boundary, not an assertion that execution performs no such work; the
runtime meter remains authoritative. A later DML-estimator slice may add those units without changing
§9.3's access choice or root cardinality: they are per affected row, and affected rows are estimated
once independently of the access candidate, so they add the same amount to every candidate.

## 9. Candidate total order

Candidate comparison never stops at numeric cost. The total order is:

1. lower saturated `est_cost`;
2. lexicographically smaller physical relation sequence by original FROM ordinal;
3. per relation, the access-path rank from `estimator.toml`;
4. within an index-bearing path, the exact index name by raw UTF-8 bytes;
5. per join step, the join-algorithm rank from `estimator.toml`; and
6. remaining physical booleans/ordinals in the fixed field order specified where that candidate is
   introduced.

`est_rows` is not a separate tie-break: scheduled downstream row work should already affect cost;
where the schedule deliberately ignores it, the structural order wins. The initial ranks preserve
today's choices on exact ties:

```
access: PK < B-tree < GiST < GIN < PK interval < index interval < full
join:   index nested loop < hash < nested loop
```

A future access method or join algorithm is ineligible for cost selection until this data and the
candidate's final field order are extended, verified, and implemented in all cores.

### 9.1 Single-relation selector

The single-relation rule applies to a SELECT plan containing exactly one base relation and no join.
The rule applies recursively to a qualifying single-relation subquery, but not to SRF, CTE, or
derived-table relation nodes, which have no base-store candidate inventory. A multi-relation SELECT
feeds the same candidate inventories into §9.2/§10 so access paths are priced together with join
orientation and algorithm; independently replacing one join input from a base-only estimate would
not minimize the whole join plan.

The candidate set contains every legal access path: PK, every ordered B-tree bound (and every full
partial-index scan, [indexes.md](indexes.md) §9.2 — a B-tree candidate under its index's name, for a
partial index with no ordinary bound), every GiST bound, every GIN bound, PK interval set, every
ordered-index interval set, and full scan. A multi-relation inventory never holds a full
partial-index scan.

For a single-table SELECT, discard a redundant GIN alternative when the
entire filter is a built-in array containment predicate `col @> Q`
(including the commutator) and Q is a known empty array. A lone GIN
bound would load the full table through its fallback. Prefer the direct
table scan whenever that alternative is allowed, including wildcard plan
requests. An explicit GIN request can still exercise the fallback. Check a
folded array, flat constructor or whole-array binding, distinguishing
SQL NULL from a zero-length array. Other conjuncts, host classes, combined
bounds, joins and mutations retain their ordinary candidate sets.

The selector compares **complete single-relation physical pipelines**, not isolated base scans.
Each access candidate is composed with the ordering property it naturally provides.

- A table-storage-order path uses an eligible PK `ORDER BY` direction.
- A B-tree bound or ordered-index interval set uses an eligible exact same-index `ORDER BY`.
  A single bound fixing every index element by equality also supplies
  [forward PK order](indexes.md#equality-prefixes-and-extrema).
  Price that bound with its ordinary covered or fetched reads, no Sort, and the usual streaming LIMIT rule.
- An incompatible order retains a blocking Sort at its scheduled cost.

For `ORDER BY ... LIMIT`, every eligible secondary B-tree order that has no same-index access bound
adds one **order-only B-tree** candidate. It walks that index and decodes or fetches rows while
retaining the complete WHERE residual. When the same index already supplies a legal bound, its one
candidate composes the bound and order rather than duplicating the identity. Multiple matching
ordering indexes are all inventoried and sorted by name byte order; catalog order never chooses one.
The existing exact-order, forward `ASC NULLS LAST`, and fixed-width-PK gates remain unchanged; a
partial index is an ordering index only when the WHERE implies its predicate (indexes.md §9.3). The
single-relation inventory also holds a full partial-index scan for every partial index whose
predicate the WHERE implies but whose keys it does not bound (indexes.md §9.2); it composes with
that index's order like any bound.

For every pipeline, the estimator applies the selected access work, residual, projection and other
nodes at their real stages, then applies any ordering/streaming `OFFSET + LIMIT` prefix. This makes a
plain `LIMIT` as well as an `ORDER BY ... LIMIT` capable of changing the winner when it changes
scheduled page, row, access-method, or expression work. Price a blocking SELECT sort by its estimated input and the same
`order_work` multipliers as execution, regardless of comparison algorithm. The winner is the lowest cumulative `est_cost`
after those effects, followed by §9's access-kind/name tie order. A natural-order form is canonical for its
access identity, so an otherwise-identical blocking-sort duplicate is not inventoried.

**Sharing estimates within a search.** For a single base relation, the
inventory and the pipeline trials can share the access work of the same
unchanged bound and the selectivity of the same complete WHERE under the
same resolution, statistics and binding. Keep these facts local to this
invocation. A probe, a custom binding, a subquery, and a later profile
each make their own observations (§6.1). Reuse must preserve the proof
of which parameters affected the plan.

- Associate access work by the original candidate, even after sorting.
  Start each trial with its own copy of the scan units and the base
  population. Remove residual evaluation and output charges from that
  copy. Price changed bounds separately and retain the ordinary
  adjustments for order-only scans, covering paths and contradictions.
  Rebuilding an exact index fold from the same WHERE and index preserves
  the access pages and rows. Save the original access pages before
  saturating any sum with table pages. Apply the consumer's decode,
  fetch or count-block rules to that copy and omit the proven
  predicate's evaluation at Filter.
- Share the unmodified predicate selectivity only where the same
  relation-aware rule applies. The inventory can force its output to
  zero when any access proves emptiness. That override belongs to the
  inventory alone. Neither that output nor one candidate's delivered
  rows can stand in for the predicate. Apply the selectivity afresh to
  the appropriate population at each stage, with the existing rounding,
  streaming prefix and logical versus delivered row rules.

The resulting rule is deterministic:

1. build and estimate the complete access-path inventory;
2. compose each access path with its one canonical natural-order property;
3. add any missing eligible order-only B-tree identities;
4. estimate every complete pipeline through its final LIMIT/OFFSET; and
5. choose minimum cumulative cost. On an exact cost tie a **provably empty** candidate wins over
   one that is not — its access predicate's structural selectivity is zero (a contradiction, a NULL
   or out-of-range equality), or it is a PK interval set whose readable sources (§8.1) build no
   interval — since it reads nothing at run time while a range estimated at zero rows still
   descends. Otherwise the first candidate wins, because the candidate list is already in §9 order.

UPDATE and DELETE use §9.3.

### 9.2 Two-relation selector

For two non-lateral base relations joined by INNER or CROSS, compare both orientations.
For a staged index nested loop with a LEFT edge or a non-base driver, compare algorithms in
authored order only. The driver may be an SRF, a CTE, or a derived query including VALUES and
set operations. It has one ordinary path, its planned producer. A CTE reference uses the body
row estimate during selection before materialization modes are fixed. Compute it at most
once per binding. An unresolved enclosing binding contributes only its rows. Local nested
bindings with known modes include their production and scan work. EXPLAIN accounts for
the final modes. A recursive self-reference and a DML body have no population estimate,
while later references to a recursive binding use the seed. Other barriers retain the staged policy. Attachments remain
eligible base relations, but their existing inventory may contain only the full path.

The reversible search stores `relation_order = [outer_source_ordinal, inner_source_ordinal]`.
Fixed joins retain the authored-order executor and LEFT null extension. Resolved
column slots and every expression remain in logical source order. Execution places each local base
row into its original global slot interval before evaluating ON, WHERE, ORDER BY, or projection, so
reordering changes neither name resolution nor row shape.

For each legal source-ordinal orientation, inventory in §9 order:

1. every legal ordinary access candidate for the outer relation;
2. every legal ordinary access candidate for the inner relation;
3. materializing nested loop for each outer/inner access pair;
4. deterministic hash join for the same pair when the ON holds a same-type bare-column equijoin
   key and every ON conjunct passes the safe-conjunct gate (planner.md §3.5); and
5. every legal INL inner access whose bare sibling source belongs to the chosen physical outer.

The [equality rewrite](planner.md#331-equality-edges-from-where) supplies
eligible WHERE keys as ON predicates before this search and §10. For hash,
the physical inner is the build input and the physical outer is the probe input; the selected key
records those roles explicitly. For INL, constants on the same key may tighten the bound, but a sibling column is legal
only when its owning relation is already on the physical left. The rewritten
predicates remain authoritative even when used as keys.

Each candidate then recomputes join-order sort elision against its physical outer. The established
gate remains exact: two base relations, INNER/CROSS, forward outer-PK ORDER BY with no trailing key,
LIMIT, storage-order outer access, and a storage-key-ordered INL inner if present. An eligible
candidate applies §8.2's top-N prefix model; all others retain the blocking Sort, whose bookkeeping
has no private estimator weight.

Candidates are structurally sorted before estimation by physical relation sequence, outer access,
inner access, and join-algorithm rank. The minimum complete-pipeline cost wins; retaining the first
candidate on an exact cost tie therefore implements §9 without map iteration. The selected plan's
physical visit order also defines deterministic error visitation and cost-ceiling abort order.
The costed selector deliberately does not preserve FROM-order precedence between multiple possible
runtime errors; portable error corpus cases use a single offending evaluation unless a selected plan
is itself the behavior under test.

### 9.3 Mutation target selector

An `UPDATE` or `DELETE` target is one base relation with no join, ordering, or LIMIT. Its selector
is the single-relation rule without composition:

1. inventory every legal access path for the target over the complete resolved WHERE: PK, every
   ordered B-tree (including a full partial-index scan, [indexes.md](indexes.md) §9.2), every GiST,
   every GIN, PK interval set, every ordered-index interval set, and full scan (a host-attached
   target has only full scan);
2. estimate each with §8.1's base-candidate rule and no `row_produced` — the selected Scan's access
   work plus the complete WHERE evaluated once per scan row — against the visible snapshot the
   mutation scan reads (under a writable-CTE read pin, the pre-statement state); and
3. choose the minimum cost; on an exact tie a provably empty candidate (§9.1) wins, else the first
   candidate, because the inventory is already in §9 order.

The former fixed precedence — PK before any B-tree, GIN before GiST, a clipped interval set over
its contiguous bound — no longer applies to mutations; it survives only for SELECT's staged
barrier inputs.

Only target-scan work enters the comparison. Assignment, CHECK, uniqueness/foreign-key work,
`RETURNING`, and the phase-two writes run once per affected row, and the affected-row estimate is the
complete WHERE's selectivity against `N` regardless of path (§7), so that work adds the same amount
to every candidate and could not change the winner.

Execution marks the WHERE's globally-uncorrelated subqueries before it chooses the access path
([cost.md](cost.md) "Subqueries"), and DML EXPLAIN runs the same marking pass without running any
subquery, so both inventory the same candidates over the same filter: an unrun subquery is a
constant GIN / GiST operand, estimates as an unknown value, and adds its body's estimate once
(`subquery/index_operand_first_use.test`). The one difference left is a key-bound `IN` / `= ANY`
source: execution has already run it and reads its values as the value list, while EXPLAIN never
executes a subquery and reads it as an array of unknown values. A filter with such a source can
still select differently. A bound parameter is a literal in both (§6.1).

**Visitation and error order.** The selected path's natural emission order is the phase-one
visitation order: table storage-key order for full, PK, PK interval, GIN, and GiST paths, and the
named index's key order for an ordered B-tree or ordered-index interval set. That order decides
which matching row's WHERE, assignment, or CHECK error the statement reports when several rows would
fail, the row at which a cost ceiling aborts, and the order of per-row volatile assignments such as
`nextval`. This is the SELECT rule of §9.2: the selected plan defines visitation, and the plan is
itself part of the contract. Phase two is unchanged; it validates and writes the complete phase-one
batch. Results that do not depend on visitation — the affected rows and the end state of a
successful statement — never depend on the choice, because every path rechecks the complete WHERE.
`dml/cost_plan_mutation.test` pins a plan flip, both error orders, and `nextval` assignment order.

### 9.4 MERGE and joined UPDATE / DELETE

A joined `UPDATE … FROM` / `DELETE … USING` ([grammar.md](grammar.md) §64) is estimated as its `MERGE`.

A `MERGE` ([merge.md](merge.md) §3) plans one target probe with the §9.3 selector, over its join
condition with each source column a correlated outer reference (a constant per source row, read as a
key source exactly like an index-nested-loop inner's outer column, §9.2). Only a bare source column
is a key source; an expression over the source row is residual. The selector runs once per
statement; every source row reuses the selected path.

The estimate (EXPLAIN, explain.md §4) composes, with `S` the source plan's estimate and `Rs = S.rows`:

1. the probe: the §9.3 estimate of the selected scan with the complete join condition as its WHERE
   (access work plus the condition evaluated once per scan row), `P`, repeated `Rs` times — every
   unit, `rows`, and `logical_rows` multiplied by `Rs`, saturating; the probe `Scan` node shows the
   repeated scan alone;
2. the matching loop (`Nested Loop`): `S` plus the repeated `P`, delivering the repeated `P`'s rows
   (`logical_rows` alike);
3. with a NOT MATCHED BY SOURCE clause, the full target scan `F` (§9.3 with no WHERE); and
4. the `Merge` root: the loop's units plus `F`'s, with `rows` and `logical_rows` equal to
   `Rs + F.rows` (`Rs` without `F`) — one action per source row and per scanned target row.

When the probe's selected path is a full scan and the join condition yields hash keys (merge.md
§3), the **hash** loop is estimated too: `S` plus the full scan `F` (`P`'s scan leaf, once), with
`hash_build = F.rows × B`, `hash_probe = Rs × B + M × blocks(4K + W)`, and `operator_eval = O × M`, where
`K` is the key count, `B` the sum of `blocks(width)` per component, `W` the sum of the original widths — each its target column's fixed encoded width,
else that column's analyzed average width, else `DEFAULT_VARIABLE_KEY_BYTES` — `M` the repeated
`P`'s rows (the estimated matched pairs), and `O` the join condition's operator nodes; it delivers
`M` rows. The hash form is chosen iff its cost is strictly below the nested loop's, both computed
with no CTE context (a CTE reference estimates as it would outside the statement), so EXPLAIN and
execution choose identically; EXPLAIN then shows the chosen loop's estimate, computed with the
statement's CTE context.

WHEN conditions, actions, `RETURNING`, and phase two are not estimated, as for §9.3's per-row work.

## 10. Join search and its deterministic bound

Only left-deep orders are in Path B. INNER/CROSS relations form reorderable islands; outer joins,
LATERAL, correlation, and other dependency-bearing nodes are barriers. The two-relation orientation
rule is the smallest instance of the N-way island search.

### 10.1 Islands and predicate ownership

An eligible input is a non-lateral base table. SRFs, CTE scans, derived tables, correlated inputs,
and every outer-join edge are hard fences. No relation or compound subtree moves across a fence.
In the resolver's authored left-deep chain, the all-base INNER/CROSS prefix is the first island. After
a fence, the fixed left prefix and the relation introduced by the fence remain in source order; a
following run of two or more base relations introduced by INNER/CROSS edges is a new reorderable
island appended to that fixed prefix. This is deliberately narrower than treating an outer-join
subtree as an atomic input that may move through a higher INNER join.

At a fixed step that has a staged index nested loop, compare that exact probe (including
its joint ON and WHERE proof) with ordinary accesses using nested loop and any legal hash
join. Keep the prefix, appended relation and authored edge fixed. Choose the lowest cumulative
prefix cost with §9's structural tie order before continuing the search. This adds no subsets
and applies even when there is no movable island.

Each authored `ON` expression remains one intact eager expression tree. Its dependency set is the
union of:

- the original right-side/source-owner relation of that join; and
- every local base relation referenced by the expression, wherever the reference sits: in a nested
  subquery's outer references, an array subscript or any other operand. This is the touched set
  (cost.md §3) taken by relation. An uncorrelated subquery adds nothing.

Within an island, evaluate that complete tree at the earliest physical join step whose joined subset
contains the dependency set. If several trees become ready at one step, evaluate them by authored
join ordinal. A tree whose dependency set is the driver alone is complete before any join step, so the
first step evaluates it, whichever relation that step appends. Every tree is therefore evaluated at
exactly one step in every order. Never split an `AND` tree merely to schedule or estimate it earlier:
splitting would change eager evaluation, errors, and `operator_eval` cost. A barrier step evaluates
its own `ON` in the authored position. The selected physical order defines deterministic error visitation.

An INL bound for the newly appended relation may use a sibling column from any relation already in
the physical left prefix. A hash alternative may use equality keys from any newly-ready `ON` tree
between that prefix and the appended relation. Hash remains legal only when the *complete* newly-ready
set passes the safe-conjunct gate of planner.md §3.5 (cost.md §3); every newly-ready tree remains an
authoritative residual recheck in authored order.

#### Population estimates for repeated equality probes

Rounding a fraction up once per key can turn a sparse relationship into
one match for every outer row. Estimate the whole series when a primary key
or non-partial B-tree scan binds just its leading bare column to one bare
sibling column, with no other bound terms or range. Both columns must have
current NDV facts. Keep the ordinary per-call estimate for other accesses,
including count-only scans, endpoints and contradictions.

Let `C` be the prefix's physical rows, `O` and `I` the two base populations
and `S` the inner logical rows after its pushed filter. Use the current
non-NULL counts `Oo` and `Ii` and `D = max(1, outer_ndv, inner_ndv)`.
Use exact products before ceiling division and saturate the quotient.
Zero population gives zero matches.

1. Eligible probes `P = ceil(C × Oo / O)`. Read `R = ceil(P × Ii / D)`
   rows. Cap R at P for a complete unique key.
2. Apply the same overlap heuristic as §7.3 to surviving keys. When
   `D <= min(O, I)`, use `D' = min(D, max(C, S))`, otherwise use D.
   Deliver `min(R, ceil(P × ceil(S × Ii / I) / D'))` rows from the scan.
   These are also the physical and logical pairs before outer preservation.
   Charge residual ON work on these pairs. Marginal statistics cannot
   identify a particular hot key selected by a filter on a different column.
3. For an ordered limit reducing calls to A, scale each of the full read
   and delivered counts by `ceil(count × A / C)`. Preserve per-call access
   pages and primary point probes for A calls. Charge storage rows and pushed
   predicate work on the scaled reads. Secondary table fetches and their
   table-height page reads or the corresponding covered decodes follow the
   scaled reads. Report the adjusted
   leaf in EXPLAIN and use the same calculation in every search and replay path.

For a repeated index nested loop, price a series of at least
`repeated_probe_threshold` outer calls at a minimum of one `index_fetch`
per call at the join node. If the inner estimates positive covered hits,
use one `index_cover` per call as the floor instead. Count the inner’s
estimated units of the corresponding kind toward the floor. A single-leaf inner can otherwise look like a
sequential page read even though every probe searches and decodes the leaf
again. Use the number of calls after LIMIT discounting. This changes the
ranking estimate only. Runtime still charges the usual access path units.

### 10.2 Connected extensions and partial-state DP

Use the following extension rule for both subset DP and greedy search in an N-way
SELECT. From a nonempty prefix, inventory each remaining island member's
sibling-dependent index probes and hash eligibility against the complete
newly-ready ON set (§10.1). A **connected extension** has at least one such
probe (including from WHERE) or an eligible hash key. If any extension is
connected, consider only connected extensions in this round. Otherwise consider
every remaining member. This fallback admits disconnected components, true
products and predicates needing more than one missing input. Keep every legal
algorithm and ordinary access for each retained member. Drivers and fixed steps
are unchanged.

An unconnected scan can look cheap because a product without a predicate
pays for pair visits but no predicate units. Repeating that choice can multiply several full
tables before reaching the first selective join. The rule trades the possible
benefit of a small early product for less planning work and fewer such plans.
It is a restriction on orders, independent of the cost tie breaker. It does
not split ON expressions, move predicates or manufacture new probe proofs.

For an island of at most `join_dp_limit = 8` movable base relations, enumerate left-deep candidates
by dynamic programming over source-ordinal subsets reachable by this rule. A partial state contains:

```
JoinState {
    subset                 # source-ordinal bit set within the island
    relation_sequence      # physical prefix, source ordinals
    per_relation_access    # ordinary bound or the appended relation's INL bound
    per_step_algorithm     # INL, hash, or nested loop plus newly-ready ON ordinals
    estimate               # cumulative units, physical rows, logical rows
    satisfies_query_order  # requested forward driver-PK order, or false
}
```

The order property is query-specific rather than a catalog of every possible interesting order.
It is true only when the physical driver uses the storage-key form accepted by the existing
join-PK-order gate and the complete left-deep prefix preserves that order. Nested loop, INL, and the
deterministic probe-outer hash operator preserve their left input's order.

Access paths can produce different physical row estimates, so retaining only the cheapest state per
subset is not exhaustive under jed's estimator: a more expensive but smaller prefix can make every
later repeated seek or probe cheaper. For each `(subset, satisfies_query_order)` bucket, retain the
deterministic Pareto frontier over:

```
(cumulative est_cost, physical rows, logical rows)
```

State A dominates B only when all three values are `<=` and at least one is `<`. For identical
physical/logical rows, retain only the lower-cost state; for an exact triple tie retain §9's
canonical structural winner. An incoming winner replaces any prior state with
the same triple, even when encountered later in enumeration. This is a
deterministic pruning heuristic. With input-dependent selectivity (§7.3),
especially multiple join keys, a later extension can change the ranking.
The search makes no global optimality guarantee for discarded states.

Enumeration is independent of maps: process subset cardinality ascending, subset masks numerically
ascending, retained states in §9 structural order, not-yet-joined source ordinals ascending, access
identities in canonical access order, and algorithms in canonical algorithm order. Implementations
may use a map for lookup only; they sort before every decision. A completed state's final comparison
uses the complete SELECT pipeline, including the final ordering/LIMIT rule, then §9.

Within one search, sibling-dependent access inventory depends on the inner
source, the predicate being bound and which sibling columns are available.
It is independent of the order and cardinality of the prefix. A ready ON
already has every required sibling. For WHERE, only siblings referenced by
a top-level conjunct that also refers to the inner can contribute a bound.
Keep every referenced sibling of such a conjunct, including inside OR or
expressions. If coverage is uncertain, as for an expression index that can
match without a bare inner column, use the entire prefix set. A cache
may use this equivalence to reuse the inventory and the cost of **one**
access through a particular bound. Keep the original predicate for
implication and rechecks. Always reprice the series for the current prefix
and preserve candidate order, ties and replay validation.

### 10.3 Larger islands

Keep the same connected extensions as §10.2. Use at most **two** greedy starts.
For a post-fence island the fixed prefix is the only start. Apply the following
selection rules to an initial island.

1. Choose the lowest estimated cost access for each source, with §9 structural ties.
   Call the cheapest of these the primary driver.
2. Among the remaining sources consider those with a scan-pushed filter or fewer
   estimated physical output rows than the primary driver. Take the smallest physical
   output, breaking ties by cost then §9. If none qualify, omit the second search.
   This gives a selective scan a chance even when its own access is expensive.
3. From each start repeatedly choose the extension with lowest cumulative prefix
   cost, then §9. Keep one state per start. Compare completed states exactly as in
   §10.2, including the full SELECT pipeline at the final island and §9 on ties.
   Evaluate the selective start first when present. Without LIMIT, every
   extension and the final pipeline add nonnegative units. Stop the remaining
   walk as soon as its prefix cost is strictly greater than the completed
   score. Equality must still reach the structural tie breaker. With LIMIT
   finish both walks, since the final step can receive a discount.
4. On the winning walk, try **one alternate continuation**. Take the first
   step where the cheapest extension has no pushed scan filter, estimates
   at least as many physical rows as its parent, and a different source
   offers a reduction. For this test use only each source's cheapest
   extension (same tie order as step 3). Among those strictly reducing the
   parent's physical rows choose the smallest output, then cost, then §9.
   Finish greedily from that extension and compare against the original
   winner as in step 3, including the same early stop. Never branch again.
   A constrained replay position offers only one source. A fixed prefix
   is eligible for this comparison inside its following large island.

An inexpensive series of unfiltered point probes can keep deferring a
sparse join that would remove most of their work. Compare whole continuations
because the original path may unlock cheaper joins too. Leave a cheap
filtered step in place even when its row estimate shows no reduction.
Population rounding and unknown correlations can hide substantial filtering
there, as with milestones in [the release query](multicolumn-statistics-investigation.md).

This bounds the search to two initial walks and one extra suffix. The DP limit
stays eight. A larger subset search can cost more to prepare than many executions
would save. The search never uses elapsed time, machine features or session history.

### 10.4 Final ordering and LIMIT

After an island winner is installed, recompute ORDER BY satisfaction against the complete physical
tree. The initial N-way ordered-LIMIT executor fully materializes the selected left subtree and
streams only the final join step. Therefore the estimator retains every earlier scan/join unit and
applies §8.2's uniform prefix formula only to the final step's outer-prefix visits, hash probes and
bucket verification, or repeated INL inner work. Ordinary base scans and a final hash build remain
complete. This is the direct N-way extension of the two-relation selector and deliberately does not
claim a fully streaming recursive join tree; such an executor would require a broader per-level
discount model.

Join-PK order is ineligible across a semantic fence. Without an eligible ordered LIMIT, the complete
tree retains the blocking Sort; its unmetered bookkeeping and zero-estimated key charge still add no
private planner weight.

## 11. Column-statistics refinement

[statistics.md](statistics.md) owns collection, persistence, staleness, type eligibility, and the
complete formulas. The estimator-facing summary is:

- planning reads only resident snapshot facts; ANALYZE is the only leaf-scanning collection path;
- current NULL/MCV/histogram populations rescale from `analyzed_rows` to exact current table rows;
- low analyzed NDV (at most 10% of analyzed non-NULL rows) stays fixed, while higher NDV scales
  proportionally and clamps to current non-NULL rows;
- a known literal — including a bound parameter in its custom plan (§6.1) — may match MCV or the
  histogram, interpolated within a bucket for integer, date, timestamp, and decimal columns
  ([statistics.md §6.2](statistics.md)); an unbound parameter may use average NDV density but never
  a value bucket;
- eligible equality joins use non-NULL populations and maximum NDV,
  and GROUP BY / DISTINCT use NDVs with a bucket for observed NULLs,
  refined for filtered joins, text projections and unequal frequencies (§7.3), and
- average canonical key width replaces the variable-width hash fallback where present.

Facts never change §3 arithmetic or §9 ties. A stale/sample statistic is heuristic and cannot turn
an unobserved literal into a structural zero. No-statistics and ineligible shapes retain §§4/7's
stable defaults.

### 11.1 Payload and array estimates

Only direct base columns own statistics. Never resolve a derived relation,
CTE or SRF by its display name. Read catalog and tree metadata only. A
parameter uses the same custom-plan frame as other estimator literals.

- Estimate payload for text-like and variable byte strings using analyzed
  non-NULL average width as a proxy. Scale cost by the non-NULL fraction
  with ceiling division. Use canonical width directly, even when collation
  or escaping changes it. For decimal payload use the default payload size.
  Computed grouping keys of these same payload types use that default too,
  capped at a known nonnegative substring length as a byte proxy.
  Fixed scalars contribute zero payload. In the absence of analyzed width
  use `default_payload_bytes`. For a wide unqualified base table with at
  least `default_distinct_values` rows, use the larger density proxy when
  it reaches `wide_column_bytes`: table node count × database page size
  divided by row count and column count, rounded down. This only approximates
  inline width. Compressed and external values can be much larger.
- Apply the runtime hash work curve per direct grouping, SELECT DISTINCT and
  aggregate DISTINCT key on each input. Estimate uncollated blocking ORDER BY
  payload for direct pre-aggregate columns. Apply the length traversal rule to
  text columns and literal UTF-8 lengths. Count SELECT projection, aggregate
  argument and filter work on the rows delivered to each stage.
  Within AND, each earlier conjunct reduces the traversal population
  using its structural selectivity in evaluation order. This approximates
  short-circuiting and leaves the full operator-node estimate intact.
- For array containment, overlap and unnest use the flattened bound or
  constant length, or flat constructor length. Otherwise use a column's
  analyzed GIN term occurrences divided by analyzed non-NULL rows, rounded
  up. Distinct terms can undercount repeats. Use `default_stored_elements`
  for an unknown column and `default_array_elements` for other unknowns.
  A known NULL contributes zero traversal. Apply the shared traversal
  formula to the two lengths with saturating arithmetic. These estimates
  never run a function or read a row to discover its size.

### 11.2 Character work after a size filter

Estimate the base character work from the UTF-8 width using the
[character work schedule](cost.md#calibration-after-native-profiling).
Width alone gives no continuation count. Assume zero unknown
continuations. Do not run a Unicode scan to price a literal or parameter.
Only direct input columns own width statistics.

An ordered comparison of a direct `octet_length` or `bit_length` kernel
on unpadded text with an integer literal or parameter in either order
supplies a size boundary. Use the same rule for a registration bound
to that engine kernel. Exclude casts of the column, host callbacks and
overridden comparisons. Where a value is needed, use the ordinary
custom-plan lookup. Unknown, NULL and nonpositive values supply no
numeric cut. Normalize a positive value to a byte cut T. For `< k` and
`>= k` use k − 1, otherwise k. Divide by eight, rounding down, for bits.
The lower partition contains byte sizes 0 through T, inclusive.
A single built-in NOT around the comparison takes the opposite partition
of the same non-NULL population. NULL fails both predicates.

Use the following bounded approximation for a base relation. It does
not inspect records or fault pages.

1. With analyzed mean non-NULL width W and non-NULL population, model
   integer sizes from 0 through H = 2W inclusive. Split at min(T,H).
   Estimate qualifying rows by multiplying the non-NULL population by
   the surviving fraction of these H + 1 sizes, rounding up. Keep at
   least one row for a nonempty population. Use that count over total
   rows as the statistics selectivity. Without a numeric cut, or for
   zero width or no non-NULL population, retain the ordinary estimates.
   The model cannot prove a contradiction. Saturate size arithmetic.
2. Without statistics use the §11.1 wide-table density rule. Without
   wide density keep the ordinary estimates. Density omits overflow
   pages and sees only compressed sizes. Treat a size comparison as
   a median split (one half) independent of the threshold. Reading
   every binding to shift this rough split needlessly defeats plan
   reuse. Only for the surviving width calculation below, take
   `W = max(density, min(T, page_size))` and H = 2W. The one-page cap
   limits the influence of a large threshold on this hint. Without
   a numeric cut keep the ordinary width.
3. When this comparison alone filters a single table, price a direct
   aggregate character count of the same column with the surviving
   interval's midpoint rounded down. Use `min(T,H) / 2` on the low side
   and `T + 1 + (H − T − 1) / 2` on the high side when T < H. For an empty
   modeled high side retain W. NULLs were excluded already. Keep the
   original input width when pricing evaluation of the predicate itself.
   Other consumers keep §11.1's width. Do not apply this inference
   through disjunctions, joins, or derived columns.
4. For two opposing bounds on the same size expression, combine
   the two eligible leaf selectivities with the ordinary AND rule.
   These are estimates on a computed size. A range on the underlying
   text column has a different distribution and uses its own rule.

## 12. EXPLAIN contract

EXPLAIN appends two non-NULL `i64` columns to its existing result:

| column | meaning |
|---|---|
| `est_rows` | rows emitted by this node to its rendered parent (§8.3) |
| `est_cost` | saturated cumulative scheduled cost through this node (§8.3) |

Fallback rules make both values available for every node, so NULL is unnecessary. Existing
`depth`/`node`/`detail` spelling and pre-order row order stay unchanged. EXPLAIN ANALYZE's
`cost=<actual> rows=<actual>` root remains actual runtime data; estimated columns remain estimates.
The EXPLAIN statement itself still charges one actual `row_produced` per rendered row — adding two
cells changes no render cost.

For a DML root, `est_rows` means affected rows (§8.4). An `Analyze` wrapper repeats its planned
child's two estimate values; the actual `cost=<actual> rows=<actual>` figures remain confined to the
detail cell. `WITH` uses the semantic CTE attribution in §8.3 and explain.md rather than treating
definition-display edges as repeated execution.

Plain EXPLAIN is jed-owned and not PostgreSQL-oracle imported. Its estimate rows are asserted
`nosort` in the shared corpus, making arithmetic, candidate choice, and tie breaks one cross-core
contract.

## 13. Conformance coverage

- `mise run verify` checks shared estimator facts, exact arithmetic vectors, and complete tie orders.
- Byte goldens, transactional row-count/statistics tests, reopen tests, and cache fresh-vs-hit parity
  cover persisted and snapshot inputs.
- Shared access-candidate and estimator vectors pin every base access method.
- EXPLAIN rows and `# cost:` assertions pin the selected physical tree, estimates, and actual
  runtime consequence.
- Each enabled physical choice carries a NoREC relation and affected benchmark lane.
- ANALYZE coverage includes SQL/cost corpus cases, v29 cross-core/Ruby goldens, collection
  arithmetic, retained-stale/cache/rollback behavior, plan flips, NoREC, and skew/uniform lanes.

PostgreSQL remains the result oracle, not the plan/estimate oracle. The borrowed default
selectivities are recorded data, not a promise to reproduce PostgreSQL plans.

## 14. Deliberate boundaries and deferred work

- No cross-core corpus pinning of the binding path itself (a `# params:` directive); custom plans
  are pinned through their literal equivalents (§6.1).
- No cost-based choice for the source query of `INSERT ... SELECT` beyond the ordinary SELECT rules,
  and no conflict-frequency model for `ON CONFLICT`.
- No extended/multi-column statistics, automatic analyze, configurable targets, MCV-aware join
  skew, or distribution facts for composite/array/json/jsonb.
- No planner-only wall-clock cost model.
- No bushy join trees, GEQO/random search, parallel-plan search, or adaptive runtime re-planning.
- No planning-time leaf reads or statistics sampling.
- No claim that `est_cost == actual cost`; equality is expected only for fully known simple shapes.

These are contained doors, not accidental omissions. Each can land only by extending the shared
data/algorithm contract and its cross-core fixtures first.
