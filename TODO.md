# Roadmap / TODO

> The working backlog, **grouped by area** — not a sequence or a critical path. Re-rank freely.
>
> **The live backlog is every open `- [ ]` line** (`grep '\- \[ \]' TODO.md`). A finished item is
> deleted once it has no open follow-on; its design, error codes, fixtures and divergences live in
> `spec/design/*` and git history, not here. A done `[x]` item survives only as a one-line header
> over its open _follow-ons_. Size tags are kept on open items only.
>
> [CLAUDE.md](CLAUDE.md) holds the standing commitments (§N below points into it);
> [spec/design/README.md](spec/design/README.md) indexes the design docs.

## Definition of done (every feature item)

A feature is a **vertical slice** (CLAUDE.md §7), and "done" means all of:

1. **Spec first** — grammar (`spec/grammar/`), type data (`spec/types/`), function catalog
   (`spec/functions/`), error registry (`spec/errors/`), and/or design doc (`spec/design/`) are
   updated before the executor.
2. **All three cores in lockstep** — Rust, Go and TS (§2).
3. **Conformance corpus** — new `.test` entries and a `# requires:` capability in
   `spec/conformance/manifest.toml` (§7).
4. **Determinism** — defined ordering, structured error codes, no float or iteration-order leakage
   (§8).
5. **PostgreSQL behavior by default** (§1); any deliberate divergence is recorded in the spec doc.

Size key: **S** ≈ hours · **M** ≈ a day · **L** ≈ multi-day · **XL** ≈ a project.

---

## Core query / DML completeness

- [x] **Scalar string functions.** → [string-functions.md](spec/design/string-functions.md)
  - [ ] _follow-on:_ full-Unicode `initcap` word classification and non-ASCII titlecasing.
- [x] **PostgreSQL syntax gaps: joined `UPDATE` / `DELETE`, `TRUNCATE`, `FETCH FIRST`, bitwise
  operators.** → [grammar.md](spec/design/grammar.md)
  - [ ] _follow-on (S):_ `FETCH FIRST … WITH TIES` (`0A000` today; grammar.md §9).
  - [ ] _follow-on (S):_ a general expression as the `LIMIT` / `OFFSET` count (grammar.md §9).
  - [ ] _follow-on (S):_ domain defaults PostgreSQL applies and jed does not: `DEFAULT NULL` on a domain column
    should override the domain's default, and a write through a view should use the view column's.
  - [ ] _follow-on (S):_ a virtual generated column's expansion still matches the reading query's `GROUP BY`
    expressions by text, a wrong result under a column alias list: `SELECT v FROM w AS z(id, p, v, a) GROUP BY
    id, a * 2` over `b = a * 2` reads the alias's `a` (generated-columns.md §5.2). All cores together.
  - [ ] _follow-on (S):_ `RENAME COLUMN` fails (`42601`) when the column is named like a keyword its table's
    stored expressions use (`"end"` beside a `CASE`), and a quoted type name ending in `[]` reads as an array.
- [ ] **Literal and cast follow-ons after PG-typed integer literals** (builtin-registration.md §8
  items 16–17). Each differs from PostgreSQL and was outside those decisions:
  - integer widths stay interchangeable in an `unnest(record[])` column-definition list
    (composite.md §13), whose reason (the i64 literal) is gone.
  - `INSERT … SELECT 100000 WHERE false` into an i16 column succeeds (PG 22003 at plan);
    `DEFAULT 100000` on an i16 column fails at CREATE (PG at insert).
  - `to_hex(-1)` is `ffffffffffffffff` (PG `ffffffff`).
  - `i64range @> 2` is true (PG 42883).
  - `$1 = $2` types the parameters i64 (PG text).
  - the host APIs read every integer as one 64-bit kind (TS `bigint` for an i32 column).

---

## The type system (§4)

- [x] **Exact `decimal`.** → [decimal.md](spec/design/decimal.md)
  - [ ] _follow-on:_ base plus offsets (region kinds 1 and 6) for the 16-byte `numeric(p,s)` slot of
    format v61, which is always a plain region today: the offset measure and the in-place region
    reads are 64-bit in every core, and an 8-byte offset width would need allowing for a 16-byte
    column ([decimal.md §6a](spec/design/decimal.md), [leaf-structural.md](spec/design/leaf-structural.md)).
  - [x] Batch pairs of nullable integer keys and checked arithmetic operands with
    exact totals ([grouped execution](spec/design/go-typed-execution.md)).
  - [ ] _follow-on:_ widen the columnar aggregate lane — general mixed and larger keys, `GROUP BY`
    on the primary key, top-N by an expression, and regex/array/range/JSON filters in the
    safe-to-discard allowlist ([memory.md §5.4](spec/design/memory.md), [cost.md §6.1](spec/design/cost.md)).
    The row-path shapes it leaves behind are several times slower, mostly from the bounded-spill
    stage spools copying each row twice; a grouped fold over ~100k groups is bound by per-group heap
    accumulators (a flat per-aggregate state array is the next step).
- [x] **`timestamp` / `timestamptz`.** → [timestamp.md](spec/design/timestamp.md), [timezones.md](spec/design/timezones.md), [formatting.md](spec/design/formatting.md)
  - [ ] _follow-on:_ zone abbreviations in `to_timestamp` input (`0A000` until the
    abbreviation-table decision, [timezones.md §15](spec/design/timezones.md)).
- [x] **`json` / `jsonb` + SQL/JSON.** → [json.md](spec/design/json.md), [jsonpath.md](spec/design/jsonpath.md), [json-sql-functions.md](spec/design/json-sql-functions.md), [json-table.md](spec/design/json-table.md)
  - [ ] _follow-ons (each `0A000` today):_ the string-dictionary builder ([json.md §3](spec/design/json.md));
    `jsonb` as a key ([encoding.md §2.13](spec/design/encoding.md)); a composite/array column in a
    json record function's column list, and `json[b]_populate_record(set)` over `NULL::record`
    ([json-table.md §1](spec/design/json-table.md)); a NaN/±Infinity float `PASSING` value
    ([json-sql-functions.md §5.4](spec/design/json-sql-functions.md)); `_` digit separators and
    `0x`/`0o`/`0b` integers in jsonpath text ([jsonpath.md §2](spec/design/jsonpath.md)).
  - [ ] _decide (maintainer):_ `JSON_TABLE` explicit `PLAN` — PostgreSQL 17/18 reject it (`42601`),
    so there is no PostgreSQL behavior to follow.
- [x] **Composite types.** → [composite.md](spec/design/composite.md)
  - [ ] _follow-on:_ an array-of-composite field as a key, and a composite foreign key (`0A000`).
  - [ ] _follow-on:_ `DROP TYPE` / `DROP DOMAIN … CASCADE` dropping what uses the type — a column or
    composite field of it, and a default, constraint, index, or generated column whose stored
    expression names it, as PostgreSQL does (`0A000` today — [composite.md §7](spec/design/composite.md)).
- [x] **Enum types.** → [enum.md](spec/design/enum.md)
  - [ ] _follow-on:_ `ALTER TYPE … RENAME VALUE` — needs every persisted expression text that names
    the old label (defaults, checks, predicates, view bodies, generated columns) rewritten first
    ([enum.md §1.1](spec/design/enum.md)).
- [x] **Domains.** → [domain.md](spec/design/domain.md)
  - [ ] _follow-on:_ `ALTER DOMAIN … RENAME TO` while a view or stored expression names the domain —
    rewrite those texts instead of refusing (`0A000` today, only while one names the domain as a
    type — [domain.md §5](spec/design/domain.md)).
  - [ ] _follow-on:_ an array of a domain whose base is an array (`0A000` today), with nested-array
    domains ([domain.md §2](spec/design/domain.md)).

---

## Relational depth + constraints

- [x] **Secondary indexes.** → [indexes.md](spec/design/indexes.md)
  - [ ] _follow-on (needs a maintainer decision):_ a full partial-index scan inside a join
    (indexes.md §9.2). Tried and stopped: offered to the join search, the full partial scan's rows
    take the predicate's *structural* selectivity (estimator.md §7 — 0.005 for an equality or
    `IS NULL`) even on an analyzed table, so on `query/index_partial_access_paths.test`
    (`po JOIN pa ON pa.amt = po.want AND pa.status = 'active'`) it estimated 2 rows against 40 and
    displaced the index-nested-loop (cost 177 → 1770). An analyzed table now has the
    statistics-aware row estimate it needed (estimator.md §7 refines the predicate per conjunct;
    `pa.status = 'active'` would estimate 40 of 400), so the analyzed half is unblocked; what remains
    is a decision for un-analyzed tables, where the structural estimate stands and a soft-delete
    predicate (`deleted_at IS NULL`) is usually not selective. Outer-joined relations also keep the structural
    access selector, so only inner-join islands would gain it; that needs its own NULL-extension
    guard (a predicate a NULL-extended row satisfies).
  - [ ] _follow-on (with NoREC):_ encode enum and container constants into PK and secondary
    B-tree bounds for equality, ranges and key sets. A composite or enum key still scans and
    filters ([indexes.md §5.1](spec/design/indexes.md), [enum.md §5](spec/design/enum.md)).
- [x] **GIN indexes.** → [gin.md](spec/design/gin.md)
  - [x] Merge sorted posting pairs, search skip-scan group boundaries and
    return exact integer-array matches from their primary-key postings.
  - [x] Price covering GIN reads during access-path selection. Compare
    posting work and table fetches separately on skewed terms.
  - [x] Reuse table leaves for non-covering GIN scans and recheck
    packed arrays before reading projected values.
  - [x] Bound packed array size after deletions and edit single posting
    runs without scanning adjacent records.
  - [x] Batch posting edits for INSERT, DELETE and UPDATE. Combine
    removals per run and pack appends in bounded windows.
  - [x] Apply sorted GIN removals and shrinking run replacements on
    the same index leaf with one rebalance per group.
  - [x] Track pending bytes by encoded key without a second ordered tree
    and bound packed array sizes from leaf weights after sparse deletes.
  - [x] Reuse verified posting slots during sorted GIN removals. Filter
    sequential UPDATE and DELETE scans on integer slots before constructing
    the old rows needed for index and table edits.
  - [x] Keep sparse replacements on table and GIN leaves and bound
    packed-array growth without decoding every unchanged element.
  - [x] Replace individual posting runs on their current leaf when they
    fit, reuse short-run decode scratch and pack ascending keys in linear time.
  - [x] Buffer packed array writes and compact surviving bit ranges during
    deletes. Track statement and durable commit times separately with
    `mise run bench:mutations`.
  - [x] Patch leaf key sections from original suffixes and private slots,
    preserving the canonical prefix without expanding every key.
  - [x] Stream surviving packed array runs and interleave eligible private
    arrays during leaf patching, including updates with unchanged keys.
  - [x] Encode eight-byte posting keys as reverse gaps in bounded runs
    and route GIN leaves by term and maximum storage key (format 93).
  - [ ] _decide (maintainer):_ add `jsonb_path_ops` for `@>`, `@?` and `@@`. Key elements already
    accept named host opclasses ([host-types.md §7.3–7.4](spec/design/host-types.md)). Built-in
    GIN still infers the class from the type. Persist the choice for `jsonb` keys, specify
    path-hash term bytes and extract jsonpath terms ([gin.md §1](spec/design/gin.md)).
  - [ ] _follow-on (each its own slice):_ `OR` arms mixing GIN with B-tree or GiST bounds (today a
    `BitmapOr` unions GIN arms only); the multi-arm OR bound offered alongside another GIN candidate
    (today only when none exists); a combined multi-column gather taking more than one conjunct per
    column.
  - [ ] _follow-on:_ composite elements with a `jsonb`, `json`, or array-of-composite field (0A000 —
    gin.md §3/§10; PostgreSQL builds the `jsonb` and array cases and raises 42883 for `json`).
  - [ ] _follow-on:_ a `ROW(...)` constructor query operand is not constant-folded, so a composite
    GIN bound gets the structural estimate instead of term statistics (gin.md §4.6).
- [x] **GiST and `EXCLUDE` constraints.** → [gist.md](spec/design/gist.md), [constraints.md §5](spec/design/constraints.md)
  - [ ] _follow-on:_ extend the scalar `=` opclass to variable-width and collation-sensitive
    keys (`text`, `bpchar`, `bytea`, `decimal`), including collation-aware probe bounds
    ([gist.md §6, §11](spec/design/gist.md)).
  - [ ] _follow-on:_ general-expression `WITH` operands. Exclusions still store per-column ordinals
    and report conflicting column values ([gist.md §11](spec/design/gist.md)).
  - [ ] Decide whether to supply built-in scalar distance operators like PostgreSQL's
    `btree_gist` extension ([gist.md §11](spec/design/gist.md)).
  - [ ] _follow-on, needs decisions:_ `DEFERRABLE` constraints and `SET CONSTRAINTS` — designed in
    [deferrable-constraints.md](spec/design/deferrable-constraints.md); §9 lists the four questions
    (deferrable primary key, pending-set granularity, which meter pays at COMMIT, worth it now).
  - [ ] _follow-on:_ store a scalar leaf bound once instead of as `[v, v]` (a format change), and merge
    sparse nodes after removals ([gist.md §4.1](spec/design/gist.md)). _(size: M)_
  - [ ] _follow-on:_ a multi-column GiST read that leaves a key column unconstrained (NULL leaf
    components, a format change) and a multi-column index-nested-loop sibling bound (gist.md §5.2,
    §11).
  - [ ] _follow-on (each once its type/operator surface exists):_ opclasses for multiranges, a future
    map type, `pg_trgm`-style trigram `text`, and `intarray`-style array signatures.
- [x] **Stored and virtual generated columns.** → [generated-columns.md](spec/design/generated-columns.md)
  - [ ] _follow-on:_ persist timezone dependencies for timezone-dependent generation expressions.
  - [ ] _follow-on:_ carry a virtual column's value through an outer join, lifting the `0A000` for a
    NULL-extendable relation with no `NOT NULL` column and a non-null-propagating expression
    ([generated-columns.md §5.3](spec/design/generated-columns.md)).
  - [ ] _follow-on:_ a `USING` / `NATURAL` join on a virtual column; `SET EXPRESSION` on a stored
    column a foreign key references; a correlated reference to a virtual column of a grouped outer
    query under PostgreSQL's grouping rule ([generated-columns.md §12](spec/design/generated-columns.md)).
- [x] **Temporary tables.** → [temp-tables.md](spec/design/temp-tables.md)
  - [ ] _follow-on:_ a host-configurable spill directory (shared with the external sort, so WASI/OPFS
    hosts can offer one); moving a shrunken spilled domain back into RAM.
- [x] **Views.** → [views.md](spec/design/views.md)
  - [ ] _follow-on:_ views in or over attached databases ([views.md §12](spec/design/views.md)).
- [x] **Materialized views.** → [materialized-views.md](spec/design/materialized-views.md)
  - [ ] _follow-on:_ materialized views in or over attached databases (with views').
  - [ ] _follow-on:_ an incremental `REFRESH … CONCURRENTLY` that applies only the difference, should
    a host need a refresh that rewrites fewer pages ([materialized-views.md §13](spec/design/materialized-views.md)).

---

## Query planner / optimizer

> A deterministic cost-based planner ([planner.md](spec/design/planner.md),
> [estimator.md](spec/design/estimator.md)). Cost is observable and a cross-core contract (§8), so a
> change in which plan runs changes metered cost and must be re-pinned identically in every core,
> and a rewrite that drops `operator_eval` charges (folding, CSE) needs an explicit cost decision.
> Every optimization adds a NoREC relation (§7).

- [x] Native [cursor statistics](spec/design/api.md#native-execution-statistics) and optional
  plan capture alongside ordinary execution on all three cores. Native plans and
  [EXPLAIN ANALYZE](spec/design/explain.md) share inclusive operator charges.
- [x] Compare estimated and [observed operator rows](spec/design/explain.md#31-actual-cardinalities)
  in native capture, verbose ANALYZE and the cost benchmarks.
- [x] Expose [native execution paths](spec/design/api.md#native-execution-paths)
  independently of plan capture and [measure their overhead](spec/design/benchmarks.md#native-cursor-instrumentation-overhead)
  under cost and memory limits.
- [x] Collect native operator profiles alongside separate cost-limited timings
  in the [cost benchmarks](spec/design/benchmarks.md#cost-calibration).
- [x] First calibration of the [shared work model](spec/design/cost.md#one-model-of-logical-work)
  against [cost profiles](spec/design/benchmarks.md#cost-calibration). Include logical
  writes, value traversal, ordering, keyed state, materialization and bulk index
  counts. Check scan, lookup and ordered-limit crossover points with limits enabled.
- [x] Share wide integer inputs between [selection and reduction](spec/design/packed-leaf.md),
  reuse table leaf locations for [secondary gathers](spec/design/indexes.md) and
  avoid redundant [prepared statement classification](spec/design/api.md).
- [x] Derive [integer range endpoints and join keys](spec/design/planner.md#38-integer-expressions-in-access-predicates)
  and measure [hash work](spec/design/cost.md) in four-byte blocks for both planning and execution.
- [x] Estimate [group cardinality and payload work](spec/design/estimator.md#111-payload-and-array-estimates)
  from primary keys, grouping sets, analyzed widths, distinct counts and array terms.
- [x] Refine [filtered equality joins and multi-key grouping](spec/design/estimator.md#73-filtered-joins-and-joint-grouping-estimates)
  using input populations, common-value frequencies and projected text statistics.
- [x] [Estimate conditional integer keys and correlated HAVING](spec/design/estimator.md#74-conditional-integer-keys-and-correlated-having)
  with separate populations for group state and output.
- [x] Compare [two bounded greedy starts](spec/design/estimator.md#103-larger-islands) for large joins
  and meter ordinary nested-loop pairs consistently in planning and execution.
- [x] Compare one [selective continuation](spec/design/estimator.md#103-larger-islands)
  when a large join would defer a sparse input behind unfiltered lookups.
- [x] Estimate [repeated equality probes](spec/design/estimator.md#population-estimates-for-repeated-equality-probes)
  across the outer population, pricing seeks, matched rows and filter survivors separately.
- [ ] Eliminate redundant `COUNT(DISTINCT column)` when uniqueness holds at
  the aggregate input. Preserve NULL handling and test joins that repeat a key.
- [x] Use GIN term statistics for custom plans with cast parameters in array
  constructors when the value is known safely. Compare common and rare tags
  with equivalent literals and preserve cast errors.
- [x] Reuse prepared custom plans across integer bindings with proven equivalent
  [frequency observations](spec/design/estimator.md#61-parameter-sensitive-plans).
- [x] Reuse immutable resolution on [custom-plan misses](spec/design/estimator.md#61-parameter-sensitive-plans)
  and share scaled statistics and candidate inventories within a planning pass.
- [x] Share scan work and complete predicate estimates across
  [competing single-relation pipelines](spec/design/estimator.md#91-single-relation-selector).
- [x] Compare [grouping before dimension joins](spec/design/planner.md#costed-grouping-before-primary-key-joins)
  for grouped counts and use covering or batched index reads inside joins.
- [x] Batch multiple exact sums, reduce page copies, skip proven integer PK
  membership tests and push safe integer identities through window partitions.
  Stop [single-reader fenced scans](spec/design/cte.md) at a finite LIMIT.
- [x] Measure first-use phases separately with [bench:first_use](spec/design/benchmarks.md).
  Recover synthetic row IDs from the rightmost leaf and retain only surviving
  [join search](spec/design/planner.md) extensions.
- [x] Stream [integer-array batches](spec/design/array-functions.md) into lateral
  aggregates. Prune unused dependent keys, filter eligible pairs earlier and
  recognize literal substring LIKE patterns.
- [x] Use [stored array lengths and element comparisons](spec/design/packed-leaf.md)
  for reductions and filters under cost limits. Preserve primary-key order
  across [full windows](spec/design/window.md) and plain DISTINCT.
- [x] Batch [integer index aggregates](spec/design/indexes.md), cover eligible
  extrema and reuse private page metadata for non-retaining Go scans.
- [x] Fold exact secondary intervals directly for mixed MIN, MAX, COUNT
  and SUM on one integer operand, including covered reads.
- [x] Read covered aggregate operands directly across shared key prefixes,
  nullable index slots and composite primary-key suffixes.
- [x] Cost grouping by key and selector before dimension joins for
  [conditional exact sums](spec/design/planner.md).
- [x] Measure covered and fetched B-tree reads across fan-out and locality,
  and price direct integer decodes in the [shared schedule](spec/design/cost.md).
- [x] Use [primary-key order within a fixed secondary key](spec/design/indexes.md#equality-prefixes-and-extrema)
  for covered and fetched reads, including early stopping with LIMIT and OFFSET.
- [ ] Check repeated dimension joins and top-K replacements against
  paired controls. Recheck crossover points on Go and Rust before changing prices.
- [x] **Runtime query-compilation investigation.** → [investigation](spec/design/query-compilation-investigation.md), [experiment contract](spec/design/execution-specialization-experiments.md), [Go results](bench/go-specialization/README.md)
  - [ ] **Rust cached typed programs** — [proposal](spec/design/rust-expression-specialization.md).
  - [ ] **TS CSP-compatible specialization** — [proposal](spec/design/ts-expression-specialization.md).
- [x] **Conditional aggregation over grouped PK probes.** Combine bounded
  integer subtotals before probing ([memory](spec/design/memory.md#streaming-grouped-hash-joins)).
- [x] **Join execution follow-up.** Reuse eligible prepared WITH plans, pull ordered
  point joins on demand and derive necessary filters for disjunctions
  ([planner](spec/design/planner.md), [prepared statements](spec/design/api.md)).
- [x] [Capture and replay root accesses and joins](spec/design/plan-replay.md)
  through prepared statements and compare forced plans with `mise run bench:plans`.
- [x] Test [compact dimension statistics](spec/design/multicolumn-statistics-investigation.md#distribution-controls)
  and retain release-query controls for assignment skew and label frequency.
- [x] Recognize [safe WHERE equality edges](spec/design/planner.md#331-equality-edges-from-where)
  in two-way and multiway inner joins.
- [x] Generalize [resident hash aggregation](spec/design/memory.md#resident-hash-aggregation-and-indexed-join-chains)
  across binary layouts, counts, integer extrema and sums.
- [x] Stream [indexed join chains](spec/design/memory.md#resident-hash-aggregation-and-indexed-join-chains)
  without materializing every prefix.
- [x] Compare [semi-join, anti-join and duplicate elimination strategies](spec/design/benchmarks.md#join-and-reuse-diagnostics)
  with and without a child index.
- [x] Plan [hash semi-joins and anti-joins](spec/design/planner.md#332-existence-joins)
  for eligible correlated existence predicates, with spillable execution and filter profiles.
- [x] Share exact key eligibility with ordinary hash joins, including host layouts,
  custom keys and arrays. Check [paired joins](spec/design/benchmarks.md#join-and-reuse-diagnostics)
  against the same data with cost limits enabled.
- [x] Stop [indexed existence probes](spec/design/planner.md#333-indexed-existence-joins)
  at the first qualifying key or joined row, including both predicates in `issues_blocked`.
- [x] Reuse [prepared correlated index probes](spec/design/api.md) across executions,
  validate inner dependencies and narrow repeated secondary and primary key searches.
- [x] Estimate [first-match work](spec/design/estimator.md#existence-join-estimates)
  from inner selectivity and compare repeated probes with a hash build.
- [x] Estimate [ordered existence filters](spec/design/estimator.md#ordered-existence-filters)
  through LIMIT using the positions of matching keys in complete statistics.
- [x] Evaluate [automatic preparation](spec/design/plan-controls-investigation.md#automatic-preparation-is-independent)
  with bounded retention, invalidation and mixed one-shot/repeated workloads.
- [x] **Cost as a plan input.** → [estimator.md](spec/design/estimator.md), [statistics.md](spec/design/statistics.md), [explain.md](spec/design/explain.md)
  - [ ] _follow-on:_ statistics quality — broader pattern selectivity beyond full-prefix matches,
    [joint distributions and filtered join keys](spec/design/multicolumn-statistics-investigation.md), configurable
    targets, MCV-aware join skew, automatic analyze, facts for composite/array/json, GIN term
    statistics for `<@`, an element-count histogram for array `=`, and histogram interpolation for
    floats and `interval` ([statistics.md §6.2](spec/design/statistics.md)).
  - [ ] _follow-on:_ broader physical search — reordering across outer joins, bushy trees, adaptive
    re-planning; each needs a bounded deterministic contract.
  - [x] Stream counts and sums through integer primary-key hash joins, push partial
    `COUNT(*)` below probes and account for grouped primary keys in cardinality estimates
    ([memory](spec/design/memory.md#streaming-grouped-hash-joins)).
  - [x] Price repeated probes of a one-leaf PK inner in the join estimate.
    [Estimator §10](spec/design/estimator.md) keeps the point lookup exemption.
    `join_tiny_pk_inner` and `pk_point_tiny` cover both decisions.
  - [ ] _follow-on:_ evaluate charging actual one-leaf binary searches by the leaf's
    comparison count. This would re-pin point-lookup costs. _(size: M)_
  - [ ] _follow-on:_ an un-analyzed composite-PK prefix bound estimates its leading equality at the
    default `equality` fraction (6 of 1,200 rows where 400 match) and so beats a small all-point
    tuple set it contains on the set's `index_fetch` charges (`query/composite_key_set_explain.test`
    before `ANALYZE`: 47 estimated, 2,801 actual, against the set's 122). A row floor at the set's
    estimate cannot flip it — the set already estimates fewer rows; the set loses on fetches. Needs
    a structural rows-per-prefix estimate for a composite key without statistics, or a dominance
    rule that does not hurt a large array (each tuple point is its own descent). _(size: M)_
- [ ] **Parallel execution within a query** — scans, joins, aggregation and sorts across threads over
  the pinned snapshot, with results, cost and errors identical to serial execution
  ([determinism.md](spec/design/determinism.md)). Needs a thread-count options knob and a
  design doc first. _(size: XL)_
- [x] **Predicate pushdown + contradiction detection.** → [planner.md §3](spec/design/planner.md)
  - [ ] _follow-on:_ push into each reference of a multiply-referenced `NOT MATERIALIZED` CTE. Each
    reference would plan its own copy of the body with its own pushed conjuncts, so planning work
    grows with references × body size; needs a specified planning-work bound (and a cost decision
    for the re-planned copies) before any core implements it. _(size: M)_
- [x] **Plan-time constant folding.** → [planner.md §3.7](spec/design/planner.md)
  - [ ] _decide (maintainer):_ fold the remaining immutable functions and regex matches. Folding runs
    under its own 10,000-unit meter, outside the statement's cost ceiling and scalar allowance, so a
    constant `repeat`, `replace` or regex call would no longer raise the `54P01` / `54P04` its
    statement's limits set (`resource/scalar_memory.test`, `resource/regex_program_limit.test`). Only
    the `traps = false` built-ins and LIKE fold today. Choose between charging fold work to the
    statement (it is not metered today, and cached plans are shared) and keeping the guardrail
    kernels unfolded; the float transcendentals stay out either way (cross-core ULP differences
    would reach estimates and EXPLAIN). _(size: M)_
  - [ ] _decide (maintainer):_ fold bound parameters in a custom plan. estimator.md §6.1 promises
    that a custom plan executes the same expressions as the generic one and renders `$N`
    symbolically; folding a bound value breaks both, and every plan with a parameter in a foldable
    tree would become parameter-sensitive (custom-planned on every execution, filling the
    sensitive-plan memo). _(size: M)_
  - [ ] _follow-on:_ fold the json/jsonb, range and composite types. Each needs its operators
    admitted (they are function-call or operator nodes the fold does not take) and range ops over
    `timestamptz` read the input zone; json needs an output-size bound like function calls.
    _(size: M)_
  - [ ] _follow-on:_ CSE (each evaluation of a repeated subexpression charges today; a cost decision
    and a cross-core rule for which repeats are shared). _(size: L)_
  - [ ] _follow-on:_ elide a pushed recheck an access bound already guarantees (`id = 5` stays a
    filter over the PK-bound scan and charges one `operator_eval` per fetched row). Re-pins most
    point- and range-lookup costs in every core; each access-path kind (PK, secondary range, GIN,
    GiST, interval set) needs its own proof that the bound implies the conjunct. _(size: L)_

---

## Storage (§9)

- [x] **Combine native synchronous file growth and commit.** Fill only
  unused tail space and sync once at publication. → [pager §7](spec/design/pager.md#7-durable-commit-preallocation-the-metadata-free-body-sync)
- [x] **Multi-process access (the page service).** → [page-service.md](spec/design/page-service.md), [locking.md](spec/design/locking.md)
  - [ ] **Node prebuilt matrix** for `impl/ts/native-lock` — no-install-script Node-API-8 artifacts
    for Linux glibc/musl x64+arm64, macOS x64+arm64 and Windows x64, with checksums, provenance and
    packaging tests. Missing artifacts fail closed `0A000`.
  - [ ] _follow-on:_ a deterministic per-core test for the owner `hello` / post-commit-finish race
    (page-service.md §8.4). Today the `service-relaxed-lost-ack-maintenance.sim` trace catches the
    race only intermittently (about 1 run in 15 in Go, via its run-twice check), and the
    `service_commit_resolution_maintenance` process test pins the rule but not the race; a
    deterministic test needs a test hook in each core that holds the finish open.
  - [ ] **Wider multi-process fault/platform matrix** — body-sync/meta-publish fault hooks, a joiner
    arriving mid-compaction, symlink/hard-link lanes, and every Windows/macOS packaging lane.
  - [ ] _decide (maintainer):_ how to configure the remote `jed` binary and the `ssh` command (both
    come from `PATH` today): an environment variable, a flag, or a URL query.
  - [x] **The public backup API and CLI command.** `backup(destination, form)` in every core
    ([api.md §2.10](spec/design/api.md)) and `jed backup <source> <destination>`
    ([cli.md §3.3](spec/design/cli.md)), named 2026-12-29
    ([operational-durability.md §8](spec/design/operational-durability.md)). The CLI writes the
    page-identical form by default.
  - [ ] _follow-on:_ back up a file attachment, and to an OPFS destination.
  - [ ] _follow-on:_ backup progress reporting, and cancellation of a running backup.
  - [ ] **Phase 7 — replication**: the tee, retained log, `subscribe`, lineage and timelines (a format
    change), replicas, and the encryption key-block item ([replication.md](spec/design/replication.md)).
- [ ] **Operational durability for production use.** _decide (maintainer):_ ratify or replace the
  [operational-durability.md](spec/design/operational-durability.md) proposal (2026-12-29), then
  apply its §11 amendments. Its build order, each step testable alone:
  - [x] the public backup API and `jed backup` (landed, see the backup item above);
  - [x] the local durable acknowledgement and group commit: the `commit_durability` session
    setting, `wait_durable`, `durable_version`, `flush` and the waiter flush
    → [validated-cow.md §4.2](spec/design/validated-cow.md), [api.md §2.11](spec/design/api.md)
    - [ ] _follow-on:_ a commit that reports its `txid`; a hook event per floor advance; a begin
      after durability; a per-commit override of the level; a commit wait the host can cancel,
      with its "committed, not confirmed" result; the floor notice that lets a page client wait.
      _(size: M)_
    - [ ] _decide (maintainer):_ the names in api.md §2.11, the 2 ms waiter delay, and whether
      batched commits with a `local` wait become the default.
  - [ ] `pause_writes` / `resume_writes`; _(size: M)_
  - [ ] phase 7 with acknowledged subscriber cursors and a replication status probe;
  - [ ] the `replica` commit level (a commit waits for a replica's acknowledgement);
  - [ ] _follow-on (after phase 7):_ a logical changeset stream, beside block-shipping. Not a
    production blocker; its first use is a format change without a dump and restore. _(size: XL)_
- [x] **Encryption at rest.** → [encryption.md](spec/design/encryption.md), [encrypted.md](spec/fileformat/encrypted.md)
  - [ ] _follow-on:_ measure the browser's Argon2id cost.
  - [ ] _follow-on (2026-11 review, [encryption.md §9](spec/design/encryption.md)):_ a host API for the
    rollback anchor (the newest meta slot's tag after a commit, checked at open); a simulator oracle
    that no `(key, nonce)` pair repeats; passphrase hardening (refuse an empty passphrase, an Argon2id
    floor at `create`, a host-set ceiling on the KDF cost an opened key block may demand); a model
    (TLA+ or similar) of the replication key-block item before building it.
- [x] **Incremental reclamation for in-memory stores**: an in-memory database, attachment or temp
  domain lists each commit's orphans as a file does. The periodic rebuild, which let it hold about
  twice its live pages, is gone.
  → [incremental-reclaim.md §10](spec/design/incremental-reclaim.md#10-in-memory-stores)
  - [ ] _follow-on:_ return memory after a large delete (drop the blocks of free pages, or measure
    live pages as a file does). → [incremental-reclaim.md §10.9](spec/design/incremental-reclaim.md#109-not-in-this-change)
- [x] **File compaction.** → [api.md §2.6](spec/design/api.md)
  - [ ] _follow-on:_ repack half-empty leaves, and change `page_size` during the rewrite. _(size: M)_
- [x] **Sort and hash spill.** → [spill.md](spec/design/spill.md), [memory.md](spec/design/memory.md)
  - [ ] _follow-on:_ host scratch storage for OPFS/WASI (see *OPFS disk-spill*).
  - [ ] _follow-on:_ page the interior skeleton and bound the workspace of GiST bulk builds
    ([memory.md §8](spec/design/memory.md)).
- [x] **Bounded cost checks with limits enabled.** Stop grouped joins and columnar scans
  directly at exhaustion across all three cores. → [cost.md §6](spec/design/cost.md)
- [x] **Per-row key metering.** → [cost.md §3](spec/design/cost.md)
  - [x] Price direct SELECT grouping and sorting keys from [analyzed widths](spec/design/estimator.md#111-payload-and-array-estimates).
- [x] **Leaf faults under a bounded cache.** → [pager.md §2–3](spec/design/pager.md)
- [x] **Point-lookup, cold-read and INSERT performance.** → [benchmarks.md](spec/design/benchmarks.md), [pager.md](spec/design/pager.md)
  - [x] Share unchanged interior separators and batch adjacent DELETEs across all cores.
    → [leaf-write-cost.md](spec/design/leaf-write-cost.md#sharing-interior-paths-and-removing-runs)
- [x] **The compact leaf (format v52).** → [leaf-structural.md](spec/design/leaf-structural.md)
  - [ ] _decide (maintainer):_ per-column symbol tables for text and `jsonb` (prototyped and held):
    the trainer must be pinned bit-exactly across cores, and the table's scope chosen — one leaf, a
    group of leaves, or the column ([leaf-structural.md §10](spec/design/leaf-structural.md); scope
    measurements in §10.3).
  - [ ] _follow-on:_ fixed-length keys for index trees with all-`NOT NULL` key columns, and a shared
    prefix in interior pages (leaf-structural.md §5, §7).
  - [ ] _follow-on, only if wanted:_ drift compression for base-plus-offsets columns
    ([leaf-write-cost.md](spec/design/leaf-write-cost.md)).
  - [ ] _follow-on:_ split a lazy leaf from its page instead of decoding every row, and size a failed
    evening candidate from its page. _(size: M)_
- [x] **Format v53: deferred interior pages + narrow commit manifest.** → [deferred-interior.md §9](spec/design/deferred-interior.md), [manifest-crc32.md](spec/design/manifest-crc32.md)
  - [ ] _follow-on:_ page-service validation of a client delta's remap list, with
    `spec/pageservice/` wire fixtures. Page clients do defer (deferred-interior.md §9.10–§9.11), so the
    owner accepts their lists unchecked today. _(size: M)_
  - [ ] _follow-on:_ the simulator's `replay` step at a remap entry ([encryption.md §9](spec/design/encryption.md)). _(size: M)_
  - [ ] _follow-on:_ re-measure bytes written per commit, including a loosely packed tree mutated
    away from the right edge. _(size: S)_
  - [ ] _follow-on:_ a deferral planner in the Ruby reference, so it writes deferred histories from
    SQL. _(size: M)_
- [ ] **File upgrade path + on-disk stability commitment (1.0 blocker)** — a reader accepts only the
  current `format_version`, so every bump strands existing files. Decide: upgrade on open, a
  `jed upgrade` carrying older readers, or a frozen format with additive changes only; ratify or
  replace [compatibility.md](spec/design/compatibility.md) alongside. _(size: L + decision)_

---

## Embedding / host API

- [x] **Rust host API** — transaction guards, typed streaming rows, settings and diagnostics. See [api.md §11.9](spec/design/api.md).

- [x] **Create and open constructors.** → [api.md §2.1.1](spec/design/api.md)
  - [ ] _follow-on:_ options for a spill `temp_dir` and a thread count; optionally fold the async
    OPFS host into `create(path, opts)`.
  - [ ] _follow-on:_ a race-free open-or-create host helper (open, create on `58P01`, reopen on
    `58P02`) for hosts driven by one configuration string.
- [x] **Unknown-typed function arguments.** → [functions.md §9.1](spec/design/functions.md)
  - [ ] _follow-on:_ JSON image functions (`to_json($1)`, `array_to_json($1)` still `42P18`).
    Check unknown arguments in the remaining dedicated resolvers for `make_interval`,
    `make_timestamptz`, `timezone` and `date_trunc` ([kernels.toml](spec/functions/kernels.toml)).
  - [ ] _follow-on:_ the `#>` / `#-` / `->` operators with an untyped `$N` path.
  - [ ] _decide (maintainer):_ adopt PostgreSQL's clause resolution order for parameter typing?
    After FROM, jed resolves GROUP BY, select list, HAVING, WHERE, ORDER BY. PostgreSQL resolves
    select list, WHERE, HAVING, ORDER BY, GROUP BY ([functions.md §9.1](spec/design/functions.md)).
  - [ ] _decide (maintainer):_ `isempty(NULL)` / `lower_inc(NULL)` are `42804` like every all-unknown
    strict polymorphic call; PostgreSQL says `42725` for these two (ledgered). Keep the uniform rule?
- [x] **Change notifications.** → [change-notifications.md](spec/design/change-notifications.md)
  - [ ] _follow-on:_ watch attached databases served by another process (§8).
- [x] **Database ↔ bytes.** → [api.md §2.8](spec/design/api.md)
  - [ ] _follow-on:_ encrypted databases (both directions fail closed today).
  - [ ] _follow-on:_ attach from bytes, and chunked transfer past the TS worker's message limits.
- [ ] **OPFS disk-spill** — the browser host has no spill target, so sort/hash and temp-table spill
  stay resident ([hosts.md §3/§5/§7](spec/design/hosts.md)).
- [x] **TS async runtime.** → [ts-runtime.md](spec/design/ts-runtime.md)
  - [ ] _follow-on (measure first):_ cold/durable and other-browser measurements, ARM and package
    size; shared-memory result transport and batch consumption
    ([delivery report](bench/ts/results/2026-10-19-delivery-optimization/report.md)); optional Rust
    delivery parity.
- [x] **Idiomatic TypeScript API.** → [ts-api.md](spec/design/ts-api.md)
- [x] **jed-migrate.** → [migrate/design.md](migrate/design.md)
  - [ ] _decide (maintainer):_ allow a redo (`-d -+N`, down then up) in one transaction?
    `--single-transaction` currently rejects it ([design.md §6.3](migrate/design.md)).
- [x] **Structured error fields.** → [error-fields.md](spec/design/error-fields.md)
  - [ ] _follow-on:_ the `DROP INDEX` of an `EXCLUDE`/`UNIQUE` backing index Hint (*You can drop
    constraint c on table t instead.*) prints the table name raw; PostgreSQL quotes it when needed.

---

## Testing & tooling (§7)

> Several items are standing obligations that grow with each feature.

- [ ] **Differential testing vs PostgreSQL** — *partial*: the live-oracle import is built
  (`mise run corpus:import` / `corpus:check`, ledger `spec/conformance/oracle_overrides.toml`).
  Remaining: bulk bootstrap from PostgreSQL's own test suite, gated on user-provisioned references
  (§12). _(size: M)_
- [ ] **PQS breadth** — widen the `pqs` subset to `numeric`, arrays and more catalog functions, and
  to pivots over joins and aggregates ([conformance.md §8.1](spec/design/conformance.md)). _(size: M)_
- [ ] **Corpus growth** (standing) — oracle-check new PG-comparable files and ledger divergences;
  add a NoREC relation to `scripts/norec_gen.rb` for every new optimization or evaluable shape.
- [ ] **Rust and TypeScript SQL fuzzers** — pending a CLAUDE.md §14 dependency approval (cargo-fuzz /
  libFuzzer for Rust, a coverage-guided JS fuzzer for TS). Until then, Go-found crashes reach the
  other cores through corpus entries. _(size: S once approved)_
- [x] **Opt-in pgbench and NYC Taxi comparisons** — [workloads](spec/design/benchmarks.md#14-opt-in-application-workloads).
- [x] **N-way join planning** — prefer connected extensions in both [island searches](spec/design/estimator.md#102-connected-extensions-and-partial-state-dp) and skip physical selection for deferred cursor metadata.
- [x] **Application benchmarks** ([design](spec/design/benchmarks.md#141-application-regression-checks)) — generated issue tracker, multiway join planning and equivalent CTE reports.
- [x] **Resumable benchmarks and cross-engine calibration** — [running and reporting](spec/design/benchmarks.md#9-running-and-reporting).
- [ ] **Benchmark coverage** (standing) — add a lane with each performance-relevant feature
  ([benchmarks.md](spec/design/benchmarks.md)).
- [ ] **Go pool eviction under concurrent readers** — with a 4 MiB pool, four Go readers run 50%
  slower than the cache-fitting cold lanes, while one reader runs 15% slower and Rust shows no
  difference ([benchmarks.md §11](spec/design/benchmarks.md) *Concurrency and batch-size
  backfill*). Profile the Go buffer pool's eviction path under contention. _(size: S)_

---

## More languages (§2)

> The goal is the best experience per language; the Rust/Go/TS differential set does the
> spec-hardening ([cores.md](spec/design/cores.md)). The frozen native experiments track their own
> state and are not listed here.

- [x] **Ruby gem** (wraps the Rust core). → [ruby.md](spec/design/ruby.md)
  - [ ] _follow-on (each its own slice):_ a prepared-statement API; `interval`/`uuid`/`bytea`
    coercion; a `gem install`-able precompiled gem (`rb-sys` or `magnus`, needs §14 approval); host
    functions over `bytea`/`uuid`/`interval`/`json`/`jsonb`/`jsonpath` (ruby.md §5b); and
    `component_id`/`semantic_version` on gem host functions, without which they can back neither an
    index nor a `CHECK` (extensibility.md §7.1/§8.1); an optional Ruby conformance runner.
    _(size: L)_
- [ ] **Native Node/Rust package** — a benchmark prototype exists (`impl/node`). Still needed: the full
  typed value/error/session API, async/worker story, host-function policy, prebuilt matrix, packaging
  tests, a product decision, and a measurement of its host-function boundary
  ([cores.md §5.2](spec/design/cores.md), [benchmarks.md §8.2](spec/design/benchmarks.md)). It echoes
  Rust and is not a conformance core. _(size: L)_
- [ ] **Python package** — likely a wrap of the Rust core (PyO3 or the C API; §14 approval) with a
  DB-API 2.0 surface, `Decimal`/`datetime`/`uuid` mapping, and prebuilt wheels. _(size: L)_
- [ ] **Public C API + header** — promote the Ruby gem's `cdylib` boundary to a documented,
  versioned C ABI for PHP, Dart, Elixir and others. _(size: L)_
- [ ] **Production Swift delivery** — native or wrapped; leaning wrap (Rust + Apple packaging). Needs
  Apple-platform builds and tests. _(size: L wrap / XL native)_

### Host extensions

- [x] [Typed host session bindings](spec/design/session.md#61-typed-host-session-bindings) with lazy per-session initialization in all cores.

- [x] **Built-ins as registrations.** → [builtin-registration.md §7](spec/design/builtin-registration.md)
  - [ ] _follow-on:_ use the shared function catalog for remaining hand-written name
    classifiers such as `jsonImageClassify`.
  - [ ] _follow-on:_ reduce planning cost for the reserved coercion pass in all three cores
    (§7 step 6c item 4). Consider memoizing by name and argument types, or trying the literal
    retry first when every untyped argument is a literal the exact step could not place
    (`jsonb_set(j, '{a}', '1')`, `jsonb_each('{"a":1}')`). _(size: S)_
  - [ ] _deferred:_ step **7g**, collatable host types (decided 2026-12-11, builtin-registration.md
    §8 item 21) — until nondeterministic collations and collation-aware `LIKE` land. _(size: L)_
  - [ ] _follow-on:_ support `jsonb_ops` on a `jsonb`-class host type (`0A000` today, §7 step 7e).
  - [ ] _follow-on:_ add `=` to `inet_ops` for GiST equality scans and `EXCLUDE` over `inet`
    ([host-types.md §11](spec/design/host-types.md)). _(size: S)_
  - [ ] _follow-on:_ a constant `DEFAULT` on a `time(p)` (and any typmod'd) column keeps its
    unrounded constant, so `ALTER … TYPE` rounds it once as PostgreSQL does (today jed rounds at
    store and again on the type change; ledgered in `types/time_precision.test`). A `time(p)` value
    read from record text into a composite field now rounds in every core (`'("10:00:00.555",1)'::tc`
    gives `10:00:00.6`, as PostgreSQL; pinned in `types/time_precision.test`); whether
    `json_to_record` / `json_populate_record` round it too is unchecked. Every core. _(size: S)_
- [x] **Host scalar functions.** → [extensibility.md §4.2](spec/design/extensibility.md)
  - [x] Share integer expression, reduction, grouping and stored-length paths with
    compatible engine-kernel registrations. Check parity with `mise run bench:kernel_pairs`.
  - [x] Prefetch batch and lane callbacks in direct aggregate scans and accept
    grouping keys with class equality over registered Boolean, floating-point,
    decimal, fixed and variable byte layouts. See [memory.md §5.4](spec/design/memory.md).
  - [x] Decode packed direct-fold inputs into typed callback buffers while
    isolating writable lanes from storage. See [layout-classes.md §7.4](spec/design/layout-classes.md).
  - [x] Share packed WHERE selections with batch and lane callbacks and
    consume compatible numeric results in aggregate accumulators.
  - [x] Compose checked integer arithmetic over prefetched callback results
    in whole-table and grouped folds. See [layout-classes.md §7.4](spec/design/layout-classes.md).
  - [x] Combine fixed operator and callback charges within a bounded fold
    under both budgets. See [cost.md §6.1](spec/design/cost.md#61-the-columnar-lanes-under-a-ceiling).
  - [x] Accumulate selection and callback costs across rows within the
    scan's checkpoints, including integer contributions to decimal sums.
  - [x] Reduce eligible typed callback results directly over a bounded
    window in ungrouped aggregates. See [layout-classes.md §7.4](spec/design/layout-classes.md).
  - [x] Extend those windows to checked integer expressions and resident
    groups on a stored integer key, preserving the spill handover.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Run ordinary checked arithmetic in bounded aggregate windows
    alongside equivalent typed callbacks, including signed remainders.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Feed mixed-width floating-point expressions and typed callback
    results into whole-table and grouped accumulators in scan order.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels)
    and [float.md §7](spec/design/float.md).
  - [x] Reuse decoded arguments across compatible typed callback consumers
    in a packed fold window. Keep writable inputs, results and charges independent.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Reuse resident group lookups and specialize repeated numeric
    transitions in typed windows, including widely spaced integer keys.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Reuse successful immutable floating-point callback results across
    aggregate operands within a window, charging each occurrence.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Consume compact numeric callback lanes in grouped accumulators,
    preserving independent NULL positions and the spill handover.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Intersect strict argument validity with the selected rows in
    packed windows, including interleaved calls with different NULLs.
    See [layout-classes.md §7.4](spec/design/layout-classes.md#74-host-lane-kernels).
  - [x] Keep independent [aggregate selections](spec/design/layout-classes.md#74-host-lane-kernels)
    on a shared direct scan, including mixed typed calls, ordinary sums and counts.
  - [x] [Common aggregate consumer](spec/design/layout-classes.md#common-aggregate-consumer)
    across direct scans, derived tables, inline CTEs, projection chains and
    materialized CTE readers. The [combined matrix](spec/design/benchmarks.md#aggregate-combinations)
    covers grouped and whole-table folds, independent filters, typed callbacks
    and filtered callbacks alongside ordinary aggregates. All 72 combinations
    pass on each core under both cost limits, including path, input count,
    result and accounting checks.
  - [x] Bind aggregate inputs independently across projected layouts.
    The [combined matrix](spec/design/benchmarks.md#aggregate-combinations)
    covers mixed exact and floating-point operands, narrow host inputs,
    unused slots and composite grouping keys. All 320 cases pass on
    each core with both cost ceilings enabled.
  - [x] Keep [variable-width host columns](spec/design/go-typed-execution.md#owned-host-columns)
    in materialized CTE blocks and bind their readers independently
    for selection, grouping, aggregation and repeated references. The
    [362-case matrix](spec/design/benchmarks.md#aggregate-combinations)
    passes on all three cores with both cost ceilings enabled.
  - [x] Bind host bodies, text and fixed decimal columns together in
    [materialized readers](spec/design/go-typed-execution.md#owned-host-columns).
    Exercise independent selections, aliases, mixed grouping keys, counts,
    exact sums and extrema. The [440-case matrix](spec/design/benchmarks.md#aggregate-combinations)
    passes on all three cores with both cost ceilings enabled.
  - [x] Carry [computed values and selected positions](spec/design/layout-classes.md#common-aggregate-consumer)
    through the same consumer from scans, projections, owned CTEs and
    covering and fetched index ranges. Bind keys, predicates and mixed
    transitions independently. The [700-case matrix](spec/design/benchmarks.md#expression-and-source-combinations) passes
    on all three cores with both cost ceilings enabled, including full
    input counts and zero row reconstruction on the new paths.
  - [x] Feed [join positions](spec/design/layout-classes.md#common-aggregate-consumer)
    into the same projections, materialized readers and aggregate consumers.
    Keep the 460 two-input cases as controls for subsequent changes.
  - [x] Carry the same column bindings through every physical prefix of
    eligible [multiway joins](spec/design/layout-classes.md#common-aggregate-consumer).
    The [760-case join matrix](spec/design/benchmarks.md#join-output-and-aggregate-inputs)
    passes on all three cores under both cost ceilings. All 300 multiway
    cases check intermediate and final matches. Scans and joins
    reconstruct zero rows on the measured paths.
  - [x] Keep [variable-width join payloads](spec/design/layout-classes.md#common-aggregate-consumer)
    in columns at every step. The [1,558-case join matrix](spec/design/benchmarks.md#join-output-and-aggregate-inputs)
    passes on all three cores under both cost ceilings. The 798 payload
    cases exercise built-in and registered text and binary bodies,
    including a standalone COUNT check for every join shape.
  - [x] Bind [variable-width join keys](spec/design/layout-classes.md#common-aggregate-consumer)
    across ordinary, existence and multiway inputs. The
    [2,524-case join matrix](spec/design/benchmarks.md#join-output-and-aggregate-inputs)
    passes on all three cores under both cost ceilings. The 966 new cases
    cover built-in and registered bytewise keys, including mixed tuples,
    indexed probes and reuse of a key as a payload.
  - [x] Share hash and indexed [candidate lookup](spec/design/planner.md#332-existence-joins)
    for safe first-match predicates. Carry filtered probes, bounded ranges,
    projected and owned join inputs through typed reductions. Test the
    [2,567-case join matrix](spec/design/benchmarks.md#join-output-and-aggregate-inputs)
    under both cost ceilings, including the medium tracker. Exercise
    high fan-out and forced spill in the shared corpus.
  - [x] Keep the [eight medium tracker join reductions](spec/design/benchmarks.md#join-output-and-aggregate-inputs)
    in columns across all three cores. Cover parameter changes, mixed
    distinct and ordinary counts, projected arithmetic, conditional sums,
    cyclic predicates and text extrema. Check every gathered prefix and
    aggregate handoff under both cost limits.
  - [x] Separate [Go join scratch](spec/design/go-typed-execution.md#buffer-ownership-across-join-prefixes)
    from retained results. Reuse probe buffers and lookup state, preserve
    unread siblings and measure allocations alongside the paired joins.
    Check nested fanout, cost limits, peak memory and spill contents.
  - [x] Reduce [intermediate join materialization](spec/design/layout-classes.md#common-aggregate-consumer)
    across the cores. Keep source positions or carry columns through
    their last physical use. Preserve logical payload charges and
    exercise late keys and narrow consumers in the 2,584-case matrix.
  - [x] Reuse verified leaf positions across [indexed probes](spec/design/layout-classes.md#common-aggregate-consumer).
    Check adjacent, spaced and unique keys, hit multiplicity, misses
    and changing sibling predicates in the 2,590-case join matrix.
  - [x] Bind [Go primary-key probes](spec/design/go-typed-execution.md#buffer-ownership-across-join-prefixes)
    directly to compatible columns and consume single hits in the match
    window. Check wide inputs, sparse keys and residuals in the 2,592-case
    matrix with both cost limits enabled.
  - [ ] _follow-on:_ remaining index-driven streaming scans, streaming joins and join conditions,
    filters evaluated inside tree walks, filtered operands without a ready selection,
    spilled aggregate operands, remaining
    `MERGE` assignments, `INSERT … VALUES` and index builds and maintenance. Extend computed arguments
    beyond the common fold (§4.2.1). _(size: M)_
  - [ ] _follow-on:_ fixed composite, enum and domain slots, and runtime enforcement of `cross_core`.
  - [ ] _follow-on:_ lane forms for `interval`, `decimal` and `jsonb`, and
    consistent UTF-8 validation of row, batch and lane text results.
- [x] **Host aggregates.** → [extensibility.md §4.2.3](spec/design/extensibility.md)
  - [ ] _follow-on:_ combine partial states when a plan produces them, batch multiple input rows,
    and run host aggregates in the columnar aggregate lane.
  - [ ] _follow-on:_ family and `"any"` argument slots and a prepare hook.
- [x] **Host functions in persisted indexes.** → [extensibility.md §7/§8.1/§11](spec/design/extensibility.md)
  - [ ] _follow-on:_ the full per-object graded reopen manifest ([compatibility.md](spec/design/compatibility.md)).
- [x] **Host types, casts, operators and index classes.** → [host-types.md §12](spec/design/host-types.md)
  - [ ] _follow-on:_ prefix host operators (PostgreSQL's `~inet`).
  - [ ] _follow-on:_ built-in opclass names in `CREATE INDEX` and host GiST opclasses for
    float, decimal, interval and jsonb classes.
  - [ ] _follow-on:_ declared input/output costs, separate storage and semantic versions.
  - [ ] _follow-on:_ equality without order, custom order over class equality, custom keys and
    non-comparable types on fixed-width classes, and `equal`/`hash`/`compare` fast paths with
    per-method costs ([layout-classes.md §13.3](spec/design/layout-classes.md)).
  - [ ] _follow-on:_ reject ordering, grouping and deduplication of arrays or composites holding
    non-comparable values (including `json`). Align `42883` messages for `= ANY`/`ALL (subquery)`
    and `GREATEST` with `=`. Check composite fields for missing custom keys during integrity checks.
  - [ ] _follow-on:_ apply assignment or implicit casts to `boolean` in `WHERE`, `CHECK` and other
    boolean contexts ([host-types.md §2.1](spec/design/host-types.md)).
  - [ ] _follow-on:_ check mixed unknown and typed arguments requiring coercion into a host slot,
    and literal adaptation in `l = ANY(ARRAY['Lab', t])` with a `label` and a text element.
  - [ ] _follow-on:_ check implicit host casts in `jsonb || S`, `jsonb @> S`, `jsonb - S`,
    ordered-set and hypothetical-set aggregates and `json_object_agg`. Check resolution time
    for deeply nested host operators such as `((o + 1) + 1) …`.
  - [x] [Type modifier lists](spec/design/host-types.md#25-type-modifiers) of up to 32 arguments.
  - [ ] _follow-on:_ align TS validation of the apply routine with
    Go and Rust at registration, and revisit reapplying a typmod on store (one `operator_eval`).
- [x] **Built-in scalar types as preloaded host types.** → [layout-classes.md §13](spec/design/layout-classes.md)
  - [ ] _follow-on:_ widen equality and order predicates on stored bytes (§3).
  - [ ] _follow-on:_ check error precedence for a `CASE` mixing `uuid` and `bytea` arms
    (`22P02` vs PostgreSQL's `42846`).
  - [ ] _follow-on:_ pack `bool[]` regions, expose a bitmap form of the host `bool` lane and
    profile Rust's bool filter scan (§13.7).
  - [ ] _follow-on:_ revisit the benchmark regressions recorded during the migration. Check
    Rust `uuid_range_scan` and `json_float_render`, Go `decimal_group_by`, `decimal_order_by_limit`,
    `bytea_functions`, `uuid_pk_lookup` and `bool_point_lookup`, and `cold_open_pk*` across cores
    ([benchmarks.md](spec/design/benchmarks.md)).
  - [x] Feed [packed text selections](spec/design/packed-leaf.md#packed-text-selections-for-integer-reductions)
    into whole-table integer aggregates in all three cores, including two bounds
    on one text column with an exact bigint sum under cost limits.
  - [ ] Decide how each core will implement SIMD column kernels (§14 item 4). Rust uses
    AVX2 on supported x86-64 processors for comparisons and NULL masks over
    decoded 16- and 32-bit integer batches, with a portable fallback. Its
    grouped scans decode compressed integer keys and operands through 64 bits,
    including patched exceptions and a shared exact total. Go uses
    standard library SIMD by default for filtered and unfiltered integer
    MIN/MAX and COUNT/SUM over plain and base-plus-offset regions, including NULLs
    and a filter on a different integer column. Compressed filters produce selection
    bitmaps directly from the offsets. All four aggregates can share one scan
    and one selection across multiple value columns. AND, OR and NOT combine
    comparisons and NULL tests in that selection. Inline text equality,
    `C` ordering and LIKE prefixes can feed the same aggregates, with one test per dictionary
    entry and predicate. Filtered bare-column projections use the same
    bitmap to gather surviving rows in scan order. Streaming LIMIT and OFFSET
    use it to skip rows in either primary-key direction. Blocking sorts use
    it to filter before decoding, and a full top-k heap can reject batches
    of worse first keys. Variable-width payloads can use bounded top-k under
    finite memory and cost limits ([spill.md §4.1](spec/design/spill.md#41-bounded-top-k-before-spill)).
    The shared kernels accept int16, int32 and int64
    slots together, including full-width grouping and extrema. SUM(i64)
    preserves exact decimal prefixes and work charges. Float32 and float64
    comparisons and extrema share the 64-bit ordering kernels. Float SUM
    and AVG consume the selection in scan order. A low-cardinality
    integer or float GROUP BY key partitions the selection into group bitmaps.
    Float keys share the comparison order words and preserve the first
    selected representative across lookup changes and spill. Larger dense
    key sets share a direct index across value columns. Sparse keys and
    larger domains use SIMD hash bucket comparisons. Plain and dictionary
    text keys share the indexed group reductions, with one lookup per
    reached dictionary code per leaf. Grouping tuples can mix stored
    columns and discard-safe expressions of these layouts. Packed
    expressions evaluate on WHERE survivors and share one group
    ordinal per row across the reductions. Numeric aggregate operands
    can share a computed batch across grouped and whole-table
    COUNT, SUM, MIN, MAX and floating-point AVG. Go uses the same
    native typed batches for nested arithmetic, WHERE comparisons and
    streaming projections, with one NULL bitmap per column. Eligible
    numeric and text results stay in owned batches across derived tables,
    expression subqueries and CTEs. Each materialized CTE reader has
    its own selection
    ([layout-classes.md §7.6](spec/design/layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)).
    All three cores can pull through chains of derived tables and single-use inline CTEs
    under a finite LIMIT over a full or contiguous PK scan ([cost.md](spec/design/cost.md#limit-across-one-inline-relation)).
    Whole-table aggregates and GROUP BY consume the same [chains](spec/design/cost.md#chains-of-inline-relations).
    Go passes eligible numeric columns and borrowed inline text through
    the same batches. Text filters, projections, COUNT, byte-ordered
    MIN and MAX and single or composite GROUP BY keys share the
    selection. Direct scans use the same text reductions. Grouped scans retain
    only group state, with spill hand-over.
    Float addition, subtraction, multiplication and division use the
    resolved width before the ordered reductions. Go 1.28
    handles hardware selection and emulation.
    The [Go execution review](spec/design/go-typed-execution.md) covers the
    controls, path diagnostics, conditional expressions, numeric casts,
    owned grouping, indirect sorting and resident two-table hash joins.
    The [executor audit](bench/go-row-materialization/results/2026-12-18/report.md) led to
    [direct predicate comparisons and compact block headers](spec/design/go-typed-execution.md#comparison-throughput-and-retained-blocks).
    [Bare projections](spec/design/go-typed-execution.md#bare-projections-into-owned-blocks)
    now gather directly into owned blocks. [Mixed projections](spec/design/go-typed-execution.md#mixed-projections-after-ordering)
    keep typed ordering and evaluate remaining expressions on demand.
    [Resident hash joins](spec/design/go-typed-execution.md#resident-cte-hash-joins)
    consume owned CTE blocks with a separate selection for each reader.
    The [follow-up audit](bench/go-row-materialization/results/2026-12-18/remaining.md)
    traced 57 existing queries and 34 diagnostic cases.
    [Boolean batches](spec/design/go-typed-execution.md#boolean-batches)
    now carry stored and computed flags through filters, projections,
    CTEs, grouped scans and hash joins.
    [Resident SELECT DISTINCT](spec/design/go-typed-execution.md#resident-select-distinct)
    keeps source positions through duplicate detection and
    [sorts only survivors](spec/design/go-typed-execution.md#sorting-distinct-survivors)
    for direct keys, following the shared order and spill rules.
    Its [membership probes](spec/design/go-typed-execution.md#distinct-membership-probes)
    reuse the grouping kernels’ equality representations.
    [Exact numeric SUM](spec/design/go-typed-execution.md#exact-numeric-sum)
    keeps small running totals inline through the shared SUM and AVG fold.
    [Fixed-width decimals](spec/design/go-typed-execution.md#fixed-width-decimal-inputs)
    support exact comparisons and grouped extrema alongside ordered sums
    on packed slots and owned projections.
    [Resident decimal keys](spec/design/go-typed-execution.md#resident-fixed-decimal-keys)
    support GROUP BY, SELECT DISTINCT and COUNT(DISTINCT).
    [Decimal hash joins](spec/design/go-typed-execution.md#fixed-decimal-hash-joins)
    compare fixed decimal keys across different scales on resident inputs.
    [Decimal arithmetic](spec/design/go-typed-execution.md#fixed-decimal-arithmetic)
    feeds computed coefficients such as `price * quantity` to those folds
    [across pipeline links and bounded materializations](spec/design/go-typed-execution.md#computed-decimals-across-operators).
    [Shared projection and join costs](spec/design/go-typed-execution.md#shared-projection-and-join-costs)
    cover column-wise block fills and resident match storage.
    [Point bounds and dense extrema](spec/design/go-typed-execution.md#point-bounds-and-dense-extrema)
    follow up on the two remaining Go controls.
    [Resident COUNT(DISTINCT)](spec/design/go-typed-execution.md#resident-countdistinct)
    shares typed membership for one direct, ungrouped column.
    [Scalar membership readers](spec/design/go-typed-execution.md#scalar-membership-readers)
    consume typed subquery results for IN and quantified comparisons.
    [Repeated probes](spec/design/go-typed-execution.md#repeated-probes) share an
    ordered prefix cost across cores and reuse equality sets in Go.
    [Window ordering and spools](spec/design/go-typed-execution.md#window-ordering-and-intermediate-spools)
    cover ROW_NUMBER over owned inputs and storage reuse in the blocking executor.
    [Compact sort keys](spec/design/go-typed-execution.md#compact-sort-keys)
    share the position vector across typed ORDER BY and ROW_NUMBER sorts.
    [Radix sorting](spec/design/go-typed-execution.md#radix-sorting-packed-keys)
    reuses spare bits for stable byte passes on narrow ranks.
    [Wide ranks](spec/design/go-typed-execution.md#bounded-scratch-for-wide-radix-keys)
    share a bounded scratch buffer across buckets of a larger sort.
    [Filtered hash joins](spec/design/go-typed-execution.md#filtered-base-inputs-to-resident-hash-joins)
    keep surviving base rows in typed blocks on either input.
    [Materialized pipelines](spec/design/go-typed-execution.md#writing-inline-pipelines-into-materialized-relations)
    write selected projections directly into owned blocks.
    [Ordered residual predicates](spec/design/go-typed-execution.md#ordered-residual-predicates-on-typed-inputs)
    filter resident blocks with a reusable scratch row.
    [UNION ALL](spec/design/go-typed-execution.md#union-all-as-a-typed-relation)
    combines compatible arms in typed blocks and reuses unfiltered spools.
    [Set-level ordering and slicing](spec/design/go-typed-execution.md#set-level-order-by-limit-and-offset)
    keep positions typed until the result reaches a row consumer.
    See the [post-radix review](bench/go-row-materialization/results/2026-12-20/report.md)
    for the original measurements. The [review after fixed-decimal joins](bench/go-row-materialization/results/2026-12-20/postjoin/report.md)
    motivated [skipping batch setup on point intervals](spec/design/go-typed-execution.md#computed-projections-on-point-intervals).
    [Ordered resident hash joins](spec/design/go-typed-execution.md#ordering-resident-hash-join-matches)
    keep input positions through the sort and project the selected window.
    [Resident group results](spec/design/go-typed-execution.md#resident-group-results)
    keep [computed keys](spec/design/go-typed-execution.md#computed-grouping-keys)
    and aggregate slots in typed blocks through [HAVING and computed ordering](spec/design/go-typed-execution.md#having-and-computed-group-ordering)
    and project the selected groups. [Computed text ordering](spec/design/go-typed-execution.md#computed-text-ordering-after-grouping)
    can transfer a decorated prefix to the bounded sorter. [Packed expression grouping](spec/design/go-typed-execution.md#typed-grouping-expressions-on-packed-leaves)
    shares key evaluation and lookup with pipelines, including
    [fixed-width composite keys](spec/design/go-typed-execution.md#fixed-width-composite-grouping-keys)
    and [computed text keys](spec/design/go-typed-execution.md#computed-text-grouping-keys).
    [Shared text expressions](spec/design/go-typed-execution.md#shared-text-expressions)
    also serve projection, filters and grouped ordering.
    [Single text keys](spec/design/go-typed-execution.md#retained-text-group-representatives)
    retain typed representatives through group finalization.
    [Dense folds](spec/design/go-typed-execution.md#compact-dense-group-state)
    retain keys and [live reductions](spec/design/go-typed-execution.md#compact-live-aggregate-state)
    by ordinal until row replay. [Exact AVG](spec/design/go-typed-execution.md#exact-decimal-avg-finalization)
    shares short division with numeric expressions. [Packed integer AVG](spec/design/go-typed-execution.md#packed-integer-avg)
    uses the same exact prefix accumulator for all three integer widths.
    [Exact numeric group results](spec/design/go-typed-execution.md#exact-numeric-group-results)
    retain per-group scale through ordering and projection.
    [Repeated group aggregates](spec/design/go-typed-execution.md#repeated-group-aggregates)
    share reductions while keeping the logical charges for each call.
    [Exact SUM and AVG](spec/design/go-typed-execution.md#shared-exact-totals)
    share a running total and finalize separately.
    [COUNT on the same operand](spec/design/go-typed-execution.md#reusing-the-avg-count)
    can read the non-NULL count from AVG.
    [Paired fixed decimal extrema](spec/design/go-typed-execution.md#paired-fixed-decimal-extrema)
    compare each input against both bounds and retain native group winners.
    [Individual extrema](spec/design/go-typed-execution.md#individual-fixed-decimal-extrema)
    retain one native decimal winner per group and operand.
    [Temporary group positions](spec/design/go-typed-execution.md#temporary-group-positions)
    use bounded scratch for pending text and decimal reductions.
    [Grouped text extrema](spec/design/go-typed-execution.md#native-grouped-text-winners)
    own UTF-8 winners and share their spans with typed output.
    [Materialized text](spec/design/go-typed-execution.md#packing-text-in-owned-relations)
    packs short values into shared buffers owned by the relation.
    [Retained text spans](spec/design/go-typed-execution.md#compact-text-spans-in-retained-blocks)
    use block-local offsets for short text.
    [Text extrema](spec/design/go-typed-execution.md#character-counts-for-typed-text-extrema)
    meter comparisons directly on validated UTF-8 spans.
    [Text predicates](spec/design/go-typed-execution.md#character-counts-for-text-predicates)
    share the counter and use known operand widths to bound the scan.
    [Integer primary-key operands](spec/design/go-typed-execution.md#integer-primary-keys-as-aggregate-operands)
    let packed aggregates keep their typed filters when reducing a key.
    [Computed text scratch](spec/design/go-typed-execution.md#reusing-computed-text-scratch)
    reuses bounded storage across input windows.
    [Packed text validation](spec/design/go-typed-execution.md#sharing-packed-text-validation)
    is shared by typed readers of an immutable resident column.
    [Metered group results](spec/design/go-typed-execution.md#resident-group-results-under-cost-ceilings)
    retain typed finalization and ordering inside the packed aggregate attempt.
    [Metered exact aggregates](spec/design/go-typed-execution.md#exact-aggregate-state-under-cost-ceilings)
    share native totals and counts while charging every logical prefix.
    [Metered extrema](spec/design/go-typed-execution.md#packed-extrema-under-cost-ceilings)
    retain native decimal and text winners in packed scans.
    The [query memory profile](bench/go-row-materialization/results/2026-12-21/memory/report.md)
    led to [bounded decimal group admission](spec/design/go-typed-execution.md#typed-execution-with-a-live-query-memory-account).
    [Resident group output](spec/design/go-typed-execution.md#resident-group-output-with-a-live-query-memory-account)
    carries typed results through HAVING and ordering under finite accounts.
    [Materialized CTE aggregates](spec/design/go-typed-execution.md#materialized-cte-aggregates-with-a-live-memory-account)
    retain typed inputs under these limits. [Resident hash joins](spec/design/go-typed-execution.md#resident-hash-joins-with-a-live-query-memory-account)
    carry this through probing, aggregation and ordered match positions.
    [Resident DISTINCT](spec/design/go-typed-execution.md#resident-distinct-with-a-live-query-memory-account)
    covers direct SELECT DISTINCT and COUNT(DISTINCT) keys under these limits.
    [ROW_NUMBER](spec/design/go-typed-execution.md#row_number-with-a-live-query-memory-account)
    keeps owned inputs typed through partitioning and final ordering.
    Following the [combined limits review](bench/go-row-materialization/results/2026-12-22/review/report.md),
    [materialized CTE aggregates](spec/design/go-typed-execution.md#materialized-cte-aggregates-under-cost-ceilings)
    retain typed filtering, accumulation and group ordering under
    statement and lifetime cost ceilings, including with a memory limit.
    [Materialized CTE readers](spec/design/go-typed-execution.md#accounting-for-readers-of-materialized-ctes)
    also keep direct DISTINCT, COUNT(DISTINCT) and ROW_NUMBER typed
    with both limits active. Use this setting as the performance baseline.
    [Resident hash joins with both limits](spec/design/go-typed-execution.md#resident-hash-joins-with-both-limits)
    keep typed build and probe inputs, aggregate batches and ordered match positions.
    [Inline pipelines with both limits](spec/design/go-typed-execution.md#inline-pipelines-with-both-limits)
    batch chained filters and projections into whole aggregates, groups and owned CTE blocks.
    [Derived projections over materialized CTEs](spec/design/go-typed-execution.md#derived-projections-above-materialized-ctes)
    retain typed input through intermediate projections under both limits.
  - [x] [Rust and TypeScript baselines with both limits](bench/typed-execution/results/2026-12-22/report.md)
    cover 17 prepared workloads with matching answers, cursor costs and peaks across all three cores.
  - [x] Resolve the [session cost discrepancy](bench/typed-execution/results/2026-12-22/report.md#accounting-finding)
    across all cores. Check both meters on conformance drains and enforce
    the combined statement ceiling at WITH boundaries.
  - [x] [Port typed inline execution](spec/design/go-typed-execution.md#first-rust-and-typescript-port)
    in Rust and TypeScript. Carry a nullable integer filter and computed projection
    into SUM and COUNT through a derived table and a single-use inline CTE.
  - [x] [Owned integer CTE blocks](spec/design/go-typed-execution.md#owned-integer-ctes-in-rust-and-typescript)
    in Rust and TypeScript with independent aggregate readers, mixed row
    consumers, limited inline producers and bounded-spill handoff.
  - [x] [Integer chains and grouping](spec/design/go-typed-execution.md#integer-chains-and-grouping-in-rust-and-typescript)
    in Rust and TypeScript. Fuse COUNT, SUM, MIN and MAX over inline
    projections and owned CTE inputs with cost and memory limits.
  - [x] [Exact reductions over projected integers](spec/design/layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
    across inline projections and materialized CTE readers. Keep integer
    inputs available to other consumers of the same batch.
  - [x] Reuse bounded integer windows, selections and group ordinals
    [through projection chains](spec/design/layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs).
    Compare direct, inline and materialized readers with `mise run bench:projection_pairs`.
  - [x] Share immutable storage and avoid intermediate copies when
    [reading materialized CTEs](spec/design/layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs).
    Keep each reader's positions, window and reductions independent.
  - [x] [Reduce temporary Go allocations](spec/design/go-typed-execution.md#temporary-planning-storage)
    in deferred planning, grouping and materialized CTEs under both ceilings.
  - [x] [Compact Go resolved expressions and planning state](spec/design/go-typed-execution.md#resolved-expressions-and-plans)
    while preserving rewrite, parameter binding and plan reuse.
  - [x] [Computed grouping keys on typed inputs](spec/design/layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
    through buffered CTEs and derived projections with independent readers,
    cost limits and bounded-spill fallback.
  - [x] [Floating-point operands across intermediate results](spec/design/go-typed-execution.md#floating-point-operands-across-intermediate-results)
    with nullable real, double precision and integer aggregates sharing a group.
  - [x] [Direct packed floating-point aggregation](spec/design/packed-leaf.md)
    with typed reads and shared reductions under both cost limits.
  - [x] [Text in Rust and TypeScript inline chains](spec/design/go-typed-execution.md#text-in-rust-and-typescript-inline-chains)
    with reverse batches, predicate short-circuiting, projected aliases
    and grouped text extrema alongside integer aggregates.
  - [x] [Fixed decimals in Rust and TypeScript inline chains](spec/design/go-typed-execution.md#fixed-decimals-in-rust-and-typescript-inline-chains)
    with exact arithmetic projections and shared grouped SUM and AVG.
  - [x] [Resident group output in Rust and TypeScript](spec/design/go-typed-execution.md#resident-group-output-in-rust-and-typescript-inline-chains)
    with typed finalization, stable position ordering and lazy LIMIT windows.
  - [x] [HAVING and computed keys in Rust and TypeScript](spec/design/go-typed-execution.md#having-and-computed-keys-in-rust-and-typescript-inline-chains)
    over finalized group columns with ordered evaluation and spill handoff.
  - [x] [Direct resident group output in Rust and TypeScript](spec/design/go-typed-execution.md#direct-resident-group-output-in-rust-and-typescript)
    sharing the typed window across packed and in-memory base scans.
  - [x] [Native direct grouped folds in Rust and TypeScript](spec/design/go-typed-execution.md#native-direct-grouped-folds-in-rust-and-typescript)
    using the chain accumulators for integer keys over full and bounded scans.
  - [x] [Share computed decimal operands in Rust and TypeScript](spec/design/go-typed-execution.md#shared-computed-decimal-operands-in-rust-and-typescript)
    and reuse exact SUM and AVG totals while preserving each logical charge.
  - [x] [Profile and optimize TypeScript decimal scans and finalization](spec/design/go-typed-execution.md#typescript-decimal-scan-and-finalization-costs)
    across packed slot widths, decimal work accounting and grouped AVG.
  - [x] [Direct integer buckets and shared inputs](spec/design/go-typed-execution.md#direct-integer-buckets-and-shared-inputs)
    across all three cores, with path checks for single and paired keys.
  - [x] [Conditional integer grouping keys](spec/design/go-typed-execution.md#conditional-integer-grouping-keys)
    with short-circuit division and charges for the arms actually taken.
  - [x] [Compact TypeScript group state](spec/design/go-typed-execution.md#compact-group-state-in-typescript)
    and transfer integer and text columns directly into group output.
  - [x] [Read elided integer primary keys directly in TypeScript](spec/design/packed-leaf.md)
    and compare grouping and filtered projections against identical stored columns.
  - [x] [Share integer inputs in TypeScript](spec/design/go-typed-execution.md#shared-integer-inputs-in-typescript)
    across typed predicates, grouping expressions and projections.
  - [x] [Stream terminal projection windows in Rust and TypeScript](spec/design/go-typed-execution.md#terminal-projection-windows-in-rust-and-typescript)
    over typed inline integer chains in both scan directions.
  - [x] [Measure TypeScript integer folds in both query orders](spec/design/go-typed-execution.md#query-order-and-typescript-integer-folds)
    and bind packed inputs once per range before folding filtered results.
  - [x] [Stream terminal text windows in Rust and TypeScript](spec/design/go-typed-execution.md#terminal-text-windows-in-rust-and-typescript)
    with nullable aliases, prefix and comparison filters, and owned output text.
  - [x] [Stream terminal decimal windows in Rust and TypeScript](spec/design/go-typed-execution.md#terminal-decimal-windows-in-rust-and-typescript)
    with exact arithmetic, shared products and per-position cost checks.
  - [x] [Evaluate decimal predicates in Rust and TypeScript](spec/design/go-typed-execution.md#decimal-predicates-in-rust-and-typescript)
    on stored columns, computed expressions and inline aliases.
  - [x] [Retain decimal extrema in Rust and TypeScript](spec/design/go-typed-execution.md#decimal-extrema-in-rust-and-typescript)
    through whole and grouped folds, computed operands and ordering.
  - [x] [Group by decimal keys in Rust and TypeScript](spec/design/go-typed-execution.md#decimal-grouping-keys-in-rust-and-typescript)
    for stored columns, computed expressions and inline aliases.
  - [x] [Group by multiple native columns in Rust and TypeScript](spec/design/go-typed-execution.md#multiple-grouping-columns-in-rust-and-typescript)
    across scans, inline projections and owned integer blocks.
  - [x] [Group on stored byte bodies](spec/design/memory.md#54-lanes)
    with bytewise class equality, including nullable tuples and bounded spill.
  - [x] [Group on computed text over retained columns](spec/design/go-typed-execution.md#computed-text-on-retained-columns)
    with typed integer casts and accounting for every decorated input.
  - [x] [Reduce decoding and copying for large text groups](spec/design/large-values.md#17-grouping-on-stored-text)
    while preserving exact key equality, logical charges and spill.
  - [x] [Reuse long text in DISTINCT sets](spec/design/large-values.md#18-distinct-on-long-text)
    with full equality checks, bounded collision handling and unchanged spill accounting.
  - [x] [Share resolved bodies within a record](spec/design/large-values.md#19-sharing-a-resolved-body-within-one-record)
    and reuse bounded overflow-page buffers without changing logical charges.
  - [x] [Decode consecutive short LZ4 matches](spec/fileformat/lz4.md#3-the-decoder)
    with bounded word copies and per-token validation of the decoded prefix.
  - [x] [Use stored lengths and nullness](spec/design/large-values.md#20-reads-from-stored-metadata)
    for direct byte and bit counts, with lazy payload validation and unchanged scan charges.
  - [x] [Compare stored lengths](spec/design/packed-leaf.md) with literal and bound
    integer thresholds and share header reads with scan accounting in count reductions.
  - [x] [Count characters in stored text](spec/design/large-values.md#21-character-counts-on-stored-text)
    for direct aggregate operands, validating compressed ASCII without expanding matches.
  - [x] Validate [repeated UTF-8 regions](spec/fileformat/lz4.md#counting-a-repeated-utf-8-region)
    once in Rust, Go and TypeScript, meter character work using bytes and
    continuation counts, and [estimate surviving widths](spec/design/estimator.md#112-character-work-after-a-size-filter)
    from byte and bit bounds.
  - [x] [Extend resident operators in Rust and TypeScript](spec/design/go-typed-execution.md#resident-operators-in-rust-and-typescript)
    through owned text and decimal blocks, joins, ordered projections, scalar
    lanes, distinct and membership, windows and set concatenation.

---

## Maybes (keep the door open — do NOT schedule)

Not backlog: doors nearer-term work must not quietly close.

- **Other access paths and query languages** beside SQL over the same storage and type core (§9
  keeps a sub-SQL `getValue` seam open).
- **Graph and vector workloads**, e.g. a vector index as another physical layout.
- **More collation** — curated tailorings, nondeterministic collations, `LIKE` under non-`C`, CLDR
  `shifted`, CJK tier-3 ([collation.md §14](spec/design/collation.md)).
  - _follow-on:_ collatable host types (builtin-registration.md §7 step 7g, §8 item 21; deferred
    2026-12-11): designed with nondeterministic collations and collation-aware `LIKE` when they
    land — a `citext`-like host type's case-insensitivity from a collation (§3.6 item 4).
- **Full-text search** — a type pair, a tokenizer/stemmer bundle loaded through the `Environment`,
  and a GIN opclass.
