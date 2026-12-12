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

- [x] **Predicate forms** (`IN`/`BETWEEN`/`LIKE`/`ILIKE`/`CASE`, regex, `SIMILAR TO`). → grammar.md §20–§23, [regex.md](spec/design/regex.md)
- [x] **Scalar string functions.** → [string-functions.md](spec/design/string-functions.md)
  - [ ] _follow-on:_ full-Unicode `initcap` word classification and non-ASCII titlecasing.
- [x] **Named and DEFAULT function arguments.** → [functions.md §11](spec/design/functions.md)
  - [ ] _follow-on:_ non-integer DEFAULT values (no consumer yet).
- [x] **`DISTINCT ON`.** → [grammar.md §11.1](spec/design/grammar.md)
  - [ ] _follow-on:_ plan a `DISTINCT ON` with its `LIMIT`. Today an order-only index walk, which
    rule 5 adds only under a `LIMIT`, is never a candidate, and the estimate of a streaming
    `DISTINCT ON` (like a streaming `DISTINCT`) does not model the early stop (planner.md §4,
    estimator.md §8.3).
- [x] **`f(*)` and column-definition lists match PG.** → [aggregates.md §5](spec/design/aggregates.md)
  - [ ] _follow-on:_ error codes that still differ from PG (unrelated to `*`): a window function
    without `OVER` (`lag()`, `ntile()`, `first_value()`) is 42809 in jed and 42883 in PG; `count()`
    is 42883 in jed and 42809 in PG; `lower('a') OVER ()` is 42883 in jed and 42809 in PG;
    `count(*) WITHIN GROUP (ORDER BY a)` is 42883 in jed and 42809 in PG. Then pin them in the corpus.
  - [ ] _follow-on:_ `FROM f()` (an empty argument list) fails to parse (42601), and a scalar
    function in `FROM` (`FROM lower('a')`) is unsupported (42883); PG accepts both.
- [ ] **Literal and cast follow-ons after PG-typed integer literals** (builtin-registration.md §8
  items 16–17). Each differs from PostgreSQL and was outside those decisions:
  - integer widths stay interchangeable in an `unnest(record[])` column-definition list
    (composite.md §13), whose reason (the i64 literal) is gone.
  - `INSERT … SELECT 100000 WHERE false` into an i16 column succeeds (PG 22003 at plan);
    `DEFAULT 100000` on an i16 column fails at CREATE (PG at insert).
  - `5000000000::boolean` is 42804 (PG 42846); `to_hex(-1)` is `ffffffffffffffff` (PG `ffffffff`);
    `i64range @> 2` is true (PG 42883); `$1 = $2` types the parameters i64 (PG text).
  - the host APIs read every integer as one 64-bit kind (TS `bigint` for an i32 column).
- [ ] **Dependency on an overloaded definition is by re-resolution.** `DROP AGGREGATE tsum(i32)`
  while a view uses `tsum(x)` over an `i32` column succeeds when a `tsum(i64)` remains: the view
  re-resolves to the other overload with the same plan print and is not counted as a dependent. A
  dependent must record the exact overload it bound (PG's `pg_depend` names the function OID); the
  same check applies to functions and operators.

---

## The type system (§4)

- [x] **`text` + collation, `varchar(n)`, `char(n)`.** → [types.md §11/§15](spec/design/types.md), [collation.md](spec/design/collation.md), [bpchar.md](spec/design/bpchar.md)
  - [ ] _follow-on:_ GIN over `bpchar[]` (`0A000` today — [gin.md](spec/design/gin.md) element
    subset): the term is the text term of the stripped element, as the B-tree key is.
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
  - [x] _follow-on:_ the `time` type, `current_timestamp(p)` / `localtimestamp(p)` / `localtime(p)`,
    and the `timestamp(p) with[out] time zone '…'` typed literal → [time.md](spec/design/time.md)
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
  - [ ] _follow-on:_ when a storable `jsonpath` column lands, its decoder must re-run the compiler's
    nesting gate (`XX001` on a crafted body), as the `jsonb` decoder does ([json.md §6.4](spec/design/json.md)).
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
  - [ ] _follow-on:_ point-lookup / range / key-set pushdown over an enum key, which today scans and
    filters like a composite key ([enum.md §5](spec/design/enum.md)).
  - [ ] _follow-on:_ adapt a bare string literal to an enum inside a row constructor
    (`(m, n) = ('ok', 'sad')`, `42883` today), in a recursive CTE's recursive term (`42804` today),
    and in an `ARRAY[…]` constructor after an enum element (`ARRAY['sad'::mood, 'happy']`, `42804`
    today), as PostgreSQL does ([enum.md §8](spec/design/enum.md)).
- [x] **Domains.** → [domain.md](spec/design/domain.md)
  - [ ] _follow-on:_ keep the domain of a `CREATE TABLE … AS` / view output column that is a bare
    domain-typed column or a domain cast, so the new table's column keeps the constraints (it takes
    the base type today — [domain.md §8](spec/design/domain.md)).
  - [ ] _follow-on:_ domains in column-definition lists (`JSON_TABLE`, `json[b]_to_record`,
    `AS x(a d)`) and `json[b]_populate_record` into a composite with domain-typed fields (`0A000`
    today — [domain.md §4](spec/design/domain.md)).
  - [ ] _follow-on:_ host functions in a domain check or default, with persisted host-function
    dependencies (`0A000` today — [domain.md §1](spec/design/domain.md)).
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

- [x] **Common table expressions.** → [cte.md](spec/design/cte.md), [recursive-cte.md](spec/design/recursive-cte.md), [writable-cte.md](spec/design/writable-cte.md)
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
  - [ ] _follow-on (its own slice + NoREC relation):_ equality or a range *on* a container or enum key
    element (encoding the constant into the bound); today such an element is only stepped over
    after the equality prefix (indexes.md §5.1).
- [x] **GIN indexes.** → [gin.md](spec/design/gin.md)
  - [ ] _follow-on (needs a maintainer decision):_ `jsonb_path_ops`. PostgreSQL defines it clearly
    (path-hash terms; `@>`, `@?`, `@@` only), but jed has no SQL to choose a non-default opclass
    (gin.md §1: the opclass follows from the column type and is not persisted). Adding it needs
    opclass names in `CREATE INDEX` key elements, a persisted per-column opclass (a format bump),
    path-term bytes, and the path_ops jsonpath extraction. Choosing the syntax and catalog shape
    belongs with the opclass registry (extensibility.md §8.2, §14 steps 7–8), not inside a GIN
    follow-on. Another object/document opclass waits on such a type existing.
  - [ ] _follow-on (each its own slice):_ `OR` arms mixing GIN with B-tree or GiST bounds (today a
    `BitmapOr` unions GIN arms only); the multi-arm OR bound offered alongside another GIN candidate
    (today only when none exists); a combined multi-column gather taking more than one conjunct per
    column.
  - [ ] _follow-on:_ composite elements with a `jsonb`, `json`, or array-of-composite field (0A000 —
    gin.md §3/§10; PostgreSQL builds the `jsonb` and array cases and raises 42883 for `json`).
  - [ ] _follow-on:_ a `ROW(...)` constructor query operand is not constant-folded, so a composite
    GIN bound gets the structural estimate instead of term statistics (gin.md §4.6).
- [x] **GiST and `EXCLUDE` constraints.** → [gist.md](spec/design/gist.md), [constraints.md §5](spec/design/constraints.md)
  - [x] Probe a single host GiST key from earlier relations in a join ([gist.md §6.1](spec/design/gist.md)).
  - [x] Bind host function predicates to GiST keys by overload and argument ([host-types.md §7.2.1](spec/design/host-types.md)).
  - [x] Select a named host operator class per GiST key in indexes and exclusions ([host-types.md §7.3](spec/design/host-types.md)).
  - [x] Prune GiST removals using canonical host unions ([host-types.md §7.1](spec/design/host-types.md)).
  - [x] Meter incremental GiST traversals and bound their working memory ([gist.md §4.1](spec/design/gist.md)).
  - [x] Incremental GiST insertion, deletion and update with immutable paths ([gist.md §4.1](spec/design/gist.md)).
  - [x] Reuse unchanged GiST roots and pages across commits ([gist.md §4.1](spec/design/gist.md)).
  - [x] Demand-paged GiST reads, including exclusion probes. See [gist.md §4.1](spec/design/gist.md).
  - [x] Functional GiST indexes over immutable expressions, including host results and named
    classes ([gist.md §5.3](spec/design/gist.md), format v90).
  - [ ] _follow-on:_ general-expression `WITH` operands. Exclusions still store per-column ordinals
    and report conflicting column values ([gist.md §11](spec/design/gist.md)).
  - [x] Host GiST nearest-neighbor ordering with LIMIT, exact rechecks and optional
    PK tie keys ([gist.md §6.2](spec/design/gist.md)).
  - [ ] Decide whether to supply built-in scalar distance operators like PostgreSQL's
    `btree_gist` extension ([gist.md §11](spec/design/gist.md)).
  - [ ] _follow-on, needs decisions:_ `DEFERRABLE` constraints and `SET CONSTRAINTS` — designed in
    [deferrable-constraints.md](spec/design/deferrable-constraints.md); §9 lists the four questions
    (deferrable primary key, pending-set granularity, which meter pays at COMMIT, worth it now).
  - [ ] _follow-on:_ a multi-column GiST read that leaves a key column unconstrained (NULL leaf
    components, a format change) and a multi-column index-nested-loop sibling bound (gist.md §5.2,
    §11).
  - _not planned:_ SP-GiST — a fourth access method whose PostgreSQL opclasses target types jed lacks
    (points, `inet`) or duplicate the B-tree and GiST `range_ops`; revisit with a space-partitioned
    type (gist.md §11).
  - [ ] _follow-on (each once its type/operator surface exists):_ opclasses for multiranges, a future
    map type, `pg_trgm`-style trigram `text`, and `intarray`-style array signatures.
- [x] **`ON CONFLICT`.** → [upsert.md](spec/design/upsert.md)
  - [x] _follow-on:_ re-decided `dml/view_on_conflict.test` and [views.md §15.7](spec/design/views.md)
    to match PostgreSQL 18.7: `DO UPDATE` through a view raises `55000` *conflicting row is not
    visible through view* when the existing row fails a view's `WHERE`.
- [x] **`ALTER TABLE`.** → [alter.md](spec/design/alter.md)
  - [x] _follow-on:_ the CLI dump writes standalone sequences and a `serial` column's owned sequence
    (as the pseudo-type, renamed and reset to its state), so a replayed `serial` default names its
    sequence (cli.md §3).
  - [ ] _follow-on:_ the CLI dump writes no user-defined types (enum, domain, composite), so a table
    with such a column does not replay (cli.md §3).
- [x] **Generated columns**, stored (format v55) and virtual (format v62), with `SET EXPRESSION` and
  `ALTER TYPE`. → [generated-columns.md](spec/design/generated-columns.md)
  - [ ] _follow-on:_ host functions and timezone-dependent expressions in a generation expression
    (each needs a persisted dependency list, as indexes have).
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
  - [ ] _follow-on:_ page the interior skeleton and bound private GiST rebuilds
    ([memory.md §8](spec/design/memory.md)).
- [x] **Per-row key metering.** → [cost.md §3](spec/design/cost.md)
  - [x] _follow-on:_ meter `MIN`/`MAX` over `text`/`bytea` (one unmetered comparison per row):
    metered like `GREATEST`/`LEAST` (cost.md §3 "Aggregate folds", `expr/minmax_varlen_cost.test`).
  - [ ] _follow-on:_ price the key units in the estimator from analyzed widths ([estimator.md §2](spec/design/estimator.md)).
- [x] **Point-lookup, cold-read and INSERT performance.** → [benchmarks.md](spec/design/benchmarks.md), [pager.md](spec/design/pager.md)
  - [ ] _follow-on:_ Rust's in-place dirty DELETE/rebalance ([transactions.md §3](spec/design/transactions.md))
    for Go and TS. Measure first. _(size: M)_
- [x] **Large values, with chain sharing on rewrite.** → [large-values.md](spec/design/large-values.md)
  - [x] _follow-on:_ keep chains on `ON CONFLICT DO UPDATE`, table rewrites, and in-session rows of a
    table whose single root leaf stays resident after commit (physical only; large-values.md §15.2,
    bench lanes `upsert_untouched_large_rollback`, `root_leaf_large_durable`,
    `alter_rewrite_large_rollback`). _(size: S–M)_
- [x] **The compact leaf (format v52).** → [leaf-structural.md](spec/design/leaf-structural.md)
  - [ ] _decide (maintainer):_ per-column symbol tables for text and `jsonb` (prototyped and held):
    the trainer must be pinned bit-exactly across cores, and the table's scope chosen — one leaf, a
    group of leaves, or the column ([leaf-structural.md §10](spec/design/leaf-structural.md); scope
    measurements in §10.3).
  - [x] _follow-on:_ an integrity fixture with a `text` primary key, so `row_key_not_primary_key` is
    produced again (`text_pk_rekeyed`).
  - [x] _follow-on:_ have the integrity check verify content-dependent choices (the longest stored
    prefix, each region's smallest kind): `leaf_not_canonical`.
  - [ ] _follow-on:_ fixed-length keys for index trees with all-`NOT NULL` key columns, and a shared
    prefix in interior pages (leaf-structural.md §5, §7).
  - [ ] _follow-on, only if wanted:_ drift compression for base-plus-offsets columns
    ([leaf-write-cost.md](spec/design/leaf-write-cost.md)).
  - [ ] _follow-on:_ split a lazy leaf from its page instead of decoding every row, and size a failed
    evening candidate from its page. _(size: M)_
- [x] **Format v53: deferred interior pages + narrow commit manifest.** → [deferred-interior.md §9](spec/design/deferred-interior.md), [manifest-crc32.md](spec/design/manifest-crc32.md)
  - [x] _follow-on:_ use the page stamp in the integrity check and in the page service's check of a
    client delta (manifest-crc32.md §4): the live check takes recovery's window, the delta check the
    delta's own stamp.
  - [ ] _follow-on:_ page-service validation of a client delta's remap list, with
    `spec/pageservice/` wire fixtures. Page clients do defer (deferred-interior.md §9.10–§9.11), so the
    owner accepts their lists unchecked today. _(size: M)_
  - [ ] _follow-on:_ the simulator's `replay` step at a remap entry ([encryption.md §9](spec/design/encryption.md)). _(size: M)_
  - [x] _follow-on:_ a race review of the commit path, which sets page ids on the committing
    snapshot's nodes and swaps the resident list during planning (deferred-interior.md §9.11: a
    refused client commit's list left resident, Go's client integrity check, Rust's client
    adoption; all fixed with tests). _(size: S)_
  - [ ] _follow-on:_ re-measure bytes written per commit, including a loosely packed tree mutated
    away from the right edge. _(size: S)_
  - [ ] _follow-on:_ a deferral planner in the Ruby reference, so it writes deferred histories from
    SQL. _(size: M)_
- [x] **Format v56: the catalog as a copy-on-write tree.** → [catalog-tree.md](spec/design/catalog-tree.md)
  - [x] _follow-on:_ the corpus entry for the stricter repair exemption ([catalog-tree.md §10.3](spec/design/catalog-tree.md)): `resource/storage_memory_catalog_exemption.test`. _(size: S)_
  - [x] _follow-on:_ grow the simulation generator with catalog-splitting DDL histories and with no-op
    and revoked commits through a page client (catalog-tree.md §8 step 4; the `catalog_split` and
    `noop` weights and the `revoke` trace step). _(size: M)_
- [ ] **File upgrade path + on-disk stability commitment (1.0 blocker)** — a reader accepts only the
  current `format_version`, so every bump strands existing files. Decide: upgrade on open, a
  `jed upgrade` carrying older readers, or a frozen format with additive changes only; ratify or
  replace [compatibility.md](spec/design/compatibility.md) alongside. _(size: L + decision)_

---

## Embedding / host API

- [x] **Create constructors: file, in-memory, open.** `create(path, opts)` / `create_memory(opts)` /
  `open(path, opts)`; a file create carries the open settings. → [api.md §2.1.1](spec/design/api.md)
  - [ ] _follow-on:_ options for a spill `temp_dir` and a thread count; optionally fold the async
    OPFS host into `create(path, opts)`.
  - [ ] _follow-on:_ a race-free open-or-create host helper (open, create on `58P01`, reopen on
    `58P02`) for hosts driven by one configuration string.
- [x] **Unknown-typed function arguments.** → [functions.md §9.1](spec/design/functions.md)
  - [x] _follow-on:_ the same rule for host-registered functions and the dedicated resolvers (array,
    range-constructor, json-set); a parameter typed by an earlier occurrence keeps that type in a later
    function argument.
  - [ ] _follow-on:_ JSON image functions (`to_json($1)`, `array_to_json($1)` still `42P18`) and the
    other dedicated resolvers (regex, `make_*`, `timezone` / `date_trunc`).
  - [ ] _follow-on:_ the `#>` / `#-` / `->` operators with an untyped `$N` path.
  - _decide (maintainer):_ built-in overloads decide an unknown argument before any host function is
    consulted. Pool them instead, as PostgreSQL pools all of `pg_proc` (built-ins winning ties)? Then
    `abs(NULL)` with a host `abs(text)` would pick the host function by the text preference.
  - _decide (maintainer):_ adopt PostgreSQL's clause resolution order (select list, WHERE, HAVING,
    ORDER BY, GROUP BY)? jed resolves FROM/ON, GROUP BY, select list, HAVING, WHERE, ORDER BY, so
    `SELECT abs($1) FROM t WHERE n = $1` is `42725` where PostgreSQL types `$1` from WHERE (ledgered).
  - _decide (maintainer):_ `isempty(NULL)` / `lower_inc(NULL)` are `42804` like every all-unknown
    strict polymorphic call; PostgreSQL says `42725` for these two (ledgered). Keep the uniform rule?
- [x] **Integrity check + `jed check`.** → [integrity-check.md](spec/design/integrity-check.md)
  - [x] _follow-on:_ check exclusion constraints and composite fields' `NOT NULL` (§3.4).
  - [x] _follow-on:_ re-check domain `NOT NULL` / `CHECK` constraints in the `constraints` pass
    (§3.4).
  - [x] _follow-on:_ give an in-memory attachment's commits distinct versions (§2).
  - [x] _follow-on:_ report an encrypted database's key block altered at rest under a live owner
    (`key_block_mismatch`, §3.1).
- [x] **Change notifications.** → [change-notifications.md](spec/design/change-notifications.md)
  - [ ] _follow-on:_ the TS async runtime: `dataVersion` as a worker request and events forwarded to
    a main-thread hook (§8).
  - [x] _follow-on:_ client commits carry their table set, and owners push commit notices to
    watching clients (page-service protocol version 2, §2.2; spec/pageservice/README.md §3.8).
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
  - [x] _follow-on:_ an all-or-nothing whole-run transaction mode ([design.md §6.3](migrate/design.md)).
    - _decide (maintainer):_ a redo (`-d -+N`, a down run then an up run) with `--single-transaction`
      is refused as a usage error today. Should it run both halves in one transaction instead?
- [x] **Structured error fields.** → [error-fields.md](spec/design/error-fields.md)
  - [x] _follow-on:_ `DROP SEQUENCE` of an identity column's sequence: PostgreSQL's *… because column c
    of table t requires it* message and its *You can drop column … instead* Hint
    ([error-fields.md §11.9](spec/design/error-fields.md)).
  - [ ] _follow-on:_ the `DROP INDEX` of an `EXCLUDE`/`UNIQUE` backing index Hint (*You can drop
    constraint c on table t instead.*) prints the table name raw; PostgreSQL quotes it when needed.

---

## Testing & tooling (§7)

> Several items are standing obligations that grow with each feature.

- [ ] **Differential testing vs PostgreSQL** — *partial*: the live-oracle import is built
  (`mise run corpus:import` / `corpus:check`, ledger `spec/conformance/oracle_overrides.toml`).
  Remaining: bulk bootstrap from PostgreSQL's own test suite, gated on user-provisioned references
  (§12). _(size: M)_
- [x] **Metamorphic testing** — NoREC, TLP, PQS (the `pqs` scenario over the in-harness evaluator
  `scripts/pqs.rb`, subset in [conformance.md §8.1](spec/design/conformance.md)) and the ddmin
  reducer are built (`mise run corpus:norec_sweep`, in `ci`). New relations come with new
  optimizations under **Corpus growth**.
- [ ] **PQS breadth** — widen the `pqs` subset to `numeric`, arrays and more catalog functions, and
  to pivots over joins and aggregates ([conformance.md §8.1](spec/design/conformance.md)). _(size: M)_
- [ ] **Corpus growth** (standing) — oracle-check new PG-comparable files and ledger divergences;
  add a NoREC relation to `scripts/norec_gen.rb` for every new optimization or evaluable shape.
- [x] **Coverage-guided fuzzing of SQL text (Go)** — `FuzzSQLParse` and `FuzzSQLScript`
  (`impl/go/sql_fuzz_test.go`, [conformance.md §9](spec/design/conformance.md)), seeded from the
  corpus by `mise run fuzz:sql [time]`; crashes are reduced to `.test` entries and fixed in every core.
- [ ] **Rust and TypeScript SQL fuzzers** — pending a CLAUDE.md §14 dependency approval (cargo-fuzz /
  libFuzzer for Rust, a coverage-guided JS fuzzer for TS). Until then, Go-found crashes reach the
  other cores through corpus entries. _(size: S once approved)_
- [ ] **Benchmark backfill** (standing) — the listed gaps are closed: cross-engine concurrent
  readers (Go PostgreSQL/SQLite reader pools), larger-than-pool eviction
  (`concurrent_read_pk_evict_r{1,4}`), and the durable-commit batch-size sweep
  (`insert_commit_durable_b{100,1000}`) ([benchmarks.md §11](spec/design/benchmarks.md)). Add a lane
  with each perf-relevant feature.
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

- [x] Allow preloaded host scalars and plain aggregates to share a name at disjoint argument
  counts ([builtin-registration.md D10](spec/design/builtin-registration.md)).

- [ ] **Built-ins as registrations** — jed's types, functions, operators and casts registered
  through the public API by a generated `registerBuiltins`, precedence by component order.
  → [builtin-registration.md](spec/design/builtin-registration.md) (**decided**, being built;
  decisions D1–D12, delivery steps 0–7 plus D12a/D12b; every step built in all three cores on
  branch `claude/layout-classes-spec-e1e48c` (2026-12-11), apart from step 7g, deferred; the
  follow-ons below remain). _(size: L)_
  - [ ] _follow-on:_ the reserved coercion pass's per-call cost. A built-in call whose argument
    needs an implicit cast (`div(d, 2)`, `make_timestamp(…, 5)`, `corr(i, i)`) now goes through
    the generic coercion pass where a hand resolver typed it directly: about 0.2–0.4 µs a call in
    Rust (+5–8% planning a statement of such calls), +5% TS, +2–3% Go (step 6c items 3–4).
    **Go done** (builtin-registration.md §7 step 6c item 4, "as built (Go)"): a bare string or
    integer literal is held unresolved until a matcher step takes it, a rejected generic candidate
    allocates nothing; PlanResolverHookSRF −5% against the pre-change tip, +4% against the
    pre-set-registration base (the jsonb set calls' registration path). **TS done** ("as built
    (TS)"; `make_timestamp`'s integer `sec` resolves once; its planning lanes within noise of the
    pre-change tip). **Rust done** ("as built (Rust)"; SRF −2%, hook calls −3% against the
    pre-change tip, +5% / +4.5% against pre-item 4). Still open in every core: memoize per
    (name, argument types) as the operator matcher does, or run the literal retry first when
    every untyped argument is a literal the exact step could not place (`jsonb_set(j, '{a}',
    '1')`, `jsonb_each('{"a":1}')`). _(size: S)_
  - [x] _follow-on:_ retire the non-role `scalarType` members → builtin-registration.md §7 step 6c
    item 5: complete in every core (2026-12-11); only the nine role types and four class carriers
    keep a member.
  - [x] _follow-on:_ the 5b exceptions revisited → builtin-registration.md §7 step 6c item 6
    (sub-steps 6a–6d; 6d format v83): complete in every core (2026-12-11); the sim's
    `host_class_lanes` knob is on in `ddl-churn`.
  - [x] Step 7 — persistence (builtin-registration.md §7 step 7): **complete in every core
    2026-12-11 apart from 7g**, each sub-step its own format version: **7a** host functions in
    stored generated columns and domain checks/defaults (v84); **7b** generic host functions in
    persisted expressions (v85); **7c** host opclass dependencies on an index, integer/`bool`-class
    GiST opclasses (v86); **7d** `EXCLUDE` with a host operator, `=` in a host GiST opclass (v87);
    **7e** host GIN opclasses (v88); **7f** a fixed-width slot for a `decimal`-class host column
    (v89). The sim's `host_persisted`, `host_persisted_generic`, `host_int_gist`,
    `host_gist_exclude` and `host_gin` knobs are on in `ddl-churn`.
  - [ ] _deferred:_ step **7g**, collatable host types (decided 2026-12-11, builtin-registration.md
    §8 item 21) — until nondeterministic collations and collation-aware `LIKE` land. _(size: L)_
  - [ ] _follow-on:_ GIN over a `jsonb`-class host type (`jsonb_ops` for a host type; `0A000`
    today, builtin-registration.md §7 step 6c item 6d; not in step 7e, whose `jsonb`-class
    `0A000` stays).
  - [ ] _follow-on:_ `inet_ops` lists `=` as PostgreSQL's does, so `col = q` reads a GiST inet index
    and an `EXCLUDE` element may use `=` over `inet` (step 7d added `=` to host GiST opclasses but
    left the built-in-shaped `inet_ops` without it, found 2026-12-11). Every core. _(size: S)_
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
- [x] **Runtime function registry.** → [extensibility.md §5](spec/design/extensibility.md)
  - [ ] _follow-on:_ built-in type-vtable dogfood (Fork A).
- [x] **Batched host scalar functions.** → [extensibility.md §4.2/§5.1](spec/design/extensibility.md)
  - [ ] _follow-on:_ batch at the remaining sites — index-driven scans, streaming joins, filters in
    blocking scans and joins, aggregate arguments, `INSERT … VALUES`, `UPDATE … SET`, `RETURNING`,
    index maintenance; and arguments beyond column/constant/parameter. _(size: M)_
  - [ ] _follow-on:_ non-strict host functions, container arguments, and runtime enforcement of the
    `cross_core` declaration.
- [x] Preserve the selected function and operator overloads of indexed expressions, checks and stored generation expressions across registration changes ([extensibility.md §8.0](spec/design/extensibility.md)).
- [x] **Host functions in persisted indexes.** → [extensibility.md §7/§8.1/§11](spec/design/extensibility.md)
  - [ ] _follow-on:_ the full per-object graded reopen manifest ([compatibility.md](spec/design/compatibility.md)).
- [x] **Host types, casts, operators and GiST opclasses.** → [host-types.md](spec/design/host-types.md)
  (extensibility.md §14 steps 4c–7, `format_version` 67). Worked example: PostgreSQL's `inet`/`cidr`
  with `inet_ops`, shipped with each core and exercised by the corpus (`# load-extension: inet`).
  - [x] Permit host predicates under infix `~` and `~~` with a host-typed operand ([D8](spec/design/builtin-registration.md)).
  - [ ] _follow-on:_ prefix (unary) host operators (PostgreSQL's `~inet`).
  - [ ] _follow-on:_ a host comparator and key encoder for a type whose order cannot be its bytes;
    a non-orderable host type.
  - [ ] _follow-on:_ implicit host casts in `CASE` / `COALESCE` / `VALUES` / set-operation
    unification.
  - [ ] _follow-on:_ host GIN opclasses and GIN over a host-type array.
  - [ ] _follow-on:_ `EXCLUDE` with a host operator; the commuted `q OP col` and join-sibling GiST
    bounds for a host opclass.
  - [ ] _follow-on:_ built-in opclass names in `CREATE INDEX`.
  - [ ] _follow-on:_ PK and B-tree bounds (`=`, `<`, `IN`, …) over an enum or composite key (host
    keys seek since layout-classes step 0). The bound detectors take only scalar key types.
  - [ ] _follow-on:_ a declared per-type cost for host input/output; separate storage and semantic
    versions.
- [ ] **Host table-valued functions** — not yet designed; design in extensibility.md first.
  _(size: L)_ Host aggregates landed as layout-classes step 6b (extensibility.md §4.2.3).
- [ ] **Built-in scalar types as preloaded host types** — decided 2026-12-06, not built. →
  [layout-classes.md](spec/design/layout-classes.md) (the engine branches on layout classes, not
  type names; SIMD column kernels stay possible). Its §13 steps, in order; they absorb the
  matching host-type follow-ons above. _(size: XL)_
  - [x] Step 0 — engine plumbing: key bounds over a host-typed key, stored-bytes equality for host
    columns, folding of immutable host functions, the host call-path floor, and the audit's
    defects. _(size: L)_
    - [x] Key bounds, span atoms, folding, comparison-form reconciliation, typmod after a host
      cast, `varlen_compare` for host pairs (all three cores).
    - [x] The call-path floor (§11), batching at the in-hand sites (UPDATE/MERGE SET, RETURNING,
      WHERE over rows in hand, aggregate operands, cast loops), and an assignment cast from a host
      type into a built-in column (host-types.md §5.2) (all three cores).
  - [x] Step 1 — the cores' per-type lists become tests on the layout class
    (behavior-preserving). _(size: L)_
  - [x] The §3 widening rows: interval in the key peel, merge, estimator and top-k; floats and
    interval in the GiST `=` opclass; the temporal types in the packed array region (folded into
    v68), array containment and the integer `GROUP BY` lane (all three cores). No existing corpus
    value moved. _Follow-on:_ the stored-bytes equality (beyond `text`/`bytea`) and order predicate
    rows.
  - [x] Step 2 — host types of class `bytes(n)` and `int*` (format v68: class, width and a flags
    byte whose bit 6 marks a type's own GiST opclass). _(size: L)_ Follow-ons: the `bool` class;
    a host GiST opclass on an integer class; `EXCLUDE` with a host operator.
  - [x] Step 3a — host types follow the built-in conventions (§13.1): compare/cast/typmod errors,
    EXPLAIN constants, constant defaults (folded into v68), store errors, trap class, implication,
    hypothetical-set, `EXCLUDE … WITH =`, GIN over `host[]` (all three cores).
  - [x] Step 3 — proof: `uuid` as a preloaded host type, byte-, cost- and speed-identical
    (all three cores; corpus geomeans within ±0.9%, benchmarks.md). _(size: L)_ Follow-on: Rust
    `uuid_range_scan` +3.8%.
  - [x] Step 4 — custom equality, order and key; non-comparable types (§13.3: a custom key or not
    comparable, `varbytes` only; format v69; all three cores). _(size: L)_ Follow-ons: equality
    without order, a custom order over class equality, the fixed-width classes, host
    `equal`/`hash`/`compare` fast paths, per-method cost rules; an array or composite holding a
    non-comparable type (`json` included) still orders, groups and de-duplicates by bytes where PG
    is `42883` (comparison and key gates already reject it); `= ANY`/`ALL (subquery)` and
    `GREATEST` over one word their `42883` differently from `=`; the integrity skip of an index
    whose custom key is missing does not look inside a composite field.
  - [x] Parser: a reserved word (pg_keywords.toml `reserved`) never heads a typed literal, so
    `CASE 'x' WHEN …` is a simple `CASE` (grammar.md §36). A bare string literal at a common-type
    site (`CASE`, `COALESCE`, `GREATEST`/`LEAST`, `ARRAY[…]`, `VALUES`, set operations) takes the
    type the other inputs choose when it is string-native (category `U`/`D`/`T`), an enum, an
    array or a range, as host types already did; numbers and `boolean` stay strict (types.md §5;
    `types/common_type_literal.test`, oracle-checked; all three cores).
    - [x] _follow-on (found with it, every core):_ one `StmtRng` per statement (entropy.md §5):
      every block, subquery, set-operation arm, write path and DDL backfill shares it, so the
      statement clock is read at most once and the `uuidv7` counter never restarts inside a
      statement; a cursor keeps its own (`expr/statement_clock.test`, all three cores).
    - [x] _follow-on (every core):_ transaction-stable `now()`, PostgreSQL's: the now() family
      reads one transaction clock per transaction, resolved lazily by its first clock read
      (`clock_timestamp()` included); `uuidv7` keeps the statement clock (entropy.md §1,
      transactions.md §7; `expr/transaction_clock.test`, all three cores).
    - [x] _follow-on (every core):_ a recursive CTE's terms are a common-type site: the recursive
      term unifies with the anchor exactly as a `UNION` of them would, so `SELECT 'ok'::mood …
      UNION ALL SELECT 'sad' FROM c …` (a `date`, a host type) adapts the literal, then the result
      must equal the anchor's type (recursive-cte.md §2; `types/common_type_literal.test`,
      `cte/recursive_errors.test`, `types/host_inet.test`, oracle-checked; all three cores).
  - [x] Step 5a — categories, unification and coercion (§13.4; no format change; all three
    cores). Follow-ons: a mixed unknown-and-typed host call (`set_masklen('10.0.0.0/8', 16)`);
    `l = ANY(ARRAY['Lab', t])` (a `label` beside a text element is `42804`: decision 3's literal
    adaptation runs before the unification).
    - [x] _follow-on (every core):_ a host operand of a built-in operator and a host argument of a
      built-in aggregate convert through the registered implicit cast into the slot's family
      (host-types.md §5.2, extensibility.md §4.2.2 step 3, the last resolution step):
      `label_col LIKE 'L%'`, `~`, `SIMILAR TO`, `label_col || label_col`, unary minus,
      `string_agg(label_col, ',')` (`types/host_operator_slot_jed.test`, per-core unit tests for
      integer-class host types). Left: `jsonb || S` / `jsonb @> S` / `jsonb - S` (no catalog
      jsonb rows to name the family) and the hand-resolved aggregates (ordered-set,
      hypothetical-set, `json_object_agg`); a chain of host operators `((o + 1) + 1) …` resolves
      exponentially in its depth (80 ms at 16, pre-existing; memoize as the conversion step does).
    - [x] _follow-on (every core):_ a host argument of a resolver-routed built-in function (the
      non-aggregate `hand_resolved_functions`: `gcd`, `lcm`, `div`, `width_bucket`, `date_trunc`,
      `timezone`/`AT TIME ZONE`, the set-returning functions in `FROM`) converts by a retry once the
      call as written declines it, into any built-in type (into the `[[set_returning]]` rows' family
      for a set-returning function) (host-types.md §5.2 "A resolver-routed function's argument";
      `types/host_function_slot_jed.test`, per-core unit cases for the integer functions).
    - [x] _follow-on (every core):_ an array of a host type unifies through its element cast:
      `COALESCE`, `CASE`, `GREATEST`/`LEAST`, `ARRAY[…]`, `VALUES`, set operations and recursive CTE
      terms over `cidr[]` and `inet[]` are `inet[]`, and `inet[]` beside `text[]` is `42846`
      (host-types.md §5.3; `types/host_inet.test`, oracle-checked, `types/host_inet_cost_jed.test`).
    - [x] _follow-on (every core, a wrong result found with the one above):_ two built-in array
      types unify by their element types, converted element-wise, or are `42846` at the input
      that cannot be converted (types.md §4, array.md §1): the nested `ARRAY[…]` constructor kept
      the first sub-array's type (`ARRAY[ARRAY[1::i32], ARRAY['a'::text]]` was `{{1},{a}}`, and an
      `i32[]` could hold `3000000000`), and the other common-type sites gave `42804`
      (`types/array_unify.test`, `types/array_multidim.test`, oracle-checked).
    - [x] _follow-on (every core):_ the flat `ARRAY[…]` constructor's elements unify by the rule
      `COALESCE` uses (array.md §1): `ARRAY[1, 1.5]` is a `decimal[]` (was `42804`), an `f32`
      beside an `f64` widens to `f64[]` (Rust/TS kept `f32[]` unwidened; Go raised `42804`), and
      two different range or enum types, or records of different field types, are `42804` (were
      accepted, comparing only the kind) (`types/array_unify.test`, oracle-checked).
  - [x] Step 5b — typmods (§13.5; format v70: descriptor flags bit 5 + an i32; all three cores;
    the simulation's `host_layouts` knob). _(size: L)_ Follow-ons: a store re-applies a typmod the
    value already has (a pin, one `operator_eval`); a third modifier is `42601` where PG passes it
    to `typmod_in`; TS checks the apply form only when called (`22000`), Go and Rust at
    registration.
  - [x] Step 6a — lane kernels for host functions (§13.6; no format change; all three cores).
    _(size: L)_ Follow-ons: lane forms for `interval`, `decimal` and `jsonb`; lanes viewed directly on
    stored leaf regions (today built from the gathered values); a batch or row kernel's text result
    is not UTF-8 checked as a lane result is (`22021`); a host function's json-family argument
    does not resolve in every core (step 7j's follow-on).
  - [x] Step 6b — host aggregates (§7.5; extensibility.md §4.2.3; no format change; all three
    cores). _(size: L)_ Follow-ons: `merge` (a striped fold or parallel plan), a moving-aggregate
    inverse, non-strict steps, polymorphic arguments, multi-row step runs at the aggregate-operand
    sites, host aggregates in the columnar aggregate lane, ordered-set and hypothetical-set host
    aggregates; the many hand-written built-in name classifiers per core (`isSetReturningName`,
    `jsonImageClassify`, …) could read `hand_resolved_functions` too.
  - [x] Step 7 — further built-in types through the registry, each benchmark-gated (§13.7).
    _(size: XL)_
    - [x] 7a `bytea` (no format change; all three cores). Follow-ons: a `CASE` with its `uuid` arm
      before a `bytea` arm reads the literal as `uuid` first (`22P02`; PG `42846`), as for enums;
      a standalone `ARRAY['\x01'::bytea, '\xff']` (and the `uuid` form) is `42804` where PG
      adapts the literal.
    - [x] 7b the integers (`i16`, `i32`, `i64`; §13.7; no format change, no observable change; all
      three cores). The entries are type-level only; values, the resolved type and every intrinsic
      stay. Follow-on: Go `decimal_group_by`/`decimal_order_by_limit` +3–4% pinned, no 7b code in
      the profile.
    - [x] 7c the temporal types (`date`, `time`, `timestamp`, `timestamptz`; §13.7; type-level only,
      no observable change; all three cores).
    - [x] 7d `boolean` preloaded and the `bool` class for host types (format v71; all three cores).
      Follow-on: a `bool`-class host value in `WHERE`/`CHECK`/… is `42804` even with a registered
      assignment or implicit cast to `boolean` (PostgreSQL's `coerce_to_boolean` takes one); a host
      GiST opclass on an integer or `bool` class is `0A000`.
    - [x] 7e one bit per `bool` value: region kind 7 (§14 item 9; format v72; all three cores; sim
      `bool` knob, `bool_*` bench lanes). Follow-ons: Rust's bool filter scan does not gain yet
      (Go −13%, TS −26%, Rust flat; not profiled); a packed `bool[]` region; a bitmap form of the `bool` lane
      in the host API.
    - [x] 7f floats (`f32`, `f64`; §13.7; type-level only, no observable change; all three cores).
      The class-from-code tables now answer every class in all cores (a float entry read as `bool`
      or `varbytes` before).
    - [x] 7g `text` (with `varchar`) and `bpchar` (§13.7; type-level only, no observable change;
      all three cores). Go `bytea_functions` +2.3% pinned, not profiled.
    - [x] 7h `decimal` (its stored width by typmod as the entry's rule, §14 item 11) and `interval`
      (§13.7; type-level only, no observable change; all three cores).
    - [x] Host identifier modifiers and modifiers over engine codecs ([host-types.md §2.5](spec/design/host-types.md)).
    - [x] 7i the typmod-to-class rule open to host types (§14 item 11; format v73; all three cores).
      Go bench: `uuid_pk_lookup`/`bool_point_lookup` +6–9% in the harness, not reproduced in-package.
    - [x] 7j `json`, `jsonb` and `jsonpath` (§13.7; type-level only, no observable change; all
      three cores). Every built-in scalar type is now a preloaded entry.
      - [x] _follow-on (cross-core, found porting 7j):_ a host function's json-family argument,
        result, operator and aggregate slot resolves in all three cores (host-types.md §2.2;
        `types/host_json_args_jed.test`, capability `host.json_args`; `layouts` gained `json_size`,
        `jsonb_count`, `path_size`).
      - [x] _follow-on (found with the one above):_ a value from the host is read through its
        type's input (api.md §5, extensibility.md §4.2): a host function's malformed `json` result
        is `22P02` at the call (it crashed json's verbatim walk on `-> 'a'`), a returned or bound
        `jsonpath` is compiled to its canonical text (`42601`), a text binds to a `jsonpath`
        parameter, and a bound `jsonb` is rebuilt canonically (all three cores).
      - [x] _follow-on (cross-core, found porting the one above):_ parameters are checked one at a
        time, in order, each completely (encoding, json-family input, coercion) before the next, as
        PostgreSQL's bind step does (api.md §5); TS checked every encoding first, Go and Rust
        already agreed.
      - [x] _follow-on (cross-core):_ storable `jsonpath`, as in PostgreSQL (format v75;
        [jsonpath.md](spec/design/jsonpath.md) §1; all three cores): a `jsonpath` column, array,
        composite field and domain hold the path's canonical text, so the staged limitation of 7j
        item 2 and its mismatched `42804` texts are gone (`json/jsonpath_column.test`, capability
        `types.jsonpath_storable`, the sim's `jsonpath` knob, the `jsonpath_table` golden).
  - [x] Step 8 — names are type identity: a per-file type directory replaces the stable scalar
    type codes and the per-use code-25 descriptor (§13.8, §14 item 13; format v74; all three
    cores), and host types are admitted on an attached database's table (§14 item 14). _(size: L)_
    Bench: `cold_open_pk*` +1–3% (the directory resolves once per open); Rust `json_float_render`
    +5.2% pinned, not profiled.
  - [x] Step 9 — casts through the registry: built-in casts become preloaded cast entries; an
    additive explicit or assignment host cast between two built-in types (§13.9, §14 item 12; no
    format change; all three cores). _(size: M)_ casts.toml gained the six json rows;
    `types/host_builtin_cast_jed.test`, capability `host.builtin_casts`.
    - [x] _follow-ons (found in step 9, all three cores):_ an element-wise array cast through a
      registered cast's function is a call of it (host-types.md §5.2): its dependency is recorded,
      an index expression requires it `IMMUTABLE`, and it makes the statement ineligible for the
      columnar attempt; the cast and host-operand probes rewind every piece of resolution state
      (with `CAST(ROW(…) AS comp)` a converting cast, so its error position holds); and
      `text = ANY(label[])` no longer crashes Go and Rust (TS answered `42883`).
  - [ ] SIMD column kernels — per-core, any time after step 1; the route per core is an open
    decision (its §14 item 4).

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
