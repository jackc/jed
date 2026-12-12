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
- [x] **`DISTINCT ON`.** → [grammar.md §11.1](spec/design/grammar.md)
  - [ ] _follow-on:_ plan a `DISTINCT ON` with its `LIMIT`. Today an order-only index walk, which
    rule 5 adds only under a `LIMIT`, is never a candidate, and the estimate of a streaming
    `DISTINCT ON` (like a streaming `DISTINCT`) does not model the early stop (planner.md §4,
    estimator.md §8.3).
- [x] **`f(*)` and column-definition lists match PG.** → [aggregates.md §5](spec/design/aggregates.md)
  - [ ] _follow-on:_ error codes that still differ from PG (unrelated to `*`): a window function
    without `OVER` (`lag()`, `ntile()`, `first_value()`) is 42809 in jed and 42883 in PG.
    `lower('a') OVER ()` and `count(*) WITHIN GROUP (ORDER BY a)` are 42883 in jed and 42809
    in PG. Pin the corrected codes in the corpus.
  - [ ] _follow-on:_ `FROM f()` (an empty argument list) fails to parse (42601), and a scalar
    function in `FROM` (`FROM lower('a')`) is unsupported (42883); PG accepts both.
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
- [ ] **View dependencies on overloaded definitions.** A view using `tsum(x)` on an `i32` column
  can silently switch to `tsum(i64)` on `DROP AGGREGATE tsum(i32)` if the plan print stays the same.
  Check the exact aggregate, function or operator signature at DROP while preserving late binding
  for views. The stored-expression bindings in [extensibility.md §8.0](spec/design/extensibility.md)
  cover indexes, checks and stored generation expressions.

---

## The type system (§4)

- [x] **Array element typmods.** → [array.md §13](spec/design/array.md)
  - [ ] _follow-on:_ `ALTER COLUMN … TYPE varchar(n)` / `varchar(n)[]` / `char(n)` / `char(n)[]`
    without `USING` converts by the explicit cast, cutting an over-long value; PostgreSQL converts by
    assignment and raises `22001` ([array.md §10.12](spec/design/array.md), [alter.md §3.3](spec/design/alter.md),
    [bpchar.md §10](spec/design/bpchar.md)). Scalar and array alike.
  - [ ] _follow-on:_ the composite text literal (`'(…)'::t`, `record_in`) applies a `varchar(n)` or
    `char(n)` field's typmod — or a `varchar(n)[]` / `char(n)[]` field's, per element — by the
    explicit-cast rule and cuts; PostgreSQL reads each field by its type's input with the typmod and
    raises `22001`.
  - [ ] _follow-on:_ the `T[n]`, `T ARRAY` and `T ARRAY[n]` type spellings (`42601` today,
    [array.md §1](spec/design/array.md)) and the `ARRAY(subquery)` constructor.
- [x] **Exact `decimal`.** → [decimal.md](spec/design/decimal.md)
  - [ ] _follow-on:_ base plus offsets (region kinds 1 and 6) for the 16-byte `numeric(p,s)` slot of
    format v61, which is always a plain region today: the offset measure and the in-place region
    reads are 64-bit in every core, and an 8-byte offset width would need allowing for a 16-byte
    column ([decimal.md §6a](spec/design/decimal.md), [leaf-structural.md](spec/design/leaf-structural.md)).
  - [ ] _follow-on (TS):_ `decimal_arith_scan` (about 2× Rust/Go) and `decimal_order_by_limit` (about
    4× Rust) ([benchmarks.md §11](spec/design/benchmarks.md)).
  - [ ] _follow-on:_ widen the columnar aggregate lane — non-integer and multi-column keys, `GROUP BY`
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
  - [ ] _follow-on:_ check the nesting limit when decoding a stored `jsonpath` (`XX001` on a
    malformed body). The decoder currently validates only UTF-8 in the stored canonical text
    ([jsonpath.md §1](spec/design/jsonpath.md), [json.md §6.4](spec/design/json.md)).
- [x] **Composite types.** → [composite.md](spec/design/composite.md)
  - [ ] _follow-on:_ an array-of-composite field as a key, and a composite foreign key (`0A000`).
  - [ ] _follow-on:_ comparing an anonymous record with a composite of dissimilar field types:
    `ROW(2.0, 'x') = ANY(pts)` over a `(x i32, tag text)` array returns false where PostgreSQL raises
    `42804` (*cannot compare dissimilar column types*), and an integer field of another width is
    accepted where PostgreSQL rejects it ([composite.md](spec/design/composite.md)).
  - [ ] _follow-on:_ `DROP TYPE` / `DROP DOMAIN … CASCADE` dropping what uses the type — a column or
    composite field of it, and a default, constraint, index, or generated column whose stored
    expression names it, as PostgreSQL does (`0A000` today — [composite.md §7](spec/design/composite.md)).
- [x] **Enum types.** → [enum.md](spec/design/enum.md)
  - [ ] _follow-on:_ `ALTER TYPE … RENAME VALUE` — needs every persisted expression text that names
    the old label (defaults, checks, predicates, view bodies, generated columns) rewritten first
    ([enum.md §1.1](spec/design/enum.md)).
  - [ ] _follow-on:_ adapt a bare string literal to an enum inside a row constructor
    (`(m, n) = ('ok', 'sad')`, `42883` today — [enum.md §8](spec/design/enum.md)).
- [x] **Domains.** → [domain.md](spec/design/domain.md)
  - [ ] _follow-on:_ keep the domain of a `CREATE TABLE … AS` / view output column that is a bare
    domain-typed column or a domain cast, so the new table's column keeps the constraints (it takes
    the base type today — [domain.md §8](spec/design/domain.md)).
  - [ ] _follow-on:_ domains in column-definition lists (`JSON_TABLE`, `json[b]_to_record`,
    `AS x(a d)`) and `json[b]_populate_record` into a composite with domain-typed fields (`0A000`
    today — [domain.md §4](spec/design/domain.md)).
  - [ ] _follow-on:_ a cast to a collated domain derives the domain's collation, as PostgreSQL's
    `CoerceToDomain` does ([domain.md §8](spec/design/domain.md)).
  - [ ] _follow-on:_ `ALTER DOMAIN … RENAME TO` while a view or stored expression names the domain —
    rewrite those texts instead of refusing (`0A000` today, only while one names the domain as a
    type — [domain.md §5](spec/design/domain.md)).
  - [ ] _follow-on:_ an array of a domain whose base is an array (`0A000` today), with nested-array
    domains ([domain.md §2](spec/design/domain.md)).
  - [ ] _follow-on:_ `jed_types` rows for domains and enums, with their `kind`
    ([introspection.md §5.3](spec/design/introspection.md)).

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
  - [ ] _follow-on:_ a multi-column GiST read that leaves a key column unconstrained (NULL leaf
    components, a format change) and a multi-column index-nested-loop sibling bound (gist.md §5.2,
    §11).
  - [ ] _follow-on (each once its type/operator surface exists):_ opclasses for multiranges, a future
    map type, `pg_trgm`-style trigram `text`, and `intarray`-style array signatures.
- [ ] **CLI dump** — emit enum, domain and composite definitions before tables that use them
  so those tables replay ([cli.md §3](spec/design/cli.md)).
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

- [x] **Runtime query-compilation investigation.** → [investigation](spec/design/query-compilation-investigation.md), [experiment contract](spec/design/execution-specialization-experiments.md), [Go results](bench/go-specialization/README.md)
  - [ ] **Rust cached typed programs** — [proposal](spec/design/rust-expression-specialization.md).
  - [ ] **TS CSP-compatible specialization** — [proposal](spec/design/ts-expression-specialization.md).
- [x] **Cost as a plan input.** → [estimator.md](spec/design/estimator.md), [statistics.md](spec/design/statistics.md), [explain.md](spec/design/explain.md)
  - [ ] _follow-on:_ EXPLAIN given values fails with 42601 ("statement expects 0") when a `$N`
    appears only where estimation does not resolve — an `INSERT … VALUES` slot, and likely an
    `UPDATE … SET` value or a RETURNING item: the typing pass of `estimate_explain` /
    `estimateExplain` types only what it estimates. Type the whole statement there, in every core.
    _(size: S)_
  - [ ] _follow-on:_ `f64key IN (SELECT f32col)` (and the reverse) still full-scans: a membership
    subquery's point set keeps the same-width lane rule ([memory.md §5.4](spec/design/memory.md));
    the `= ANY(array)` float pair is landed. _(size: S)_
  - [ ] _follow-on:_ fold an uncorrelated subquery inside a nested `WITH` node's body once; it still
    runs per evaluation of the node (cost.md "Where an uncorrelated subquery is not folded"). Needs a
    per-subquery test that it reads none of the node's own CTEs. _(size: S)_
  - [ ] _follow-on:_ statistics quality — pattern selectivity, multi-column correlation, configurable
    targets, MCV-aware join skew, automatic analyze, facts for composite/array/json, GIN term
    statistics for `<@`, an element-count histogram for array `=`, and histogram interpolation for
    floats and `interval` ([statistics.md §6.2](spec/design/statistics.md)).
  - [ ] _follow-on:_ broader physical search — costed outer/barrier shapes, bushy trees, adaptive
    re-planning; each needs a bounded deterministic contract.
  - [ ] _follow-on:_ cost the joins that still take an index nested loop unconditionally — a
    derived table, `VALUES`, set-returning function, CTE or set operation as the outer side, and a
    `LEFT JOIN` onto a PK. Since PK point descents into a multi-leaf inner charge `index_fetch`, each
    probe of such an inner costs 32 more than a hash join or plain nested loop might. Compare them
    with hash join / nested loop like a base-table join. _(size: M)_
  - [ ] _follow-on:_ price the binary search of a one-leaf PK descent. Such a descent charges no
    `index_fetch` (cost.md §3), so an index-nested-loop probe of a one-leaf inner meters 2 units
    (page + row) and beats a hash join on the estimate, yet the hash join measured 1.6× faster on
    `join_tiny_pk_inner` (5,000 outer rows into a 20-row inner; benchmarks.md "Cost as a plan input
    follow-ons"). A charge of about the leaf's key comparisons (≈ log2 of its rows) would flip that
    join and still keep `pk_point_tiny`'s descent below a one-leaf full scan. Re-pins every one-leaf
    point lookup. _(size: M)_
  - [ ] _follow-on:_ an un-analyzed composite-PK prefix bound estimates its leading equality at the
    default `equality` fraction (6 of 1,200 rows where 400 match) and so beats a small all-point
    tuple set it contains on the set's `index_fetch` charges (`query/composite_key_set_explain.test`
    before `ANALYZE`: 47 estimated, 2,801 actual, against the set's 122). A row floor at the set's
    estimate cannot flip it — the set already estimates fewer rows; the set loses on fetches. Needs
    a structural rows-per-prefix estimate for a composite key without statistics, or a dominance
    rule that does not hurt a large array (each tuple point is its own descent). _(size: M)_
  - [ ] _follow-on:_ the hash join's estimate runs about 3× its metered charge (50,000 outer rows
    into a 1,000-row PK inner: 4.2M estimated, 1.26M metered), so into a 3,000-row (multi-leaf) PK
    inner the planner keeps the index nested loop (1.95M actual). Tighten the hash join's
    build/probe estimate against its metered charge. _(size: S)_
- [ ] **Parallel execution within a query** — scans, joins, aggregation and sorts across threads over
  the pinned snapshot, with results, cost and errors identical to serial execution
  ([determinism.md](spec/design/determinism.md)). Needs a thread-count options knob and a
  design doc first. _(size: XL)_
- [x] **Predicate pushdown + contradiction detection.** → [planner.md §3](spec/design/planner.md)
  - [ ] _follow-on:_ push into each reference of a multiply-referenced `NOT MATERIALIZED` CTE. Each
    reference would plan its own copy of the body with its own pushed conjuncts, so planning work
    grows with references × body size; needs a specified planning-work bound (and a cost decision
    for the re-planned copies) before any core implements it. _(size: M)_
  - [ ] _follow-on:_ push into a CTE referenced from a data-modifying part (`WITH c AS (SELECT …)
    UPDATE t … FROM c WHERE c.k = 1`). A data-modifying part is planned only when it runs, after
    the `WITH` has fixed each CTE's mode from the static reference count, so such a reference
    disqualifies inlining (planner.md §3.4); the DML planners' FROM / USING references would have to
    expand the body themselves, in all three cores. _(size: M)_
  - [ ] _follow-on:_ push through a lateral relation (a conjunct on a `LATERAL (SELECT …)` output into
    its body). The body must be re-planned against the prefix scope of the relations before it
    (`plan_derived_bodies` / `planDerivedBodies` rebuild over `finalized[..i]`), in all three
    planners. _(size: M)_
  - [ ] _follow-on:_ more safe-conjunct proofs ([planner.md §3.5](spec/design/planner.md)): a regex
    flag string or `SIMILAR TO … ESCAPE` pattern proven at plan time, and the remaining trapping
    built-ins whose trap is value-provable (`substr` with a literal non-negative length, say).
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
  - [ ] _follow-on:_ fold a timestamptz subtree whose evaluation reads no zone (a comparison of two
    instants, `tstz - tstz`); today every timestamptz value is outside the fold domain. _(size: S)_
  - [ ] _follow-on:_ CSE (each evaluation of a repeated subexpression charges today; a cost decision
    and a cross-core rule for which repeats are shared). _(size: L)_
  - [ ] _follow-on:_ elide a pushed recheck an access bound already guarantees (`id = 5` stays a
    filter over the PK-bound scan and charges one `operator_eval` per fetched row). Re-pins most
    point- and range-lookup costs in every core; each access-path kind (PK, secondary range, GIN,
    GiST, interval set) needs its own proof that the bound implies the conjunct. _(size: L)_

---

## Storage (§9)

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
  - [ ] _decide (maintainer):_ the public backup API and CLI command. Each core has only a test-only
    entry point (`BackupForTesting` and equivalents).
  - [ ] _follow-on:_ back up a file attachment, and to an OPFS destination.
  - [ ] **Phase 7 — replication**: the tee, retained log, `subscribe`, lineage and timelines (a format
    change), replicas, and the encryption key-block item ([replication.md](spec/design/replication.md)).
- [x] **Encryption at rest.** → [encryption.md](spec/design/encryption.md), [encrypted.md](spec/fileformat/encrypted.md)
  - [ ] _follow-on:_ measure the browser's Argon2id cost.
  - [ ] _follow-on (2026-11 review, [encryption.md §9](spec/design/encryption.md)):_ a host API for the
    rollback anchor (the newest meta slot's tag after a commit, checked at open); a simulator oracle
    that no `(key, nonce)` pair repeats; passphrase hardening (refuse an empty passphrase, an Argon2id
    floor at `create`, a host-set ceiling on the KDF cost an opened key block may demand); a model
    (TLA+ or similar) of the replication key-block item before building it.
- [x] **File compaction.** → [api.md §2.6](spec/design/api.md)
  - [ ] _follow-on:_ repack half-empty leaves, and change `page_size` during the rewrite. _(size: M)_
- [x] **Sort and hash spill.** → [spill.md](spec/design/spill.md), [memory.md](spec/design/memory.md)
  - [ ] _follow-on:_ host scratch storage for OPFS/WASI (see *OPFS disk-spill*).
  - [ ] _follow-on:_ page the interior skeleton and bound the workspace of GiST bulk builds
    ([memory.md §8](spec/design/memory.md)).
- [x] **Per-row key metering.** → [cost.md §3](spec/design/cost.md)
  - [ ] _follow-on:_ price the key units in the estimator from analyzed widths ([estimator.md §2](spec/design/estimator.md)).
- [x] **Point-lookup, cold-read and INSERT performance.** → [benchmarks.md](spec/design/benchmarks.md), [pager.md](spec/design/pager.md)
  - [ ] _follow-on:_ Rust's in-place dirty DELETE/rebalance ([transactions.md §3](spec/design/transactions.md))
    for Go and TS. Measure first. _(size: M)_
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
  - [ ] _follow-on:_ the TS async runtime: `dataVersion` as a worker request and events forwarded to
    a main-thread hook (§8).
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
  - [ ] _follow-on:_ pre-existing gaps found while retiring the members: TS
    `integrityCheck(…, {constraints: true})` fails `42704` on any domain-typed column; ANALYZE over a
    `time` column has no corpus record (TS and Rust each needed a key-encoder fix only a probe caught).
    _(size: S)_
- [x] **Host scalar functions.** → [extensibility.md §4.2](spec/design/extensibility.md)
  - [ ] _follow-on:_ batch index-driven streaming scans, streaming joins and join conditions,
    filters evaluated inside tree walks, filtered or spilled aggregate operands, remaining
    `MERGE` assignments, `INSERT … VALUES` and index builds and maintenance. Support arguments
    beyond columns, constants and parameters (§4.2.1). _(size: M)_
  - [ ] _follow-on:_ fixed composite, enum and domain slots, and runtime enforcement of `cross_core`.
  - [ ] _follow-on:_ lane forms for `interval`, `decimal` and `jsonb`, direct views of stored leaf
    regions, and consistent UTF-8 validation of row, batch and lane text results.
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
  - [ ] _follow-on:_ allow a third type modifier, align TS validation of the apply routine with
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
  - [ ] Decide how each core will implement SIMD column kernels (§14 item 4).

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
- **A logical changeset stream**, beside block-shipping replication.
