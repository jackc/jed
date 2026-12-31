# frozen_string_literal: true

# scripts/norec_gen.rb — SQLancer-style metamorphic test generator (CLAUDE.md §7, TODO.md
# Phase 8: "SQLancer-style metamorphic / generative testing"). NoREC-style oracles
# (Non-optimizing Reference Engine Construction) specialized to jed's query optimizations: a
# form that triggers an optimization and a semantically-equivalent form that does NOT must agree.
# Expected rows are known BY CONSTRUCTION from the generated data — no oracle (PG or otherwise)
# is consulted. We run every generated test on all three cores, so each is checked
# METAMORPHICALLY (the two forms agree) AND DIFFERENTIALLY (the cores agree) — the latter catches
# core disagreement, the former catches a bug ALL cores share (which differential testing cannot).
#
# Relations (one scenario each — add a new scenario when you add a new optimization, §8):
#   pushdown — `pk = K` / `pk BETWEEN a AND b` seek a B-tree node; `pk + 0 = K` is a `BinaryOp`,
#              so `detect_pk_bound` (which matches only a bare `RExpr::Column`) does NOT push it
#              and it full-scans. Both must return identical rows.
#   time_key — the pushdown/index relations over a `time` key (time.md §5): a bare `time` PRIMARY KEY
#              or secondary-indexed column takes `=`, `BETWEEN`, `IN` and an ordered-index LIMIT walk;
#              the same predicates over `k - time '00:00'` (an interval, no bound) full-scan. Both
#              must return identical rows, 24:00:00 (the largest value) included.
#   composite_pk — `(b, a)` tuple equality / leading-prefix + range binds a composite PK; wrapping
#              the key operands in `+ 0` defeats the bound. SELECT and identically-seeded UPDATE
#              paths must produce the same by-construction rows.
#   limit    — LIMIT short-circuits the streaming scan at the window; OFFSET / the full query do
#              not. Over a total order (`ORDER BY` the unique pk) the windows must reconstruct the
#              whole — each window matches its by-construction slice. Both directions: `ORDER BY id`
#              (forward scan) and `ORDER BY id DESC` over the full pk (a REVERSE scan, cost.md §3),
#              whose DESC windows must match the reversed by-construction slices.
#   join     — a constant WHERE predicate on a base relation's bare pk bounds THAT relation's scan
#              in a join (`detect_pk_bound` per relation); `pk + 0 = K` defeats it (full scan).
#              Both must return identical rows — for INNER and for a preserved-side LEFT predicate.
#   correlated — a correlated subquery whose inner pk equals an outer column (`inr.id = o.k`)
#              bounds the inner re-scan to a per-outer-row seek; `inr.id + 0 = o.k` defeats it
#              (full inner scan per outer row). Tested through EXISTS / scalar / IN; both must match.
#   index    — `v = K` on a secondary-indexed column fetches via the index tree + per-row point
#              lookups (spec/design/indexes.md §5); `v + 0 = K` is a `BinaryOp`, so the detector
#              (bare column only) does NOT use the index and it full-scans. Both must return
#              identical rows — including across UPDATE/DELETE maintenance and a NULL value (3VL).
#   cost_plan — competing usable B-tree predicates give the lower-name range candidate a higher
#              estimate than the higher-name equality candidate; wrapping both columns in `+ 0`
#              defeats both bounds. P6a's cost-selected result and the full scan must agree.
#   parameter_ranges — vary the equality key and both range endpoints over competing indexes.
#              Each bound top-N must match a literal query with the access and order keys wrapped.
#   candidate_selectivity — a skewed filter admits PK, range, composite and order-only scans.
#              Compare each LIMIT window with a full scan and a blocking expression sort.
#   indexed_scalar_aggregate — mixed reductions over fetched values, compressed index
#              slots and composite PK suffixes. Compare competing narrow and covering
#              indexes with arithmetic full scans.
#   cost_plan_p6b — mixed GIN/GiST/B-tree predicates, PK/index interval sets, and an order-only
#              top-N compare P6b's whole-pipeline winner with a deliberately non-accelerated form.
#   cost_plan_p7 — reverse-orientation INL, hash-vs-nested algorithm selection, and selected-outer
#              join top-N compare P7 winners with deliberately non-accelerated blocking forms.
#   cost_plan_p8 — N-way INL dependencies, selected-final-step top-N, and independently searched
#              INNER islands around a LEFT fence compare P8 winners with expression-key forms that
#              defeat the corresponding indexed/hash choices without changing rows.
#   cost_plan_dml — UPDATE/DELETE whose WHERE admits competing PK/B-tree/GIN/GiST/interval bounds
#              choose by estimated cost (estimator.md §9.3); applied to an identically-seeded table
#              whose predicates are spelled to defeat every bound, both must reach the same
#              by-construction end state, including an indexed-column update and a PK rekey.
#   index_mut — UPDATE/DELETE target scans use a bare indexed equality/range or secondary-index
#              IN-list; the equivalent `v + 0` predicates defeat the mutation bound. Applied to
#              identically-seeded tables, both paths must reach the same by-construction end state,
#              including an indexed-column update and a PK-rekeying update.
#   index_prefix — a fully fixed index key streams a PK-ordered window under a ceiling.
#              Compare with a full scan and expression sort, and check partial prefixes too.
#   index_vartail — a text / decimal range or trailing element of an ordered-index bound skips its
#              slot by its own terminator (indexes.md §5.1); `a + 0` / `s || ''` / `d + 0` defeat the
#              bounds. NULLs, prefix strings, '' and negative / zero decimals must match.
#   index_container_tail — a range / array key element after the equality prefix (or a leading range,
#              or a key-set probe) is stepped over by its structural key encoding (indexes.md §5.1);
#              NULL, empty, and NULL-element values and a DESC body exercise it. `a + 0` defeats it.
#   partial_index — partial indexes serve a WHERE that implies their predicate (indexes.md §9.1-§9.3):
#              comparison implication, the full partial-index scan and its ORDER BY walk, OR/IN sets,
#              and INL inners (ON-implied; a LEFT JOIN whose WHERE alone implies a predicate a
#              NULL-extended row satisfies must not use the index). Wrapped spellings defeat them all.
#   partial_refutation — the prover's negation / boolean / cross-family rules (indexes.md §9.1): a
#              bare boolean premise, `NOT col` / `NOT (x IN …)` / `NOT (x < c)` / `NOT (a OR b)`
#              predicates proven by refutation, and a decimal premise against an integer predicate
#              constant. CASE-wrapped booleans and `x + 0` / `x || ''` defeat every proof.
#   or_in    — `pk IN (a,b,c)` / `pk = a OR pk = b` (and the secondary-index equivalent) lower to a
#              UNION of point probes (cost.md §3 "OR / IN-list"); `pk + 0 IN (...)` wraps each
#              disjunct's key in a `BinaryOp`, so no disjunct is a bare column and it full-scans. Both
#              must return identical rows — including a NULL list element (adds no match), an absent
#              key, and across a PK-IN-list UPDATE/DELETE (the point-set DML path). A 1505-element
#              list (the flat IN node, cost.md §7f — past the old 1000-element cap) agrees across its
#              point set, its full scan, the `= ANY(ARRAY[…])` spelling, and NOT IN.
#   interval_set — same-key OR range leaves and IN∩range lower to canonical disjoint intervals;
#              wrapping the key in `+ 0` defeats the rule. Query rows and mutation end states match.
#   any_array — `key = ANY(array)` over a PK or leading index column lowers to one point per element
#              (cost.md §3 "OR / IN-list"); `key + 0 = ANY(array)` full-scans. Constructor, cast, and
#              multidimensional arrays, NULL/duplicate/absent elements, an empty array, an OR
#              disjunct, a range clip, an ANY under an AND leaf of an OR, an uncorrelated IN / = ANY
#              subquery, promoted element types (an out-of-range i64, a fractional
#              decimal, integers against a decimal key, the float pair), and a mutation end state must
#              all agree.
#   body_fold — a key-bound IN / = ANY (SELECT …) inside a derived-table, view, CTE, or LATERAL body
#              runs when the body is set up, so the body probes its values; `id + 0` full-scans. A
#              scalar subquery in a body runs once, including inside a nested WITH beside a
#              reference to a changing local CTE (cost.md §3 "Subqueries").
#   pk_point_descent — PK point descents are priced (one index_fetch each, cost.md §3), so a large
#              table probes its PK (points, IN / = ANY sets, a composite tuple set, index-nested-loop
#              and correlated probes) while a tiny one full-scans the same predicates; every form,
#              its `+ 0` full-scan twin, and the end state after PK-point DML must agree.
#   values_slot_params — a subquery in an INSERT ... VALUES slot is planned with the bound values
#              (estimator.md §6.1): the bound slot, its literal twin, and a `c + 0` full-scan twin
#              over a skewed, indexed, analyzed column insert the same rows.
#   composite_key_set — IN / OR / `= ANY` sets on a composite PK's members lower to a tuple
#              interval set (cost.md §3 "Composite primary keys"): the cartesian product of the
#              point members' keys, with a final range member mapped under each prefix. Spelling
#              each key member as `col + 0` full-scans. Point, prefix-range, final-range, NULL,
#              duplicate, absent, and empty-array shapes and a mutation end state must all agree.
#   index_key_set — the composite_key_set walk over a multi-column secondary B-tree index
#              (cost.md §3 "Multi-column secondary indexes"): each prefix an index prefix range whose
#              entries point-fetch their rows, over a non-unique index with duplicate keys, a text
#              column between fixed-width ones (a point, a set, or a final range), and a leading text
#              range union; each skipped text slot is stepped over by its terminator. Spelling each key column as `col + 0`
#              full-scans. Point, prefix-range, final-range, NULL, duplicate, absent, and empty-array
#              shapes and a mutation end state must all agree.
#   bounded_limit — LIMIT/OFFSET windows over PK interval sets, a compatible ordered secondary-index
#              bound, and a GIN candidate gather match semantically-equivalent unbounded spellings.
#              This checks that stopping table work early never changes the chosen result window.
#   topk     — a blocking ORDER BY LIMIT/OFFSET bounded max-heap is compared with an otherwise
#              identical SELECT DISTINCT over PK-unique output rows, which gates the rule off and
#              full-sorts. Mixed directions, NULLs, ties, expression keys, and LIMIT 0 are covered.
#   hash_join — same-type bare-column equality selects the deterministic hash operator; wrapping the
#              left key in `+ 0 + 0` defeats it and retains nested loop. INNER, LEFT, duplicates, NULLs,
#              and multiple keys must produce the same total-ordered rows. A separate PK join
#              with a fixed driver compares aggregate hits with the driver alone. Filtered,
#              analyzed inputs compare grouped matches with the product of per-input counts.
#   index_order — `ORDER BY v LIMIT k` over a secondary-indexed non-PK column walks the index tree
#              (a top-N, cost.md §3 "secondary-index order"); `ORDER BY v` with no LIMIT keeps the
#              eager sort. Over a total order (distinct `v`, NULLS LAST) the index top-N windows and
#              the eager full sort must reconstruct the SAME by-construction sorted whole.
#   index_key_order — one column indexed under a random ASC/DESC × NULLS FIRST/LAST order (indexes.md
#              §10): ORDER BY windows in that order walk the index; the eager sort, the opposite
#              direction, and range / IN probes through the ordered slots (vs. the bound defeated by
#              `+ 0`) must all match their by-construction answers.
#   index_backward — an ORDER BY inverting an ordered index's every element (indexes.md §11.1) walks
#              it backward by tie group, forward within each, so heavy ties still break id-ascending;
#              a PK tail (`, id`), a range and an IN bound compose. `v + 0` defeats the walk (eager
#              / top-k sort). Every window must match the by-construction (inverted order, id) sort.
#   distinct_order — `SELECT DISTINCT a ... ORDER BY a` over a composite PK (a, b) dedups STREAMING in
#              PK scan order (the sort elided, cost.md §3 "DISTINCT"); with a LIMIT it short-circuits a
#              top-N. The distinct-`a` windows must reconstruct the by-construction sorted distinct set.
#   distinct_on_order — `SELECT DISTINCT ON (a) a, b ... ORDER BY a, b` over a composite PK (a, b)
#              dedups STREAMING in PK scan order, forward and reverse (the sort elided, planner.md §4);
#              with a LIMIT the scan stops early. `ON (c)` over an index on (c, b) bounded by `c >= lo`
#              may walk the index. Every window must match the by-construction first row of each key
#              run, and the `+ 0`-defeated key (always sorted) must agree.
#   join_order — a two-table INNER join `... ORDER BY a.id LIMIT k` whose ORDER BY is the OUTER PK is
#              served by the nested loop in (outer PK, inner key) order (the sort elided, cost.md §3
#              "JOIN"); with a LIMIT it short-circuits the loop. The windows + the no-LIMIT eager full
#              must reconstruct the SAME by-construction (a.id, b.id)-ordered join.
#   join_inl_topn — the join top-N opens a PK/secondary-index INL bound once per outer row and stops
#              later probes at LIMIT; wrapping the inner key twice and ORDER BY key once in `+ 0` defeats
#              both rules. The bounded and blocking spellings must return the same total-order window.
#   gin_inl  — a GIN @> query operand from an earlier sibling bounds the inner once per outer row;
#              the equivalent sibling <@ spelling over the wrapped COALESCE(col, col) defeats the bound.
#   gist_inl — GiST range @> and fixed-width scalar = sibling operands bound the inner, as does the
#              commuted <@ spelling (its catalog commutator is @>); <@ over the wrapped
#              COALESCE(col, col) and paired-inequality spellings defeat the bounds.
#   gist_scalar_wide — the GiST scalar `=` opclass over f64 and interval (layout-classes.md §3):
#              `x = c` gathers through the index; `x >= c AND x <= c` full-scans. -0/+0, NaN and
#              '1 mon'/'30 days' are equal-but-distinct-body values; plus an interval primary key
#              under an index-order walk (`ORDER BY n LIMIT k`) against the `n + 0` spelling.
#   gist_partial — a partial GiST index (WHERE live) bounds `live AND r && Q` only when the WHERE
#              implies its predicate; `live AND Q && COALESCE(r, r)` full-scans. Same rows.
#   gist_multicol — a multi-column GiST index (room, during) bounds `room = c AND during && Q` (every
#              key column constrained); `room + 0 = c AND during && Q` full-scans, and a lone
#              `during && Q` must still find NULL-room rows. Same rows.
#   host_srf_stream — a lone host set-returning function (extensibility.md §4.2.9) streams its rows
#              through WHERE / OFFSET / LIMIT, asking the kernel for no row past the window; the same
#              query with `ORDER BY` (the kernel's own order) buffers every row first. The layouts
#              extension's series(a, b) and pairs(n); both forms must return the by-construction rows.
#   gist_nearest — exact distance and storage-key ties under a GiST ordering match
#              an exhaustive sort of the host function, including a NULL tail.
#   gist_host — a GiST index over the HOST type inet (inet_ops, host-types.md §7) bounds `addr OP Q`
#              for << <<= >> >>= &&, and the commuted `Q OP' addr` through OP''s declared commutator;
#              `Q OP' (addr + 0)` full-scans. On band64, compare = and ~= before indexing, with
#              the named equality-only class, then with both the named and default classes. Compare a
#              lossy predicate and an outer-row-dependent LEFT JOIN to the unindexed answers.
#   host_array_ops — GIN wordset ?| text[] (also commuted) and GiST band64 ~= i64[] versus the
#              named functions that implement those operators and a direct membership model.
#   host_key — an inet PRIMARY KEY, secondary B-tree index and composite-PK member seek as a bytea
#              key does (indexes.md §5.1): `k = c`, ranges, BETWEEN, IN, `= ANY (ARRAY[…])`, a
#              composite tuple set and an index-nested-loop join; the same predicates over `k + 0`
#              (inet + i64, a host operator the bound detector does not see through) full-scan. Mixed
#              IPv4/IPv6 keys with varied masks over filler rows; an UPDATE and a DELETE move rows
#              across the predicates. A B-tree on abs(masklen(a)) checks nested built-in and
#              extension calls against the original mask lengths (host-types.md §11).
#   host_span — the columnar lanes' stored-byte atom over a host column (packed-leaf.md Track A4):
#              `a = k` / `a <> k` (either operand order) against `a + 0` the span compiler leaves to
#              the evaluator, over NULLs and IPv4/IPv6 bodies. Same counts and rows.
#   exclude_btree — an EXCLUDE USING btree constraint's ordered backing index (and a partial one's,
#              under its predicate conjunct) bounds `code = c`; `code + 0 = c` full-scans. Same rows.
#   where_pushdown — single-relation WHERE conjuncts over a join run as their (preserved) base
#              relation is read (planner.md §3.2); writing each column as `col + 0` makes the conjunct
#              arithmetic, which never moves, so it is applied to the joined rows instead. INNER, LEFT,
#              RIGHT, FULL and three-relation shapes over NULL-bearing data must match by-construction
#              rows — a conjunct wrongly pushed to a NULL-extended side changes the answer.
#   on_pushdown — single-relation ON conjuncts move to the side the join kind allows (planner.md
#              §3.3); writing `col + 0 + 0` keeps them in the ON. INNER/LEFT/RIGHT/FULL, a
#              derived NULL-extended side, and a three-relation chain whose later INNER ON reads a
#              relation an earlier LEFT JOIN NULL-extends (never pushed) must match by-construction rows.
#   derived_pushdown — conjuncts over a derived table's bare output columns move INTO its body (and
#              on to the body's own scans), or onto a CTE reference / SRF in a join (planner.md §3.2);
#              `col + 0` keeps them outside. Bodies with LIMIT, DISTINCT, an own WHERE, a join, and a
#              NULL-extended derived table must match by-construction rows. A correlated LATERAL body
#              and an INSERT source reading a single-use CTE also match their residual forms.
#   distinct_on_pushdown — conjuncts over a DISTINCT ON body's bare ON-key outputs move into the body
#              (planner.md §3.2); an `OFFSET 0` fence keeps them outside. Each must match the
#              by-construction dedup-then-filter answer, as must a conjunct over a non-key column,
#              which stays above the dedup.
#   grouped_setop_pushdown — conjuncts over a grouped body's grouping columns move below its grouping,
#              and conjuncts over a set operation move into every arm (planner.md §3.2); `col + 0`
#              keeps them outside. Grouped bodies (HAVING, joined), a never-pushed ROLLUP body, all
#              six set operators, and a grouped arm over NULL-bearing data must match by-construction
#              rows.
#   cte_window_pushdown — conjuncts over every window's PARTITION BY column move below the window, and
#              conjuncts over a CTE inlined at its one reference move into its body (planner.md
#              §3.2/§3.4); `col + 0` keeps them outside. Row numbers, running and whole-partition
#              aggregates, a never-pushed non-partition column, a grouped window body, single-reference
#              CTEs (joined, chained, grouped, windowed, NULL-extended) and a two-reference
#              (materialized) CTE must match by-construction rows.
#   safe_conjunct_pushdown — conjuncts calling `traps = false` functions and casts, and LIKE / ILIKE
#              with a proven pattern, move to their relation; a conjunct over a set operation moves into
#              an arm the set operation widens, through the widening cast (planner.md §3.5/§3.6). The
#              spelling over `col || ''` / `col + 0` never moves. Every join kind, a grouped body, a
#              DISTINCT body the lossy decimal render must stay out of, a UNION ALL body it moves into,
#              and i32/decimal, i32/i64, and f32/f64 arms must match by-construction rows. Proven integer
#              `/` and `%`, literal regexes, left/right/to_hex, and a hash join's gate-safe residual ON
#              are among the spellings.
#   agg_order — an in-aggregate ORDER BY (aggregates.md §22) folds its input in key order; the same
#              aggregate WITHOUT the clause over a derived table ordered by the same keys folds in that
#              (input) order. Whole-table and grouped jsonb_agg, every direction / NULL placement, a
#              FILTER, a DISTINCT, and jsonb_object_agg's last-wins duplicate key must all match
#              by-construction rows (the buffered sort, its spill, and the plain fold agree).
#   conjunct_order — a filter's top-level AND chain runs cheapest conjunct first (planner.md §3.0),
#              so a guard written AFTER a trapping division keeps it off the rows it rejects, exactly
#              as written guard-first. WHERE, a three-conjunct chain with a NULL-bearing guard, an
#              INNER ON, HAVING, and a guard pushed into a derived body must all match
#              by-construction rows (and never raise 22012).
#   leaf_minmax — bare integer extrema agree with expression operands over the same packed leaves.
#   text_range — UTF-8 ranges feeding exact sums vs concatenation over the same rows.
#   integer_beyond — range endpoints outside an i16/i32 key's range vs the same test over an i64 sum.
#   leaf_range — filtered counts, sums and extrema agree with a comparison over an arithmetic expression.
#   leaf_sum — unfiltered counts and sums agree with expression aggregates across mixed leaves.
#   leaf_offset — packed integer aggregates agree across constant and narrow runs with outliers.
#   leaf_nullable — nullable packed aggregates agree with expression operands at varying NULL densities.
#   leaf_cross — a filter selects the same rows for a different aggregate column as its expression form.
#   leaf_group — grouped packed folds agree with expression keys across widths and cardinalities.
#   leaf_dense_group — direct integer grouping agrees with expression keys across a late key collision.
#   leaf_project — bare column selections agree with expression projections.
#   leaf_pipeline_chain — independent windows across nested numeric and text projections.
#   leaf_pipeline_group — inline grouping versus a materialized CASE predicate.
#   leaf_pipeline_aggregate — streaming reductions versus materialization and CASE.
#   leaf_pipeline — compare two independent windows with a materialized control.
#   leaf_relation — numeric results crossing derived, CTE and expression subquery boundaries.
#   leaf_typed — checked arithmetic and comparisons versus CASE and blocking sorts.
#   leaf_whole — shared fixed-width reductions agree with aggregate FILTER.
#   leaf_stream — streaming windows agree with a blocking sort over the same key.
#   leaf_small — int16 key and value columns use the same relations as int64.
#   leaf_float — stored floats vs computed values in comparisons, groups and top-k.
#   leaf_float_group — bare float grouping keys vs keys computed by adding zero.
#   leaf_float_operand — native and promoted float arithmetic, including grouped CTE readers,
#     vs ordinary aggregation.
#   leaf_operand — shared arithmetic operands vs an ordinary aggregate filter.
#   leaf_expr_group — computed keys vs a no-op aggregate filter, including shared
#                     integer quotients, remainders and their original summands.
#   leaf_multi_group — mixed key tuples vs equivalent expressions.
#   leaf_text_group — stored text keys vs keys computed by appending empty text.
#   leaf_byte_group — stored fixed and variable bytes vs an ordinary aggregate FILTER.
#   leaf_cast_group — integer text keys over inline and materialized projections.
#   long_text_group — stored vs computed keys for grouping, DISTINCT and repeated reads.
#   leaf_wide — int64 comparisons, sums, grouping and top-k versus expression operands.
#   leaf_sort — blocking sorts agree with expression keys across heap and spill windows.
#   leaf_text — text and integer selections vs concatenation before comparison.
#   leaf_hash_group — sparse and high-cardinality groups agree across hash growth and NULLs.
#   constant_folding — an expression whose operands are all literals folds to a constant at plan time
#              (planner.md §3.7); the same expression with every literal bound as a parameter is
#              evaluated per row. Random arithmetic / CASE / COALESCE / NULL trees compared with a
#              column, in the select list, and as constant AND/OR/NOT operands beside a column
#              predicate must return the same by-construction rows in both spellings.
#   contradiction — a provably-never-TRUE bare-column literal AND-chain reads no relation
#              (planner.md §3.1); the same predicate over `col + 0` is not proven and scans. Both must be
#              empty (an ungrouped COUNT returns 0), and satisfiable near-miss ranges must match.
#   dml_contradiction — UPDATE/DELETE whose WHERE is a proven contradiction read nothing
#              (planner.md §3.1); the `col + 0` spelling is not proven and scans. Applied to
#              identically-seeded tables, both leave every row unchanged, and satisfiable near-miss
#              mutations reach the same by-construction end state.
#   view     — a view reference IS the equivalent derived table `(<definition>) AS v(<columns>)`
#              (spec/design/views.md §4): the same query over a view and over its inlined spelling
#              must return the same rows — a pushed-down predicate, a view over a view, a join with a
#              table, an aggregate body, and a column alias list over the reference. Expected rows
#              by construction; view_plan.test pins the matching cost and EXPLAIN.
#   view_write — a write through an updatable view IS a write to its base table (spec/design/
#              views.md §15): UPDATE / DELETE / INSERT / INSERT … ON CONFLICT through a view (and a
#              view over it) and the same writes on an identically seeded table, with the views'
#              conditions and read-only columns inlined, must return the same RETURNING rows and
#              leave the same contents.
#              Expected rows by construction; view_write_jed.test pins cost and EXPLAIN.
#   tlp      — Ternary-Logic Partitioning (SQLancer): for ANY predicate p, every row is in exactly
#              one of `WHERE p` (TRUE) / `WHERE NOT p` (FALSE) / `WHERE p IS NULL` (UNKNOWN), so the
#              three partitions UNION ALL must reconstruct the whole table (and COUNT over the whole
#              = the partition counts summed). Unlike the pushdown family this is NOT an
#              optimized-vs-unoptimized pair — it is an independent oracle for the 3-valued NULL
#              logic itself (comparison-with-NULL, Kleene AND/OR/NOT, IS NULL — the §8 hotspot).
#   gin      — `tags @> Q` over a GIN-indexed array column gathers candidates via the index
#              (spec/design/gin.md §6); the equivalent `Q <@ COALESCE(tags, tags)` is NOT GIN-accelerated (full
#              scan). Both must return identical rows (term gather/intersection oracle).
#   gin_any  — `c = ANY(tags)` over a GIN-indexed array column gathers c's single posting list
#              (gin.md §6); the equivalent `'{c}' <@ COALESCE(tags, tags)` is NOT GIN-accelerated (full scan). Both
#              must return identical rows (single-term gather oracle).
#   gin_or   — `tags IN (Q1, Q2)` / an OR of GIN arms on one column gathers the union of the arms
#              (gin.md §6.3); the same predicates with one arm spelled `NOT (tags <> Q)` / `Q <@ COALESCE(tags, tags)`
#              hold an arm no GIN strategy matches, so they full scan. Both must return the
#              by-construction rows.
#   gin_multi — a multi-column GIN over (a, b) serves `b @> Q` / `k = ANY(b)` / `a && Q` through
#              each column's tagged terms (gin.md §4.4); `Q <@ COALESCE(b, b)` / `COALESCE(a, a) && Q` full scan.
#   gin_eq   — `tags = Q` over a GIN-indexed array column gathers candidates via the @>-superset
#              bound + residual = (gin.md §6); the equivalent `NOT (tags <> Q)` is NOT GIN-accelerated
#              (full scan). Both must return identical rows (exact-equality gather oracle).
#   gin_contained — `tags <@ Q` / `Q @> tags` / `tags = '{}'` gather element postings plus the
#              empty item (gin.md §2/§4, format 64), before and after churning rows to/from `{}`;
#              `COALESCE(tags, tags) <@ Q` / `NOT (tags <> '{}')` full scan. Both must return the
#              by-construction rows.
#   gin_bitmap_or — an OR whose arms two GIN indexes, or two key columns of one multi-column GIN
#              index, serve is one multi-arm bound (gin.md §6.3); the same OR over COALESCE-wrapped
#              columns full scans. Both must return the by-construction rows.
#   gin_multi_and — conjuncts on two or three key columns of one multi-column GIN index are one
#              combined gather (gin.md §4.4); the same conjunction over COALESCE-wrapped columns full
#              scans. Both must return the by-construction rows.
#   gin_correlated — a correlated subquery's GIN conjunct over an outer column, and a join inner's
#              over an earlier-sibling expression, gather through the index (gin.md §6/§6.1); the
#              COALESCE-wrapped spellings full scan. Both must return the by-construction rows.
#   gin_float — GIN over f64[]/f32[] (gin.md §3/§6): `k = ANY(col)` / `col @> Q` / `col = Q`, incl.
#              the cross-width `f64 = ANY(f32[])` / `f32 = ANY(f64[])` memberships, gather through the
#              canonicalizing float key (-0 = +0, NaN = NaN); the equivalent `NOT (k <> ALL(col))` /
#              `Q <@ COALESCE(col, col)` / `NOT (col <> Q)` are NOT GIN-accelerated (full scan). Both must return the
#              by-construction rows under PostgreSQL's total float equality.
#   gin_interval — GIN over interval[] (gin.md §3/§6): `k = ANY(col)` / `col @> Q` / `col = Q`
#              gather through the 16-byte span key, so span-equal spellings (`1 mon` / `30 days` /
#              `720:00:00`) are one term; the equivalent `NOT (k <> ALL(col))` / `Q <@ COALESCE(col, col)` /
#              `NOT (col <> Q)` are NOT GIN-accelerated (full scan). Both must return the
#              by-construction rows under PG's span equality (interval_cmp_value).
#   gin_jsonb — GIN over a jsonb column (jsonb_ops, gin.md §2.1): `doc @> Q`, `doc ? k`, `doc ?| K`,
#              and `doc ?& K` gather candidates from key/value terms; the same predicates over
#              `doc::text::jsonb` (an identity round trip, not the bare column) are NOT GIN-accelerated.
#              Both must return the by-construction rows of PostgreSQL's containment rule.
#   gin_jsonpath — GIN jsonb_ops `@?` / `@@` (gin.md §2.2): lax/strict equality, `&&`/`||`, and
#              filter paths gather through the extracted term tree; the same predicates over
#              `doc::text::jsonb` full scan. Both must return the by-construction rows.
#   gin_skip — the GIN ALL-mode skip-scan (gin.md §6.2) over a multi-leaf entry tree: `tags @> Q`
#              mixing a term in every row, frequent, rare, and absent terms reads only the shortest
#              posting list whole and probes the rest leaf by leaf; the equivalent `Q <@ COALESCE(tags, tags)` is NOT
#              GIN-accelerated (full scan). Both must return the by-construction count and id sum.
#              Compare covered key windows for @>, && and = ANY with a forced table recheck.
#   gin_runs — GIN posting runs under churn (gin.md §4.5): a scattered load then DELETE/UPDATE/INSERT
#              batches; `@>` / `&&` / `= ANY` through the maintained runs vs `<@` full scans, against
#              by-construction counts and sums. Check non-covering windows after rechecks, too.
#              Delete a packed array's sole outlier and a scattered tag from a narrow bigint table.
#              Mix inserted and rewritten slots with a selective delete, then compare neighboring lists.
#   gin_run_edits — append across signed bigint key boundaries, retag run endpoints and interiors,
#              then empty a list. Compare covering GIN probes with scans and the generated keys.
#   leaf_key_patch — compare edited primary keys with keys computed from an unindexed series.
#   packed_array_delete — compare scattered deletes and range changes with fresh packed arrays.
#   packed_array_edits — compare a new lower minimum plus mixed private arrays with a fresh insert.
#   gin_mutation_scan — compare sequential mutations using integer predicates with wrapped predicates
#              on an unindexed twin. Check surviving rows and postings across gaps and rebalances.
#   gin_packed_update — compare covering GIN probes with scans after replacing packed arrays,
#              changing the row set and widening one slot. Check stored values against the model.
#   gin_text — GIN over text[] (gin.md §4.2): `tags @> Q` / `k = ANY(tags)` gather through each element's
#              C text key cut at 128 bytes (long elements sharing a prefix share a term); the
#              equivalent `Q <@ COALESCE(tags, tags)` / `ARRAY[k] <@ COALESCE(tags, tags)` are NOT GIN-accelerated (full scan). Both
#              must return the by-construction rows of byte-exact text equality.
#   gin_dec  — GIN over decimal[] (gin.md §4.3): `d @> Q` / `c = ANY(d)` gather through each element's
#              value-based key cut at 128 bytes (1.5 and 1.50 one term; an integer `c` converted to
#              decimal); the equivalent `Q <@ COALESCE(d, d)` / `ARRAY[c] <@ COALESCE(d, d)` are NOT GIN-accelerated (full scan).
#              Both must return the by-construction rows of numeric equality.
#   gin_bytea — GIN over bytea[] (gin.md §4.3): the same pair over each element's bytea key cut at 128
#              bytes (embedded 0x00 bytes, the empty value, long values sharing a prefix). Both must
#              return the by-construction rows of byte-exact equality.
#   varwidth_span — the columnar lanes' stored-byte atoms (packed-leaf.md §11 Track A4): `s = k` /
#              `s <> k`, `b = k`, `col IS [NOT] NULL`, `tags @>/<@/&& Q` (Q on either side), and
#              COUNT(col) against wrapped spellings (`s || ''`, `COALESCE(tags, NULL)`, `NOT (…)`,
#              `count(s || '')`) the span compiler leaves to the evaluator, over NULLs, '', multibyte
#              text, zero bytes, NULL elements, and compressed / out-of-line values. Both must return
#              the by-construction rows of byte-exact comparison.
#   lane_key_having — the columnar aggregate lane over an integer grouping expression and a HAVING
#              (memory.md §5.4): `GROUP BY a / d`, `a % m`, `a - v * 2` with a WHERE, a bare key with
#              HAVING, and HAVING over the key with LIMIT/OFFSET, against the same query with a no-op
#              row-constructor FILTER that keeps the row path; and a key overflow beside a later filter
#              error, where both must report the filter's. Rows known by construction.
#   grouped_fold — the bounded-spill aggregate folding its resident group state map in place
#              (memory.md §6.6.2): multi-key GROUP BY queries (which the columnar lane never takes)
#              with count/sum/min/max, a growing decimal sum, DISTINCT, FILTER, HAVING, and a WHERE,
#              against correlated scalar subqueries over the SELECT DISTINCT keys (no group state at
#              all). The sweep also runs this scenario on disk (folded in place throughout) and on
#              disk with a tiny work_mem (the map spills mid-fold), so every form must return the
#              by-construction rows in every mode.
#   gin_stats — GIN term statistics (statistics.md §4.5/§6.1): the same `tags @> Q AND n = k` and
#              `c = ANY(tags)` queries before and after ANALYZE, which flips their plans between the GIN
#              index, the ordered index on n, and a full scan, plus the `<@` full-scan spellings. All
#              must return the by-construction rows. Check short and deep prefixes on the same
#              key-only containment query as both the array and the offset change.
#   gin_mut  — a GIN-bounded UPDATE/DELETE: `UPDATE … WHERE tags @> Q` / `DELETE … WHERE c = ANY(tags)`
#              bound their scan through the index (gin.md §6); the SAME predicates spelled `Q <@ COALESCE(tags, tags)`
#              / `'{c}' <@ COALESCE(tags, tags)` are NOT GIN-accelerated (full scan). Applied to two identically-seeded
#              tables (one bounded, one not), both reach the SAME by-construction end state (the bound
#              is transparent under mutation).
#   window_share — the shared window partition/sort pass (window.md §5.2): functions over one named
#              window, the same definition inline, the definition reached through a base-extending
#              named window, each function alone, and the shared functions interleaved with another
#              window must all return the by-construction rows.
#   window   — the window frame sliding-window optimization (window.md §5.2): an explicit expanding
#              `ROWS UNBOUNDED PRECEDING..CURRENT ROW` aggregate (the sliding path) must equal the
#              DEFAULT-frame aggregate (the separate running-pass path) — distinct ids ⇒ no peers ⇒
#              the two frames coincide; the moving COUNT(*)/SUM forms (the un-fold / partial-rebuild
#              paths) must match the by-construction rows. An independent oracle for a bug all three
#              cores might share.
#
# Algebraic-equivalence oracles (like TLP, NOT optimization pairs — equivalent SPELLINGS must agree):
#   predicate   — one predicate written many logically-equivalent ways (AND/OR commutativity, Kleene
#                 De Morgan, double negation, `IN`↔OR-chain, `BETWEEN`↔`>= AND <=`) must return the
#                 same rows under 3VL — each is a different parse/eval path (desugaring, connective
#                 precedence). Independent oracle for the boolean-connective surface (§8 hotspot).
#   setop_logic — connective ↔ set operation over a unique key: `WHERE p OR q` == `(WHERE p) UNION
#                 (WHERE q)`, `WHERE p AND q` == `(WHERE p) INTERSECT (WHERE q)`, plus UNION/INTERSECT/
#                 DISTINCT idempotence + a NULL-group DISTINCT collapse, and the same OR/AND pairs as
#                 INSERT … SELECT sources (a set-op source stores what the connective source stores),
#                 and with q's id-set written as a VALUES operand (UNION/INTERSECT/EXCEPT VALUES …).
#                 Exercises the set-op dedup path against the same logic — catches a dedup/hash bug
#                 all cores share.
#   join_comm   — INNER JOIN commutes (`a JOIN b` == `b JOIN a`) and equals the CROSS JOIN filtered by
#                 the same equality. Same projected pairs, different execution shapes (operand order,
#                 join operator vs Cartesian-product + residual filter). Independent join-semantics oracle.
#   paren_lateral — a parenthesized join whose LATERAL item / table function reaches the relation to
#                 its left (grammar.md §15) is a correlated lateral relation; the same rows come from the
#                 flat left-deep chain with the LATERAL item after both relations, and from the join with
#                 the lateral filter folded into its ON. INNER, LEFT (NULL-extended), aliased, and
#                 table-function forms over NULL-bearing data must match by-construction rows.
#   right_lateral — a RIGHT/FULL join whose LATERAL item references only relations outside that join
#                 (grammar.md §44): an earlier comma item, the relation to the left of an enclosing
#                 group, or an enclosing query. The item is materialized once per evaluation of the
#                 join; the same rows come from the comma item parenthesized, from the swapped LEFT
#                 JOIN, and from the join inside a LATERAL derived table, over NULL-bearing data.
#
# Determinism (CLAUDE.md §10): generation is SEEDED, so a discovered failure reduces to this exact
# deterministic .test, which then joins the corpus. The fuzzer is dev-time discovery; the emitted
# .test is the reproducible artifact — and `scripts/reduce.rb` shrinks a failing one to a minimal
# committable regression `.test` (ddmin over records, preserving the exact failure signature).
#
#   ruby scripts/norec_gen.rb [seed]            # one seed, all scenarios, run on Go + TS
#   ruby scripts/norec_gen.rb --sweep 20        # seeds 1..20 × all scenarios, all three cores
#   ruby scripts/norec_gen.rb 7 --keep          # generate seed 7 and LEAVE the files for inspection
#   ruby scripts/norec_gen.rb --seeds 1,2 --scenarios pqs,tlp   # only the named scenarios

require "json"
require "open3"
require "fileutils"
require "tmpdir"
require "digest"
require "date"
require_relative "lib/jobs"
require_relative "pqs"

# Each core ships a conformance binary that WALKS a corpus root (spec/conformance/suites, or
# JED_CONFORMANCE_SUITES) and prints one `PASS|FAIL|SKIP <relpath>` line per file (identical format
# across cores). So we generate every file into a scratch root's metamorphic/ (the real tree with
# --keep), then run each core ONCE, all three at the same time — 3 harness runs, not 3×(files).
#
# Every core walks only the generated files: the full-corpus walks are `mise run conformance` and,
# for Rust's debug-assertion / overflow-check pass, `mise run conformance:rust:checked`. Rust runs
# the generated files under that same `checked` profile, so random arithmetic hits overflow checks.
NOREC_FILTER = { "JED_CONFORMANCE_FILTER" => "metamorphic/_norec_" }.freeze
CORES = {
  "rust" => { dir: %w[impl rust], env: NOREC_FILTER,
              cmd: %w[cargo run --profile checked --quiet --features tooling --bin conformance], disk: %w[-- disk] },
  "go" => { dir: %w[impl go], env: NOREC_FILTER, cmd: %w[go run -tags jedtooling ./cmd/conformance],
            disk: %w[disk] },
  "ts" => { dir: %w[impl ts], env: NOREC_FILTER, cmd: %w[npm run --silent conformance], disk: %w[-- disk] },
}.freeze

# Scenarios whose optimization runs only on a file-backed database. Their files also run in the disk
# mode. Grouped folds also run with a tiny work_mem to force every spill-capable structure to spill.
DISK_SCENARIOS = {
  "gin_runs" => [{}],
  "gin_run_edits" => [{}],
  "leaf_key_patch" => [{}],
  "packed_array_delete" => [{}],
  "packed_array_edits" => [{}],
  "gin_mutation_scan" => [{}],
  "gin_packed_update" => [{}],
  "unnest_fold" => [{}],
  "late_join" => [{}],
  "group_batch" => [{}],
  "range_gather" => [{}],
  "derived" => [{}],
  "leaf_minmax" => [{}],
  "text_range" => [{}],
  "leaf_range" => [{}],
  "leaf_sum" => [{}],
  "leaf_offset" => [{}],
  "leaf_nullable" => [{}],
  "leaf_cross" => [{}],
  "leaf_group" => [{}],
  "leaf_dense_group" => [{}],
  "leaf_hash_group" => [{}],
  "leaf_text" => [{}],
  "leaf_float_operand" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_operand" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "host_fold" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_expr_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_multi_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_text_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_byte_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_cast_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "long_text_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_project" => [{}],
  "leaf_whole" => [{}],
  "leaf_stream" => [{}],
  "leaf_typed" => [{}],
  "leaf_pipeline_chain" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "4096" }],
  "leaf_pipeline_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "4096" }],
  "leaf_pipeline_aggregate" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_pipeline" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_relation" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_small" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_float" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_float_group" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }, { "JED_CONFORMANCE_WORK_MEM" => "1" }],
  "leaf_wide" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "leaf_sort" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "16384" }],
  "grouped_fold" => [{}, { "JED_CONFORMANCE_WORK_MEM" => "256" }],
  "topk" => [{}],
  "distinct_on_order" => [{}],
}.freeze

# Per-scenario `# requires:` — the minimal capability set, so a still-incomplete core skips a
# scenario it can't run rather than failing (conformance.md §3), and each scenario gates tightly.
PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                  query.where_eq query.comparison_order query.point_lookup query.order_by
                  query.logical_connectives expr.arithmetic expr.between expr.comparison_value
                  types.i32 dml.insert_select query.set_returning].freeze
TIME_KEY_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert dml.insert_multi_row
                  query.select query.where_eq query.comparison_order query.point_lookup query.order_by
                  query.limit query.order_by_index_scan expr.between expr.in_list expr.comparison_value
                  types.i32 types.time types.interval dml.insert_select query.set_returning].freeze
COMPOSITE_PK_REQ = %w[ddl.create_table ddl.primary_key ddl.composite_primary_key dml.insert
                      dml.insert_multi_row dml.update query.select query.where_eq
                      query.comparison_order query.logical_connectives query.order_by
                      query.point_lookup query.composite_pk_pushdown expr.arithmetic
                      expr.between types.i32 dml.insert_select query.set_returning].freeze
LIMIT_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
               query.comparison_order query.order_by query.limit query.offset
               query.limit_short_circuit types.i32].freeze
JOIN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
              query.where_eq query.comparison_order query.order_by query.order_by_keys
              query.qualified_column query.join_inner query.join_left query.join_pushdown
              query.point_lookup expr.arithmetic expr.comparison_value types.i32].freeze
CORRELATED_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                    query.where_eq query.comparison_order query.order_by query.qualified_column
                    query.subquery_scalar query.subquery_in query.subquery_exists
                    query.subquery_correlated query.correlated_pushdown expr.arithmetic types.i32
                    null.three_valued dml.insert_select query.set_returning].freeze
INL_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index maintenance.analyze query.table_alias
             dml.insert dml.insert_multi_row query.select query.where_pushdown query.on_pushdown
             query.where_eq query.comparison_order query.order_by query.order_by_keys
             query.qualified_column query.join_inner query.join_left query.index_nested_loop
             query.point_lookup expr.arithmetic types.i32 null.three_valued
             query.any_array_point_lookup query.interval_set query.composite_key_set
             query.or_in_point_lookup query.logical_connectives ddl.composite_primary_key
             func.array_quantified types.array cast.array expr.in_list dml.insert_select query.set_returning].freeze
INDEX_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert dml.insert_multi_row
               dml.update dml.delete query.select query.where_eq query.comparison_order
               query.order_by expr.arithmetic expr.comparison_value types.i32
               null.three_valued].freeze
INDEX_RANGE_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                     dml.insert_multi_row query.select query.comparison_order query.order_by
                     query.index_range query.aggregates query.logical_connectives dml.insert_select
                     dml.delete query.where_eq query.point_lookup
                     query.set_returning maintenance.analyze expr.arithmetic expr.comparison_value types.i32
                     null.three_valued].freeze
COST_PLAN_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                   dml.insert_multi_row query.select query.where_eq query.comparison_order query.logical_connectives
                   query.order_by query.index_range expr.arithmetic expr.comparison_value
                   types.i32].freeze
COST_PLAN_P6B_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.gin_index
                       ddl.gist_index dml.insert dml.insert_multi_row query.select query.where_eq
                       query.comparison_order query.logical_connectives query.order_by
                       query.order_by_keys query.limit query.index_range query.or_in_point_lookup
                       query.interval_set query.gin_scan query.gist_scan query.order_by_index_scan
                       expr.arithmetic expr.comparison_value types.i32 types.array types.range
                       func.array_containment func.range_constructors func.range_operators].freeze
COST_PLAN_P7_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                      query.join_inner query.qualified_column query.comparison_order query.order_by
                      query.order_by_keys query.limit query.index_nested_loop query.hash_join
                      query.order_by_join_scan expr.arithmetic types.i32].freeze
COST_PLAN_P8_REQ = %w[maintenance.analyze query.cte ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                      query.join_inner query.join_left query.cross_join query.qualified_column
                      query.comparison_order query.order_by query.order_by_keys query.limit
                      query.index_nested_loop query.hash_join query.order_by_join_scan query.is_null
                      expr.arithmetic types.i32 null.three_valued].freeze
COST_PLAN_DML_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.gin_index
                       ddl.gist_index dml.insert dml.insert_multi_row dml.update dml.delete
                       dml.costed_access query.select query.where_eq query.comparison_order
                       query.logical_connectives query.order_by query.index_range
                       query.or_in_point_lookup query.interval_set query.index_mutation
                       query.gin_scan query.gist_scan expr.arithmetic types.i32 types.array
                       types.range func.array_containment func.range_constructors
                       func.range_operators].freeze
INDEX_MUT_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                   dml.insert_multi_row dml.update dml.delete query.select query.where_eq
                   query.comparison_order query.order_by query.or_in_point_lookup
                   query.index_mutation expr.arithmetic expr.in_list types.i32
                   null.three_valued].freeze
INDEX_PREFIX_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                      dml.insert_multi_row query.select query.where_eq query.comparison_order
                      query.order_by query.index_prefix query.index_range expr.arithmetic
                      query.order_by_index_scan query.order_by_expr query.limit query.offset
                      harness.params resource.cost_metering resource.cost_limit
                      expr.comparison_value types.i32 null.three_valued].freeze
INDEX_VARTAIL_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                       dml.insert_multi_row query.select query.where_eq query.comparison_order
                       query.order_by query.index_prefix query.index_range
                       query.index_variable_width_tail expr.arithmetic expr.comparison_value
                       expr.text_concat types.i32 types.text types.decimal null.three_valued].freeze
INDEX_CONTAINER_TAIL_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.index_key_order
                              dml.insert dml.insert_multi_row query.select query.where_eq
                              query.comparison_order query.order_by query.index_prefix query.index_range
                              query.or_in_point_lookup query.interval_set expr.in_list
                              query.index_variable_width_tail query.index_container_tail
                              expr.arithmetic expr.comparison_value types.i32 types.array types.range
                              null.three_valued].freeze
PARTIAL_INDEX_REQ = %w[maintenance.analyze ddl.create_table ddl.primary_key ddl.secondary_index ddl.index_partial
                       query.table_alias query.table_column_alias
                       dml.insert dml.insert_multi_row dml.delete query.select query.where_eq
                       query.comparison_order query.logical_connectives query.order_by
                       query.order_by_keys query.limit query.qualified_column query.join_inner
                       query.join_left query.index_nested_loop query.order_by_index_scan
                       query.or_in_point_lookup query.index_partial query.index_partial_implication
                       query.index_partial_full_scan query.index_partial_access_paths expr.in_list
                       expr.arithmetic expr.comparison_value expr.text_concat types.i32 types.text
                       null.three_valued].freeze
PARTIAL_REFUTATION_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.index_partial
                            dml.insert dml.insert_multi_row query.select query.where_eq
                            query.comparison_order query.logical_connectives query.order_by
                            query.is_null query.index_partial query.index_partial_implication
                            query.index_partial_full_scan query.index_partial_refutation expr.in_list
                            expr.case expr.arithmetic expr.text_concat dml.insert_select
                            query.set_returning types.i32 types.text types.decimal types.boolean
                            null.three_valued].freeze
INDEX_ORDER_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                     dml.insert_multi_row query.select query.order_by query.order_by_keys
                     query.limit query.offset query.order_by_index_scan types.i32
                     null.three_valued].freeze
INDEX_KEY_ORDER_REQ = %w[ddl.index_key_order ddl.create_table ddl.primary_key ddl.secondary_index
                         dml.insert dml.insert_multi_row query.select query.comparison_order
                         query.order_by query.order_by_keys query.limit query.offset
                         query.order_by_index_scan query.order_by_topk query.index_range
                         query.or_in_point_lookup expr.in_list expr.arithmetic types.i32
                         null.three_valued].freeze
INDEX_BACKWARD_REQ = %w[ddl.index_key_order ddl.create_table ddl.primary_key ddl.secondary_index
                        dml.insert dml.insert_multi_row query.select query.comparison_order
                        query.order_by query.order_by_keys query.limit query.offset
                        query.order_by_index_scan query.order_by_index_backward query.order_by_topk
                        query.index_range query.bounded_limit_streaming query.or_in_point_lookup
                        query.interval_set expr.in_list expr.arithmetic types.i32
                        null.three_valued].freeze
OR_IN_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert dml.insert_multi_row
               dml.update dml.delete query.select query.where_eq query.order_by
               query.logical_connectives query.point_lookup query.or_in_point_lookup expr.in_list
               expr.arithmetic expr.comparison_value types.i32 null.three_valued
               resource.in_list_expansion query.any_array_point_lookup func.array_quantified
               types.array dml.insert_select query.set_returning].freeze
INTERVAL_SET_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row dml.update
                      query.select query.where_eq query.comparison_order query.order_by
                      query.logical_connectives query.point_lookup query.or_in_point_lookup
                      query.interval_set expr.in_list expr.between expr.arithmetic types.i32 dml.insert_select query.set_returning].freeze
ANY_ARRAY_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert dml.insert_multi_row
                   dml.update query.select query.where_eq query.comparison_order query.order_by
                   query.logical_connectives query.point_lookup query.or_in_point_lookup
                   query.interval_set query.any_array_point_lookup func.array_quantified types.array
                   types.array_multidim cast.array expr.arithmetic types.i32 types.i64 types.decimal types.f32 types.f64
                   null.three_valued query.subquery_in query.subquery_quantified dml.insert_select query.set_returning].freeze
COMPOSITE_KEY_SET_REQ = %w[ddl.create_table ddl.primary_key ddl.composite_primary_key dml.insert
                           dml.insert_multi_row dml.update query.select query.where_eq
                           query.comparison_order query.order_by query.logical_connectives
                           query.point_lookup query.composite_pk_pushdown query.or_in_point_lookup
                           query.interval_set query.any_array_point_lookup query.composite_key_set
                           func.array_quantified types.array cast.array expr.in_list expr.arithmetic
                           types.i32 null.three_valued dml.insert_select query.set_returning].freeze
INDEX_KEY_SET_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                       dml.insert_multi_row dml.update query.select query.where_eq
                       query.comparison_order query.order_by query.logical_connectives
                       query.point_lookup query.index_range query.index_mutation
                       query.or_in_point_lookup query.interval_set query.any_array_point_lookup
                       query.composite_key_set maintenance.analyze func.array_quantified types.array
                       cast.array expr.in_list expr.arithmetic types.i32 types.text
                       null.three_valued].freeze
BOUNDED_LIMIT_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.gin_index dml.insert
                       dml.insert_multi_row query.select query.comparison_order query.logical_connectives
                       query.order_by query.order_by_keys query.limit query.offset query.index_range
                       query.interval_set query.gin_scan query.bounded_limit_streaming expr.between
                       expr.arithmetic types.i32 types.array func.array_containment].freeze
TOPK_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
              query.distinct query.order_by query.order_by_keys query.order_by_expr query.limit
              query.offset query.order_by_topk expr.arithmetic types.i32 types.decimal null.three_valued].freeze
HASH_JOIN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                   query.join_inner query.join_left query.qualified_column query.order_by
                   query.order_by_keys query.hash_join query.where_pushdown expr.arithmetic types.i32
                   dml.insert_select query.set_returning query.derived_table query.aggregates
                   query.index_nested_loop query.comparison_order expr.case
                   ddl.secondary_index ddl.index_expr ddl.index_partial query.is_null
                   query.logical_connectives query.where_eq expr.coalesce
                   null.three_valued].freeze
AGG_ORDER_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                   query.order_by query.order_by_keys query.group_by query.derived_table
                   query.aggregates query.aggregate_distinct query.aggregate_filter
                   query.aggregate_order_by expr.comparison_value types.i32 types.jsonb
                   func.json_agg func.json_object_agg].freeze
DISTINCT_ORDER_REQ = %w[ddl.create_table ddl.primary_key ddl.composite_primary_key dml.insert
                        dml.insert_multi_row query.select query.distinct query.order_by
                        query.order_by_keys query.limit query.offset query.order_by_pk_scan
                        types.i32].freeze
DISTINCT_ON_ORDER_REQ = %w[ddl.create_table ddl.primary_key ddl.composite_primary_key
                           ddl.secondary_index dml.insert dml.insert_multi_row query.select
                           dml.insert_select query.set_returning maintenance.analyze
                           query.distinct_on query.distinct_on_streaming query.order_by
                           query.order_by_keys query.limit query.offset
                           query.order_by_pk_scan query.comparison_order expr.arithmetic
                           types.i32].freeze
JOIN_ORDER_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                    query.join_inner query.qualified_column query.table_alias query.where_eq
                    query.comparison_order query.order_by query.order_by_keys query.limit
                    query.offset query.order_by_join_scan types.i32].freeze
JOIN_INL_TOPN_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                       dml.insert_multi_row query.select query.join_inner query.qualified_column
                       query.table_alias query.where_eq query.order_by query.order_by_keys query.limit
                       query.offset query.index_nested_loop query.order_by_join_scan
                       query.order_by_join_inl query.logical_connectives query.where_pushdown query.cte
                       query.comparison_order expr.arithmetic types.i32 null.three_valued].freeze
GIN_INL_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index dml.insert dml.insert_multi_row
                  query.select query.join_inner query.qualified_column query.order_by
                  query.index_nested_loop query.gin_scan query.gin_index_nested_loop types.i32
                  types.array func.array_containment null.three_valued].freeze
GIST_INL_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_index ddl.gist_scalar_index dml.insert
                   dml.insert_multi_row query.select query.join_inner query.qualified_column
                   query.order_by query.comparison_order query.logical_connectives
                   query.index_nested_loop query.gist_scan query.gist_scalar_scan
                   query.gist_index_nested_loop types.i32 types.range func.range_operators
                   null.three_valued].freeze
TLP_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
             query.where_eq query.comparison_order query.order_by query.is_null
             query.logical_connectives query.union query.aggregates query.group_by
             query.derived_table query.subquery_scalar expr.arithmetic expr.comparison_value
             expr.coalesce expr.greatest_least expr.case cast.explicit types.i32 types.decimal
             null.three_valued].freeze
CTE_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
             query.where_eq query.comparison_order query.order_by query.cte expr.arithmetic
             expr.between expr.comparison_value types.i32].freeze
WINDOW_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                query.order_by query.window query.window_aggregate query.window_frame types.i32].freeze
WINDOW_SHARE_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                      query.order_by query.window query.window_ranking query.window_offset
                      query.window_aggregate query.window_named query.window_base_extend
                      query.cte query.limit query.offset query.order_by_keys query.distinct expr.arithmetic types.i32 resource.query_memory resource.cost_limit].freeze
GIN_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan dml.insert
             dml.insert_multi_row query.select query.order_by types.i32 types.array
             func.array_containment].freeze
GIN_ANY_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_any_eq dml.insert
                 dml.insert_multi_row query.select query.order_by types.i32 types.array
                 func.array_quantified func.array_containment].freeze
GIN_OR_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                query.gin_array_eq query.gin_disjunction dml.insert dml.insert_multi_row query.select
                query.order_by query.where_eq query.logical_connectives expr.in_list types.i32
                types.array func.array_containment func.array_quantified cast.operator].freeze
GIN_MULTI_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index ddl.gin_multi_column query.gin_scan
                   query.gin_any_eq dml.insert dml.insert_multi_row query.select query.order_by
                   query.logical_connectives types.i32 types.array func.array_containment
                   func.array_quantified expr.coalesce cast.operator].freeze
GIN_JSONPATH_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_jsonb_ops
                      query.gin_jsonb_jsonpath dml.insert dml.insert_multi_row query.select query.order_by
                      types.i32 types.text types.jsonb types.jsonpath types.json_casts expr.jsonpath_filter
                      expr.jsonpath_match cast.operator].freeze
GIN_RUNS_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                  query.gin_mutation dml.insert dml.insert_multi_row dml.update dml.delete query.select
                  dml.insert_select dml.with_clause query.cte query.cte_data_modifying query.set_returning types.i64 expr.case
                  query.aggregates query.logical_connectives types.i32 types.text types.array
                  func.array_containment func.array_quantified expr.arithmetic cast.operator
                  query.gin_array_eq query.gin_contained query.order_by query.order_by_pk_scan
                  query.limit query.offset query.bounded_limit_streaming query.where_eq
                  func.array expr.coalesce resource.cost_limit resource.query_memory].freeze
GIN_RUN_EDITS_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_mutation
                       dml.insert dml.insert_select dml.update dml.delete query.select query.where_eq query.point_lookup
                       query.logical_connectives query.order_by query.order_by_pk_scan query.set_returning
                       types.i64 types.array expr.arithmetic expr.coalesce cast.operator func.array
                       func.array_containment resource.cost_limit resource.query_memory].freeze
LEAF_KEY_PATCH_REQ = %w[ddl.create_table ddl.primary_key dml.insert_select dml.delete query.select
                        query.where_eq query.logical_connectives query.order_by query.order_by_pk_scan
                        query.set_returning types.i64 types.text expr.arithmetic expr.case expr.text_concat
                        cast.operator resource.cost_limit resource.query_memory].freeze
PACKED_ARRAY_DELETE_REQ = %w[ddl.create_table ddl.primary_key dml.insert_select dml.delete query.select
                             query.where_eq query.logical_connectives query.order_by query.order_by_pk_scan
                             query.set_returning types.i64 types.array expr.arithmetic expr.case cast.operator
                             func.array resource.cost_limit resource.query_memory].freeze
GIN_EQ_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_array_eq dml.insert
                dml.insert_multi_row query.select query.order_by query.where_eq types.i32
                types.array].freeze
GIN_CONTAINER_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_element_types
                       query.gin_container_elements query.gin_scan query.gin_any_eq query.gin_array_eq
                       query.gin_contained query.gin_mutation dml.insert dml.insert_multi_row dml.update
                       dml.delete query.select query.order_by types.composite types.array_composite
                       types.enum types.jsonb types.i32 types.text types.array func.array_containment
                       func.array_quantified cast.operator].freeze
GIN_BPCHAR_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_element_types
                    query.gin_bpchar_elements query.gin_scan query.gin_any_eq query.gin_contained
                    query.gin_mutation dml.insert dml.insert_multi_row dml.update dml.delete
                    query.select query.order_by types.bpchar types.text types.i32 types.array
                    func.array_containment func.array_quantified expr.text_concat cast.operator].freeze
GIN_CONTAINED_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_array_eq
                       query.gin_contained query.gin_mutation dml.insert dml.insert_multi_row dml.update
                       dml.delete query.select query.order_by query.logical_connectives types.i32
                       types.array func.array_containment].freeze
GIN_BITMAP_OR_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index ddl.gin_multi_column query.gin_scan
                       query.gin_any_eq query.gin_array_eq query.gin_contained query.gin_disjunction
                       query.gin_bitmap_or dml.insert dml.insert_multi_row query.select query.order_by
                       query.logical_connectives types.i32 types.array func.array_containment
                       func.array_quantified].freeze
GIN_MULTI_AND_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index ddl.gin_multi_column query.gin_scan
                       query.gin_any_eq query.gin_array_eq query.gin_contained query.gin_multi_column_and
                       dml.insert dml.insert_multi_row query.select query.order_by
                       query.logical_connectives types.i32 types.array func.array_containment
                       func.array_quantified].freeze
GIN_CORRELATED_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                        query.gin_contained query.gin_index_nested_loop query.gin_correlated
                        query.gin_sibling_expression query.index_nested_loop query.join_inner
                        query.qualified_column query.table_alias query.subquery_scalar
                        query.subquery_correlated query.aggregates dml.insert dml.insert_multi_row
                        query.select query.order_by types.i32 types.array func.array
                        func.array_containment func.array_quantified expr.arithmetic].freeze
GIN_FLOAT_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                   query.gin_array_eq query.gin_float_elements dml.insert dml.insert_multi_row
                   query.select query.order_by query.logical_connectives types.i32 types.f64
                   types.f32 types.array func.array_containment func.array_quantified
                   cast.operator].freeze
GIN_INTERVAL_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                      query.gin_array_eq query.gin_interval_elements dml.insert dml.insert_multi_row
                      query.select query.order_by query.logical_connectives types.i32 types.interval
                      types.array func.array_containment func.array_quantified cast.operator].freeze
GIN_MUT_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_mutation query.gin_any_eq
                 dml.insert dml.insert_multi_row dml.update dml.delete query.select query.where_eq
                 query.order_by types.i32 types.array func.array_containment func.array_quantified].freeze
GIN_MUTATION_SCAN_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan
                           dml.insert dml.insert_select dml.update dml.delete query.select query.where_eq
                           query.order_by query.order_by_pk_scan query.comparison_order query.set_returning
                           types.i64 types.text types.array expr.case expr.arithmetic expr.coalesce cast.operator
                           func.array func.array_containment resource.cost_limit resource.query_memory].freeze
GIN_PACKED_UPDATE_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_mutation
                           dml.insert dml.insert_select dml.update dml.delete dml.with_clause query.cte
                           query.cte_data_modifying query.select query.where_eq query.point_lookup
                           query.order_by query.order_by_pk_scan query.set_returning types.i64 types.array
                           expr.case expr.arithmetic expr.coalesce cast.operator func.array
                           func.array_containment resource.cost_limit resource.query_memory].freeze
GIN_JSONB_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_jsonb_ops
                   dml.insert dml.insert_multi_row query.select query.order_by types.i32 types.text
                   types.jsonb types.json_casts func.jsonb_contains cast.operator].freeze
GIN_SKIP_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan dml.insert
                  dml.insert_select query.select query.aggregates query.set_returning types.i64
                  types.array func.array_containment expr.arithmetic cast.operator query.gin_any_eq
                  func.array_quantified func.array query.logical_connectives query.comparison_order
                  query.order_by query.limit query.offset resource.cost_limit].freeze
GIN_TEXT_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                  query.gin_element_types query.gin_text_elements dml.insert dml.insert_multi_row
                  query.select query.order_by types.i32 types.text types.array func.array
                  func.array_containment func.array_quantified cast.operator].freeze
GIN_DEC_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                 query.gin_element_types query.gin_decimal_elements dml.insert dml.insert_multi_row
                 query.select query.order_by types.i32 types.decimal types.array func.array
                 func.array_containment func.array_quantified cast.operator].freeze
GIN_BYTEA_REQ = %w[ddl.create_table ddl.primary_key ddl.gin_index query.gin_scan query.gin_any_eq
                   query.gin_element_types query.gin_bytea_elements dml.insert dml.insert_multi_row
                   query.select query.order_by types.i32 types.bytea types.array func.array
                   func.array_containment func.array_quantified cast.operator].freeze
GIN_STATS_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index ddl.gin_index query.gin_scan
                   query.gin_any_eq maintenance.analyze maintenance.analyze_gin_terms dml.insert
                   dml.insert_select query.select query.set_returning query.order_by query.where_eq
                   query.order_by_pk_scan query.limit query.offset query.limit_param query.bounded_limit_streaming
                   expr.coalesce resource.cost_limit
                   types.i32 types.i64 types.array func.array func.array_containment
                   func.array_quantified expr.arithmetic cast.operator harness.params].freeze
GIST_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_index ddl.gist_index_expr ddl.index_expr expr.arithmetic query.gist_scan dml.insert
              dml.insert_multi_row query.select query.order_by types.i32 types.range
              func.range_constructors func.range_operators].freeze
EXCLUDE_BTREE_REQ = %w[ddl.create_table ddl.primary_key ddl.exclusion_constraint ddl.exclusion_btree
                       ddl.exclusion_partial dml.insert dml.insert_multi_row query.select
                       query.order_by query.where_eq query.logical_connectives expr.arithmetic
                       types.i32 types.text types.boolean types.boolean_storable].freeze
GIST_PARTIAL_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_index ddl.gist_partial_index
                      query.gist_scan dml.insert dml.insert_multi_row dml.update query.select
                      query.order_by query.logical_connectives types.i32 types.range types.boolean
                      func.range_constructors func.range_operators expr.coalesce].freeze
GIST_MULTICOL_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_index ddl.gist_scalar_index
                       ddl.gist_multicolumn_index query.gist_scan query.gist_scalar_scan dml.insert
                       dml.insert_multi_row dml.update dml.delete query.select query.order_by
                       query.where_eq query.logical_connectives expr.arithmetic types.i32 types.range
                       func.range_constructors func.range_operators].freeze
HOST_SRF_STREAM_REQ = %w[host.types host.set_returning query.select query.where_eq query.order_by
                         query.limit query.offset expr.arithmetic types.i64 types.text].freeze
GIST_HOST_REQ = %w[host.gist_predicates types.f32 types.f64 query.gist_index_nested_loop
                   query.host_gist_index_nested_loop query.qualified_column query.join_left host.types host.operators host.gist_opclass host.int_gist_opclass host.named_gist_opclass
                   ddl.create_table ddl.primary_key ddl.gist_index query.gist_scan dml.insert dml.insert_multi_row
                   query.select query.order_by query.where_eq types.i32 types.i64 cast.explicit cast.string_literal].freeze
HOST_ARRAY_OPS_REQ = %w[host.types host.operators host.generic_signatures host.gin_opclass host.int_gist_opclass
                        ddl.create_table ddl.primary_key ddl.gin_index ddl.gist_index dml.insert dml.insert_multi_row
                        query.select query.order_by query.gin_scan query.gist_scan types.i32 types.i64 types.text
                        types.array cast.explicit cast.string_literal].freeze
HOST_KEY_REQ = %w[host.types host.operators host.key_bounds ddl.create_table ddl.primary_key
                  ddl.index_expr query.index_expr func.abs expr.arithmetic
                  ddl.composite_primary_key ddl.secondary_index dml.insert dml.insert_multi_row
                  dml.insert_select dml.update dml.delete query.select query.where_eq
                  query.comparison_order query.order_by query.qualified_column query.join_inner
                  query.point_lookup query.composite_pk_pushdown query.or_in_point_lookup
                  query.interval_set query.any_array_point_lookup query.composite_key_set
                  query.index_range query.index_nested_loop query.logical_connectives
                  func.array_quantified types.array expr.in_list expr.between cast.explicit
                  types.i32 null.three_valued query.set_returning].freeze
HOST_SPAN_REQ = %w[host.types host.operators host.key_bounds ddl.create_table ddl.primary_key
                   dml.insert dml.insert_multi_row query.select query.where_eq query.order_by
                   query.aggregates query.logical_connectives cast.explicit types.i32].freeze
GIST_SCALAR_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_scalar_index query.gist_scalar_scan
                     dml.insert dml.insert_multi_row query.select query.order_by
                     query.comparison_order query.logical_connectives types.i32 query.where_eq].freeze
GIST_SCALAR_WIDE_REQ = %w[ddl.create_table ddl.primary_key ddl.gist_scalar_index ddl.secondary_index
                          query.gist_scalar_scan query.order_by_index_scan dml.insert
                          dml.insert_multi_row query.select query.order_by query.limit
                          query.comparison_order query.logical_connectives query.where_eq
                          expr.arithmetic types.i32 types.f64 types.interval].freeze
PREDICATE_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                   query.comparison_order query.order_by query.logical_connectives expr.between
                   expr.in_list expr.comparison_value types.i32 null.three_valued].freeze
SETOP_LOGIC_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                     dml.insert_select dml.insert_select_setop query.select
                     query.comparison_order query.order_by query.offset query.logical_connectives
                     query.union query.intersect query.except query.values_query query.distinct
                     expr.comparison_value types.i32 null.three_valued].freeze
PAREN_LATERAL_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                       query.comparison_order query.order_by query.order_by_keys query.qualified_column
                       query.table_alias query.join_inner query.join_left query.cross_join
                       query.derived_table query.lateral query.set_returning query.join_parenthesized
                       query.select_no_from expr.arithmetic expr.comparison_value null.three_valued types.i32].freeze
RIGHT_LATERAL_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                       query.comparison_order query.order_by query.order_by_keys query.qualified_column
                       query.table_alias query.join_inner query.join_left query.join_right query.join_full
                       query.cross_join query.comma_from query.derived_table query.lateral
                       query.join_parenthesized query.select_no_from query.aggregates
                       query.subquery_scalar query.subquery_correlated expr.comparison_value
                       null.three_valued types.i32].freeze
JOIN_COMM_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                   query.comparison_order query.order_by query.order_by_keys query.qualified_column
                   query.where_eq query.join_inner query.cross_join expr.comparison_value
                   types.i32].freeze

WHERE_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                        query.where_eq query.comparison_order query.logical_connectives query.order_by
                        query.order_by_keys query.qualified_column query.join_inner query.join_left
                        query.join_right query.join_full query.cross_join query.is_null
                        query.is_distinct_from query.where_pushdown expr.arithmetic expr.between
                        expr.comparison_value null.three_valued types.i32].freeze
ON_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                     query.where_eq query.comparison_order query.logical_connectives query.order_by
                     query.order_by_keys query.qualified_column query.join_inner query.join_left
                     query.join_right query.join_full query.is_null query.is_distinct_from
                     query.where_pushdown query.derived_pushdown query.on_pushdown query.derived_table
                     expr.arithmetic expr.between expr.comparison_value null.three_valued types.i32].freeze
DISTINCT_ON_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                              query.select query.where_eq query.comparison_order
                              query.logical_connectives query.order_by query.order_by_keys
                              query.offset query.distinct_on query.distinct_on_pushdown query.is_null
                              query.derived_table query.derived_pushdown query.where_pushdown
                              query.cte types.i32].freeze
DERIVED_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                          query.where_eq query.comparison_order query.logical_connectives query.order_by
                          query.order_by_keys query.qualified_column query.join_inner query.join_left
                          query.limit query.distinct query.cte query.set_returning query.is_null
                          query.is_distinct_from query.where_pushdown query.derived_pushdown
                          query.derived_table query.lateral query.cross_join dml.with_clause
                          dml.insert_select expr.arithmetic expr.between expr.comparison_value
                          null.three_valued types.i32].freeze
GROUPED_SETOP_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                                query.select query.where_eq query.comparison_order
                                query.logical_connectives query.order_by query.order_by_keys
                                query.qualified_column query.join_inner query.aggregates query.group_by
                                query.grouping_sets query.having query.union query.intersect query.except
                                query.is_null query.is_distinct_from query.where_pushdown
                                query.derived_pushdown query.derived_table expr.arithmetic expr.between
                                expr.comparison_value null.three_valued types.i32].freeze
CTE_WINDOW_PUSHDOWN_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                             query.select query.where_eq query.comparison_order
                             query.logical_connectives query.order_by query.order_by_keys
                             query.qualified_column query.join_inner query.join_left query.aggregates
                             query.group_by query.union query.is_null query.is_distinct_from
                             query.where_pushdown query.derived_pushdown query.on_pushdown
                             query.derived_table query.cte query.window query.window_aggregate
                             expr.arithmetic expr.between expr.comparison_value null.three_valued
                             types.i32].freeze
BODY_FOLD_REQ = %w[ddl.create_table ddl.primary_key ddl.view dml.insert dml.insert_multi_row query.select
                   query.where_eq query.comparison_order query.order_by query.point_lookup
                   query.or_in_point_lookup query.interval_set query.subquery_scalar query.subquery_in
                   query.subquery_quantified query.aggregates query.cte query.cte_nested query.subquery_correlated
                   query.derived_table query.lateral
                   query.cross_join expr.arithmetic types.i32].freeze
VALUES_SLOT_PARAMS_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert
                            dml.insert_multi_row maintenance.analyze harness.params query.select
                            query.where_eq query.order_by query.subquery_scalar query.aggregates
                            expr.arithmetic types.i32 types.i64].freeze
PK_POINT_DESCENT_REQ = %w[ddl.create_table ddl.primary_key ddl.composite_primary_key dml.insert
                          dml.insert_multi_row dml.update dml.delete query.select query.where_eq
                          query.comparison_order query.order_by query.limit query.logical_connectives
                          query.qualified_column query.point_lookup query.composite_pk_pushdown
                          query.or_in_point_lookup query.interval_set query.any_array_point_lookup
                          func.array_quantified types.array query.join_inner query.join_left
                          query.index_nested_loop query.subquery_scalar query.subquery_correlated
                          query.correlated_pushdown expr.in_list expr.arithmetic types.i32
                          null.three_valued dml.insert_select query.set_returning].freeze
VIEW_REQ = %w[ddl.view ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
              query.where_eq query.comparison_order query.logical_connectives query.order_by
              query.order_by_keys query.qualified_column query.join_inner query.aggregates
              query.group_by query.is_null query.is_distinct_from query.derived_table
              query.derived_pushdown query.table_alias expr.arithmetic expr.between
              expr.comparison_value null.three_valued types.i32].freeze
VIEW_WRITE_REQ = %w[ddl.view dml.view_write dml.view_on_conflict ddl.create_table ddl.primary_key
                    dml.insert dml.insert_multi_row dml.insert_column_list dml.insert_on_conflict
                    dml.update dml.delete dml.returning
                    query.select query.where_eq query.comparison_order query.logical_connectives
                    query.order_by query.is_null query.is_distinct_from expr.arithmetic expr.between
                    expr.comparison_value null.three_valued types.i32].freeze
CONSTANT_FOLDING_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                          query.where_eq query.comparison_order query.logical_connectives query.order_by
                          query.constant_folding harness.params expr.arithmetic expr.case expr.coalesce func.abs
                          expr.comparison_value null.three_valued types.i32 dml.update dml.returning
                          query.group_by query.aggregates query.order_by_keys query.order_by_expr types.text expr.like
                          types.date types.timestamp types.timestamptz types.interval cast.scalar_text].freeze

CONTRADICTION_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                       query.where_eq query.comparison_order query.logical_connectives query.order_by
                       query.aggregates query.qualified_column query.join_inner
                       query.where_contradiction expr.arithmetic expr.comparison_value
                       null.three_valued types.i32 types.text types.boolean].freeze

CONJUNCT_ORDER_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                        query.where_eq query.comparison_order query.logical_connectives
                        query.filter_conjunct_order query.order_by query.qualified_column
                        query.table_alias query.join_inner query.group_by query.having
                        query.derived_table query.derived_pushdown expr.arithmetic
                        expr.comparison_value error.division_by_zero null.three_valued
                        types.i32].freeze

DML_CONTRADICTION_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                           dml.update dml.delete dml.where_contradiction query.select
                           query.where_eq query.comparison_order query.logical_connectives
                           query.order_by query.where_contradiction expr.arithmetic
                           expr.comparison_value null.three_valued types.i32 types.text].freeze

# The default relation note describes the NoREC pair (an optimized form vs a non-optimizable
# rewrite). TLP overrides it with its own partition-reconstruction note (it is not an opt pair).
NOREC_NOTE = ["# An optimization-triggering query and a semantically-equivalent form that does not trigger it",
              "# must return identical rows on every core. Expected rows known by construction; no oracle."].freeze
TLP_NOTE = ["# Ternary-Logic Partitioning: WHERE p / WHERE NOT p / WHERE (p) IS NULL partition every row in",
            "# 3VL, so the three UNION ALL reconstruct the whole. Expected rows known by construction; no oracle."].freeze
ALGEBRA_NOTE = ["# Algebraic rewrite equivalence: logically-equivalent spellings of one predicate (commutativity,",
                "# double negation, De Morgan, IN / BETWEEN desugaring) must return identical rows under 3VL.",
                "# Expected rows known by construction (Kleene eval); no oracle."].freeze
SETOP_NOTE = ["# Kleene connective <-> set operation: WHERE p OR q == (WHERE p) UNION (WHERE q); WHERE p AND q ==",
              "# (WHERE p) INTERSECT (WHERE q), over a unique key. An independent oracle for the set-op dedup path.",
              "# Expected rows known by construction (Kleene eval); no oracle."].freeze
JOIN_COMM_NOTE = ["# Join-shape equivalence: INNER JOIN commutes (a JOIN b == b JOIN a) and equals the CROSS JOIN",
                  "# filtered by the same condition. Same projected pairs, different execution paths.",
                  "# Expected rows known by construction; no oracle."].freeze

RIGHT_LATERAL_NOTE = ["# Join-shape equivalence: a RIGHT/FULL join whose LATERAL item references only relations outside",
                      "# the join equals its parenthesized, swapped-LEFT, and nested-LATERAL forms. Expected rows known",
                      "# by construction; no oracle."].freeze
PAREN_LATERAL_NOTE = ["# Join-shape equivalence: a parenthesized join whose LATERAL item reaches the relation to its left",
                      "# equals the flat chain and the lateral-free join. Expected rows known by construction; no oracle."].freeze

def header(seed, requires, desc, note: NOREC_NOTE)
  ["# Metamorphic #{desc} — GENERATED by scripts/norec_gen.rb (seed #{seed}).",
   *note,
   "# requires: #{requires.join(', ')}",
   ""]
end

# Emit one `query` record. `exp` is the flat list of rendered value strings (row-major).
def q(out, coltypes, sql, exp)
  out << "query #{coltypes} nosort"
  out << sql
  out << "----"
  out.concat(exp)
  out << ""
end

def stmt(out, sql)
  out << "statement ok" << sql << ""
end

# Filler rows no predicate admits (cost.md §3 "index_fetch"): FILLER_ROWS rows keyed from FILLER_BASE
# up grow a generator's table past one B-tree leaf, so its PK paths run as multi-level descents that
# charge index_fetch — and must still win over the full scan. A descent into a one-leaf table charges
# none, so without filler a generator exercises only that cheaper case. Every predicate or whole-table
# read that could admit a filler row is clipped below FILLER_BASE. `select_list` is the filler row's
# SELECT list over the series column `g`.
FILLER_BASE = 1_000_000
FILLER_ROWS = 2500
def filler(out, table, select_list)
  stmt(out, "INSERT INTO #{table} SELECT #{select_list} FROM generate_series(1, #{FILLER_ROWS}) AS g")
end

# --- scenario: primary-key pushdown (point lookup + range) ------------------------------------
def gen_pushdown(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(-100..100)] }
  block = ->(pred) { rows.select { |id, v| pred.call(id, v) }.flat_map { |id, v| [id.to_s, v.to_s] } }

  present = ids.sample(2, random: rng)
  absent = ((1..40).to_a - ids).sample(random: rng)
  lo, hi = ids.sample(2, random: rng).sort

  out = header(seed, PUSHDOWN_REQ, "primary-key pushdown (point lookup + range)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v})" }.join(', ')}")
  filler(out, "t", "#{FILLER_BASE} + g, 0")

  pair = lambda do |title, opt, scan, exp|
    out << "# #{title}"
    out << "# pushdown (bare pk -> B-tree seek)"
    q(out, "II", "SELECT id, v FROM t WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (+0 defeats pushdown) — MUST match"
    q(out, "II", "SELECT id, v FROM t WHERE #{scan} ORDER BY id", exp)
  end

  present.each do |k|
    pair.call("point lookup id = #{k} (present)", "id = #{k}", "id + 0 = #{k}",
              block.call(->(id, _v) { id == k }))
  end
  pair.call("point lookup id = #{absent} (absent -> empty)", "id = #{absent}", "id + 0 = #{absent}",
            block.call(->(id, _v) { id == absent }))
  pair.call("range #{lo}..#{hi}", "id BETWEEN #{lo} AND #{hi}", "id + 0 BETWEEN #{lo} AND #{hi}",
            block.call(->(id, _v) { id >= lo && id <= hi }))
  pair.call("range 41..50 (empty)", "id BETWEEN 41 AND 50", "id + 0 BETWEEN 41 AND 50",
            block.call(->(id, _v) { id >= 41 && id <= 50 }))

  out.join("\n") + "\n"
end

# --- scenario: time keys (PK + secondary index) ------------------------------------------------
# Times render as PostgreSQL's time_out: HH:MM:SS, then the fraction with trailing zeros trimmed.
def render_time_micros(us)
  h, rem = us.divmod(3_600_000_000)
  m, rem = rem.divmod(60_000_000)
  sec, frac = rem.divmod(1_000_000)
  base = format("%02d:%02d:%02d", h, m, sec)
  frac.zero? ? base : "#{base}.#{format('%06d', frac).sub(/0+\z/, '')}"
end

def gen_time_key(seed)
  rng = Random.new(seed)
  hour = 3_600_000_000
  # Keys below 21:00 (filler occupies 22:00..22:00:02.5) plus, half the time, the 24:00:00 end of day.
  pick = -> { rng.rand(0..(21 * 3600 - 1)) * 1_000_000 + [0, 0, 500_000, 250_000, 123_456].sample(random: rng) }
  keys = Array.new(14) { pick.call }.uniq.first(12)
  keys << 24 * hour if rng.rand(2).zero?
  keys << 0 if rng.rand(2).zero?
  keys = keys.uniq.sort
  vals = keys.map { [pick.call, 24 * hour, 0].sample(random: rng) }
  rows = keys.zip(vals).each_with_index.map { |(k, v), i| [k, v, i + 1] }
  lit = ->(us) { "'#{render_time_micros(us)}'" }
  ival = ->(us) { "interval '#{render_time_micros(us)}'" }
  flat = ->(rs) { rs.flat_map { |k, v, n| [render_time_micros(k), render_time_micros(v), n.to_s] } }

  out = header(seed, TIME_KEY_REQ, "time key pushdown (PK + secondary index)")
  stmt(out, "CREATE TABLE t (k time PRIMARY KEY, v time, n i32)")
  stmt(out, "CREATE INDEX t_v ON t (v)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |k, v, n| "(#{lit.call(k)}, #{lit.call(v)}, #{n})" }.join(', ')}")
  stmt(out, "INSERT INTO t SELECT time '22:00' + g * interval '1 millisecond', " \
            "time '22:00' + g * interval '1 millisecond', 0 FROM generate_series(1, #{FILLER_ROWS}) AS g")

  pair = lambda do |title, col, opt_pred, scan_pred, selected, order: col|
    exp = flat.call(selected.sort_by { |k, v, n| col == "k" ? [k] : [v, k, n] })
    out << "# #{title}"
    out << "# bounded (bare #{col})"
    q(out, "TTI", "SELECT k, v, n FROM t WHERE #{opt_pred} ORDER BY #{order == 'k' ? 'k' : 'v, k'}", exp)
    out << "# full scan (an interval expression defeats the bound) — MUST match"
    q(out, "TTI", "SELECT k, v, n FROM t WHERE #{scan_pred} ORDER BY #{order == 'k' ? 'k' : 'v, k'}", exp)
  end
  span = ->(c) { "#{c} - time '00:00'" }

  [keys.sample(random: rng), keys.max, pick.call].each do |x|
    pair.call("PK point k = #{render_time_micros(x)}", "k", "k = #{lit.call(x)}",
              "#{span.call('k')} = #{ival.call(x)}", rows.select { |k, _, _| k == x })
  end
  lo, hi = [pick.call, pick.call].sort
  pair.call("PK range", "k", "k BETWEEN #{lit.call(lo)} AND #{lit.call(hi)}",
            "#{span.call('k')} BETWEEN #{ival.call(lo)} AND #{ival.call(hi)}",
            rows.select { |k, _, _| k.between?(lo, hi) })
  pair.call("PK open range", "k", "k > #{lit.call(hi)} AND k < '21:00'",
            "#{span.call('k')} > #{ival.call(hi)} AND #{span.call('k')} < interval '21:00'",
            rows.select { |k, _, _| k > hi && k < 21 * hour })
  pair.call("PK range reaching 24:00:00", "k", "k >= '23:00'", "#{span.call('k')} >= interval '23:00'",
            rows.select { |k, _, _| k >= 23 * hour })
  set = keys.sample(3, random: rng) + [pick.call]
  pair.call("PK IN list", "k", "k IN (#{set.map { |x| lit.call(x) }.join(', ')})",
            "#{span.call('k')} IN (#{set.map { |x| ival.call(x) }.join(', ')})",
            rows.select { |k, _, _| set.include?(k) })
  x = vals.sample(random: rng)
  pair.call("index point v = #{render_time_micros(x)}", "v", "v = #{lit.call(x)}",
            "#{span.call('v')} = #{ival.call(x)}", rows.select { |_, v, _| v == x })
  lo, hi = [pick.call, pick.call].sort
  pair.call("index range", "v", "v BETWEEN #{lit.call(lo)} AND #{lit.call(hi)}",
            "#{span.call('v')} BETWEEN #{ival.call(lo)} AND #{ival.call(hi)}",
            rows.select { |_, v, _| v.between?(lo, hi) })
  pair.call("index end of day v = '24:00'", "v", "v = '24:00'",
            "#{span.call('v')} = interval '24:00'", rows.select { |_, v, _| v == 24 * hour })

  # ORDER BY v LIMIT walks the secondary index; the + interval '0' spelling sorts (both v, k order).
  lim = rng.rand(2..5)
  top = rows.sort_by { |k, v, _| [v, k] }.first(lim)
  out << "# ordered-index LIMIT walk vs. sort over an expression — MUST match"
  q(out, "TTI", "SELECT k, v, n FROM t ORDER BY v, k LIMIT #{lim}", flat.call(top))
  q(out, "TTI", "SELECT k, v, n FROM t ORDER BY #{span.call('v')}, k LIMIT #{lim}", flat.call(top))

  out.join("\n") + "\n"
end

# --- scenario: composite-primary-key tuple bounds ---------------------------------------------
def gen_composite_pk(seed)
  rng = Random.new(seed)
  rows = (1..4).flat_map do |b|
    (1..3).map { |a| [a, b, rng.rand(-100..100)] }
  end
  b = rng.rand(1..4)
  point_a = rng.rand(1..3)
  lo = rng.rand(1..3)
  flat = ->(rs) { rs.sort_by { |a, key_b, _v| [key_b, a] }.flat_map { |a, key_b, v| [a.to_s, key_b.to_s, v.to_s] } }

  out = header(seed, COMPOSITE_PK_REQ, "composite-primary-key tuple bounds")
  values = rows.map { |a, key_b, v| "(#{a}, #{key_b}, #{v})" }.join(', ')
  stmt(out, "CREATE TABLE t (a i32, b i32, v i32, PRIMARY KEY (b, a))")
  stmt(out, "INSERT INTO t VALUES #{values}")
  filler(out, "t", "1, #{FILLER_BASE} + g, 0")

  pairs = [
    ["complete tuple", "b = #{b} AND a = #{point_a}", "b + 0 = #{b} AND a + 0 = #{point_a}",
     rows.select { |a, key_b, _v| key_b == b && a == point_a }],
    ["leading prefix", "b = #{b}", "b + 0 = #{b}", rows.select { |_a, key_b, _v| key_b == b }],
    ["prefix plus range", "b = #{b} AND a >= #{lo}", "b + 0 = #{b} AND a + 0 >= #{lo}",
     rows.select { |a, key_b, _v| key_b == b && a >= lo }]
  ]
  pairs.each do |title, opt, scan, selected|
    out << "# #{title}: tuple bound"
    q(out, "III", "SELECT a, b, v FROM t WHERE #{opt} ORDER BY b, a", flat.call(selected))
    out << "# equivalent full scan (+0 defeats tuple matching)"
    q(out, "III", "SELECT a, b, v FROM t WHERE #{scan} ORDER BY b, a", flat.call(selected))
  end

  stmt(out, "CREATE TABLE t_scan (a i32, b i32, v i32, PRIMARY KEY (b, a))")
  stmt(out, "INSERT INTO t_scan VALUES #{values}")
  filler(out, "t_scan", "1, #{FILLER_BASE} + g, 0")
  stmt(out, "UPDATE t SET v = v + 1000 WHERE b = #{b} AND a >= #{lo}")
  stmt(out, "UPDATE t_scan SET v = v + 1000 WHERE b + 0 = #{b} AND a + 0 >= #{lo}")
  updated = rows.map { |a, key_b, v| [a, key_b, key_b == b && a >= lo ? v + 1000 : v] }
  out << "# bounded and full-scan mutation end states"
  q(out, "III", "SELECT a, b, v FROM t WHERE b < #{FILLER_BASE} ORDER BY b, a", flat.call(updated))
  q(out, "III", "SELECT a, b, v FROM t_scan WHERE b < #{FILLER_BASE} ORDER BY b, a", flat.call(updated))

  out.join("\n") + "\n"
end

# --- scenario: LIMIT short-circuit (windows reconstruct the ordered whole) ---------------------
def gen_limit(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(10, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, v| [id.to_s, v.to_s] } }
  n = rows.size
  a = rng.rand(2..n - 2)

  out = header(seed, LIMIT_REQ, "LIMIT short-circuit (windows reconstruct the ordered whole)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v})" }.join(', ')}")

  # Each window of `ORDER BY id` (a total order) must match its by-construction slice: LIMIT a
  # short-circuits the scan; OFFSET a / the full query scan further. Boundaries (0, n, >n) stress
  # the short-circuit's stop condition. `LIMIT a` ++ `OFFSET a` reconstructs the full result.
  windows = [
    ["LIMIT #{a}", rows[0, a]],
    ["LIMIT #{a} OFFSET #{a}", rows[a, a] || []],
    ["OFFSET #{a}", rows[a..] || []],
    ["LIMIT 0", []],
    ["LIMIT #{n}", rows],
    ["LIMIT #{n + 3}", rows],
    ["OFFSET #{n}", []],
    ["", rows],
  ]
  windows.each do |clause, exp|
    out << "# ORDER BY id #{clause.empty? ? '(full reference)' : clause}"
    q(out, "II", "SELECT id, v FROM t ORDER BY id #{clause}".strip, flat.call(exp))
  end

  # DESC over the full (unique) pk `id` is a REVERSE scan (cost.md §3 "reverse scan"): the same
  # windows over the reversed total order must match the reversed by-construction slices, so the
  # reverse short-circuit (LIMIT) reconstructs the same whole the forward scan does.
  rev = rows.reverse
  desc_windows = [
    ["LIMIT #{a}", rev[0, a]],
    ["LIMIT #{a} OFFSET #{a}", rev[a, a] || []],
    ["OFFSET #{a}", rev[a..] || []],
    ["LIMIT #{n}", rev],
    ["", rev],
  ]
  desc_windows.each do |clause, exp|
    out << "# ORDER BY id DESC #{clause.empty? ? '(full reverse reference)' : clause}"
    q(out, "II", "SELECT id, v FROM t ORDER BY id DESC #{clause}".strip, flat.call(exp))
  end

  out.join("\n") + "\n"
end

# --- scenario: JOIN base-table pk pushdown ----------------------------------------------------
def gen_join(seed)
  rng = Random.new(seed)
  # a's key domain (1..6) is WIDER than b's (1..4), so some a-rows have NO match — that is what
  # makes the LEFT-JOIN NULL-extension path reachable (and worth pushing a predicate through).
  a = (1..20).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..6)] }   # (id, join key)
  b = (101..120).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..4)] }

  inner = a.flat_map { |aid, ak| b.select { |_, bk| bk == ak }.map { |bid, _| [aid, bid] } }
  left = a.flat_map do |aid, ak|
    m = b.select { |_, bk| bk == ak }
    m.empty? ? [[aid, nil]] : m.map { |bid, _| [aid, bid] }
  end
  # ORDER BY a.id, b.id with NULLs LAST (the PostgreSQL model, CLAUDE.md §8).
  ord = ->(rs) { rs.sort_by { |aid, bid| [aid, bid.nil? ? 1 : 0, bid || 0] } }
  flat = ->(rs) { ord.call(rs).flat_map { |aid, bid| [aid.to_s, bid.nil? ? "NULL" : bid.to_s] } }

  ka = inner.map(&:first).uniq.sample(random: rng) || a.first.first          # an a.id WITH matches
  ka_null = (a.map(&:first) - inner.map(&:first)).sample(random: rng) || ka  # an a.id with NO match
  jb = inner.map(&:last).uniq.sample(random: rng) || b.first.first

  out = header(seed, JOIN_REQ, "JOIN base-table pk pushdown (bound a relation by its own WHERE)")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |id, k| "(#{id}, #{k})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |id, k| "(#{id}, #{k})" }.join(', ')}")

  jpair = lambda do |title, join, opt, scan, exp|
    out << "# #{title}"
    out << "# pushdown (bare pk bounds this relation's scan)"
    q(out, "II", "SELECT a.id, b.id FROM a #{join} b ON a.k = b.k WHERE #{opt} ORDER BY a.id, b.id", flat.call(exp))
    out << "# full scan (+0 defeats pushdown) — MUST match"
    q(out, "II", "SELECT a.id, b.id FROM a #{join} b ON a.k = b.k WHERE #{scan} ORDER BY a.id, b.id", flat.call(exp))
  end

  jpair.call("INNER, bound a by a.id = #{ka}", "JOIN", "a.id = #{ka}", "a.id + 0 = #{ka}",
             inner.select { |aid, _| aid == ka })
  jpair.call("LEFT, bound the preserved side by a.id = #{ka_null} (NULL-extension survives pushdown)",
             "LEFT JOIN", "a.id = #{ka_null}", "a.id + 0 = #{ka_null}", left.select { |aid, _| aid == ka_null })
  jpair.call("INNER, bound b by b.id = #{jb}", "JOIN", "b.id = #{jb}", "b.id + 0 = #{jb}",
             inner.select { |_, bid| bid == jb })

  out.join("\n") + "\n"
end

# --- scenario: correlated-subquery pk pushdown ------------------------------------------------
def gen_correlated(seed)
  rng = Random.new(seed)
  inr = (1..15).to_a.sample(5, random: rng).sort.map { |id| [id, rng.rand(-20..20)] }
  inr_by_id = inr.to_h
  absent_pool = (1..30).to_a - inr.map(&:first)
  o_ids = (1..7).to_a
  # Outer keys: a mix of present (matches an inner pk), absent (no match), and a NULL (3VL —
  # `inr.id = NULL` is never true, so EXISTS is false and the scalar subquery yields NULL).
  o = o_ids.each_with_index.map do |oid, i|
    k = if i == o_ids.size - 1 then nil
        elsif rng.rand < 0.6 then inr.map(&:first).sample(random: rng)
        else absent_pool.sample(random: rng)
        end
    [oid, k]
  end

  matched = ->(ok) { ok && inr_by_id.key?(ok) ? inr_by_id[ok] : nil }
  exists_flat = o.select { |_oid, ok| ok && inr_by_id.key?(ok) }.map(&:first).sort.map(&:to_s)
  scalar_flat = o.sort_by(&:first).flat_map do |oid, ok|
    v = matched.call(ok)
    [oid.to_s, v.nil? ? "NULL" : v.to_s]
  end

  out = header(seed, CORRELATED_REQ + %w[query.logical_connectives resource.cost_limit ddl.secondary_index
                                       query.aggregates types.i64 types.bytea types.text types.array
                                       cast.explicit expr.case query.table_alias types.boolean
                                       query.join_inner query.index_nested_loop query.limit query.offset maintenance.analyze],
               "correlated-subquery pk pushdown and existence joins")
  stmt(out, "CREATE TABLE o (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE inr (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO o VALUES #{o.map { |oid, k| "(#{oid}, #{k.nil? ? 'NULL' : k})" }.join(', ')}")
  stmt(out, "INSERT INTO inr VALUES #{inr.map { |id, v| "(#{id}, #{v})" }.join(', ')}")
  filler(out, "inr", "#{FILLER_BASE} + g, 0")

  cpair = lambda do |title, coltypes, opt_sql, scan_sql, exp|
    out << "# #{title}"
    out << "# pushdown (inner pk = outer col -> per-outer-row seek)"
    q(out, coltypes, opt_sql, exp)
    out << "# full inner scan per outer row (+0 defeats pushdown) — MUST match"
    q(out, coltypes, scan_sql, exp)
  end

  cpair.call("EXISTS", "I",
             "SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM inr WHERE inr.id = o.k) ORDER BY o.id",
             "SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM inr WHERE inr.id + 0 = o.k) ORDER BY o.id",
             exists_flat)
  cpair.call("scalar subquery", "II",
             "SELECT o.id, (SELECT inr.v FROM inr WHERE inr.id = o.k) FROM o ORDER BY o.id",
             "SELECT o.id, (SELECT inr.v FROM inr WHERE inr.id + 0 = o.k) FROM o ORDER BY o.id",
             scalar_flat)
  computed = o.flat_map do |oid, ok|
    v = matched.call(ok)
    [oid.to_s, v.nil? ? "NULL" : (v + ok).to_s]
  end
  cpair.call("computed scalar projection", "II",
             "SELECT o.id, (SELECT inr.v + inr.id FROM inr WHERE inr.id = o.k) FROM o ORDER BY o.id",
             "SELECT o.id, (SELECT inr.v + inr.id FROM inr WHERE inr.id + 0 = o.k) FROM o ORDER BY o.id",
             computed)
  cpair.call("IN", "I",
             "SELECT o.id FROM o WHERE o.k IN (SELECT inr.id FROM inr WHERE inr.id = o.k) ORDER BY o.id",
             "SELECT o.id FROM o WHERE o.k IN (SELECT inr.id FROM inr WHERE inr.id + 0 = o.k) ORDER BY o.id",
             exists_flat)

  # Widen the driver and use a non-unique inner key. The reference adds
  # one on both sides, keeping the original correlated plan. Enumerate
  # independently so even a bug shared by the two plans is observable.
  parents = (8..48).map { |id| [id, rng.rand(1..15)] }
  stmt(out, "INSERT INTO o VALUES #{parents.map { |id, k| "(#{id}, #{k})" }.join(', ')}")
  children = (1..60).map { |id| [id, id % 9 == 0 ? nil : rng.rand(1..12), rng.rand(0..3)] }
  stmt(out, "CREATE TABLE child (id i32 PRIMARY KEY, k i32, flag i32)")
  tuples = children.map { |id, k, flag| "(#{id}, #{k || 'NULL'}, #{flag})" }
  stmt(out, "INSERT INTO child VALUES #{tuples.join(', ')}")
  keys = children.filter_map { |_, k, flag| k if flag > 1 }
  ["EXISTS", "NOT EXISTS"].each do |predicate|
    expected = (o + parents).filter_map { |id, k| id.to_s if keys.include?(k) == (predicate == "EXISTS") }
    ["child.k = o.k", "child.k + 1 = o.k + 1"].each do |match|
      out << "# max_cost: 30000"
      q(out, "I", "SELECT o.id FROM o WHERE #{predicate} (SELECT 1 FROM child WHERE child.flag > 1 AND #{match}) ORDER BY o.id",
        expected)
    end
  end

  # Exact byte keys and arrays with NULL elements. A NULL byte string
  # cannot match, even when the two array elements compare equal. Hide
  # both correlations behind CASE for the scalar reference.
  stmt(out, "CREATE TABLE probes (id i32 PRIMARY KEY, b bytea, a i32[])")
  stmt(out, "CREATE TABLE matches (id i32 PRIMARY KEY, b bytea, a i32[])")
  stmt(out, "INSERT INTO probes SELECT id,k::text::bytea,ARRAY[k,NULL] FROM o")
  stmt(out, "INSERT INTO matches SELECT id,k::text::bytea,ARRAY[k,NULL] FROM child WHERE flag > 1")
  ["EXISTS", "NOT EXISTS"].each do |predicate|
    expected = (o + parents).filter_map { |id, k| id.to_s if keys.include?(k) == (predicate == "EXISTS") }
    ["m.b=p.b AND p.a=m.a",
     "CASE WHEN m.id>0 THEN m.b=p.b AND p.a=m.a ELSE false END"].each do |condition|
      q(out, "I", "SELECT p.id FROM probes p WHERE #{predicate} (SELECT 1 FROM matches m WHERE #{condition}) ORDER BY p.id",
        expected)
    end
  end

  # Correlated prefix probes. Some child keys have many candidates but
  # only a later one has a qualifying target. Adding one to both sides
  # disables the lookup, and LIMIT keeps the two controls out of hash plans.
  stmt(out, "INSERT INTO child SELECT 1000+g, 1000+g, 0 FROM generate_series(1,256) AS g")
  stmt(out, "CREATE INDEX child_k ON child (k)")
  any_keys = children.filter_map { |_, k, _| k }
  joined = children.filter_map { |id, k, _| k if inr_by_id[id]&.positive? }
  # Repeated keys give the same count but the anti-probe uses the outer
  # ID independently. NULL and absent keys must each produce a zero count.
  counts = any_keys.tally
  empty = (o + parents).filter_map { |id, k| id.to_s unless counts.key?(k) }
  busy = (o + parents).filter_map { |id, k| id.to_s if counts.fetch(k, 0) > 2 && !counts.key?(id) }
  ["", " + 1"].each do |wrap|
    total = "(SELECT count(*) FROM child WHERE child.k#{wrap} = o.k#{wrap})"
    veto = "NOT EXISTS (SELECT 1 FROM child WHERE child.k#{wrap} = o.id#{wrap})"
    q(out, "I", "SELECT o.id FROM o WHERE #{total} = 0 ORDER BY o.id", empty)
    q(out, "I", "SELECT o.id FROM o WHERE #{total} > 2 AND #{veto} ORDER BY o.id LIMIT 48", busy)
  end
  [["child", "", any_keys], ["child JOIN inr ON child.id = inr.id", " AND inr.v > 0", joined]].each do |src, test, hits|
    ["EXISTS", "NOT EXISTS"].each do |predicate|
      expected = (o + parents).filter_map { |id, k| id.to_s if hits.include?(k) == (predicate == "EXISTS") }
      ["child.k = o.k", "child.k + 1 = o.k + 1"].each do |match|
        q(out, "I", "SELECT o.id FROM o WHERE #{predicate} (SELECT 1 FROM #{src} WHERE #{match}#{test}) ORDER BY o.id LIMIT 30",
          expected.first(30))
      end
    end
  end

  # Move the first qualifying child from the second to the final
  # position in every prefix. Statistics can change the strategy.
  # Both placements have exactly the same set of qualifying keys.
  width = rng.rand(10..16)
  count = width * 64
  stmt(out, "CREATE TABLE fan (k i32, pos i32)")
  stmt(out, "INSERT INTO fan SELECT (g-1)%#{width}+1,g FROM generate_series(1,#{count}) AS g")
  stmt(out, "CREATE INDEX fan_k ON fan (k)")
  stmt(out, "ANALYZE fan")
  ["EXISTS", "NOT EXISTS"].each do |predicate|
    expected = (o + parents).filter_map { |id, k| id.to_s if (1..width).cover?(k) == (predicate == "EXISTS") }
    [[width, "fan.k = o.k"], [count - width, "fan.k = o.k"], [width, "fan.k + 1 = o.k + 1"]].each do |cut, key|
      q(out, "I", "SELECT o.id FROM o WHERE #{predicate} (SELECT 1 FROM fan WHERE #{key} AND fan.pos > #{cut}) ORDER BY o.id",
        expected)
    end
  end

  # A complete list of probe keys predicts the positions of matches
  # and misses. Break the index equality and check the same page against
  # both the correlated scan and an independent enumeration of outer IDs.
  stmt(out, "ANALYZE o")
  stmt(out, "CREATE TABLE positions (pid i32)")
  stmt(out, "INSERT INTO positions SELECT 2*((g-1)%64)+1 FROM generate_series(1,1024) AS g")
  stmt(out, "CREATE INDEX positions_pid ON positions (pid)")
  stmt(out, "ANALYZE positions")
  offset = rng.rand(1..22)
  [["EXISTS", "DESC"], ["NOT EXISTS", "ASC"]].each do |predicate, direction|
    ids = (1..48).select { |id| id.odd? == (predicate == "EXISTS") }
    ids.reverse! if direction == "DESC"
    ["positions.pid = o.id", "positions.pid + 1 = o.id + 1"].each do |key|
      q(out, "I", "SELECT o.id FROM o WHERE #{predicate} (SELECT 1 FROM positions WHERE #{key}) " \
                  "ORDER BY o.id #{direction} LIMIT 5 OFFSET #{offset}", ids.drop(offset).first(5).map(&:to_s))
    end
  end

  out.join("\n") + "\n"
end

# --- scenario: index-nested-loop join -----------------------------------------------------------
# The join analog of `correlated`: a join INNER relation whose pk equals a SIBLING column of an
# earlier relation (`inr.id = o.k`, in the ON or the WHERE) bounds the inner scan to a per-outer-row
# seek (cost.md §3 "JOIN", query.index_nested_loop); `inr.id + 0 + 0 = o.k` stays a BinaryOp,
# so the bare-column detector does NOT push it and the inner full-scans per outer row. Both forms must
# return identical rows — for INNER and for a LEFT join (whose NULL-extension survives the per-outer
# bound: an empty bound NULL-extends that outer row exactly as a full scan with no match would).
def gen_index_nested_loop(seed)
  rng = Random.new(seed)
  inr = (1..15).to_a.sample(5, random: rng).sort.map { |id| [id, rng.rand(-20..20)] }
  inr_by_id = inr.to_h
  absent_pool = (1..30).to_a - inr.map(&:first)
  o_ids = (1..7).to_a
  # Outer keys: present (matches an inner pk), absent (no match), and a NULL (3VL — inr.id = NULL is
  # never true, so the pair does not match and a LEFT join NULL-extends that outer row).
  o = o_ids.each_with_index.map do |oid, i|
    k = if i == o_ids.size - 1 then nil
        elsif rng.rand < 0.6 then inr.map(&:first).sample(random: rng)
        else absent_pool.sample(random: rng)
        end
    [oid, k]
  end

  # inr.id is the PRIMARY KEY, so `inr.id = o.k` matches AT MOST one inner row per outer row — hence
  # each o.id yields exactly 0/1 output rows (INNER) or exactly 1 (LEFT), so ORDER BY o.id is a total
  # order.
  inner = o.sort_by(&:first).flat_map { |oid, ok| ok && inr_by_id.key?(ok) ? [[oid, inr_by_id[ok]]] : [] }
  left  = o.sort_by(&:first).map { |oid, ok| [oid, ok && inr_by_id.key?(ok) ? inr_by_id[ok] : nil] }
  flat = ->(rs) { rs.flat_map { |oid, v| [oid.to_s, v.nil? ? "NULL" : v.to_s] } }

  out = header(seed, INL_REQ, "index-nested-loop join (bound the inner scan by an earlier relation's column)")
  stmt(out, "CREATE TABLE o (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE inr (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO o VALUES #{o.map { |oid, k| "(#{oid}, #{k.nil? ? 'NULL' : k})" }.join(', ')}")
  stmt(out, "INSERT INTO inr VALUES #{inr.map { |id, v| "(#{id}, #{v})" }.join(', ')}")
  filler(out, "inr", "#{FILLER_BASE} + g, 0")

  ipair = lambda do |title, opt_sql, scan_sql, exp|
    out << "# #{title}"
    out << "# index-nested-loop (inner pk = sibling col -> per-outer-row seek)"
    q(out, "II", opt_sql, flat.call(exp))
    out << "# full inner scan per outer row (a wrapped key defeats the bare-column bound) — MUST match"
    q(out, "II", scan_sql, flat.call(exp))
  end

  ipair.call("INNER, bound inr by the ON `inr.id = o.k`",
             "SELECT o.id, inr.v FROM o JOIN inr ON inr.id = o.k ORDER BY o.id",
             "SELECT o.id, inr.v FROM o JOIN inr ON (inr.id + 0) + 0 = o.k ORDER BY o.id", inner)
  ipair.call("LEFT, bound the nullable inr by the ON (NULL-extension survives the per-outer bound)",
             "SELECT o.id, inr.v FROM o LEFT JOIN inr ON inr.id = o.k ORDER BY o.id",
             "SELECT o.id, inr.v FROM o LEFT JOIN inr ON (inr.id + 0) + 0 = o.k ORDER BY o.id", left)
  ipair.call("INNER, bound inr by the WHERE (ON true)",
             "SELECT o.id, inr.v FROM o JOIN inr ON true WHERE inr.id = o.k ORDER BY o.id",
             "SELECT o.id, inr.v FROM o JOIN inr ON true WHERE inr.id + 0 = o.k ORDER BY o.id", inner)

  # A sibling array column is an inner interval set's point source, and a sibling column a tuple-set
  # member's point (cost.md §3 "JOIN"); `+ 0` on the inner key full-scans per outer row.
  lists = o_ids.map do |oid|
    arr = Array.new(rng.rand(0..3)) { rng.rand < 0.2 ? nil : (inr.map(&:first) + absent_pool).sample(random: rng) }
    [oid, oid == o_ids.last ? nil : arr]
  end
  lit = ->(arr) { arr.nil? ? 'NULL' : "'{#{arr.map { |x| x.nil? ? 'NULL' : x }.join(',')}}'" }
  stmt(out, "CREATE TABLE ol (id i32 PRIMARY KEY, ks i32[])")
  stmt(out, "INSERT INTO ol VALUES #{lists.map { |oid, arr| "(#{oid}, #{lit.call(arr)})" }.join(', ')}")
  arr_rows = lists.flat_map do |oid, arr|
    (arr || []).compact.uniq.sort.select { |k| inr_by_id.key?(k) }.map { |k| [oid, k, inr_by_id[k]] }
  end
  aflat = arr_rows.flat_map { |oid, k, v| [oid.to_s, k.to_s, v.to_s] }
  out << "# INNER, bound inr by a sibling array `inr.id = ANY(ol.ks)`"
  q(out, "III", "SELECT ol.id, inr.id, inr.v FROM ol JOIN inr ON inr.id = ANY(ol.ks) ORDER BY ol.id, inr.id", aflat)
  q(out, "III", "SELECT ol.id, inr.id, inr.v FROM ol JOIN inr ON inr.id + 0 = ANY(ol.ks) ORDER BY ol.id, inr.id", aflat)

  stmt(out, "CREATE TABLE ct (t i32, id i32, v i32, PRIMARY KEY (t, id))")
  ct = (1..15).to_a.sample(6, random: rng).flat_map { |t| (1..6).map { |id| [t, id, rng.rand(-20..20)] } }
  stmt(out, "INSERT INTO ct VALUES #{ct.map { |t, id, v| "(#{t}, #{id}, #{v})" }.join(', ')}")
  filler(out, "ct", "#{FILLER_BASE} + g, 1, 0")
  picks = (1..6).to_a.sample(2, random: rng).sort
  ct_rows = o.sort_by(&:first).flat_map do |oid, ok|
    ct.select { |t, id, _v| ok && t == ok && picks.include?(id) }.sort_by { |_t, id, _v| id }.map { |_t, id, v| [oid, id, v] }
  end
  cflat = ct_rows.flat_map { |oid, id, v| [oid.to_s, id.to_s, v.to_s] }
  out << "# INNER, a tuple set whose leading member is the sibling `ct.t = o.k`"
  q(out, "III", "SELECT o.id, ct.id, ct.v FROM o JOIN ct ON ct.t = o.k AND ct.id IN (#{picks.join(', ')}) ORDER BY o.id, ct.id", cflat)
  q(out, "III", "SELECT o.id, ct.id, ct.v FROM o JOIN ct ON (ct.t + 0) + 0 = o.k AND ct.id + 0 IN (#{picks.join(', ')}) ORDER BY o.id, ct.id", cflat)

  # Estimator §10.1. The analyzed outer key domain exceeds the inner population.
  # The eight probes include NULLs, misses, a repeated key with multiple hits,
  # and keys whose only hits fail the pushed ON filter.
  probes = [nil, nil, 1, 1, 2, 3, 4, 5].shuffle(random: rng)
  hits = [[1, 1], [1, 0], [1, 1], [2, 0], [3, nil], [nil, 1]].shuffle(random: rng)
  stmt(out, "CREATE TABLE p (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE c (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE INDEX c_k ON c (k)")
  stmt(out, "INSERT INTO p VALUES #{probes.map.with_index { |k, i| "(#{i + 1}, #{k || 'NULL'})" }.join(', ')}")
  stmt(out, "INSERT INTO c VALUES #{hits.map.with_index { |(k, v), i| "(#{i + 1}, #{k || 'NULL'}, #{v || 'NULL'})" }.join(', ')}")
  stmt(out, "INSERT INTO p SELECT g, g FROM generate_series(9, 520) AS g")
  stmt(out, "INSERT INTO p SELECT g, NULL FROM generate_series(521, 700) AS g")
  stmt(out, "INSERT INTO c SELECT g, g, g % 2 FROM generate_series(9, 264) AS g")
  stmt(out, "ANALYZE p")
  stmt(out, "ANALYZE c")
  %w[INNER LEFT].each do |kind|
    rows = probes.each_with_index.flat_map do |key, i|
      matches = hits.each_index.select { |j| key && hits[j] == [key, 1] }
      next [[i + 1, nil]] if kind == "LEFT" && matches.empty?
      matches.map { |j| [i + 1, j + 1] }
    end
    out << "# #{kind}: sparse analyzed secondary probes vs wrapped key and filter"
    ["", " + 0 + 0"].each do |wrap|
      sql = "SELECT p.id, c.id FROM p #{kind} JOIN c ON c.k#{wrap} = p.k AND c.v#{wrap} = 1 " \
            "WHERE p.id <= 8 ORDER BY p.id, c.id"
      q(out, "II", sql, flat.call(rows))
    end
    next unless kind == "INNER"
    # Two possible siblings for the same WHERE probe. Access inventory
    # must track which ones are available as the search changes order.
    ["", " + 0 + 0"].each do |wrap|
      sql = "SELECT p.id, c.id FROM p JOIN p d ON d.id=p.id JOIN c ON true " \
            "WHERE p.id <= 8 AND c.k#{wrap}=p.k AND c.k#{wrap}=d.k AND c.v=1 ORDER BY p.id, c.id"
      q(out, "II", sql, flat.call(rows))
    end
  end

  out.join("\n") + "\n"
end

# --- scenario: secondary-index equality bound ---------------------------------------------------
INDEX_EXPR_REQ = (INDEX_REQ + %w[ddl.index_expr query.index_expr]).freeze

# --- scenario: EXPRESSION-index equality bound (expr index fetch vs full scan) ------------------
# A secondary index on an EXPRESSION `(v + 1)` accelerates `WHERE v + 1 = K` (the planner matches the
# WHERE operand structurally against the key expression — spec/design/indexes.md §5, query.index_expr);
# the semantically-identical `(v + 1) + 0 = K` adds an extra `+ 0`, so it no longer structurally
# matches the index expression and full-scans. Both MUST return identical rows — the metamorphic
# relation the expression-index optimization must keep passing. NULL v never matches (3VL through the
# expression). Mirrors gen_index, with an expression key in place of the bare column.
def gen_index_expr(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map { |id| [id, id == null_id ? nil : rng.rand(0..4), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, _v, w| [id.to_s, w.to_s] } }
  # rows whose v + 1 == k (i.e. v == k - 1); a NULL v never matches.
  with_expr = ->(k) { rows.select { |_id, v, _w| !v.nil? && v + 1 == k } }

  present_v = rows.map { |_id, v, _w| v }.compact.sample(random: rng) || 0
  present = present_v + 1
  absent = 99 # v + 1 is at most 5, so 99 is always absent (empty result)

  out = header(seed, INDEX_EXPR_REQ, "expression-index equality bound (expr index fetch vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_expr_idx ON t ((v + 1))")

  epair = lambda do |title, k, exp|
    out << "# #{title}"
    out << "# expression-index bound (v + 1 matches the key expression -> index fetch)"
    q(out, "II", "SELECT id, w FROM t WHERE v + 1 = #{k} ORDER BY id", exp)
    out << "# full scan ((v + 1) + 0 no longer matches the key expression) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE (v + 1) + 0 = #{k} ORDER BY id", exp)
  end

  epair.call("v + 1 = #{present} (present)", present, flat.call(with_expr.call(present)))
  epair.call("v + 1 = #{absent} (absent -> empty)", absent, flat.call(with_expr.call(absent)))

  # Maintenance: an UPDATE moves rows across the expression equality, a DELETE removes one — the
  # expression-index fetch and the full scan must keep agreeing (indexes.md §4).
  moved = rows.reject { |_id, v, _w| v.nil? }.sample(2, random: rng).map(&:first).sort
  rows = rows.map { |id, v, w| moved.include?(id) ? [id, present_v, w] : [id, v, w] }
  stmt(out, "UPDATE t SET v = #{present_v} WHERE id = #{moved[0]} OR id = #{moved[1]}")
  epair.call("v + 1 = #{present} after UPDATE moved ids #{moved.join(', ')} in", present,
             flat.call(with_expr.call(present)))

  victim = with_expr.call(present).first.first
  rows = rows.reject { |id, _v, _w| id == victim }
  stmt(out, "DELETE FROM t WHERE id = #{victim}")
  epair.call("v + 1 = #{present} after DELETE removed id #{victim}", present,
             flat.call(with_expr.call(present)))

  out.join("\n") + "\n"
end

# --- scenario: virtual generated columns (expansion vs the written-out expression) ---------------
# A reference to a virtual generated column resolves to its expression over the same row
# (spec/design/generated-columns.md §5): an expression index on `(v * 3)` serves `WHERE b = K`, a
# filter on `c` is pushed and ordered as its expansion, a LEFT JOIN's NULL-extended side reads NULL
# (a null-propagating `b`, a `c` guarded by the NOT NULL id), and GROUP BY b groups by the
# expansion. Each is paired with the written-out expression defeated by `+ 0` (no index match) and an
# explicit NULL-extension CASE; both MUST return the rows computed by construction.
VIRTUAL_REQ = (INDEX_EXPR_REQ + %w[ddl.generated_column_virtual query.join_left query.group_by
                                   query.table_alias query.table_column_alias
                                   expr.coalesce]).uniq.freeze

def gen_virtual_column(seed)
  rng = Random.new(seed)
  ids = (1..30).to_a.sample(12, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(0..9).zero? ? nil : rng.rand(0..5), rng.rand(-20..20)] }
  b_of = ->(v) { v.nil? ? nil : v * 3 }
  c_of = ->(v, w) { (v.nil? ? 7 : v) + w }
  s = ->(x) { x.nil? ? "NULL" : x.to_s }

  out = header(seed, VIRTUAL_REQ, "virtual generated columns (expansion vs written-out expression)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32, " \
            "b i32 GENERATED ALWAYS AS (v * 3), c i32 GENERATED ALWAYS AS (coalesce(v, 7) + w) VIRTUAL)")
  stmt(out, "INSERT INTO t (id, v, w) VALUES " \
            "#{rows.map { |id, v, w| "(#{id}, #{s.call(v)}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v3 ON t ((v * 3))")

  k = b_of.call(rows.map { |_, v, _| v }.compact.sample(random: rng) || 0)
  hit = rows.select { |_, v, _| b_of.call(v) == k }.map { |id, _, _| id.to_s }
  out << "# b = #{k}: the expansion matches the expression index"
  q(out, "I", "SELECT id FROM t WHERE b = #{k} ORDER BY id", hit)
  out << "# the written-out expression, defeated by + 0 (full scan) — MUST match"
  q(out, "I", "SELECT id FROM t WHERE (v * 3) + 0 = #{k} ORDER BY id", hit)

  m = rng.rand(-10..10)
  over = rows.select { |_, v, w| c_of.call(v, w) > m }
             .flat_map { |id, v, w| [id.to_s, c_of.call(v, w).to_s] }
  out << "# c > #{m}: a filter over a non-null-propagating expansion"
  q(out, "II", "SELECT id, c FROM t WHERE c > #{m} ORDER BY id", over)
  out << "# the written-out expression — MUST match"
  q(out, "II", "SELECT id, coalesce(v, 7) + w FROM t WHERE (coalesce(v, 7) + w) + 0 > #{m} ORDER BY id", over)

  keys = ((ids.sample(3, random: rng)) + [0, 31]).uniq.sort
  stmt(out, "CREATE TABLE o (k i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO o VALUES #{keys.map { |x| "(#{x})" }.join(', ')}")
  joined = keys.flat_map do |x|
    r = rows.find { |id, _, _| id == x }
    r ? [x.to_s, s.call(b_of.call(r[1])), c_of.call(r[1], r[2]).to_s] : [x.to_s, "NULL", "NULL"]
  end
  out << "# LEFT JOIN: the NULL-extended side reads NULL for both virtual columns"
  q(out, "III", "SELECT o.k, t.b, t.c FROM o LEFT JOIN t ON t.id = o.k ORDER BY o.k", joined)
  out << "# swapping the exposed input names and hiding the guard column preserves both expansions"
  q(out, "III", "SELECT o.k, x.b, x.c FROM o LEFT JOIN t AS x(pk,w,v) ON x.pk = o.k ORDER BY o.k", joined)
  out << "# the written-out expressions with an explicit NULL-extension test — MUST match"
  q(out, "III", "SELECT o.k, t.v * 3, CASE WHEN t.id IS NULL THEN NULL ELSE coalesce(t.v, 7) + t.w END " \
                "FROM o LEFT JOIN t ON t.id = o.k ORDER BY o.k", joined)

  groups = rows.group_by { |_, v, _| b_of.call(v) }
  order = groups.keys.compact.sort + (groups.key?(nil) ? [nil] : [])
  grouped = order.flat_map { |g| [s.call(g), groups[g].size.to_s] }
  out << "# GROUP BY the virtual column groups by its expansion"
  q(out, "II", "SELECT b, count(*) FROM t GROUP BY b ORDER BY b", grouped)
  out << "# grouping by the written-out expression — MUST match"
  q(out, "II", "SELECT v * 3, count(*) FROM t GROUP BY v * 3 ORDER BY 1", grouped)

  out.join("\n") + "\n"
end

def gen_index(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, v, w): v is the indexed column, drawn from a small domain so equalities admit several
  # rows; one v is NULL (an index entry equality never matches — 3VL through the index).
  rows = ids.map { |id| [id, id == null_id ? nil : rng.rand(0..4), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, _v, w| [id.to_s, w.to_s] } }
  with_v = ->(k) { rows.select { |_id, v, _w| v == k } }

  present = rows.map { |_id, v, _w| v }.compact.sample(random: rng) || 0
  absent = ((0..9).to_a - rows.map { |_id, v, _w| v }).sample(random: rng) || 9

  out = header(seed, INDEX_REQ, "secondary-index equality bound (index fetch vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v_idx ON t (v)")

  ipair = lambda do |title, k, exp|
    out << "# #{title}"
    out << "# index bound (bare indexed column -> index fetch)"
    q(out, "II", "SELECT id, w FROM t WHERE v = #{k} ORDER BY id", exp)
    out << "# full scan (+0 defeats the index bound) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE v + 0 = #{k} ORDER BY id", exp)
  end

  ipair.call("v = #{present} (present)", present, flat.call(with_v.call(present)))
  ipair.call("v = #{absent} (absent -> empty)", absent, flat.call(with_v.call(absent)))

  # Maintenance under the metamorphic relation (indexes.md §4): an UPDATE moves rows across the
  # equality and a DELETE removes some — the index fetch and the full scan must keep agreeing.
  moved = rows.reject { |_id, v, _w| v.nil? }.sample(2, random: rng).map(&:first).sort
  rows = rows.map { |id, v, w| moved.include?(id) ? [id, present, w] : [id, v, w] }
  stmt(out, "UPDATE t SET v = #{present} WHERE id = #{moved[0]} OR id = #{moved[1]}")
  ipair.call("v = #{present} after UPDATE moved ids #{moved.join(', ')} in", present,
             flat.call(with_v.call(present)))

  victim = with_v.call(present).first.first
  rows = rows.reject { |id, _v, _w| id == victim }
  stmt(out, "DELETE FROM t WHERE id = #{victim}")
  ipair.call("v = #{present} after DELETE removed id #{victim}", present,
             flat.call(with_v.call(present)))

  out.join("\n") + "\n"
end

# --- scenario: P6a cost-selected competing B-tree paths ---------------------------------------
# Both indexes are structurally usable. The lower-named `a_range` has a one-sided inequality
# estimate while `z_eq` has an equality estimate, so P6a must choose z_eq once the table has this
# nontrivial row count. Wrapping both columns in +0 defeats both access predicates and full-scans.
def gen_cost_plan(seed)
  rng = Random.new(seed)
  rows = (1..12).map { |id| [id, rng.rand(0..20), rng.rand(0..3)] }
  lo = rng.rand(0..10)
  target = rows.map { |_id, _a, b| b }.sample(random: rng)
  expected = rows.select { |_id, a, b| a > lo && b == target }
                 .sort_by(&:first)
                 .map { |id, _a, _b| id.to_s }

  out = header(seed, COST_PLAN_REQ, "P6a cost-selected competing B-tree paths")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "CREATE INDEX a_range ON t (a)")
  stmt(out, "CREATE INDEX z_eq ON t (b)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{a}, #{b})" }.join(', ')}")

  out << "# equality estimate on z_eq beats the lower-named a_range inequality"
  q(out, "I", "SELECT id FROM t WHERE a > #{lo} AND b = #{target} ORDER BY id", expected)
  out << "# +0 defeats both access predicates and full-scans — MUST match"
  q(out, "I", "SELECT id FROM t WHERE a + 0 > #{lo} AND b + 0 = #{target} ORDER BY id", expected)

  out.join("\n") + "\n"
end

# --- scenario: custom plans for competing equality and range predicates -----------------------
def gen_parameter_ranges(seed)
  rng = Random.new(seed)
  req = COST_PLAN_REQ + %w[maintenance.analyze harness.params query.order_by_expr query.limit
                           query.order_by_index_scan query.order_by_index_backward query.order_by_topk
                           null.three_valued]
  out = header(seed, req, "parameterized equality and range bounds")
  # Most rows share key 0. Every eighth range value has a unique key.
  rows = (1..256).to_a.shuffle(random: rng).each_with_index.map do |a, i|
    [i + 1, a, a % 8 == 0 ? a : 0]
  end
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{a}, #{b})" }.join(', ')}")
  stmt(out, "CREATE INDEX by_range ON t (a)")
  stmt(out, "CREATE INDEX by_key ON t (b)")
  stmt(out, "ANALYZE t")

  k = 8 * rng.rand(2..30)
  [[0, 1, 257], [k, k, 257], [k + 8, k, 257], [k, 1, k], [0, k - 2, k + 2],
   [0, k + 1, k], [0, nil, k], [0, 1, k]].each do |key, lo, hi|
    hits = rows.select { |_id, a, b| b == key && lo && a >= lo && a < hi }
               .sort_by { |_id, a, _b| -a }.first(4).map { |id, _a, _b| id.to_s }
    out << "# params: #{key}, #{lo || 'NULL'}, #{hi}"
    q(out, "I", "SELECT id FROM t WHERE b = $1 AND a >= $2 AND a < $3 ORDER BY a DESC LIMIT 4", hits)
    q(out, "I", "SELECT id FROM t WHERE b + 1 = #{key + 1} AND a + 1 >= #{lo ? lo + 1 : 'NULL'} " \
                "AND a + 1 < #{hi + 1} ORDER BY a + 1 DESC LIMIT 4", hits)
  end
  out.join("\n") + "\n"
end

# --- scenario: one residual across competing physical pipelines -------------------------------
def gen_candidate_selectivity(seed)
  rng = Random.new(seed)
  req = COST_PLAN_REQ + %w[maintenance.analyze harness.params query.index_prefix query.limit
                           query.offset query.order_by_index_scan query.order_by_expr
                           query.order_by_topk query.where_contradiction null.three_valued]
  out = header(seed, req, "selectivity across competing scans and an order-only index")
  # The score and output order are independent permutations. Key 0 has 224
  # rows, each of 1..8 has four, and 9 is absent from a complete MCV list.
  scores = (1..256).to_a.shuffle(random: rng)
  rows = (1..256).to_a.shuffle(random: rng).each_with_index.map do |seq, i|
    [i + 1, i % 8 == 0 ? 1 + (i / 8) % 8 : 0, scores[i], seq]
  end
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, score i32, seq i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |row| "(#{row.join(',')})" }.join(', ')}")
  stmt(out, "CREATE INDEX m_score ON t (score)")
  stmt(out, "CREATE INDEX z_key_score ON t (k, score)")
  # This candidate enters only at the ordering step and sorts ahead of
  # both bounded secondary indexes, shifting their inventory positions.
  stmt(out, "CREATE INDEX a_order ON t (seq)")
  stmt(out, "ANALYZE t")

  rare = rng.rand(1..8)
  cut = rng.rand(20..220)
  [[0, 1, 257, 256], [rare, 1, 257, 256], [0, cut, cut + 12, 160],
   [9, 1, 257, 256], [0, 1, 257, 0], [0, cut + 1, cut, 256],
   [nil, 1, 257, 256], [0, cut, 257, 256]].each do |key, lo, hi, last|
    hits = rows.select { |id, k, score, _| id <= last && k == key && score >= lo && score < hi }
               .sort_by(&:last).drop(1).first(3).map { |row| row.first.to_s }
    out << "# params: #{key || 'NULL'}, #{lo}, #{hi}, #{last}"
    q(out, "I", "SELECT id FROM t WHERE k = $1 AND score >= $2 AND score < $3 AND id <= $4 " \
                "ORDER BY seq LIMIT 3 OFFSET 1", hits)
    q(out, "I", "SELECT id FROM t WHERE k + 1 = #{key ? key + 1 : 'NULL'} " \
                "AND score + 1 >= #{lo + 1} AND score + 1 < #{hi + 1} AND id + 1 <= #{last + 1} " \
                "ORDER BY seq + 1 LIMIT 3 OFFSET 1", hits)
  end
  out.join("\n") + "\n"
end

# --- scenario: scalar aggregates over secondary-index intervals -------------------------------
def gen_indexed_scalar_aggregate(seed)
  rng = Random.new(seed)
  req = INDEX_RANGE_REQ + %w[ddl.index_key_order ddl.composite_primary_key query.index_prefix
                             types.i64 types.decimal harness.params resource.cost_metering resource.cost_limit]
  out = header(seed, req, "mixed scalar aggregates over covered and non-covered index scans")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  # Each key has eight hits in scattered primary-key order. Key zero has
  # only NULLs, all others have one NULL and both signs of payload.
  rows = (1..512).to_a.shuffle(random: rng).each_with_index.map do |id, i|
    k = i % 64
    value = rng.rand(1..999) * (i < 256 ? -1 : 1) unless k.zero? || i < 64
    [id, k, value]
  end
  rows.each_slice(256) do |batch|
    stmt(out, "INSERT INTO t VALUES #{batch.map { |id, k, v| "(#{id},#{k},#{v || 'NULL'})" }.join(',')}")
  end
  filler(out, "t", "#{FILLER_BASE} + g, 128, g")
  stmt(out, "CREATE INDEX t_k ON t (k #{seed.even? ? 'ASC' : 'DESC'})")
  stmt(out, "ANALYZE t")

  check = lambda do |params, pred, full, matches, table: "t", slots: { v: 2, id: 0 }, ceiling: 2000|
    slots.each do |col, slot|
      values = matches.filter_map { |row| row[slot] }
      exp = [matches.size, values.size, values.empty? ? nil : values.sum, *values.minmax]
            .map { |v| v.nil? ? "NULL" : v.to_s }
      types = col == :wide ? "IIDII" : "IIIII"
      sql = "SELECT count(*), count(#{col}), sum(#{col}), min(#{col}), max(#{col}) FROM #{table} WHERE "
      out << "# params: #{params.map { |v| v || 'NULL' }.join(', ')}"
      out << "# max_cost: #{ceiling}" # Too little to scan even the filler rows.
      q(out, types, sql + pred, exp)
      q(out, types, sql + full, exp)
    end
  end

  key = rng.rand(1..62)
  [key, 0, 64, nil].each do |k|
    check.call([k], "k = $1", "k + 1 = #{k ? k + 1 : 'NULL'}", rows.select { |_, x, _| x == k })
  end
  check.call([key, key + 2], "k >= $1 AND k < $2", "k + 1 >= #{key + 1} AND k + 1 < #{key + 3}",
             rows.select { |_, k, _| k >= key && k < key + 2 })
  check.call([key], "k = $1 AND v > 0", "k + 1 = #{key + 1} AND v > 0",
             rows.select { |_, k, v| k == key && v && v > 0 })

  # Eight hits. Decoding v fits under 240 units but fetching it through
  # the earlier-named t_k does not. Compare both mixed and all-NULL inputs.
  stmt(out, "CREATE INDEX t_kv ON t (k, v DESC NULLS FIRST)")
  stmt(out, "ANALYZE t")
  [key, 0].each do |k|
    check.call([k], "k = $1", "k + 1 = #{k + 1}", rows.select { |_, x, _| x == k },
               slots: { v: 2 }, ceiling: 240)
  end

  # All entries share bucket and the first three bytes of k. The
  # nullable DESC slot changes the offset of both bare PK components.
  # Include exact integers on both sides of the safe-number range.
  stmt(out, "CREATE TABLE slices (id i32, k i32, wide i64, tenant i32, bucket i32, PRIMARY KEY (tenant, id))")
  slices = rows.filter_map do |id, k, v|
    next unless k == key || k.zero?
    [id, k, v && v * ((1 << 53) + 1), id % 7 - 3, 731]
  end
  tuples = slices.map { |row| "(#{row.map { |x| x || 'NULL' }.join(',')})" }
  stmt(out, "INSERT INTO slices VALUES #{tuples.join(',')}")
  filler(out, "slices", "#{FILLER_BASE} + g, 128, g, 0, 731")
  stmt(out, "CREATE INDEX by_bucket ON slices (bucket, k, wide DESC NULLS FIRST)")
  stmt(out, "ANALYZE slices")
  [key, 0].each do |k|
    check.call([k], "bucket = 731 AND k = $1", "bucket + 1 = 732 AND k + 1 = #{k + 1}",
               slices.select { |row| row[1] == k }, table: "slices",
               slots: { bucket: 4, k: 1, wide: 2, tenant: 3, id: 0 })
  end
  out.join("\n") + "\n"
end

# --- scenario: P6b whole-pipeline selection across access/order families -----------------------
def gen_cost_plan_p6b(seed)
  rng = Random.new(seed)
  ids = (1..12).to_a
  avals = ids.shuffle(random: rng)
  rows = ids.map do |id|
    tags = [id % 3, (id + 1) % 5].uniq
    [id, avals[id - 1], tags, [id, id + 4]]
  end
  arr = ->(xs) { "ARRAY[#{xs.join(',')}]::i32[]" }
  range = ->(lo, hi) { "i32range(#{lo},#{hi})" }
  flat = ->(rs) { rs.map { |id, _a, _tags, _span| id.to_s } }

  out = header(seed, COST_PLAN_P6B_REQ,
               "P6b whole-pipeline selection across GIN/GiST/interval/order families")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, tags i32[], span i32range)")
  stmt(out, "CREATE INDEX t_a ON t (a)")
  stmt(out, "CREATE INDEX t_tags ON t USING gin (tags)")
  stmt(out, "CREATE INDEX t_span ON t USING gist (span)")
  values = rows.map do |id, a, tags, span|
    "(#{id},#{a},'{#{tags.join(',')}}','[#{span[0]},#{span[1]})')"
  end.join(', ')
  stmt(out, "INSERT INTO t VALUES #{values}")

  # Competing B-tree range and GIN predicates exercise selectivity-based cross-method choice.
  term = rows.flat_map { |_id, _a, tags, _span| tags }.sample(random: rng)
  cut = avals.sort[4]
  expected = rows.select { |_id, a, tags, _span| a > cut && tags.include?(term) }.sort_by(&:first)
  out << "# mixed B-tree range and GIN bound versus a full-scan spelling"
  q(out, "I", "SELECT id FROM t WHERE a > #{cut} AND tags @> #{arr.call([term])} ORDER BY id",
    flat.call(expected))
  q(out, "I", "SELECT id FROM t WHERE a + 0 > #{cut} AND #{arr.call([term])} <@ COALESCE(tags, tags) ORDER BY id",
    flat.call(expected))

  # GiST and GIN have equal intrinsic access weights; the complete residual estimate and canonical
  # kind order choose deterministically. Reversed operators defeat both bounds without changing rows.
  qpoint = rng.rand(4..9)
  expected = rows.select do |_id, _a, tags, span|
    tags.include?(term) && span[0] <= qpoint && qpoint + 1 <= span[1]
  end.sort_by(&:first)
  out << "# competing GIN and GiST bounds versus an unaccelerated equivalent"
  q(out, "I",
    "SELECT id FROM t WHERE tags @> #{arr.call([term])} AND span @> #{range.call(qpoint, qpoint + 1)} ORDER BY id",
    flat.call(expected))
  q(out, "I",
    "SELECT id FROM t WHERE #{arr.call([term])} <@ COALESCE(tags, tags) AND #{range.call(qpoint, qpoint + 1)} <@ span ORDER BY id",
    flat.call(expected))

  low, high = ids.values_at(2, 9)
  expected = rows.select { |id, _a, _tags, _span| id <= low || id >= high }.sort_by(&:first)
  out << "# PK interval set versus wrapped-key full scan"
  q(out, "I", "SELECT id FROM t WHERE id <= #{low} OR id >= #{high} ORDER BY id", flat.call(expected))
  q(out, "I", "SELECT id FROM t WHERE id + 0 <= #{low} OR id + 0 >= #{high} ORDER BY id",
    flat.call(expected))

  points = avals.sample(2, random: rng).sort
  expected = rows.select { |_id, a, _tags, _span| points.include?(a) }.sort_by(&:first)
  out << "# ordered-index interval set versus wrapped-key full scan"
  q(out, "I", "SELECT id FROM t WHERE a = #{points[0]} OR a = #{points[1]} ORDER BY id",
    flat.call(expected))
  q(out, "I", "SELECT id FROM t WHERE a + 0 = #{points[0]} OR a + 0 = #{points[1]} ORDER BY id",
    flat.call(expected))

  # a is distinct, so both ORDER BY spellings are total. The first admits an order-only B-tree walk;
  # +0 gates it off and leaves the blocking-sort reference.
  k = rng.rand(2..5)
  expected = rows.sort_by { |_id, a, _tags, _span| a }.first(k)
  out << "# order-only B-tree top-N versus expression-key blocking sort"
  q(out, "I", "SELECT id FROM t ORDER BY a LIMIT #{k}", flat.call(expected))
  q(out, "I", "SELECT id FROM t ORDER BY a + 0, id LIMIT #{k}", flat.call(expected))

  out.join("\n") + "\n"
end

# --- scenario: P7 costed two-relation orientation and algorithm -------------------------------
def gen_cost_plan_p7(seed)
  rng = Random.new(seed)
  out = header(seed, COST_PLAN_P7_REQ,
               "P7 two-relation orientation, algorithm, and selected-outer top-N")

  # Source order puts the indexed relation first. Only the reverse physical orientation can place
  # the driver on the left and seek ix.id per driver row. Wrapping the indexed key defeats INL (and
  # hash, because it is no longer a bare key) while preserving the total-ordered result.
  ix = (1..12).map { |id| [id, rng.rand(1..4)] }
  driver = (1..5).map { |id| [id, [2, 5, 9, 12, 99][id - 1]] }
  stmt(out, "CREATE TABLE ix (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE driver (id i32 PRIMARY KEY, ixid i32)")
  stmt(out, "INSERT INTO ix VALUES #{ix.map { |id, k| "(#{id},#{k})" }.join(', ')}")
  stmt(out, "INSERT INTO driver VALUES #{driver.map { |id, ixid| "(#{id},#{ixid})" }.join(', ')}")
  expected = driver.filter_map { |did, ixid| ix.any? { |iid, _| iid == ixid } ? [ixid, did] : nil }
                   .sort_by { |iid, did| [did, iid] }
                   .flatten.map(&:to_s)
  out << "# reverse physical orientation + PK INL versus expression-key nested loop"
  q(out, "II", "SELECT i.id,d.id FROM ix i JOIN driver d ON i.id=d.ixid ORDER BY d.id,i.id", expected)
  q(out, "II", "SELECT i.id,d.id FROM ix i JOIN driver d ON (i.id + 0) + 0 = d.ixid ORDER BY d.id,i.id", expected)

  # Ten rows per side cross the deterministic threshold where hash beats nested loop. +0+0 gates hash
  # off; both spellings retain the full equality residual and must emit identical pairs.
  ha = (1..10).map { |id| [id, rng.rand(1..4)] }
  hb = (101..110).map { |id| [id, rng.rand(1..4)] }
  stmt(out, "CREATE TABLE ha (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE hb (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO ha VALUES #{ha.map { |id, k| "(#{id},#{k})" }.join(', ')}")
  stmt(out, "INSERT INTO hb VALUES #{hb.map { |id, k| "(#{id},#{k})" }.join(', ')}")
  pairs = ha.flat_map { |aid, ak| hb.select { |_bid, bk| ak == bk }.map { |bid, _bk| [aid, bid] } }
            .sort.flatten.map(&:to_s)
  out << "# cost-selected hash versus deliberately ineligible nested loop"
  q(out, "II", "SELECT a.id,b.id FROM ha a JOIN hb b ON a.k=b.k ORDER BY a.id,b.id", pairs)
  q(out, "II", "SELECT a.id,b.id FROM ha a JOIN hb b ON (a.k + 0) + 0 = b.k ORDER BY a.id,b.id", pairs)

  # ORDER BY the second source's PK makes it the selected outer and enables join top-N. Adding the
  # first source's PK as a second expression key forces the blocking reference while defining the
  # same tie order that the selected physical nested loop naturally emits.
  stmt(out, "CREATE TABLE ra (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE rb (id i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO ra VALUES #{(1..12).map { |id| "(#{id})" }.join(', ')}")
  stmt(out, "INSERT INTO rb VALUES #{(1..4).map { |id| "(#{id})" }.join(', ')}")
  k = rng.rand(2..6)
  window = (1..4).flat_map { |bid| (1..12).map { |aid| [aid, bid] } }.first(k)
                  .flatten.map(&:to_s)
  out << "# reverse selected-outer top-N versus expression-key blocking sort"
  q(out, "II", "SELECT a.id,b.id FROM ra a JOIN rb b ON a.id>0 ORDER BY b.id LIMIT #{k}", window)
  q(out, "II", "SELECT a.id,b.id FROM ra a JOIN rb b ON a.id>0 ORDER BY b.id+0,a.id LIMIT #{k}", window)

  out.join("\n") + "\n"
end

# --- scenario: P8 bounded deterministic N-way join search ------------------------------------
def gen_cost_plan_p8(seed)
  rng = Random.new(seed)
  out = header(seed, COST_PLAN_P8_REQ,
               "P8 N-way join ordering, final-step top-N, and hard-fenced islands")

  # The large indexed relation is authored first. P8 may place driver before it, then append the
  # tag relation, while each complete authored ON tree is evaluated exactly once. Wrapping both
  # indexed keys defeats INL/hash alternatives but preserves the total-ordered result.
  ix = (1..12).map { |id| [id, rng.rand(1..4)] }
  driver = [[1, 2, 1], [2, 5, 2], [3, 9, 3], [4, 12, 4], [5, 99, 1], [6, nil, 2]]
  tags = (1..4).map { |id| [id, rng.rand(10..40)] }
  stmt(out, "CREATE TABLE ix (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE driver (id i32 PRIMARY KEY, ixid i32, tagid i32)")
  stmt(out, "CREATE TABLE tag (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO ix VALUES #{ix.map { |id, k| "(#{id},#{k})" }.join(', ')}")
  stmt(out, "INSERT INTO driver VALUES #{driver.map { |id, ixid, tagid| "(#{id},#{ixid || 'NULL'},#{tagid})" }.join(', ')}")
  stmt(out, "INSERT INTO tag VALUES #{tags.map { |id, v| "(#{id},#{v})" }.join(', ')}")
  rows = driver.filter_map do |did, ixid, tagid|
    next unless ixid && ix.any? { |iid, _k| iid == ixid } && tags.any? { |tid, _v| tid == tagid }

    [ixid, did, tagid]
  end.sort_by { |iid, did, tid| [did, iid, tid] }.flatten.map(&:to_s)
  out << "# N-way sibling-bound plan versus expression-key nested loops"
  q(out, "III",
    "SELECT i.id,d.id,t.id FROM ix i JOIN driver d ON i.id=d.ixid JOIN tag t ON t.id=d.tagid ORDER BY d.id,i.id,t.id",
    rows)
  q(out, "III",
    "SELECT i.id,d.id,t.id FROM ix i JOIN driver d ON (i.id + 0) + 0 = d.ixid JOIN tag t ON (t.id + 0) + 0 = d.tagid ORDER BY d.id,i.id,t.id",
    rows)

  # A PK self-join adds exactly one match per row. Compare both sides of
  # the DP cap, including the deferred WITH path, with the unjoined table.
  out << "# Connected join chains versus a single scan"
  tag_rows = tags.flatten.map(&:to_s)
  q(out, "II", "SELECT id,v FROM tag ORDER BY id", tag_rows)
  [8, 9].each do |count|
    joins = (1...count).map { |i| "JOIN tag t#{i} ON t#{i - 1}.id=t#{i}.id" }.join(" ")
    q(out, "II",
      "WITH chain AS (SELECT t0.id,t#{count - 1}.v FROM tag t0 #{joins}) SELECT id,v FROM chain ORDER BY id",
      tag_rows)
  end

  # Only the final join step is streamed. The expression ORDER BY supplies the same total tie order
  # while gating join-PK order off and forcing the blocking reference path.
  stmt(out, "CREATE TABLE oa (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE ob (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE oc (id i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO oa VALUES #{(1..12).map { |id| "(#{id})" }.join(', ')}")
  stmt(out, "INSERT INTO ob VALUES #{(1..4).map { |id| "(#{id})" }.join(', ')}")
  stmt(out, "INSERT INTO oc VALUES #{(1..3).map { |id| "(#{id})" }.join(', ')}")
  limit = rng.rand(2..6)
  window = (1..3).flat_map do |cid|
    (1..12).flat_map { |aid| (1..4).map { |bid| [aid, bid, cid] } }
  end.first(limit).flatten.map(&:to_s)
  out << "# N-way selected-final-step top-N versus expression-key blocking sort"
  q(out, "III",
    "SELECT a.id,b.id,c.id FROM oa a JOIN ob b ON a.id>0 CROSS JOIN oc c ORDER BY c.id LIMIT #{limit}",
    window)
  q(out, "III",
    "SELECT a.id,b.id,c.id FROM oa a JOIN ob b ON a.id>0 CROSS JOIN oc c ORDER BY c.id+0,a.id,b.id LIMIT #{limit}",
    window)

  # A LEFT edge fixes its authored relation while the all-base INNER island on either side remains
  # independently searchable. One leading match has no bc row so NULL extension is compared too.
  stmt(out, "CREATE TABLE bi (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE bd (id i32 PRIMARY KEY, iid i32)")
  stmt(out, "CREATE TABLE bc (id i32 PRIMARY KEY, bid i32)")
  stmt(out, "CREATE TABLE bx (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE byy (id i32 PRIMARY KEY, xid i32)")
  stmt(out, "INSERT INTO bi VALUES #{(1..8).map { |id| "(#{id})" }.join(', ')}")
  stmt(out, "INSERT INTO bd VALUES (1,2), (2,7), (3,99), (4,NULL)")
  stmt(out, "INSERT INTO bc VALUES (10,1), (20,99)")
  stmt(out, "INSERT INTO bx VALUES (1), (2), (3), (4)")
  stmt(out, "INSERT INTO byy VALUES (1,1), (2,3), (3,9)")
  barrier_rows = [
    2, 1, 10, 1, 1,
    2, 1, 10, 3, 2,
    7, 2, "NULL", 1, 1,
    7, 2, "NULL", 3, 2,
  ].map(&:to_s)
  optimized = "SELECT i.id,b.id,c.id,x.id,y.id FROM bi i JOIN bd b ON i.id=b.iid " \
              "LEFT JOIN bc c ON b.id=c.bid CROSS JOIN bx x JOIN byy y ON x.id=y.xid " \
              "ORDER BY b.id,x.id,y.id"
  reference = "SELECT i.id,b.id,c.id,x.id,y.id FROM bi i JOIN bd b ON (i.id + 0) + 0 = b.iid " \
              "LEFT JOIN bc c ON b.id=c.bid CROSS JOIN bx x JOIN byy y ON (x.id + 0) + 0 = y.xid " \
              "ORDER BY b.id,x.id,y.id"
  out << "# independently searched islands around a LEFT fence, including NULL extension"
  q(out, "IIIII", optimized, barrier_rows)
  q(out, "IIIII", reference, barrier_rows)

  # Every non-NULL key reaches exactly one complete chain, including
  # repeated keys. A single scan supplies an independent ordered reference.
  stmt(out, "CREATE TABLE sparse (id i32 PRIMARY KEY, k i32)")
  keys = (1..64).map { |id| [id, rng.rand(1..8) == 1 ? rng.rand(1..8) : nil] }
  stmt(out, "INSERT INTO sparse VALUES " + keys.map { |id, k| "(#{id},#{k || 'NULL'})" }.join(","))
  stmt(out, "ANALYZE sparse")
  expected = keys.select(&:last).flatten.map(&:to_s)
  chain = (1..7).map { |i| "JOIN sparse t#{i} ON t#{i}.id=t#{i - 1}.id" }.join(" ")
  out << "# Selective continuation in a large join versus a single nullable column"
  q(out, "II", "SELECT s.id,t7.id FROM sparse t0 #{chain} JOIN sparse s ON s.k=t0.id ORDER BY s.id", expected)
  q(out, "II", "SELECT id,k FROM sparse WHERE k IS NOT NULL ORDER BY id", expected)

  out.join("\n") + "\n"
end

# --- scenario: cost-selected UPDATE/DELETE access paths (costed mutation vs full scan) -----------
# `opt` spells every predicate so PK, both B-trees, GIN, GiST, and interval-set candidates compete;
# `ref` wraps each key in +0 or reverses the opclass operator, so it can only full-scan. Both tables
# start identical and must reach the same end state after each mutation.
def gen_cost_plan_dml(seed)
  rng = Random.new(seed)
  rows = (1..24).map do |id|
    [id, rng.rand(0..20), rng.rand(0..3), [id % 3, (id + 1) % 5].uniq, [id % 8, id % 8 + rng.rand(1..4)], 0]
  end
  arr = ->(xs) { "ARRAY[#{xs.join(',')}]::i32[]" }
  range = ->(lo, hi) { "i32range(#{lo},#{hi})" }
  flat = lambda do |rs|
    rs.sort_by(&:first).flat_map { |id, a, b, _tags, _span, w| [id.to_s, a.to_s, b.to_s, w.to_s] }
  end
  check = lambda do |out, label, rs|
    out << "# #{label}: cost-selected and full-scan mutations reach the same state"
    q(out, "IIII", "SELECT id, a, b, w FROM opt ORDER BY id", flat.call(rs))
    q(out, "IIII", "SELECT id, a, b, w FROM ref ORDER BY id", flat.call(rs))
  end

  out = header(seed, COST_PLAN_DML_REQ, "cost-selected UPDATE/DELETE access paths")
  values = rows.map do |id, a, b, tags, span, w|
    "(#{id},#{a},#{b},'{#{tags.join(',')}}','[#{span[0]},#{span[1]})',#{w})"
  end.join(', ')
  %w[opt ref].each do |name|
    stmt(out, "CREATE TABLE #{name} (id i32 PRIMARY KEY, a i32, b i32, tags i32[], span i32range, w i32)")
    stmt(out, "CREATE INDEX #{name}_a ON #{name} (a)")
    stmt(out, "CREATE INDEX #{name}_b ON #{name} (b)")
    stmt(out, "CREATE INDEX #{name}_tags ON #{name} USING gin (tags)")
    stmt(out, "CREATE INDEX #{name}_span ON #{name} USING gist (span)")
    stmt(out, "INSERT INTO #{name} VALUES #{values}")
  end

  # PK range versus an equality on b, assigning the indexed column itself.
  lo = rng.rand(0..10)
  target = rows.map { |r| r[2] }.sample(random: rng)
  stmt(out, "UPDATE opt SET b = b + 10, w = w + 1 WHERE id > #{lo} AND b = #{target}")
  stmt(out, "UPDATE ref SET b = b + 10, w = w + 1 WHERE id + 0 > #{lo} AND b + 0 = #{target}")
  rows = rows.map { |r| r[0] > lo && r[2] == target ? [r[0], r[1], r[2] + 10, r[3], r[4], r[5] + 1] : r }
  check.call(out, "PK range versus B-tree equality UPDATE", rows)

  # B-tree range versus GIN containment, rekeying every admitted row past the initial key space.
  cut = rows.map { |r| r[1] }.sort[8]
  term = rows.flat_map { |r| r[3] }.sample(random: rng)
  stmt(out, "UPDATE opt SET id = id + 1000 WHERE a > #{cut} AND tags @> #{arr.call([term])}")
  stmt(out, "UPDATE ref SET id = id + 1000 WHERE a + 0 > #{cut} AND #{arr.call([term])} <@ COALESCE(tags, tags)")
  rows = rows.map { |r| r[1] > cut && r[3].include?(term) ? [r[0] + 1000, *r[1..]] : r }
  check.call(out, "B-tree range versus GIN rekeying UPDATE", rows)

  # Competing GIN and GiST bounds on DELETE.
  term = rows.flat_map { |r| r[3] }.sample(random: rng)
  point = rng.rand(1..8)
  stmt(out, "DELETE FROM opt WHERE tags @> #{arr.call([term])} AND span @> #{range.call(point, point + 1)}")
  stmt(out, "DELETE FROM ref WHERE #{arr.call([term])} <@ COALESCE(tags, tags) AND #{range.call(point, point + 1)} <@ span")
  rows = rows.reject { |r| r[3].include?(term) && r[4][0] <= point && point + 1 <= r[4][1] }
  check.call(out, "GIN versus GiST DELETE", rows)

  # Ordered-index interval set versus a B-tree range on b.
  points = rows.map { |r| r[1] }.uniq.sample(2, random: rng)
  points = [0, 1] if points.size < 2
  stmt(out, "DELETE FROM opt WHERE (a = #{points[0]} OR a = #{points[1]}) AND b >= 0")
  stmt(out, "DELETE FROM ref WHERE (a + 0 = #{points[0]} OR a + 0 = #{points[1]}) AND b + 0 >= 0")
  rows = rows.reject { |r| points.include?(r[1]) && r[2] >= 0 }
  check.call(out, "index interval set versus B-tree range DELETE", rows)

  out.join("\n") + "\n"
end

# --- scenario: secondary-index mutation bounds (bounded mutation vs full scan) ------------------
def gen_index_mutation(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map { |id| [id, id == null_id ? nil : rng.rand(0..4), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, v, w| [id.to_s, v.nil? ? "NULL" : v.to_s, w.to_s] } }

  out = header(seed, INDEX_MUT_REQ,
               "secondary-index mutation bounds (bounded UPDATE/DELETE vs full scan)")
  %w[opt ref].each do |name|
    stmt(out, "CREATE TABLE #{name} (id i32 PRIMARY KEY, v i32, w i32)")
    stmt(out, "INSERT INTO #{name} VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
    stmt(out, "CREATE INDEX #{name}_v_idx ON #{name} (v)")
  end

  # Equality-bound UPDATE changes the indexed value itself. Candidate gathering must finish before
  # index maintenance; `v + 0` forces the reference table through the full-scan path.
  present = rows.map { |_id, v, _w| v }.compact.sample(random: rng) || 0
  stmt(out, "UPDATE opt SET v = 9, w = w + 100 WHERE v = #{present}")
  stmt(out, "UPDATE ref SET v = 9, w = w + 100 WHERE v + 0 = #{present}")
  rows = rows.map { |id, v, w| v == present ? [id, 9, w + 100] : [id, v, w] }
  out << "# equality-bound indexed-column UPDATE and full scan reach the same state"
  q(out, "III", "SELECT id, v, w FROM opt ORDER BY id", flat.call(rows))
  q(out, "III", "SELECT id, v, w FROM ref ORDER BY id", flat.call(rows))

  # Range-bound UPDATE rekeys every admitted row. +100 cannot collide with the initial 1..40 keys.
  lo = rng.rand(1..3)
  stmt(out, "UPDATE opt SET id = id + 100 WHERE v >= #{lo}")
  stmt(out, "UPDATE ref SET id = id + 100 WHERE v + 0 >= #{lo}")
  rows = rows.map { |id, v, w| v && v >= lo ? [id + 100, v, w] : [id, v, w] }.sort_by(&:first)
  out << "# range-bound PK-rekeying UPDATE and full scan reach the same state"
  q(out, "III", "SELECT id, v, w FROM opt ORDER BY id", flat.call(rows))
  q(out, "III", "SELECT id, v, w FROM ref ORDER BY id", flat.call(rows))

  # A secondary-index IN-list is the last-resort point-set mutation path. Duplicate one source and
  # include NULL to exercise probe de-duplication/skipping; the residual remains unchanged.
  vals = rows.map { |_id, v, _w| v }.compact.uniq.sample(2, random: rng)
  vals = [9, 0] if vals.size < 2
  list = "#{vals[0]}, #{vals[0]}, NULL, #{vals[1]}"
  stmt(out, "DELETE FROM opt WHERE v IN (#{list})")
  stmt(out, "DELETE FROM ref WHERE v + 0 IN (#{list})")
  rows = rows.reject { |_id, v, _w| vals.include?(v) }
  out << "# secondary-index point-set DELETE and full scan reach the same state"
  q(out, "III", "SELECT id, v, w FROM opt ORDER BY id", flat.call(rows))
  q(out, "III", "SELECT id, v, w FROM ref ORDER BY id", flat.call(rows))

  out.join("\n") + "\n"
end

# --- scenario: secondary-index RANGE scan (index range fetch vs full scan) ----------------------
# A range on a secondary-indexed column (`v > K`, `v BETWEEN`, spec/design/indexes.md §5.1,
# query.index_range) range-scans the index tree; the equivalent `v + 0 > K` is a BinaryOp, so the
# detector (bare column only) does NOT use the index and it full-scans. Both must return identical
# rows — including that a range never matches a NULL v (3VL, the NULL slot sorts past the range).
def gen_index_range(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, v, w): v the indexed column over a moderate domain (so ranges admit varied subsets); one v
  # is NULL.
  rows = ids.map { |id| [id, id == null_id ? nil : rng.rand(0..30), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, _v, w| [id.to_s, w.to_s] } }

  out = header(seed, INDEX_RANGE_REQ, "secondary-index range scan (index range fetch vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v_idx ON t (v)")

  # An OPTIMIZED range form (bare indexed column -> index range scan) and the semantically-equivalent
  # `v + 0` form (a BinaryOp, so the detector does NOT use the index -> full scan) must return
  # identical rows. `x + 0` equals `x` but defeats the bound.
  rpair = lambda do |title, pred, plus, sel|
    exp = flat.call(rows.select { |r| sel.call(r) })
    out << "# #{title}"
    out << "# index range (bare indexed column -> index range scan)"
    q(out, "II", "SELECT id, w FROM t WHERE #{pred} ORDER BY id", exp)
    out << "# full scan (+0 defeats the range bound) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{plus} ORDER BY id", exp)
  end

  lo = rng.rand(2..15)
  hi = lo + rng.rand(4..14)
  # Exact count and covered row reconstruction vs. arithmetic full scans.
  stmt(out, "INSERT INTO t SELECT n, NULL, 0 FROM generate_series(100, 499) AS n")
  stmt(out, "ANALYZE t")
  selected = rows.select { |_id, v, _w| v && v >= lo && v < hi }
  ["v", "(v + 0)"].each do |key|
    pred = "#{key} >= #{lo} AND #{key} < #{hi}"
    q(out, "I", "SELECT count(*) FROM t WHERE #{pred}", [selected.length.to_s])
    q(out, "II", "SELECT id, v FROM t WHERE #{pred} ORDER BY id",
      selected.flat_map { |id, v, _w| [id.to_s, v.to_s] })
  end
  # A bare interval can fold the table value at the point of lookup.
  # The arithmetic twin must evaluate the residual over the full scan.
  ["v", "(v + 0)"].each do |key|
    pred = "#{key} >= #{lo} AND #{key} < #{hi}"
    q(out, "I", "SELECT sum(w) FROM t WHERE #{pred}",
      [selected.empty? ? "NULL" : selected.sum { |_id, _v, w| w }.to_s])
  end
  # Compare the one-entry probes with expressions that inspect all rows.
  # Include the NULL-heavy run and a two-part key whose suffix is the PK.
  stmt(out, "CREATE INDEX t_v_w ON t (v, w)")
  bucket = rows.filter_map { |_, v, _| v }.sample(random: rng)
  amounts = rows.filter_map { |_, v, w| w if v == bucket }
  values = rows.filter_map { |_, v, _| v }
  %w[min max].each do |op|
    ["", " + 0"].each do |plus|
      q(out, "I", "SELECT #{op}(v#{plus}) FROM t", [values.public_send(op).to_s])
      q(out, "I", "SELECT #{op}(w#{plus}) FROM t WHERE v#{plus} = #{bucket}",
        [amounts.public_send(op).to_s])
    end
  end
  # A gap in a dense key run must not shift a later hit to its neighbour.
  gap = rng.rand(150..350)
  stmt(out, "DELETE FROM t WHERE id = #{gap}")
  ["id", "(id + 0)"].each do |key|
    q(out, "I", "SELECT id FROM t WHERE #{key} = #{gap}", [])
    q(out, "I", "SELECT id FROM t WHERE #{key} = #{gap + 1}", [(gap + 1).to_s])
  end
  # Removing runs with a hole must leave the same records as the complementary
  # predicate on the original domain, through both point/range and scan paths.
  stmt(out, "DELETE FROM t WHERE id >= 100 AND id < 480 AND id % 17 <> 0")
  survivors = (100..499).select { |id| id != gap && (id >= 480 || (id % 17).zero?) }
  ["id", "(id + 0)"].each do |key|
    q(out, "I", "SELECT id FROM t WHERE #{key} >= 100 ORDER BY id", survivors.map(&:to_s))
  end
  rpair.call("v > #{lo}", "v > #{lo}", "v + 0 > #{lo}", ->(r) { r[1] && r[1] > lo })
  rpair.call("v >= #{lo} AND v < #{hi}", "v >= #{lo} AND v < #{hi}",
             "v + 0 >= #{lo} AND v + 0 < #{hi}", ->(r) { r[1] && r[1] >= lo && r[1] < hi })
  rpair.call("v <= #{hi}", "v <= #{hi}", "v + 0 <= #{hi}", ->(r) { r[1] && r[1] <= hi })

  out.join("\n") + "\n"
end

# --- scenario: secondary-index multi-column PREFIX bound (prefix fetch vs full scan) -------------
# A maximal equality prefix on a multi-column index's leading key columns (`a = K1 AND b = K2`,
# spec/design/indexes.md §5.1, query.index_prefix), optionally followed by a range on the next
# column (`a = K1 AND b > K2`), seeks the tight key range; the equivalent `a + 0 = K1 AND b + 0 = K2`
# has no bare-column term, so it full-scans. Both must return identical rows.
def gen_index_prefix(seed)
  rng = Random.new(seed)
  # Scatter 16 hits per (a, b) across the primary key. One NULL b is
  # admitted by an a-only bound but never matches an equality on b.
  rows = (1..256).to_a.shuffle(random: rng).each_with_index.map do |id, i|
    [id, i % 4, i.zero? ? nil : (i / 4) % 4, rng.rand(-50..50)]
  end.sort_by(&:first)
  flat = ->(rs) { rs.flat_map { |id, _a, _b, w| [id.to_s, w.to_s] } }

  out = header(seed, INDEX_PREFIX_REQ, "secondary-index multi-column prefix bound (prefix fetch vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b, w| "(#{id}, #{a}, #{b.nil? ? 'NULL' : b}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_ab_idx ON t (a, b)")

  ppair = lambda do |title, opt, plus, sel|
    exp = flat.call(rows.select { |r| sel.call(r) })
    out << "# #{title}"
    out << "# prefix bound (bare columns -> index prefix scan)"
    q(out, "II", "SELECT id, w FROM t WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (+0 defeats the prefix bound) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{plus} ORDER BY id", exp)
  end

  ka = rng.rand(0..3)
  kb = rng.rand(0..2)
  ppair.call("a = #{ka} AND b = #{kb} (equality prefix)", "a = #{ka} AND b = #{kb}",
             "a + 0 = #{ka} AND b + 0 = #{kb}", ->(r) { r[1] == ka && r[2] == kb })
  ppair.call("a = #{ka} AND b > #{kb} (prefix + trailing range)", "a = #{ka} AND b > #{kb}",
             "a + 0 = #{ka} AND b + 0 > #{kb}", ->(r) { r[1] == ka && r[2] && r[2] > kb })
  ppair.call("a = #{ka} (leading equality only, b unbounded)", "a = #{ka}",
             "a + 0 = #{ka}", ->(r) { r[1] == ka })

  # At most seven covered reads fit comfortably. Consuming every match
  # before sorting would exceed the ceiling even without the sort charge.
  limit = rng.rand(2..4)
  offset = rng.rand(1..3)
  window = "LIMIT #{limit} OFFSET #{offset}"
  hits = rows.select { |_, a, b, _| a == ka && b == kb }
  ids = hits.drop(offset).take(limit).map { |row| row.first.to_s }
  out << "# params: #{ka}, #{kb}"
  out << "# max_cost: 200"
  q(out, "I", "SELECT id FROM t WHERE a = $1 AND b = $2 ORDER BY id #{window}", ids)
  q(out, "I", "SELECT id FROM t WHERE a + 1 = #{ka + 1} AND b + 1 = #{kb + 1} ORDER BY id + 1 #{window}", ids)

  out.join("\n") + "\n"
end

# --- scenario: VARIABLE-WIDTH range / trailing index elements (slot skip vs full scan) ------------
# A text / decimal element as the range element or a trailing element of an ordered-index bound
# (spec/design/indexes.md §5.1, query.index_variable_width_tail): each admitted entry's storage key is
# recovered by skipping the variable-width slot by its own terminator. Spelling the key columns as
# `a + 0` / `s || ''` / `d + 0` defeats every bound (full scan). NULLs, a string that prefixes
# another, '', and negative / zero decimals exercise each skip rule. Both must return identical rows.
def gen_index_vartail(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(30, random: rng).sort
  words = ["", "p", "pa", "pab", "pb", "q", "qq", "z"]
  decs = ["-2.5", "-0.01", "0", "0.5", "1", "1.25", "10", "-10.75"]
  rows = ids.map do |id|
    [id, rng.rand(0..2), rng.rand(8).zero? ? nil : words.sample(random: rng),
     rng.rand(8).zero? ? nil : decs.sample(random: rng), rng.rand(-50..50)]
  end
  lit = ->(x) { x.nil? ? "NULL" : "'#{x}'" }
  flat = ->(rs) { rs.flat_map { |r| [r[0].to_s, r[4].to_s] } }

  out = header(seed, INDEX_VARTAIL_REQ, "variable-width range / trailing index elements (slot skip vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, s text, d decimal, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, s1, d, w| "(#{id}, #{a}, #{lit.call(s1)}, #{d.nil? ? 'NULL' : d}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_as_idx ON t (a, s)")
  stmt(out, "CREATE INDEX t_s_idx ON t (s)")
  stmt(out, "CREATE INDEX t_ad_idx ON t (a, d)")

  pair = lambda do |title, opt, plus, sel|
    exp = flat.call(rows.select { |r| sel.call(r) })
    out << "# #{title}"
    q(out, "II", "SELECT id, w FROM t WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (wrapped keys defeat the bound) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{plus} ORDER BY id", exp)
  end

  ka = rng.rand(0..2)
  w1 = words.sample(random: rng)
  w2 = words.sample(random: rng)
  lo, hi = [w1, w2].sort
  d1 = decs.sample(random: rng)
  dv = ->(x) { Rational(x) }
  pair.call("a = #{ka} (text trailing slot)", "a = #{ka}", "a + 0 = #{ka}", ->(r) { r[1] == ka })
  pair.call("a = #{ka} AND s > '#{w1}' (text range element)", "a = #{ka} AND s > '#{w1}'",
            "a + 0 = #{ka} AND s || '' > '#{w1}'", ->(r) { r[1] == ka && r[2] && r[2].b > w1.b })
  pair.call("s >= '#{lo}' AND s <= '#{hi}' (leading text range)", "s >= '#{lo}' AND s <= '#{hi}'",
            "s || '' >= '#{lo}' AND s || '' <= '#{hi}'",
            ->(r) { r[2] && r[2].b >= lo.b && r[2].b <= hi.b })
  pair.call("a = #{ka} AND d <= #{d1} (decimal range element)", "a = #{ka} AND d <= #{d1}",
            "a + 0 = #{ka} AND d + 0 <= #{d1}", ->(r) { r[1] == ka && r[3] && dv.call(r[3]) <= dv.call(d1) })
  pair.call("a = #{ka} AND d > #{d1} (decimal range element)", "a = #{ka} AND d > #{d1}",
            "a + 0 = #{ka} AND d + 0 > #{d1}", ->(r) { r[1] == ka && r[3] && dv.call(r[3]) > dv.call(d1) })

  out.join("\n") + "\n"
end

# --- scenario: container key elements after the equality prefix vs full scan --------------------
def gen_index_container_tail(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(30, random: rng).sort
  rows = ids.map do |id|
    span = case rng.rand(6)
           when 0 then "NULL"
           when 1 then "'empty'::int4range"
           else lo = rng.rand(-5..5); "int4range(#{lo}, #{lo + rng.rand(1..4)})"
           end
    tags = case rng.rand(6)
           when 0 then "NULL"
           when 1 then "'{}'::i32[]"
           else "ARRAY[#{Array.new(rng.rand(1..3)) { rng.rand(4).zero? ? 'NULL' : rng.rand(-9..9).to_s }.join(', ')}]::i32[]"
           end
    [id, rng.rand(0..3), span, tags, rng.rand(-50..50)]
  end
  flat = ->(rs) { rs.flat_map { |r| [r[0].to_s, r[4].to_s] } }

  out = header(seed, INDEX_CONTAINER_TAIL_REQ, "container key elements after the prefix (structural skip vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32, span int4range, tags i32[], w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, span, tags, w| "(#{id}, #{a}, #{a}, #{span}, #{tags}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_a_span ON t (a, span)")
  stmt(out, "CREATE INDEX t_b_tags ON t (b, tags DESC, w)")

  pair = lambda do |title, opt, plus, sel|
    exp = flat.call(rows.select { |r| sel.call(r) })
    out << "# #{title}"
    q(out, "II", "SELECT id, w FROM t WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (wrapped keys defeat the bound) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{plus} ORDER BY id", exp)
  end
  ka = rng.rand(0..3)
  kb = rng.rand(0..3)
  pick = (0..3).to_a.sample(2, random: rng)
  pair.call("a = #{ka} (range trailing slot)", "a = #{ka}", "a + 0 = #{ka}", ->(r) { r[1] == ka })
  pair.call("a >= #{ka} (leading range, range trailing slot)", "a >= #{ka}", "a + 0 >= #{ka}", ->(r) { r[1] >= ka })
  pair.call("b = #{kb} (DESC array, then a scalar)", "b = #{kb}", "b + 0 = #{kb}", ->(r) { r[1] == kb })
  pair.call("b < #{kb} (leading range, DESC array)", "b < #{kb}", "b + 0 < #{kb}", ->(r) { r[1] < kb })
  pair.call("b IN (#{pick.join(', ')}) (key-set probes)", "b IN (#{pick.join(', ')})",
            "b + 0 IN (#{pick.join(', ')})", ->(r) { pick.include?(r[1]) })
  out.join("\n") + "\n"
end

# --- scenario: PARTIAL-index relaxations (implied index paths vs full scan) ----------------------
# Partial indexes serve a query whose WHERE implies their predicate (spec/design/indexes.md §9.1-§9.3):
# a comparison-implied bound, a full partial-index scan (alone and as an ORDER BY ... LIMIT walk), an
# OR/IN set, and an index-nested-loop inner (ON-implied; WHERE-implied with a NULL-rejecting
# predicate; and a LEFT JOIN whose WHERE implies a predicate a NULL-extended row satisfies, which must
# NOT use the index). Spelling the predicate columns as `x + 0` / `x || ''` defeats every implication
# (full scans / nested loops). Both must return identical rows.
def gen_partial_index(seed)
  rng = Random.new(seed)
  ids = (1..80).to_a.sample(40, random: rng).sort
  stats = ["a", "b", "c", nil]
  rows = ids.map do |id|
    [id, stats.sample(random: rng), rng.rand(6).zero? ? nil : rng.rand(-5..20), rng.rand(-50..50)]
  end
  us = (1..8).map { |k| [k, rng.rand(-5..24)] }
  lit = ->(x) { x.nil? ? "NULL" : "'#{x}'" }
  num = ->(x) { x.nil? ? "NULL" : x.to_s }

  out = header(seed, PARTIAL_INDEX_REQ, "partial-index relaxations (implied index paths vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, st text, amt i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, st, amt, w| "(#{id}, #{lit.call(st)}, #{num.call(amt)}, #{w})" }.join(', ')}")
  stmt(out, "CREATE TABLE u (k i32 PRIMARY KEY, x i32)")
  stmt(out, "INSERT INTO u VALUES #{us.map { |k, x| "(#{k}, #{x})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_amt_pos ON t (amt) WHERE amt > 0")
  stmt(out, "CREATE INDEX t_w_nost ON t (w) WHERE st IS NULL")
  stmt(out, "CREATE INDEX t_amt_ab ON t (amt) WHERE st = 'a' OR st = 'b'")

  two = lambda do |title, coltypes, opt, plus, exp|
    out << "# #{title}"
    q(out, coltypes, opt, exp)
    out << "# without the implication — MUST match"
    q(out, coltypes, plus, exp)
  end
  sel = ->(f) { rows.select { |r| f.call(r) }.flat_map { |r| [r[0].to_s, r[3].to_s] } }

  k1 = rng.rand(1..15)
  two.call("amt > #{k1} implies amt > 0", "II",
           "SELECT id, w FROM t WHERE amt > #{k1} ORDER BY id",
           "SELECT id, w FROM t WHERE amt + 0 > #{k1} ORDER BY id",
           sel.call(->(r) { r[2] && r[2] > k1 }))
  two.call("aliased amt names w, so the predicate cannot imply the partial index on amt", "II",
           "SELECT id, amt FROM t AS x(id,st,w,amt) WHERE amt > #{k1} ORDER BY id",
           "SELECT id, w FROM t WHERE w + 0 > #{k1} ORDER BY id",
           sel.call(->(r) { r[3] > k1 }))
  pts = [rng.rand(1..20), rng.rand(1..20)].uniq
  two.call("amt IN (#{pts.join(', ')}) implies amt > 0", "II",
           "SELECT id, w FROM t WHERE amt IN (#{pts.join(', ')}) ORDER BY id",
           "SELECT id, w FROM t WHERE amt + 0 IN (#{pts.join(', ')}) ORDER BY id",
           sel.call(->(r) { r[2] && pts.include?(r[2]) }))
  two.call("st IS NULL (full partial-index scan)", "II",
           "SELECT id, w FROM t WHERE st IS NULL ORDER BY id",
           "SELECT id, w FROM t WHERE st || '' IS NULL ORDER BY id",
           sel.call(->(r) { r[1].nil? }))
  lim = rng.rand(1..4)
  nost = rows.select { |r| r[1].nil? }.sort_by { |r| [r[3], r[0]] }.first(lim)
  two.call("st IS NULL ORDER BY w LIMIT #{lim} (partial index walk)", "II",
           "SELECT w, id FROM t WHERE st IS NULL ORDER BY w LIMIT #{lim}",
           "SELECT w, id FROM t WHERE st || '' IS NULL ORDER BY w + 0 LIMIT #{lim}",
           nost.flat_map { |r| [r[3].to_s, r[0].to_s] })
  which = %w[a b].sample(random: rng)
  two.call("st = '#{which}' AND amt IN (...) (partial OR/IN set)", "II",
           "SELECT id, w FROM t WHERE st = '#{which}' AND amt IN (#{pts.join(', ')}) ORDER BY id",
           "SELECT id, w FROM t WHERE st || '' = '#{which}' AND amt + 0 IN (#{pts.join(', ')}) ORDER BY id",
           sel.call(->(r) { r[1] == which && r[2] && pts.include?(r[2]) }))

  join = lambda do |left, f|
    res = []
    us.each do |k, x|
      m = rows.select { |r| f.call(x, r) }
      if m.empty?
        res << [k, nil] if left
      else
        m.each { |r| res << [k, r[0]] }
      end
    end
    res.sort_by { |k, id| [k, id || 0] }
  end
  jflat = ->(rs) { rs.flat_map { |k, id| [k.to_s, id.nil? ? "NULL" : id.to_s] } }
  two.call("INNER JOIN, ON implies st = 'a' OR st = 'b' (partial INL inner)", "II",
           "SELECT u.k, t.id FROM u JOIN t ON t.amt = u.x AND t.st = '#{which}' ORDER BY u.k, t.id",
           "SELECT u.k, t.id FROM u JOIN t ON (t.amt + 0) + 0 = u.x AND t.st || '' = '#{which}' ORDER BY u.k, t.id",
           jflat.call(join.call(false, ->(x, r) { r[2] == x && r[1] == which })))
  two.call("LEFT JOIN, ON implies amt > 0", "II",
           "SELECT u.k, t.id FROM u LEFT JOIN t ON t.amt = u.x AND t.amt > 0 ORDER BY u.k, t.id",
           "SELECT u.k, t.id FROM u LEFT JOIN t ON (t.amt + 0) + 0 = u.x AND t.amt + 0 > 0 ORDER BY u.k, t.id",
           jflat.call(join.call(true, ->(x, r) { r[2] == x && r[2] > 0 })))
  # WHERE st IS NULL over a LEFT JOIN: a NULL-extended row satisfies it, so the partial index on
  # `st IS NULL` must not serve as the inner.
  two.call("LEFT JOIN WHERE st IS NULL (a NULL-extended row satisfies the predicate)", "II",
           "SELECT u.k, t.id FROM u LEFT JOIN t ON t.w = u.x WHERE t.st IS NULL ORDER BY u.k, t.id",
           "SELECT u.k, t.id FROM u LEFT JOIN t ON (t.w + 0) + 0 = u.x WHERE t.st || '' IS NULL ORDER BY u.k, t.id",
           jflat.call(join.call(true, ->(x, r) { r[3] == x }).select { |_k, id| id.nil? || rows.find { |r| r[0] == id }[1].nil? }))

  # Analyzed, a partial index's predicate selectivity comes from column statistics (estimator.md §7),
  # which may change which candidate wins; the rows must not change.
  stmt(out, "ANALYZE t")
  two.call("analyzed: st IS NULL (full partial-index scan)", "II",
           "SELECT id, w FROM t WHERE st IS NULL ORDER BY id",
           "SELECT id, w FROM t WHERE st || '' IS NULL ORDER BY id",
           sel.call(->(r) { r[1].nil? }))
  two.call("analyzed: amt > #{k1} implies amt > 0", "II",
           "SELECT id, w FROM t WHERE amt > #{k1} ORDER BY id",
           "SELECT id, w FROM t WHERE amt + 0 > #{k1} ORDER BY id",
           sel.call(->(r) { r[2] && r[2] > k1 }))
  two.call("analyzed: st = '#{which}' AND amt IN (...) (partial OR/IN set)", "II",
           "SELECT id, w FROM t WHERE st = '#{which}' AND amt IN (#{pts.join(', ')}) ORDER BY id",
           "SELECT id, w FROM t WHERE st || '' = '#{which}' AND amt + 0 IN (#{pts.join(', ')}) ORDER BY id",
           sel.call(->(r) { r[1] == which && r[2] && pts.include?(r[2]) }))

  out.join("\n") + "\n"
end

# --- scenario: the partial-index prover's negation / boolean / cross-family rules ------------------
# Each partial index is keyed on `w` with a predicate only the indexes.md §9.1 extensions prove: a bare
# boolean, `NOT col`, `NOT (x IN …)`, `NOT (x < c)`, `NOT (a OR b)` (pushed across two conjuncts), and
# an integer constant against a decimal premise. The defeated twin spells each premise column through
# a CASE / `x + 0` / `x || ''`, which no rule sees through, so it full-scans. Both must return the
# by-construction rows.
def gen_partial_refutation(seed)
  rng = Random.new(seed)
  ids = (1..90).to_a.sample(45, random: rng).sort
  stats = ["a", "b", "c", nil]
  bools = [true, false, nil]
  rows = ids.map do |id|
    [id, stats.sample(random: rng), rng.rand(6).zero? ? nil : rng.rand(-6..20),
     rng.rand(7).zero? ? nil : rng.rand(-4..8) * 0.5, bools.sample(random: rng),
     bools.sample(random: rng), rng.rand(-30..30)]
  end
  lit = ->(x) { x.nil? ? "NULL" : "'#{x}'" }
  num = ->(x) { x.nil? ? "NULL" : x.to_s }
  bool = ->(x) { x.nil? ? "NULL" : x.to_s }

  out = header(seed, PARTIAL_REFUTATION_REQ, "partial-index prover: NOT, booleans, cross-family constants")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, st text, amt i32, price decimal, live boolean, del boolean, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, st, amt, pr, lv, dl, w| "(#{id}, #{lit.call(st)}, #{num.call(amt)}, #{num.call(pr)}, #{bool.call(lv)}, #{bool.call(dl)}, #{w})" }.join(', ')}")
  # NULL filler rows no predicate admits and no partial index holds: they make the partial indexes
  # the cheaper source, so the optimized form really uses them.
  stmt(out, "INSERT INTO t SELECT g, NULL, NULL, NULL, NULL, NULL, NULL FROM generate_series(1001, 3000) AS g")
  stmt(out, "CREATE INDEX t_live ON t (w) WHERE live = true")
  stmt(out, "CREATE INDEX t_nodel ON t (w) WHERE NOT del")
  stmt(out, "CREATE INDEX t_notin ON t (w) WHERE NOT (st IN ('c', 'z'))")
  stmt(out, "CREATE INDEX t_nonneg ON t (w) WHERE NOT (amt < 0)")
  stmt(out, "CREATE INDEX t_notor ON t (w) WHERE NOT (st = 'c' OR amt IS NULL)")
  stmt(out, "CREATE INDEX t_price ON t (w) WHERE price > 0")

  # Each pair also bounds the index key `w` to a window, so a proven partial index is the cheapest
  # path; the defeated twin bounds `w + 0` (no index) and full-scans.
  two = lambda do |title, opt, plus, f|
    lo = rng.rand(-30..15)
    hi = lo + rng.rand(4..15)
    exp = rows.select { |r| f.call(r) && r[6].between?(lo, hi) }.flat_map { |r| [r[0].to_s, r[6].to_s] }
    out << "# #{title}"
    q(out, "II", "SELECT id, w FROM t WHERE #{opt} AND w BETWEEN #{lo} AND #{hi} ORDER BY id", exp)
    out << "# without the proof — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{plus} AND w + 0 BETWEEN #{lo} AND #{hi} ORDER BY id", exp)
  end
  # A CASE that is TRUE / FALSE / NULL exactly as the boolean column is.
  wrap = ->(c) { "CASE WHEN #{c} THEN true WHEN NOT #{c} THEN false END" }

  two.call("live (bare boolean) implies live = true", "live", wrap.call("live"), ->(r) { r[4] == true })
  dv = [true, false].sample(random: rng)
  two.call("del = #{dv} vs NOT del", "del = #{dv}", "#{wrap.call('del')} = #{dv}", ->(r) { r[5] == dv })
  two.call("del <> true vs NOT del", "del <> true", "#{wrap.call('del')} <> true", ->(r) { r[5] == false })
  pick = [%w[a], %w[a b], %w[c], %w[b c]].sample(random: rng)
  two.call("st IN (#{pick.join(', ')}) vs NOT (st IN ('c', 'z'))",
           "st IN (#{pick.map { |x| "'#{x}'" }.join(', ')})",
           "st || '' IN (#{pick.map { |x| "'#{x}'" }.join(', ')})", ->(r) { pick.include?(r[1]) })
  ka = rng.rand(-6..12)
  op = %w[> = >=].sample(random: rng)
  cmp = ->(a, b) { a.nil? ? false : (op == ">" ? a > b : op == "=" ? a == b : a >= b) }
  two.call("amt #{op} #{ka} vs NOT (amt < 0)", "amt #{op} #{ka}", "amt + 0 #{op} #{ka}", ->(r) { cmp.call(r[2], ka) })
  sx = %w[a b c].sample(random: rng)
  kb = rng.rand(-3..10)
  two.call("st = '#{sx}' AND amt > #{kb} vs NOT (st = 'c' OR amt IS NULL)",
           "st = '#{sx}' AND amt > #{kb}", "st || '' = '#{sx}' AND amt + 0 > #{kb}",
           ->(r) { r[1] == sx && r[2] && r[2] > kb })
  kp = rng.rand(-2..6) * 0.5
  two.call("price > #{kp} vs the integer constant of price > 0", "price > #{kp}", "price + 0 > #{kp}",
           ->(r) { r[3] && r[3] > kp })
  ki = rng.rand(-2..10) + 0.5
  two.call("amt > #{ki} (a decimal constant) vs NOT (amt < 0)", "amt > #{ki}", "amt + 0 > #{ki}",
           ->(r) { r[2] && r[2] > ki })

  out.join("\n") + "\n"
end

# --- scenario: OR / IN-list merged point lookups (union of point probes vs a full scan) ---------
def gen_or_in(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_v = ids.sample(random: rng)
  # (id, v, w): v is the indexed column (a small domain so an IN admits several rows); one v is NULL
  # (a NULL indexed value never matches — 3VL through the index).
  rows = ids.map { |id| [id, id == null_v ? nil : rng.rand(0..4), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, _v, w| [id.to_s, w.to_s] } }

  out = header(seed, OR_IN_REQ, "OR / IN-list merged point lookups (union of point probes vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
  filler(out, "t", "#{FILLER_BASE} + g, -1, 0")
  stmt(out, "CREATE INDEX t_v_idx ON t (v)")

  # An OPTIMIZED form (a bare key column disjunction -> merged point probes) and a
  # semantically-equivalent form the planner cannot lower (the key wrapped in `+ 0`, so no disjunct is
  # a bare column -> a full scan) must return identical rows. `x + 0` equals `x` but defeats the bound.
  pair = lambda do |title, opt, scan, exp|
    out << "# #{title}"
    out << "# merged point set (bare key -> union of point probes)"
    q(out, "II", "SELECT id, w FROM t WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (+0 defeats the point-set) — MUST match"
    q(out, "II", "SELECT id, w FROM t WHERE #{scan} ORDER BY id", exp)
  end

  three = ids.sample(3, random: rng).sort
  absent = ((1..40).to_a - ids).sample(random: rng)
  in_pk = ->(set) { flat.call(rows.select { |id, _v, _w| set.include?(id) }) }

  # PK IN-list: three present keys; one absent; a NULL element (3VL-never-true, adds no match); and the
  # equivalent OR spelling.
  pair.call("id IN (#{three.join(', ')})",
            "id IN (#{three.join(', ')})", "id + 0 IN (#{three.join(', ')})", in_pk.call(three))
  pair.call("id IN (#{three[0]}, #{absent}) (one absent -> present only)",
            "id IN (#{three[0]}, #{absent})", "id + 0 IN (#{three[0]}, #{absent})",
            in_pk.call([three[0], absent]))
  pair.call("id IN (#{three[0]}, NULL, #{three[1]}) (NULL element adds no match)",
            "id IN (#{three[0]}, NULL, #{three[1]})", "id + 0 IN (#{three[0]}, NULL, #{three[1]})",
            in_pk.call([three[0], three[1]]))
  pair.call("id = #{three[0]} OR id = #{three[2]} (OR spelling)",
            "id = #{three[0]} OR id = #{three[2]}", "id + 0 = #{three[0]} OR id + 0 = #{three[2]}",
            in_pk.call([three[0], three[2]]))

  # Secondary-index IN-list (a bare indexed column -> index point probes; +0 -> full scan).
  vals = rows.map { |_id, v, _w| v }.compact.uniq.sample(2, random: rng)
  vals = [0, 1] if vals.size < 2
  in_v = ->(set) { flat.call(rows.select { |_id, v, _w| set.include?(v) }) }
  pair.call("v IN (#{vals.join(', ')}) (secondary index)",
            "v IN (#{vals.join(', ')})", "v + 0 IN (#{vals.join(', ')})", in_v.call(vals))

  # A long list — past the 1000 elements the resolve-time OR-chain desugar used to cap (cost.md §7f) —
  # is one flat node: its merged point set, its full-scan evaluation, the equivalent `= ANY(ARRAY[…])`
  # point set, and its NOT IN complement must all agree with the by-construction rows.
  long = (1..40).to_a.sample(5, random: rng) + Array.new(1500) { rng.rand(41..100_000) }
  long = long.shuffle(random: rng)
  long_sql = long.join(", ")
  in_long = in_pk.call(long)
  pair.call("id IN (<#{long.size} elements>)", "id IN (#{long_sql})", "id + 0 IN (#{long_sql})", in_long)
  pair.call("id = ANY(ARRAY[<#{long.size} elements>]) (the array spelling)",
            "id = ANY(ARRAY[#{long_sql}])", "id + 0 IN (#{long_sql})", in_long)
  not_long = flat.call(rows.reject { |id, _v, _w| long.include?(id) })
  pair.call("id NOT IN (<#{long.size} elements>), clipped below the filler",
            "id NOT IN (#{long_sql}) AND id < #{FILLER_BASE}",
            "id + 0 NOT IN (#{long_sql}) AND id + 0 < #{FILLER_BASE}", not_long)

  # Maintenance under the metamorphic relation: a PK IN-list UPDATE (the point-set DML path) then a PK
  # IN-list DELETE change the state; the optimized and full-scan re-queries must keep agreeing with the
  # by-construction rows.
  bump = three.first(2)
  rows = rows.map { |id, v, w| bump.include?(id) ? [id, v, w + 1000] : [id, v, w] }
  stmt(out, "UPDATE t SET w = w + 1000 WHERE id IN (#{bump.join(', ')})")
  pair.call("id IN (#{three.join(', ')}) after UPDATE of #{bump.join(', ')}",
            "id IN (#{three.join(', ')})", "id + 0 IN (#{three.join(', ')})", in_pk.call(three))

  victim = three.last
  rows = rows.reject { |id, _v, _w| id == victim }
  stmt(out, "DELETE FROM t WHERE id = #{victim} OR id = #{absent}")
  pair.call("id IN (#{three.join(', ')}) after DELETE of #{victim}",
            "id IN (#{three.join(', ')})", "id + 0 IN (#{three.join(', ')})", in_pk.call(three))

  out.join("\n") + "\n"
end

# --- scenario: canonical interval-set algebra --------------------------------------------------
def gen_interval_set(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(-100..100)] }
  lo, hi = ids.sample(2, random: rng).sort
  cut = ids.sample(random: rng)
  points = ids.sample(4, random: rng).sort
  flat = ->(rs) { rs.flat_map { |id, v| [id.to_s, v.to_s] } }

  out = header(seed, INTERVAL_SET_REQ, "canonical interval-set algebra")
  values = rows.map { |id, v| "(#{id}, #{v})" }.join(', ')
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{values}")
  filler(out, "t", "#{FILLER_BASE} + g, 0")

  union = rows.select { |id, _v| id <= lo || id >= hi }
  out << "# disjoint/overlapping range union, clipped below the filler"
  q(out, "II", "SELECT id, v FROM t WHERE (id <= #{lo} OR id >= #{hi}) AND id < #{FILLER_BASE} ORDER BY id", flat.call(union))
  q(out, "II", "SELECT id, v FROM t WHERE (id + 0 <= #{lo} OR id + 0 >= #{hi}) AND id + 0 < #{FILLER_BASE} ORDER BY id", flat.call(union))

  inter = rows.select { |id, _v| points.include?(id) && id > cut }
  list = points.join(', ')
  out << "# point set intersected with a range"
  q(out, "II", "SELECT id, v FROM t WHERE id IN (#{list}) AND id > #{cut} ORDER BY id", flat.call(inter))
  q(out, "II", "SELECT id, v FROM t WHERE id + 0 IN (#{list}) AND id + 0 > #{cut} ORDER BY id", flat.call(inter))

  stmt(out, "CREATE TABLE t_scan (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t_scan VALUES #{values}")
  filler(out, "t_scan", "#{FILLER_BASE} + g, 0")
  stmt(out, "UPDATE t SET v = v + 1000 WHERE (id <= #{lo} OR id >= #{hi}) AND id < #{FILLER_BASE}")
  stmt(out, "UPDATE t_scan SET v = v + 1000 WHERE (id + 0 <= #{lo} OR id + 0 >= #{hi}) AND id + 0 < #{FILLER_BASE}")
  updated = rows.map { |id, v| [id, id <= lo || id >= hi ? v + 1000 : v] }
  out << "# canonical and full-scan mutation end states"
  q(out, "II", "SELECT id, v FROM t WHERE id < #{FILLER_BASE} ORDER BY id", flat.call(updated))
  q(out, "II", "SELECT id, v FROM t_scan WHERE id < #{FILLER_BASE} ORDER BY id", flat.call(updated))

  out.join("\n") + "\n"
end

# --- scenario: `key = ANY(array)` point sets ----------------------------------------------------
def gen_any_array(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_v = ids.sample(random: rng)
  rows = ids.map { |id| [id, id == null_v ? nil : rng.rand(0..4), rng.rand(-50..50)] }
  flat = ->(rs) { rs.flat_map { |id, _v, w| [id.to_s, w.to_s] } }
  by_id = ->(set) { flat.call(rows.select { |id, _v, _w| set.include?(id) }) }

  out = header(seed, ANY_ARRAY_REQ, "key = ANY(array) point sets (one point per element vs full scan)")
  values = rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{values}")
  filler(out, "t", "#{FILLER_BASE} + g, -1, 0")
  stmt(out, "CREATE INDEX t_v_idx ON t (v)")

  # The bare key lowers to point probes; `+ 0` makes the left operand an expression, so it full-scans.
  pair = lambda do |title, key, array, exp, extra = ""|
    out << "# #{title}"
    q(out, "II", "SELECT id, w FROM t WHERE #{key} = ANY(#{array})#{extra.gsub('KEY', key)} ORDER BY id", exp)
    q(out, "II", "SELECT id, w FROM t WHERE #{key} + 0 = ANY(#{array})#{extra.gsub('KEY', "#{key} + 0")} ORDER BY id", exp)
  end

  pick = ids.sample(4, random: rng)
  absent = ((1..40).to_a - ids).sample(random: rng)
  elems = (pick + [absent, pick[0]]).shuffle(random: rng)
  pair.call("constructor with an absent key and a duplicate", "id", "ARRAY[#{elems.join(', ')}]", by_id.call(pick))
  pair.call("cast array literal", "id", "'{#{pick.first(2).join(',')}}'::i32[]", by_id.call(pick.first(2)))
  pair.call("NULL element", "id", "ARRAY[#{pick[0]}, NULL, #{pick[1]}]", by_id.call(pick.first(2)))
  pair.call("multidimensional array", "id", "'{{#{pick[0]},#{pick[1]}},{#{pick[2]},#{absent}}}'::i32[]",
            by_id.call(pick.first(3)))
  pair.call("empty array", "id", "'{}'::i32[]", [])
  pair.call("promoted i64 elements, one beyond i32", "id", "'{#{pick[0]},#{pick[1]},3000000000}'::i64[]",
            by_id.call(pick.first(2)))
  pair.call("promoted decimal elements, one fractional", "id",
            "'{#{pick[0]}.0,#{pick[1]}.5,#{pick[2]}}'::decimal[]", by_id.call([pick[0], pick[2]]))

  # An uncorrelated membership subquery is a point source once folded; `id + 0` full-scans.
  stmt(out, "CREATE TABLE src (k i32, kw i64)")
  stmt(out, "INSERT INTO src VALUES #{(pick.first(3) + [absent, nil]).map { |k| k.nil? ? '(NULL, NULL)' : "(#{k}, #{k})" }.join(', ')}")
  out << "# IN (SELECT ...) and a promoted = ANY (SELECT ...)"
  q(out, "II", "SELECT id, w FROM t WHERE id IN (SELECT k FROM src) ORDER BY id", by_id.call(pick.first(3)))
  q(out, "II", "SELECT id, w FROM t WHERE id + 0 IN (SELECT k FROM src) ORDER BY id", by_id.call(pick.first(3)))
  q(out, "II", "SELECT id, w FROM t WHERE id = ANY(SELECT kw FROM src) ORDER BY id", by_id.call(pick.first(3)))
  q(out, "II", "SELECT id, w FROM t WHERE id + 0 = ANY(SELECT kw FROM src) ORDER BY id", by_id.call(pick.first(3)))

  other = (ids - pick).sample(random: rng)
  out << "# an ANY disjunct beside a same-key equality"
  q(out, "II", "SELECT id, w FROM t WHERE id = ANY(ARRAY[#{pick[0]}, #{pick[1]}]) OR id = #{other} ORDER BY id",
    by_id.call([pick[0], pick[1], other]))
  q(out, "II", "SELECT id, w FROM t WHERE id + 0 = ANY(ARRAY[#{pick[0]}, #{pick[1]}]) OR id + 0 = #{other} ORDER BY id",
    by_id.call([pick[0], pick[1], other]))

  # A decimal key holds each id at a varying display scale; integer elements are points of it.
  scaled = ->(id) { id % 3 == 0 ? id.to_s : "#{id}.#{'0' * (id % 3)}" }
  stmt(out, "CREATE TABLE td (id decimal PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO td VALUES #{rows.map { |id, _v, w| "(#{scaled.call(id)}, #{w})" }.join(', ')}")
  filler(out, "td", "CAST(#{FILLER_BASE} + g AS decimal), 0")
  out << "# integer elements against a decimal key"
  td_exp = rows.select { |id, _v, _w| pick.first(2).include?(id) }.flat_map { |id, _v, w| [scaled.call(id), w.to_s] }
  q(out, "DI", "SELECT id, w FROM td WHERE id = ANY('{#{pick[0]},#{pick[1]},#{absent}}'::i32[]) ORDER BY id", td_exp)
  q(out, "DI", "SELECT id, w FROM td WHERE id + 0 = ANY('{#{pick[0]},#{pick[1]},#{absent}}'::i32[]) ORDER BY id", td_exp)

  # The float pair: f32 elements widen exactly to f64 key points, and f64 elements narrow to f32 key
  # points only when exact (0.1 equals neither key). Each id/4 is exact in both widths.
  quarter = ->(id) { (id / 4.0).to_s }
  stmt(out, "CREATE TABLE tf (id f64 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO tf VALUES #{rows.map { |id, _v, w| "(#{quarter.call(id)}, #{w})" }.join(', ')}")
  filler(out, "tf", "CAST(#{FILLER_BASE} + g AS f64), 0")
  stmt(out, "CREATE TABLE tf32 (id f32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO tf32 VALUES #{rows.map { |id, _v, w| "(#{quarter.call(id)}, #{w})" }.join(', ')}")
  filler(out, "tf32", "CAST(#{FILLER_BASE} + g AS f32), 0")
  f_elems = "#{quarter.call(pick[0])},#{quarter.call(pick[1])},#{quarter.call(absent)},0.1"
  f_exp = rows.select { |id, _v, _w| pick.first(2).include?(id) }.map { |_id, _v, w| w.to_s }
  out << "# an f32[] against an f64 key, and an f64[] against an f32 key"
  q(out, "I", "SELECT w FROM tf WHERE id = ANY('{#{f_elems}}'::f32[]) ORDER BY id", f_exp)
  q(out, "I", "SELECT w FROM tf WHERE id + 0 = ANY('{#{f_elems}}'::f32[]) ORDER BY id", f_exp)
  q(out, "I", "SELECT w FROM tf32 WHERE id = ANY('{#{f_elems}}'::f64[]) ORDER BY id", f_exp)
  q(out, "I", "SELECT w FROM tf32 WHERE id + 0 = ANY('{#{f_elems}}'::f64[]) ORDER BY id", f_exp)

  out << "# mixed-width membership subqueries use the same point conversion as arrays"
  stmt(out, "CREATE TABLE fp (lo f32, hi f64)")
  stmt(out, "INSERT INTO fp VALUES #{f_elems.split(',').map { |x| "(#{x}, #{x})" }.join(', ')}, (NULL, NULL)")
  ["id", "id + 0"].each do |key|
    q(out, "I", "SELECT w FROM tf WHERE #{key} IN (SELECT lo FROM fp) ORDER BY id", f_exp)
    q(out, "I", "SELECT w FROM tf32 WHERE #{key} = ANY (SELECT hi FROM fp) ORDER BY id", f_exp)
  end

  cut = pick.sort[1]
  pair.call("a range clip", "id", "ARRAY[#{pick.join(', ')}]", by_id.call(pick.select { |id| id > cut }), " AND KEY > #{cut}")
  pair.call("an ANY under an AND leaf of an OR", "id", "ARRAY[#{pick.join(', ')}]",
            by_id.call((pick.select { |id| id > cut } + [other]).uniq), " AND KEY > #{cut} OR KEY = #{other}")

  vals = rows.map { |_id, v, _w| v }.compact.uniq.sample(2, random: rng)
  vals = [0, 1] if vals.size < 2
  pair.call("secondary index", "v", "ARRAY[#{vals.join(', ')}, NULL]",
            flat.call(rows.select { |_id, v, _w| vals.include?(v) }))

  stmt(out, "CREATE TABLE t_scan (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t_scan VALUES #{values}")
  filler(out, "t_scan", "#{FILLER_BASE} + g, -1, 0")
  bump = pick.first(3)
  stmt(out, "UPDATE t SET w = w + 1000 WHERE id = ANY(ARRAY[#{bump.join(', ')}, #{absent}])")
  stmt(out, "UPDATE t_scan SET w = w + 1000 WHERE id + 0 = ANY(ARRAY[#{bump.join(', ')}, #{absent}])")
  updated = rows.map { |id, v, w| [id, v, bump.include?(id) ? w + 1000 : w] }
  out << "# point-set and full-scan mutation end states"
  q(out, "II", "SELECT id, w FROM t WHERE id < #{FILLER_BASE} ORDER BY id", flat.call(updated))
  q(out, "II", "SELECT id, w FROM t_scan WHERE id < #{FILLER_BASE} ORDER BY id", flat.call(updated))

  out.join("\n") + "\n"
end

# --- scenario: uncorrelated subqueries folded once inside bodies ----------------------------------
# A key-bound `IN (SELECT …)` / `= ANY (SELECT …)` inside a derived-table, view, CTE, or LATERAL body
# runs when the body's block is set up, so the body's scan probes the subquery's values (cost.md §3
# "Subqueries"); writing the key as `id + 0` makes the same body full-scan. A scalar subquery in a
# body runs once for the statement. Every optimized form must match its full-scan twin and the
# by-construction rows.
def gen_body_fold(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(20, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(-50..50)] }
  picks = ids.sample(4, random: rng) + [((1..60).to_a - ids).sample(random: rng)]
  out = header(seed, BODY_FOLD_REQ, "uncorrelated subqueries folded once inside derived / view / CTE / LATERAL bodies")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, w| "(#{id}, #{w})" }.join(', ')}")
  stmt(out, "CREATE TABLE pick (k i32)")
  stmt(out, "INSERT INTO pick VALUES #{(picks + [nil]).map { |k| k.nil? ? '(NULL)' : "(#{k})" }.join(', ')}")
  hit = rows.select { |id, _w| picks.include?(id) }
  flat = ->(rs) { rs.flat_map { |id, w| [id.to_s, w.to_s] } }

  forms = lambda do |key|
    {
      "derived table" => "SELECT d.id, d.w FROM (SELECT id, w FROM t WHERE #{key} IN (SELECT k FROM pick)) AS d ORDER BY d.id",
      "inlined CTE" => "WITH c AS (SELECT id, w FROM t WHERE #{key} = ANY (SELECT k FROM pick)) SELECT id, w FROM c ORDER BY id",
      "materialized CTE" => "WITH c AS MATERIALIZED (SELECT id, w FROM t WHERE #{key} IN (SELECT k FROM pick)) " \
                            "SELECT id, w FROM c ORDER BY id",
    }
  end
  opt = forms.call("id")
  ref = forms.call("id + 0")
  opt.each_key do |name|
    out << "# #{name}"
    q(out, "II", opt[name], flat.call(hit))
    q(out, "II", ref[name], flat.call(hit))
  end

  stmt(out, "CREATE VIEW v_opt AS SELECT id, w FROM t WHERE id IN (SELECT k FROM pick)")
  stmt(out, "CREATE VIEW v_ref AS SELECT id, w FROM t WHERE id + 0 IN (SELECT k FROM pick)")
  out << "# a view body"
  q(out, "II", "SELECT id, w FROM v_opt ORDER BY id", flat.call(hit))
  q(out, "II", "SELECT id, w FROM v_ref ORDER BY id", flat.call(hit))

  # A LATERAL body runs per outer row; its key-bound subquery runs once.
  stmt(out, "CREATE TABLE o (n i32 PRIMARY KEY)")
  outs = [0, 15, 30, 45]
  stmt(out, "INSERT INTO o VALUES #{outs.map { |n| "(#{n})" }.join(', ')}")
  lat = outs.flat_map { |n| hit.select { |id, _w| id > n }.map { |id, w| [n, id, w] } }
  lat_exp = lat.flat_map { |r| r.map(&:to_s) }
  out << "# a LATERAL body"
  q(out, "III", "SELECT o.n, l.id, l.w FROM o, LATERAL (SELECT id, w FROM t WHERE id IN (SELECT k FROM pick) " \
                "AND id > o.n) AS l ORDER BY o.n, l.id", lat_exp)
  q(out, "III", "SELECT o.n, l.id, l.w FROM o, LATERAL (SELECT id, w FROM t WHERE id + 0 IN (SELECT k FROM pick) " \
                "AND id > o.n) AS l ORDER BY o.n, l.id", lat_exp)

  # A scalar subquery in a body's select list, folded once, against its literal value.
  mx = picks.max
  out << "# a scalar subquery in a derived body's select list"
  q(out, "II", "SELECT d.id, d.m FROM (SELECT id, (SELECT max(k) FROM pick) AS m FROM t) AS d ORDER BY d.id",
    rows.flat_map { |id, _w| [id.to_s, mx.to_s] })
  q(out, "II", "SELECT d.id, d.m FROM (SELECT id, #{mx} AS m FROM t) AS d ORDER BY d.id",
    rows.flat_map { |id, _w| [id.to_s, mx.to_s] })

  # Only the independent operand can fold. The local CTE changes with the outer row.
  exp = rows.flat_map { |id, _w| [id.to_s, (id + mx).to_s] }
  q(out, "II", "SELECT t.id, (WITH c AS (SELECT t.id AS n) SELECT (SELECT n FROM c) + " \
               "(SELECT max(k) FROM pick)) FROM t ORDER BY t.id", exp)
  q(out, "II", "SELECT id, id + #{mx} FROM t ORDER BY id", exp)
  out.join("\n") + "\n"
end

# --- scenario: INSERT ... VALUES slot subqueries planned with bound values -------------------------
# A subquery in a VALUES slot is planned during resolution, so a bound value restarts it in a custom
# frame (estimator.md §6.1): over a skewed, indexed, analyzed column the bound form may plan a
# different scan than the generic estimate would. The bound slot, its literal twin, and a `c + 0`
# twin (which never uses the index) must insert the rows computed here.
def gen_values_slot_params(seed)
  rng = Random.new(seed)
  rows = (1..200).map { |id| [id, rng.rand < 0.85 ? 1 : rng.rand(2..400), rng.rand(-100..100)] }
  out = header(seed, VALUES_SLOT_PARAMS_REQ, "INSERT ... VALUES slot subqueries (bound vs literal vs full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, c i32, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r.join(', ')})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_c ON t (c)")
  stmt(out, "ANALYZE t")
  stmt(out, "CREATE TABLE dst (r i32 PRIMARY KEY, n i64, m i32)")
  present = rows.map { |_id, c, _v| c }.uniq - [1]
  picks = [1, present.sample(random: rng), present.sample(random: rng), 401, nil]
  exp = []
  r = 0
  picks.each do |k|
    hit = k.nil? ? [] : rows.select { |_id, c, _v| c == k }
    n = hit.size
    m = hit.map { |_id, _c, v| v }.min
    lit = k.nil? ? "NULL" : k.to_s
    [["c = $1", true], ["c = #{lit}", false], ["c + 0 = #{lit}", false]].each do |key, bound|
      r += 1
      out << "# params: #{lit}" if bound
      stmt(out, "INSERT INTO dst VALUES (#{r}, (SELECT count(*) FROM t WHERE #{key}), " \
                "(SELECT min(v) FROM t WHERE #{key}))")
      exp.concat([r.to_s, n.to_s, m.nil? ? "NULL" : m.to_s])
    end
  end
  q(out, "III", "SELECT r, n, m FROM dst ORDER BY r", exp)
  out.join("\n") + "\n"
end

# --- scenario: priced PK point descents ---------------------------------------------------------
def gen_pk_point_descent(seed)
  rng = Random.new(seed)
  # A multi-leaf table (its sampled rows plus filler) whose PK descents charge index_fetch and still
  # beat a full scan, and a one-leaf table whose descents charge none (cost.md §3 "index_fetch"): the
  # same predicates take a priced descent on one and an unpriced one on the other.
  big = (1..2000).to_a.sample(rng.rand(150..300), random: rng).sort.map { |id| [id, rng.rand(-500..500)] }
  tiny = (1..20).to_a.sample(rng.rand(4..10), random: rng).sort.map { |id| [id, rng.rand(-500..500)] }
  out = header(seed, PK_POINT_DESCENT_REQ, "priced PK point descents (point / set / INL / correlated vs full scan)")
  [["big", big], ["tiny", tiny]].each do |name, rows|
    stmt(out, "CREATE TABLE #{name} (id i32 PRIMARY KEY, w i32)")
    stmt(out, "INSERT INTO #{name} VALUES #{rows.map { |id, w| "(#{id}, #{w})" }.join(', ')}")
  end
  filler(out, "big", "#{FILLER_BASE} + g, 0")
  state = { "big" => big, "tiny" => tiny }
  flat = ->(rs) { rs.flat_map { |id, w| [id.to_s, w.to_s] } }
  pair = lambda do |title, name, opt, scan, keys|
    exp = flat.call(state[name].select { |id, _w| keys.include?(id) })
    out << "# #{title} on #{name}"
    q(out, "II", "SELECT id, w FROM #{name} WHERE #{opt} ORDER BY id", exp)
    out << "# full scan (+0 defeats the bound) — MUST match"
    q(out, "II", "SELECT id, w FROM #{name} WHERE #{scan} ORDER BY id", exp)
  end
  sweep = lambda do |name|
    ids = state[name].map(&:first)
    domain = name == "big" ? (1..2000).to_a : (1..20).to_a
    absent = (domain - ids).sample(random: rng)
    k = ids.sample(random: rng)
    set = ids.sample(3, random: rng) + [absent]
    run = ids.sample(random: rng)
    adjacent = [run, run + 1, run + 2] # adjacent points merge into one range
    # Without ORDER BY the bare-column gather can use a singleton lane.
    # Probe both edges and the gaps outside them as well as a random miss.
    [k, absent, ids.first, ids.last, ids.first - 1, ids.last + 1].uniq.each do |point|
      expected = state[name].filter_map { |id, w| w.to_s if id == point }
      q(out, "I", "SELECT w FROM #{name} WHERE id=#{point}", expected)
      q(out, "I", "SELECT w FROM #{name} WHERE id+0=#{point}", expected)
    end
    pair.call("id = #{k}", name, "id = #{k}", "id + 0 = #{k}", [k])
    pair.call("id = #{absent} (absent)", name, "id = #{absent}", "id + 0 = #{absent}", [absent])
    pair.call("IN-list", name, "id IN (#{set.join(', ')})", "id + 0 IN (#{set.join(', ')})", set)
    pair.call("= ANY(ARRAY)", name, "id = ANY(ARRAY[#{set.join(', ')}])", "id + 0 IN (#{set.join(', ')})", set)
    pair.call("arithmetic endpoints", name, "id >= #{run} AND id <= #{run}+2", "id+0 >= #{run} AND id+0 <= #{run + 2}", adjacent)
    pair.call("adjacent points", name, "id IN (#{adjacent.join(', ')})", "id + 0 IN (#{adjacent.join(', ')})", adjacent)
    pair.call("OR with a NULL arm", name, "id = #{k} OR id = NULL", "id + 0 = #{k}", [k])
    # A LIMIT that stops a point set early.
    lim = set.select { |x| ids.include?(x) }.sort.first(2)
    out << "# IN-list LIMIT 2 on #{name}"
    exp = flat.call(state[name].select { |id, _w| lim.include?(id) })
    q(out, "II", "SELECT id, w FROM #{name} WHERE id IN (#{set.join(', ')}) ORDER BY id LIMIT 2", exp)
    q(out, "II", "SELECT id, w FROM #{name} WHERE id + 0 IN (#{set.join(', ')}) ORDER BY id LIMIT 2", exp)
    set
  end
  sets = { "big" => sweep.call("big"), "tiny" => sweep.call("tiny") }

  # Probes from an outer relation: an index nested loop (INNER and LEFT) and a correlated subquery,
  # each against its `+ 0` twin that cannot probe the PK.
  probe = (big.map(&:first).sample(4, random: rng) + [2001, 2002]).uniq.sort
  stmt(out, "CREATE TABLE p (k i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO p VALUES #{probe.map { |x| "(#{x})" }.join(', ')}")
  bw = big.to_h
  inner = probe.select { |x| bw.key?(x) }.flat_map { |x| [x.to_s, bw[x].to_s] }
  left = probe.flat_map { |x| [x.to_s, bw.key?(x) ? bw[x].to_s : "NULL"] }
  ["t.id = p.k", "t.id + 0 = p.k"].each do |on|
    q(out, "II", "SELECT p.k, t.w FROM p JOIN big t ON #{on} ORDER BY p.k", inner)
    q(out, "II", "SELECT p.k, t.w FROM p LEFT JOIN big t ON #{on} ORDER BY p.k", left)
    q(out, "II", "SELECT p.k, (SELECT t.w FROM big t WHERE #{on}) FROM p ORDER BY p.k", left)
  end

  # A composite PK tuple set: every member a point, so each tuple is one descent.
  crow = (1..30).flat_map { |a| (1..8).map { |b| [a, b, rng.rand(-500..500)] } }
  stmt(out, "CREATE TABLE cp (a i32, b i32, w i32, PRIMARY KEY (a, b))")
  stmt(out, "INSERT INTO cp VALUES #{crow.map { |r| "(#{r.join(', ')})" }.join(', ')}")
  as = (1..31).to_a.sample(2, random: rng)
  bs = (1..9).to_a.sample(2, random: rng)
  cexp = crow.select { |a, b, _w| as.include?(a) && bs.include?(b) }.sort.flat_map { |r| r.map(&:to_s) }
  q(out, "III", "SELECT a, b, w FROM cp WHERE a IN (#{as.join(', ')}) AND b IN (#{bs.join(', ')}) ORDER BY a, b", cexp)
  q(out, "III", "SELECT a, b, w FROM cp WHERE a + 0 IN (#{as.join(', ')}) AND b IN (#{bs.join(', ')}) ORDER BY a, b", cexp)

  # PK-point DML: an IN-list UPDATE and a point DELETE, then the end state through both forms.
  %w[big tiny].each do |name|
    set = sets[name]
    upd = set.first(2)
    state[name] = state[name].map { |id, w| upd.include?(id) ? [id, w + 1000] : [id, w] }
    stmt(out, "UPDATE #{name} SET w = w + 1000 WHERE id IN (#{upd.join(', ')})")
    gone = set[2]
    state[name] = state[name].reject { |id, _w| id == gone }
    stmt(out, "DELETE FROM #{name} WHERE id = #{gone}")
    pair.call("IN-list after DML", name, "id IN (#{set.join(', ')})", "id + 0 IN (#{set.join(', ')})", set)
    out << "# whole table after DML on #{name}"
    q(out, "II", "SELECT id, w FROM #{name} WHERE id < #{FILLER_BASE} ORDER BY id", flat.call(state[name]))
  end
  out.join("\n") + "\n"
end

# --- scenario: composite-PK tuple interval sets -------------------------------------------------
def gen_composite_key_set(seed)
  rng = Random.new(seed)
  rows = (1..4).flat_map do |t|
    (1..20).to_a.sample(8, random: rng).sort.map { |id| [t, id, rng.rand(-50..50)] }
  end
  flat = ->(rs) { rs.flat_map { |t, id, w| [t.to_s, id.to_s, w.to_s] } }
  where = ->(&blk) { flat.call(rows.select { |t, id, _w| blk.call(t, id) }) }

  out = header(seed, COMPOSITE_KEY_SET_REQ, "composite-PK tuple interval sets vs full scan")
  values = rows.map { |t, id, w| "(#{t}, #{id}, #{w})" }.join(', ')
  stmt(out, "CREATE TABLE c (t i32, id i32, w i32, PRIMARY KEY (t, id))")
  stmt(out, "INSERT INTO c VALUES #{values}")
  filler(out, "c", "#{FILLER_BASE} + g, 1, 0")

  # The bare members lower to a tuple set; `{T}`/`{I}` spelled `t + 0`/`id + 0` full-scans.
  pair = lambda do |title, pred, exp|
    out << "# #{title}"
    q(out, "III", "SELECT t, id, w FROM c WHERE #{pred.gsub('{T}', 't').gsub('{I}', 'id')} ORDER BY t, id", exp)
    q(out, "III", "SELECT t, id, w FROM c WHERE #{pred.gsub('{T}', '(t + 0)').gsub('{I}', '(id + 0)')} ORDER BY t, id", exp)
  end

  ts = (1..4).to_a.sample(2, random: rng).sort
  t1 = ts[0]
  present = rows.select { |t, _id, _w| t == t1 }.map { |_t, id, _w| id }
  absent = ((1..20).to_a - present).sample(random: rng)
  picks = present.sample(3, random: rng)
  elems = (picks + [absent, picks[0]]).shuffle(random: rng)
  pair.call("equality then an array with an absent element and a duplicate",
            "{T} = #{t1} AND {I} = ANY(ARRAY[#{elems.join(', ')}])",
            where.call { |t, id| t == t1 && elems.include?(id) })
  ids = (1..20).to_a.sample(4, random: rng)
  pair.call("cartesian product of two IN sets", "{T} IN (#{ts.join(', ')}) AND {I} IN (#{ids.join(', ')})",
            where.call { |t, id| ts.include?(t) && ids.include?(id) })
  k = rng.rand(1..20)
  pair.call("a leading array and a trailing equality", "{T} = ANY(ARRAY[#{ts.join(', ')}, NULL]) AND {I} = #{k}",
            where.call { |t, id| ts.include?(t) && id == k })
  pair.call("a leading set alone (prefix ranges)", "{T} IN (#{ts.join(', ')})",
            where.call { |t, _id| ts.include?(t) })
  lo = rng.rand(5..15)
  pair.call("a final range member", "{T} IN (#{ts.join(', ')}) AND {I} >= #{lo}",
            where.call { |t, id| ts.include?(t) && id >= lo })
  a, b = [rng.rand(1..10), rng.rand(11..20)]
  pair.call("a final range union", "{T} = #{t1} AND ({I} < #{a} OR {I} > #{b})",
            where.call { |t, id| t == t1 && (id < a || id > b) })
  pair.call("a clipped point set", "{T} = #{t1} AND {I} IN (#{ids.join(', ')}) AND {I} > #{ids.min}",
            where.call { |t, id| t == t1 && ids.include?(id) && id > ids.min })
  pair.call("an empty array", "{T} IN (#{ts.join(', ')}) AND {I} = ANY('{}'::i32[])", [])
  i1 = picks[0]
  pair.call("a leading equality beside an OR holding a range",
            "{T} = #{t1} AND ({T} = #{ts[1]} OR {T} > #{a - 6}) AND {I} IN (#{ids.join(', ')})",
            where.call { |t, id| t == t1 && t > a - 6 && ids.include?(id) })
  pair.call("a trailing equality beside an OR holding a range",
            "{T} = #{t1} AND {I} = #{i1} AND ({I} < #{a} OR {I} >= #{lo})",
            where.call { |t, id| t == t1 && id == i1 && (id < a || id >= lo) })

  stmt(out, "CREATE TABLE c_scan (t i32, id i32, w i32, PRIMARY KEY (t, id))")
  stmt(out, "INSERT INTO c_scan VALUES #{values}")
  filler(out, "c_scan", "#{FILLER_BASE} + g, 1, 0")
  stmt(out, "UPDATE c SET w = w + 1000 WHERE t IN (#{ts.join(', ')}) AND id = ANY(ARRAY[#{ids.join(', ')}])")
  stmt(out, "UPDATE c_scan SET w = w + 1000 WHERE t + 0 IN (#{ts.join(', ')}) AND id + 0 = ANY(ARRAY[#{ids.join(', ')}])")
  updated = rows.map { |t, id, w| [t, id, ts.include?(t) && ids.include?(id) ? w + 1000 : w] }
  out << "# tuple-set and full-scan mutation end states"
  q(out, "III", "SELECT t, id, w FROM c WHERE t < #{FILLER_BASE} ORDER BY t, id", flat.call(updated))
  q(out, "III", "SELECT t, id, w FROM c_scan WHERE t < #{FILLER_BASE} ORDER BY t, id", flat.call(updated))

  out.join("\n") + "\n"
end

# --- scenario: multi-column secondary-index tuple interval sets ---------------------------------
def gen_index_key_set(seed)
  rng = Random.new(seed)
  # Each (t, k) holds one or two rows, so an index probe's prefix range may fetch several.
  rows = []
  (1..4).each do |t|
    (1..30).to_a.sample(18, random: rng).sort.each do |k|
      rng.rand(1..2).times { rows << [rows.size + 1, t, k, %w[a b c].sample(random: rng), rng.rand(-50..50)] }
    end
  end
  flat = ->(rs) { rs.flat_map { |id, t, k, s, w| [id.to_s, t.to_s, k.to_s, s, w.to_s] } }
  where = ->(&blk) { flat.call(rows.select { |_id, t, k, s, _w| blk.call(t, k, s) }) }

  out = header(seed, INDEX_KEY_SET_REQ, "multi-column secondary-index tuple interval sets vs full scan")
  values = rows.map { |id, t, k, s, w| "(#{id}, #{t}, #{k}, '#{s}', #{w})" }.join(', ')
  stmt(out, "CREATE TABLE x (id i32 PRIMARY KEY, t i32, k i32, s text, w i32)")
  stmt(out, "INSERT INTO x VALUES #{values}")
  stmt(out, "CREATE INDEX x_tk ON x (t, k)")
  stmt(out, "CREATE INDEX x_tsk ON x (t, s, k)")
  stmt(out, "CREATE INDEX x_sk ON x (s, k)")
  stmt(out, "ANALYZE x")

  # The bare columns lower to an index tuple set; `{T}`/`{K}`/`{S}` spelled `col + 0` (or `s || ''`)
  # full-scans.
  pair = lambda do |title, pred, exp|
    out << "# #{title}"
    bare = pred.gsub('{T}', 't').gsub('{K}', 'k').gsub('{S}', 's')
    scan = pred.gsub('{T}', '(t + 0)').gsub('{K}', '(k + 0)').gsub('{S}', "(s || '')")
    q(out, "IIITI", "SELECT id, t, k, s, w FROM x WHERE #{bare} ORDER BY id", exp)
    q(out, "IIITI", "SELECT id, t, k, s, w FROM x WHERE #{scan} ORDER BY id", exp)
  end

  ts = (1..4).to_a.sample(2, random: rng).sort
  t1 = ts[0]
  present = rows.select { |_id, t, _k, _s, _w| t == t1 }.map { |_id, _t, k, _s, _w| k }.uniq
  absent = ((1..30).to_a - present).sample(random: rng)
  picks = present.sample(3, random: rng)
  elems = (picks + [absent, picks[0]]).shuffle(random: rng)
  pair.call("equality then an array with an absent element and a duplicate",
            "{T} = #{t1} AND {K} = ANY(ARRAY[#{elems.join(', ')}])",
            where.call { |t, k, _s| t == t1 && elems.include?(k) })
  ks = (1..30).to_a.sample(4, random: rng)
  pair.call("cartesian product of two IN sets", "{T} IN (#{ts.join(', ')}) AND {K} IN (#{ks.join(', ')})",
            where.call { |t, k, _s| ts.include?(t) && ks.include?(k) })
  k1 = rng.rand(1..30)
  pair.call("a leading array and a trailing equality", "{T} = ANY(ARRAY[#{ts.join(', ')}, NULL]) AND {K} = #{k1}",
            where.call { |t, k, _s| ts.include?(t) && k == k1 })
  lo = rng.rand(10..25)
  pair.call("a final range member", "{T} IN (#{ts.join(', ')}) AND {K} >= #{lo}",
            where.call { |t, k, _s| ts.include?(t) && k >= lo })
  a, b = [rng.rand(1..12), rng.rand(18..30)]
  pair.call("a final range union", "{T} = #{t1} AND ({K} < #{a} OR {K} > #{b})",
            where.call { |t, k, _s| t == t1 && (k < a || k > b) })
  pair.call("a clipped point set", "{T} = #{t1} AND {K} IN (#{ks.join(', ')}) AND {K} > #{ks.min}",
            where.call { |t, k, _s| t == t1 && ks.include?(k) && k > ks.min })
  s1 = %w[a b c].sample(random: rng)
  pair.call("a text point column between fixed-width ones", "{T} = #{t1} AND {S} = '#{s1}' AND {K} IN (#{ks.join(', ')})",
            where.call { |t, k, s| t == t1 && s == s1 && ks.include?(k) })
  pair.call("a set on the text column", "{T} IN (#{ts.join(', ')}) AND {S} IN ('a', '#{s1}') AND {K} = #{k1}",
            where.call { |t, k, s| ts.include?(t) && ['a', s1].include?(s) && k == k1 })
  pair.call("a final text range after a set", "{T} IN (#{ts.join(', ')}) AND {S} >= '#{s1}'",
            where.call { |t, _k, s| ts.include?(t) && s >= s1 })
  pair.call("a leading text range union", "({S} < 'b' OR {S} > 'b') AND {K} = #{k1}",
            where.call { |_t, k, s| s != 'b' && k == k1 })
  pair.call("an empty array", "{T} IN (#{ts.join(', ')}) AND {K} = ANY('{}'::i32[])", [])
  k2 = picks[0]
  pair.call("a leading equality beside an OR holding a range",
            "{T} = #{t1} AND ({T} = #{ts[1]} OR {T} > #{a - 8}) AND {K} >= #{lo}",
            where.call { |t, k, _s| t == t1 && t > a - 8 && k >= lo })
  pair.call("a trailing equality beside an OR holding a range",
            "{T} = #{t1} AND {K} = #{k2} AND ({K} < #{a} OR {K} >= #{lo})",
            where.call { |t, k, _s| t == t1 && k == k2 && (k < a || k >= lo) })
  pair.call("a text equality beside an OR holding a range", "{S} = '#{s1}' AND ({S} = 'a' OR {S} > 'a') AND {K} = #{k1}",
            where.call { |_t, k, s| s == s1 && k == k1 })

  stmt(out, "CREATE TABLE x_scan (id i32 PRIMARY KEY, t i32, k i32, s text, w i32)")
  stmt(out, "INSERT INTO x_scan VALUES #{values}")
  stmt(out, "UPDATE x SET w = w + 1000 WHERE t IN (#{ts.join(', ')}) AND k = ANY(ARRAY[#{ks.join(', ')}])")
  stmt(out, "UPDATE x_scan SET w = w + 1000 WHERE t + 0 IN (#{ts.join(', ')}) AND k + 0 = ANY(ARRAY[#{ks.join(', ')}])")
  updated = rows.map { |id, t, k, s, w| [id, t, k, s, ts.include?(t) && ks.include?(k) ? w + 1000 : w] }
  out << "# tuple-set and full-scan mutation end states"
  q(out, "IIITI", "SELECT id, t, k, s, w FROM x ORDER BY id", flat.call(updated))
  q(out, "IIITI", "SELECT id, t, k, s, w FROM x_scan ORDER BY id", flat.call(updated))

  out.join("\n") + "\n"
end

# --- scenario: LIMIT streaming over bounded access paths --------------------------------------
def gen_bounded_limit(seed)
  rng = Random.new(seed)
  ids = (1..50).to_a.sample(14, random: rng).sort
  xs = (1..100).to_a.sample(ids.size, random: rng)
  rows = ids.each_with_index.map do |id, i|
    # A small tag domain makes each GIN posting list non-trivial; every row has at least one term.
    [id, xs[i], rng.rand(-100..100), Array.new(rng.rand(1..3)) { rng.rand(0..3) }.uniq]
  end
  flat = ->(rs) { rs.flat_map { |id, x, _v, _tags| [id.to_s, x.to_s] } }

  out = header(seed, BOUNDED_LIMIT_REQ, "LIMIT streaming over bounded access paths")
  values = rows.map { |id, x, v, tags| "(#{id}, #{x}, #{v}, '{#{tags.join(',')}}')" }.join(', ')
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, x i32, v i32, tags i32[])")
  stmt(out, "INSERT INTO t VALUES #{values}")
  stmt(out, "CREATE INDEX t_x_idx ON t (x)")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")

  # A compatible ORDER BY consumes the same secondary index that supplies the range bound. The +0
  # spelling defeats both planner rules but denotes the same total order because x is distinct.
  sx = rows.sort_by { |_id, x, _v, _tags| x }
  lo, hi = sx.values_at(2, sx.size - 3).map { |r| r[1] }.sort
  admitted = sx.select { |_id, x, _v, _tags| x.between?(lo, hi) }
  k = rng.rand(2..4)
  off = rng.rand(0..2)
  expected = admitted[off, k] || []
  out << "# compatible ordered secondary-index bound"
  q(out, "II", "SELECT id, x FROM t WHERE x BETWEEN #{lo} AND #{hi} ORDER BY x LIMIT #{k} OFFSET #{off}", flat.call(expected))
  q(out, "II", "SELECT id, x FROM t WHERE x + 0 BETWEEN #{lo} AND #{hi} ORDER BY x + 0, id LIMIT #{k} OFFSET #{off}", flat.call(expected))

  # The optimized spelling visits disjoint PK intervals sequentially (in reverse here); wrapping the
  # key defeats the interval-set bound and gives the full-scan reference over the same total order.
  low, high = ids.values_at(3, ids.size - 4)
  admitted = rows.select { |id, _x, _v, _tags| id <= low || id >= high }.sort_by { |id, _x, _v, _tags| -id }
  off = rng.rand(0..2)
  expected = admitted[off, k] || []
  out << "# reverse PK interval-set window"
  q(out, "II", "SELECT id, x FROM t WHERE id <= #{low} OR id >= #{high} ORDER BY id DESC LIMIT #{k} OFFSET #{off}", flat.call(expected))
  q(out, "II", "SELECT id, x FROM t WHERE id + 0 <= #{low} OR id + 0 >= #{high} ORDER BY id + 0 DESC LIMIT #{k} OFFSET #{off}", flat.call(expected))

  # GIN gathers the complete posting list but may stop candidate row lookups at the window. The
  # contained-by spelling is equivalent and intentionally not GIN-accelerated.
  term = rows.flat_map { |_id, _x, _v, tags| tags }.sample(random: rng)
  admitted = rows.select { |_id, _x, _v, tags| tags.include?(term) }.sort_by(&:first)
  off = [rng.rand(0..1), [admitted.size - 1, 0].max].min
  expected = admitted[off, k] || []
  out << "# GIN gather with a bounded PK-ordered result window"
  q(out, "II", "SELECT id, x FROM t WHERE tags @> ARRAY[#{term}]::i32[] ORDER BY id LIMIT #{k} OFFSET #{off}", flat.call(expected))
  q(out, "II", "SELECT id, x FROM t WHERE ARRAY[#{term}]::i32[] <@ COALESCE(tags, tags) ORDER BY id LIMIT #{k} OFFSET #{off}", flat.call(expected))

  out.join("\n") + "\n"
end

# --- scenario: blocking ORDER BY LIMIT bounded top-k vs DISTINCT-gated full sort -----------------
def gen_topk(seed)
  rng = Random.new(seed)
  ids = (1..80).to_a.sample(18, random: rng).sort
  rows = ids.map do |id|
    a = rng.rand < 0.2 ? nil : rng.rand(-3..3) # deliberate ties + NULLs
    b = rng.rand < 0.2 ? nil : rng.rand(-4..4)
    [id, a, b]
  end
  sqlv = ->(v) { v.nil? ? "NULL" : v.to_s }
  flat = ->(rs) { rs.flat_map { |id, a, b| [id.to_s, sqlv.call(a), sqlv.call(b)] } }

  # a ASC NULLS LAST, b DESC (default NULLS FIRST), id ASC.
  mixed = rows.sort do |x, y|
    c = if x[1].nil? || y[1].nil?
          x[1].nil? == y[1].nil? ? 0 : (x[1].nil? ? 1 : -1)
        else
          x[1] <=> y[1]
        end
    if c.zero?
      c = if x[2].nil? || y[2].nil?
            x[2].nil? == y[2].nil? ? 0 : (x[2].nil? ? -1 : 1)
          else
            y[2] <=> x[2]
          end
    end
    c.zero? ? x[0] <=> y[0] : c
  end

  out = header(seed, TOPK_REQ + %w[types.text ddl.secondary_index query.index_prefix query.order_by_index_backward query.aggregates query.where_eq], "blocking ORDER BY LIMIT bounded top-k")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  values = rows.map { |id, a, b| "(#{id}, #{sqlv.call(a)}, #{sqlv.call(b)})" }.join(', ')
  stmt(out, "INSERT INTO t VALUES #{values}")

  k = rng.rand(2..6)
  off = rng.rand(0..4)
  expected = mixed[off, k] || []
  out << "# mixed direction/NULL/tie top-k versus PK-unique DISTINCT full sort"
  q(out, "III", "SELECT id, a, b FROM t ORDER BY a, b DESC, id LIMIT #{k} OFFSET #{off}", flat.call(expected))
  q(out, "III", "SELECT DISTINCT id, a, b FROM t ORDER BY a, b DESC, id LIMIT #{k} OFFSET #{off}", flat.call(expected))

  # Carry a variable-width payload through selection, including stable ties.
  stmt(out, "CREATE TABLE wide (id i32 PRIMARY KEY, a i32, b i32, s text)")
  values = rows.map { |id, a, b| "(#{id}, #{sqlv.call(a)}, #{sqlv.call(b)}, '#{'x' * id}')" }.join(', ')
  stmt(out, "INSERT INTO wide VALUES #{values}")
  ["", "DISTINCT "].each do |mod|
    q(out, "IIIT", "SELECT #{mod}id, a, b, s FROM wide ORDER BY a, b DESC, id LIMIT #{k} OFFSET #{off}",
      expected.flat_map { |row| flat.call([row]) + ["x" * row.first] })
  end

  # A fixed prefix followed by a nullable integer, with and without index access.
  stmt(out, "CREATE INDEX t_ab ON t (a, b)")
  chosen = rows.filter_map { |_, a, _| a }.first || 0
  group = mixed.select { |_, a, _| a == chosen }
  ["b", "b + 0"].each do |key|
    %w[min max].each do |agg|
      answer = group.filter_map(&:last).public_send(agg)
      q(out, "I", "SELECT #{agg}(#{key}) FROM t WHERE a = #{chosen}", [sqlv.call(answer)])
    end
    q(out, "I", "SELECT id FROM t WHERE a = #{chosen} ORDER BY #{key} DESC, id LIMIT #{k}",
      group.first(k).map { |row| row.first.to_s })
  end

  # The same ordering with a fixed decimal first. Adding zero forces a full value comparison.
  stmt(out, "CREATE TABLE prices (id i32 PRIMARY KEY, d numeric(12,2), b i32)")
  prices = rows.map { |id, a, b| "(#{id}, #{sqlv.call(a && a * 10000)}, #{sqlv.call(b)})" }.join(', ')
  stmt(out, "INSERT INTO prices VALUES #{prices}")
  ids = expected.map { |id, _a, _b| id.to_s }
  q(out, "I", "SELECT id FROM prices ORDER BY d, b DESC, id LIMIT #{k} OFFSET #{off}", ids)
  q(out, "I", "SELECT id FROM prices ORDER BY d + 0, b DESC, id LIMIT #{k} OFFSET #{off}", ids)

  # Expression key: NULL sum sorts last; DESC id is the stable total-order tie-break.
  expr = rows.sort do |x, y|
    xs = x[1].nil? || x[2].nil? ? nil : x[1] + x[2]
    ys = y[1].nil? || y[2].nil? ? nil : y[1] + y[2]
    c = if xs.nil? || ys.nil?
          xs.nil? == ys.nil? ? 0 : (xs.nil? ? 1 : -1)
        else
          xs <=> ys
        end
    c.zero? ? y[0] <=> x[0] : c
  end
  expected = expr[off, k] || []
  flat_expr = ->(rs) do
    rs.flat_map do |id, a, b|
      sum = a.nil? || b.nil? ? nil : a + b
      [id.to_s, sqlv.call(a), sqlv.call(b), sqlv.call(sum)]
    end
  end
  out << "# expression-key top-k versus PK-unique DISTINCT full sort"
  q(out, "IIII", "SELECT id, a, b, a + b AS ord FROM t ORDER BY a + b, id DESC LIMIT #{k} OFFSET #{off}", flat_expr.call(expected))
  q(out, "IIII", "SELECT DISTINCT id, a, b, a + b AS ord FROM t ORDER BY a + b, id DESC LIMIT #{k} OFFSET #{off}", flat_expr.call(expected))

  out << "# LIMIT 0 still runs both pre-sort lanes and yields the same empty result"
  q(out, "III", "SELECT id, a, b FROM t ORDER BY a, id LIMIT 0 OFFSET #{off}", [])
  q(out, "III", "SELECT DISTINCT id, a, b FROM t ORDER BY a, id LIMIT 0 OFFSET #{off}", [])

  out.join("\n") + "\n"
end

# --- scenario: deterministic hash join vs expression-key nested loop -----------------------------
def gen_hash_join(seed)
  rng = Random.new(seed)
  av = (1..40).to_a.sample(9, random: rng).sort.map do |id|
    [id, rng.rand < 0.2 ? nil : rng.rand(0..4), rng.rand(0..2)]
  end
  bv = (51..90).to_a.sample(11, random: rng).sort.map do |id|
    [id, rng.rand < 0.2 ? nil : rng.rand(0..4), rng.rand(0..2)]
  end
  sqlv = ->(v) { v.nil? ? "NULL" : v.to_s }
  inner = av.flat_map do |aid, ak, ax|
    bv.filter_map { |bid, bk, bx| [aid, bid, ax, bx] if !ak.nil? && ak == bk }
  end
  left = av.flat_map do |aid, ak, ax|
    matches = bv.filter_map { |bid, bk, bx| [aid, bid, ax, bx] if !ak.nil? && ak == bk }
    matches.empty? ? [[aid, nil, ax, nil]] : matches
  end
  multi = inner.select { |_aid, _bid, ax, bx| ax == bx }
  flat = ->(rows) { rows.flat_map { |aid, bid, _ax, _bx| [aid.to_s, sqlv.call(bid)] } }

  req = HASH_JOIN_REQ + %w[query.comma_from query.cross_join cast.explicit query.group_by query.group_by_expr query.order_by_expr maintenance.analyze
                           expr.like expr.text_concat types.text types.i64 resource.query_memory
                           resource.cost_metering resource.cost_limit query.order_by_topk query.limit
                           query.offset expr.nullif expr.decimal_arithmetic query.cte query.table_alias
                           query.column_alias types.boolean_storable types.decimal types.decimal_signed_scale]
  out = header(seed, req, "deterministic in-memory hash join")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, x i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32, x i32)")
  stmt(out, "INSERT INTO a VALUES #{av.map { |r| "(#{r[0]}, #{sqlv.call(r[1])}, #{r[2]})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{bv.map { |r| "(#{r[0]}, #{sqlv.call(r[1])}, #{r[2]})" }.join(', ')}")

  # Above the DP boundary, a cheap singleton can lead into a non-key scan.
  # Compare two ways of filtering a PK probe chain with its direct lookup.
  stmt(out, "CREATE TABLE anchor (id i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO anchor VALUES (1)")
  stmt(out, "CREATE TABLE fact (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO fact SELECT g::i32, 1 FROM generate_series(1, 200) g")
  chosen = av.sample(random: rng).first
  tail = %w[p r s t u v].map { |name| "JOIN a #{name} ON #{name}.id = f.id" }.join(" ")
  out << "# Selective driver, reordered source and direct lookup agree under a ceiling"
  [
    "SELECT f.id FROM anchor z JOIN fact f ON z.id = f.k JOIN a d ON d.id = f.id #{tail} WHERE d.id = #{chosen}",
    "SELECT f.id FROM a d JOIN fact f ON d.id = f.id JOIN anchor z ON z.id = f.k #{tail} WHERE d.id = #{chosen}",
    "SELECT id FROM a WHERE id = #{chosen}",
  ].each do |sql|
    out << "# max_cost: 100000"
    q(out, "I", sql, [chosen.to_s])
  end

  # Repeated dimension lookups versus a wrapped key. All sampled names share the prefix.
  stmt(out, "CREATE TABLE zones (id i32 PRIMARY KEY, label text)")
  stmt(out, "INSERT INTO zones VALUES (0,'Zone A'),(1,'Zone B'),(2,'Zone C')")
  stmt(out, "ANALYZE zones")
  stmt(out, "CREATE TABLE trips (id i32 PRIMARY KEY, z i32)")
  n = 4096 + seed % 31
  stmt(out, "INSERT INTO trips SELECT g, g % 4 FROM generate_series(1,#{n}) g")
  ["z.id", "(z.id+0+0)"].each do |key|
    q(out, "I", "SELECT count(*) FROM trips t JOIN zones z ON t.z=#{key} WHERE z.label LIKE 'Zone %'",
      [(n - (n + 1) / 4).to_s])
  end

  # Compare repeated PK probes, an expression-key join, and the counts
  # derived independently from the generated driver. Zone 3 has no match.
  stmt(out, "INSERT INTO zones SELECT g,'unused' FROM generate_series(10,40) g")
  stmt(out, "ANALYZE zones")
  counts = (0..2).flat_map { |z| [z.to_s, ((n + (4 - z) % 4) / 4).to_s] }
  ["t.z", "(t.z+0+0)"].each do |key|
    q(out, "II", "SELECT z.id,count(*) FROM trips t JOIN zones z ON z.id=#{key} GROUP BY z.id ORDER BY z.id", counts)
    q(out, "II", "SELECT z.id,sum(CASE WHEN t.z=1 THEN 1 ELSE 0 END) FROM trips t JOIN zones z ON z.id=#{key} GROUP BY z.id ORDER BY z.id",
      ["0", "0", "1", counts[3], "2", "0"])
  end

  # Compare conditional subtotals with ordinary grouping over a wrapped
  # join key. Include an absent build key, an unseen sum and a seen zero.
  totals = (0..2).flat_map do |k|
    total = (1..n).sum { |v| v % 4 == k ? v : 0 }
    [k.to_s, k == 1 ? total.to_s : "0", k == 2 ? total.to_s : "NULL"]
  end
  ["t.z", "(t.z+0+0)"].each do |key|
    out << "# max_cost: 10000000"
    out << "# max_query_memory_bytes: 4000000"
    q(out, "III", "SELECT z.id,sum(CASE WHEN t.z=1 THEN t.id ELSE 0 END),sum(CASE WHEN t.z=2 THEN t.id END) FROM trips t JOIN zones z ON z.id=#{key} GROUP BY z.id ORDER BY z.id", totals)
  end

  out << "# INNER: hash equality versus expression-key nested loop"
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k ORDER BY a.id, b.id", flat.call(inner))
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON (a.k + 0) + 0 = b.k ORDER BY a.id, b.id", flat.call(inner))

  # Compare WHERE edges, hash aggregation and an indexed tail to the
  # independently enumerated matches, including NULL keys and fan-out.
  extrema = [inner.size.to_s, sqlv.call(inner.map { |r| r[1] }.max),
             sqlv.call(inner.empty? ? nil : inner.sum { |r| r[1] })]
  ["a, b WHERE a.k=b.k", "a JOIN b ON a.k=b.k", "a CROSS JOIN b WHERE a.k+0+0=b.k"].each do |from|
    out << "# max_cost: 100000"
    q(out, "III", "SELECT count(*),max(b.id),sum(b.id) FROM #{from}", extrema)
  end
  ["a, b, a c WHERE a.k=b.k AND b.x=c.x AND a.id=c.id",
   "a JOIN b ON a.k=b.k AND a.x=b.x"].each do |from|
    q(out, "II", "SELECT a.id,b.id FROM #{from} ORDER BY a.id,b.id", flat.call(multi))
  end
  ["trips t JOIN zones z ON t.z=z.id JOIN zones y ON z.id=y.id WHERE t.id<=24",
   "trips t WHERE t.id<=24 AND t.z<>3"].each do |from|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    q(out, "I", "SELECT count(*) FROM #{from}", ["18"])
  end

  out << "# LEFT: unmatched probes stay in left order"
  q(out, "II", "SELECT a.id, b.id FROM a LEFT JOIN b ON a.k = b.k ORDER BY a.id, b.id", flat.call(left))
  q(out, "II", "SELECT a.id, b.id FROM a LEFT JOIN b ON (a.k + 0) + 0 = b.k ORDER BY a.id, b.id", flat.call(left))

  out << "# multiple equality keys versus one wrapped key"
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k AND a.x = b.x ORDER BY a.id, b.id", flat.call(multi))
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON (a.k + 0) + 0 = b.k AND a.x = b.x ORDER BY a.id, b.id", flat.call(multi))

  flags = inner.select { |_aid, _bid, ax, bx| (ax == 1) == (bx == 1) }
  q(out, "II", "SELECT a.id,b.id FROM a JOIN b ON (a.k + 0) + 0 = b.k AND (a.x=1)=(b.x=1) ORDER BY a.id,b.id", flat.call(flags))
  q(out, "II", "WITH c AS MATERIALIZED (SELECT id,k,x=1 AS flag FROM a), d AS MATERIALIZED (SELECT id,k,x=1 AS flag FROM b) SELECT c.id,d.id FROM c JOIN d ON c.k=d.k AND c.flag=d.flag ORDER BY c.id,d.id", flat.call(flags))

  # Multi-leaf PK, repeated probes and misses. The reference counts matches
  # directly from the driver's keys without performing a join.
  span = rng.rand(3200..4000)
  driver = "(SELECT g % #{span} + 1 AS k FROM generate_series(1, #{span * 2}) AS g) d"
  stmt(out, "CREATE TABLE keyset (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO keyset SELECT g, g * 3 FROM generate_series(1, 3000) AS g")
  expected = [(span * 2).to_s, "6000", "9000"]
  q(out, "III", "SELECT count(*), count(i.v), max(i.v) FROM #{driver} LEFT JOIN keyset i ON i.id = d.k", expected)
  q(out, "III", "SELECT count(*), count(CASE WHEN k <= 3000 THEN k END), max(CASE WHEN k <= 3000 THEN k * 3 END) FROM #{driver}", expected)
  q(out, "II", "SELECT count(*), max(i.v) FROM #{driver} JOIN keyset i ON i.id = d.k", expected.drop(1))

  # Two resident inputs with duplicates, missing keys and a residual.
  # Wrapping the right key forces a nested loop for the control.
  modulus = rng.rand(60..90)
  lo = rng.rand(10..30)
  hi = modulus + modulus / 2
  stmt(out, "CREATE TABLE probes (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE builds (id i32 PRIMARY KEY, k i32, eligible i32)")
  stmt(out, "INSERT INTO probes SELECT g, nullif(g%#{modulus},0) FROM generate_series(1,601) g")
  stmt(out, "INSERT INTO builds SELECT g, nullif(g%#{modulus},0), CASE WHEN g<=#{hi} THEN 1 ELSE 0 END FROM generate_series(1,589) g")
  matches = (1..589).sum { |i| i % modulus == 0 ? 0 : (601 - i) / modulus }
  ["b.k", "(b.k+0+0)"].each do |key|
    q(out, "I", "SELECT count(*) FROM probes a JOIN builds b ON a.k=#{key} AND a.id>b.id", [matches.to_s])
  end

  # Compare metered grouped probes with a count computed directly from
  # the nullable driver keys. Every non-NULL key references a build row.
  counts_by_key = (1...modulus).flat_map { |k| [k.to_s, ((601 - k) / modulus + 1).to_s] }
  ["probes a JOIN builds b ON b.id=a.k", "probes a WHERE a.k IS NOT NULL"].each do |input|
    out << "# max_cost: 10000000"
    q(out, "II", "SELECT a.k,count(*) FROM #{input} GROUP BY a.k ORDER BY a.k", counts_by_key)
  end

  # Compare a window crossing duplicate buckets against a nested loop.
  # The descending build id and ascending probe id give a total order.
  window = 589.downto(1).flat_map do |j|
    next [] if j % modulus == 0
    (j + modulus).step(601, modulus).map { |i| [i.to_s, j.to_s] }
  end.drop(lo).take(11).flatten
  ["b.k", "(b.k+0+0)"].each do |key|
    q(out, "II", "SELECT a.id,b.id FROM probes a JOIN builds b ON a.k=#{key} AND a.id>b.id ORDER BY b.id DESC,a.id LIMIT 11 OFFSET #{lo}", window)
  end

  # Under a finite account compare materialized hash inputs and
  # ordered positions against expression-key nested loops.
  ["b.k", "(b.k+0+0)"].each do |key|
    out << "# max_cost: 10000000"
    out << "# max_query_memory_bytes: 4000000"
    sql = "WITH c AS MATERIALIZED (SELECT id,k FROM probes) " \
          "SELECT a.id,b.id FROM c a JOIN builds b ON a.k=#{key} AND a.id>b.id " \
          "ORDER BY b.id DESC,a.id LIMIT 11 OFFSET #{lo}"
    q(out, "II", sql, window)
  end

  # Filter both base inputs, then compare two subsets of the same CTE.
  # The wrapped key forces a nested loop. A rejected self-match in a
  # LEFT JOIN must still allow a NULL row.
  counts = (lo..601).map do |i|
    next 0 if i % modulus == 0
    (1..hi).count { |j| i != j && i % modulus == j % modulus }
  end
  expected = [counts.sum { |n| [1, n].max }, counts.sum].map(&:to_s)
  ["b.k", "(b.k+0+0)"].each do |key|
    q(out, "I", "SELECT count(*) FROM probes a JOIN builds b ON a.k=#{key} AND a.id<>b.id WHERE a.id>=#{lo} AND b.eligible=1", [counts.sum.to_s])
    q(out, "II", "SELECT count(*),count(b.id) FROM probes a LEFT JOIN builds b ON a.k=#{key} AND a.id<>b.id AND b.eligible=1 WHERE a.id>=#{lo}", expected)
    out << "# max_cost: 10000000"
    out << "# max_query_memory_bytes: 4000000"
    q(out, "II", "WITH c AS MATERIALIZED (SELECT id,k+0 AS k,CASE WHEN id<=#{hi} THEN 1 ELSE 0 END AS eligible FROM probes) SELECT count(*),count(b.id) FROM c a LEFT JOIN c b ON a.k=#{key} AND a.id<>b.id AND b.eligible=1 WHERE a.id>=#{lo}", expected)
  end

  # Vary the scale of the build key. Each input also has an integer
  # multiple of 1000, stored at a negative scale on the probe side.
  scale = rng.rand(3..12)
  stmt(out, "CREATE TABLE dl (id i32 PRIMARY KEY, k numeric(12,2), n numeric(8,-3))")
  stmt(out, "CREATE TABLE dr (id i32 PRIMARY KEY, k numeric(30,#{scale}), n numeric(12,1))")
  stmt(out, "INSERT INTO dl SELECT id,(k-40)*0.01,(k-40)*1000 FROM probes")
  stmt(out, "INSERT INTO dr SELECT id,(k-40)*0.01,(k-40)*1000 FROM builds")
  ["b.k", "(b.k+0)"].each do |key|
    q(out, "I", "SELECT count(*) FROM dl a JOIN dr b ON a.k=#{key} AND a.id>b.id", [matches.to_s])
  end
  q(out, "II", "SELECT count(*),count(b.id) FROM dl a LEFT JOIN dr b ON a.n=b.n AND a.k=b.k AND a.id<>b.id AND b.id<=#{hi} WHERE a.id>=#{lo}", expected)
  q(out, "II", "SELECT count(*),count(b.id) FROM dl a LEFT JOIN dr b ON a.n=b.n+0 AND a.k=b.k+0 AND a.id<>b.id AND b.id<=#{hi} WHERE a.id>=#{lo}", expected)

  # A nullable index probe must not manufacture misses by discarding real matches.
  stmt(out, "CREATE INDEX zero_key ON keyset ((coalesce(v, 0)))")
  stmt(out, "CREATE INDEX partial_key ON keyset (v) WHERE id IS NULL")
  q(out, "I", "SELECT count(*) FROM #{driver} LEFT JOIN keyset i ON i.id = d.k WHERE coalesce(i.v, 0) = 0", [(2 * (span - 3000)).to_s])
  q(out, "I", "SELECT count(*) FROM #{driver} LEFT JOIN keyset i ON i.id = d.k AND i.v = 3 WHERE i.id IS NULL", [(2 * span - 2).to_s])

  filtered_join_groups(out, rng)
  out.join("\n") + "\n"
end

# Estimator §7.3. Both filters leave fewer rows than the full key NDV.
# A tail of 128 singletons keeps the correlated k and band values in
# the frequent-value lists while leaving a histogram for each column.
def filtered_join_groups(out, rng)
  spread = rng.rand(6..12)
  left = rng.rand(35..70)
  right = rng.rand(25..55)
  rows = (1..256).map do |id|
    k = id <= 128 ? id % spread : id
    [id, k, id <= 128 ? k % 3 : id, "京#{id % 4}#{id}"]
  end
  stmt(out, "CREATE TABLE skewed (id i32 PRIMARY KEY, k i32, band i32, tag text)")
  tuples = rows.map { |id, k, band, tag| "(#{id},#{k},#{band},'#{tag}')" }
  stmt(out, "INSERT INTO skewed VALUES #{tuples.join(',')}")
  stmt(out, "CREATE TABLE peers (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO peers SELECT id,nullif(k,0) FROM skewed")
  stmt(out, "ANALYZE skewed")
  stmt(out, "ANALYZE peers")

  # Count matching pairs directly. SQL can instead group each side
  # before joining on a wrapped key, then multiply the multiplicities.
  pairs = Hash.new(0)
  right_keys = rows.first(right).filter_map { |_, k,| k unless k.zero? }
  rows.first(left).each do |_, k, band,|
    n = right_keys.count(k)
    pairs[[k, band]] += n if n.positive?
  end
  expected = pairs.sort.flat_map { |(k, band), n| [k.to_s, band.to_s, n.to_s] }
  direct = "SELECT a.k,a.band,count(*) FROM skewed a JOIN peers b ON a.k=b.k " \
           "WHERE a.id<=#{left} AND b.id<=#{right} GROUP BY a.k,a.band"
  reference = "SELECT a.k,a.band,a.n*b.n FROM " \
              "(SELECT k,band,count(*) AS n FROM skewed WHERE id<=#{left} GROUP BY k,band) a " \
              "JOIN (SELECT k,count(*) AS n FROM peers WHERE id<=#{right} GROUP BY k) b ON a.k=b.k+0+0"
  [direct, reference].each do |sql|
    out << "# max_cost: 1000000"
    q(out, "III", "#{sql} ORDER BY a.k,a.band", expected)
  end

  # The second character repeats across distinct tags. Wrapping every
  # key removes both the column statistics and the substring estimate.
  groups = rows.map { |_, k, band, tag| [k, band, tag[1]] }.tally
  expected = groups.sort.flat_map { |key, n| [*key, n].map(&:to_s) }
  ["k,band,substr(tag,2,1)", "k+0+0,band+0+0,substr('x'||tag,3,1)"].each do |keys|
    out << "# max_cost: 1000000"
    q(out, "IITI", "SELECT #{keys},count(*) FROM skewed GROUP BY #{keys} ORDER BY #{keys}", expected)
  end
end

# --- scenario: two-table join ORDER BY the OUTER PK (nested-loop top-N reconstructs the order) ----
def gen_join_order(seed)
  rng = Random.new(seed)
  aids = (1..40).to_a.sample(6, random: rng).sort
  bids = (101..160).to_a.sample(8, random: rng).sort
  ks = (1..4).to_a
  arows = aids.map { |id| [id, ks.sample(random: rng)] }
  brows = bids.map { |id| [id, ks.sample(random: rng)] }
  # The deterministic join order: outer `a` in id (PK) order, inner `b` in id (PK) order, matching on
  # k — exactly what the nested loop yields and what `ORDER BY a.id` ties break to (a.id, b.id).
  joined = arows.flat_map { |aid, ak| brows.select { |_bid, bk| bk == ak }.map { |bid, _| [aid, bid] } }
  flat = ->(rs) { rs.flat_map { |aid, bid| [aid.to_s, bid.to_s] } }
  n = joined.size
  # Guard a degenerate (tiny) join: if too few matches, force a shared k so there is something to slice.
  if n < 3
    arows = arows.map { |id, _| [id, 1] }
    brows = brows.map { |id, _| [id, 1] }
    joined = arows.flat_map { |aid, _| brows.map { |bid, _| [aid, bid] } }
    n = joined.size
  end
  k = rng.rand(1..[n - 1, 1].max)

  out = header(seed, JOIN_ORDER_REQ, "two-table join ORDER BY the OUTER PK (nested-loop top-N)")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{arows.map { |id, kk| "(#{id}, #{kk})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{brows.map { |id, kk| "(#{id}, #{kk})" }.join(', ')}")

  # `ORDER BY a.id` is the OUTER PK, so the LIMITed forms walk the nested loop in (a.id, b.id) order
  # and short-circuit a top-N; the no-LIMIT form is the eager-sort reference. Every window must match
  # its by-construction slice of the deterministic join.
  windows = [
    ["LIMIT #{k}", joined[0, k]],
    ["LIMIT #{k} OFFSET 1", joined[1, k] || []],
    ["", joined],
  ]
  windows.each do |clause, exp|
    out << "# a JOIN b ON a.k = b.k ORDER BY a.id #{clause.empty? ? '(full eager reference)' : clause}"
    q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k ORDER BY a.id #{clause}".strip, flat.call(exp))
  end

  out.join("\n") + "\n"
end

# --- scenario: join top-N combined with index-nested-loop -------------------------------------
def gen_join_inl_topn(seed)
  rng = Random.new(seed)
  inner_ids = (10..70).to_a.sample(8, random: rng).sort
  outer_ids = (1..40).to_a.sample(10, random: rng).sort
  # Guarantee a useful mix: six hits, one NULL-empty bound, and three misses.
  misses = ((71..100).to_a).sample(3, random: rng)
  keys = inner_ids.sample(6, random: rng) + [nil] + misses
  keys.shuffle!(random: rng)
  orows = outer_ids.zip(keys)
  irows = inner_ids.map { |id| [id, rng.rand(-100..100)] }
  joined = orows.filter_map do |oid, key|
    hit = irows.find { |iid, _v| iid == key }
    hit && [oid, hit[0]]
  end.sort
  flat = ->(rs) { rs.flat_map { |a, b| [a.to_s, b.to_s] } }
  k = rng.rand(2..[joined.size - 1, 2].max)
  off = rng.rand(0..1)

  out = header(seed, JOIN_INL_TOPN_REQ, "join top-N combined with index-nested-loop")
  stmt(out, "CREATE TABLE o (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE i (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO o VALUES #{orows.map { |id, key| "(#{id}, #{key.nil? ? 'NULL' : key})" }.join(', ')}")
  stmt(out, "INSERT INTO i VALUES #{irows.map { |id, v| "(#{id}, #{v})" }.join(', ')}")

  expected = joined[off, k] || []
  out << "# PK INL + outer-PK top-N versus a blocking full-scan spelling"
  q(out, "II", "SELECT o.id, i.id FROM o JOIN i ON i.id = o.k ORDER BY o.id LIMIT #{k} OFFSET #{off}", flat.call(expected))
  q(out, "II", "SELECT o.id, i.id FROM o JOIN i ON (i.id + 0) + 0 = o.k ORDER BY o.id + 0, i.id LIMIT #{k} OFFSET #{off}", flat.call(expected))

  # Inline the join, then require a disjunction on both inputs. Adding zero
  # makes the reference ineligible for scan inference and ordered probes.
  a, b = joined.sample(2, random: rng).sort
  ["", " + 0"].each do |extra|
    pred = "(o.id#{extra} = #{a[0]} AND i.id = #{a[1]}) OR (i.id = #{b[1]} AND o.id#{extra} = #{b[0]})"
    source = "SELECT o.id AS oid,i.id AS iid FROM o JOIN i ON i.id=o.k WHERE #{pred} ORDER BY o.id#{extra} LIMIT 2"
    q(out, "II", "WITH hits AS (#{source}) SELECT oid,iid FROM hits ORDER BY oid", flat.call([a, b]))
  end

  # Secondary-index fanout: the index emits equal-pref children in PK order, exactly the explicit
  # reference tie-break. A +0+0-wrapped inner key defeats INL and outer-key +0 defeats join top-N.
  prows = (1..5).map { |id| [id] }
  crows = (101..112).map { |id| [id, rng.rand(1..5)] }
  fanout = prows.flat_map do |(pid)|
    crows.select { |_cid, pref| pref == pid }.map { |cid, _pref| [pid, cid] }
  end
  fk = rng.rand(2..[fanout.size - 1, 2].max)
  expected = fanout[0, fk] || []
  stmt(out, "CREATE TABLE p (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE c (id i32 PRIMARY KEY, pref i32)")
  stmt(out, "CREATE INDEX c_pref ON c (pref)")
  stmt(out, "INSERT INTO p VALUES #{prows.map { |(id)| "(#{id})" }.join(', ')}")
  stmt(out, "INSERT INTO c VALUES #{crows.map { |id, pref| "(#{id}, #{pref})" }.join(', ')}")
  out << "# secondary-index fanout INL + outer-PK top-N versus blocking full scan"
  q(out, "II", "SELECT p.id, c.id FROM p JOIN c ON c.pref = p.id ORDER BY p.id LIMIT #{fk}", flat.call(expected))
  q(out, "II", "SELECT p.id, c.id FROM p JOIN c ON (c.pref + 0) + 0 = p.id ORDER BY p.id + 0, c.id LIMIT #{fk}", flat.call(expected))

  # The inner filter needs a payload column even when the result only
  # contains the key. Zero, one or many outer rows can survive each key.
  wanted = orows.filter_map do |oid, key|
    hit = irows.find { |iid, v| key == iid && v >= 0 }
    [oid, hit.first] if hit
  end
  ["i.id", "(i.id + 0) + 0"].each do |probe|
    q(out, "II", "SELECT o.id, i.id FROM o JOIN i ON #{probe} = o.k WHERE i.v >= 0 ORDER BY o.id", flat.call(wanted))
  end

  out.join("\n") + "\n"
end

# --- scenario: GIN sibling-bound index-nested-loop -------------------------------------------
def gen_gin_inl(seed)
  rng = Random.new(seed)
  pids = (1..30).to_a.sample(7, random: rng).sort
  dids = (101..150).to_a.sample(10, random: rng).sort
  probes = pids.each_with_index.map do |id, i|
    qv = if i == 0
           nil
         elsif i == 1
           []
         else
           Array.new(rng.rand(1..3)) { rng.rand(0..5) }
         end
    [id, qv]
  end
  docs = dids.map { |id| [id, Array.new(rng.rand(0..4)) { rng.rand(0..5) }] }
  contains = ->(tags, qv) { !qv.nil? && qv.uniq.all? { |term| tags.include?(term) } }
  joined = probes.flat_map do |pid, qv|
    docs.select { |_did, tags| contains.call(tags, qv) }.map { |did, _| [pid, did] }
  end
  flat = ->(rs) { rs.flat_map { |a, b| [a.to_s, b.to_s] } }
  lit = ->(a) { a.nil? ? "NULL" : "'{#{a.join(',')}}'" }

  out = header(seed, GIN_INL_REQ, "GIN sibling-bound index-nested-loop")
  stmt(out, "CREATE TABLE p (id i32 PRIMARY KEY, q i32[])")
  stmt(out, "CREATE TABLE d (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "CREATE INDEX d_tags_gin ON d USING gin (tags)")
  stmt(out, "INSERT INTO p VALUES #{probes.map { |id, qv| "(#{id}, #{lit.call(qv)})" }.join(', ')}")
  stmt(out, "INSERT INTO d VALUES #{docs.map { |id, tags| "(#{id}, #{lit.call(tags)})" }.join(', ')}")

  out << "# GIN sibling @> bound versus the equivalent non-accelerated <@ spelling"
  q(out, "II", "SELECT p.id, d.id FROM p JOIN d ON d.tags @> p.q ORDER BY p.id, d.id", flat.call(joined))
  q(out, "II", "SELECT p.id, d.id FROM p JOIN d ON p.q <@ COALESCE(d.tags, d.tags) ORDER BY p.id, d.id", flat.call(joined))
  out.join("\n") + "\n"
end

# --- scenario: GiST sibling-bound index-nested-loop (range + scalar opclasses) ----------------
def gen_gist_inl(seed)
  rng = Random.new(seed)
  pids = (1..30).to_a.sample(7, random: rng).sort
  sids = (101..150).to_a.sample(10, random: rng).sort
  probes = pids.each_with_index.map do |id, i|
    qv = i == 0 ? nil : i == 1 ? :empty : [rng.rand(0..8), rng.rand(9..15)]
    [id, qv, i == 0 ? nil : rng.rand(0..4)]
  end
  slots = sids.each_with_index.map do |id, i|
    rv = i == 0 ? :empty : [rng.rand(0..8), rng.rand(9..15)]
    [id, rv, i == 1 ? nil : rng.rand(0..4)]
  end
  contains = lambda do |r, qv|
    next false if qv.nil?
    next true if qv == :empty
    r.is_a?(Array) && r[0] <= qv[0] && qv[1] <= r[1]
  end
  range_join = probes.flat_map do |pid, qv, _room|
    slots.select { |_sid, r, _| contains.call(r, qv) }.map { |sid, _r, _| [pid, sid] }
  end
  scalar_join = probes.flat_map do |pid, _qv, room|
    slots.select { |_sid, _r, sroom| !room.nil? && room == sroom }.map { |sid, _r, _| [pid, sid] }
  end
  flat = ->(rs) { rs.flat_map { |a, b| [a.to_s, b.to_s] } }
  rlit = ->(r) { r.nil? ? "NULL" : r == :empty ? "'empty'" : "'[#{r[0]},#{r[1]})'" }

  out = header(seed, GIST_INL_REQ, "GiST sibling-bound index-nested-loop")
  stmt(out, "CREATE TABLE p (id i32 PRIMARY KEY, q int4range, room i32)")
  stmt(out, "CREATE TABLE s (id i32 PRIMARY KEY, r int4range, room i32)")
  stmt(out, "CREATE INDEX s_r_gist ON s USING gist (r)")
  stmt(out, "CREATE INDEX s_room_gist ON s USING gist (room)")
  stmt(out, "INSERT INTO p VALUES #{probes.map { |id, qv, room| "(#{id}, #{rlit.call(qv)}, #{room || 'NULL'})" }.join(', ')}")
  stmt(out, "INSERT INTO s VALUES #{slots.map { |id, r, room| "(#{id}, #{rlit.call(r)}, #{room || 'NULL'})" }.join(', ')}")

  out << "# range_ops sibling @> bound, the commuted <@ spelling (bound through the commutator), and"
  out << "# the non-accelerated <@ over a wrapped column"
  q(out, "II", "SELECT p.id, s.id FROM p JOIN s ON s.r @> p.q ORDER BY p.id, s.id", flat.call(range_join))
  q(out, "II", "SELECT p.id, s.id FROM p JOIN s ON p.q <@ s.r ORDER BY p.id, s.id", flat.call(range_join))
  q(out, "II", "SELECT p.id, s.id FROM p JOIN s ON p.q <@ COALESCE(s.r, s.r) ORDER BY p.id, s.id", flat.call(range_join))
  out << "# scalar = sibling bound versus equivalent paired inequalities"
  q(out, "II", "SELECT p.id, s.id FROM p JOIN s ON s.room = p.room ORDER BY p.id, s.id", flat.call(scalar_join))
  q(out, "II", "SELECT p.id, s.id FROM p JOIN s ON s.room >= p.room AND s.room <= p.room ORDER BY p.id, s.id", flat.call(scalar_join))
  out.join("\n") + "\n"
end

# --- scenario: DISTINCT satisfied by PK scan order (streaming dedup top-N) -----------------------
def gen_distinct_order(seed)
  rng = Random.new(seed)
  avals = (1..30).to_a.sample(6, random: rng).sort # 6 distinct `a` values (the distinct set)
  rows = []
  avals.each do |a|
    # 1..3 DISTINCT b's per a, so (a, b) is the unique PK and `a` has duplicates to dedup.
    (1..10).to_a.sample(rng.rand(1..3), random: rng).each { |b| rows << [a, b] }
  end
  flat = ->(xs) { xs.map(&:to_s) }
  n = avals.size
  k = rng.rand(2..n - 2)

  out = header(seed, DISTINCT_ORDER_REQ, "DISTINCT satisfied by PK scan order (streaming dedup top-N)")
  stmt(out, "CREATE TABLE t (a i32, b i32, PRIMARY KEY (a, b))")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |a, b| "(#{a}, #{b})" }.join(', ')}")

  # `ORDER BY a` is a PREFIX of the (a, b) PK, so a DISTINCT-`a` query dedups streaming in scan order
  # (the sort elided); the LIMITed forms short-circuit a top-N, the no-LIMIT form streams the whole.
  # Every window must match its by-construction slice of the sorted distinct `a` set.
  windows = [
    ["LIMIT #{k}", avals[0, k]],
    ["LIMIT #{k} OFFSET 2", avals[2, k] || []],
    ["LIMIT #{n + 3}", avals],
    ["", avals],
  ]
  windows.each do |clause, exp|
    out << "# SELECT DISTINCT a ORDER BY a #{clause.empty? ? '(full)' : clause}"
    q(out, "I", "SELECT DISTINCT a FROM t ORDER BY a #{clause}".strip, flat.call(exp))
  end

  out.join("\n") + "\n"
end

# --- scenario: DISTINCT ON over an order-serving scan vs the sorted answer -----------------------
def gen_distinct_on_order(seed)
  rng = Random.new(seed)
  avals = (1..30).to_a.sample(rng.rand(5..8), random: rng).sort
  rows = []
  avals.each do |a|
    # 1..4 distinct b's per a, so (a, b) is the unique PK and `a` has runs to dedup; c repeats.
    (1..12).to_a.sample(rng.rand(1..4), random: rng).each { |b| rows << [a, b, rng.rand(1..6)] }
  end
  flat = ->(pairs) { pairs.flat_map { |x, y| [x.to_s, y.to_s] } }
  # The first row of each run of `key` in the order `cmp` (the sort-then-dedup answer).
  firsts = lambda do |src, key, cmp|
    src.sort(&cmp).chunk_while { |x, y| key.call(x) == key.call(y) }.map(&:first)
  end
  asc = firsts.call(rows, ->(r) { r[0] }, ->(x, y) { [x[0], x[1]] <=> [y[0], y[1]] }).map { |r| r[0, 2] }
  desc = firsts.call(rows, ->(r) { r[0] }, ->(x, y) { [y[0], y[1]] <=> [x[0], x[1]] }).map { |r| r[0, 2] }
  even = firsts.call(rows.select { |r| r[1].even? }, ->(r) { r[0] },
                     ->(x, y) { [x[0], x[1]] <=> [y[0], y[1]] }).map { |r| r[0, 2] }
  lo = rng.rand(2..5)
  by_c = firsts.call(rows.select { |r| r[2] >= lo }, ->(r) { r[2] },
                     ->(x, y) { [x[2], x[1]] <=> [y[2], y[1]] }).map { |r| [r[2], r[1]] }
  n = asc.size
  k = rng.rand(1..n - 1)

  out = header(seed, DISTINCT_ON_ORDER_REQ, "DISTINCT ON over an order-serving scan (streaming dedup)")
  stmt(out, "CREATE TABLE t (a i32, b i32, c i32, PRIMARY KEY (a, b))")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r.join(', ')})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_c_b ON t (c, b)")

  [["LIMIT #{k}", asc[0, k]], ["LIMIT #{k} OFFSET 1", asc[1, k] || []], ["", asc]].each do |clause, exp|
    out << "# DISTINCT ON (a) ORDER BY a, b #{clause.empty? ? '(full)' : clause}: PK order"
    q(out, "II", "SELECT DISTINCT ON (a) a, b FROM t ORDER BY a, b #{clause}".strip, flat.call(exp))
    out << "# ... the same window through the sort (`a + 0` defeats the PK order)"
    q(out, "II", "SELECT DISTINCT ON (a + 0) a, b FROM t ORDER BY a + 0, b #{clause}".strip, flat.call(exp))
  end
  out << "# DISTINCT ON (a) ORDER BY a DESC, b DESC LIMIT #{k}: the reverse PK scan"
  q(out, "II", "SELECT DISTINCT ON (a) a, b FROM t ORDER BY a DESC, b DESC LIMIT #{k}", flat.call(desc[0, k]))
  q(out, "II", "SELECT DISTINCT ON (a + 0) a, b FROM t ORDER BY a + 0 DESC, b DESC LIMIT #{k}",
    flat.call(desc[0, k]))
  out << "# a WHERE filters before the dedup"
  q(out, "II", "SELECT DISTINCT ON (a) a, b FROM t WHERE b % 2 = 0 ORDER BY a, b LIMIT #{k}",
    flat.call(even[0, k]))
  q(out, "II", "SELECT DISTINCT ON (a + 0) a, b FROM t WHERE b % 2 = 0 ORDER BY a + 0, b LIMIT #{k}",
    flat.call(even[0, k]))
  out << "# DISTINCT ON (c) over `c >= #{lo}`: the (c, b) index may serve the order"
  q(out, "II", "SELECT DISTINCT ON (c) c, b FROM t WHERE c >= #{lo} ORDER BY c, b", flat.call(by_c))
  q(out, "II", "SELECT DISTINCT ON (c) c, b FROM t WHERE c >= #{lo} ORDER BY c, b LIMIT 2", flat.call(by_c[0, 2]))
  q(out, "II", "SELECT DISTINCT ON (c + 0) c, b FROM t WHERE c + 0 >= #{lo} ORDER BY c + 0, b LIMIT 2",
    flat.call(by_c[0, 2]))

  # Enough analyzed runs to make an order-only walk cheaper than the forced sort.
  # Each (c, b) ties twice. In both directions the smaller id must win that tie.
  stmt(out, "CREATE TABLE runs (id i32 PRIMARY KEY, c i32, b i32)")
  stmt(out, "INSERT INTO runs SELECT g, g % 256, g / 512 FROM generate_series(0, 1023) AS g")
  stmt(out, "CREATE INDEX runs_cb ON runs (c, b)")
  stmt(out, "ANALYZE runs")
  off = rng.rand(0..3)
  ["ASC", "DESC"].each do |dir|
    expected = [off, off + 1].flat_map do |i|
      c, b = dir == "ASC" ? [i, 0] : [255 - i, 1]
      [c, b, c + 512 * b].map(&:to_s)
    end
    ["c", "c + 0"].each do |key|
      q(out, "III", "SELECT DISTINCT ON (#{key}) c, b, id FROM runs " \
                    "ORDER BY #{key} #{dir}, b #{dir} LIMIT 2 OFFSET #{off}", expected)
    end
  end

  out.join("\n") + "\n"
end

# --- scenario: in-aggregate ORDER BY vs an ordered derived-table input --------------------------
def gen_agg_order(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(rng.rand(10..16), random: rng).sort
  # k repeats and is sometimes NULL (ties break on id); v is sometimes NULL; g is a small group key.
  rows = ids.map do |id|
    [id, rng.rand(1..3), rng.rand(5).zero? ? nil : rng.rand(1..6), rng.rand(6).zero? ? nil : rng.rand(-20..20)]
  end
  render = ->(x) { x.nil? ? "null" : x.to_s }
  arr = ->(xs) { xs.empty? ? "NULL" : "[#{xs.map(&render).join(', ')}]" }
  # One sort key: [value, descending, nulls_first] — PostgreSQL's default NULL placement (last for ASC,
  # first for DESC) unless overridden.
  key_cmp = lambda do |a, b, desc, nulls_first|
    return 0 if a.nil? && b.nil?
    return nulls_first ? -1 : 1 if a.nil?
    return nulls_first ? 1 : -1 if b.nil?

    desc ? b <=> a : a <=> b
  end
  # sort rows by [(column index, desc, nulls_first)...] then id ASC (a total order)
  sorted = lambda do |rs, keys|
    rs.sort do |x, y|
      c = 0
      keys.each do |col, desc, nf|
        c = key_cmp.call(x[col], y[col], desc, nf.nil? ? desc : nf)
        break if c != 0
      end
      c.zero? ? x[0] <=> y[0] : c
    end
  end
  spell = ->(keys) { keys.map { |col, desc, nf| "#{%w[id g k v][col]}#{desc ? ' DESC' : ''}#{nf.nil? ? '' : (nf ? ' NULLS FIRST' : ' NULLS LAST')}" }.join(', ') + ', id' }
  pair = lambda do |out, coltypes, ordered, derived, exp|
    q(out, coltypes, ordered, exp)
    q(out, coltypes, derived, exp)
  end

  out = header(seed, AGG_ORDER_REQ, "in-aggregate ORDER BY vs an ordered derived-table input")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, k i32, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r.map { |x| x.nil? ? 'NULL' : x }.join(', ')})" }.join(', ')}")

  orders = [[[2, false, nil]], [[2, true, nil]], [[2, false, true]], [[2, true, false]], [[3, true, nil], [2, false, nil]]]
  orders.each do |keys|
    o = spell.call(keys)
    exp = [arr.call(sorted.call(rows, keys).map { |r| r[3] })]
    out << "# whole-table jsonb_agg ORDER BY #{o}"
    pair.call(out, "T", "SELECT jsonb_agg(v ORDER BY #{o}) FROM t",
              "SELECT jsonb_agg(v) FROM (SELECT v FROM t ORDER BY #{o}) s", exp)
  end

  keys = orders.sample(random: rng)
  o = spell.call(keys)
  gexp = rows.map { |r| r[1] }.uniq.sort.flat_map do |g|
    [g.to_s, arr.call(sorted.call(rows.select { |r| r[1] == g }, keys).map { |r| r[3] })]
  end
  out << "# grouped jsonb_agg ORDER BY #{o}"
  pair.call(out, "IT", "SELECT g, jsonb_agg(v ORDER BY #{o}) FROM t GROUP BY g ORDER BY g",
            "SELECT g, jsonb_agg(v) FROM (SELECT g, v FROM t ORDER BY #{o}) s GROUP BY g ORDER BY g", gexp)

  cut = rng.rand(-10..10)
  fexp = [arr.call(sorted.call(rows.select { |r| !r[3].nil? && r[3] > cut }, keys).map { |r| r[3] })]
  out << "# FILTER composes with the ordering"
  pair.call(out, "T", "SELECT jsonb_agg(v ORDER BY #{o}) FILTER (WHERE v > #{cut}) FROM t",
            "SELECT jsonb_agg(v) FILTER (WHERE v > #{cut}) FROM (SELECT v, k, id FROM t ORDER BY #{o}) s", fexp)

  ks = rows.map { |r| r[2] }.uniq
  dexp = [arr.call(ks.compact.sort.reverse.then { |xs| ks.include?(nil) ? [nil] + xs : xs })]
  out << "# DISTINCT keeps one NULL and folds the distinct values in key order"
  pair.call(out, "T", "SELECT jsonb_agg(DISTINCT k ORDER BY k DESC) FROM t",
            "SELECT jsonb_agg(k) FROM (SELECT DISTINCT k FROM t ORDER BY k DESC) s", dexp)

  last = {}
  sorted.call(rows, keys).each { |r| last[r[1]] = r[3] }
  oexp = ["{#{last.keys.sort.map { |g| "\"#{g}\": #{render.call(last[g])}" }.join(', ')}}"]
  out << "# jsonb_object_agg: a repeated key keeps the value LAST in key order"
  pair.call(out, "T", "SELECT jsonb_object_agg(g, v ORDER BY #{o}) FROM t",
            "SELECT jsonb_object_agg(g, v) FROM (SELECT g, v FROM t ORDER BY #{o}) s", oexp)

  out.join("\n") + "\n"
end

# --- scenario: secondary-index ORDER BY (index walk top-N reconstructs the sorted whole) --------
def gen_index_order(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(10, random: rng).sort
  vals = (1..80).to_a.sample(9, random: rng) # 9 DISTINCT non-NULL values → a total order on v
  null_id = ids.sample(random: rng)          # one row's v is NULL (sorts LAST in the index walk)
  vi = -1
  rows = ids.map do |id|
    id == null_id ? [id, nil] : [id, vals[vi += 1]]
  end
  # ORDER BY v ASC NULLS LAST, ties by id (PK) — exactly the index walk order (and the eager sort).
  sorted = rows.sort_by { |id, v| [v.nil? ? 1 : 0, v || 0, id] }
  flat = ->(rs) { rs.flat_map { |id, v| [id.to_s, v.nil? ? "NULL" : v.to_s] } }
  n = rows.size
  a = rng.rand(2..n - 2)

  out = header(seed, INDEX_ORDER_REQ, "secondary-index ORDER BY (index walk top-N reconstructs the sorted whole)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v.nil? ? 'NULL' : v})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v ON t (v)")

  # Each window of `ORDER BY v` (a total order, NULLS LAST) must match its by-construction slice: the
  # LIMITed forms walk the t_v index (a top-N — query.order_by_index_scan); the no-LIMIT forms are the
  # eager-sort reference. Both directions of the metamorphic relation must reconstruct the same whole.
  windows = [
    ["LIMIT #{a}", sorted[0, a]],
    ["LIMIT #{a} OFFSET #{a}", sorted[a, a] || []],
    ["LIMIT #{n}", sorted],
    ["OFFSET #{a}", sorted[a..] || []],
    ["", sorted],
  ]
  windows.each do |clause, exp|
    out << "# ORDER BY v #{clause.empty? ? '(full eager-sort reference)' : clause}"
    q(out, "II", "SELECT id, v FROM t ORDER BY v #{clause}".strip, flat.call(exp))
  end

  out.join("\n") + "\n"
end

# --- scenario: ordered index keys (the walk of a DESC / NULLS FIRST index reconstructs the sorted whole)
# One column is indexed under a random ASC/DESC × NULLS FIRST/LAST order (indexes.md §11). Every
# ORDER BY window in that order walks the index (a top-N); the no-LIMIT forms are the eager-sort
# reference; the opposite order and a range / IN probe through the inverted slots are checked against
# their by-construction answers. NULL ties are broken by the PK, so every window is a total order.
def gen_index_key_order(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(12, random: rng).sort
  vals = (-40..40).to_a.sample(9, random: rng)
  null_ids = ids.sample(3, random: rng)
  vi = -1
  rows = ids.map { |id| null_ids.include?(id) ? [id, nil] : [id, vals[vi += 1]] }
  desc = rng.rand(2).zero?
  nulls_first = rng.rand(2).zero?
  spell = ->(d, nf) { "#{d ? 'DESC' : 'ASC'} NULLS #{nf ? 'FIRST' : 'LAST'}" }
  order = spell.call(desc, nulls_first)
  sort = lambda do |d, nf|
    present = rows.reject { |_, v| v.nil? }.sort_by { |id, v| [d ? -v : v, id] }
    nulls = rows.select { |_, v| v.nil? }.sort_by(&:first)
    nf ? nulls + present : present + nulls
  end
  flat = ->(rs) { rs.flat_map { |id, v| [id.to_s, v.nil? ? "NULL" : v.to_s] } }
  sorted = sort.call(desc, nulls_first)
  n = rows.size
  a = rng.rand(2..n - 2)

  out = header(seed, INDEX_KEY_ORDER_REQ, "ordered index keys (#{order} walk reconstructs the sorted whole)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v.nil? ? 'NULL' : v})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v ON t (v #{order})")
  [["LIMIT #{a}", sorted[0, a]], ["LIMIT #{a} OFFSET #{a}", sorted[a, a] || []],
   ["LIMIT #{n}", sorted], ["", sorted]].each do |clause, exp|
    out << "# ORDER BY v #{order} #{clause.empty? ? '(full eager-sort reference)' : clause}"
    q(out, "II", "SELECT id, v FROM t ORDER BY v #{order} #{clause}".strip, flat.call(exp))
  end
  # The opposite direction is not the index order: the eager / top-k sort must agree with it too.
  other = sort.call(!desc, nulls_first)
  out << "# the opposite direction (not served by the forward walk)"
  q(out, "II", "SELECT id, v FROM t ORDER BY v #{spell.call(!desc, nulls_first)} LIMIT #{a}", flat.call(other[0, a]))
  # A range and an IN probe through the ordered slots vs. the same predicate defeated by `+ 0`.
  c = vals.sample(random: rng)
  pick = vals.sample(3, random: rng)
  [["v > #{c}", ->(v) { v > c }], ["v <= #{c}", ->(v) { v <= c }],
   ["v IN (#{pick.join(', ')})", ->(v) { pick.include?(v) }]].each do |pred, f|
    exp = rows.select { |_, v| !v.nil? && f.call(v) }.map { |id, _| id.to_s }.sort
    out << "# #{pred} through the index, and with the bound defeated"
    [pred, pred.sub("v", "v + 0")].each do |w|
      out << "query I rowsort" << "SELECT id FROM t WHERE #{w}" << "----"
      out.concat(exp)
      out << ""
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: backward ordered-index walk vs the eager sort ------------------------------------
def gen_index_backward(seed)
  rng = Random.new(seed)
  ids = (1..80).to_a.sample(rng.rand(14..20), random: rng).sort
  # A small value domain so tie groups are large; some NULLs (one class).
  rows = ids.map { |id| [id, rng.rand(5).zero? ? nil : rng.rand(1..4), rng.rand(0..2)] }
  desc = rng.rand(2).zero?
  nulls_first = rng.rand(2).zero?
  spell = ->(d, nf) { "#{d ? 'DESC' : 'ASC'} NULLS #{nf ? 'FIRST' : 'LAST'}" }
  # The walk serves the inverse of the declared order.
  wd = !desc
  wnf = !nulls_first
  key = ->(x, d, nf) { x.nil? ? [nf ? 0 : 2, 0] : [1, d ? -x : x] }
  sorted = ->(rs) { rs.sort_by { |id, v, w| [key.call(v, wd, wnf), key.call(w, wd, wnf), id] } }
  sorted1 = ->(rs) { rs.sort_by { |id, v, _| [key.call(v, wd, wnf), id] } }
  flat = ->(rs) { rs.flat_map { |id, v, _| [id.to_s, v.nil? ? "NULL" : v.to_s] } }
  flat3 = ->(rs) { rs.flat_map { |id, v, w| [id.to_s, v.nil? ? "NULL" : v.to_s, w.to_s] } }
  n = rows.size
  a = rng.rand(2..n - 3)
  ord = spell.call(wd, wnf)

  out = header(seed, INDEX_BACKWARD_REQ, "backward walk of a #{spell.call(desc, nulls_first)} index for #{ord}")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v, w| "(#{id}, #{v.nil? ? 'NULL' : v}, #{w})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v ON t (v #{spell.call(desc, nulls_first)})")
  stmt(out, "CREATE INDEX t_vw ON t (v #{spell.call(desc, nulls_first)}, w #{spell.call(desc, nulls_first)})")
  all = sorted1.call(rows)
  [["LIMIT #{a}", all[0, a]], ["LIMIT #{a} OFFSET #{a}", all[a, a] || []], ["LIMIT #{n}", all]].each do |clause, exp|
    ["v", "v + 0"].each do |col|
      out << "# ORDER BY #{col} #{ord} #{clause}: #{col == 'v' ? 'the backward walk' : 'the eager sort'}, ties by id"
      q(out, "II", "SELECT id, v FROM t ORDER BY #{col} #{ord} #{clause}", flat.call(exp))
      q(out, "II", "SELECT id, v FROM t ORDER BY #{col} #{ord}, id #{clause}", flat.call(exp))
    end
  end
  both = sorted.call(rows)
  ["v #{ord}, w #{ord}", "v + 0 #{ord}, w #{ord}"].each do |o|
    out << "# two inverted elements (#{o})"
    q(out, "III", "SELECT id, v, w FROM t ORDER BY #{o} LIMIT #{a}", flat3.call(both[0, a]))
  end
  c = rng.rand(1..4)
  pick = (1..4).to_a.sample(2, random: rng)
  [["v >= #{c}", ->(v) { !v.nil? && v >= c }], ["v IN (#{pick.join(', ')})", ->(v) { pick.include?(v) }]].each do |pred, f|
    exp = sorted1.call(rows.select { |_, v, _| f.call(v) })
    k = [a, exp.size].min
    [pred, pred.sub("v", "v + 0")].each do |w|
      out << "# WHERE #{w} ORDER BY v #{ord} LIMIT #{k}"
      q(out, "II", "SELECT id, v FROM t WHERE #{w} ORDER BY v #{ord} LIMIT #{k}", flat.call(exp[0, k]))
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN-bounded scan (@> via the GIN index vs <@ full scan) ------------------------
# `col @> Q` over a GIN-indexed array column gathers candidates from the index (spec/design/gin.md
# §6); the SEMANTICALLY IDENTICAL `Q <@ COALESCE(col, col)` (contained-by) matches no GIN strategy — the
# wrapped column is not the indexed column — and full scans. So the metamorphic pair is `tags @> Q` vs `Q <@ COALESCE(tags, tags)` — the same predicate, the bound
# taken on one side and not the other; both must return identical rows. Expected rows are known by
# construction (a row matches iff its tags contain every distinct element of Q), so no oracle is
# consulted — this catches a GIN gather/combine bug ALL cores might share, which differential
# testing alone cannot. `'{…}'::i32[]` literals pin the element type (no bare-array adaptation).
def gen_gin(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, tags): a small int array from a small domain (so @> admits several rows); one row is NULL
  # and some are empty {} (a non-empty @> never matches them — they carry no term).
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(0..4) }]
  end
  # The by-construction @> oracle: tags contains every DISTINCT element of `ks` (a NULL tags, or a
  # missing element, → not contained). Duplicates in `ks` are a SET (PG @> semantics, gin.md §2).
  matches = ->(ks) { rows.select { |_id, t| !t.nil? && ks.uniq.all? { |k| t.include?(k) } }.map { |id, _| id.to_s } }

  elems = rows.filter_map { |_id, t| t }.flatten
  present = elems.sample(random: rng) || 0
  absent = ((0..9).to_a - elems).sample(random: rng) || 9
  # A second term co-occurring with `present` in some row (so the intersection is non-empty when
  # possible); else fall back to `present` (then [present, k2].uniq is a single term — still valid).
  # The partner row must hold a DISTINCT element other than `present`: `t.size > 1` counts
  # duplicates, so a row like `{3,3,3}` would match yet `t - [present]` is empty → `k2 = nil` →
  # the malformed literal `'{3,}'` (22P02). Require `(t.uniq - [present]).any?` instead.
  partner = rows.filter_map { |_id, t| t }.find { |t| t.include?(present) && (t.uniq - [present]).any? }
  k2 = partner ? (partner.uniq - [present]).sample(random: rng) : present

  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.join(',')}}'" }
  arr = ->(ks) { "'{#{ks.join(',')}}'::i32[]" }

  out = header(seed, GIN_REQ, "GIN-bounded scan (@> via the GIN index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{lit.call(t)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")

  gpair = lambda do |title, ks, exp|
    out << "# #{title}"
    out << "# GIN bound (col @> const -> term gather + intersection)"
    q(out, "I", "SELECT id FROM t WHERE tags @> #{arr.call(ks)} ORDER BY id", exp)
    out << "# full scan (Q <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{arr.call(ks)} <@ COALESCE(tags, tags) ORDER BY id", exp)
  end

  gpair.call("@> {#{present}} (present)", [present], matches.call([present]))
  gpair.call("@> {#{absent}} (absent -> empty)", [absent], matches.call([absent]))
  gpair.call("@> {#{present},#{k2}} (intersection)", [present, k2], matches.call([present, k2]))

  out.join("\n") + "\n"
end

# --- scenario: GIN over text[] (@> / = ANY via the GIN index vs <@ full scan) --------------------
# A text element's GIN term is its C key over the first 128 bytes (spec/design/gin.md §4.2), so the
# vocabulary mixes short words, the empty string, a multibyte word, case variants, and long strings
# that share their first 128 bytes (one term, separated by the recheck). `Q <@ COALESCE(tags, tags)` is the same
# predicate and full scans. Expected rows: byte-exact containment, known by construction.
GIN_TEXT_WORDS = ["red", "Red", "blue", "", "café", "a b", "x" * 128 + "1", "x" * 128 + "2",
                  "x" * 127 + "z", "é" * 65, "é" * 64 + "ex"].freeze

def gen_gin_text(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { GIN_TEXT_WORDS.sample(random: rng) }]
  end
  sql_str = ->(w) { "'#{w.gsub("'", "''")}'" }
  arr = ->(ws) { ws.empty? ? "'{}'::text[]" : "ARRAY[#{ws.map(&sql_str).join(', ')}]::text[]" }
  contains = ->(q) { rows.select { |_id, t| !t.nil? && q.uniq.all? { |w| t.include?(w) } }.map { |id, _| id.to_s } }

  out = header(seed, GIN_TEXT_REQ, "GIN over text[] (@> / = ANY via the GIN index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[])")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : arr.call(t)})" }.join(', ')}")

  present = rows.filter_map { |_id, t| t }.flatten
  words = [present.sample(random: rng) || "red", GIN_TEXT_WORDS.sample(random: rng), "x" * 128 + "1"]
  words.each do |w|
    out << "# = ANY #{w[0, 20].inspect}"
    q(out, "I", "SELECT id FROM t WHERE #{sql_str.call(w)} = ANY(tags) ORDER BY id", contains.call([w]))
    out << "# full scan (ARRAY[k] <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{arr.call([w])} <@ COALESCE(tags, tags) ORDER BY id", contains.call([w]))
  end
  pair = [present.sample(random: rng) || "red", present.sample(random: rng) || "blue"]
  out << "# @> #{pair.map { |w| w[0, 12] }.inspect}"
  q(out, "I", "SELECT id FROM t WHERE tags @> #{arr.call(pair)} ORDER BY id", contains.call(pair))
  out << "# full scan — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{arr.call(pair)} <@ COALESCE(tags, tags) ORDER BY id", contains.call(pair))
  out.join("\n") + "\n"
end

# A decimal element's GIN term is its value-based key over the first 128 bytes (spec/design/gin.md
# §4.3), so the vocabulary mixes one value at several display scales, zero, negatives, an integer-valued
# decimal, and long fractions sharing their first 246 digits (one term, separated by the recheck).
# Expected rows: containment under numeric equality (Rational), known by construction.
GIN_DEC_WORDS = ["1.5", "1.50", "1.500", "2", "2.0", "-7", "0", "0.00", "100", "0.001", "-1.5",
                 "0.#{'1' * 246}1", "0.#{'1' * 246}2", "0.#{'1' * 244}12"].freeze

def gen_gin_decimal(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(8).zero? ? nil : GIN_DEC_WORDS.sample(random: rng) }]
  end
  # a '{…}' literal: ARRAY[2, 1.5] would not unify its integer and decimal elements (grammar.md §25)
  arr = ->(ws) { "'{#{ws.map { |w| w.nil? ? 'NULL' : w }.join(',')}}'::decimal[]" }
  has = ->(t, w) { t.any? { |e| !e.nil? && Rational(e) == Rational(w) } }
  contains = ->(q) { rows.select { |_id, t| !t.nil? && q.all? { |w| has.call(t, w) } }.map { |id, _| id.to_s } }

  out = header(seed, GIN_DEC_REQ, "GIN over decimal[] (@> / = ANY via the GIN index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, d decimal[])")
  stmt(out, "CREATE INDEX t_d_gin ON t USING gin (d)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : arr.call(t)})" }.join(', ')}")

  present = rows.filter_map { |_id, t| t }.flatten.compact
  words = [present.sample(random: rng) || "1.5", GIN_DEC_WORDS.sample(random: rng), GIN_DEC_WORDS[11]]
  words.each do |w|
    out << "# = ANY #{w[0, 20]}"
    q(out, "I", "SELECT id FROM t WHERE #{w} = ANY(d) ORDER BY id", contains.call([w]))
    out << "# full scan (ARRAY[c] <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{arr.call([w])} <@ COALESCE(d, d) ORDER BY id", contains.call([w]))
  end
  # an integer against decimal elements compares by value
  n = [2, -7, 0, 100, 3].sample(random: rng)
  out << "# integer = ANY #{n}"
  q(out, "I", "SELECT id FROM t WHERE #{n} = ANY(d) ORDER BY id", contains.call([n.to_s]))
  q(out, "I", "SELECT id FROM t WHERE #{arr.call([n.to_s])} <@ COALESCE(d, d) ORDER BY id", contains.call([n.to_s]))
  pair = [present.sample(random: rng) || "1.5", present.sample(random: rng) || "2"]
  out << "# @> #{pair.map { |w| w[0, 12] }.inspect}"
  q(out, "I", "SELECT id FROM t WHERE d @> #{arr.call(pair)} ORDER BY id", contains.call(pair))
  out << "# full scan — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{arr.call(pair)} <@ COALESCE(d, d) ORDER BY id", contains.call(pair))
  out.join("\n") + "\n"
end

# A bytea element's GIN term is its key over the first 128 raw bytes (spec/design/gin.md §4.3), so the
# vocabulary (hex) mixes a case pair, the empty value, embedded and trailing 0x00 bytes, and long
# values sharing their first 128 bytes (one term, separated by the recheck). Expected rows: byte-exact
# containment, known by construction.
GIN_BYTEA_WORDS = ["61", "41", "", "00", "0000", "6100", "610001", "ff", "6b" * 128 + "31",
                   "6b" * 128 + "32", "6b" * 127 + "7a", "00" * 129, "00" * 128 + "01"].freeze

def gen_gin_bytea(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(8).zero? ? nil : GIN_BYTEA_WORDS.sample(random: rng) }]
  end
  lit = ->(w) { w.nil? ? "NULL" : "'\\x#{w}'::bytea" }
  arr = ->(ws) { ws.empty? ? "'{}'::bytea[]" : "ARRAY[#{ws.map(&lit).join(', ')}]" }
  contains = ->(q) { rows.select { |_id, t| !t.nil? && q.all? { |w| t.include?(w) } }.map { |id, _| id.to_s } }

  out = header(seed, GIN_BYTEA_REQ, "GIN over bytea[] (@> / = ANY via the GIN index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea[])")
  stmt(out, "CREATE INDEX t_b_gin ON t USING gin (b)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : arr.call(t)})" }.join(', ')}")

  present = rows.filter_map { |_id, t| t }.flatten.compact
  words = [present.sample(random: rng) || "61", GIN_BYTEA_WORDS.sample(random: rng), GIN_BYTEA_WORDS[8]]
  words.each do |w|
    out << "# = ANY #{w[0, 20].inspect}"
    q(out, "I", "SELECT id FROM t WHERE #{lit.call(w)} = ANY(b) ORDER BY id", contains.call([w]))
    out << "# full scan (ARRAY[k] <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{arr.call([w])} <@ COALESCE(b, b) ORDER BY id", contains.call([w]))
  end
  pair = [present.sample(random: rng) || "61", present.sample(random: rng) || "00"]
  out << "# @> #{pair.map { |w| w[0, 12] }.inspect}"
  q(out, "I", "SELECT id FROM t WHERE b @> #{arr.call(pair)} ORDER BY id", contains.call(pair))
  out << "# full scan — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{arr.call(pair)} <@ COALESCE(b, b) ORDER BY id", contains.call(pair))
  out.join("\n") + "\n"
end

# --- scenario: variable-width span predicates (columnar lanes on stored bytes vs the evaluator) ---
# The columnar lanes evaluate `col IS [NOT] NULL`, text/bytea `=`/`<>` against a constant, and array
# `@>`/`<@`/`&&` against a constant array on a leaf's stored bytes, and COUNT(col) from nullness alone
# (spec/design/packed-leaf.md §11 Track A4). Wrapping the column (`s || ''`, `b || ''::bytea`,
# `COALESCE(tags, NULL)`, `NOT (… IS NOT NULL)`, `count(s || '')`) keeps the same value but is not a
# span atom, so the ordinary evaluator decides it. Values mix NULLs, the empty string, multibyte text,
# embedded zero bytes, NULL array elements, and long values stored compressed or out of line (whose
# atoms fall back to the evaluator). Expected rows: byte-exact comparison, known by construction.
VARWIDTH_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                  query.order_by query.aggregates query.is_null query.logical_connectives types.i32
                  types.text types.bytea types.array func.array func.array_containment expr.text_concat
                  cast.operator].freeze
VARWIDTH_WORDS = ["a", "b", "", "é", "ñandú", "ab", "A", "a b"].freeze
VARWIDTH_BYTES = ["00", "0000", "", "61", "6100", "ff"].freeze

def gen_varwidth_span(seed)
  rng = Random.new(seed)
  long_rng = Random.new(seed * 7919)
  noise = ->(n) { Array.new(n) { (97 + long_rng.rand(26)).chr }.join }
  longs = ["x" * 12_000, noise.call(20_000)]
  word = -> { rng.rand(6).zero? ? nil : VARWIDTH_WORDS.sample(random: rng) }
  rows = (1..24).map do |id|
    s = case rng.rand(8)
        when 0 then nil
        when 1 then longs.sample(random: rng)
        else VARWIDTH_WORDS.sample(random: rng)
        end
    b = rng.rand(6).zero? ? nil : VARWIDTH_BYTES.sample(random: rng)
    tags = rng.rand(6).zero? ? nil : Array.new(rng.rand(0..3)) { word.call }
    [id, s, b, tags]
  end
  str = ->(w) { "'#{w.gsub("'", "''")}'" }
  byt = ->(h) { "'\\x#{h}'::bytea" }
  arr = lambda do |ws|
    ws.empty? ? "'{}'::text[]" : "ARRAY[#{ws.map { |w| w.nil? ? 'NULL' : str.call(w) }.join(', ')}]::text[]"
  end

  out = header(seed, VARWIDTH_REQ, "variable-width span predicates (stored-byte atoms vs the evaluator)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, s text, b bytea, tags text[])")
  rows.each_slice(6) do |chunk|
    vals = chunk.map do |id, s, b, tags|
      "(#{id}, #{s.nil? ? 'NULL' : str.call(s)}, #{b.nil? ? 'NULL' : byt.call(b)}, #{tags.nil? ? 'NULL' : arr.call(tags)})"
    end
    stmt(out, "INSERT INTO t VALUES #{vals.join(', ')}")
  end

  ids = ->(&pred) { rows.select { |r| pred.call(r) }.map { |r| r[0].to_s } }
  count = ->(&pred) { [rows.count { |r| pred.call(r) }.to_s] }
  pair = lambda do |label, fast, slow, exp, proj: false|
    out << "# #{label}"
    if proj
      q(out, "I", "SELECT id FROM t WHERE #{fast} ORDER BY id", exp)
      out << "# the columnar projection lane (no ORDER BY) — MUST match"
      out << "query I rowsort" << "SELECT id FROM t WHERE #{fast}" << "----"
      out.concat(exp.sort)
      out << ""
      out << "# not a span atom — MUST match"
      q(out, "I", "SELECT id FROM t WHERE #{slow} ORDER BY id", exp)
    else
      q(out, "I", "SELECT count(*) FROM t WHERE #{fast}", exp)
      out << "# not a span atom — MUST match"
      q(out, "I", "SELECT count(*) FROM t WHERE #{slow}", exp)
    end
  end

  k = (rows.filter_map { |r| r[1] }.reject { |v| v.length > 100 }.sample(random: rng)) || "a"
  pair.call("s = #{k.inspect}", "s = #{str.call(k)}", "s || '' = #{str.call(k)}", ids.call { |r| r[1] == k }, proj: true)
  pair.call("s <> #{k.inspect}", "s <> #{str.call(k)}", "s || '' <> #{str.call(k)}",
            count.call { |r| !r[1].nil? && r[1] != k })
  pair.call("s = the long value", "s = #{str.call(longs[1])}", "s || '' = #{str.call(longs[1])}",
            count.call { |r| r[1] == longs[1] })
  pair.call("s IS NULL", "s IS NULL", "NOT (s IS NOT NULL)", count.call { |r| r[1].nil? })
  pair.call("tags IS NOT NULL", "tags IS NOT NULL", "NOT (tags IS NULL)", count.call { |r| !r[3].nil? })
  hb = VARWIDTH_BYTES.sample(random: rng)
  pair.call("b = \\x#{hb}", "b = #{byt.call(hb)}", "b || ''::bytea = #{byt.call(hb)}", ids.call { |r| r[2] == hb },
            proj: true)
  pair.call("b <> \\x#{hb}", "b <> #{byt.call(hb)}", "b || ''::bytea <> #{byt.call(hb)}",
            count.call { |r| !r[2].nil? && r[2] != hb })

  present = rows.filter_map { |r| r[3] }.flatten.compact
  q1 = [present.sample(random: rng) || "a"]
  q2 = [present.sample(random: rng) || "a", VARWIDTH_WORDS.sample(random: rng)]
  q3 = VARWIDTH_WORDS.sample(3, random: rng)
  qn = [present.sample(random: rng) || "a", nil]
  wrapped = "COALESCE(tags, NULL)"
  [q1, q2, []].each do |qq|
    pair.call("tags @> #{qq.inspect}", "tags @> #{arr.call(qq)}", "#{wrapped} @> #{arr.call(qq)}",
              ids.call { |r| !r[3].nil? && qq.all? { |w| r[3].include?(w) } }, proj: true)
  end
  pair.call("tags @> #{qn.inspect} (a NULL element matches nothing)", "tags @> #{arr.call(qn)}",
            "#{wrapped} @> #{arr.call(qn)}", count.call { |r| !r[3].nil? && qn.all? { |w| !w.nil? && r[3].include?(w) } })
  pair.call("tags <@ #{q3.inspect}", "tags <@ #{arr.call(q3)}", "#{wrapped} <@ #{arr.call(q3)}",
            count.call { |r| !r[3].nil? && r[3].all? { |e| !e.nil? && q3.include?(e) } })
  pair.call("#{q3.inspect} @> tags", "#{arr.call(q3)} @> tags", "#{arr.call(q3)} @> #{wrapped}",
            count.call { |r| !r[3].nil? && r[3].all? { |e| !e.nil? && q3.include?(e) } })
  pair.call("tags && #{q2.inspect}", "tags && #{arr.call(q2)}", "#{wrapped} && #{arr.call(q2)}",
            count.call { |r| !r[3].nil? && r[3].any? { |e| !e.nil? && q2.include?(e) } })

  out << "# COUNT(col) folds nullness only — count(expr) is not a lane operand"
  q(out, "III", "SELECT count(s), count(b), count(tags) FROM t",
    [rows.count { |r| !r[1].nil? }, rows.count { |r| !r[2].nil? }, rows.count { |r| !r[3].nil? }].map(&:to_s))
  q(out, "III", "SELECT count(s || ''), count(b || ''::bytea), count(#{wrapped}) FROM t",
    [rows.count { |r| !r[1].nil? }, rows.count { |r| !r[2].nil? }, rows.count { |r| !r[3].nil? }].map(&:to_s))
  out.join("\n") + "\n"
end

# Ordinary FILTERs can run in the common aggregate consumer. A composite row
# constructor stays outside the discard-safe allowlist (cost.md §6.1),
# so this true predicate still forces the reference through row execution.
ROW_FOLD_FILTER = " FILTER (WHERE ROW(1) IS NOT NULL)"
ROW_FOLD_REQ = %w[query.aggregate_filter query.is_null types.composite].freeze

# --- scenario: the columnar aggregate lane's expression keys and HAVING (vs the row path) -----
# An integer grouping expression (`GROUP BY a / d`) and a HAVING take the columnar aggregate lane
# (memory.md §5.4); a no-op row-constructor FILTER on one aggregate keeps the row path. Both must give
# the by-construction groups: NULL keys one group, PostgreSQL's truncating `/` and dividend-signed
# `%`, HAVING over the key and the aggregates, ORDER BY / LIMIT / OFFSET over the kept groups, and a
# key that overflows beside a later filter error (the row path filters every row first, cost.md §6.1).
# --- scenario: grouped fold in place vs non-grouping reference forms ----------------------------
GROUPED_FOLD_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                      query.aggregates query.aggregate_distinct query.aggregate_filter query.group_by
                      query.having query.order_by query.distinct query.derived_table query.cte query.comparison_order
                      query.subquery_scalar query.subquery_correlated query.is_distinct_from
                      expr.arithmetic expr.decimal_arithmetic types.i32 types.text types.decimal].freeze

def gen_grouped_fold(seed)
  rng = Random.new(seed)
  n = rng.rand(60..160)
  words = %w[a b c d e].map { |c| c * rng.rand(1..3) }
  # d is held in cents: its magnitude varies over nine digits, so a decimal sum gains and loses
  # digit groups as it folds (the packed state's measure changes in place).
  rows = (1..n).map do |id|
    [id,
     rng.rand(7).zero? ? nil : rng.rand(0..5),
     rng.rand(7).zero? ? nil : words[rng.rand(words.size)],
     rng.rand(6).zero? ? nil : rng.rand(-50..50),
     rng.rand(6).zero? ? nil : rng.rand(-(10**rng.rand(1..9))..(10**rng.rand(1..9)))]
  end
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  cents = lambda do |c|
    return "NULL" if c.nil?

    digits = c.abs.to_s.rjust(3, "0")
    "#{c.negative? ? '-' : ''}#{digits[0..-3]}.#{digits[-2..]}"
  end
  sum = ->(vs) { (c = vs.compact).empty? ? nil : c.sum }
  # ASC, NULLS LAST on each key in turn (PostgreSQL's default), the keys' text ordering plain ASCII.
  sort_key = ->(k) { k.map { |x| x.nil? ? [1, 0] : [0, x] } }
  out = header(seed, GROUPED_FOLD_REQ | ROW_FOLD_REQ, "grouped fold in place vs correlated-subquery reference forms")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b text, v i32, d decimal)")
  rows.each_slice(25) do |chunk|
    values = chunk.map do |id, a, b, v, d|
      "(#{id}, #{str.call(a)}, #{b.nil? ? 'NULL' : "'#{b}'"}, #{str.call(v)}, #{d.nil? ? 'NULL' : cents.call(d)})"
    end
    stmt(out, "INSERT INTO t VALUES #{values.join(', ')}")
  end
  pair = lambda do |label, types, grouped, reference, exp|
    out << "# #{label}"
    q(out, types, grouped, exp)
    out << "# the same groups through correlated subqueries over the distinct keys — MUST match"
    q(out, types, reference, exp)
  end
  match = "t.a IS NOT DISTINCT FROM k.a AND t.b IS NOT DISTINCT FROM k.b"

  groups = rows.group_by { |r| [r[1], r[2]] }
  exp = groups.keys.sort_by(&sort_key).flat_map do |k|
    g = groups[k]
    vs = g.map { |r| r[3] }
    [str.call(k[0]), str.call(k[1]), g.size.to_s, vs.compact.size.to_s, str.call(sum.call(vs)),
     str.call(vs.compact.min), g.map(&:first).max.to_s, cents.call(sum.call(g.map { |r| r[4] }))]
  end
  aggs = %w[count(*) count(v) sum(v) min(v) max(id) sum(d)]
  pair.call("two keys: count, sum, min, max, a growing decimal sum", "ITIIIIID",
            "SELECT a, b, #{aggs.join(', ')} FROM t GROUP BY a, b ORDER BY a, b",
            "SELECT k.a, k.b, #{aggs.map { |f| "(SELECT #{f} FROM t WHERE #{match})" }.join(', ')} " \
            "FROM (SELECT DISTINCT a, b FROM t) k ORDER BY k.a, k.b", exp)

  c = rng.rand(1..4)
  kept = groups.keys.select { |k| groups[k].size >= c }
  exp = kept.sort_by(&sort_key).flat_map do |k|
    vs = groups[k].map { |r| r[3] }
    [str.call(k[0]), str.call(k[1]), vs.compact.uniq.size.to_s, str.call(sum.call(vs.compact.select(&:positive?)))]
  end
  pair.call("DISTINCT and FILTER aggregates under HAVING count(*) >= #{c}", "ITII",
            "SELECT a, b, count(DISTINCT v), sum(v) FILTER (WHERE v > 0) FROM t GROUP BY a, b " \
            "HAVING count(*) >= #{c} ORDER BY a, b",
            "SELECT k.a, k.b, (SELECT count(DISTINCT v) FROM t WHERE #{match}), " \
            "(SELECT sum(v) FROM t WHERE #{match} AND v > 0) FROM (SELECT DISTINCT a, b FROM t) k " \
            "WHERE (SELECT count(*) FROM t WHERE #{match}) >= #{c} ORDER BY k.a, k.b", exp)

  m = rng.rand(2..5)
  surv = rows.reject { |r| (r[0] % m).zero? }
  groups = surv.group_by { |r| [r[2], r[1]] }
  exp = groups.keys.sort_by(&sort_key).flat_map do |k|
    g = groups[k]
    [str.call(k[0]), str.call(k[1]), g.size.to_s, cents.call(sum.call(g.map { |r| r[4] })),
     str.call(g.map { |r| r[3] }.compact.max)]
  end
  rmatch = "t.b IS NOT DISTINCT FROM k.b AND t.a IS NOT DISTINCT FROM k.a AND t.id % #{m} <> 0"
  pair.call("keys (b, a) under WHERE id % #{m} <> 0", "TIIDI",
            "SELECT b, a, count(*), sum(d), max(v) FROM t WHERE id % #{m} <> 0 GROUP BY b, a ORDER BY b, a",
            "SELECT k.b, k.a, (SELECT count(*) FROM t WHERE #{rmatch}), (SELECT sum(d) FROM t WHERE #{rmatch}), " \
            "(SELECT max(v) FROM t WHERE #{rmatch}) FROM (SELECT DISTINCT b, a FROM t WHERE id % #{m} <> 0) k " \
            "ORDER BY k.b, k.a", exp)

  # Fixed-slot arithmetic vs the row evaluator. A FILTER on an aggregate forces
  # the row path. Compute exact answers in cents, preserving the product's scale.
  stmt(out, "CREATE TABLE amounts (id i32 PRIMARY KEY, x numeric(12,2), y numeric(12,2), w numeric(24,2))")
  rows.each_slice(25) do |chunk|
    values = chunk.map { |id, _, _, v, d| "(#{id}, #{cents.call(d)}, #{str.call(v)}, #{cents.call(d)})" }
    stmt(out, "INSERT INTO amounts VALUES #{values.join(', ')}")
  end
  # Narrow and wide columns carry the same cents. Compare keyed batches
  # with aggregate FILTER and computed DISTINCT keys on the row path.
  buckets = rows.group_by(&:last)
  grouped = buckets.keys.sort_by { |d| sort_key.call([d]) }.flat_map do |d|
    [cents.call(d), buckets[d].size.to_s, buckets[d].map(&:first).sum.to_s]
  end
  q(out, "DII", "SELECT w,count(*),sum(id) FROM amounts GROUP BY w ORDER BY w", grouped)
  q(out, "DII", "SELECT x,count(*)#{ROW_FOLD_FILTER},sum(id) FROM amounts GROUP BY x ORDER BY x", grouped)
  keys = buckets.keys.sort_by { |d| sort_key.call([d]) }.map { |d| cents.call(d) }
  q(out, "D", "WITH c AS MATERIALIZED (SELECT w FROM amounts) SELECT DISTINCT w FROM c ORDER BY w", keys)
  q(out, "D", "SELECT DISTINCT x+0 FROM amounts ORDER BY x+0", keys)
  distinct = [buckets.keys.compact.size.to_s]
  q(out, "I", "SELECT count(DISTINCT w) FROM amounts", distinct)
  q(out, "I", "SELECT count(DISTINCT x) FILTER (WHERE TRUE) FROM amounts", distinct)
  # Fold the signed cents directly and through two levels of grouped
  # totals. NULL-only partitions contribute no value to the outer sum.
  total = [cents.call(sum.call(rows.map(&:last)))]
  q(out, "D", "SELECT sum(x) FROM amounts", total)
  # The same signed cents enter the fold through 8- and 16-byte slots,
  # owned columns and the generic aggregate FILTER path.
  q(out, "D", "SELECT sum(w) FROM amounts", total)
  q(out, "D", "SELECT sum(w)#{ROW_FOLD_FILTER} FROM amounts", total)
  q(out, "DD", "WITH c AS MATERIALIZED (SELECT x,w FROM amounts) SELECT sum(x),sum(w) FROM c", total * 2)
  q(out, "D", "SELECT sum(part) FROM (SELECT sum(x) AS part FROM amounts GROUP BY y) g", total)
  pairs = rows.filter_map { |_, _, _, v, d| [d, v] if d && v }
  # Compare signed coefficients against an independent aggregate FILTER
  # reference. The wide and narrow columns contain the same cents.
  kept = pairs.filter_map { |d, v| d if d >= v * 100 }
  extrema = [kept.size.to_s, cents.call(kept.min), cents.call(kept.max)]
  q(out, "IDD", "SELECT count(*),min(w),max(x) FROM amounts WHERE w>=y", extrema)
  q(out, "IDD", "WITH c AS MATERIALIZED (SELECT x,y,w FROM amounts) SELECT count(*),min(w),max(x) FROM c WHERE y<=w", extrema)
  q(out, "IDD", "SELECT count(*) FILTER (WHERE x>=y),min(x) FILTER (WHERE x>=y),max(w) FILTER (WHERE x>=y) FROM amounts", extrema)
  expected = if pairs.empty?
               %w[NULL NULL NULL]
             else
               [cents.call(pairs.sum { |x, y| x * y }) + "00",
                cents.call(pairs.sum { |x, y| x + y * 100 }),
                cents.call(pairs.sum { |x, y| x - y * 100 })]
             end
  q(out, "DDD", "SELECT sum(x * y), sum(x + y), sum(x - y) FROM amounts", expected)
  q(out, "DDD", "SELECT sum(x * y)#{ROW_FOLD_FILTER}, sum(x + y), sum(x - y) FROM amounts", expected)
  # Keep products in cents. Reversing the operands and using FILTER
  # avoids the shared arithmetic and selection kernels in the reference.
  products = rows.filter_map { |id, _, _, _, d| d * id if d && d * id > 0 }
  expected = [products.size.to_s, cents.call(sum.call(products)), cents.call(products.min), cents.call(products.max)]
  q(out, "IDDD", "SELECT count(*),sum(w*id),min(w*id),max(w*id) FROM amounts WHERE w*id>0", expected)
  q(out, "IDDD", "WITH c AS MATERIALIZED (SELECT id,x FROM amounts) SELECT count(*),sum(x*id),min(x*id),max(x*id) FROM c WHERE x*id>0", expected)
  q(out, "IDDD", "SELECT count(*),sum(v),min(v),max(v) FROM (SELECT w*id AS v FROM amounts) d WHERE v>0", expected)
  q(out, "IDDD", "WITH c AS MATERIALIZED (SELECT x*id AS v FROM amounts) SELECT count(*),sum(v),min(v),max(v) FROM c WHERE v>0", expected)
  q(out, "IDDD", "SELECT count(*) FILTER (WHERE x>0),sum(id*x) FILTER (WHERE x>0),min(id*x) FILTER (WHERE x>0),max(id*x) FILTER (WHERE x>0) FROM amounts", expected)
  out.join("\n") + "\n"
end

LANE_KEY_HAVING_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                         query.where_eq query.aggregates query.aggregate_filter query.group_by
                         query.group_by_expr query.having query.order_by query.limit query.offset
                         query.order_by_expr query.order_by_keys query.comparison_order query.logical_connectives expr.arithmetic
                         error.overflow_trap types.i32].freeze

def gen_lane_key_having(seed)
  rng = Random.new(seed)
  n = rng.rand(30..80)
  rows = (1..n).map do |id|
    [id, rng.rand(8).zero? ? nil : rng.rand(-50..50), rng.rand(8).zero? ? nil : rng.rand(-20..20)]
  end
  div = ->(x, y) { x.nil? ? nil : (x.abs / y.abs) * ((x.negative? ^ y.negative?) ? -1 : 1) }
  rem = ->(x, y) { x.nil? ? nil : x.remainder(y) }
  sum = ->(vs) { (c = vs.compact).empty? ? nil : c.sum }
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  # Groups of `rows` by key (insertion order irrelevant: every query orders by its unique key).
  group = ->(rs, key) { rs.group_by { |r| key.call(r) } }
  # ASC sorts NULL last, DESC first (PostgreSQL's defaults).
  order = lambda do |keys, desc|
    vals = keys.compact.sort
    vals = vals.reverse if desc
    nulls = keys.include?(nil) ? [nil] : []
    desc ? nulls + vals : vals + nulls
  end
  out = header(seed, LANE_KEY_HAVING_REQ | ROW_FOLD_REQ, "columnar aggregate lane expression keys and HAVING (lane vs row path)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, v i32)")
  rows.each_slice(20) do |chunk|
    stmt(out, "INSERT INTO t VALUES #{chunk.map { |id, a, v| "(#{id}, #{str.call(a)}, #{str.call(v)})" }.join(', ')}")
  end
  pair = lambda do |label, types, sql, exp|
    out << "# #{label}"
    q(out, types, sql, exp)
    out << "# the row path (a row constructor keeps the lane off) — MUST match"
    q(out, types, sql.sub("count(*)", "count(*)#{ROW_FOLD_FILTER}"), exp)
  end

  d = rng.rand(2..9)
  g = group.call(rows, ->(r) { div.call(r[1], d) })
  exp = order.call(g.keys, false).flat_map do |k|
    vs = g[k].map { |r| r[2] }
    [str.call(k), vs.size.to_s, vs.compact.size.to_s, str.call(sum.call(vs)), str.call(vs.compact.min), str.call(vs.compact.max)]
  end
  pair.call("an expression key a / #{d}", "IIIIII",
            "SELECT a / #{d} AS k, count(*), count(v), sum(v), min(v), max(v) FROM t GROUP BY a / #{d} ORDER BY k", exp)

  m = rng.rand(3..7)
  c = rng.rand(2..6)
  g = group.call(rows, ->(r) { rem.call(r[1], m) })
  kept = g.keys.select { |k| g[k].size >= c }
  exp = order.call(kept, true).flat_map { |k| [str.call(k), g[k].size.to_s, str.call(sum.call(g[k].map { |r| r[2] }))] }
  pair.call("a % #{m} groups HAVING count(*) >= #{c}, descending", "III",
            "SELECT a % #{m}, count(*), sum(v) FROM t GROUP BY a % #{m} HAVING count(*) >= #{c} ORDER BY 1 DESC", exp)

  # The key input also feeds three folds. Evaluate the product only
  # after the range and residual test, then apply the window to groups.
  upper = n - 3
  selected = rows.select { |id, _, v| id > 2 && id <= upper && v && v > -10 }
  buckets = group.call(selected, ->(r) { rem.call(r[1], m) })
  window = order.call(buckets.keys, false).drop(1).take(4).flat_map do |key|
    members = buckets.fetch(key)
    values = members.filter_map { |_, a,| a }
    products = members.filter_map { |_, a, v| a && a * v }
    [key, members.size, values.size, sum.call(products), *values.minmax].map(&str)
  end
  pair.call("bounded direct fold with repeated inputs", "IIIIII",
            "SELECT a%#{m},count(*),count(a),sum(a*v),min(a),max(a) FROM t WHERE id>2 AND id<=#{upper} AND v > -10 GROUP BY a%#{m} ORDER BY 1 LIMIT 4 OFFSET 1",
            window)

  s = rng.rand(-30..30)
  g = group.call(rows, ->(r) { r[2] })
  kept = g.keys.select { |k| (t = sum.call(g[k].map { |r| r[1] })) && t > s }
  exp = order.call(kept, false).flat_map { |k| [str.call(k), g[k].size.to_s, str.call(sum.call(g[k].map { |r| r[1] }))] }
  pair.call("a bare column key HAVING sum(a) > #{s}", "III",
            "SELECT v, count(*), sum(a) FROM t GROUP BY v HAVING sum(a) > #{s} ORDER BY v", exp)

  ranked = exp.each_slice(3).sort_by do |k, count, total|
    [-(total.to_i + count.to_i), k == "NULL" ? 1 : 0, k.to_i]
  end
  pair.call("rank surviving groups before offset", "III",
            "SELECT v, count(*), sum(a) FROM t GROUP BY v HAVING sum(a) > #{s} ORDER BY sum(a)+count(*) DESC,v LIMIT 4 OFFSET 2",
            ranked.drop(2).take(4).flatten)

  w = rng.rand(-10..10)
  surv = rows.select { |r| r[2] && r[2] > w }
  g = group.call(surv, ->(r) { r[1] && r[1] - r[2] * 2 })
  exp = order.call(g.keys, false).flat_map { |k| [str.call(k), g[k].size.to_s, str.call(g[k].map { |r| r[0] }.min)] }
  pair.call("a two-column key a - v * 2 under WHERE v > #{w}", "III",
            "SELECT a - v * 2, count(*), min(id) FROM t WHERE v > #{w} GROUP BY a - v * 2 ORDER BY 1", exp)

  x = rng.rand(-10..10)
  lim = rng.rand(1..4)
  off = rng.rand(0..2)
  g = group.call(rows, ->(r) { div.call(r[1], d) })
  kept = g.keys.select { |k| k != 0 && (mx = g[k].map { |r| r[2] }.compact.max) && mx > x }
  exp = (order.call(kept, false)[off, lim] || []).flat_map { |k| [str.call(k), g[k].size.to_s, str.call(g[k].map { |r| r[2] }.compact.max)] }
  pair.call("HAVING over the key and an aggregate, LIMIT #{lim} OFFSET #{off}", "III",
            "SELECT a / #{d}, count(*), max(v) FROM t GROUP BY a / #{d} HAVING a / #{d} <> 0 AND max(v) > #{x} " \
            "ORDER BY 1 LIMIT #{lim} OFFSET #{off}", exp)

  # A key that overflows i32 at some row, beside a filter that divides by zero at a later one: the row
  # path filters every row before it evaluates a key, so both forms report the filter's 22012.
  big = rows.find { |r| r[1] && r[1].abs >= 2 }
  if big
    k = rng.rand(big[0]..n)
    ["count(*)", "count(*)#{ROW_FOLD_FILTER}"].each do |agg|
      out << "statement error 22012"
      out << "SELECT a * 2000000000, #{agg} FROM t WHERE 10 / (id - #{k}) > -100 GROUP BY a * 2000000000"
      out << ""
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN term statistics (plans flip under ANALYZE; rows never change) ----------------
# A skewed tag column: 0 in every row, `g % a` in a fraction, and a per-row unique tag `1000 + g`,
# beside an ordered index on `n = g % m`. Before ANALYZE every GIN strategy takes the default
# selectivity; after it, rare tags pick the GIN index, the every-row tag a full scan, and the
# conjunctions trade the GIN bound against the ordered one. `Q <@ COALESCE(tags, tags)` is the same predicate and
# never GIN-accelerated. Expected rows: modular arithmetic, known by construction.
def gen_gin_stats(seed)
  rng = Random.new(seed)
  n = rng.rand(300..900)
  a = rng.rand(3..12)
  m = rng.rand(5..15)
  tags = ->(g) { [0, g % a, 1000 + g] }
  out = header(seed, GIN_STATS_REQ, "GIN term statistics (plans flip under ANALYZE; rows never change)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[], n i32)")
  stmt(out, "INSERT INTO t SELECT g::i32, ARRAY[0::i32, (g % #{a})::i32, (1000 + g)::i32], (g % #{m})::i32 " \
            "FROM generate_series(1, #{n}) AS g")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  stmt(out, "CREATE INDEX t_n ON t (n)")
  rare = 1000 + rng.rand(1..n)
  common = rng.rand(0...a)
  k = rng.rand(0...m)
  ids = ->(pred) { (1..n).select { |g| pred.call(g) }.map(&:to_s) }
  queries = [
    ["tags @> '{#{rare}}'::i32[] AND n = #{k}", "'{#{rare}}'::i32[] <@ COALESCE(tags, tags) AND n = #{k}",
     ->(g) { tags.call(g).include?(rare) && g % m == k }],
    ["tags @> '{0}'::i32[] AND n = #{k}", "'{0}'::i32[] <@ COALESCE(tags, tags) AND n = #{k}", ->(g) { g % m == k }],
    ["tags @> '{0,#{common}}'::i32[]", "'{0,#{common}}'::i32[] <@ COALESCE(tags, tags)", ->(g) { tags.call(g).include?(common) }],
    ["#{common} = ANY(tags) AND n = #{k}", "'{#{common}}'::i32[] <@ COALESCE(tags, tags) AND n = #{k}",
     ->(g) { tags.call(g).include?(common) && g % m == k }],
    ["tags && '{#{rare},#{common}}'::i32[]", "('{#{rare}}'::i32[] <@ COALESCE(tags, tags) OR '{#{common}}'::i32[] <@ COALESCE(tags, tags))",
     ->(g) { tags.call(g).include?(rare) || tags.call(g).include?(common) }]
  ]
  [false, true].each do |analyzed|
    stmt(out, "ANALYZE t") if analyzed
    # The same prepared SQL must follow each binding, including a return to the common tag.
    [0, rare, rare + 1, rare + 2, 0].each do |tag|
      hits = ids.call(->(g) { tags.call(g).include?(tag) })
      out << "# params: #{tag}"
      q(out, "I", "SELECT id FROM t WHERE tags @> ARRAY[$1::i32] ORDER BY id", hits)
      q(out, "I", "SELECT id FROM t WHERE '{#{tag}}'::i32[] <@ COALESCE(tags, tags) ORDER BY id", hits)
    end
    # A common tag always requires a complete posting gather for a GIN scan.
    # Compare its first two and last two keys, including a switch back from
    # the empty-array fallback, against a forced table scan.
    [0, n - 2].each do |offset|
      [[0], [rare], [], [0]].each do |terms|
        hits = ids.call(->(g) { (terms - tags.call(g)).empty? }).reverse.drop(offset).first(2)
        ["tags", "COALESCE(tags, tags)"].each do |column|
          out << "# params: ARRAY[#{terms.join(', ')}], #{offset}"
          out << "# max_cost: 1000000"
          q(out, "I", "SELECT id FROM t WHERE #{column} @> $1 ORDER BY id DESC LIMIT 2 OFFSET $2", hits)
        end
      end
    end
    # Equal-frequency keys can share a custom plan. Wrapping the indexed
    # column disables the bound and tests that each lookup uses its own value.
    [0, 1, 2, m, k].each do |key|
      hits = ids.call(->(g) { g % m == key })
      out << "# params: #{key}"
      q(out, "I", "SELECT id FROM t WHERE n = $1 ORDER BY id", hits)
      q(out, "I", "SELECT id FROM t WHERE COALESCE(n, n) = #{key} ORDER BY id", hits)
    end
    queries.each do |gin_pred, scan_pred, pred|
      out << "# #{analyzed ? 'after' : 'before'} ANALYZE: #{gin_pred}"
      q(out, "I", "SELECT id FROM t WHERE #{gin_pred} ORDER BY id", ids.call(pred))
      out << "# full scan (<@ over the wrapped column is not GIN-accelerated) — MUST match"
      q(out, "I", "SELECT id FROM t WHERE #{scan_pred} ORDER BY id", ids.call(pred))
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN ALL-mode skip-scan (multi-leaf @> via the GIN index vs <@ full scan) ----------
# Over a table large enough for a multi-leaf entry tree, an intersection reads only its shortest
# posting list whole (terms ordered by skeleton span) and probes the others in leaf groups at the
# surviving candidates (spec/design/gin.md §6.2). `Q <@ COALESCE(tags, tags)` is the same predicate and full scans.
# Each row's tags are modular functions of its id with seeded moduli, so the terms range from one in
# every row to rare, and the expected count and id sum are known by construction.
def gen_gin_skip(seed)
  rng = Random.new(seed)
  n = rng.rand(1200..2400)
  a = rng.rand(3..9)    # frequent: g % a
  b = rng.rand(40..120) # rare: g % b + 1000
  c = rng.rand(5..15)   # medium, skewed by a multiplier: (g * k) % c + 100
  k = rng.rand(2..7)
  tags = ->(g) { [0, g % a, (g * k) % c + 100, g % b + 1000] }
  out = header(seed, GIN_SKIP_REQ, "GIN ALL-mode skip-scan (multi-leaf @> via the GIN index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i64 PRIMARY KEY, tags i64[])")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  stmt(out, "INSERT INTO t SELECT g, ARRAY[0, g % #{a}, (g * #{k}) % #{c} + 100, g % #{b} + 1000] " \
            "FROM generate_series(1, #{n}) AS g")
  queries = [
    [0, rng.rand(0...a)],
    [0, rng.rand(0...b) + 1000],
    [rng.rand(0...a), rng.rand(0...c) + 100],
    [0, rng.rand(0...a), rng.rand(0...c) + 100, rng.rand(0...b) + 1000],
    [rng.rand(0...a), rng.rand(0...b) + 1000],
    [0, rng.rand(0...a), 99_999], # an absent term
    # The frequent list can cross a leaf boundary and tie the common
    # list on span. Exercise a nonempty pair and a subsequent probe.
    [1, 0],
    [1, 0, 100 + k % c]
  ]
  queries.each do |q|
    hits = (1..n).select { |g| (q - tags.call(g)).empty? }
    exp = [hits.size.to_s, hits.empty? ? "NULL" : hits.sum.to_s]
    arr = "'{#{q.join(',')}}'::i64[]"
    out << "# @> #{q.inspect}"
    out << "# GIN bound (skip-scan intersection)"
    q(out, "II", "SELECT count(*), sum(id) FROM t WHERE tags @> #{arr}", exp)
    out << "# full scan (Q <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "II", "SELECT count(*), sum(id) FROM t WHERE #{arr} <@ COALESCE(tags, tags)", exp)
  end
  # The extra conjunct is true for every match, but needs the table row.
  # Check the signed key order after taking a window from the postings.
  x = rng.rand(1...a)
  y = rng.rand(0...b) + 1000
  [
    ["'{0,#{x}}'::i64[] <@ tags", ->(t) { t.include?(x) }],
    ["tags && '{#{x},#{y}}'::i64[]", ->(t) { t.include?(x) || t.include?(y) }],
    ["#{y} = ANY(tags)", ->(t) { t.include?(y) }]
  ].each do |predicate, matches|
    hits = (1..n).select { |g| matches.call(tags.call(g)) }
    offset = rng.rand(0..5)
    expected = hits.reverse.drop(offset).first(13).map(&:to_s)
    ["", " AND cardinality(tags) > 0"].each do |extra|
      out << "# max_cost: 1000000"
      q(out, "I", "SELECT id FROM t WHERE #{predicate}#{extra} ORDER BY id DESC LIMIT 13 OFFSET #{offset}", expected)
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN posting runs under churn (maintained runs vs <@ full scan) --------------------
# A GIN entry tree stores each term's postings as bounded runs (spec/design/gin.md §4.5) that
# maintenance edits or removes: inserts split a full run, deletes shrink or empty one, and an
# UPDATE moves a row's postings between terms. The table is loaded in a scattered key order (so most
# inserts land inside existing runs, not at a term's end), then churned by DELETE / UPDATE / INSERT
# batches; afterwards the GIN-bounded `@>` / `&&` / `= ANY` and the equivalent `<@`-spelled full scans
# must agree with the by-construction rows. Storage keys mix widths (a text primary key), so the
# front coding sees varying shared prefixes.
def gen_gin_runs(seed)
  rng = Random.new(seed)
  n = rng.rand(300..700)
  m = rng.rand(3..6)
  ids = (1..n).to_a.shuffle(random: rng)
  key = ->(i) { "k#{i * 37 % 1009}-#{i}" }
  tags = {}
  ids.each { |i| tags[i] = [i % m, (i * 7) % (m + 3) + 10] }
  out = header(seed, GIN_RUNS_REQ, "GIN posting runs under churn (maintained runs vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id text PRIMARY KEY, n i32, tags i32[])")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  ids.each_slice(97) do |slice|
    stmt(out, "INSERT INTO t VALUES #{slice.map { |i| "('#{key.call(i)}', #{i}, '{#{tags[i].join(',')}}')" }.join(', ')}")
  end
  # churn: delete a residue class, retag another, re-insert some deleted rows
  d = rng.rand(2..5)
  r = rng.rand(0...d)
  stmt(out, "DELETE FROM t WHERE n % #{d} = #{r}")
  deleted = ids.select { |i| i % d == r }
  deleted.each { |i| tags.delete(i) }
  u = rng.rand(3..7)
  stmt(out, "UPDATE t SET tags = ARRAY[n % #{u} + 20, n % #{m}] WHERE n % #{u} = 1")
  tags.each_key { |i| tags[i] = [i % u + 20, i % m] if i % u == 1 }
  back = deleted.sample([deleted.size, 40].min, random: rng)
  stmt(out, "INSERT INTO t VALUES #{back.map { |i| "('#{key.call(i)}', #{i}, '{#{i % m}}')" }.join(', ')}") unless back.empty?
  back.each { |i| tags[i] = [i % m] }

  agg = ->(sel) { hits = tags.keys.select { |i| sel.call(tags[i]) }; [hits.size.to_s, hits.empty? ? "NULL" : hits.sum.to_s] }
  pair = lambda do |title, fast, slow, exp|
    out << "# #{title}"
    out << "# GIN bound (the maintained posting runs)"
    q(out, "II", "SELECT count(*), sum(n) FROM t WHERE #{fast}", exp)
    out << "# full scan (an equivalent spelling no GIN strategy matches) — MUST match"
    q(out, "II", "SELECT count(*), sum(n) FROM t WHERE #{slow}", exp)
  end
  t1 = rng.rand(0...m)
  t2 = rng.rand(10...(m + 13))
  t3 = rng.rand(20...(u + 20))
  pair.call("@> {#{t1}}", "tags @> '{#{t1}}'::i32[]", "'{#{t1}}'::i32[] <@ COALESCE(tags, tags)", agg.call(->(t) { t.include?(t1) }))
  pair.call("@> {#{t1},#{t2}}", "tags @> '{#{t1},#{t2}}'::i32[]", "'{#{t1},#{t2}}'::i32[] <@ COALESCE(tags, tags)",
            agg.call(->(t) { t.include?(t1) && t.include?(t2) }))
  pair.call("&& {#{t2},#{t3}}", "tags && '{#{t2},#{t3}}'::i32[]", "'{#{t2}}'::i32[] <@ COALESCE(tags, tags) OR '{#{t3}}'::i32[] <@ COALESCE(tags, tags)",
            agg.call(->(t) { t.include?(t2) || t.include?(t3) }))
  pair.call("#{t3} = ANY", "#{t3} = ANY(tags)", "'{#{t3}}'::i32[] <@ COALESCE(tags, tags)", agg.call(->(t) { t.include?(t3) }))

  # Project non-key data from the fetched slot. Equality must reject longer
  # arrays, and contained-by must reject candidates sharing just one term.
  single = tags.fetch(back.first)
  common = tags.values.select { |t| t.size == 2 }.tally.max_by(&:last).first
  [
    ["&&", common, "ASC", ->(t) { !(t & common).empty? }],
    ["<@", common, "DESC", ->(t) { (t - common).empty? }],
    ["=", single, "ASC", ->(t) { t == single }]
  ].each do |op, terms, direction, matches|
    hits = tags.keys.select { |i| matches.call(tags.fetch(i)) }.sort_by(&key)
    hits.reverse! if direction == "DESC"
    offset = rng.rand(0..hits.size / 2)
    expected = hits.drop(offset).first(11).flat_map { |i| [i.to_s, tags.fetch(i).size.to_s] }
    ["tags", "COALESCE(tags, tags)"].each do |col|
      out << "# max_cost: 1000000"
      q(out, "II", "SELECT n, cardinality(tags) FROM t WHERE #{col} #{op} '{#{terms.join(',')}}'::i32[] ORDER BY id #{direction} LIMIT 11 OFFSET #{offset}", expected)
    end
  end

  # Append through multiple posting windows. Packed leaves hold more than
  # 256 rows. Removing the sole outlier narrows the offsets.
  outlier = rng.rand(1..8)
  high = [255, 4095, 65535].sample(random: rng)
  drop = rng.rand(0...16)
  stmt(out, "CREATE TABLE packed (id bigint PRIMARY KEY, tags bigint[])")
  stmt(out, "CREATE INDEX packed_gin ON packed USING gin (tags)")
  out << "# max_cost: 1000000"
  out << "# max_query_memory_bytes: 4194304"
  stmt(out, "INSERT INTO packed SELECT g, CASE WHEN g = #{outlier} THEN '{16,#{high}}'::bigint[] " \
            "WHEN g % 17 = 0 THEN NULL WHEN g % 31 = 0 THEN '{}'::bigint[] " \
            "ELSE ARRAY[16::bigint, (g % 16)::bigint] END FROM generate_series(1,2048) AS g")
  [high, drop].each do |term|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, "DELETE FROM packed WHERE tags @> '{#{term}}'::bigint[]")
  end
  present, other = (1..2048).partition { |id| id % 17 != 0 && id % 31 != 0 }
  present.reject! { |id| id == outlier || id % 16 == drop }
  q(out, "II", "SELECT count(*), sum(id) FROM packed",
    [(present.size + other.size).to_s, (present.sum + other.sum).to_s])
  ["tags", "COALESCE(tags, tags)"].each do |col|
    q(out, "II", "SELECT count(*), sum(id) FROM packed WHERE #{col} @> '{16}'::bigint[]",
      [present.size.to_s, present.sum.to_s])
  end

  # One shared tag survives UPDATE. Replace the second tag and add another
  # shared tag. When stride and buckets share a factor, DELETE empties
  # whole lists next to surviving ones in the same leaf (gin.md §5.2).
  stride = rng.rand(4..9)
  keep = rng.rand(0...stride)
  buckets = [16, 62, 70, 74].sample(random: rng)
  out << "# max_cost: 1000000"
  out << "# max_query_memory_bytes: 4194304"
  stmt(out, "UPDATE packed SET tags = ARRAY[16::bigint,17::bigint,20 + id % #{buckets}] WHERE tags @> '{16}'::bigint[]")

  # Write a new minimum into an early survivor and reuse the deleted key.
  # Disjoint writes in one statement keep replaced, inserted and original
  # slots together during the deletion even on disk (leaf-write-cost.md §10).
  present.select! { |id| id % stride == keep }
  low = [-128, -1024, -32768].sample(random: rng)
  survivor = present.first
  out << "# max_cost: 1000000"
  out << "# max_query_memory_bytes: 4194304"
  stmt(out, "WITH widened AS (UPDATE packed SET tags = '{16,17,#{20 + survivor % buckets},#{low}}' WHERE id = #{survivor}), " \
            "added AS (INSERT INTO packed VALUES (#{outlier}, '{#{low}}')) " \
            "DELETE FROM packed WHERE tags @> '{17}'::bigint[] AND id % #{stride} <> #{keep}")
  sample = present.sample(random: rng)
  # A covering projection exposes stale postings that a base-row recheck
  # would discard. Compare the keys with the full scan and our model.
  probes = { 16 => present, 17 => present, sample % 16 => [], high => [], low => [outlier, survivor].sort }
  (-1..2).each do |delta|
    residue = (sample + delta) % buckets
    probes[20 + residue] = present.select { |id| id % buckets == residue }
  end
  probes.each do |tag, hits|
    ["tags", "COALESCE(tags, tags)"].each do |col|
      out << "# max_cost: 1000000"
      q(out, "I", "SELECT id FROM packed WHERE #{col} @> '{#{tag}}'::bigint[] ORDER BY id", hits.map(&:to_s))
    end
  end
  out.join("\n") + "\n"
end

# Removing the two outliers lengthens a prefix. Insert some holes and an
# outlier back, then shrink to one record where a prefix cannot save space.
def gen_leaf_key_patch(seed)
  rng = Random.new(seed)
  stride = rng.rand(3..7)
  base = rng.rand(1..10) * 256
  stem = "tenant#{seed}/docs/"
  out = header(seed, LEAF_KEY_PATCH_REQ, "Editing fixed and variable leaf keys")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end
  %w[bigint text].each do |type|
    table = "keys_#{type}"
    fixed = type == "bigint"
    first, last = fixed ? [-1, 65536] : ["!", "z"]
    key = fixed ? "#{base} + g" : "'#{stem}' || g::text"
    expr = "CASE g WHEN 0 THEN '#{first}'::#{type} WHEN 81 THEN '#{last}'::#{type} ELSE #{key} END"
    source = "SELECT #{expr} AS k, g FROM generate_series(0,81) AS g"
    stmt(out, "CREATE TABLE #{table} (k #{type} PRIMARY KEY, id bigint)")
    write.call("INSERT INTO #{table} #{source}")
    keep = "g <> 0 AND g <> 81 AND g % #{stride} <> 0"
    restore = "g = 81 OR g % #{stride * 2} = #{stride}"
    check = lambda do |predicate, ids|
      expected = ids.map do |id|
        value = fixed ? base + id : "#{stem}#{id}"
        [id == 81 ? last : value, id]
      end.sort.flatten.map(&:to_s)
      ["SELECT k, id FROM #{table} ORDER BY k", "#{source} WHERE #{predicate} ORDER BY k"].each do |sql|
        out << "# max_cost: 1000000"
        q(out, fixed ? "II" : "TI", sql, expected)
      end
    end
    write.call("DELETE FROM #{table} WHERE id = 0 OR id = 81 OR id % #{stride} = 0")
    check.call(keep, (1..80).reject { |i| i % stride == 0 })
    write.call("INSERT INTO #{table} #{source} WHERE #{restore}")
    check.call("(#{keep}) OR (#{restore})", (1..80).reject { |i| i % (2 * stride) == 0 } + [81])
    write.call("DELETE FROM #{table} WHERE id <> 1")
    check.call("g = 1", [1])
  end
  out.join("\n") + "\n"
end

# Delete holes first, then the high unsigned offsets, then the minimum.
# Compare every surviving value with both a fresh insert and a Ruby model.
def gen_packed_array_delete(seed)
  rng = Random.new(seed)
  stride = rng.rand(7..17)
  offset = rng.rand(0...stride)
  out = header(seed, PACKED_ARRAY_DELETE_REQ, "Compacting packed array survivors")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end
  ddl = "(id bigint PRIMARY KEY, tags bigint[])"
  source = "SELECT g, CASE g % 97 WHEN 0 THEN NULL WHEN 1 THEN '{}'::bigint[] " \
           "WHEN 2 THEN '{-1}'::bigint[] WHEN 3 THEN '{0,65536}'::bigint[] " \
           "ELSE ARRAY[10 + g % 19, 10 + g % 23, 10 + g % 17] END FROM generate_series(1,1200) AS g"
  rows = (1..1200).to_h do |id|
    tags = case id % 97
           when 0 then "NULL"
           when 1 then "{}"
           when 2 then "{-1}"
           when 3 then "{0,65536}"
           else "{#{10 + id % 19},#{10 + id % 23},#{10 + id % 17}}"
           end
    [id, tags]
  end
  stmt(out, "CREATE TABLE docs #{ddl}")
  write.call("INSERT INTO docs #{source}")
  filters = []
  [[stride, offset], [97, 2], [97, 3]].each_with_index do |(mod, rem), i|
    write.call("DELETE FROM docs WHERE id % #{mod} = #{rem}")
    rows.delete_if { |id, _| id % mod == rem }
    filters << "g % #{mod} <> #{rem}"
    stmt(out, "CREATE TABLE fresh#{i} #{ddl}")
    write.call("INSERT INTO fresh#{i} #{source} WHERE #{filters.join(' AND ')}")
    expected = rows.flat_map { |id, tags| [id.to_s, tags] }
    ["docs", "fresh#{i}"].each do |table|
      out << "# max_cost: 1000000"
      q(out, "IT", "SELECT id, tags FROM #{table} ORDER BY id", expected)
    end
  end
  out.join("\n") + "\n"
end

# A private zero shifts the old nine-bit range [8,519] past 511. The
# early [8,300] values alone would suggest the original width suffices.
def gen_packed_array_edits(seed)
  rng = Random.new(seed)
  low = rng.rand(4..11)
  high = rng.rand(49..61)
  req = PACKED_ARRAY_DELETE_REQ + %w[dml.update]
  out = header(seed, req, "Patching packed arrays with a new minimum")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end
  shape = "(id bigint PRIMARY KEY, tags bigint[])"
  stmt(out, "CREATE TABLE docs #{shape}")
  original = "CASE WHEN g % 64 = #{high} THEN '{519}'::bigint[] ELSE '{8,300}'::bigint[] END"
  write.call("INSERT INTO docs SELECT g, #{original} FROM generate_series(1,1024) AS g")
  # Include a changed-length row, an empty array and a NULL on either
  # side of the new minimum. Commit again after removing the maximum.
  replacement = "CASE id % 64 WHEN #{low - 1} THEN NULL WHEN #{low + 1} THEN '{}'::bigint[] " \
                "ELSE '{0,13,0}'::bigint[] END"
  write.call("UPDATE docs SET tags = #{replacement} WHERE id % 64 >= #{low - 1} AND id % 64 <= #{low + 1}")
  tags = {low - 1 => "NULL", low => "{0,13,0}", low + 1 => "{}", high => "{519}"}
  rows = (1..1024).to_h { |id| [id, tags.fetch(id % 64, "{8,300}")] }
  [true, false].each do |wide|
    unless wide
      write.call("DELETE FROM docs WHERE id % 64 = #{high}")
      rows.delete_if { |id, _| id % 64 == high }
    end
    table = wide ? "wide_docs" : "narrow_docs"
    stmt(out, "CREATE TABLE #{table} #{shape}")
    source = "CASE g % 64 WHEN #{low - 1} THEN NULL WHEN #{low} THEN '{0,13,0}'::bigint[] " \
             "WHEN #{low + 1} THEN '{}'::bigint[] ELSE #{original} END"
    where = wide ? "" : " WHERE g % 64 <> #{high}"
    write.call("INSERT INTO #{table} SELECT g, #{source} FROM generate_series(1,1024) AS g#{where}")
    ["docs", table].each do |t|
      out << "# max_cost: 1000000"
      q(out, "IT", "SELECT id, tags FROM #{t} ORDER BY id", rows.flat_map { |id, tag| [id.to_s, tag] })
    end
  end
  out.join("\n") + "\n"
end

# Nine term bytes, eight maximum bytes and the trailer leave 45 gap bytes.
# Cross zero and a four-byte carry. Retag endpoints and interior keys.
def gen_gin_run_edits(seed)
  rng = Random.new(seed)
  stride = rng.rand(3..5)
  offset = rng.rand(0...stride)
  out = header(seed, GIN_RUN_EDITS_REQ, "GIN posting edits across bigint prefix boundaries")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end
  probe = lambda do |term, keys|
    ["tags", "COALESCE(tags, tags)"].each do |col|
      out << "# max_cost: 1000000"
      q(out, "I", "SELECT id FROM docs WHERE #{col} @> '{#{term}}'::bigint[] ORDER BY id", keys.map(&:to_s))
    end
  end
  stmt(out, "CREATE TABLE docs (id bigint PRIMARY KEY, n bigint, tags bigint[])")
  write.call("CREATE INDEX docs_tags ON docs USING gin (tags)")
  moved, kept = [], []
  [-(1 << 56), -rng.rand(3..7), (1 << 32) - rng.rand(3..7)].each_with_index do |base, batch|
    write.call("INSERT INTO docs SELECT (#{base})::bigint + g, g, '{10,11,NULL,10}'::bigint[] " \
               "FROM generate_series(0,90) AS g")
    (0..90).each do |n|
      change = n % 46 == 0 || n % 46 == 45 || n % stride == offset
      (change ? moved : kept) << base + n
    end
    next unless batch.zero?

    # Term 10 ends in a 45-key run. One append fills it exactly.
    # Commit each scalar edit separately so disk probes read the new key.
    extra = base + 91
    write.call("INSERT INTO docs VALUES (#{extra},91,'{10}')")
    probe.call(10, base..extra)
    write.call("DELETE FROM docs WHERE id = #{extra}")
    probe.call(10, base...extra)
  end
  write.call("UPDATE docs SET tags = '{12,11,12,NULL}'::bigint[] " \
             "WHERE n % 46 = 0 OR n % 46 = 45 OR n % #{stride} = #{offset}")
  probe.call(10, kept)
  probe.call(12, moved)
  write.call("DELETE FROM docs WHERE tags @> '{10}'::bigint[]")
  probe.call(10, [])
  probe.call(11, moved)

  # Form the largest gap, split it by inserting zero, then restore it.
  # The two extreme keys span the full unsigned 64-bit storage-key range.
  low = -(1 << 63)
  high = (1 << 63) - 1
  write.call("DELETE FROM docs WHERE id = 0")
  write.call("INSERT INTO docs VALUES ('#{low}'::bigint,0,'{13}'),(#{high},0,'{13}')")
  probe.call(13, [low, high])
  write.call("INSERT INTO docs VALUES (0,0,'{13}')")
  probe.call(13, [low, 0, high])
  write.call("DELETE FROM docs WHERE id = 0")
  probe.call(13, [low, high])
  out.join("\n") + "\n"
end

# --- scenario: GIN jsonb_ops (@> / ? / ?| / ?& via the GIN index vs doc::text::jsonb full scan) ---
# A jsonb GIN index gathers candidates from key/value terms (spec/design/gin.md §2.1); the gather is
# lossy, so the residual operator decides. The SAME predicates over `doc::text::jsonb` (a value-exact
# round trip that is not the bare column) are NOT GIN-accelerated and full scan. Expected rows come
# from a by-construction model of PostgreSQL's JsonbDeepContains and key existence
# (json-sql-functions.md §1.2), so no oracle is consulted — this catches a term-extraction or
# gather bug ALL cores might share. Documents mix objects, arrays, nested containers, scalars, and
# strings that also appear as keys (a key term vs a string-value term).
JSONB_KEYS = %w[a b c d].freeze

def jsonb_container?(v) = v.is_a?(Hash) || v.is_a?(Array)

# PostgreSQL's containment: an array contains a bare scalar only at the top level; below it a
# contained value must be the same kind.
def jsonb_contains?(a, b, top: true)
  return a.any? { |x| !jsonb_container?(x) && x == b } if top && a.is_a?(Array) && !jsonb_container?(b)

  if a.is_a?(Hash) && b.is_a?(Hash)
    b.all? { |k, v| a.key?(k) && jsonb_contains?(a[k], v, top: false) }
  elsif a.is_a?(Array) && b.is_a?(Array)
    b.all? do |e|
      if jsonb_container?(e)
        a.any? { |x| x.instance_of?(e.class) && jsonb_contains?(x, e, top: false) }
      else
        a.any? { |x| !jsonb_container?(x) && x == e }
      end
    end
  elsif !jsonb_container?(a) && !jsonb_container?(b)
    a == b
  else
    false
  end
end

def jsonb_has_key?(doc, k)
  case doc
  when Hash then doc.key?(k)
  when Array then doc.any? { |e| e == k }
  when String then doc == k
  else false
  end
end

def gen_gin_jsonb(seed)
  rng = Random.new(seed)
  scalar = lambda do
    [rng.rand(0..2), "x", "a", true, false, nil].sample(random: rng)
  end
  value = lambda do |depth|
    case rng.rand(0..5)
    when 0 then Array.new(rng.rand(0..2)) { scalar.call }
    when 1 then depth.zero? ? scalar.call : JSONB_KEYS.sample(rng.rand(1..2), random: rng).to_h { |k| [k, value.call(depth - 1)] }
    else scalar.call
    end
  end
  docs = (1..16).map do |id|
    doc = case rng.rand(0..9)
          when 0..5 then JSONB_KEYS.sample(rng.rand(0..3), random: rng).to_h { |k| [k, value.call(1)] }
          when 6..7 then Array.new(rng.rand(0..3)) { rng.rand(0..3).zero? ? { JSONB_KEYS.sample(random: rng) => scalar.call } : scalar.call }
          when 8 then ["a", "x", rng.rand(0..2)].sample(random: rng)
          end
    [id, doc]
  end
  docs[rng.rand(0...docs.size)][1] = nil # one SQL NULL document (rand 9 above also yields NULL)
  lit = ->(d) { d.nil? ? "NULL" : "'#{JSON.generate(d)}'" }
  ids_where = ->(pred) { docs.select { |_id, d| !d.nil? && pred.call(d) }.map { |id, _| id.to_s } }

  objects = docs.filter_map { |_id, d| d if d.is_a?(Hash) && !d.empty? }
  arrays = docs.filter_map { |_id, d| d if d.is_a?(Array) && !d.empty? }
  queries = []
  if (o = objects.sample(random: rng))
    queries << o.to_a.sample(rng.rand(1..o.size), random: rng).to_h # present (a sub-object)
  end
  queries << (arrays.sample(random: rng) || [0]).sample(1, random: rng) # an element of some array
  # a nested member of some object: {k: {k2: v}} narrowed to one inner member, or {k: [e]}
  nested = objects.flat_map { |o| o.select { |_k, v| (v.is_a?(Hash) || v.is_a?(Array)) && !v.empty? }.to_a }
  if (k, v = nested.sample(random: rng))
    queries << { k => (v.is_a?(Hash) ? v.to_a.sample(1, random: rng).to_h : v.sample(1, random: rng)) }
  end
  queries << { JSONB_KEYS.sample(random: rng) => scalar.call }         # random member
  queries << { JSONB_KEYS.sample(random: rng) => [scalar.call] }       # random member array
  queries << scalar.call                                              # a bare scalar
  queries << { "zz" => 1 }                                            # absent key
  queries << {}                                                       # term-less: full-scan fallback
  key = (objects.sample(random: rng)&.keys || JSONB_KEYS).sample(random: rng) # usually present
  keys = [JSONB_KEYS.sample(random: rng), ["x", "zz", JSONB_KEYS.sample(random: rng)].sample(random: rng)]

  out = header(seed, GIN_JSONB_REQ, "GIN jsonb_ops (@> / ? / ?| / ?& via the GIN index vs doc::text::jsonb full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb)")
  stmt(out, "CREATE INDEX t_doc_gin ON t USING gin (doc)")
  stmt(out, "INSERT INTO t VALUES #{docs.map { |id, d| "(#{id}, #{lit.call(d)})" }.join(', ')}")

  pair = lambda do |title, pred_sql, exp|
    out << "# #{title}"
    out << "# GIN bound (jsonb_ops term gather + residual recheck)"
    q(out, "I", "SELECT id FROM t WHERE doc #{pred_sql} ORDER BY id", exp)
    out << "# full scan (doc::text::jsonb is not the bare column) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE doc::text::jsonb #{pred_sql} ORDER BY id", exp)
  end
  queries.each do |qd|
    json = JSON.generate(qd)
    pair.call("@> #{json}", "@> '#{json}'", ids_where.call(->(d) { jsonb_contains?(d, qd) }))
  end
  pair.call("? #{key}", "? '#{key}'", ids_where.call(->(d) { jsonb_has_key?(d, key) }))
  pair.call("? x (a string value is not a key)", "? 'x'", ids_where.call(->(d) { jsonb_has_key?(d, "x") }))
  arr = "'{#{keys.join(',')}}'"
  pair.call("?| #{keys.join(',')}", "?| #{arr}", ids_where.call(->(d) { keys.any? { |k| jsonb_has_key?(d, k) } }))
  pair.call("?& #{keys.join(',')}", "?& #{arr}", ids_where.call(->(d) { keys.all? { |k| jsonb_has_key?(d, k) } }))

  out.join("\n") + "\n"
end

# --- scenario: GiST-bounded range containment (r @> Q via the GiST index vs Q <@ r full scan) -----
# `r @> Q` over a GiST-indexed range column descends the resident R-tree to candidate rows
# (spec/design/gist.md §5; query.gist_scan); the SEMANTICALLY IDENTICAL `Q <@ r` (contained-by, the
# constant on the LEFT) is NOT GiST-accelerated (gistMatch only detects `&&` and `col @> const`) and
# full scans. So the metamorphic pair is `r @> Q` vs `Q <@ r` — both mean "r contains Q", the bound
# taken on one side and not the other; both must return identical rows. Expected rows are known by
# construction (r contains a non-empty `[qlo,qhi)` iff r is a non-empty range with r.lo <= qlo and
# qhi <= r.hi; a NULL/empty r never contains a non-empty Q), so no oracle is consulted — this catches
# a GiST consistent-descent bug ALL cores might share, which differential testing alone cannot.
def gen_gist(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, r): a canonical [lo, hi) i32 range from a small domain (so @> admits several rows); one row
  # is NULL and some are empty. r is [lo, hi] (hi exclusive), :empty, or nil.
  rows = ids.map do |id|
    next [id, nil] if id == null_id
    next [id, :empty] if rng.rand(0..5).zero?

    lo = rng.rand(0..8)
    [id, [lo, lo + rng.rand(1..6)]]
  end
  # The by-construction @> oracle for a NON-empty query [qlo, qhi): r contains it iff r is a non-empty
  # range with r.lo <= qlo and qhi <= r.hi (a NULL/empty r never contains a non-empty range).
  matches = lambda do |qlo, qhi|
    rows.select { |_id, r| r.is_a?(Array) && r[0] <= qlo && qhi <= r[1] }.map { |id, _| id.to_s }
  end

  lit = ->(r) { r.nil? ? "NULL" : r == :empty ? "'empty'" : "'[#{r[0]},#{r[1]})'" }
  qr = ->(qlo, qhi) { "int4range(#{qlo}, #{qhi})" }

  out = header(seed, GIST_REQ, "GiST-bounded scan (@> via the GiST index vs <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, r int4range)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, r| "(#{id}, #{lit.call(r)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_r_gist ON t USING gist (r)")

  gpair = lambda do |title, qlo, qhi|
    exp = matches.call(qlo, qhi)
    out << "# #{title}"
    out << "# GiST bound (r @> const -> consistent-descent gather)"
    q(out, "I", "SELECT id FROM t WHERE r @> #{qr.call(qlo, qhi)} ORDER BY id", exp)
    out << "# full scan (const <@ r is the same predicate, not GiST-accelerated) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{qr.call(qlo, qhi)} <@ r ORDER BY id", exp)
  end

  gpair.call("@> a mid singleton {3}=[3,4)", 3, 4)
  gpair.call("@> a small span [2,5)", 2, 5)
  gpair.call("@> a high span [50,60) (likely absent)", 50, 60)

  # Probe the same constructed ranges before and after building a functional GiST.
  # Ground truth comes from the endpoints, independent of either query plan.
  spans = (1..300).map { |id| lo = rng.rand(0..200); [id, lo, lo + rng.rand(0..8)] }
  point = rng.rand(0..200)
  expected = spans.filter_map { |id, lo, hi| id.to_s if lo <= point && point < hi }
  stmt(out, "CREATE TABLE spans (id i32 PRIMARY KEY, lo i32, hi i32)")
  stmt(out, "INSERT INTO spans VALUES #{spans.map { |row| "(#{row.join(',')})" }.join(',')}")
  probe = "SELECT id FROM spans WHERE int4range(lo,hi) @> int4range(#{point},#{point + 1}) ORDER BY id"
  q(out, "I", probe, expected)
  stmt(out, "CREATE INDEX span_expr ON spans USING gist (int4range(lo,hi))")
  q(out, "I", probe, expected)
  q(out, "I", probe.sub("lo,hi", "lo + 0,hi"), expected)

  out.join("\n") + "\n"
end

# --- scenario: a streamed host set-returning function vs the buffered one (extensibility.md §4.2.9) --
def gen_host_srf_stream(seed)
  rng = Random.new(seed)
  lo = rng.rand(1..20)
  hi = lo + rng.rand(30..80)
  m = rng.rand(2..5)
  r = rng.rand(0..m - 1)
  vals = (lo..hi).select { |s| s % m == r }
  n = rng.rand(3..12)
  k = rng.rand(0..n)
  pairs = (k + 1..n).map { |i| [i.to_s, "##{i}"] }

  out = header(seed, HOST_SRF_STREAM_REQ, "host set-returning function (streamed window vs buffered ORDER BY)")
  out.insert(-2, "# load-extension: layouts")
  windows = lambda do |size|
    a = rng.rand(0..size + 1)
    b = rng.rand(0..size + 1)
    [["", 0, nil], ["LIMIT #{a}", 0, a], ["LIMIT #{a} OFFSET #{b}", b, a], ["OFFSET #{b}", b, nil],
     ["LIMIT #{size + 2}", 0, size + 2]]
  end
  windows.call(vals.size).each do |clause, off, lim|
    exp = vals.drop(off)
    exp = exp.first(lim) if lim
    exp = exp.map(&:to_s)
    sql = "SELECT s FROM series(#{lo}, #{hi}) AS s WHERE s % #{m} = #{r}"
    out << "# streamed: #{clause.empty? ? 'the whole set' : clause}"
    q(out, "I", "#{sql} #{clause}".strip, exp)
    out << "# buffered (ORDER BY the kernel's order) — MUST match"
    q(out, "I", "#{sql} ORDER BY s #{clause}".strip, exp)
  end
  windows.call(pairs.size).each do |clause, off, lim|
    exp = pairs.drop(off)
    exp = exp.first(lim) if lim
    sql = "SELECT n, label FROM pairs(#{n}) WHERE n > #{k}"
    out << "# streamed: #{clause.empty? ? 'the whole set' : clause}"
    q(out, "IT", "#{sql} #{clause}".strip, exp.flatten)
    out << "# buffered (ORDER BY the kernel's order) — MUST match"
    q(out, "IT", "#{sql} ORDER BY n #{clause}".strip, exp.flatten)
  end

  out.join("\n") + "\n"
end

def gen_gist_nearest(seed)
  rng = Random.new(seed)
  rows = (1..80).map { |id| [id, (id % 13).zero? ? nil : rng.rand(-20..20)] }
  key = rng.rand(1..20)
  probe = "'##{key}'::band64"
  out = header(seed, %w[query.gist_nearest host.types host.operators host.gist_opclass host.int_gist_opclass
                        ddl.create_table ddl.primary_key ddl.gist_index dml.insert dml.insert_multi_row
                        query.select query.order_by query.order_by_expr query.where_eq query.limit query.offset
                        types.i32 types.f64 cast.explicit cast.string_literal],
               "GiST nearest, commuted probe and exhaustive distance sort")
  out.insert(-2, "# load-extension: layouts")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, v band64, live i32)")
  stmt(out, "INSERT INTO b VALUES " + rows.shuffle(random: rng).map do |id, v|
    "(#{id}, #{v ? "'##{v}'" : 'NULL'}, #{id % 3})"
  end.join(", "))
  stmt(out, "CREATE INDEX b_v ON b USING gist(v)")
  [["<^>", "band_distance"], ["<#>", "band_nullable_distance"]].each do |op, fn|
    candidates = rows.reject { |id, _| (id % 3).zero? }.sort_by do |id, v|
      distance = v && !(op == "<#>" && v.zero?) ? (v - key).abs : 100
      [distance, id]
    end
    [rng.rand(0..7), candidates.size - 6].each do |offset|
      limit = rng.rand(6..12)
      expected = candidates.drop(offset).take(limit).map { |id, _| id.to_s }
      ["#{fn}(v,#{probe})", "v #{op} #{probe}", "#{probe} #{op} v"].each do |order|
        q(out, "I", "SELECT id FROM b WHERE live <> 0 ORDER BY #{order}, id LIMIT #{limit} OFFSET #{offset}", expected)
      end
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GiST over a host type (host-types.md §7) --------------------------------------------
# inet_ops lists << <<= >> >>= && with the indexed column on the left; the host's consistent routine
# descends by the bound `family ‖ bits ‖ prefix`. The commuted spelling (`Q >> addr` for `addr << Q`)
# uses the same bound, while `Q >> (addr + 0)` full-scans. Expected ids come from the inet
# rules: a <<= b iff same family, masklen(a) >= masklen(b) and a's first masklen(b) bits equal b's;
# && iff either contains the other. A NULL addr matches nothing.
def gen_gist_host(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(24, random: rng).sort
  null_id = ids.sample(random: rng)
  # An inet value is [family_bits (32|128), int address, masklen]; IPv6 every fourth row.
  v4 = lambda do
    [32, (10 << 24) | (rng.rand(0..3) << 16) | (rng.rand(0..3) << 8) | rng.rand(0..3), [8, 16, 24, 32, 32].sample(random: rng)]
  end
  v6 = lambda do
    [128, (0x20010db8 << 96) | (rng.rand(0..3) << 80) | rng.rand(0..3), [32, 48, 64, 128, 128].sample(random: rng)]
  end
  rows = ids.each_with_index.map do |id, i|
    next [id, nil] if id == null_id

    [id, (i % 4).zero? ? v6.call : v4.call]
  end
  text = lambda do |(fam, a, m)|
    if fam == 32
      "#{[24, 16, 8, 0].map { |s| (a >> s) & 255 }.join('.')}/#{m}"
    else
      groups = [112, 96, 80, 64, 48, 32, 16, 0].map { |s| ((a >> s) & 0xffff).to_s(16) }
      "#{groups.join(':')}/#{m}"
    end
  end
  prefix = ->(a, fam, bits) { bits.zero? ? 0 : a >> (fam - bits) }
  # x <<= y (x within or equal y)
  within = lambda do |x, y|
    x[0] == y[0] && x[2] >= y[2] && prefix.call(x[1], x[0], y[2]) == prefix.call(y[1], y[0], y[2])
  end
  rels = {
    "<<" => ->(x, y) { within.call(x, y) && x[2] > y[2] },
    "<<=" => within,
    ">>" => ->(x, y) { within.call(y, x) && y[2] > x[2] },
    ">>=" => ->(x, y) { within.call(y, x) },
    "&&" => ->(x, y) { within.call(x, y) || within.call(y, x) },
  }
  commute = { "<<" => ">>", "<<=" => ">>=", ">>" => "<<", ">>=" => "<<=", "&&" => "&&" }

  out = header(seed, GIST_HOST_REQ, "GiST over host types (inet_ops and named band64 classes vs a full scan)")
  out.insert(-2, "# load-extension: inet", "# load-extension: layouts")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, addr inet)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v ? "'#{text.call(v)}'" : 'NULL'})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_addr_gist ON t USING gist (addr inet_ops)")

  queries = Array.new(4) { v4.call } + Array.new(2) { v6.call } + [rows.compact.reject { |_, v| v.nil? }.sample(random: rng)[1]]
  queries.each do |qv|
    lit = "'#{text.call(qv)}'::inet"
    rels.each do |op, rel|
      exp = rows.select { |_id, v| v && rel.call(v, qv) }.map { |id, _| id.to_s }
      out << "# #{op} #{text.call(qv)}: GiST bound (addr #{op} const)"
      q(out, "I", "SELECT id FROM t WHERE addr #{op} #{lit} ORDER BY id", exp)
      out << "# commuted (const #{commute[op]} addr is the same predicate, bound through the commutator) — MUST match"
      q(out, "I", "SELECT id FROM t WHERE #{lit} #{commute[op]} addr ORDER BY id", exp)
      out << "# full scan (addr + 0 names no column) — MUST match"
      q(out, "I", "SELECT id FROM t WHERE #{lit} #{commute[op]} (addr + 0) ORDER BY id", exp)
    end
  end

  # Same column, incompatible key encodings. Only the default class can bound ~=.
  bands = (1..300).map { |id| [id, id == null_id ? nil : rng.rand(0..99)] }
  key = bands.filter_map(&:last).sample(random: rng)
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, v band64)")
  stmt(out, "INSERT INTO b VALUES #{bands.map { |id, v| "(#{id}, #{v ? "'##{v}'" : 'NULL'})" }.join(', ')}")
  probes = {
    "v = '##{key}'::band64" => bands.filter_map { |id, v| id.to_s if v == key },
    "v ~= #{key / 10}" => bands.filter_map { |id, v| id.to_s if v && v / 10 == key / 10 },
  }
  # The predicate probes both argument positions. Only band_ops supports it, with
  # deliberate false positives. Compare the two scans and the lossy traversal.
  radius = rng.rand(0..4)
  near = bands.filter_map { |id, v| id.to_s if v && (v - key).abs <= radius }
  probes["band_near(v, '##{key}'::band64, #{radius}::f32)"] = near
  probes["band_near('##{key}'::band64, v, #{radius}::f64)"] = near
  # Multiple probes including an empty interval and NULL in either argument.
  targets = [[key, radius], [rng.rand(0..99), 0], [120, 3], [nil, 1], [key, nil]]
  stmt(out, "CREATE TABLE p (id i32 PRIMARY KEY, q band64, r f32)")
  stmt(out, "INSERT INTO p VALUES " + targets.each_with_index.map do |(v, r), i|
    "(#{i}, #{v ? "'##{v}'" : "NULL"}, #{r || "NULL"})"
  end.join(", "))
  joined = targets.each_with_index.flat_map do |(v, r), i|
    ids = bands.filter_map { |id, x| id if x && v && r && (x - v).abs <= r }
    ids = ["NULL"] if ids.empty?
    ids.flat_map { |id| [i.to_s, id.to_s] }
  end
  [nil, "band_eq_ops", "band_ops"].each do |opclass|
    stmt(out, "CREATE INDEX b_#{opclass} ON b USING gist (v #{opclass})") if opclass
    probes.each { |pred, exp| q(out, "I", "SELECT id FROM b WHERE #{pred} ORDER BY id", exp) }
    q(out, "II", "SELECT p.id, b.id FROM p LEFT JOIN b ON band_near(p.q, b.v, p.r) ORDER BY p.id, b.id", joined)
  end

  out.join("\n") + "\n"
end

# --- fixed array probes on scalar host keys (extensibility.md §4.2.2) ----------------------------
def gen_host_array_ops(seed)
  rng = Random.new(seed)
  out = header(seed, HOST_ARRAY_OPS_REQ, "host array operators vs named function scans")
  out.insert(-2, "# load-extension: layouts")
  # The first two terms agree for the 128 bytes GIN stores. Only one should survive recheck.
  prefix = "x" * 128
  rows = [[1, ["#{prefix}a"], -1], [2, ["#{prefix}b"], 0], [3, nil, nil], [4, [], 10]]
  (5..300).each do |id|
    rows << [id, ["w#{id}", "g#{rng.rand(20)}"], rng.rand(-100..99)]
  end
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, s wordset, v band64)")
  stmt(out, "INSERT INTO t VALUES " + rows.map do |id, words, v|
    "(#{id}, #{words ? "'#{words.join(',')}'" : 'NULL'}, #{v ? "'##{v}'" : 'NULL'})"
  end.join(", "))
  stmt(out, "CREATE INDEX t_s ON t USING gin (s wordset_ops)")
  stmt(out, "CREATE INDEX t_v ON t USING gist (v band_ops)")

  array = ->(xs, type) { "'{#{xs.map { |x| x || 'NULL' }.join(',')}}'::#{type}[]" }
  word = "w#{rng.rand(5..300)}"
  [[word, nil, word, "g#{rng.rand(20)}", "#{prefix}a"], [], [nil]].each do |keys|
    probe = array.call(keys, "text")
    exp = rows.filter_map { |id, words, _| id.to_s if words && words.intersect?(keys) }
    ["s ?| #{probe}", "#{probe} |? s", "wordset_any(s, #{probe})"].each do |pred|
      q(out, "I", "SELECT id FROM t WHERE #{pred} ORDER BY id", exp)
    end
  end
  # The array overload takes i64[] even when the probe needs element widening.
  band = rng.rand(0..9)
  [[-1, nil, band, band], [], [nil]].each do |bands|
    probe = array.call(bands, "i64")
    narrow = array.call(bands, "i32")
    exp = rows.filter_map { |id, _, v| id.to_s if v && bands.include?(v / 10) }
    ["v ~= #{probe}", "v ~= #{narrow}", "band_has(v, #{probe})"].each do |pred|
      q(out, "I", "SELECT id FROM t WHERE #{pred} ORDER BY id", exp)
    end
  end
  out.join("\n") + "\n"
end

# --- the inet model of host_key / host_span (host-types.md §11) -----------------------------------
# An inet value is [family_bits (32|128), int address, masklen]. Its body orders as PostgreSQL's
# network_cmp: family, then the network (the address masked to masklen), then masklen, then the
# whole address — host_inet_key compares the same tuple.
def host_inet_v4(rng)
  [32, (10 << 24) | (rng.rand(0..3) << 16) | (rng.rand(0..3) << 8) | rng.rand(0..3), [8, 16, 24, 32, 32].sample(random: rng)]
end

def host_inet_v6(rng)
  [128, (0x20010db8 << 96) | (rng.rand(0..3) << 80) | rng.rand(0..3), [32, 64, 128, 128].sample(random: rng)]
end

def host_inet_text((fam, a, m))
  if fam == 32
    "#{[24, 16, 8, 0].map { |sh| (a >> sh) & 255 }.join('.')}/#{m}"
  else
    "#{[112, 96, 80, 64, 48, 32, 16, 0].map { |sh| ((a >> sh) & 0xffff).to_s(16) }.join(':')}/#{m}"
  end
end

def host_inet_key((fam, a, m))
  net = m.zero? ? 0 : (a >> (fam - m)) << (fam - m)
  [fam, net, m, a]
end

def host_inet_lit(v) = "'#{host_inet_text(v)}'::inet"

# Compute network and broadcast independently, including partial bytes.
# A stored prefix and either computed key must produce identical partitions.
def gen_network_fold(seed)
  rng = Random.new(seed)
  out = header(seed, %w[host.types ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
                        query.select query.where_eq query.aggregates query.order_by query.order_by_expr
                        query.group_by query.group_by_expr cast.explicit cast.string_literal types.i32
                        resource.cost_limit], "network callbacks as direct grouping keys")
  out.insert(-2, "# load-extension: inet")
  stmt(out, "CREATE TABLE t(id i32 PRIMARY KEY, a inet, prefix cidr, last_addr inet)")
  rows = []
  [32, 128].each do |width|
    [0, 1, 7, 8, width / 2, width - 1, width, rng.rand(0..width)].each do |bits|
      suffix = (1 << (width - bits)) - 1
      net = rng.rand(1 << width) & ~suffix
      rng.rand(3..12).times do
        addr = net | rng.rand(suffix + 1)
        rows << [[width, addr, bits], [width, net, bits], [width, net | suffix, bits]]
      end
    end
  end
  rows.shuffle!(random: rng)
  ids = rows.each_index.to_a
  ids.each_slice(64) do |chunk|
    tuples = chunk.map do |i|
      a, prefix, last = rows[i]
      "(#{i},#{host_inet_lit(a)},'#{host_inet_text(prefix)}'::cidr,#{host_inet_lit(last)})"
    end
    stmt(out, "INSERT INTO t VALUES #{tuples.join(',')}")
  end
  q(out, "I", "SELECT count(*) FROM t WHERE network(a)=prefix AND broadcast(a)=last_addr", [rows.size.to_s])
  expected = ids.group_by { |i| rows[i][1] }.values.flat_map { |group| [group.min.to_s, group.size.to_s, group.sum.to_s] }
  %w[prefix network(a) broadcast(a)].each do |key|
    out << "# max_cost: 50000"
    q(out, "III", "SELECT min(id),count(*),sum(id) FROM t GROUP BY #{key} ORDER BY min(id)", expected)
  end
  out.join("\n") + "\n"
end

# --- scenario: host-typed key bounds (indexes.md §5.1, host-types.md §4) ---------------------------
# An inet PRIMARY KEY k, a secondary B-tree index on the inet column a, and a composite PK (g, k)
# seek like a bytea key; `k + 0` (inet + i64 → inet, the same value) is a host-operator call the bound
# detectors do not see through, so it full-scans. Every bounded spelling must return the rows of its
# `+ 0` twin, which are computed by construction from the body order. Filler keys (172.16.x.x, ids at
# FILLER_BASE) put the keys past one leaf; every query clips them with `id < FILLER_BASE`.
def gen_host_key(seed)
  rng = Random.new(seed)
  vals = []
  while vals.size < 26
    v = vals.size % 4 == 3 ? host_inet_v6(rng) : host_inet_v4(rng)
    vals << v unless vals.any? { |w| host_inet_key(w) == host_inet_key(v) }
  end
  domain = Array.new(4) { host_inet_v4(rng) } + [host_inet_v6(rng)]
  ids = (1..60).to_a.sample(vals.size, random: rng)
  # [id, k, a, g]
  rows = vals.each_with_index.map { |k, i| [ids[i], k, rng.rand(6).zero? ? nil : domain.sample(random: rng), i % 3] }
  cmp = ->(x, y) { host_inet_key(x) <=> host_inet_key(y) }
  eq = ->(x, y) { !x.nil? && !y.nil? && cmp.call(x, y).zero? }
  sorted_ids = ->(rs) { rs.map { |r| r[0] }.sort.map(&:to_s) }

  out = header(seed, HOST_KEY_REQ, "host-typed key bounds (inet PK / index / composite PK seek vs `k + 0` full scan)")
  out.insert(-2, "# load-extension: inet")
  stmt(out, "CREATE TABLE t (k inet PRIMARY KEY, id i32, a inet)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, k, a, _g| "(#{host_inet_lit(k)}, #{id}, #{a ? host_inet_lit(a) : 'NULL'})" }.join(', ')}")
  filler(out, "t", "('172.16.' || (g / 256)::text || '.' || (g % 256)::text)::inet, #{FILLER_BASE} + g, NULL::inet")
  stmt(out, "CREATE INDEX t_a ON t (a)")
  stmt(out, "CREATE INDEX t_mask ON t (abs(masklen(a)))")
  stmt(out, "CREATE TABLE c (g i32, k inet, id i32, PRIMARY KEY (g, k))")
  stmt(out, "INSERT INTO c SELECT id % 3, k, id FROM t")

  pair = lambda do |title, fast, slow, exp, table: "t"|
    out << "# #{title}: bound"
    q(out, "I", "SELECT id FROM #{table} WHERE #{fast} AND id < #{FILLER_BASE} ORDER BY id", exp)
    out << "# full scan (+ 0 defeats the bound) — MUST match"
    q(out, "I", "SELECT id FROM #{table} WHERE #{slow} AND id < #{FILLER_BASE} ORDER BY id", exp)
  end

  check = lambda do
    keys = rows.map { |r| r[1] }
    k1 = keys.sample(random: rng)
    absent = host_inet_v4(rng)
    pair.call("k = #{host_inet_text(k1)}", "k = #{host_inet_lit(k1)}", "k + 0 = #{host_inet_lit(k1)}",
              sorted_ids.call(rows.select { |r| eq.call(r[1], k1) }))
    pair.call("k = #{host_inet_text(absent)} (maybe absent)", "k = #{host_inet_lit(absent)}",
              "k + 0 = #{host_inet_lit(absent)}", sorted_ids.call(rows.select { |r| eq.call(r[1], absent) }))
    lo, hi = keys.sample(2, random: rng).sort { |x, y| cmp.call(x, y) }
    in_range = ->(r) { cmp.call(r[1], lo) >= 0 && cmp.call(r[1], hi) <= 0 }
    pair.call("k BETWEEN #{host_inet_text(lo)} AND #{host_inet_text(hi)}",
              "k BETWEEN #{host_inet_lit(lo)} AND #{host_inet_lit(hi)}",
              "k + 0 BETWEEN #{host_inet_lit(lo)} AND #{host_inet_lit(hi)}", sorted_ids.call(rows.select(&in_range)))
    pair.call("k > #{host_inet_text(lo)} AND k < #{host_inet_text(hi)}",
              "k > #{host_inet_lit(lo)} AND k < #{host_inet_lit(hi)}",
              "k + 0 > #{host_inet_lit(lo)} AND k + 0 < #{host_inet_lit(hi)}",
              sorted_ids.call(rows.select { |r| cmp.call(r[1], lo).positive? && cmp.call(r[1], hi).negative? }))
    set = keys.sample(3, random: rng) + [absent]
    pair.call("k IN (…)", "k IN (#{set.map { |v| host_inet_lit(v) }.join(', ')})",
              "k + 0 IN (#{set.map { |v| host_inet_lit(v) }.join(', ')})",
              sorted_ids.call(rows.select { |r| set.any? { |v| eq.call(r[1], v) } }))
    pair.call("k = ANY (ARRAY[…])", "k = ANY (ARRAY[#{set.map { |v| host_inet_lit(v) }.join(', ')}])",
              "k + 0 = ANY (ARRAY[#{set.map { |v| host_inet_lit(v) }.join(', ')}])",
              sorted_ids.call(rows.select { |r| set.any? { |v| eq.call(r[1], v) } }))
    av = domain.sample(random: rng)
    pair.call("a = #{host_inet_text(av)} (index)", "a = #{host_inet_lit(av)}", "a + 0 = #{host_inet_lit(av)}",
              sorted_ids.call(rows.select { |r| eq.call(r[2], av) }))
    # The mask in the inet model is nonnegative. NULL addresses satisfy neither predicate.
    bits = av.last
    pair.call("mask length (expression index)", "abs(masklen(a)) = #{bits}", "abs(masklen(a)) + 0 = #{bits}",
              sorted_ids.call(rows.select { |r| r[2]&.last == bits }))
    pair.call("mask length (commuted range)", "#{bits} <= abs(masklen(a))", "#{bits} <= abs(masklen(a)) + 0",
              sorted_ids.call(rows.select { |r| r[2] && r[2].last >= bits }))
    alo, ahi = domain.sample(2, random: rng).sort { |x, y| cmp.call(x, y) }
    pair.call("a >= #{host_inet_text(alo)} AND a <= #{host_inet_text(ahi)} (index range)",
              "a >= #{host_inet_lit(alo)} AND a <= #{host_inet_lit(ahi)}",
              "a + 0 >= #{host_inet_lit(alo)} AND a + 0 <= #{host_inet_lit(ahi)}",
              sorted_ids.call(rows.select { |r| !r[2].nil? && cmp.call(r[2], alo) >= 0 && cmp.call(r[2], ahi) <= 0 }))
    aset = domain.sample(2, random: rng)
    pair.call("a IN (…) (index key set)", "a IN (#{aset.map { |v| host_inet_lit(v) }.join(', ')})",
              "a + 0 IN (#{aset.map { |v| host_inet_lit(v) }.join(', ')})",
              sorted_ids.call(rows.select { |r| aset.any? { |v| eq.call(r[2], v) } }))
    g = rng.rand(0..2)
    pair.call("g = #{g} AND k IN (…) (composite PK)", "g = #{g} AND k IN (#{set.map { |v| host_inet_lit(v) }.join(', ')})",
              "g + 0 = #{g} AND k + 0 IN (#{set.map { |v| host_inet_lit(v) }.join(', ')})",
              sorted_ids.call(rows.select { |r| r[0] % 3 == g && set.any? { |v| eq.call(r[1], v) } }), table: "c")
    pair.call("g IN (0, #{g}) AND k = #{host_inet_text(k1)} (composite tuple set)",
              "g IN (0, #{g}) AND k = #{host_inet_lit(k1)}", "g + 0 IN (0, #{g}) AND k + 0 = #{host_inet_lit(k1)}",
              sorted_ids.call(rows.select { |r| [0, g].include?(r[0] % 3) && eq.call(r[1], k1) }), table: "c")
    # An index-nested-loop join: probes on the PK (k) and the secondary index (a).
    probes = keys.sample(3, random: rng) + [absent]
    stmt(out, "DELETE FROM p")
    stmt(out, "INSERT INTO p VALUES #{probes.each_with_index.map { |v, i| "(#{i + 1}, #{host_inet_lit(v)})" }.join(', ')}, (#{probes.size + 1}, NULL)")
    exp = probes.each_with_index.flat_map do |v, i|
      rows.select { |r| eq.call(r[1], v) }.map { |r| [i + 1, r[0]] }
    end.sort.flat_map { |x, y| [x.to_s, y.to_s] }
    out << "# index-nested-loop on the inet PK"
    q(out, "II", "SELECT p.pid, t.id FROM p JOIN t ON t.k = p.addr ORDER BY p.pid, t.id", exp)
    out << "# full scan (+ 0 defeats the seek) — MUST match"
    q(out, "II", "SELECT p.pid, t.id FROM p JOIN t ON t.k + 0 = p.addr ORDER BY p.pid, t.id", exp)
    exp = probes.each_with_index.flat_map do |v, i|
      rows.select { |r| eq.call(r[2], v) }.map { |r| [i + 1, r[0]] }
    end.sort.flat_map { |x, y| [x.to_s, y.to_s] }
    out << "# index-nested-loop on the inet index"
    q(out, "II", "SELECT p.pid, t.id FROM p JOIN t ON t.a = p.addr ORDER BY p.pid, t.id", exp)
    out << "# full scan (+ 0 defeats the seek) — MUST match"
    q(out, "II", "SELECT p.pid, t.id FROM p JOIN t ON t.a + 0 = p.addr ORDER BY p.pid, t.id", exp)
  end

  stmt(out, "CREATE TABLE p (pid i32 PRIMARY KEY, addr inet)")
  check.call
  # Maintenance under the relation: a bounded UPDATE moves rows into a, a bounded DELETE removes a key.
  target = domain.sample(random: rng)
  moved = rows.sample(3, random: rng).map { |r| r[1] }
  stmt(out, "UPDATE t SET a = #{host_inet_lit(target)} WHERE k IN (#{moved.map { |v| host_inet_lit(v) }.join(', ')})")
  rows = rows.map { |r| moved.any? { |v| eq.call(r[1], v) } ? [r[0], r[1], target, r[3]] : r }
  victim = rows.sample(random: rng)
  stmt(out, "DELETE FROM t WHERE k = #{host_inet_lit(victim[1])}")
  stmt(out, "DELETE FROM c WHERE k = #{host_inet_lit(victim[1])}")
  rows = rows.reject { |r| r[0] == victim[0] }
  check.call
  out.join("\n") + "\n"
end

# --- scenario: the span atom over a host column (packed-leaf.md Track A4) ----------------------------
# `a = k` / `a <> k` over an inet column compares the stored body with the constant's body; `a + 0`
# keeps the leaf generic. Counts, the ordered rows and the columnar projection lane must agree.
def gen_host_span(seed)
  rng = Random.new(seed)
  domain = Array.new(4) { host_inet_v4(rng) } + Array.new(2) { host_inet_v6(rng) }
  rows = (1..30).map { |id| [id, rng.rand(6).zero? ? nil : domain.sample(random: rng)] }
  eq = ->(x, y) { !x.nil? && host_inet_key(x) == host_inet_key(y) }

  out = header(seed, HOST_SPAN_REQ, "host span atom (stored-body equality vs the evaluator)")
  out.insert(-2, "# load-extension: inet")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a inet)")
  rows.each_slice(10) do |chunk|
    stmt(out, "INSERT INTO t VALUES #{chunk.map { |id, a| "(#{id}, #{a ? host_inet_lit(a) : 'NULL'})" }.join(', ')}")
  end
  (domain.sample(3, random: rng) + [host_inet_v6(rng)]).each do |k|
    lit = host_inet_lit(k)
    ids = rows.select { |_id, a| eq.call(a, k) }.map { |id, _| id.to_s }
    out << "# a = #{host_inet_text(k)}: span atom"
    q(out, "I", "SELECT id FROM t WHERE a = #{lit} ORDER BY id", ids)
    out << "# the columnar projection lane (no ORDER BY) — MUST match"
    out << "query I rowsort" << "SELECT id FROM t WHERE #{lit} = a" << "----"
    out.concat(ids.sort)
    out << ""
    out << "# not a span atom — MUST match"
    q(out, "I", "SELECT id FROM t WHERE a + 0 = #{lit} ORDER BY id", ids)
    ne = [rows.count { |_id, a| !a.nil? && !eq.call(a, k) }.to_s]
    out << "# a <> #{host_inet_text(k)}: span atom"
    q(out, "I", "SELECT count(*) FROM t WHERE a <> #{lit}", ne)
    out << "# not a span atom — MUST match"
    q(out, "I", "SELECT count(*) FROM t WHERE a + 0 <> #{lit}", ne)
  end
  out.join("\n") + "\n"
end

# --- scenario: partial GiST index (gist.md §5.1) ----------------------------------------------------
# A partial GiST index `USING gist (r) WHERE live` holds only the live rows. `live AND r && Q` implies
# its predicate, so the planner descends it; `live AND Q && COALESCE(r, r)` is the same predicate with no
# accelerable conjunct, so it full-scans. A plain `r && Q` must NOT use the partial index (the prover
# rejects it) and must still see the non-live rows. Rows are known by construction (a non-empty r
# overlaps a non-empty [qlo, qhi) iff r.lo < qhi and qlo < r.hi). An UPDATE then flips some rows' live,
# moving them into and out of the index, and the pairs repeat.
def gen_gist_partial(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  rows = ids.map do |id|
    r = case rng.rand(0..7)
        when 0 then nil
        when 1 then :empty
        else
          lo = rng.rand(0..10)
          [lo, lo + rng.rand(1..5)]
        end
    live = [true, true, false, nil][rng.rand(0..3)]
    [id, r, live]
  end
  overlaps = ->(r, qlo, qhi) { r.is_a?(Array) && r[0] < qhi && qlo < r[1] }
  lit = ->(r) { r.nil? ? "NULL" : r == :empty ? "'empty'" : "'[#{r[0]},#{r[1]})'" }
  blit = ->(b) { b.nil? ? "NULL" : b.to_s }

  out = header(seed, GIST_PARTIAL_REQ, "partial GiST index (live AND r && Q vs a COALESCE full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, r int4range, live boolean)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, r, l| "(#{id}, #{lit.call(r)}, #{blit.call(l)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_r_live ON t USING gist (r) WHERE live")

  pairs = lambda do |qlo, qhi|
    q = "int4range(#{qlo}, #{qhi})"
    live_exp = rows.select { |_, r, l| l == true && overlaps.call(r, qlo, qhi) }.map { |id, _, _| id.to_s }
    all_exp = rows.select { |_, r, _| overlaps.call(r, qlo, qhi) }.map { |id, _, _| id.to_s }
    out << "# partial GiST bound (live AND r && #{q})"
    q(out, "I", "SELECT id FROM t WHERE live AND r && #{q} ORDER BY id", live_exp)
    out << "# full scan (COALESCE hides the column) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE live AND #{q} && COALESCE(r, r) ORDER BY id", live_exp)
    out << "# no implication: the partial index must not serve, every overlapping row returns"
    q(out, "I", "SELECT id FROM t WHERE r && #{q} ORDER BY id", all_exp)
  end

  pairs.call(2, 5)
  pairs.call(7, 9)
  flip = ids.sample(5, random: rng).sort
  stmt(out, "UPDATE t SET live = NOT COALESCE(live, false) WHERE id IN (#{flip.join(', ')})")
  rows = rows.map { |id, r, l| flip.include?(id) ? [id, r, !(l || false)] : [id, r, l] }
  pairs.call(2, 5)
  pairs.call(0, 20)

  out.join("\n") + "\n"
end

# --- scenario: multi-column GiST gather (room = c AND during && Q via gist (room, during) vs a full scan)
# A multi-column GiST index serves a read only when the WHERE constrains every key column (spec/design/
# gist.md §5.2). `room = c AND during && Q` takes the bound; `room + 0 = c AND during && Q` is the same
# predicate with the scalar column hidden in arithmetic, so no bound applies and it full-scans. A lone
# `during && Q` leaves `room` unconstrained and must still return rows whose room is NULL (they are not
# in the index). Expected rows are known by construction.
def gen_gist_multicol(seed)
  rng = Random.new(seed)
  ids = (1..50).to_a.sample(18, random: rng).sort
  rows = ids.map do |id|
    room = rng.rand(0..5).zero? ? nil : rng.rand(1..3)
    r = case rng.rand(0..7)
        when 0 then nil
        when 1 then :empty
        else
          lo = rng.rand(0..12)
          [lo, lo + rng.rand(1..5)]
        end
    [id, room, r]
  end
  overlaps = ->(r, qlo, qhi) { r.is_a?(Array) && r[0] < qhi && qlo < r[1] }
  lit = ->(r) { r.nil? ? "NULL" : r == :empty ? "'empty'" : "'[#{r[0]},#{r[1]})'" }
  ilit = ->(v) { v.nil? ? "NULL" : v.to_s }

  out = header(seed, GIST_MULTICOL_REQ, "multi-column GiST (room = c AND during && Q vs room + 0 = c)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, room i32, during int4range)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, room, r| "(#{id}, #{ilit.call(room)}, #{lit.call(r)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_rd ON t USING gist (room, during)")

  check = lambda do |room, qlo, qhi|
    q = "int4range(#{qlo}, #{qhi})"
    both = rows.select { |_, rm, r| rm == room && overlaps.call(r, qlo, qhi) }.map { |id, _, _| id.to_s }
    lone = rows.select { |_, _, r| overlaps.call(r, qlo, qhi) }.map { |id, _, _| id.to_s }
    out << "# multi-column GiST bound (room = #{room} AND during && #{q})"
    q(out, "I", "SELECT id FROM t WHERE room = #{room} AND during && #{q} ORDER BY id", both)
    out << "# full scan (room + 0 hides the column) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE room + 0 = #{room} AND during && #{q} ORDER BY id", both)
    out << "# room unconstrained: NULL-room rows must still be found"
    q(out, "I", "SELECT id FROM t WHERE during && #{q} ORDER BY id", lone)
  end

  check.call(1, 2, 6)
  check.call(2, 0, 20)
  moved = ids.sample(6, random: rng).sort
  stmt(out, "UPDATE t SET room = 3 WHERE id IN (#{moved.join(', ')})")
  rows = rows.map { |id, room, r| moved.include?(id) ? [id, 3, r] : [id, room, r] }
  gone = ids.sample(3, random: rng).sort
  stmt(out, "DELETE FROM t WHERE id IN (#{gone.join(', ')})")
  rows = rows.reject { |id, _, _| gone.include?(id) }
  check.call(3, 4, 9)
  check.call(1, 0, 20)

  out.join("\n") + "\n"
end

# --- scenario: GiST scalar `=` gather (col = c via the GiST index vs col >= c AND col <= c full scan)
# A `scalar_col = const` over a GiST-indexed FIXED-WIDTH scalar column gathers via the scalar `=`
# opclass's resident R-tree (spec/design/gist.md §6; query.gist_scalar_scan). The SEMANTICALLY
# IDENTICAL `col >= c AND col <= c` (a range predicate over a total order, ≡ `col = c`) is NOT a `=`
# conjunct, so it takes NO GiST bound and full-scans (the column is non-PK with only a GiST index, so
# no PK / B-tree range bound applies either). The metamorphic pair is `room = c` vs
# `room >= c AND room <= c` — both mean "room equals c", the GiST `=` bound taken on one side and not
# the other; both must return identical rows. Expected rows are known by construction (a row matches
# iff its room is non-NULL and equals c), so no oracle is consulted — this catches a scalar-GiST gather
# bug ALL cores might share, which differential testing alone cannot.
def gen_gist_scalar(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, room): a small room domain so `=` admits duplicates; one row is NULL.
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, rng.rand(0..5)]
  end
  matches = lambda do |c|
    rows.select { |_id, room| !room.nil? && room == c }.map { |id, _| id.to_s }
  end

  out = header(seed, GIST_SCALAR_REQ, "GiST scalar `=` gather (room = c via the GiST index vs the range predicate full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, room i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, room| "(#{id}, #{room.nil? ? 'NULL' : room})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_room_gist ON t USING gist (room)")

  epair = lambda do |title, c|
    exp = matches.call(c)
    out << "# #{title}"
    out << "# GiST `=` bound (room = const -> consistent-descent gather)"
    q(out, "I", "SELECT id FROM t WHERE room = #{c} ORDER BY id", exp)
    out << "# full scan (room >= c AND room <= c is the same predicate, not GiST-accelerated) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE room >= #{c} AND room <= #{c} ORDER BY id", exp)
  end

  epair.call("= a low value (likely several rows)", 1)
  epair.call("= a mid value", 3)
  epair.call("= a high value (likely absent)", 9)

  out.join("\n") + "\n"
end

# --- scenario: GiST scalar `=` over the float and interval classes (gist.md §6) ---------------------
# Each value carries its equality class: -0/+0 share one, NaN is equal to itself, and an interval's
# class is its span (months × 30 days + days, then micros) — '1 mon', '30 days' and '720:00:00' are
# one class. `x = c` through the GiST index and `x >= c AND x <= c` (no GiST strategy) must match.
GIST_WIDE_FLOATS = [["-0.0", 0], ["0.0", 0], ["1.5", 1], ["2.25", 2], ["'NaN'", 3], ["'Infinity'", 4],
                    ["'-Infinity'", 5]].freeze
GIST_WIDE_INTERVALS = [["'1 mon'", 30], ["'30 days'", 30], ["'720:00:00'", 30], ["'1 day'", 1],
                       ["'24:00:00'", 1], ["'2 days'", 2], ["'-1 mon'", -30], ["'1 year'", 360]].freeze

def gen_gist_scalar_wide(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil, nil] if id == null_id

    [id, GIST_WIDE_FLOATS.sample(random: rng), GIST_WIDE_INTERVALS.sample(random: rng)]
  end
  out = header(seed, GIST_SCALAR_WIDE_REQ, "GiST scalar `=` over f64 and interval vs the paired-inequality full scan")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, x f64, d interval)")
  values = rows.map do |id, f, i|
    "(#{id}, #{f.nil? ? 'NULL' : "#{f[0]}::f64"}, #{i.nil? ? 'NULL' : "#{i[0]}::interval"})"
  end
  stmt(out, "INSERT INTO t VALUES #{values.join(', ')}")
  stmt(out, "CREATE INDEX t_x_gist ON t USING gist (x)")
  stmt(out, "CREATE INDEX t_d_gist ON t USING gist (d)")
  pair = lambda do |col, lit, cls, at|
    exp = rows.select { |r| r[at] && r[at][1] == cls }.map { |r| r[0].to_s }
    out << "# GiST `=` bound vs the full-scan spelling — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{col} = #{lit} ORDER BY id", exp)
    q(out, "I", "SELECT id FROM t WHERE #{col} >= #{lit} AND #{col} <= #{lit} ORDER BY id", exp)
  end
  GIST_WIDE_FLOATS.sample(3, random: rng).each { |lit, cls| pair.call("x", "#{lit}::f64", cls, 1) }
  GIST_WIDE_INTERVALS.sample(3, random: rng).each { |lit, cls| pair.call("d", "#{lit}::interval", cls, 2) }

  # An interval primary key under the secondary-index order walk: the walk peels the 16-byte PK
  # suffix off each index entry (cost.md §3); `n + 0` keeps the eager sort. n is distinct, so the
  # window is a total order.
  spans = (1..12).to_a.sample(8, random: rng)
  ns = (1..50).to_a.sample(8, random: rng)
  wrows = spans.each_with_index.map { |h, i| [i + 1, h, ns[i]] }
  stmt(out, "CREATE TABLE w (k interval PRIMARY KEY, id i32, n i32)")
  stmt(out, "INSERT INTO w VALUES #{wrows.map { |id, h, n| "('#{h} hours', #{id}, #{n})" }.join(', ')}")
  stmt(out, "CREATE INDEX w_n ON w (n)")
  limit = rng.rand(1..6)
  exp = wrows.sort_by { |_id, _h, n| n }.first(limit).map { |id, _, _| id.to_s }
  out << "# index-order walk over an interval PK vs the eager sort — MUST match"
  q(out, "I", "SELECT id FROM w ORDER BY n LIMIT #{limit}", exp)
  q(out, "I", "SELECT id FROM w ORDER BY n + 0 LIMIT #{limit}", exp)
  out.join("\n") + "\n"
end

# --- scenario: an EXCLUDE USING btree backing index as an access path (gist.md §7.2) --------------
# `EXCLUDE (code WITH =, tag WITH =)` — btree, PostgreSQL's default method — backs itself with an
# ordinary non-unique ordered index on (code, tag), which bounds `code = c` like any index; a partial
# `EXCLUDE (code WITH =) WHERE (live)` backs itself with a partial ordered index, which bounds
# `live AND code = c` (the predicate conjunct present, indexes.md §9). Writing the column as `code + 0`
# leaves no bare-column bound, so the same predicate full-scans. Each pair must return identical
# by-construction rows (a row matches iff its code equals c, and — for the partial pair — it is live):
# this catches an exclusion-backing-index maintenance or bound bug ALL cores might share.
def gen_exclude_btree(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(16, random: rng).sort
  # (id, code, tag, live): (code, tag) pairs are distinct (the btree exclusion), live codes are
  # distinct (the partial one); one row has a NULL code (never conflicts).
  used_pairs = {}
  live_codes = {}
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil, "n", true] if id == null_id

    code = tag = nil
    loop do
      code = rng.rand(0..5)
      tag = %w[a b c].sample(random: rng)
      break unless used_pairs[[code, tag]]
    end
    used_pairs[[code, tag]] = true
    live = !live_codes[code] && rng.rand(0..1).zero?
    live_codes[code] = true if live
    [id, code, tag, live]
  end
  matches = lambda do |c, live_only|
    rows.select { |_id, code, _tag, live| code == c && (!live_only || live) }.map { |id, *| id.to_s }
  end
  lit = ->(v) { v.nil? ? "NULL" : v.is_a?(String) ? "'#{v}'" : v.to_s }

  out = header(seed, EXCLUDE_BTREE_REQ, "EXCLUDE USING btree backing index (code = c bounded vs code + 0 = c full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, code i32, tag text, live boolean, " \
            "EXCLUDE (code WITH =, tag WITH =), EXCLUDE (code WITH =) WHERE (live))")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r.map { |v| lit.call(v) }.join(', ')})" }.join(', ')}")

  [0, 3, 9].each do |c|
    out << "# code = #{c}: the exclusion's ordered index bounds the scan"
    q(out, "I", "SELECT id FROM t WHERE code = #{c} ORDER BY id", matches.call(c, false))
    out << "# code + 0 = #{c}: the same predicate, no bound — MUST match"
    q(out, "I", "SELECT id FROM t WHERE code + 0 = #{c} ORDER BY id", matches.call(c, false))
    out << "# live AND code = #{c}: the partial exclusion's index bounds the scan"
    q(out, "I", "SELECT id FROM t WHERE live AND code = #{c} ORDER BY id", matches.call(c, true))
    out << "# live AND code + 0 = #{c}: no bound — MUST match"
    q(out, "I", "SELECT id FROM t WHERE live AND code + 0 = #{c} ORDER BY id", matches.call(c, true))
  end

  out.join("\n") + "\n"
end

# --- scenario: GIN-bounded `= ANY` membership (k = ANY via the GIN index vs '{k}' <@ full scan) ---
# `c = ANY(col)` over a GIN-indexed array column gathers the single term c's posting list
# (spec/design/gin.md §6; query.gin_any_eq); the SEMANTICALLY IDENTICAL `'{c}' <@ COALESCE(col, col)` (contained-by)
# matches no GIN strategy (the column is wrapped) and full scans. So the metamorphic pair is `c = ANY(tags)` vs
# `'{c}' <@ COALESCE(tags, tags)` — both mean "tags contains c", the bound taken on one side and not the other; both
# must return identical rows. Expected rows are known by construction (a row matches iff its tags are
# non-NULL and contain c), so no oracle is consulted — this catches a GIN single-term gather bug ALL
# cores might share, which differential testing alone cannot.
def gen_gin_any(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, tags): a small int array from a small domain (so a term admits several rows); one row is
  # NULL and some are empty {} (no element → no membership). No NULL ELEMENTS are generated, so the
  # by-construction oracle below is exact for both = ANY and <@.
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(0..4) }]
  end
  # The by-construction oracle: tags is non-NULL and contains k. `k = ANY(tags)` and `'{k}' <@ COALESCE(tags, tags)`
  # are both exactly this (a NULL tags → excluded; an empty/missing tags → excluded).
  matches = ->(k) { rows.select { |_id, t| !t.nil? && t.include?(k) }.map { |id, _| id.to_s } }

  elems = rows.filter_map { |_id, t| t }.flatten
  present = elems.sample(random: rng) || 0
  absent = ((0..9).to_a - elems).sample(random: rng) || 9

  out = header(seed, GIN_ANY_REQ, "GIN-bounded = ANY membership (k = ANY via the GIN index vs '{k}' <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : "'{#{t.join(',')}}'"})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")

  gpair = lambda do |title, k, exp|
    out << "# #{title}"
    out << "# GIN bound (k = ANY(col) -> single-term posting gather)"
    q(out, "I", "SELECT id FROM t WHERE #{k} = ANY(tags) ORDER BY id", exp)
    out << "# full scan ('{k}' <@ COALESCE(col, col) is the same predicate; the wrapped column defeats the GIN bound) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE '{#{k}}'::i32[] <@ COALESCE(tags, tags) ORDER BY id", exp)
  end

  gpair.call("#{present} = ANY (present)", present, matches.call(present))
  gpair.call("#{absent} = ANY (absent -> empty)", absent, matches.call(absent))

  out.join("\n") + "\n"
end

# --- scenario: GIN disjunctions (IN / OR of GIN arms via the GIN index vs arms it cannot serve) --
# `col IN (Q1, Q2)` and an OR whose every arm is a GIN-accelerable conjunct on one GIN-indexed column
# bound the scan by the union of the arms' gathers (spec/design/gin.md §6.3; query.gin_disjunction).
# The SEMANTICALLY IDENTICAL spellings `NOT (tags <> Q1) OR NOT (tags <> Q2)` and `Q <@ COALESCE(tags, tags) OR …` hold
# arms no GIN strategy matches, so the OR is not a GIN candidate and full scans. Both must return the
# by-construction rows. No NULL elements are generated; an empty `{}` row and a NULL row are, so the
# `= '{}'` arm (which makes the whole disjunction fall back to the full scan) is exercised too.
def gen_gin_or(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  null_id = ids.sample(random: rng)
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(0..4) }]
  end
  live = rows.reject { |_id, t| t.nil? }
  ids_where = ->(pred) { live.select { |_id, t| pred.call(t) }.map { |id, _| id.to_s } }
  arr = ->(t) { "'{#{t.join(',')}}'::i32[]" }
  existing = live.map { |_id, t| t }
  pick = -> { existing.sample(random: rng) || [] }
  q1 = pick.call
  q2 = [pick.call, [rng.rand(0..4), rng.rand(0..4)], []].sample(random: rng)
  k1 = rng.rand(0..5)
  k2 = rng.rand(0..5)
  a1 = [rng.rand(0..4)]
  a2 = [rng.rand(0..4), rng.rand(0..5)]

  out = header(seed, GIN_OR_REQ, "GIN disjunction (IN / OR of GIN arms via the GIN index vs arms it cannot serve)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : arr.call(t)})" }.join(', ')}")

  pair = lambda do |title, fast, slow, exp|
    out << "# #{title}"
    out << "# GIN bound (the union of the arms' gathers)"
    q(out, "I", "SELECT id FROM t WHERE #{fast} ORDER BY id", exp)
    out << "# full scan (an arm no GIN strategy matches) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{slow} ORDER BY id", exp)
  end
  pair.call("IN (#{q1.inspect}, #{q2.inspect})",
            "tags IN (#{arr.call(q1)}, #{arr.call(q2)})",
            "NOT (tags <> #{arr.call(q1)}) OR NOT (tags <> #{arr.call(q2)})",
            ids_where.call(->(t) { t == q1 || t == q2 }))
  pair.call("@> #{a1.inspect} OR && #{a2.inspect} OR #{k1} = ANY",
            "tags @> #{arr.call(a1)} OR tags && #{arr.call(a2)} OR #{k1} = ANY(tags)",
            "#{arr.call(a1)} <@ COALESCE(tags, tags) OR tags && #{arr.call(a2)} OR #{k1} = ANY(tags)",
            ids_where.call(->(t) { a1.all? { |e| t.include?(e) } || a2.any? { |e| t.include?(e) } || t.include?(k1) }))
  pair.call("#{k1} = ANY OR #{k2} = ANY",
            "#{k1} = ANY(tags) OR #{k2} = ANY(tags)",
            "#{k1} = ANY(tags) OR #{arr.call([k2])} <@ COALESCE(tags, tags)",
            ids_where.call(->(t) { t.include?(k1) || t.include?(k2) }))

  out.join("\n") + "\n"
end

# --- scenario: multi-column GIN (a query on any key column via the index vs a defeating spelling) --
# A multi-column GIN index over (a, b) tags every entry with its key position (spec/design/gin.md
# §4.4), so `b @> Q`, `k = ANY(b)`, and `a && Q` all gather through it; the equivalent `Q <@ COALESCE(b, b)` /
# `'{k}' <@ COALESCE(b, b)` match no GIN strategy, and `&&` (symmetric) is defeated by wrapping the column in
# COALESCE, so those full scan. Both must return the by-construction rows. The two columns share
# their element domain, so a tag mix-up would show.
def gen_gin_multi(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(14, random: rng).sort
  val = -> { rng.rand(0..5).zero? ? nil : Array.new(rng.rand(0..3)) { rng.rand(0..4) } }
  rows = ids.map { |id| [id, val.call, val.call] }
  arr = ->(t) { t.nil? ? "NULL" : "'{#{t.join(',')}}'::i32[]" }
  ids_where = ->(pred) { rows.select { |r| pred.call(r) }.map { |id, _, _| id.to_s } }
  q1 = [rng.rand(0..4)]
  q2 = [rng.rand(0..4), rng.rand(0..4)].uniq
  k = rng.rand(0..5)

  out = header(seed, GIN_MULTI_REQ, "multi-column GIN (a query on either key column via the index vs a defeating spelling)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32[], b i32[])")
  stmt(out, "CREATE INDEX t_ab_gin ON t USING gin (a, b)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{arr.call(a)}, #{arr.call(b)})" }.join(', ')}")

  pair = lambda do |title, fast, slow, exp|
    out << "# #{title}"
    out << "# GIN bound (the column's tagged terms)"
    q(out, "I", "SELECT id FROM t WHERE #{fast} ORDER BY id", exp)
    out << "# full scan (a spelling no GIN strategy matches) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{slow} ORDER BY id", exp)
  end
  pair.call("b @> #{q2.inspect}", "b @> #{arr.call(q2)}", "#{arr.call(q2)} <@ COALESCE(b, b)",
            ids_where.call(->(r) { !r[2].nil? && q2.all? { |e| r[2].include?(e) } }))
  pair.call("#{k} = ANY(b)", "#{k} = ANY(b)", "#{arr.call([k])} <@ COALESCE(b, b)",
            ids_where.call(->(r) { !r[2].nil? && r[2].include?(k) }))
  pair.call("a && #{q2.inspect}", "a && #{arr.call(q2)}", "COALESCE(a, a) && #{arr.call(q2)}",
            ids_where.call(->(r) { !r[1].nil? && q2.any? { |e| r[1].include?(e) } }))
  pair.call("a @> #{q1.inspect} AND b && #{q2.inspect}", "a @> #{arr.call(q1)} AND b && #{arr.call(q2)}",
            "#{arr.call(q1)} <@ COALESCE(a, a) AND COALESCE(b, b) && #{arr.call(q2)}",
            ids_where.call(->(r) { !r[1].nil? && !r[2].nil? && q1.all? { |e| r[1].include?(e) } && q2.any? { |e| r[2].include?(e) } }))

  out.join("\n") + "\n"
end

# --- scenario: GIN jsonb_ops jsonpath (@? / @@ via the GIN index vs doc::text::jsonb full scan) --
# `doc @@ '$.k == v'`, `doc @? '$ ? (@.k == v)'`, strict and lax, `&&` / `||`, and `[*]` filters
# gather through the term tree jsonb_ops extracts from the path (spec/design/gin.md §2.2;
# query.gin_jsonb_jsonpath); the same predicates over `doc::text::jsonb` (not the bare column) full
# scan. Documents are objects whose members are scalars or arrays of scalars (plus a SQL NULL), so the
# by-construction answer is simple: lax `$.k == v` holds when member k equals v or is an array with an
# element equal to v; strict holds only for an equal scalar member. Both spellings must match it.
def gen_gin_jsonpath(seed)
  rng = Random.new(seed)
  scalar = -> { [rng.rand(0..2), "x", "y", true, nil].sample(random: rng) }
  docs = (1..16).map do |id|
    doc = JSONB_KEYS.sample(rng.rand(0..3), random: rng).to_h do |k|
      [k, rng.rand(0..3).zero? ? Array.new(rng.rand(0..2)) { scalar.call } : scalar.call]
    end
    [id, doc]
  end
  docs[rng.rand(0...docs.size)][1] = nil
  lit = ->(d) { d.nil? ? "NULL" : "'#{JSON.generate(d)}'" }
  jp = ->(v) { v.nil? ? "null" : JSON.generate(v) }
  # JSON equality as jsonpath compares: same kind, equal value (true never equals 1).
  eq = ->(a, b) { a.class == b.class && a == b || (a.is_a?(Integer) && b.is_a?(Integer) && a == b) }
  lax = ->(d, k, v) { d.key?(k) && (d[k].is_a?(Array) ? d[k].any? { |e| eq.call(e, v) } : eq.call(d[k], v)) }
  strict = ->(d, k, v) { d.key?(k) && !d[k].is_a?(Array) && eq.call(d[k], v) }
  ids_where = ->(pred) { docs.select { |_id, d| !d.nil? && pred.call(d) }.map { |id, _| id.to_s } }

  out = header(seed, GIN_JSONPATH_REQ, "GIN jsonb_ops jsonpath (@? / @@ via the GIN index vs doc::text::jsonb full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb)")
  stmt(out, "CREATE INDEX t_doc_gin ON t USING gin (doc)")
  stmt(out, "INSERT INTO t VALUES #{docs.map { |id, d| "(#{id}, #{lit.call(d)})" }.join(', ')}")

  pair = lambda do |title, op_path, exp|
    out << "# #{title}"
    out << "# GIN bound (the jsonpath term tree + residual recheck)"
    q(out, "I", "SELECT id FROM t WHERE doc #{op_path} ORDER BY id", exp)
    out << "# full scan (doc::text::jsonb is not the bare column) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE doc::text::jsonb #{op_path} ORDER BY id", exp)
  end
  k1, k2 = JSONB_KEYS.sample(2, random: rng)
  v1 = scalar.call
  v2 = scalar.call
  pair.call("@@ $.#{k1} == #{jp.call(v1)}", "@@ '$.#{k1} == #{jp.call(v1)}'", ids_where.call(->(d) { lax.call(d, k1, v1) }))
  pair.call("@@ strict $.#{k1} == #{jp.call(v1)}", "@@ 'strict $.#{k1} == #{jp.call(v1)}'", ids_where.call(->(d) { strict.call(d, k1, v1) }))
  pair.call("@? $ ? (@.#{k2} == #{jp.call(v2)})", "@? '$ ? (@.#{k2} == #{jp.call(v2)})'", ids_where.call(->(d) { lax.call(d, k2, v2) }))
  pair.call("@@ && ", "@@ '$.#{k1} == #{jp.call(v1)} && $.#{k2} == #{jp.call(v2)}'",
            ids_where.call(->(d) { lax.call(d, k1, v1) && lax.call(d, k2, v2) }))
  pair.call("@@ || ", "@@ '$.#{k1} == #{jp.call(v1)} || $.#{k2} == #{jp.call(v2)}'",
            ids_where.call(->(d) { lax.call(d, k1, v1) || lax.call(d, k2, v2) }))
  pair.call("@? [*] filter", "@? '$.#{k2}[*] ? (@ == #{jp.call(v2)})'", ids_where.call(->(d) { lax.call(d, k2, v2) }))

  out.join("\n") + "\n"
end

# --- scenario: lateral integer array batches vs expression fold -------------------------------
def gen_unnest_fold(seed)
  rng = Random.new(seed)
  xs = Array.new(rng.rand(65..153)) { rng.rand(4).zero? ? nil : rng.rand(-50..50) }
  live = xs.compact
  expected = [xs.size, live.size, live.min, live.max, live.sum].map(&:to_s)
  requires = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                query.aggregates query.cross_join query.table_alias query.set_returning types.array
                types.i32 types.i64 func.unnest expr.arithmetic null.three_valued
                func.array func.array_containment query.where_eq expr.case resource.cost_limit]
  out = header(seed, requires, "lateral array batches vs expression aggregate")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, xs i32[])")
  values = xs.map { |x| x || "NULL" }.join(",")
  stmt(out, "INSERT INTO t VALUES (1,NULL),(2,'{}'),(3,'{#{values}}')")
  ["x", "x+0"].each do |expr|
    q(out, "IIIII", "SELECT count(*),count(x),min(x),max(#{expr}),sum(x) FROM t CROSS JOIN unnest(xs) AS u(x)", expected)
  end
  # The neutral expression requires a value, the direct call can use
  # a stored count. The CASE moves the predicate out of the scan.
  ["cardinality(xs)", "cardinality(xs)+0"].each do |arg|
    out << "# max_cost: 1000000"
    q(out, "IIII", "SELECT count(#{arg}),min(#{arg}),max(#{arg}),sum(#{arg}) FROM t", ["2", "0", xs.size.to_s, xs.size.to_s])
  end
  [live.first, 51].each do |needle|
    predicate = "xs @> ARRAY[#{needle}]"
    count = [live.include?(needle) ? "1" : "0"]
    out << "# max_cost: 1000000"
    q(out, "I", "SELECT count(*) FROM t WHERE #{predicate}", count)
    q(out, "I", "SELECT sum(CASE WHEN #{predicate} THEN 1 ELSE 0 END) FROM t", count)
  end
  # A run of one-dimensional arrays is eligible for integer packing.
  # Vary the page base and exercise offsets at either end of a batch.
  base = rng.rand(-1000..1000)
  data = Array.new(513) { |i| [base + i, base + i + 1] }
  data.each_slice(180).with_index do |part, j|
    values = part.map.with_index { |pair, i| "(#{4 + j * 180 + i},'{#{pair.join(',')}}')" }
    stmt(out, "INSERT INTO t VALUES #{values.join(',')}")
  end
  needle = base + rng.rand(0..514)
  matches = [xs, *data].select { |a| a.include?(needle) }
  total = matches.empty? ? "NULL" : matches.sum(&:size).to_s
  predicate = "xs && ARRAY[#{needle}]"
  out << "# max_cost: 1000000"
  q(out, "I", "SELECT sum(cardinality(xs)) FROM t WHERE #{predicate}", [total])
  q(out, "I", "SELECT sum(CASE WHEN #{predicate} THEN cardinality(xs) END) FROM t", [total])
  out.join("\n") + "\n"
end

# Vary repeated fact keys, including an unmatched key. Changing the join
# key and the aggregate operand independently disables partial grouping.
def gen_late_join(seed)
  rng = Random.new(seed)
  requires = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                query.aggregates query.join_inner query.qualified_column query.group_by query.order_by
                query.group_by_functional_dependency query.where_eq query.logical_connectives
                query.table_alias query.column_alias expr.case expr.like expr.arithmetic
                types.i32 types.i64 types.text types.decimal cast.explicit maintenance.analyze]
  out = header(seed, requires, "grouped CASE totals and dependent-key elimination")
  stmt(out, "CREATE TABLE d (id integer PRIMARY KEY, label text, unused bigint)")
  stmt(out, "INSERT INTO d VALUES (1,'red',0),(2,'blue',1),(3,'red',2)")
  stmt(out, "CREATE TABLE f (id integer PRIMARY KEY, k integer, channel bigint, cents bigint, body text)")
  rows = Array.new(1000) { |i| [i, rng.rand(1..4), rng.rand(0..2), rng.rand(-999..999)] }
  rows.each_slice(200) do |chunk|
    values = chunk.map { |i,k,c,v| "(#{i},#{k},#{c},#{v},'#{c == 1 ? "x猫y" : "absent"}')" }
    stmt(out, "INSERT INTO f VALUES #{values.join(',')}")
  end
  stmt(out, "ANALYZE d")
  stmt(out, "ANALYZE f")
  totals = [[2],[1,3]].flat_map.with_index do |ids, i|
    [i.zero? ? "blue" : "red", *[1,2].map do |code|
      rows.sum { |_,k,c,v| ids.include?(k) && c == code ? v : 0 }.to_s
    end]
  end
  counts = (1..3).flat_map do |id|
    n = rows.count { |_,k,c,_| k == id && c == 1 }
    n.zero? ? [] : [id.to_s, n.to_s]
  end
  ["","+0"].each do |op|
    sums = [1,2].map { |n| "CAST(SUM(CASE WHEN channel=#{n} THEN cents#{op} ELSE 0 END) AS bigint) AS total_#{n}" }
    q(out,"TII","SELECT d.label,#{sums.join(',')} FROM f JOIN d ON f.k#{op}=d.id GROUP BY d.label ORDER BY d.label",totals)
    pred = op.empty? ? "f.body LIKE '%猫%'" : "f.channel=1"
    q(out,"II","SELECT d.id#{op},count(*) FROM f JOIN d ON f.k=d.id WHERE #{pred} GROUP BY d.id#{op} ORDER BY d.id#{op}",counts)
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN-bounded array equality (= via the GIN index vs NOT(<>) full scan) -----------
# `col = Q` over a GIN-indexed array column gathers candidates via the @>-superset bound (Q's
# distinct non-NULL elements, since col = Q ⟹ col @> Q) + the residual = (spec/design/gin.md §6;
# query.gin_array_eq); the SEMANTICALLY IDENTICAL `NOT (col <> Q)` is NOT GIN-accelerated (gin_match
# only matches `=`, never `<>`/`NOT`) and full scans. So the metamorphic pair is `tags = Q` vs
# `NOT (tags <> Q)` — both mean "tags equals Q exactly", the bound taken on one side and not the
# other; both must return identical rows (incl. the NULL-tags row, excluded by 3VL on both sides).
# Expected rows are known by construction (a row matches iff its tags are non-NULL and EXACTLY equal
# Q — ordered, same length/elements). No NULL ELEMENTS are generated, so the oracle is exact. This
# catches a GIN equality gather/residual bug ALL cores might share, which differential testing alone
# cannot. `'{…}'::i32[]` literals pin the element type (no bare-array adaptation).
def gen_gin_eq(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, tags): a small int array from a small domain; one row is NULL and some are empty {}.
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(0..4) }]
  end
  # The by-construction oracle: tags is non-NULL and EXACTLY equals q (ordered, same length/elements).
  matches = ->(q) { rows.select { |_id, t| !t.nil? && t == q }.map { |id, _| id.to_s } }

  # A present array — an existing non-NULL non-empty row's tags (≥1 match → the GIN bound gathers).
  present = rows.filter_map { |_id, t| t }.reject(&:empty?).sample(random: rng) || [0]
  # A miss: `present` reversed (the same term set still gathers, but the residual = rejects on order)
  # when reversal differs; else `present` + an out-of-domain sentinel 9 (no row carries it → the
  # gather intersects to empty). Either way matches.call returns the by-construction expected rows.
  reordered = present.reverse == present ? present + [9] : present.reverse

  arr = ->(q) { "'{#{q.join(',')}}'::i32[]" }

  out = header(seed, GIN_EQ_REQ, "GIN-bounded array equality (= via the GIN index vs NOT(<>) full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : "'{#{t.join(',')}}'"})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")

  gpair = lambda do |title, qa, exp|
    out << "# #{title}"
    out << "# GIN bound (col = const -> @>-superset gather + residual =)"
    q(out, "I", "SELECT id FROM t WHERE tags = #{arr.call(qa)} ORDER BY id", exp)
    out << "# full scan (NOT(col <> const) is the same predicate, not GIN-accelerated) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE NOT (tags <> #{arr.call(qa)}) ORDER BY id", exp)
  end

  gpair.call("= {#{present.join(',')}} (present)", present, matches.call(present))
  gpair.call("= {#{reordered.join(',')}} (miss)", reordered, matches.call(reordered))
  gpair.call("= {} (empty -> the empty item alone)", [], matches.call([]))

  out.join("\n") + "\n"
end

# --- scenario: GIN-bounded contained-by (<@ via the GIN index vs wrapped <@ full scan) -----------
# `col <@ Q` (and `Q @> col`) over a GIN-indexed array column gathers the union of Q's element
# posting lists plus the EMPTY ITEM — the posting every row whose array has no element carries
# (spec/design/gin.md §2/§4, format_version 64) — and the residual `<@` makes it exact
# (query.gin_contained); `col = '{}'` gathers the empty item alone. The SEMANTICALLY IDENTICAL
# `COALESCE(col, col) <@ Q` / `NOT (col <> '{}')` match no GIN strategy (the wrapped column is not
# the indexed column; `<>` never gathers) and full scan. Rows hold NULL arrays, empty arrays and NULL
# elements, and Q may carry a NULL element or be empty, so the empty-item and NULL-element rules are
# all exercised. Expected rows are known by construction (a row matches iff its array is non-NULL
# and every element is non-NULL and among Q's non-NULL elements), so this catches an empty-item
# maintenance/gather bug ALL cores might share, which differential testing alone cannot. The checks
# run again after rows move to and from `{}` and a `<@`-bounded DELETE, so the maintained empty-item
# posting is checked too.
def gen_gin_contained(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(24, random: rng).sort
  # (id, tags): nil | [] | small arrays over 0..5, sometimes with a NULL element.
  rows = ids.map do |id|
    case rng.rand(10)
    when 0 then [id, nil]
    when 1, 2 then [id, []]
    else
      t = Array.new(rng.rand(1..3)) { rng.rand(0..5) }
      t[rng.rand(t.size)] = nil if rng.rand(6).zero?
      [id, t]
    end
  end
  contained = ->(t, qq) { !t.nil? && t.all? { |e| !e.nil? && qq.compact.include?(e) } }
  ids_of = ->(qq) { rows.select { |_id, t| contained.call(t, qq) }.map { |id, _| id.to_s } }
  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.map { |e| e.nil? ? 'NULL' : e }.join(',')}}'" }
  arr = ->(qq) { "#{lit.call(qq)}::i32[]" }

  out = header(seed, GIN_CONTAINED_REQ, "GIN-bounded contained-by (<@ via the GIN index vs wrapped <@ full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "CREATE INDEX t_tags_gin ON t USING gin (tags)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{lit.call(t)})" }.join(', ')}")

  check = lambda do |phase|
    qs = [Array.new(rng.rand(1..3)) { rng.rand(0..6) }, Array.new(rng.rand(2..4)) { rng.rand(0..5) }, [],
          [rng.rand(0..5), nil]]
    qs.each do |qq|
      exp = ids_of.call(qq)
      out << "# #{phase}: tags <@ #{lit.call(qq)} — GIN bound (element postings + empty item, residual <@)"
      q(out, "I", "SELECT id FROM t WHERE tags <@ #{arr.call(qq)} ORDER BY id", exp)
      out << "# the same with the @> operands swapped"
      q(out, "I", "SELECT id FROM t WHERE #{arr.call(qq)} @> tags ORDER BY id", exp)
      out << "# full scan (the wrapped column defeats the GIN bound) — MUST match"
      q(out, "I", "SELECT id FROM t WHERE COALESCE(tags, tags) <@ #{arr.call(qq)} ORDER BY id", exp)
    end
    empty = rows.select { |_id, t| t == [] }.map { |id, _| id.to_s }
    out << "# #{phase}: tags = '{}' — the empty item alone"
    q(out, "I", "SELECT id FROM t WHERE tags = '{}'::i32[] ORDER BY id", empty)
    out << "# full scan (NOT (col <> Q) is the same predicate, not GIN-accelerated) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE NOT (tags <> '{}'::i32[]) ORDER BY id", empty)
  end
  check.call("initial")

  # Churn the empty item: move rows to and from {} and delete through the <@ bound.
  to_empty = rows.reject { |_id, t| t == [] }.sample(3, random: rng)
  from_empty = rows.select { |_id, t| t == [] }.sample(2, random: rng)
  to_empty.each do |r|
    stmt(out, "UPDATE t SET tags = '{}' WHERE id = #{r[0]}")
    r[1] = []
  end
  from_empty.each do |r|
    v = [rng.rand(0..5)]
    stmt(out, "UPDATE t SET tags = #{lit.call(v)} WHERE id = #{r[0]}")
    r[1] = v
  end
  dq = [rng.rand(0..5)]
  stmt(out, "DELETE FROM t WHERE tags <@ #{arr.call(dq)}")
  rows.reject! { |_id, t| contained.call(t, dq) }
  check.call("after churn")

  out.join("\n") + "\n"
end

# --- scenario: GIN over enum, composite, and jsonb element arrays (index vs wrapped full scan) ----
# A GIN index over a `pt[]` (a composite with an integer and a text field), a `mood[]` (an enum),
# and a `jsonb[]` column terms each element by its own key (spec/design/gin.md §4.6,
# query.gin_container_elements): a composite's NULL field is one slot byte (two NULL fields are
# equal), and a jsonb number keys by value (1.0 = 1). `@>`, `&&`, `<@`, and `= ANY` take the GIN
# bound; the SEMANTICALLY IDENTICAL predicates over `COALESCE(col, col)` full scan. Expected rows
# are computed here from each element's canonical form, so a key that splits equal elements (or
# merges unequal ones past the recheck) fails every core.
GIN_CONTAINER_PTS = [[0, "a"], [0, nil], [1, "a"], [1, "b"], [nil, "a"], [nil, nil], [2, nil]].freeze
GIN_CONTAINER_MOODS = %w[sad ok happy].freeze
# [SQL literal, canonical form]: documents equal under jsonb `=` share a canonical form.
GIN_CONTAINER_DOCS = [["1", "1"], ["1.0", "1"], ["2", "2"], ['"x"', '"x"'], ['{"a": 1}', '{"a":1}'],
                      ['{"a": 1.00}', '{"a":1}'], ["[]", "[]"], ["null", "null"], ["[1, 2]", "[1,2]"],
                      ['{"b": [1], "a": "x"}', '{"a":"x","b":[1]}'],
                      ['{"a": "x", "b": [1.0]}', '{"a":"x","b":[1]}']].freeze

def gen_gin_container(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(26, random: rng).sort
  pick = lambda do |pool|
    case rng.rand(10)
    when 0 then nil
    when 1 then []
    else
      a = Array.new(rng.rand(1..3)) { pool.sample(random: rng) }
      a[rng.rand(a.size)] = :null if rng.rand(7).zero?
      a
    end
  end
  docs_idx = (0...GIN_CONTAINER_DOCS.size).to_a
  rows = ids.map { |id| [id, pick.call(GIN_CONTAINER_PTS), pick.call(GIN_CONTAINER_MOODS), pick.call(docs_idx)] }

  # Each column's element: its SQL spelling and its canonical (equality) form; :null is a NULL element.
  cols = {
    "ps" => { type: "pt", sql: ->(e) { "ROW(#{e[0].nil? ? 'NULL' : e[0]}, #{e[1].nil? ? 'NULL' : "'#{e[1]}'"})::pt" },
              canon: ->(e) { e } },
    "ms" => { type: "mood", sql: ->(e) { "'#{e}'::mood" }, canon: ->(e) { e } },
    "js" => { type: "jsonb", sql: ->(e) { "'#{GIN_CONTAINER_DOCS[e][0]}'::jsonb" },
              canon: ->(e) { GIN_CONTAINER_DOCS[e][1] } },
  }
  col_index = { "ps" => 1, "ms" => 2, "js" => 3 }
  arr = lambda do |col, a|
    c = cols[col]
    next "NULL::#{c[:type]}[]" if a.nil?
    next "'{}'::#{c[:type]}[]" if a.empty?

    "ARRAY[#{a.map { |e| e == :null ? "NULL::#{c[:type]}" : c[:sql].call(e) }.join(', ')}]"
  end
  canon_set = ->(col, a) { a.reject { |e| e == :null }.map { |e| cols[col][:canon].call(e) } }
  contains = lambda do |col, t, qq|
    !t.nil? && !qq.include?(:null) && (canon_set.call(col, qq) - canon_set.call(col, t)).empty?
  end
  overlaps = ->(col, t, qq) { !t.nil? && !(canon_set.call(col, t) & canon_set.call(col, qq)).empty? }
  contained = lambda do |col, t, qq|
    !t.nil? && !t.include?(:null) && (canon_set.call(col, t) - canon_set.call(col, qq)).empty?
  end
  ids_where = ->(col, &blk) { rows.select { |r| blk.call(r[col_index[col]]) }.map { |r| r[0].to_s } }

  out = header(seed, GIN_CONTAINER_REQ, "GIN over enum, composite, and jsonb elements (index vs wrapped full scan)")
  stmt(out, "CREATE TYPE pt AS (x i32, tag text)")
  stmt(out, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, ps pt[], ms mood[], js jsonb[])")
  cols.each_key { |c| stmt(out, "CREATE INDEX t_#{c}_gin ON t USING gin (#{c})") }
  values = rows.map { |id, ps, ms, js| "(#{id}, #{arr.call('ps', ps)}, #{arr.call('ms', ms)}, #{arr.call('js', js)})" }
  stmt(out, "INSERT INTO t VALUES #{values.join(', ')}")

  pools = { "ps" => GIN_CONTAINER_PTS, "ms" => GIN_CONTAINER_MOODS, "js" => docs_idx }
  check = lambda do |phase|
    cols.each_key do |col|
      2.times do
        qq = Array.new(rng.rand(1..3)) { pools[col].sample(random: rng) }
        qq << :null if rng.rand(8).zero?
        q_sql = arr.call(col, qq)
        [["@>", contains], ["&&", overlaps], ["<@", contained]].each do |op, pred|
          exp = ids_where.call(col) { |t| pred.call(col, t, qq) }
          out << "# #{phase}: #{col} #{op} Q — GIN bound"
          q(out, "I", "SELECT id FROM t WHERE #{col} #{op} #{q_sql} ORDER BY id", exp)
          out << "# full scan (the wrapped column defeats the GIN bound) — MUST match"
          q(out, "I", "SELECT id FROM t WHERE COALESCE(#{col}, #{col}) #{op} #{q_sql} ORDER BY id", exp)
        end
      end
      e = pools[col].sample(random: rng)
      exp = ids_where.call(col) { |t| overlaps.call(col, t, [e]) }
      e_sql = cols[col][:sql].call(e)
      out << "# #{phase}: #{e_sql} = ANY(#{col}) — GIN bound"
      q(out, "I", "SELECT id FROM t WHERE #{e_sql} = ANY(#{col}) ORDER BY id", exp)
      out << "# full scan — MUST match"
      q(out, "I", "SELECT id FROM t WHERE #{e_sql} = ANY(COALESCE(#{col}, #{col})) ORDER BY id", exp)
    end
  end
  check.call("initial")

  # Churn through the bounds: rewrite some rows, then delete through an overlap bound.
  rows.sample(5, random: rng).each do |r|
    col = cols.keys.sample(random: rng)
    v = pick.call(pools[col])
    stmt(out, "UPDATE t SET #{col} = #{arr.call(col, v)} WHERE id = #{r[0]}")
    r[col_index[col]] = v
  end
  dcol = cols.keys.sample(random: rng)
  dq = [pools[dcol].sample(random: rng)]
  stmt(out, "DELETE FROM t WHERE #{dcol} && #{arr.call(dcol, dq)}")
  rows.reject! { |r| overlaps.call(dcol, r[col_index[dcol]], dq) }
  check.call("after churn")

  out.join("\n") + "\n"
end

# --- scenario: GIN over bpchar element arrays (index vs wrapped full scan) ----------------------
# A GIN index over a `bpchar[]` column terms each element by its text key with the trailing spaces
# stripped (spec/design/gin.md §4.2, query.gin_bpchar_elements): 'a', 'a ', and 'a  ' are one term,
# while a leading space, an interior space, and a trailing tab are kept. `@>`, `&&`, `<@`, and `= ANY`
# take the GIN bound; the SEMANTICALLY IDENTICAL predicates over `COALESCE(col, col)` full scan.
# Expected rows are computed here from the stripped values.
GIN_BPCHAR_VALUES = ["a", "a ", "a  ", " a", "b", "a b", "ab", "", "  ", "a\t"].freeze

def gen_gin_bpchar(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(24, random: rng).sort
  pick = lambda do
    case rng.rand(10)
    when 0 then nil
    when 1 then []
    else
      a = Array.new(rng.rand(1..3)) { GIN_BPCHAR_VALUES.sample(random: rng) }
      a[rng.rand(a.size)] = :null if rng.rand(7).zero?
      a
    end
  end
  rows = ids.map { |id| [id, pick.call] }
  el = lambda do |v|
    next "NULL::bpchar" if v == :null

    v.include?("\t") ? "('#{v.delete("\t")}' || chr(9))::bpchar" : "'#{v}'::bpchar"
  end
  arr = lambda do |a|
    next "NULL::bpchar[]" if a.nil?
    next "'{}'::bpchar[]" if a.empty?

    "ARRAY[#{a.map { |v| el.call(v) }.join(', ')}]"
  end
  canon = ->(a) { a.reject { |v| v == :null }.map { |v| v.sub(/ +\z/, "") } }
  preds = {
    "@>" => ->(t, qq) { !t.nil? && !qq.include?(:null) && (canon.call(qq) - canon.call(t)).empty? },
    "&&" => ->(t, qq) { !t.nil? && !(canon.call(t) & canon.call(qq)).empty? },
    "<@" => ->(t, qq) { !t.nil? && !t.include?(:null) && (canon.call(t) - canon.call(qq)).empty? },
  }
  ids_where = ->(&blk) { rows.select { |_id, t| blk.call(t) }.map { |id, _| id.to_s } }

  out = header(seed, GIN_BPCHAR_REQ, "GIN over bpchar elements (stripped terms via the index vs wrapped full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, c bpchar[])")
  stmt(out, "CREATE INDEX t_c_gin ON t USING gin (c)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{arr.call(t)})" }.join(', ')}")

  check = lambda do |phase|
    3.times do
      qq = Array.new(rng.rand(1..3)) { GIN_BPCHAR_VALUES.sample(random: rng) }
      qq << :null if rng.rand(8).zero?
      preds.each do |op, pred|
        exp = ids_where.call { |t| pred.call(t, qq) }
        out << "# #{phase}: c #{op} Q — GIN bound"
        q(out, "I", "SELECT id FROM t WHERE c #{op} #{arr.call(qq)} ORDER BY id", exp)
        out << "# full scan (the wrapped column defeats the GIN bound) — MUST match"
        q(out, "I", "SELECT id FROM t WHERE COALESCE(c, c) #{op} #{arr.call(qq)} ORDER BY id", exp)
      end
    end
    v = GIN_BPCHAR_VALUES.sample(random: rng)
    exp = ids_where.call { |t| preds["&&"].call(t, [v]) }
    out << "# #{phase}: #{el.call(v)} = ANY(c) — GIN bound"
    q(out, "I", "SELECT id FROM t WHERE #{el.call(v)} = ANY(c) ORDER BY id", exp)
    out << "# full scan — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{el.call(v)} = ANY(COALESCE(c, c)) ORDER BY id", exp)
  end
  check.call("initial")

  rows.sample(4, random: rng).each do |r|
    v = pick.call
    stmt(out, "UPDATE t SET c = #{arr.call(v)} WHERE id = #{r[0]}")
    r[1] = v
  end
  dq = [GIN_BPCHAR_VALUES.sample(random: rng)]
  stmt(out, "DELETE FROM t WHERE c && #{arr.call(dq)}")
  rows.reject! { |_id, t| preds["&&"].call(t, dq) }
  check.call("after churn")

  out.join("\n") + "\n"
end

# --- scenario: GIN multi-arm OR (one bound across indexes/columns vs the wrapped full scan) ------
# An `OR` whose arms different GIN indexes — or different key columns of one multi-column GIN index —
# serve is one multi-arm GIN bound when the relation has no other GIN candidate (spec/design/gin.md
# §6.3, query.gin_bitmap_or): each arm gathers through its own index and column tag, the candidate set
# is the union, and the whole WHERE is the residual. The SEMANTICALLY IDENTICAL predicates with every
# column wrapped in `COALESCE(col, col)` match no GIN strategy and full scan. Arms mix `@>`, `&&`,
# `<@`, `= ANY` and `=`, and sometimes an arm is provably empty (a NULL query) or cannot enumerate its
# rows (`@> '{}'`, the full-scan fallback). Expected rows are known by construction, so this catches a
# per-arm index/tag mix-up or a union bug ALL cores might share.
def gen_gin_bitmap_or(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(30, random: rng).sort
  arr = lambda do
    case rng.rand(8)
    when 0 then nil
    when 1 then []
    else Array.new(rng.rand(1..3)) { rng.rand(0..6) }
    end
  end
  rows = ids.map { |id| [id, arr.call, arr.call] }
  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.join(',')}}'" }
  typed = ->(t) { "#{lit.call(t)}::i32[]" }
  # One arm: [sql over column c, sql over the wrapped column, Ruby predicate over the value].
  arm = lambda do |c|
    w = "COALESCE(#{c}, #{c})"
    qq = Array.new(rng.rand(1..2)) { rng.rand(0..7) }
    k = rng.rand(0..7)
    case rng.rand(7)
    when 0 then ["#{c} @> #{typed.call(qq)}", "#{w} @> #{typed.call(qq)}", ->(v) { !v.nil? && qq.all? { |e| v.include?(e) } }]
    when 1 then ["#{c} && #{typed.call(qq)}", "#{w} && #{typed.call(qq)}", ->(v) { !v.nil? && qq.any? { |e| v.include?(e) } }]
    when 2 then ["#{c} <@ #{typed.call(qq)}", "#{w} <@ #{typed.call(qq)}", ->(v) { !v.nil? && v.all? { |e| qq.include?(e) } }]
    when 3 then ["#{k} = ANY(#{c})", "#{k} = ANY(#{w})", ->(v) { !v.nil? && v.include?(k) }]
    when 4 then ["#{c} = #{typed.call(qq)}", "#{w} = #{typed.call(qq)}", ->(v) { v == qq }]
    when 5 then ["#{c} @> NULL::i32[]", "#{w} @> NULL::i32[]", ->(_v) { false }]
    else ["#{c} @> '{}'::i32[]", "#{w} @> '{}'::i32[]", ->(v) { !v.nil? }]
    end
  end

  out = header(seed, GIN_BITMAP_OR_REQ, "GIN multi-arm OR (one bound across indexes/columns vs wrapped full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32[], b i32[])")
  stmt(out, "CREATE INDEX t_a_gin ON t USING gin (a)")
  stmt(out, "CREATE INDEX t_b_gin ON t USING gin (b)")
  stmt(out, "CREATE TABLE m (id i32 PRIMARY KEY, a i32[], b i32[])")
  stmt(out, "CREATE INDEX m_ab_gin ON m USING gin (a, b)")
  values = rows.map { |id, a, b| "(#{id}, #{lit.call(a)}, #{lit.call(b)})" }.join(", ")
  stmt(out, "INSERT INTO t VALUES #{values}")
  stmt(out, "INSERT INTO m VALUES #{values}")

  4.times do
    cols = Array.new(rng.rand(2..3)) { |i| i.zero? ? "a" : (i == 1 ? "b" : %w[a b].sample(random: rng)) }
    arms = cols.map { |c| [c, *arm.call(c)] }
    exp = rows.select { |_id, a, b| arms.any? { |c, _, _, pr| pr.call(c == "a" ? a : b) } }.map { |id, _, _| id.to_s }
    bound = arms.map { |a| a[1] }.join(" OR ")
    wrapped = arms.map { |a| a[2] }.join(" OR ")
    %w[t m].each do |tbl|
      out << "# #{tbl}: #{bound} — one multi-arm GIN bound"
      q(out, "I", "SELECT id FROM #{tbl} WHERE #{bound} ORDER BY id", exp)
      out << "# full scan (every column wrapped) — MUST match"
      q(out, "I", "SELECT id FROM #{tbl} WHERE #{wrapped} ORDER BY id", exp)
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN combined multi-column AND (one gather vs the wrapped full scan) ---------------
# Conjuncts on two or more key columns of one multi-column GIN index are ONE combined gather — the
# AND of the columns' tagged term trees (spec/design/gin.md §4.4, query.gin_multi_column_and) — with
# the whole WHERE as the residual. The SEMANTICALLY IDENTICAL conjunction over COALESCE-wrapped
# columns matches no GIN strategy and full scans. Conjuncts mix `@>`, `&&`, `<@`, `= ANY` and `=`,
# and sometimes a column is provably empty (a NULL query) or cannot enumerate its rows (`@> '{}'`,
# left to the residual). Expected rows are known by construction, so this catches a cross-column
# skip-scan or tag mix-up ALL cores might share.
def gen_gin_multi_and(seed)
  rng = Random.new(seed)
  ids = (1..60).to_a.sample(36, random: rng).sort
  arr = lambda do
    case rng.rand(8)
    when 0 then nil
    when 1 then []
    else Array.new(rng.rand(1..3)) { rng.rand(0..5) }
    end
  end
  rows = ids.map { |id| [id, arr.call, arr.call, arr.call] }
  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.join(',')}}'" }
  typed = ->(t) { "#{lit.call(t)}::i32[]" }
  conj = lambda do |c|
    w = "COALESCE(#{c}, #{c})"
    qq = Array.new(rng.rand(1..2)) { rng.rand(0..6) }
    k = rng.rand(0..6)
    case rng.rand(8)
    when 0, 1 then ["#{c} @> #{typed.call(qq)}", "#{w} @> #{typed.call(qq)}", ->(v) { !v.nil? && qq.all? { |e| v.include?(e) } }]
    when 2 then ["#{c} && #{typed.call(qq)}", "#{w} && #{typed.call(qq)}", ->(v) { !v.nil? && qq.any? { |e| v.include?(e) } }]
    when 3 then ["#{c} <@ #{typed.call(qq)}", "#{w} <@ #{typed.call(qq)}", ->(v) { !v.nil? && v.all? { |e| qq.include?(e) } }]
    when 4 then ["#{k} = ANY(#{c})", "#{k} = ANY(#{w})", ->(v) { !v.nil? && v.include?(k) }]
    when 5 then ["#{c} = #{typed.call(qq)}", "#{w} = #{typed.call(qq)}", ->(v) { v == qq }]
    when 6 then ["#{c} @> NULL::i32[]", "#{w} @> NULL::i32[]", ->(_v) { false }]
    else ["#{c} @> '{}'::i32[]", "#{w} @> '{}'::i32[]", ->(v) { !v.nil? }]
    end
  end

  out = header(seed, GIN_MULTI_AND_REQ, "GIN combined multi-column AND (one gather vs wrapped full scan)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32[], b i32[], c i32[])")
  stmt(out, "CREATE INDEX t_abc_gin ON t USING gin (a, b, c)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b, c| "(#{id}, #{lit.call(a)}, #{lit.call(b)}, #{lit.call(c)})" }.join(', ')}")
  5.times do
    cols = %w[a b c].sample(rng.rand(2..3), random: rng)
    conjs = cols.map { |c| [c, *conj.call(c)] }
    exp = rows.select { |_id, a, b, c| conjs.all? { |col, _, _, pr| pr.call({ "a" => a, "b" => b, "c" => c }[col]) } }
              .map { |id, *| id.to_s }
    bound = conjs.map { |x| x[1] }.join(" AND ")
    wrapped = conjs.map { |x| x[2] }.join(" AND ")
    out << "# #{bound} — one combined GIN gather"
    q(out, "I", "SELECT id FROM t WHERE #{bound} ORDER BY id", exp)
    out << "# full scan (every column wrapped) — MUST match"
    q(out, "I", "SELECT id FROM t WHERE #{wrapped} ORDER BY id", exp)
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN correlated and sibling-expression operands (bound vs wrapped) -----------------
# A correlated subquery's GIN conjunct over an outer column gathers through the index once per
# execution (spec/design/gin.md §6, query.gin_correlated), and a join inner's GIN conjunct over an
# expression of earlier-sibling columns is an index-nested-loop bound (§6.1,
# query.gin_sibling_expression). The SEMANTICALLY IDENTICAL spellings over `COALESCE(tags, tags)`
# match no GIN strategy and full scan. Outer values include NULL, `{}`, and NULL elements, so every
# per-execution provably-empty and fallback path runs. Expected rows are known by construction.
def gen_gin_correlated(seed)
  rng = Random.new(seed)
  arr = lambda do
    case rng.rand(8)
    when 0 then nil
    when 1 then []
    when 2 then [rng.rand(0..5), nil]
    else Array.new(rng.rand(1..3)) { rng.rand(0..5) }
    end
  end
  outer = (1..8).map { |id| [id, arr.call, rng.rand(6).zero? ? nil : rng.rand(0..6)] }
  docs = (1..30).to_a.sample(20, random: rng).sort.map { |id| [id, arr.call] }
  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.map { |e| e.nil? ? 'NULL' : e }.join(',')}}'" }
  contains = ->(t, q) { !t.nil? && !q.nil? && q.all? { |e| !e.nil? && t.include?(e) } }
  overlaps = ->(t, q) { !t.nil? && !q.nil? && q.any? { |e| !e.nil? && t.include?(e) } }
  contained = ->(t, q) { !t.nil? && !q.nil? && t.all? { |e| !e.nil? && q.include?(e) } }

  out = header(seed, GIN_CORRELATED_REQ, "GIN correlated and sibling-expression operands (bound vs wrapped)")
  stmt(out, "CREATE TABLE o (id i32 PRIMARY KEY, q i32[], k i32)")
  stmt(out, "CREATE TABLE d (id i32 PRIMARY KEY, tags i32[])")
  stmt(out, "CREATE INDEX d_tags_gin ON d USING gin (tags)")
  stmt(out, "INSERT INTO o VALUES #{outer.map { |id, q, k| "(#{id}, #{lit.call(q)}, #{k.nil? ? 'NULL' : k})" }.join(', ')}")
  stmt(out, "INSERT INTO d VALUES #{docs.map { |id, t| "(#{id}, #{lit.call(t)})" }.join(', ')}")

  w = "COALESCE(d.tags, d.tags)"
  [["d.tags @> o.q", "#{w} @> o.q", contains],
   ["d.tags && o.q", "#{w} && o.q", overlaps],
   ["d.tags <@ o.q", "#{w} <@ o.q", contained]].each do |bound, wrapped, pr|
    exp = outer.flat_map { |id, q, _| [id.to_s, docs.count { |_, t| pr.call(t, q) }.to_s] }
    out << "# correlated: #{bound} — gathered once per execution"
    q(out, "II", "SELECT o.id, (SELECT count(*) FROM d WHERE #{bound}) FROM o ORDER BY o.id", exp)
    out << "# full scan (wrapped) — MUST match"
    q(out, "II", "SELECT o.id, (SELECT count(*) FROM d WHERE #{wrapped}) FROM o ORDER BY o.id", exp)
  end
  exp = outer.flat_map { |id, _, k| [id.to_s, docs.count { |_, t| !k.nil? && !t.nil? && t.include?(k) }.to_s] }
  out << "# correlated: o.k = ANY(d.tags)"
  q(out, "II", "SELECT o.id, (SELECT count(*) FROM d WHERE o.k = ANY(d.tags)) FROM o ORDER BY o.id", exp)
  q(out, "II", "SELECT o.id, (SELECT count(*) FROM d WHERE o.k = ANY(#{w})) FROM o ORDER BY o.id", exp)

  pairs = ->(pr) { outer.flat_map { |oid, q, k| docs.select { |_, t| pr.call(t, q, k) }.map { |did, _| [oid.to_s, did.to_s] } }.flatten }
  [["d.tags @> ARRAY[o.k]", "#{w} @> ARRAY[o.k]", ->(t, _q, k) { contains.call(t, [k]) }],
   ["d.tags && (o.q || ARRAY[o.k])", "#{w} && (o.q || ARRAY[o.k])",
    ->(t, q, k) { overlaps.call(t, (q.nil? ? [] : q) + [k]) }],
   ["o.k + 1 = ANY(d.tags)", "o.k + 1 = ANY(#{w})", ->(t, _q, k) { !k.nil? && !t.nil? && t.include?(k + 1) }]].each do |bound, wrapped, pr|
    exp = pairs.call(pr)
    out << "# sibling expression: #{bound} — an index-nested-loop GIN bound"
    q(out, "II", "SELECT o.id, d.id FROM o JOIN d ON #{bound} ORDER BY o.id, d.id", exp)
    out << "# nested loop over a full scan (wrapped) — MUST match"
    q(out, "II", "SELECT o.id, d.id FROM o JOIN d ON #{wrapped} ORDER BY o.id, d.id", exp)
  end
  out.join("\n") + "\n"
end

# --- scenario: GIN over float element arrays (bounded vs full-scan spellings) --------------------
# A GIN term over `f64[]`/`f32[]` is the canonicalizing `float-order-preserving` key (encoding.md
# §2.8), so `-0`/`+0` share a term and every NaN is one term — term equality must be exactly SQL
# float `=` under the total order (-0 = +0, NaN = NaN; float.md §3). A cross-width query value
# (`f64 = ANY(f32[])` promotes the f32 elements) is converted to the element width before the gather
# (gin.md §6). Each pair is a GIN-accelerated spelling vs a semantically identical one the GIN matcher
# never takes: `k = ANY(col)` vs `NOT (k <> ALL(col))` (no NULL elements are generated, so both are
# exactly "col holds an element equal to k"), `col @> Q` vs `Q <@ COALESCE(col, col)`, and `col = Q` vs
# `NOT (col <> Q)`. Expected rows come from a Ruby model of the float total-order equality (f32
# values rounded through `pack('g')`), so this catches a canonicalization / width-conversion bug all
# three cores might share, which differential testing alone cannot.
def gen_gin_float(seed)
  rng = Random.new(seed)
  domain = %w[-0 0 1.5 -2.5 0.1 NaN Infinity -Infinity]
  parse = lambda do |s|
    case s
    when "NaN" then Float::NAN
    when "Infinity" then Float::INFINITY
    when "-Infinity" then -Float::INFINITY
    else Float(s)
    end
  end
  f32 = ->(x) { [x].pack("g").unpack1("g") }
  feq = ->(a, b) { a.nan? ? b.nan? : (!b.nan? && a == b) }
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, v, w): the same small float-literal arrays in an f64[] and an f32[] column; one row is NULL
  # in both and some are empty {}. No NULL ELEMENTS (keeps the <> ALL / <> spellings exact).
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { domain.sample(random: rng) }]
  end
  vals = ->(t, width) { t.map { |s| width == :f32 ? f32.call(parse.call(s)) : parse.call(s) } }
  member = lambda do |width, k|
    rows.select { |_id, t| !t.nil? && vals.call(t, width).any? { |e| feq.call(e, k) } }.map { |id, _| id.to_s }
  end
  contains = lambda do |width, ks|
    rows.select do |_id, t|
      !t.nil? && ks.all? { |k| vals.call(t, width).any? { |e| feq.call(e, k) } }
    end.map { |id, _| id.to_s }
  end
  equal = lambda do |width, qs|
    rows.select do |_id, t|
      next false if t.nil? || t.size != qs.size

      vals.call(t, width).zip(qs).all? { |e, k| feq.call(e, k) }
    end.map { |id, _| id.to_s }
  end

  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.join(',')}}'" }
  arr = ->(ks, ty) { "'{#{ks.join(',')}}'::#{ty}[]" }
  # Query values always include a signed zero and NaN (the canonicalization edges) plus random picks.
  zero = %w[-0 0].sample(random: rng)
  pick = domain.sample(random: rng)
  pair = [zero, domain.sample(random: rng)]
  # An existing non-empty row with every zero sign-flipped (still equal under float =).
  eq_src = rows.filter_map { |_id, t| t }.reject(&:empty?).sample(random: rng) || ["1.5"]
  eq_q = eq_src.map { |s| { "-0" => "0", "0" => "-0" }.fetch(s, s) }

  out = header(seed, GIN_FLOAT_REQ, "GIN over float element arrays (bounded vs full-scan spellings)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v f64[], w f32[])")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, t| "(#{id}, #{lit.call(t)}, #{lit.call(t)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v_gin ON t USING gin (v)")
  stmt(out, "CREATE INDEX t_w_gin ON t USING gin (w)")

  mpair = lambda do |col, col_w, k, k_ty|
    kv = k_ty == "f32" ? f32.call(parse.call(k)) : parse.call(k)
    exp = member.call(col_w, kv)
    out << "# '#{k}'::#{k_ty} = ANY(#{col}) — GIN bound vs NOT (<> ALL) full scan"
    q(out, "I", "SELECT id FROM t WHERE '#{k}'::#{k_ty} = ANY(#{col}) ORDER BY id", exp)
    q(out, "I", "SELECT id FROM t WHERE NOT ('#{k}'::#{k_ty} <> ALL(#{col})) ORDER BY id", exp)
  end

  [zero, "NaN", pick].each { |k| mpair.call("v", :f64, k, "f64") }
  # cross-width: an f64 against the f32[] index narrows (or matches nothing); an f32 against f64[] widens
  [pick, "0.1", "NaN"].each { |k| mpair.call("w", :f32, k, "f64") }
  [zero, pick].each { |k| mpair.call("v", :f64, k, "f32") }

  ks = pair.map { |s| parse.call(s) }
  exp = contains.call(:f64, ks)
  out << "# v @> {#{pair.join(',')}} — GIN bound vs <@ full scan"
  q(out, "I", "SELECT id FROM t WHERE v @> #{arr.call(pair, 'f64')} ORDER BY id", exp)
  q(out, "I", "SELECT id FROM t WHERE #{arr.call(pair, 'f64')} <@ COALESCE(v, v) ORDER BY id", exp)

  exp = equal.call(:f32, eq_q.map { |s| f32.call(parse.call(s)) })
  out << "# w = {#{eq_q.join(',')}} — GIN bound + residual = vs NOT (<>) full scan"
  q(out, "I", "SELECT id FROM t WHERE w = #{arr.call(eq_q, 'f32')} ORDER BY id", exp)
  q(out, "I", "SELECT id FROM t WHERE NOT (w <> #{arr.call(eq_q, 'f32')}) ORDER BY id", exp)

  out.join("\n") + "\n"
end

# --- scenario: GIN over interval element arrays (bounded vs full-scan spellings) -----------------
# A GIN term over `interval[]` is the 16-byte `interval-span-i128` key (encoding.md §2.10): the
# span `(months·30 + days)·86_400_000_000 + micros`, PG's interval_cmp_value — so span-equal
# spellings share one term, and term equality must be exactly SQL interval `=` (gin.md §3). Each
# pair is a GIN-accelerated spelling vs a semantically identical one the GIN matcher never takes:
# `k = ANY(col)` vs `NOT (k <> ALL(col))` (no NULL elements are generated, so both are exactly
# "col holds an element equal to k"), `col @> Q` vs `Q <@ COALESCE(col, col)`, and `col = Q` vs `NOT (col <> Q)`.
# Query values are spelled independently of the stored values. Expected rows come from a Ruby
# model of the span equality, so this catches a span/term bug all three cores might share, which
# differential testing alone cannot.
def gen_gin_interval(seed)
  rng = Random.new(seed)
  day = 86_400_000_000
  # Each span class lists several spellings of the SAME span (PG interval_cmp_value).
  spellings = {
    30 * day => ["1 mon", "30 days", "720:00:00", "43200 minutes"],
    day => ["1 day", "24:00:00", "86400 seconds"],
    -day => ["-1 day", "-24:00:00", "1 mon -31 days"],
    0 => ["00:00:00", "1 mon -30 days", "0 seconds"],
    360 * day => ["1 year", "360 days", "12 mons"],
    1_000_000 => ["1 sec", "00:00:01", "1000 milliseconds"],
    2 * day => ["2 days", "48:00:00"]
  }
  spans = spellings.keys
  spell = ->(span) { spellings.fetch(span).sample(random: rng) }
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, spans): 0..3 span classes per row, each element spelled independently; one row is NULL and
  # some are empty {}. No NULL ELEMENTS (keeps the <> ALL / <> spellings exact).
  rows = ids.map do |id|
    next [id, nil, nil] if id == null_id

    ss = Array.new(rng.rand(0..3)) { spans.sample(random: rng) }
    [id, ss, ss.map { |sp| spell.call(sp) }]
  end
  matching = lambda do |&pred|
    rows.select { |_id, ss, _| !ss.nil? && pred.call(ss) }.map { |id, _, _| id.to_s }
  end
  member = ->(k) { matching.call { |ss| ss.include?(k) } }
  contains = ->(ks) { matching.call { |ss| ks.all? { |k| ss.include?(k) } } }
  equal = ->(qs) { matching.call { |ss| ss == qs } }

  lit = ->(t) { t.nil? ? "NULL" : "'{#{t.map { |e| "\"#{e}\"" }.join(',')}}'" }
  arr = ->(ss) { "'{#{ss.map { |sp| "\"#{spell.call(sp)}\"" }.join(',')}}'::interval[]" }

  out = header(seed, GIN_INTERVAL_REQ,
               "GIN over interval element arrays (bounded vs full-scan spellings)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v interval[])")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, _, t| "(#{id}, #{lit.call(t)})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_v_gin ON t USING gin (v)")

  spans.sample(3, random: rng).each do |k|
    ks = spell.call(k)
    exp = member.call(k)
    out << "# '#{ks}'::interval = ANY(v) — GIN bound vs NOT (<> ALL) full scan"
    q(out, "I", "SELECT id FROM t WHERE '#{ks}'::interval = ANY(v) ORDER BY id", exp)
    q(out, "I", "SELECT id FROM t WHERE NOT ('#{ks}'::interval <> ALL(v)) ORDER BY id", exp)
  end

  pair = spans.sample(2, random: rng)
  exp = contains.call(pair)
  out << "# v @> a two-span query — GIN bound vs <@ full scan"
  q(out, "I", "SELECT id FROM t WHERE v @> #{arr.call(pair)} ORDER BY id", exp)
  q(out, "I", "SELECT id FROM t WHERE #{arr.call(pair)} <@ COALESCE(v, v) ORDER BY id", exp)

  # An existing non-empty row, every element re-spelled (still equal under span =).
  eq_src = rows.filter_map { |_id, ss, _| ss }.reject(&:empty?).sample(random: rng) || [day]
  exp = equal.call(eq_src)
  out << "# v = a re-spelled stored array — GIN bound + residual = vs NOT (<>) full scan"
  q(out, "I", "SELECT id FROM t WHERE v = #{arr.call(eq_src)} ORDER BY id", exp)
  q(out, "I", "SELECT id FROM t WHERE NOT (v <> #{arr.call(eq_src)}) ORDER BY id", exp)

  out.join("\n") + "\n"
end

# Sequential UPDATE/DELETE (planner.md §5.5) and GIN leaf edits (gin.md §5.2).
# No index bounds the predicates. Each array contributes two shared terms and
# one singleton. The range delete leaves holes at NULL rows and changes the
# positions of later edits in a window of sorted requests.
def gen_gin_mutation_scan(seed)
  rng = Random.new(seed)
  center = rng.rand(490..530)
  divisor = rng.rand(3..5)
  cutoff = rng.rand(1..48)
  skip = rng.rand(0...7)
  out = header(seed, GIN_MUTATION_SCAN_REQ, "Sequential mutation filters and GIN maintenance")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end

  # SQL remainder has the dividend's sign. Ruby % would select a different set.
  rows = {}
  updated = []
  (1..1024).each do |id|
    n = id % 17 == 0 ? nil : id - center
    next if (n && n >= cutoff) || id % 7 == skip

    changed = n && n.remainder(divisor) == -1
    updated << id if changed
    tags = [id % 127, (changed ? 200 : 140) + id % 8, (changed ? 3000 : 1000) + id]
    rows[id] = [n, 7 * id + (changed ? 1 : 0), tags]
  end
  expected = rows.flat_map do |id, (n, v, tags)|
    [id.to_s, n.nil? ? "NULL" : n.to_s, v.to_s, "{#{tags.join(',')}}", id.to_s]
  end
  # Both the previous and current singleton of a re-tagged survivor,
  # plus a deleted singleton and terms from each group of shared lists.
  moved = updated.sample(random: rng)
  removed = (900..1024).reject { |id| rows.key?(id) }.sample(random: rng)
  terms = [1000 + moved, 3000 + moved, 1000 + removed, moved % 127, 140 + moved % 8, 200 + moved % 8]
  [["docs", "n", "id"], ["twin", "COALESCE(n, n)", "COALESCE(id, id)"]].each do |table, val, key|
    stmt(out, "CREATE TABLE #{table} (id bigint PRIMARY KEY, n bigint, v bigint, tags bigint[], note text)")
    write.call("INSERT INTO #{table} SELECT g, CASE WHEN g % 17 = 0 THEN NULL ELSE g - #{center} END, " \
               "7 * g, ARRAY[g % 127,140 + g % 8,1000 + g], g::text FROM generate_series(1,1024) AS g")
    write.call("CREATE INDEX docs_tags ON docs USING gin (tags)") if table == "docs"
    write.call("UPDATE #{table} SET v = v + 1, tags = ARRAY[id % 127,200 + id % 8,3000 + id] " \
               "WHERE #{val} % #{divisor} = -1")
    write.call("DELETE FROM #{table} WHERE #{val} >= #{cutoff}")
    write.call("DELETE FROM #{table} WHERE #{key} % 7 = #{skip}")
    write.call("DELETE FROM #{table} WHERE #{val} % 7 = 8")
    q(out, "IIITT", "SELECT id, n, v, tags, note FROM #{table} ORDER BY id", expected)
    terms.each do |term|
      ids = rows.filter_map { |id, (_, _, tags)| id.to_s if tags.include?(term) }
      q(out, "I", "SELECT id FROM #{table} WHERE tags @> '{#{term}}'::bigint[] ORDER BY id", ids)
    end
  end
  out.join("\n") + "\n"
end

# Keep the variable region a single typed array (leaf-write-cost.md §10).
# Covering reads expose stale postings even if a row recheck would hide them.
def gen_gin_packed_update(seed)
  rng = Random.new(seed)
  term = rng.rand(0...23)
  wide = [-1, -1024, 65536].sample(random: rng)
  rows = (1..2048).to_h { |id| [id, [id % 23, 24 + id % 7, 32 + id % 19]] }
  rows[37] = nil
  rows[41] = []
  touched = rows.filter_map { |id, tags| id if tags&.include?(term) }
  neighbor = touched.first + 1
  out = header(seed, GIN_PACKED_UPDATE_REQ, "Packed array replacements and GIN postings")
  write = lambda do |sql|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 4194304"
    stmt(out, sql)
  end
  probe = lambda do |tag|
    ids = rows.filter_map { |id, tags| id.to_s if tags&.include?(tag) }
    ["tags", "COALESCE(tags, tags)"].each do |col|
      out << "# max_cost: 1000000"
      q(out, "I", "SELECT id FROM docs WHERE #{col} @> '{#{tag}}'::bigint[] ORDER BY id", ids)
    end
  end
  stmt(out, "CREATE TABLE docs (id bigint PRIMARY KEY, tags bigint[])")
  write.call("INSERT INTO docs SELECT g, CASE WHEN g = 37 THEN NULL WHEN g = 41 THEN '{}'::bigint[] " \
             "ELSE ARRAY[g % 23,24 + g % 7,32 + g % 19] END FROM generate_series(1,2048) AS g")
  write.call("CREATE INDEX docs_tags ON docs USING gin (tags)")

  # The first two updates stay within the original six-bit range.
  write.call("UPDATE docs SET tags = ARRAY[24 + id % 7,54::bigint,54::bigint] WHERE tags @> '{#{term}}'::bigint[]")
  touched.each { |id| rows[id] = [24 + id % 7, 54, 54] }
  write.call("UPDATE docs SET tags = tags WHERE tags @> '{54}'::bigint[]")
  probe.call(term)
  probe.call(54)
  q(out, "IT", "SELECT id, tags FROM docs WHERE tags @> '{54}'::bigint[] ORDER BY id",
    touched.flat_map { |id| [id.to_s, "{#{rows.fetch(id).join(',')}}"] })

  # A disjoint DELETE must retain the private replacements on the same leaf.
  write.call("WITH changed AS (UPDATE docs SET tags = '{54,55}'::bigint[] WHERE tags @> '{54}'::bigint[]) " \
             "DELETE FROM docs WHERE id = #{neighbor}")
  touched.each { |id| rows[id] = [54, 55] }
  rows.delete(neighbor)
  id = touched.sample(random: rng)
  write.call("UPDATE docs SET tags = '{55,#{wide}}'::bigint[] WHERE id = #{id}")
  rows[id] = [55, wide]
  [24 + neighbor % 7, 54, 55, wide].each { |tag| probe.call(tag) }
  expected = rows.flat_map { |key, tags| [key.to_s, tags ? "{#{tags.join(',')}}" : "NULL"] }
  q(out, "IT", "SELECT id, tags FROM docs ORDER BY id", expected)
  out.join("\n") + "\n"
end

# --- scenario: GIN-bounded UPDATE/DELETE (index-bound mutation vs <@ full-scan mutation) ---------
# A GIN-bounded UPDATE/DELETE bounds its TARGET-ROW scan through the index (spec/design/gin.md §6;
# query.gin_mutation): `UPDATE … WHERE tags @> Q` takes the @> bound, `DELETE … WHERE c = ANY(tags)`
# the single-term membership bound. The SEMANTICALLY IDENTICAL predicates spelled with `<@` —
# `Q <@ COALESCE(tags, tags)` (= `tags @> Q`) and `'{c}' <@ COALESCE(tags, tags)` (= c ∈ tags) — are NOT GIN-accelerated (the wrapped
# column is not the indexed column) and full-scan. So the metamorphic relation runs the SAME mutation sequence on
# two identically-seeded tables — t1 via the GIN-accelerable spellings (the new bound path), t2 via
# the `<@` spellings (the old full-scan path) — and asserts BOTH reach the SAME end state, which is
# the by-construction expected state (UPDATE m=1 on rows whose tags ⊇ Q, then DELETE rows containing
# c). This catches a GIN-bounded-mutation bug ALL cores might share (the bound admits the wrong rows,
# or maintenance corrupts state), which differential testing alone cannot. No NULL ELEMENTS are
# generated, so the oracle is exact; `'{…}'::i32[]` literals pin the element type.
def gen_gin_mutation(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  null_id = ids.sample(random: rng)
  # (id, tags): a small int array from a small domain; one row is NULL and some are empty {}.
  rows = ids.map do |id|
    next [id, nil] if id == null_id

    [id, Array.new(rng.rand(0..3)) { rng.rand(0..4) }]
  end

  elems = rows.filter_map { |_id, t| t }.flatten
  present = elems.sample(random: rng) || 0
  # Q = a 1- or 2-term @> query: `present` plus a co-occurring DISTINCT element when one exists
  # (so @> admits ≥1 row); else just `present` (the .uniq collapses the duplicate — still valid).
  partner = rows.filter_map { |_id, t| t }.find { |t| t.include?(present) && (t.uniq - [present]).any? }
  k2 = partner ? (partner.uniq - [present]).sample(random: rng) : present
  qa = [present, k2].uniq
  c = elems.sample(random: rng) || 0 # the = ANY membership delete term (may equal present)

  # By construction: UPDATE sets m=1 on rows whose (non-NULL) tags ⊇ Q, THEN DELETE removes rows
  # whose (non-NULL) tags contain c. Survivors keep m (1 iff they matched @> Q). NULL/empty tags
  # never match either, so those rows survive with m=0.
  contains_qa = ->(t) { !t.nil? && qa.all? { |k| t.include?(k) } }
  survivors = rows.reject { |_id, t| !t.nil? && t.include?(c) }
  expected = survivors.sort_by(&:first).flat_map { |id, t| [id.to_s, contains_qa.call(t) ? "1" : "0"] }

  arr = ->(ks) { "'{#{ks.join(',')}}'::i32[]" }
  ins = rows.map { |id, t| "(#{id}, #{t.nil? ? 'NULL' : "'{#{t.join(',')}}'"}, 0)" }.join(", ")

  out = header(seed, GIN_MUT_REQ, "GIN-bounded UPDATE/DELETE (index-bound mutation vs <@ full-scan mutation)")
  stmt(out, "CREATE TABLE t1 (id i32 PRIMARY KEY, tags i32[], m i32)")
  stmt(out, "CREATE TABLE t2 (id i32 PRIMARY KEY, tags i32[], m i32)")
  stmt(out, "INSERT INTO t1 VALUES #{ins}")
  stmt(out, "INSERT INTO t2 VALUES #{ins}")
  stmt(out, "CREATE INDEX t1_tags_gin ON t1 USING gin (tags)")
  stmt(out, "CREATE INDEX t2_tags_gin ON t2 USING gin (tags)")

  out << "# t1: GIN-bounded mutations — `tags @> Q` and `c = ANY(tags)` take the index bound"
  stmt(out, "UPDATE t1 SET m = 1 WHERE tags @> #{arr.call(qa)}")
  stmt(out, "DELETE FROM t1 WHERE #{c} = ANY(tags)")
  out << "# t2: the SAME predicates spelled with <@ over the wrapped column — NOT GIN-accelerated (full scan)"
  stmt(out, "UPDATE t2 SET m = 1 WHERE #{arr.call(qa)} <@ COALESCE(tags, tags)")
  stmt(out, "DELETE FROM t2 WHERE #{arr.call([c])} <@ COALESCE(tags, tags)")

  out << "# both tables reach the SAME by-construction end state (the bound is transparent under mutation)"
  q(out, "II", "SELECT id, m FROM t1 ORDER BY id", expected)
  q(out, "II", "SELECT id, m FROM t2 ORDER BY id", expected)

  out.join("\n") + "\n"
end

# --- scenario: TLP (ternary-logic partitioning) -----------------------------------------------
# Kleene 3-valued helpers: Ruby `nil` is SQL UNKNOWN. A comparison with a NULL operand is UNKNOWN;
# AND/OR follow Kleene logic; NOT(UNKNOWN) is UNKNOWN. These mirror jed's PG-default 3VL exactly
# (CLAUDE.md §8) and are how the partition is computed BY CONSTRUCTION — no oracle is consulted.
def tlp_lt(x, k) = x.nil? ? nil : x < k
def tlp_gt(x, k) = x.nil? ? nil : x > k
def tlp_le(x, k) = x.nil? ? nil : x <= k
def tlp_ge(x, k) = x.nil? ? nil : x >= k
def tlp_eq(x, y) = x.nil? || y.nil? ? nil : x == y
def tlp_add(x, y) = x.nil? || y.nil? ? nil : x + y

def tlp_and(p, q)
  return false if p == false || q == false
  return nil if p.nil? || q.nil?

  true
end

def tlp_or(p, q)
  return true if p == true || q == true
  return nil if p.nil? || q.nil?

  false
end

# PG's select_div_scale for an integer / integer quotient (both operands scale 0) — decimal.md §4,
# reproduced so AVG's by-construction expected carries the exact display scale. `w` is the base-10⁴
# weight of the leading digit group, `f` that group's value; a zero operand is w = 0, f = 0.
def tlp_div_scale(n, d)
  wf = lambda do |x|
    x = x.abs
    next [0, 0] if x.zero?

    w = (x.to_s.size - 1) / 4
    [w, x / 10**(4 * w)]
  end
  w1, f1 = wf.call(n)
  w2, f2 = wf.call(d)
  qweight = w1 - w2
  qweight -= 1 if f1 <= f2
  (16 - 4 * qweight).clamp(0, 1000)
end

# AVG = sum::decimal / count::decimal (aggregates.md §3): long-divide to select_div_scale, rounding
# half away from zero (decimal.md §4), rendered as jed prints a decimal. count 0 (empty/all-NULL) is NULL.
def tlp_avg(sum, count, min_scale: 0)
  return "NULL" if count.zero?

  scale = [min_scale, tlp_div_scale(sum, count)].max
  q, r = (sum.abs * 10**scale).divmod(count)
  q += 1 if 2 * r >= count
  digits = q.to_s.rjust(scale + 1, "0")
  text = scale.zero? ? digits : "#{digits[0...-scale]}.#{digits[-scale..]}"
  sum.negative? && q.positive? ? "-#{text}" : text
end

# Ternary-Logic Partitioning (SQLancer): for ANY predicate p, every row falls into EXACTLY ONE of
# three partitions — p is TRUE (`WHERE p`), p is FALSE (`WHERE NOT p`), or p is UNKNOWN
# (`WHERE p IS NULL`). So the three partitions UNION ALL must reconstruct the unpartitioned table,
# and each partition must equal its by-construction slice. This is an independent oracle for jed's
# 3-valued NULL logic (the §8 divergence hotspot): a bug in comparison-with-NULL, the Kleene
# AND/OR/NOT connectives, or `IS NULL` shows up as a partition that does not reconstruct the whole.
def gen_tlp(seed)
  rng = Random.new(seed)
  # 10 rows; a and b each ~25% NULL, drawn from small domains so each predicate yields a mix of
  # TRUE / FALSE / UNKNOWN across the rows (all three partition arms non-trivial). id is the PK,
  # never NULL, so predicates use the nullable a/b to reach the UNKNOWN arm.
  dom_a = [-5, 0, 5, 10, 15]
  dom_b = [0, 5, 10, 20]
  rows = (1..10).map do |id|
    a = rng.rand < 0.25 ? nil : dom_a.sample(random: rng)
    b = rng.rand < 0.25 ? nil : dom_b.sample(random: rng)
    [id, a, b]
  end
  k = [0, 5, 10].sample(random: rng)
  m = [0, 5].sample(random: rng)

  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  flat = ->(rs) { rs.flat_map { |id, a, b| [id.to_s, lit.call(a), lit.call(b)] } }
  whole = rows.sort_by(&:first)

  # Each predicate: its SQL text + a 3VL evaluator over (a, b) (true / false / nil=UNKNOWN).
  preds = [
    ["a < #{k}",              ->(a, _b) { tlp_lt(a, k) }],
    ["a = b",                 ->(a, b) { tlp_eq(a, b) }],
    ["a < #{k} AND b > #{m}", ->(a, b) { tlp_and(tlp_lt(a, k), tlp_gt(b, m)) }],
    ["a < #{k} OR b > #{m}",  ->(a, b) { tlp_or(tlp_lt(a, k), tlp_gt(b, m)) }],
    ["a + b < #{k}",          ->(a, b) { (s = tlp_add(a, b)).nil? ? nil : s < k }],
  ]

  out = header(seed, TLP_REQ, "TLP ternary-logic partitioning (WHERE p / NOT p / p IS NULL reconstruct the whole)", note: TLP_NOTE)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{lit.call(a)}, #{lit.call(b)})" }.join(', ')}")

  out << "# reference: the whole table — every row falls in exactly one partition below"
  q(out, "III", "SELECT id, a, b FROM t ORDER BY id", flat.call(whole))

  preds.each do |sql, ev|
    part = ->(want) { whole.select { |_id, a, b| ev.call(a, b) == want } }
    out << "# predicate p = (#{sql}) — TRUE / FALSE / UNKNOWN partition the rows in 3VL"
    out << "# p TRUE -> WHERE p"
    q(out, "III", "SELECT id, a, b FROM t WHERE #{sql} ORDER BY id", flat.call(part.call(true)))
    out << "# p FALSE -> WHERE NOT (p)"
    q(out, "III", "SELECT id, a, b FROM t WHERE NOT (#{sql}) ORDER BY id", flat.call(part.call(false)))
    out << "# p UNKNOWN -> WHERE (p) IS NULL"
    q(out, "III", "SELECT id, a, b FROM t WHERE (#{sql}) IS NULL ORDER BY id", flat.call(part.call(nil)))
    out << "# the three partitions UNION ALL reconstruct the whole — MUST equal the reference"
    q(out, "III",
      "SELECT id, a, b FROM t WHERE #{sql} " \
      "UNION ALL SELECT id, a, b FROM t WHERE NOT (#{sql}) " \
      "UNION ALL SELECT id, a, b FROM t WHERE (#{sql}) IS NULL ORDER BY id",
      flat.call(whole))
  end

  # Aggregate TLP (SQLancer): an aggregate over the whole table is RECONSTRUCTED from the SAME
  # aggregate over the three 3VL partitions — a metamorphic oracle independent of the row-level
  # reconstruction above, and the one that stresses the aggregate + NULL-combination paths. The
  # AND predicate (the richest 3VL shape) partitions the rows; the reconstructed value does not
  # depend on the predicate (that is the invariant), so every expected value is computed BY
  # CONSTRUCTION from the base data — no oracle. Two families:
  ap, = preds[2]
  agg_lit = ->(v) { v.nil? ? "NULL" : v.to_s }
  bs_all = rows.map { |_id, _a, b| b }.compact # the non-NULL b values over the whole table

  # (1) UNGROUPED, via scalar-subquery combination over the three partitions. COUNT never returns
  # NULL so the parts add directly; SUM needs COALESCE(part, 0) to turn an empty/all-NULL partition's
  # NULL into the additive identity; MIN/MAX have no additive identity, so they COMBINE with LEAST /
  # GREATEST, which drop the NULL an empty partition yields (COALESCE grammar.md §51, LEAST/GREATEST
  # §52 — the functions that unblocked the SUM/COUNT and MIN/MAX forms; conformance.md §8).
  out << "# aggregate TLP: COUNT over the whole = the three partition counts summed (p = #{ap})"
  q(out, "I", "SELECT count(*) FROM t", [rows.size.to_s])
  q(out, "I",
    "SELECT (SELECT count(*) FROM t WHERE #{ap}) + (SELECT count(*) FROM t WHERE NOT (#{ap})) " \
    "+ (SELECT count(*) FROM t WHERE (#{ap}) IS NULL)",
    [rows.size.to_s])
  q(out, "I", "SELECT count(b) FROM t", [bs_all.size.to_s])
  q(out, "I",
    "SELECT (SELECT count(b) FROM t WHERE #{ap}) + (SELECT count(b) FROM t WHERE NOT (#{ap})) " \
    "+ (SELECT count(b) FROM t WHERE (#{ap}) IS NULL)",
    [bs_all.size.to_s])

  # SUM — COALESCE each partition's sum to 0 (an empty/all-NULL partition sums to NULL); the whole
  # is COALESCEd too so an all-NULL b column reconstructs as 0 on both sides.
  out << "# aggregate TLP: SUM over the whole = COALESCE(partition sum, 0) summed (COALESCE grammar.md §51)"
  q(out, "I", "SELECT COALESCE(sum(b), 0) FROM t", [bs_all.sum.to_s])
  q(out, "I",
    "SELECT COALESCE((SELECT sum(b) FROM t WHERE #{ap}), 0) " \
    "+ COALESCE((SELECT sum(b) FROM t WHERE NOT (#{ap})), 0) " \
    "+ COALESCE((SELECT sum(b) FROM t WHERE (#{ap}) IS NULL), 0)",
    [bs_all.sum.to_s])

  # MIN / MAX — no additive identity; LEAST / GREATEST combine the parts, dropping the NULL an empty
  # partition yields (and returning NULL only when every partition is empty/all-NULL).
  out << "# aggregate TLP: MIN over the whole = LEAST of the partition mins (LEAST grammar.md §52)"
  q(out, "I", "SELECT min(b) FROM t", [agg_lit.call(bs_all.min)])
  q(out, "I",
    "SELECT LEAST((SELECT min(b) FROM t WHERE #{ap}), (SELECT min(b) FROM t WHERE NOT (#{ap})), " \
    "(SELECT min(b) FROM t WHERE (#{ap}) IS NULL))",
    [agg_lit.call(bs_all.min)])
  out << "# aggregate TLP: MAX over the whole = GREATEST of the partition maxes (GREATEST grammar.md §52)"
  q(out, "I", "SELECT max(b) FROM t", [agg_lit.call(bs_all.max)])
  q(out, "I",
    "SELECT GREATEST((SELECT max(b) FROM t WHERE #{ap}), (SELECT max(b) FROM t WHERE NOT (#{ap})), " \
    "(SELECT max(b) FROM t WHERE (#{ap}) IS NULL))",
    [agg_lit.call(bs_all.max)])

  # AVG — not decomposable from the partition averages: it reconstructs as (total SUM)::decimal /
  # (total COUNT)::decimal, the same division AVG itself finalizes with (aggregates.md §3), so both
  # sides carry the select_div_scale display scale. CASE turns an all-NULL column's 0 count into
  # NULL (AVG's empty result) instead of a 22012 division by zero.
  avg_all = tlp_avg(bs_all.sum, bs_all.size)
  out << "# aggregate TLP: AVG over the whole = (summed partition sums)::decimal / (summed partition counts)::decimal"
  q(out, "D", "SELECT avg(b) FROM t", [avg_all])
  q(out, "D",
    "SELECT CASE WHEN c = 0 THEN NULL ELSE s::decimal / c::decimal END FROM (SELECT " \
    "COALESCE((SELECT sum(b) FROM t WHERE #{ap}), 0) " \
    "+ COALESCE((SELECT sum(b) FROM t WHERE NOT (#{ap})), 0) " \
    "+ COALESCE((SELECT sum(b) FROM t WHERE (#{ap}) IS NULL), 0) AS s, " \
    "(SELECT count(b) FROM t WHERE #{ap}) + (SELECT count(b) FROM t WHERE NOT (#{ap})) " \
    "+ (SELECT count(b) FROM t WHERE (#{ap}) IS NULL) AS c) x",
    [avg_all])

  # (2) GROUPED (GROUP BY a), the aggregate-GROUP-BY-TLP super-aggregate: each partition is
  # aggregated PER GROUP, the three partials are UNION ALL'd in a derived table (grammar.md §42),
  # then re-aggregated per group (sum-of-sums, sum-of-counts, min-of-mins, max-of-maxes). p
  # partitions each group's rows across the arms, so an empty group-partition contributes no row and
  # the outer aggregate skips it. SUM/COUNT widen (i32->i64->decimal) under re-aggregation, so the
  # recombined value is cast back to i64 to match the direct aggregate's type; MIN/MAX keep i32.
  # a is nullable, so one group is the NULL group (jed sorts it last, matching PG — encoding.md).
  groups = rows.group_by { |_id, a, _b| a }
  gkeys = groups.keys.compact.sort + (groups.key?(nil) ? [nil] : [])
  grp_bs = ->(ga) { groups[ga].map { |_id, _a, b| b }.compact }
  # the three partitions of t, each aggregated per group; only the first arm needs the aliases.
  # `aggs` is {alias => aggregate expression}.
  part_arms = lambda do |aggs|
    named = aggs.map { |al, agg| "#{agg} AS #{al}" }.join(", ")
    bare = aggs.values.join(", ")
    "(SELECT a, #{named} FROM t WHERE #{ap} GROUP BY a " \
    "UNION ALL SELECT a, #{bare} FROM t WHERE NOT (#{ap}) GROUP BY a " \
    "UNION ALL SELECT a, #{bare} FROM t WHERE (#{ap}) IS NULL GROUP BY a) x"
  end
  flat_grp = ->(val) { gkeys.flat_map { |ga| [agg_lit.call(ga), val.call(ga)] } }

  out << "# aggregate GROUP BY TLP: per-group aggregate = the partition partials re-aggregated per group"
  out << "# COUNT -> sum-of-counts (::i64: count(*) widens under re-aggregation)"
  count_g = ->(ga) { groups[ga].size.to_s }
  q(out, "II", "SELECT a, count(*) FROM t GROUP BY a ORDER BY a", flat_grp.call(count_g))
  q(out, "II",
    "SELECT a, sum(c)::i64 FROM #{part_arms.call('c' => 'count(*)')} GROUP BY a ORDER BY a",
    flat_grp.call(count_g))
  out << "# SUM -> sum-of-sums (::i64: sum widens i32->i64->decimal under re-aggregation)"
  sum_g = ->(ga) { (b = grp_bs.call(ga)).empty? ? "NULL" : b.sum.to_s }
  q(out, "II", "SELECT a, sum(b) FROM t GROUP BY a ORDER BY a", flat_grp.call(sum_g))
  q(out, "II",
    "SELECT a, sum(s)::i64 FROM #{part_arms.call('s' => 'sum(b)')} GROUP BY a ORDER BY a",
    flat_grp.call(sum_g))
  out << "# MIN -> min-of-mins (element type preserved, no cast)"
  min_g = ->(ga) { (b = grp_bs.call(ga)).empty? ? "NULL" : b.min.to_s }
  q(out, "II", "SELECT a, min(b) FROM t GROUP BY a ORDER BY a", flat_grp.call(min_g))
  q(out, "II",
    "SELECT a, min(m) FROM #{part_arms.call('m' => 'min(b)')} GROUP BY a ORDER BY a",
    flat_grp.call(min_g))
  out << "# MAX -> max-of-maxes (element type preserved, no cast)"
  max_g = ->(ga) { (b = grp_bs.call(ga)).empty? ? "NULL" : b.max.to_s }
  q(out, "II", "SELECT a, max(b) FROM t GROUP BY a ORDER BY a", flat_grp.call(max_g))
  q(out, "II",
    "SELECT a, max(m) FROM #{part_arms.call('m' => 'max(b)')} GROUP BY a ORDER BY a",
    flat_grp.call(max_g))
  out << "# AVG -> sum-of-sums::decimal / sum-of-counts::decimal (CASE: an all-NULL-b group averages to NULL)"
  avg_g = ->(ga) { tlp_avg((b = grp_bs.call(ga)).sum, b.size) }
  q(out, "ID", "SELECT a, avg(b) FROM t GROUP BY a ORDER BY a", flat_grp.call(avg_g))
  q(out, "ID",
    "SELECT a, CASE WHEN sum(c) = 0 THEN NULL ELSE sum(s)::decimal / sum(c)::decimal END " \
    "FROM #{part_arms.call('s' => 'sum(b)', 'c' => 'count(b)')} GROUP BY a ORDER BY a",
    flat_grp.call(avg_g))

  out.join("\n") + "\n"
end

# --- scenario: CTE inline / materialize / direct equivalence ----------------------------------
# A single-reference CTE is INLINED, a MATERIALIZED one runs once and is buffered (cte.md §3);
# both must return the SAME rows as the equivalent query written without the WITH. The predicate
# selects a by-construction subset, so the expected rows are known without an oracle.
def gen_cte(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(12, random: rng).sort
  rows = ids.map { |id| [id, rng.rand(-100..100)] }
  block = ->(pred) { rows.select { |id, v| pred.call(id, v) }.flat_map { |id, v| [id.to_s, v.to_s] } }

  lo, hi = ids.sample(2, random: rng).sort
  k = rng.rand(-100..100)

  out = header(seed, CTE_REQ, "CTE inline vs materialize vs direct (all equivalent)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id}, #{v})" }.join(', ')}")

  # Three forms that MUST return identical rows: the direct query, a single-reference CTE (which
  # inlines), and a MATERIALIZED CTE (which buffers). Cost differs; rows do not.
  triple = lambda do |title, pred_sql, exp|
    out << "# #{title} — direct"
    q(out, "II", "SELECT id, v FROM t WHERE #{pred_sql} ORDER BY id", exp)
    out << "# same, via a single-reference CTE (inlined) — MUST match"
    q(out, "II", "WITH c AS (SELECT id, v FROM t WHERE #{pred_sql}) SELECT id, v FROM c ORDER BY id", exp)
    out << "# same, via a MATERIALIZED CTE (buffered) — MUST match"
    q(out, "II",
      "WITH c AS MATERIALIZED (SELECT id, v FROM t WHERE #{pred_sql}) SELECT id, v FROM c ORDER BY id", exp)
  end

  triple.call("range #{lo}..#{hi}", "id BETWEEN #{lo} AND #{hi}",
              block.call(->(id, _v) { id >= lo && id <= hi }))
  triple.call("v > #{k} (full scan on a non-key column)", "v > #{k}",
              block.call(->(_id, v) { v > k }))
  triple.call("empty (id BETWEEN 41 AND 50)", "id BETWEEN 41 AND 50",
              block.call(->(id, _v) { id >= 41 && id <= 50 }))

  out.join("\n") + "\n"
end

# --- scenario: window frame sliding-window optimization (sliding path vs an equivalent form) -----
# The sliding-window optimization (window.md §5.2) carries ONE accumulator across rows instead of
# re-folding each frame: an EXPANDING frame (UNBOUNDED PRECEDING) folds each row once, a MOVING
# count un-folds the rows leaving on the left. A bug shared by all three cores would survive the
# differential check, so this is an independent oracle: the explicit expanding-ROWS form (the
# sliding path) must equal the DEFAULT-frame form (the separate running-pass path) — distinct ids
# ⇒ no peers ⇒ the two frames coincide — and the moving forms must match the by-construction rows.
def gen_window_frame(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(rng.rand(8..12), random: rng).sort
  vals = ids.map { rng.rand(-50..50) }
  n = ids.length

  out = header(seed, WINDOW_REQ, "window frame sliding optimization (sliding path vs running-pass / construction)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{ids.each_index.map { |i| "(#{ids[i]}, #{vals[i]})" }.join(', ')}")

  # Running prefix aggregates (distinct ids ⇒ each row is its own peer ⇒ explicit ROWS ... CURRENT
  # ROW == the default RANGE frame), as the by-construction oracle for both forms of the pair.
  psum = []
  pmax = []
  s = 0
  mx = nil
  vals.each do |v|
    s += v
    mx = mx.nil? ? v : [mx, v].max
    psum << s
    pmax << mx
  end
  exp_sum = ids.each_index.flat_map { |i| [ids[i].to_s, psum[i].to_s] }
  exp_max = ids.each_index.flat_map { |i| [ids[i].to_s, pmax[i].to_s] }

  out << "# expanding SUM: explicit ROWS UNBOUNDED PRECEDING..CURRENT ROW (the sliding path)"
  q(out, "II", "SELECT id, sum(v) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS s FROM t ORDER BY id", exp_sum)
  out << "# default frame (the separate running-pass path) — MUST match"
  q(out, "II", "SELECT id, sum(v) OVER (ORDER BY id) AS s FROM t ORDER BY id", exp_sum)

  out << "# expanding MAX: explicit ROWS (the sliding path — min/max benefit from the expanding case)"
  q(out, "II", "SELECT id, max(v) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS mx FROM t ORDER BY id", exp_max)
  out << "# default frame — MUST match"
  q(out, "II", "SELECT id, max(v) OVER (ORDER BY id) AS mx FROM t ORDER BY id", exp_max)

  # Moving 3-row window (positional ROWS): count exercises the removable un-fold path, sum the
  # partial-rebuild path. Expected rows are known by construction over the sorted positions.
  mcount = []
  msum = []
  (0...n).each do |i|
    lo = [0, i - 1].max
    hi = [n - 1, i + 1].min
    mcount << (hi - lo + 1)
    msum << (lo..hi).sum { |k| vals[k] }
  end
  exp_mc = ids.each_index.flat_map { |i| [ids[i].to_s, mcount[i].to_s] }
  exp_ms = ids.each_index.flat_map { |i| [ids[i].to_s, msum[i].to_s] }

  out << "# moving COUNT(*) ROWS 1 PRECEDING..1 FOLLOWING (the sliding un-fold path) — by construction"
  q(out, "II", "SELECT id, count(*) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) AS c FROM t ORDER BY id", exp_mc)
  out << "# moving SUM over the same frame (the partial-rebuild path) — by construction"
  q(out, "II", "SELECT id, sum(v) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) AS ms FROM t ORDER BY id", exp_ms)

  out.join("\n") + "\n"
end

# --- scenario: window sharing (several functions over one window, one partition/sort pass) ------
# Window functions whose definitions share an identical PARTITION BY + ORDER BY are partitioned and
# sorted ONCE (window.md §5.2, `group_window_specs`), each then writing its own result column. The
# sharing is a pure wall-clock optimization, so every spelling must agree with the rows known by
# construction: the functions over one named window (`OVER w` — one shared group), the same
# definition repeated inline, the definition reached by extending a named base (`OVER (wp ORDER BY
# v)`), each function computed ALONE (an unshared single-spec group), and the shared functions
# interleaved with a different window (so a grouping slip would write a result into the wrong
# column). Ties on `v` exercise peer handling; `lag` follows the pinned PK tie-break (window.md D1).
def gen_window_share(seed)
  rng = Random.new(seed)
  n = rng.rand(9..14)
  rows = (1..n).map { |id| [id, rng.rand(1..3), rng.rand(0..4)] } # [id, g, v]

  out = header(seed, WINDOW_SHARE_REQ, "window sharing (functions over one window vs each alone)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, g, v| "(#{id}, #{g}, #{v})" }.join(', ')}")

  # By construction over PARTITION BY g ORDER BY v (ties sequenced by id, the PK tie-break).
  res = {}
  rows.group_by { |r| r[1] }.each_value do |part|
    sorted = part.sort_by { |id, _g, v| [v, id] }
    sorted.each_with_index do |(id, _g, v), pos|
      smaller = sorted.count { |r| r[2] < v }
      peers_through = sorted.select { |r| r[2] <= v }
      res[id] = {
        rn: pos + 1,
        rk: smaller + 1,
        dr: sorted.map { |r| r[2] }.uniq.count { |x| x < v } + 1,
        s: peers_through.sum { |r| r[2] },
        c: peers_through.size,
        lag: pos.zero? ? "NULL" : sorted[pos - 1][2].to_s,
      }
    end
  end
  ids = rows.map(&:first)
  rn_desc = ids.sort.reverse.each_with_index.to_h { |id, i| [id, i + 1] }
  cols = ->(*keys) { ids.flat_map { |id| [id.to_s] + keys.map { |k| k == :rnd ? rn_desc[id].to_s : res[id][k].to_s } } }
  w = "PARTITION BY g ORDER BY v"

  # A matching final order may reuse positions, a different one must
  # preserve the window result by input identity. DISTINCT also takes
  # this result through the blocking spools on file-backed databases.
  ordered = rows.sort_by { |id, _g, v| [v, id] }.map(&:first)
  numbers = ordered.each_with_index.to_h { |id, i| [id, i + 1] }
  # A distinct window in PK order can skip a sort. Force sorting
  # with a neutral expression and check both directions after the window.
  [["ASC", ids], ["DESC", ids.reverse]].each do |dir, order|
    expected = order.drop(2).first(5).flat_map { |id| [id.to_s, numbers[id].to_s] }
    ["id", "id+0"].each do |key|
      out << "# max_cost: 1000000"
      q(out, "II", "SELECT DISTINCT #{key},row_number() OVER (ORDER BY v,id) FROM t ORDER BY #{key} #{dir} LIMIT 5 OFFSET 2", expected)
    end
  end
  cte = "WITH c AS MATERIALIZED (SELECT id,g,v FROM t)"
  [[:same, ordered, "v,id"], [:other, ids, "id"]].each do |kind, order, keys|
    expected = order.drop(2).first(5).flat_map { |id| [id.to_s, numbers[id].to_s] }
    q(out, "II", "#{cte} SELECT id,row_number() OVER (ORDER BY v,id) FROM c ORDER BY #{keys} LIMIT 5 OFFSET 2", expected)
    # Compare position reuse under a finite account with a materialized
    # window key. The bounded generated values make adding zero exact.
    if kind == :same
      ["v", "v+0"].each do |key|
        out << "# max_cost: 1000000"
        out << "# max_query_memory_bytes: 1000000"
        q(out, "II", "#{cte} SELECT id,row_number() OVER (ORDER BY #{key},id) FROM c ORDER BY v,id LIMIT 5 OFFSET 2", expected)
      end
    end
    if kind == :other
      q(out, "II", "SELECT DISTINCT id,row_number() OVER (ORDER BY v,id) FROM t ORDER BY id LIMIT 5 OFFSET 2", expected)
    end
  end
  q(out, "II", "#{cte} SELECT id,row_number() OVER (PARTITION BY g ORDER BY v,id) FROM c ORDER BY id",
    ids.flat_map { |id| [id.to_s, res[id][:rn].to_s] })

  out << "# five functions over ONE named window — one shared partition/sort group"
  q(out, "IIIIII", "SELECT id, rank() OVER w, dense_rank() OVER w, sum(v) OVER w, count(*) OVER w, lag(v) OVER w FROM t WINDOW w AS (#{w}) ORDER BY id",
    cols.call(:rk, :dr, :s, :c, :lag))
  out << "# the same definition repeated inline — MUST match"
  q(out, "IIIIII", "SELECT id, rank() OVER (#{w}), dense_rank() OVER (#{w}), sum(v) OVER (#{w}), count(*) OVER (#{w}), lag(v) OVER (#{w}) FROM t ORDER BY id",
    cols.call(:rk, :dr, :s, :c, :lag))
  out << "# reached by extending a named base (OVER (wp ORDER BY v)) and by a chained entry — MUST match"
  q(out, "IIIIII", "SELECT id, rank() OVER (wp ORDER BY v), dense_rank() OVER w2, sum(v) OVER (wp ORDER BY v), count(*) OVER w2, lag(v) OVER (wp ORDER BY v) FROM t WINDOW wp AS (PARTITION BY g), w2 AS (wp ORDER BY v) ORDER BY id",
    cols.call(:rk, :dr, :s, :c, :lag))
  out << "# each function ALONE (an unshared single-spec group) — MUST match its column"
  %i[rk dr s c lag].zip(["rank()", "dense_rank()", "sum(v)", "count(*)", "lag(v)"]).each do |k, f|
    q(out, "II", "SELECT id, #{f} OVER w FROM t WINDOW w AS (#{w}) ORDER BY id", cols.call(k))
  end
  out << "# shared functions interleaved with a different window — each result lands in its own column"
  q(out, "IIIII", "SELECT id, rank() OVER w, row_number() OVER (ORDER BY id DESC), sum(v) OVER w, lag(v) OVER w FROM t WINDOW w AS (#{w}) ORDER BY id",
    cols.call(:rk, :rnd, :s, :lag))

  out.join("\n") + "\n"
end

# --- scenario: predicate algebra (commutativity / De Morgan / double-negation / IN / BETWEEN) ----
# Algebraic-equivalence oracle (like TLP, NOT an optimization pair): one predicate written several
# logically-equivalent ways must return identical rows under 3VL. Commutativity and De Morgan are
# Kleene-valid (NOT is involutive, the distributive laws hold over UNKNOWN); `x IN (c1,c2,c3)` is
# PG-defined as the OR-chain `x=c1 OR x=c2 OR x=c3`; `x BETWEEN lo AND hi` as `x>=lo AND x<=hi`.
# Each spelling is a DIFFERENT parse/eval path (a `BinaryOp`-of-`BinaryOp` tree vs an `In`/`Between`
# node) that must agree — catching a desugaring or connective-precedence bug ALL cores might share.
# Expected rows known by construction (the same Kleene rules jed must implement); no oracle.
def gen_predicate(seed)
  rng = Random.new(seed)
  # a/b each ~25% NULL over small domains so each predicate yields a TRUE/FALSE/UNKNOWN mix; id is
  # the PK (never NULL), so the nullable a/b are what reach the UNKNOWN arm of 3VL.
  dom_a = [-5, 0, 5, 10, 15]
  dom_b = [0, 5, 10, 20]
  rows = (1..12).map do |id|
    a = rng.rand < 0.25 ? nil : dom_a.sample(random: rng)
    b = rng.rand < 0.25 ? nil : dom_b.sample(random: rng)
    [id, a, b]
  end
  k = [0, 5, 10].sample(random: rng)
  m = [0, 5].sample(random: rng)
  blo, bhi = dom_a.sample(2, random: rng).sort
  c1, c2, c3 = dom_a.sample(3, random: rng)
  whole = rows.sort_by(&:first)
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  flat = ->(rs) { rs.flat_map { |id, a, b| [id.to_s, lit.call(a), lit.call(b)] } }

  out = header(seed, PREDICATE_REQ,
               "predicate algebra (commutativity / De Morgan / double-negation / IN / BETWEEN)", note: ALGEBRA_NOTE)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{lit.call(a)}, #{lit.call(b)})" }.join(', ')}")

  # One group = one 3VL evaluator (the by-construction TRUE set) + N equivalent SQL spellings, all
  # emitted with the SAME expected rows (the rows where the predicate is TRUE, ordered by the pk).
  group = lambda do |title, ev, forms|
    exp = flat.call(whole.select { |_id, a, b| ev.call(a, b) == true })
    out << "# #{title} — every form selects exactly the rows where p is TRUE (3VL)"
    forms.each do |label, sql|
      out << "# #{label}"
      q(out, "III", "SELECT id, a, b FROM t WHERE #{sql} ORDER BY id", exp)
    end
  end

  group.call("AND  (a < #{k}) AND (b > #{m})",
             ->(a, b) { tlp_and(tlp_lt(a, k), tlp_gt(b, m)) },
             [["p AND q", "a < #{k} AND b > #{m}"],
              ["q AND p (commute)", "b > #{m} AND a < #{k}"],
              ["NOT(NOT p OR NOT q) (De Morgan)", "NOT (NOT (a < #{k}) OR NOT (b > #{m}))"]])
  group.call("OR  (a < #{k}) OR (b > #{m})",
             ->(a, b) { tlp_or(tlp_lt(a, k), tlp_gt(b, m)) },
             [["p OR q", "a < #{k} OR b > #{m}"],
              ["q OR p (commute)", "b > #{m} OR a < #{k}"],
              ["NOT(NOT p AND NOT q) (De Morgan)", "NOT (NOT (a < #{k}) AND NOT (b > #{m}))"]])
  group.call("double negation  a = b",
             ->(a, b) { tlp_eq(a, b) },
             [["p", "a = b"], ["NOT(NOT p)", "NOT (NOT (a = b))"]])
  group.call("IN  a IN (#{c1}, #{c2}, #{c3})",
             ->(a, _b) { a.nil? ? nil : [c1, c2, c3].include?(a) },
             [["a IN (list)", "a IN (#{c1}, #{c2}, #{c3})"],
              ["OR chain", "a = #{c1} OR a = #{c2} OR a = #{c3}"]])
  group.call("BETWEEN  a BETWEEN #{blo} AND #{bhi}",
             ->(a, _b) { tlp_and(tlp_ge(a, blo), tlp_le(a, bhi)) },
             [["a BETWEEN lo AND hi", "a BETWEEN #{blo} AND #{bhi}"],
              ["a >= lo AND a <= hi", "a >= #{blo} AND a <= #{bhi}"]])

  out.join("\n") + "\n"
end

# --- scenario: Kleene connective <-> set operation (OR=UNION, AND=INTERSECT, idempotence) ---------
# An independent oracle linking the boolean-connective path to the SET-OPERATION path: over a unique
# key, `WHERE p OR q` == `(WHERE p) UNION (WHERE q)` and `WHERE p AND q` == `(WHERE p) INTERSECT
# (WHERE q)`. This holds in 3VL exactly because Kleene OR is TRUE iff some operand is TRUE and Kleene
# AND is TRUE iff both are (so the UNKNOWN rows fall out of both sides identically), and because id is
# unique so the set-op dedup cannot change a per-row OR/AND result. It exercises the UNION/INTERSECT
# hashing+dedup machinery — a separate code path from `WHERE` filtering — against the same logic, so a
# dedup bug ALL cores share surfaces here. Idempotence (p UNION p == p, p INTERSECT p == p) and a
# DISTINCT collapse round out the dedup coverage. Expected rows known by construction; no oracle.
def gen_setop_logic(seed)
  rng = Random.new(seed)
  dom_a = [-5, 0, 5, 10, 15]
  dom_b = [0, 5, 10, 20]
  rows = (1..12).map do |id|
    a = rng.rand < 0.25 ? nil : dom_a.sample(random: rng)
    b = rng.rand < 0.25 ? nil : dom_b.sample(random: rng)
    [id, a, b]
  end
  k = [0, 5, 10].sample(random: rng)
  m = [0, 5].sample(random: rng)
  psql = "a < #{k}"
  qsql = "b > #{m}"
  # The by-construction TRUE id-sets of p and q (a NULL operand => UNKNOWN => not TRUE => excluded).
  set_p = rows.select { |_id, a, _b| tlp_lt(a, k) == true }.map(&:first).sort
  set_q = rows.select { |_id, _a, b| tlp_gt(b, m) == true }.map(&:first).sort
  or_ids = (set_p | set_q).sort
  and_ids = (set_p & set_q).sort
  ids = ->(list) { list.map(&:to_s) }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }

  out = header(seed, SETOP_LOGIC_REQ,
               "Kleene connective <-> set operation (OR=UNION, AND=INTERSECT, idempotence)", note: SETOP_NOTE)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, a, b| "(#{id}, #{lit.call(a)}, #{lit.call(b)})" }.join(', ')}")

  out << "# p = (#{psql}), q = (#{qsql}); id is unique, so OR<->UNION and AND<->INTERSECT agree per row"
  out << "# OR == UNION : WHERE p OR q"
  q(out, "I", "SELECT id FROM t WHERE #{psql} OR #{qsql} ORDER BY id", ids.call(or_ids))
  out << "# (WHERE p) UNION (WHERE q) — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{psql} UNION SELECT id FROM t WHERE #{qsql} ORDER BY id", ids.call(or_ids))
  out << "# AND == INTERSECT : WHERE p AND q"
  q(out, "I", "SELECT id FROM t WHERE #{psql} AND #{qsql} ORDER BY id", ids.call(and_ids))
  out << "# (WHERE p) INTERSECT (WHERE q) — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{psql} INTERSECT SELECT id FROM t WHERE #{qsql} ORDER BY id", ids.call(and_ids))
  out << "# UNION idempotence : (WHERE p) UNION (WHERE p) == WHERE p"
  q(out, "I", "SELECT id FROM t WHERE #{psql} UNION SELECT id FROM t WHERE #{psql} ORDER BY id", ids.call(set_p))
  out << "# INTERSECT idempotence : (WHERE p) INTERSECT (WHERE p) == WHERE p"
  q(out, "I", "SELECT id FROM t WHERE #{psql} INTERSECT SELECT id FROM t WHERE #{psql} ORDER BY id", ids.call(set_p))

  # The same equivalences as INSERT sources (grammar.md §24): a set-op source stores exactly the rows
  # the connective-filtered source stores.
  out << "# INSERT sources : (WHERE p) UNION (WHERE q) stores the rows WHERE p OR q stores"
  stmt(out, "CREATE TABLE ins_or (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE ins_union (id i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO ins_or SELECT id FROM t WHERE #{psql} OR #{qsql}")
  stmt(out, "INSERT INTO ins_union SELECT id FROM t WHERE #{psql} UNION SELECT id FROM t WHERE #{qsql}")
  q(out, "I", "SELECT id FROM ins_or ORDER BY id", ids.call(or_ids))
  q(out, "I", "SELECT id FROM ins_union ORDER BY id", ids.call(or_ids))
  out << "# INSERT sources : (WHERE p) INTERSECT (WHERE q) stores the rows WHERE p AND q stores"
  stmt(out, "CREATE TABLE ins_and (id i32 PRIMARY KEY)")
  stmt(out, "CREATE TABLE ins_intersect (id i32 PRIMARY KEY)")
  stmt(out, "INSERT INTO ins_and SELECT id FROM t WHERE #{psql} AND #{qsql}")
  stmt(out, "INSERT INTO ins_intersect SELECT id FROM t WHERE #{psql} INTERSECT SELECT id FROM t WHERE #{qsql}")
  q(out, "I", "SELECT id FROM ins_and ORDER BY id", ids.call(and_ids))
  q(out, "I", "SELECT id FROM ins_intersect ORDER BY id", ids.call(and_ids))

  # q's TRUE id-set as a VALUES operand (grammar.md §25), led by the sentinel 0 (never an id, so a
  # VALUES list is never empty); ORDER BY … OFFSET 1 drops the sentinel where it survives.
  vq = "VALUES #{([0] + set_q).map { |id| "(#{id})" }.join(', ')}"
  out << "# VALUES operands : (WHERE p) UNION / INTERSECT q's id-set, and q's id-set EXCEPT (WHERE p)"
  q(out, "I", "SELECT id FROM t WHERE #{psql} UNION #{vq} ORDER BY id OFFSET 1", ids.call(or_ids))
  q(out, "I", "SELECT id FROM t WHERE #{psql} INTERSECT #{vq} ORDER BY id", ids.call(and_ids))
  q(out, "I", "#{vq} EXCEPT SELECT id FROM t WHERE #{psql} ORDER BY column1 OFFSET 1",
    ids.call((set_q - set_p).sort))

  # DISTINCT no-op on the unique key (must not drop or alter rows), then a real dedup: DISTINCT over
  # the NON-unique nullable column a — NULL is a single group and ORDER BY a sorts it LAST (PG model).
  out << "# DISTINCT no-op on a unique key : SELECT DISTINCT id == SELECT id"
  q(out, "I", "SELECT id FROM t WHERE #{psql} ORDER BY id", ids.call(set_p))
  q(out, "I", "SELECT DISTINCT id FROM t WHERE #{psql} ORDER BY id", ids.call(set_p))
  distinct_a = rows.map { |_id, a, _b| a }.uniq
  ordered_a = distinct_a.compact.sort + (distinct_a.include?(nil) ? [nil] : [])
  out << "# DISTINCT collapse on a non-unique nullable column (NULL is one group, sorts last)"
  q(out, "I", "SELECT DISTINCT a FROM t ORDER BY a", ordered_a.map { |x| lit.call(x) })

  out.join("\n") + "\n"
end

# --- scenario: join commutativity + cross-filter equivalence -------------------------------------
# An independent oracle for join semantics (NOT an optimization pair): an INNER JOIN commutes
# (`a JOIN b ON a.k=b.k` == `b JOIN a ON a.k=b.k`) and equals the CROSS JOIN filtered by the same
# equality (`a CROSS JOIN b WHERE a.k=b.k`). All four spellings project the same (a.id, b.id) pairs
# but drive different execution shapes (the join operator, with operands swapped, vs a Cartesian
# product + a residual filter). A bug ALL cores share — a join that drops or duplicates a match, or a
# cross-product/filter mismatch — surfaces here. Expected pairs known by construction; no oracle.
def gen_join_comm(seed)
  rng = Random.new(seed)
  # a.k and b.k share the domain 1..5 so matches exist; both pks are unique => (a.id, b.id) unique.
  a = (1..20).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..5)] }
  b = (101..120).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..5)] }
  inner = a.flat_map { |aid, ak| b.select { |_, bk| bk == ak }.map { |bid, _| [aid, bid] } }
  exp = inner.sort_by { |aid, bid| [aid, bid] }.flat_map { |aid, bid| [aid.to_s, bid.to_s] }

  out = header(seed, JOIN_COMM_REQ, "join commutativity + cross-filter equivalence", note: JOIN_COMM_NOTE)
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |id, k| "(#{id}, #{k})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |id, k| "(#{id}, #{k})" }.join(', ')}")

  out << "# INNER JOIN, a then b"
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k ORDER BY a.id, b.id", exp)
  out << "# INNER JOIN, b then a (commute) — MUST match"
  q(out, "II", "SELECT a.id, b.id FROM b JOIN a ON a.k = b.k ORDER BY a.id, b.id", exp)
  out << "# CROSS JOIN + WHERE equality edge — MUST match"
  q(out, "II", "SELECT a.id, b.id FROM a CROSS JOIN b WHERE a.k = b.k ORDER BY a.id, b.id", exp)
  out << "# CROSS JOIN, b then a + WHERE — MUST match"
  q(out, "II", "SELECT a.id, b.id FROM b CROSS JOIN a WHERE a.k = b.k ORDER BY a.id, b.id", exp)

  out.join("\n") + "\n"
end

# --- scenario: LATERAL inside a parenthesized join -------------------------------------------------
# An independent oracle for the lateral fence (grammar.md §15): `a JOIN (b JOIN LATERAL (… a …) l ON
# true) ON p` re-evaluates the group per a row. The flat chain `a JOIN b ON p JOIN LATERAL (… a …) l
# ON true` and the lateral-free `a JOIN b ON p AND f` (f = the body's WHERE) produce the same rows
# through different shapes; the LEFT form NULL-extends an a row the whole group cannot extend, which
# equals `a LEFT JOIN b ON p AND f`. Expected rows by construction; no oracle.
def gen_paren_lateral(seed)
  rng = Random.new(seed)
  maybe = ->(range) { rng.rand(5).zero? ? nil : rng.rand(range) }
  a = (1..12).to_a.sample(6, random: rng).sort.map { |id| [id, maybe.call(1..6), maybe.call(-9..9), rng.rand(0..3)] }
  b = (1..12).to_a.sample(6, random: rng).sort.map { |id| [id, maybe.call(1..6), maybe.call(-9..9)] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  sum = ->(x, y) { x.nil? || y.nil? ? nil : x + y }
  # The ON (a.id < b.id) and the lateral body's WHERE (b.k > a.k, UNKNOWN on NULL — no lateral row).
  pairs = a.flat_map do |aid, ak, av, _|
    b.select { |bid, bk, _| aid < bid && !ak.nil? && !bk.nil? && bk > ak }.map { |bid, _, bv| [aid, bid, sum.call(av, bv)] }
  end
  inner = pairs.flat_map { |aid, bid, s| [aid.to_s, bid.to_s, lit.call(s)] }
  left = a.flat_map do |aid, _, _, _|
    hits = pairs.select { |pid, _, _| pid == aid }
    hits.empty? ? [aid.to_s, "NULL", "NULL"] : hits.flat_map { |_, bid, s| [aid.to_s, bid.to_s, lit.call(s)] }
  end
  srf = a.flat_map do |aid, _, _, n|
    b.select { |bid, _, _| aid < bid }.flat_map { |bid, _, _| (n..2).map { |g| [aid.to_s, bid.to_s, g.to_s] } }
  end

  out = header(seed, PAREN_LATERAL_REQ, "LATERAL inside a parenthesized join", note: PAREN_LATERAL_NOTE)
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, v i32, n i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |r| "(#{r.map(&lit).join(', ')})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |r| "(#{r.map(&lit).join(', ')})" }.join(', ')}")

  body = "(SELECT a.v + b.v AS s WHERE b.k > a.k) l"
  order = "ORDER BY a.id, b.id"
  out << "# the group's LATERAL item reaches a, to the group's left"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a JOIN (b JOIN LATERAL #{body} ON true) ON a.id < b.id #{order}", inner)
  out << "# the flat chain, LATERAL after both relations — MUST match"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a JOIN b ON a.id < b.id JOIN LATERAL #{body} ON true #{order}", inner)
  out << "# the lateral filter folded into the ON — MUST match"
  q(out, "III", "SELECT a.id, b.id, a.v + b.v FROM a JOIN b ON a.id < b.id AND b.k > a.k #{order}", inner)
  out << "# an aliased group: its LATERAL item still reaches a — MUST match"
  q(out, "III", "SELECT a.id, g.id, g.s FROM a JOIN (b JOIN LATERAL #{body} ON true) AS g ON a.id < g.id " \
                "ORDER BY a.id, g.id", inner)
  out << "# LEFT JOIN to the group NULL-extends an a row the whole group cannot extend"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a LEFT JOIN (b JOIN LATERAL #{body} ON true) ON a.id < b.id #{order}", left)
  out << "# the LEFT JOIN with the lateral filter folded into the ON — MUST match"
  q(out, "III", "SELECT a.id, b.id, a.v + b.v FROM a LEFT JOIN b ON a.id < b.id AND b.k > a.k #{order}", left)
  out << "# a table function inside the group reaches a"
  q(out, "III", "SELECT a.id, b.id, g FROM a JOIN (b CROSS JOIN generate_series(a.n, 2) AS g) ON a.id < b.id " \
                "#{order}, g", srf)
  out << "# the flat chain with the table function after both relations — MUST match"
  q(out, "III", "SELECT a.id, b.id, g FROM a JOIN b ON a.id < b.id CROSS JOIN generate_series(a.n, 2) AS g " \
                "#{order}, g", srf)

  out.join("\n") + "\n"
end

# --- scenario: RIGHT/FULL join to a LATERAL item correlated outside the join ------------------
def gen_right_lateral(seed)
  rng = Random.new(seed)
  maybe = ->(range) { rng.rand(5).zero? ? nil : rng.rand(range) }
  a = (1..12).to_a.sample(5, random: rng).sort.map { |id| [id, maybe.call(0..4), maybe.call(1..5)] }
  b = (1..12).to_a.sample(5, random: rng).sort.map { |id| [id, maybe.call(1..5)] }
  floor = rng.rand(0..2)
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.first(2).flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  # The lateral item l yields one row s = a.v when a.k > floor (UNKNOWN on NULL — no row), and the
  # join's ON is b.k = l.s.
  l_of = ->(ak, av) { !ak.nil? && ak > floor ? [av] : [] }
  matches = ->(s) { s.nil? ? [] : b.select { |_, bk| bk == s } }
  right = a.flat_map do |aid, ak, av|
    l_of.call(ak, av).flat_map do |s|
      (m = matches.call(s)).empty? ? [[aid, nil, s]] : m.map { |bid, _| [aid, bid, s] }
    end
  end
  full = a.flat_map do |aid, ak, av|
    ls = l_of.call(ak, av)
    hit = ls.flat_map { |s| matches.call(s).map(&:first) }
    right.select { |r| r[0] == aid } + b.reject { |bid, _| hit.include?(bid) }.map { |bid, _| [aid, bid, nil] }
  end
  counts = a.map { |aid, _, _| [aid, right.count { |r| r[0] == aid }] }

  out = header(seed, RIGHT_LATERAL_REQ, "RIGHT/FULL join to a LATERAL item correlated outside the join",
               note: RIGHT_LATERAL_NOTE)
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |r| "(#{r.map(&lit).join(', ')})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |r| "(#{r.map(&lit).join(', ')})" }.join(', ')}")

  body = "(SELECT a.v AS s WHERE a.k > #{floor}) l"
  order = "ORDER BY a.id, b.id"
  out << "# the RIGHT JOIN's LATERAL item reaches a, an earlier comma item"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a, b RIGHT JOIN LATERAL #{body} ON b.k = l.s #{order}", flat.call(right))
  out << "# the comma item parenthesized — MUST match"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a JOIN (b RIGHT JOIN LATERAL #{body} ON b.k = l.s) ON true #{order}",
    flat.call(right))
  out << "# the swapped LEFT JOIN — MUST match"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a CROSS JOIN LATERAL #{body} LEFT JOIN b ON b.k = l.s #{order}",
    flat.call(right))
  out << "# the join inside a LATERAL derived table — MUST match"
  q(out, "III", "SELECT a.id, g.id, g.s FROM a CROSS JOIN LATERAL (SELECT b.id, l.s FROM b RIGHT JOIN LATERAL " \
                "#{body} ON b.k = l.s) g ORDER BY a.id, g.id", flat.call(right))
  out << "# FULL JOIN: every b row is kept once per a row"
  q(out, "III", "SELECT a.id, b.id, l.s FROM a, b FULL JOIN LATERAL #{body} ON b.k = l.s #{order}", flat.call(full))
  out << "# the FULL JOIN inside a LATERAL derived table — MUST match"
  q(out, "III", "SELECT a.id, g.id, g.s FROM a CROSS JOIN LATERAL (SELECT b.id, l.s FROM b FULL JOIN " \
                "(SELECT a.v AS s WHERE a.k > #{floor}) l ON b.k = l.s) g ORDER BY a.id, g.id", flat.call(full))
  exp = counts.flat_map { |aid, n| [aid.to_s, n.to_s] }
  out << "# a correlated subquery: the LATERAL item references only the enclosing query"
  q(out, "II", "SELECT a.id, (SELECT count(*) FROM b RIGHT JOIN LATERAL #{body} ON b.k = l.s) FROM a ORDER BY a.id", exp)
  out << "# the swapped LEFT JOIN in the subquery — MUST match"
  q(out, "II", "SELECT a.id, (SELECT count(*) FROM #{body} LEFT JOIN b ON b.k = l.s) FROM a ORDER BY a.id", exp)

  out.join("\n") + "\n"
end

# --- scenario: WHERE pushdown through joins ---------------------------------------------------
# One single-relation predicate template: [sql over column expression c, 3VL evaluator]. The
# evaluator returns true / false / nil (UNKNOWN) for a value x (nil = SQL NULL).
WHERE_PUSHDOWN_TEMPLATES = [
  lambda { |c, r| k = r.rand(-3..12); ["#{c} > #{k}", ->(x) { x.nil? ? nil : x > k }] },
  lambda { |c, r| k = r.rand(-3..12); ["#{c} <= #{k}", ->(x) { x.nil? ? nil : x <= k }] },
  lambda { |c, _| ["#{c} IS NULL", lambda(&:nil?)] },
  lambda { |c, _| ["#{c} IS NOT NULL", ->(x) { !x.nil? }] },
  lambda { |c, r| k = r.rand(0..10); ["(#{c} = #{k} OR #{c} IS NULL)", ->(x) { x.nil? || x == k }] },
  lambda { |c, r| k = r.rand(0..10); ["NOT (#{c} = #{k})", ->(x) { x.nil? ? nil : x != k }] },
  lambda { |c, r| k = r.rand(0..10); ["#{c} IS DISTINCT FROM #{k}", ->(x) { x.nil? || x != k }] },
  lambda { |c, r| k = r.rand(0..10); ["#{c} IS NOT DISTINCT FROM #{k}", ->(x) { x == k }] },
  lambda do |c, r|
    lo = r.rand(0..6)
    hi = lo + r.rand(0..5)
    ["#{c} BETWEEN #{lo} AND #{hi}", ->(x) { x.nil? ? nil : x.between?(lo, hi) }]
  end,
  lambda do |c, r|
    k1 = r.rand(0..10)
    k2 = r.rand(0..10)
    ["#{c} IN (#{k1}, #{k2})", ->(x) { x.nil? ? nil : [k1, k2].include?(x) }]
  end,
].freeze

def gen_where_pushdown(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  a = (1..20).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  b = (101..120).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(2..6), val.call] }
  c = (201..220).to_a.sample(4, random: rng).sort.map { |id| [id, rng.rand(1..6)] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  # NULLs sort last (CLAUDE.md §8): order key per nullable id.
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = lambda do |col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0")]
  end

  out = header(seed, WHERE_PUSHDOWN_REQ, "WHERE pushdown through joins (pushed vs residual conjuncts)")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32, w i32)")
  stmt(out, "CREATE TABLE c (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |id, k, w| "(#{id}, #{k}, #{lit.call(w)})" }.join(', ')}")
  stmt(out, "INSERT INTO c VALUES #{c.map { |id, k| "(#{id}, #{k})" }.join(', ')}")

  # Logical join rows as [a_row_or_nil, b_row_or_nil] for each join kind.
  matched = a.flat_map { |ar| b.select { |br| br[1] == ar[1] }.map { |br| [ar, br] } }
  left = a.flat_map { |ar| (m = b.select { |br| br[1] == ar[1] }).empty? ? [[ar, nil]] : m.map { |br| [ar, br] } }
  right_only = b.reject { |br| a.any? { |ar| ar[1] == br[1] } }.map { |br| [nil, br] }
  left_only = a.reject { |ar| b.any? { |br| br[1] == ar[1] } }.map { |ar| [ar, nil] }
  shapes = [
    ["INNER", "JOIN", matched],
    ["LEFT", "LEFT JOIN", left],
    ["RIGHT", "RIGHT JOIN", matched + right_only],
    ["FULL", "FULL JOIN", matched + left_only + right_only],
  ]
  shapes.each do |title, join, rows|
    pa_sql, pa, pa_scan = pick.call("a.v")
    pb_sql, pb, pb_scan = pick.call("b.w")
    exp = rows.select { |ar, br| pa.call(ar&.at(2)) == true && pb.call(br&.at(2)) == true }
              .map { |ar, br| [ar&.first, br&.first] }
    sql = ->(pred) { "SELECT a.id, b.id FROM a #{join} b ON a.k = b.k WHERE #{pred} ORDER BY a.id, b.id" }
    out << "# #{title}: a single-relation conjunct per side (pushed only where the side is preserved)"
    q(out, "II", sql.call("#{pa_sql} AND #{pb_sql}"), flat.call(exp))
    out << "# the same conjuncts over `+ 0` are never pushed — MUST match"
    q(out, "II", sql.call("#{pa_scan} AND #{pb_scan}"), flat.call(exp))
  end

  # A residual cross-relation conjunct beside pushed single-relation ones.
  pa_sql, pa, pa_scan = pick.call("a.v")
  exp = matched.select { |ar, br| pa.call(ar[2]) == true && !ar[2].nil? && !br[2].nil? && ar[2] <= br[2] }
               .map { |ar, br| [ar.first, br.first] }
  out << "# INNER with a pushed conjunct and a residual cross-relation conjunct"
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k WHERE #{pa_sql} AND a.v <= b.w ORDER BY a.id, b.id",
    flat.call(exp))
  out << "# unpushed spelling — MUST match"
  q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k WHERE #{pa_scan} AND a.v + 0 <= b.w ORDER BY a.id, b.id",
    flat.call(exp))

  # Three relations, each with its own conjunct.
  pa_sql, pa, pa_scan = pick.call("a.v")
  pb_sql, pb, pb_scan = pick.call("b.w")
  pc_sql, pc, pc_scan = pick.call("c.k")
  exp = matched.flat_map { |ar, br| c.select { |cr| cr[1] == br[1] }.map { |cr| [ar, br, cr] } }
               .select { |ar, br, cr| pa.call(ar[2]) == true && pb.call(br[2]) == true && pc.call(cr[1]) == true }
               .map { |ar, br, cr| [ar.first, br.first, cr.first] }
  three = lambda do |pred|
    "SELECT a.id, b.id, c.id FROM a JOIN b ON a.k = b.k JOIN c ON b.k = c.k WHERE #{pred} ORDER BY a.id, b.id, c.id"
  end
  out << "# three relations, one conjunct each"
  q(out, "III", three.call("#{pa_sql} AND #{pb_sql} AND #{pc_sql}"), flat.call(exp))
  out << "# unpushed spelling — MUST match"
  q(out, "III", three.call("#{pa_scan} AND #{pb_scan} AND #{pc_scan}"), flat.call(exp))

  out.join("\n") + "\n"
end

# A wide spread keeps the first leaves dense. The last rows have a narrow range
# and include NULLs, exercising fallback within the same scan.
def seed_leaf_integers(seed, description, extra = [])
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates types.i32 expr.arithmetic]
  out = header(seed, req + extra, description)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  values = Array.new(rng.rand(1600..2000)) { rng.rand(-900_000_000..900_000_000) }
  values.concat(Array.new(1100) { rng.rand(5).zero? ? nil : rng.rand(-30..30) })
  values[-1] = seed.even? ? 1_000_000_000 : -1_000_000_000
  insert_leaf_integers(out, values)
  [out, values.compact, values.length]
end

def insert_leaf_integers(out, values)
  values.each_index.each_slice(400) do |ids|
    rows = ids.map { |i| "(#{i}, #{values[i] || 'NULL'})" }
    stmt(out, "INSERT INTO t VALUES #{rows.join(', ')}")
  end
end

def gen_leaf_offset(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates types.i32 expr.arithmetic query.comparison_order query.where_eq
           resource.cost_limit null.three_valued]
  out = header(seed, req, "base plus offsets with exceptions")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  values = [0, 125, 30_000].flat_map do |radius|
    run = Array.new(3000) { rng.rand(-radius..radius) }
    run[rng.rand(100..1000)] = -2_000_000_000
    run[rng.rand(2000..2900)] = 2_000_000_000
    run
  end
  insert_leaf_integers(out, values)
  k = rng.rand(-100..100)
  matches = values.select { |v| v >= k }
  ["v", "(v + 0)"].each do |arg|
    q(out, "II", "SELECT min(#{arg}), max(#{arg}) FROM t", values.minmax.map(&:to_s))
    q(out, "II", "SELECT count(#{arg}), sum(#{arg}) FROM t", [values.length.to_s, values.sum.to_s])
    q(out, "II", "SELECT count(*), sum(v) FROM t WHERE #{arg} >= #{k}", [matches.length.to_s, matches.sum.to_s])
  end
  # Compare the offset predicate with an arithmetic operand. Exercise
  # both ends, constants outside the domain, and an empty reduction.
  ["<", "<=", "=", "<>", ">=", ">"].each_with_index do |op, i|
    bound = [-2_000_000_001, -30_000, k, 0, 30_000, 2_000_000_001][(seed + i) % 6]
    cmp = {"=" => :==, "<>" => :!=}.fetch(op, op.to_sym)
    selected = values.select { |v| v.public_send(cmp, bound) }
    answer = [selected.size.to_s, selected.empty? ? "NULL" : selected.sum.to_s]
    ["v", "(v + 0)"].each do |arg|
      out << "# max_cost: 500000"
      q(out, "II", "SELECT count(*), sum(v) FROM t WHERE #{arg} #{op} #{bound}", answer)
    end
  end
  out.join("\n") + "\n"
end

def gen_leaf_nullable(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates types.i32 expr.arithmetic query.comparison_order query.is_null]
  out = header(seed, req, "nullable integer folds")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  # Mix plain, compressed, constant and all-NULL stretches in a single scan.
  values = [800_000_000, 120, 30_000, 0].flat_map do |radius|
    density = [1, 10, 50, 90].sample(random: rng)
    run = Array.new(1800) { rng.rand(100) < density ? nil : rng.rand(-radius..radius) }
    run[255, 3] = [nil, 1_500_000_000, nil]
    run
  end
  values.concat(Array.new(530))
  insert_leaf_integers(out, values)
  present = values.compact
  matches = present.select { |v| v >= 0 }
  ["v", "(v + 0)"].each do |arg|
    q(out, "II", "SELECT min(#{arg}), max(#{arg}) FROM t", present.minmax.map(&:to_s))
    q(out, "III", "SELECT count(*), count(#{arg}), sum(#{arg}) FROM t",
      [values.length.to_s, present.length.to_s, present.sum.to_s])
    q(out, "IIIII", "SELECT count(*), count(#{arg}), sum(#{arg}), min(#{arg}), max(#{arg}) FROM t",
      [values.length, present.length, present.sum, *present.minmax].map(&:to_s))
    q(out, "II", "SELECT count(*), sum(v) FROM t WHERE #{arg} >= 0", [matches.length.to_s, matches.sum.to_s])
  end
  # Removing NULL rows explicitly must preserve the unfiltered extrema.
  q(out, "II", "SELECT min(v), max(v) FROM t WHERE v IS NOT NULL", present.minmax.map(&:to_s))
  # A full-width comparison keeps every present int32, so its row count
  # equals the unfiltered column count. Both sums skip the same NULLs.
  expected = [present.length.to_s, present.sum.to_s]
  q(out, "II", "SELECT count(*), sum(v) FROM t WHERE v <= 2147483647", expected)
  q(out, "II", "SELECT count(v), sum(v) FROM t", expected)
  out.join("\n") + "\n"
end

def gen_leaf_cross(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates types.i32 expr.arithmetic expr.case query.where_eq query.comparison_order
           query.logical_connectives query.is_null expr.parens null.three_valued]
  req.concat(%w[resource.cost_metering resource.cost_limit query.aggregate_filter])
  out = header(seed, req | ROW_FOLD_REQ, "cross-column count, sum and extrema")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  # Vary widths independently. Include matching rows with no aggregate
  # value, and place exceptions in different rows of the narrow regions.
  wide = 900_000_000
  regions = [[wide, wide, false], [120, 30_000, true], [30_000, 0, true], [0, wide, true], [100, 120, false]]
  rows = regions.flat_map do |key, val, nullable|
    run = Array.new(1800) do
      k = rng.rand(-key..key)
      v = rng.rand(-val..val)
      if nullable
        k = nil if rng.rand(7).zero?
        v = nil if rng.rand(4).zero?
      end
      [k, v]
    end
    run[255, 3] = [[2_000_000_000, nil], [1, -2_000_000_000], [nil, 1_000_000_000]] unless key == wide
    run
  end
  # Sparse bitmap gathers must carry the original row offsets into v,
  # including partial bytes on either side of a batch.
  rows.concat(Array.new(1801) do |i|
    [i % 11 == 0 ? rng.rand(-30_000..30_000) : nil, i - 900]
  end)
  rows.each_index.each_slice(300) do |ids|
    tuples = ids.map { |i| "(#{i}, #{rows[i][0] || 'NULL'}, #{rows[i][1] || 'NULL'})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  { "=" => :==, "<>" => :!=, "<" => :<, "<=" => :<=, ">" => :>, ">=" => :>= }.each do |sql, op|
    matches = rows.select { |k, _| k && k.public_send(op, 0) }
    values = matches.map(&:last).compact
    expected = [matches.length.to_s, values.length.to_s, values.empty? ? "NULL" : values.sum.to_s]
    extrema = values.minmax.map { |v| v.nil? ? "NULL" : v.to_s }
    keys = matches.map(&:first)
    key_stats = [keys.length, keys.empty? ? nil : keys.sum, *keys.minmax].map { |v| v.nil? ? "NULL" : v.to_s }
    ["k", "(k + 0)"].each do |expr|
      q(out, "III", "SELECT count(*), count(v), sum(v) FROM t WHERE #{expr} #{sql} 0", expected)
      q(out, "IIIII", "SELECT count(*), count(v), sum(v), min(v), max(v) FROM t WHERE #{expr} #{sql} 0",
        expected + extrema)
      # The predicate also produces values. An expression forces per-row
      # evaluation of the same comparison and both sets of aggregates.
      q(out, "IIIIIIIII", "SELECT count(*), count(v), sum(v), min(v), max(v), count(k), sum(k), min(k), max(k) FROM t WHERE #{expr} #{sql} 0",
        expected + extrema + key_stats)
    end
    # Nulling rejected values must give the same extrema as excluding the rows.
    q(out, "II", "SELECT min(v), max(v) FROM t WHERE k #{sql} 0", extrema)
    arg = "CASE WHEN k #{sql} 0 THEN v ELSE NULL END"
    q(out, "II", "SELECT min(#{arg}), max(#{arg}) FROM t", extrema)
  end
  # Share the predicate across two sets of extrema and totals. A FILTER
  # on the star count forces ordinary aggregation on the control side.
  # Include sparse selections and an empty interval at the signed maximum.
  [0, 899_000_000, 2_147_483_647].each do |cut|
    matches = rows.select { |key, _| key && key > cut }
    keys = matches.map(&:first)
    values = matches.map(&:last).compact
    sums = [keys, values].flat_map { |xs| [xs.empty? ? nil : xs.sum, *xs.minmax] }
    expected = [keys.size, *sums].map { |x| x.nil? ? "NULL" : x.to_s }
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 1000000"
      q(out, "IIIIIII", "SELECT count(*)#{filter},sum(k),min(k),max(k),sum(v),min(v),max(v) FROM t WHERE k > #{cut}", expected)
    end
  end
  # Move the predicate into each aggregate operand. WHERE rejects
  # UNKNOWN, and the corresponding CASE arm substitutes NULL.
  {
    "k >= 0 AND v < 0" => ->(k, v) { k && k >= 0 && v && v < 0 },
    "k < -40 OR k > 40" => ->(k, _) { k && k.abs > 40 },
    "(k IS NULL OR k >= 0) AND (v < 0 OR v IS NULL)" => ->(k, v) { (!k || k >= 0) && (!v || v < 0) },
    "k >= -40 AND k < 60 AND NOT (v >= 0 AND k < 0)" => ->(k, v) { k && k >= -40 && k < 60 && (k >= 0 || (v && v < 0)) },
    "(v <> 0 OR v IS NULL) AND (k = 1 OR k <= -72)" => ->(k, v) { v != 0 && k && (k == 1 || k <= -72) },
    "NOT (k >= 0 AND v <> 0)" => ->(k, v) { (k && k < 0) || v == 0 },
    "(v >= 0 AND k < 0) OR k = 0" => ->(k, v) { (v && v >= 0 && k && k < 0) || k == 0 }
  }.each do |pred, keep|
    matches = rows.select { |k, v| keep.call(k, v) }
    keys = matches.map(&:first).compact
    values = matches.map(&:last).compact
    expected = [matches.length, values.length, keys.empty? ? nil : keys.sum, *values.minmax]
      .map { |v| v.nil? ? "NULL" : v.to_s }
    q(out, "IIIII", "SELECT count(*), count(v), sum(k), min(v), max(v) FROM t WHERE #{pred}", expected)
    args = %w[1 v k v v].zip(%w[count count sum min max]).map do |col, agg|
      "#{agg}(CASE WHEN #{pred} THEN #{col} ELSE NULL END)"
    end
    q(out, "IIIII", "SELECT #{args.join(', ')} FROM t", expected)
  end
  # A threshold beyond the one-byte region can still split a two-byte
  # region or single out its exceptions. Compare with CASE on every row.
  bound = rng.rand(256..30_000)
  matches = rows.select { |k, _| k && k >= bound }
  expected = [matches.length.to_s, matches.map(&:last).compact.length.to_s]
  q(out, "II", "SELECT count(*), count(v) FROM t WHERE k >= #{bound}", expected)
  q(out, "II", "SELECT count(CASE WHEN k >= #{bound} THEN 1 ELSE NULL END), count(CASE WHEN k >= #{bound} THEN v ELSE NULL END) FROM t", expected)
  # Complementary sparse and dense selections over one-byte offsets.
  # CASE also checks that a rejected row cannot contribute to SUM.
  { "<" => :<, ">=" => :>= }.each do |sql, op|
    values = rows.filter_map { |k, v| v if k && k.public_send(op, -98) }
    expected = [values.empty? ? "NULL" : values.sum.to_s]
    q(out, "I", "SELECT sum(v) FROM t WHERE k #{sql} -98", expected)
    q(out, "I", "SELECT sum(CASE WHEN k #{sql} -98 THEN v ELSE NULL END) FROM t", expected)
  end
  out.join("\n") + "\n"
end

def gen_leaf_group(seed)
  packed_group_queries(seed, :small)
end

def gen_leaf_dense_group(seed)
  packed_group_queries(seed, :dense)
end

def gen_leaf_hash_group(seed)
  packed_group_queries(seed, :hash)
end

def packed_group_queries(seed, shape)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by expr.arithmetic
           query.comparison_order query.logical_connectives query.is_null types.i32]
  req.concat(%w[query.aggregate_filter resource.cost_limit resource.cost_metering])
  req.concat(%w[types.i64 types.decimal]) if shape == :small
  req.concat(%w[query.limit query.offset query.order_by_keys query.order_by_expr query.having]) if shape == :hash
  out = header(seed, req | ROW_FOLD_REQ, "packed grouping by column and expression")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32, w i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  # A small domain first, then new keys after several batch boundaries.
  # Vary the number of groups on both sides of the bitmap limit.
  variant = (seed - 1) % 5
  case shape
  when :small
    width = [1, 10_000, 100_000_000].sample(random: rng)
    domain = [3, 7, 15, 16, 24][variant]
  when :dense
    width = 1
    domain = [17, 64, 256, 513, 4096][variant]
  when :hash
    width = [4096, 65_536, 4096, 131_072, 1][variant]
    domain = [31, 257, 513, 1025, 4097][variant]
  end
  rows = Array.new(shape == :hash && width == 1 ? 5500 : 1800) do |i|
    k = rng.rand(9).zero? ? nil : (rng.rand(i < 800 ? 3 : domain) - 10) * width
    v = rng.rand(5).zero? ? nil : rng.rand(-120..120)
    w = rng.rand(7).zero? ? nil : rng.rand(-1_500_000_000..1_500_000_000)
    [i, k, v, w]
  end
  rows[255][2] = -2_000_000_000
  rows[256][2] = 2_000_000_000
  if shape == :hash && width == 1
    # Fill the direct index, then revisit a subset after promotion.
    domain.times { |i| rows[i][1] = i - 10 }
  elsif shape == :dense && seed.even?
    # A late alias must preserve the dense prefix and start its own group.
    rows[0][1] = -10
    rows[-1][1] = -10 + 4096
  end
  rows.each_slice(300) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  # Feed both operands back into the folds. A true left side of OR
  # skips the comparison on w, but its aggregate still needs the value.
  {
    "" => rows,
    " WHERE v >= 0 OR w IS NULL" => rows.select { |_, _, v, w| (v && v >= 0) || !w },
    " WHERE v >= 0 OR w < 0" => rows.select { |_, _, v, w| (v && v >= 0) || (w && w < 0) },
    " WHERE v >= 80 AND w < 0" => rows.select { |_, _, v, w| v && v >= 80 && w && w < 0 }
  }.each do |where, kept|
    groups = kept.group_by { |row| row[1] }
    exp = groups.keys.sort_by { |k| k || (1 << 31) }.flat_map do |k|
      vs = groups[k].map { |r| r[2] }.compact
      ws = groups[k].map(&:last).compact
      [k, groups[k].length, vs.length, vs.empty? ? nil : vs.sum, *vs.minmax, ws.empty? ? nil : ws.sum, ws.max].map(&str)
    end
    ["k", "k + 0"].each do |key|
      q(out, "IIIIIIII", "SELECT #{key}, count(*), count(v), sum(v), min(v), max(v), sum(w), max(w) FROM t#{where} GROUP BY #{key} ORDER BY #{key}", exp)
    end
    # A true aggregate filter takes the ordinary route. Count the key
    # itself to distinguish the NULL group from NULL value operands.
    counts = exp.each_slice(8).flat_map { |key, n, _, sum, lo, hi, *_| [key, n, key == "NULL" ? "0" : n, sum, lo, hi] }
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 1000000"
      q(out, "IIIIII", "SELECT k,count(*)#{filter},count(k),sum(v),min(v),max(v) FROM t#{where} GROUP BY k ORDER BY k", counts)
    end
    # The count and total share compact state until a late collision
    # or a new block of groups requires ordinary ordinal lookup.
    if shape == :dense && where.empty?
      totals = exp.each_slice(8).flat_map do |key, n, *|
        [key, n, key == "NULL" ? key : (key.to_i * n.to_i).to_s]
      end
      ["", ROW_FOLD_FILTER].each do |filter|
        out << "# max_cost: 1000000"
        q(out, "III", "SELECT k/1,count(*)#{filter},sum(k) FROM t GROUP BY k/1 ORDER BY k/1", totals)
      end
    end
    next unless shape == :hash

    # Compare a hidden SUM with the same rank computed by adding zero.
    ranked = exp.each_slice(8).sort_by do |k, _, _, sum, *|
      [sum == "NULL" ? 1 : 0, -sum.to_i, k == "NULL" ? (1 << 31) : k.to_i]
    end
    skip = seed % 13
    window = ranked.drop(skip).take(9).flat_map { |r| r.values_at(0, 1, 4, 5) }
    ["sum(v)", "sum(v) + 0"].each do |order|
      q(out, "IIII", "SELECT k,count(*),min(v),max(v) FROM t#{where} GROUP BY k ORDER BY #{order} DESC NULLS LAST,k LIMIT 9 OFFSET #{skip}", window)
    end

    # Adding zero preserves NULL and the group identity. A true aggregate
    # filter forces the ordinary fold for the same computed grouping key.
    survivors = exp.each_slice(8).select { |r| r[3].to_i.positive? && r[2].to_i > 1 }
    survivors.sort_by! { |r| [-(r[3].to_i + r[1].to_i), r[0] == "NULL" ? (1 << 31) : r[0].to_i] }
    window = survivors.drop(skip).take(9).flat_map { |r| r.values_at(0, 1, 3) }
    [["k", ""], ["k + 0", ""], ["k + 0", ROW_FOLD_FILTER]].each do |key, filter|
      q(out, "III", "SELECT #{key},count(*)#{filter},sum(v) FROM t#{where} GROUP BY #{key} HAVING sum(v)>0 AND count(v)>1 ORDER BY sum(v)+count(*) DESC,#{key} LIMIT 9 OFFSET #{skip}", window)
    end

    # A generous statement ceiling admits the packed attempt. Compare
    # the same ordered window with a FILTER that forces ordinary grouping.
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 10000000"
      q(out, "III", "SELECT k,count(*)#{filter},sum(v) FROM t#{where} GROUP BY k HAVING sum(v)>0 AND count(v)>1 ORDER BY sum(v)+count(*) DESC,k LIMIT 9 OFFSET #{skip}", window)
    end
  end
  wide_group_queries(out, rng, str) if shape == :small
  out.join("\n") + "\n"
end

# Force the scalar route with an aggregate FILTER. A maximum-width
# key and value must remain distinct from NULL, even at patched offsets.
def wide_group_queries(out, rng, str)
  stmt(out, "CREATE TABLE wide_groups (id i32 PRIMARY KEY, k i64, v i64)")
  top = (1 << 63) - 1
  rows = Array.new(1801) do |i|
    key = rng.rand(8).zero? ? nil : rng.rand(-3..3)
    [i, key, (rng.rand(-9999..9999) unless rng.rand(5).zero?)]
  end
  rows[254, 6] = [[254, top, nil], [255, nil, top], [256, top, top],
                  [257, -top - 1, -top - 1], [258, top, top], [259, 4096, nil]]
  rows.each_slice(300) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO wide_groups VALUES #{tuples.join(', ')}")
  end
  groups = rows.group_by { |r| r[1] }
  expected = groups.keys.sort_by { |k| k || top + 1 }.flat_map do |key|
    vs = groups[key].map(&:last).compact
    [key, groups[key].size, vs.size, *vs.minmax, vs.empty? ? nil : vs.sum].map(&str) + [tlp_avg(vs.sum, vs.size)]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    q(out, "IIIIIDD", "SELECT k,count(*)#{filter},count(v),min(v),max(v),sum(v),avg(v) FROM wide_groups GROUP BY k ORDER BY k", expected)
  end
  # Neither a quotient above the exact number range nor a decoded maximum
  # integer may alias a NULL. The aggregate still sees the original value.
  divided = rows.group_by { |r| r[1]&.quo(3)&.truncate }
  totals = divided.sort_by { |k, _| k || top + 1 }.flat_map do |k, members|
    [k, members.size, k && members.sum { |r| r[1] }].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    q(out, "IID", "SELECT k/3,count(*)#{filter},sum(k) FROM wide_groups GROUP BY k/3 ORDER BY k/3", totals)
  end
end

# Concatenating an empty string preserves NULL and byte identity but forces
# evaluation of an expression. Check both reductions against the generated rows.
def gen_leaf_text(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.cte query.aggregates query.group_by query.order_by query.where_eq query.comparison_order
           query.logical_connectives query.is_null expr.text_concat expr.like expr.case types.i32 types.text]
  out = header(seed, req, "text selections for integer aggregates")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, s text, k i32, v i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1300) do |id|
    s = [nil, "", "東", "東京", "東京駅", "café", "a", "abc", "a_x", "a%z"].sample(random: rng)
    s = id.to_s if seed.even? && id.odd?
    k = rng.rand(9).zero? ? nil : rng.rand(seed.odd? ? 5 : 65) * 4096
    v = rng.rand(5).zero? ? nil : rng.rand(-1000..1000)
    [id, s, k, v]
  end
  rows.each_slice(200) do |chunk|
    vals = chunk.map { |i, s, k, v| "(#{i}, #{s ? "'#{s}'" : "NULL"}, #{str.call(k)}, #{str.call(v)})" }
    stmt(out, "INSERT INTO t VALUES #{vals.join(', ')}")
  end
  kept = rows.select { |_, s, _, v| s == "東京" && v && v > 0 }
  vs = kept.map(&:last)
  expected = [vs.length, vs.empty? ? nil : vs.sum, *vs.minmax].map(&str)
  groups = rows.select { |_, s, _, v| (s && s != "café") || v.nil? }.group_by { |r| r[2] }
  grouped = groups.keys.sort_by { |k| k || (1 << 31) }.flat_map do |k|
    vs = groups[k].map(&:last).compact
    [k, groups[k].length, vs.length, vs.empty? ? nil : vs.sum, *vs.minmax].map(&str)
  end
  # Equality at the lower bound, strict upper bound, escaped underscore
  # and a multibyte prefix. A NULL s reaches the right side of OR.
  selected = rows.select { |_, s, _, v| s && s >= "a" && s < "b" && !s.start_with?("a_") && v && v > 0 }
  positive = selected.map(&:last)
  range_expected = [positive.length, positive.empty? ? nil : positive.sum, *positive.minmax].map(&str)
  by_key = rows.select { |_, s, _, v| s&.start_with?("東") || v.nil? }.group_by { |r| r[2] }
  prefix_expected = by_key.keys.sort_by { |k| k || (1 << 31) }.flat_map do |k|
    amounts = by_key[k].map(&:last).compact
    [k, by_key[k].length, amounts.empty? ? nil : amounts.sum].map(&str)
  end
  ["s", "(s || '')"].each do |expr|
    q(out, "IIII", "SELECT count(*), sum(v), min(v), max(v) FROM t WHERE #{expr} = '東京' AND v > 0", expected)
    q(out, "IIIIII", "SELECT k, count(*), count(v), sum(v), min(v), max(v) FROM t WHERE 'café' <> #{expr} OR v IS NULL GROUP BY k ORDER BY k", grouped)
    condition = "'a' <= #{expr} AND #{expr} < 'b' AND #{expr} NOT LIKE 'a\\_%' AND v > 0"
    q(out, "IIII", "SELECT count(*), sum(v), min(v), max(v) FROM t WHERE #{condition}", range_expected)
    q(out, "III", "SELECT k, count(*), sum(v) FROM t WHERE #{expr} LIKE '東%' OR v IS NULL GROUP BY k ORDER BY k", prefix_expected)
  end
  # Revisit the same column with different bounds and reductions. Only
  # validation can be reused across predicates, never dictionary matches.
  %w[東 東京駅].each do |bound|
    values = rows.filter_map { |_, s, _, _| s if s && s >= bound }
    extrema = [values.length, *values.minmax].map(&str)
    q(out, "ITT", "SELECT count(*), min(s), max(s) FROM t WHERE s >= '#{bound}'", extrema)
    selected_text = "CASE WHEN s >= '#{bound}' THEN s END"
    q(out, "ITT", "SELECT count(#{selected_text}), min(#{selected_text}), max(#{selected_text}) FROM t", extrema)
  end
  # A common UTF-8 prefix preserves order. Compare a stored predicate
  # with two computed operands and their materialized counterparts.
  prefix = "é東🦊" * (1 + seed % 6)
  expected = [rows.count { |_, s, _, _| s && s < "東京駅" }].map(&str)
  q(out, "I", "SELECT count(*) FROM t WHERE s<'東京駅'", expected)
  q(out, "I", "SELECT count(*) FROM t WHERE '#{prefix}'||s<'#{prefix}東京駅'", expected)
  q(out, "I", "WITH c AS MATERIALIZED (SELECT '#{prefix}'||s AS a,'#{prefix}東京駅' AS b FROM t) SELECT count(*) FROM c WHERE a<b", expected)
  # A pair of wide projections must keep its contents across input
  # windows. Compare prefix ordering and independently check the suffix.
  pad = prefix * 2
  q(out, "I", "WITH c AS MATERIALIZED (SELECT s,'#{pad}'||s AS a,s||'#{pad}' AS b FROM t) SELECT count(*) FROM c WHERE a<'#{pad}東京駅' AND b=s||'#{pad}'", expected)
  # Reducing an elided key under a computed filter must agree with
  # projecting NULL for rejected rows before the reduction.
  ids = by_key.values.flatten(1).map(&:first)
  key_expected = [ids.length, ids.empty? ? nil : ids.sum, *ids.minmax].map(&str)
  condition = "(s||'') LIKE '東%' OR v IS NULL"
  q(out, "IIII", "SELECT count(id),sum(id),min(id),max(id) FROM t WHERE #{condition}", key_expected)
  arg = "CASE WHEN #{condition} THEN id END"
  q(out, "IIII", "SELECT count(#{arg}),sum(#{arg}),min(#{arg}),max(#{arg}) FROM t", key_expected)
  out.join("\n") + "\n"
end

def seed_leaf_projections(seed, description, extra = [])
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.where_eq query.comparison_order query.logical_connectives query.is_null
           expr.arithmetic expr.like types.i32 types.text]
  out = header(seed, req + extra, description)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, s text, v i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1100) do |i|
    k = rng.rand(7).zero? ? nil : rng.rand(-70..70)
    s = [nil, "red", "東", "東京", "blue"].sample(random: rng)
    s = i.to_s if seed.even? && i.odd?
    [i, k, s, rng.rand(5).zero? ? nil : rng.rand(-100..100)]
  end
  rows[255][1] = 2_000_000_000
  rows[256][1] = -2_000_000_000
  rows.each_slice(200) do |chunk|
    vals = chunk.map { |i, k, s, v| "(#{i}, #{str.call(k)}, #{s ? "'#{s}'" : "NULL"}, #{str.call(v)})" }
    stmt(out, "INSERT INTO t VALUES #{vals.join(', ')}")
  end
  [out, rows, str]
end

# An expression in the output forces ordinary materialization. Compare both
# plans to the generated rows, including duplicates and independent NULLs.
def gen_leaf_project(seed)
  out, rows, str = seed_leaf_projections(seed, "packed selection for projected columns")
  {
    "k >= 64" => rows.select { |_, k, _, _| k && k >= 64 },
    "id >= 13 AND id < 1051 AND (s LIKE '東%' OR k IS NULL) AND v > 0" =>
      rows.select { |i, k, s, v| (13...1051).cover?(i) && (s&.start_with?("東") || !k) && v && v > 0 },
  }.each do |where, kept|
    expected = kept.map { |i, _, s, v| [i, s, v, s].map(&str) }.sort.flatten
    ["id", "id + 0"].each do |id|
      out << "query ITIT rowsort" << "SELECT #{id}, s, v, s FROM t WHERE #{where}" << "----"
      out.concat(expected)
      out << ""
    end
  end
  out.join("\n") + "\n"
end

# Compare an inline chain to the same windows separated by materialization
# fences. A CASE predicate keeps the reference filter out of the bitmap path.
def gen_leaf_pipeline_chain(seed)
  extra = %w[query.derived_table query.table_alias query.cte query.order_by query.order_by_pk_scan
             query.limit query.offset query.limit_short_circuit query.aggregates query.group_by expr.case expr.text_concat]
  extra += %w[expr.coalesce expr.nullif cast.explicit types.i64 query.order_by_keys query.order_by_expr]
  out, rows, str = seed_leaf_projections(seed, "nested inline windows", extra + %w[resource.cost_limit resource.query_memory])
  # Keep the control on the ordinary evaluator via a boolean CASE filter.
  vals = rows.map { |_, k, _, v| k.nil? || k.zero? || !v ? 1 : (v.to_f / k).truncate }
  expected = [vals.sum, *vals.minmax].map(&str)
  operand = "coalesce(v/nullif(k,0),1)"
  q(out, "III", "SELECT sum(w),min(w),max(w) FROM (SELECT #{operand} AS w FROM t WHERE id::i64>=0) d", expected)
  q(out, "III", "WITH c AS MATERIALIZED (SELECT v,k FROM t WHERE CASE WHEN id>=0 THEN TRUE ELSE FALSE END) SELECT sum(#{operand}),min(#{operand}),max(#{operand}) FROM c", expected)
  sorted = rows.sort_by { |id, _, tag, _| [tag ? 0 : 1, tag, id] }.drop(13).take(75)
  expected = sorted.flat_map { |id, _, tag, _| [str.call(tag), id.to_s] }
  q(out, "TI", "WITH c AS MATERIALIZED (SELECT id,s FROM t) SELECT s,id FROM c ORDER BY s,id LIMIT 75 OFFSET 13", expected)
  q(out, "TI", "SELECT s,id FROM t ORDER BY s,id LIMIT 75 OFFSET 13", expected)
  # A computed key uses the ordinary sorter. The direct key can keep the
  # typed order and evaluate string concatenation only for the output window.
  window = rows.select { |_, _, _, v| v && v >= 0 }.sort_by { |i, k, _, _| [k ? 0 : 1, k, i] }.drop(257).take(41)
  expected = window.flat_map { |i, k, s, v| [i, k, s && s + "!", v * 2].map(&str) }
  ["k", "k+0"].each do |key|
    q(out, "IITI", "WITH c AS MATERIALIZED (SELECT id,k,s,v FROM t) SELECT id,k,s||'!',v*2 FROM c WHERE v>=0 ORDER BY #{key},id LIMIT 41 OFFSET 257", expected)
  end
  [["ASC", rows], ["DESC", rows.reverse]].each do |dir, input|
    scan = "SELECT id,(k%47)*v AS z FROM t ORDER BY id #{dir} LIMIT 943 OFFSET 59"
    first = input.drop(59).take(943).filter_map do |id, k, _, v|
      z = k && v && k.remainder(47) * v
      [id, z && z + id] if z.nil? || z > 0
    end
    second = first.drop(81).take(381).filter_map do |id, w|
      [id % 31, w && w * 2] if id % 3 != 0
    end
    kept = second.drop(17).take(219).select { |_, v| v.nil? || v > 500 }
    expected = kept.group_by(&:first).sort.flat_map do |key, group|
      values = group.map(&:last).compact
      [key, group.size, values.size, values.empty? ? nil : values.sum, *values.minmax].map(&str)
    end
    middle = "SELECT id,z+id AS w FROM a WHERE z IS NULL OR z>0 LIMIT 381 OFFSET 81"
    last = "SELECT id%31 AS g,w*2 AS v FROM b WHERE id%3<>0 LIMIT 219 OFFSET 17"
    fold = "SELECT g,count(*),count(v),sum(v),min(v),max(v)"
    test = "v IS NULL OR v>500"
    tail = "GROUP BY g ORDER BY g"
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "IIIIII", "WITH a AS (#{scan}), b AS (#{middle}) #{fold} FROM (#{last}) c WHERE #{test} #{tail}", expected)
    # Only the last window owns blocks. Compare this with both a fully
    # inline fold and a separate materialization at every edge.
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "IIIIII", "WITH a AS (#{scan}), b AS (#{middle}), c AS MATERIALIZED (#{last}) #{fold} FROM c WHERE #{test} #{tail}", expected)
    q(out, "IIIIII", "WITH a AS MATERIALIZED (#{scan}), b AS MATERIALIZED (#{middle}), c AS MATERIALIZED (#{last}) #{fold} FROM c WHERE CASE WHEN #{test} THEN TRUE ELSE FALSE END #{tail}", expected)

    # Keep the middle CTE sealed. Compare the two derived projections
    # above it with the CASE-filtered, fully materialized control.
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "IIIIII", "WITH a AS (#{scan}), b AS MATERIALIZED (#{middle}) #{fold} FROM (SELECT g,v+0 AS v FROM (#{last}) d WHERE #{test}) e #{tail}", expected)

    # Even seeds mix unique plain spans with the repeated dictionary
    # values. Compare the projected keys with a materialized CASE filter.
    scan = "SELECT id,s AS tag,v*2 AS z FROM t ORDER BY id #{dir} LIMIT 943 OFFSET 59"
    test = "tag IS NULL OR tag LIKE '東%' OR tag<'red'"
    middle = "SELECT tag AS name,id%5 AS bucket,z+id AS w FROM a WHERE #{test} LIMIT 483 OFFSET 39"
    last = "SELECT w*2 AS n,bucket,name FROM b WHERE name IS NULL OR name<>'東' OFFSET 15"
    fold = "SELECT name,bucket,count(*),count(name),sum(n)"
    tail = "GROUP BY name,bucket ORDER BY name,bucket"
    matches = input.drop(59).take(943).select { |_, _, s, _| !s || s.start_with?("東") || s < "red" }
    kept = matches.drop(39).take(483).reject { |_, _, s, _| s == "東" }.drop(15)
    groups = kept.group_by { |id, _, s, _| [s, id % 5] }
    expected = groups.sort_by { |(s, bucket), _| [s ? 0 : 1, s, bucket] }.flat_map do |(s, bucket), group|
      values = group.filter_map { |id, _, _, v| (v * 2 + id) * 2 if v }
      [s, bucket, group.size, s ? group.size : 0, values.empty? ? nil : values.sum].map(&str)
    end
    q(out, "TIIII", "WITH a AS (#{scan}), b AS (#{middle}) #{fold} FROM (#{last}) c #{tail}", expected)
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "TIIII", "WITH a AS (#{scan}), b AS MATERIALIZED (#{middle}) #{fold} FROM (#{last}) c #{tail}", expected)
    control = middle.sub(test, "CASE WHEN #{test} THEN TRUE ELSE FALSE END")
    q(out, "TIIII", "WITH a AS MATERIALIZED (#{scan}), b AS MATERIALIZED (#{control}), c AS MATERIALIZED (#{last}) #{fold} FROM c #{tail}", expected)

    # Change winners within each bucket. The control materializes each
    # window and recomputes the text through identity concatenation.
    expected = kept.group_by { |id,| id % 5 }.sort.flat_map do |bucket, group|
      names = group.map { |r| r[2] }.compact
      [bucket, names.size, *names.minmax].map(&str)
    end
    tail = "GROUP BY bucket ORDER BY bucket"
    # Folding the entire stream into one group must agree with the
    # materialized CASE control even with both resource limits armed.
    names = kept.filter_map { |r| r[2] }
    whole = [names.size, *names.minmax].map(&str)
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "ITT", "WITH a AS (#{scan}), b AS (#{middle}) SELECT count(name),min(name),max(name) FROM (#{last}) c", whole)
    q(out, "ITT", "WITH a AS MATERIALIZED (#{scan}), b AS MATERIALIZED (#{control}), c AS MATERIALIZED (#{last}) SELECT count(name),min(name||''),max(name||'') FROM c", whole)
    q(out, "IITT", "WITH a AS (#{scan}), b AS (#{middle}) SELECT bucket,count(name),min(name),max(name) FROM (#{last}) c #{tail}", expected)
    q(out, "IITT", "WITH a AS MATERIALIZED (#{scan}), b AS MATERIALIZED (#{control}), c AS MATERIALIZED (#{last}) SELECT bucket,count(name),min(name||''),max(name||'') FROM c #{tail}", expected)
  end
  out.join("\n") + "\n"
end

# Use the same producer window, reverse order and NULLs on both sides
# of a materialization fence. Include a tuple with a computed key.
def gen_leaf_pipeline_group(seed)
  extra = %w[query.derived_table query.table_alias query.cte query.order_by query.order_by_pk_scan
             query.limit query.offset query.limit_short_circuit query.aggregates query.group_by
             query.group_by_expr query.order_by_expr query.order_by_keys query.having expr.case expr.text_concat
             types.decimal expr.decimal_arithmetic resource.cost_limit resource.query_memory]
  extra += %w[query.join_inner query.hash_join query.window query.order_by_window query.union
              query.aggregate_distinct query.distinct expr.coalesce query.subquery_in query.subquery_quantified
              types.i16 cast.explicit]
  out, rows, str = seed_leaf_projections(seed, "grouped inline scan", extra + ROW_FOLD_REQ + %w[types.i64])
  # An offset run can cross zero, a 32-bit carry or the limit of exact
  # binary64 integers. Compare projected reductions to a forced row fold.
  base = [-160, (1 << 32) - 160, (1 << 53) - 160, -(1 << 53) - 160][seed % 4]
  offsets = rows.take(521).map { |id, k, _, v| [id, k && k.remainder(7), v && base + id] }
  stmt(out, "CREATE TABLE shifted (id i32 PRIMARY KEY, k i32, v i64)")
  offsets.each_slice(200) do |chunk|
    values = chunk.map { |row| "(#{row.map(&str).join(',')})" }
    stmt(out, "INSERT INTO shifted VALUES #{values.join(',')}")
  end
  expected = offsets.select { |_, k,| k && k != 3 }.group_by { |r| r[1] }.sort.flat_map do |key, rs|
    xs = rs.filter_map(&:last)
    [key, rs.size, xs.size, xs.empty? ? nil : xs.sum, xs.min, xs.max].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |guard|
    out << "# max_cost: 100000" << "# max_query_memory_bytes: 1048576"
    q(out, "IIIDII", "SELECT k,count(*)#{guard},count(v),sum(v),min(v),max(v) " \
       "FROM (SELECT v,k FROM shifted WHERE k<>3) d GROUP BY k ORDER BY k", expected)
  end
  # A projected integer feeds both the exact accumulator and ordinary
  # operators. Use values outside the exact range of a double, totals
  # wider than i64, a NULL key and a group with no non-NULL values.
  stmt(out, "CREATE TABLE wide (id i32 PRIMARY KEY, k i32, v i64, bucket i32, amount i64)")
  wide = rows.map do |id, k, _, v|
    key = k&.remainder(9)
    value = (500_000_000_000_000_001 + (key || 0)) * (key&.negative? ? -1 : 1) if v && key != 4
    bucket = id < 600 ? key : key && key * 256
    # Both aliases and their sum fit a binary64 integer lane. The
    # accumulator can still grow beyond it.
    [id, key, value, bucket, v && v * 30_000_000_000_000]
  end
  wide.each_slice(200) do |chunk|
    values = chunk.map { |row| "(#{row.map(&str).join(',')})" }
    stmt(out, "INSERT INTO wide VALUES #{values.join(',')}")
  end
  expected = wide.reverse.drop(13).take(987).select { |id,| id > 177 }
    .group_by { |_, key,| key }.sort_by { |key,| key || 10 }.flat_map do |key, rs|
      xs = rs.filter_map { |r| r[2] }
      [key, rs.size, xs.size, xs.empty? ? nil : xs.sum, xs.first, xs.min, xs.max].map(&str)
    end
  source = "SELECT v AS x,id,k AS g FROM wide ORDER BY id DESC LIMIT 987 OFFSET 13"
  ["NOT MATERIALIZED", "MATERIALIZED"].each do |mode|
    ["", ROW_FOLD_FILTER].each do |guard|
      out << "# max_cost: 100000"
      out << "# max_query_memory_bytes: 4000000"
      sql = "WITH a AS #{mode} (#{source}) SELECT k,count(*)#{guard},count(v),sum(v),avg(v)::i64,min(v),max(v) " \
            "FROM (SELECT g AS k,x AS v FROM a WHERE id>177) d GROUP BY k ORDER BY k"
      q(out, "IIIDIII", sql, expected)
    end
  end
  # Preserve early groups and their NULLs when later keys collide. Use
  # one alias unchanged and another in a checked expression.
  expected = wide.drop(17).take(1031).select { |id,| id > 93 }
    .group_by { |r| r[3] }.sort_by { |key,| key || 3000 }.flat_map do |key, rs|
      xs = rs.filter_map(&:last)
      [key, rs.size, xs.size, xs.empty? ? nil : xs.sum * 2, xs.min].map(&str)
    end
  source = "SELECT amount AS a,bucket AS g,id,amount AS b FROM wide ORDER BY id LIMIT 1031 OFFSET 17"
  ["NOT MATERIALIZED", "MATERIALIZED"].each do |mode|
    ["", ROW_FOLD_FILTER].each do |guard|
      out << "# max_cost: 100000"
      out << "# max_query_memory_bytes: 4000000"
      sql = "WITH p AS #{mode} (#{source}) SELECT k,count(*)#{guard},count(x),sum(y),min(x) " \
            "FROM (SELECT g AS k,b AS x,a+b AS y FROM p WHERE id>93) d GROUP BY k ORDER BY k"
      q(out, "IIIDI", sql, expected)
    end
  end
  # Compare positions with expression keys or a forced row fold. NULL
  # operands, ties and duplicates cross leaf and window boundaries.
  keys = rows.map { |r| r[1] }.uniq.compact.sort
  ["k", "k+0"].each do |key|
    q(out, "I", "SELECT DISTINCT #{key} AS x FROM t ORDER BY x LIMIT 17 OFFSET 5", keys.drop(5).take(17).map(&str))
    q(out, "I", "SELECT count(DISTINCT #{key}) FROM t", [keys.size.to_s])
  end
  by_v = rows.sort_by { |id, _, _, v| [v || 101, id] }
  ranked = by_v.drop(252).take(11).each_with_index.flat_map { |(id, _, _, v), i| [id, v, i + 253].map(&str) }
  ["v", "v+0"].each do |key|
    q(out, "III", "WITH c AS MATERIALIZED (SELECT id,v FROM t) SELECT id,v,row_number() OVER (ORDER BY #{key},id) FROM c ORDER BY v,id LIMIT 11 OFFSET 252", ranked)
  end
  by_partition = by_v.group_by { |r| r[1] }.sort_by { |k,| k || 3_000_000_000 }
  ranks = by_partition.flat_map { |_, rs| rs.each_with_index.map { |r, j| [r[0], j + 1] } }
  ["v", "v+0"].each do |key|
    q(out, "II", "WITH c AS MATERIALIZED (SELECT id,k,v FROM t) SELECT id,row_number() OVER (PARTITION BY k ORDER BY #{key},id) FROM c ORDER BY k,v,id LIMIT 19 OFFSET 1017", ranks.drop(1017).take(19).flatten.map(&str))
  end
  extrema = by_partition.flat_map { |k, rs| [k, rs.filter_map(&:last).min].map(&str) }
  ["v::smallint", "v"].each do |expr|
    q(out, "II", "SELECT k,min(#{expr}) FROM t GROUP BY k ORDER BY k", extrema)
  end
  merged = by_v.flat_map { |id, _, _, v| [[id, v], [id + 1200, v]] }.sort_by { |id, v| [v || 101, id] }
  ["v", "CASE WHEN TRUE THEN v ELSE 0 END"].each do |key|
    q(out, "II", "SELECT id,#{key} AS z FROM t UNION ALL SELECT id+1200,v FROM t ORDER BY z,id LIMIT 19 OFFSET 509", merged.drop(509).take(19).flatten.map(&str))
  end
  sums = rows.group_by { |r| r[1] }.sort_by { |k,| k || 3_000_000_000 }.flat_map do |k, rs|
    [k, rs.sum { |_, _, _, v| v && v > 0 ? v * 2 : 1 }, rs.map { |id, _, _, v| v || id }.max].map(&str)
  end
  ["", " FILTER (WHERE TRUE)"].each do |f|
    q(out, "III", "SELECT k,sum(CASE WHEN v>0 THEN v*2 ELSE 1 END)#{f},max(coalesce(v,id)) FROM t GROUP BY k ORDER BY k", sums)
  end
  matched = rows.count { |_, k,| k && k > 0 }
  ["IN", "= ANY"].each do |op|
    ["k", "CASE WHEN TRUE THEN k ELSE NULL END"].each do |expr|
      q(out, "I", "SELECT count(*) FROM t WHERE k+0 #{op} (SELECT #{expr} FROM t WHERE k>0)", [matched.to_s])
    end
  end
  hits = rows.group_by { |r| r[1] }.sum { |k, rs| k ? rs.count { |r| r[0] < 64 } * rs.size : 0 }
  ["a.k=b.k", "a.k+0=b.k"].each do |on|
    q(out, "I", "SELECT count(*) FROM t a JOIN t b ON #{on} WHERE a.id<64", [hits.to_s])
  end
  [["ASC", rows], ["DESC", rows.reverse]].each do |dir, input|
    body = "SELECT id,k%47 AS g,v*2 AS z FROM t ORDER BY id #{dir} LIMIT 891 OFFSET 81"
    kept = input.drop(81).take(891).filter_map do |id, k, _, v|
      [id, k&.remainder(47), v && v * 2] if v.nil? || v > 0
    end
    keys = dir == "ASC" ? "g" : "g,id%3"
    groups = kept.group_by { |id, g, _| dir == "ASC" ? [g] : [g, id % 3] }
    expected = groups.sort_by { |key, _| key.map { |v| v || 100 } }.flat_map do |key, group|
      values = group.filter_map { |id, _, z| z + id if z }
      [*key, group.size, values.size, values.empty? ? nil : values.sum, *values.minmax].map(&str)
    end
    fold = "SELECT #{keys},count(*),count(z),sum(z+id),min(z+id),max(z+id)"
    test = "z IS NULL OR z>0"
    tail = "GROUP BY #{keys} ORDER BY #{keys}"
    types = dir == "ASC" ? "IIIIII" : "IIIIIII"
    q(out, types, "#{fold} FROM (#{body}) d WHERE #{test} #{tail}", expected)
    q(out, types, "WITH d AS (#{body}) #{fold} FROM d WHERE #{test} #{tail}", expected)
    q(out, types, "WITH d AS MATERIALIZED (#{body}) #{fold} FROM d WHERE CASE WHEN #{test} THEN TRUE ELSE FALSE END #{tail}", expected)
  end
  # Vary where we compute the operand and filter the CTE. Keep the
  # nullable key's signed remainder inside a second arithmetic operation.
  input = rows.drop(29).take(987).select { |id,| id > 95 }
  groups = input.group_by { |_, k,| k && (k.remainder(37) * 4096) }
  expected = groups.sort_by { |key,| key || 200_000 }.flat_map do |key, group|
    values = group.filter_map { |id, _, _, v| v && v + id }
    [key, group.size, values.size, values.empty? ? nil : values.sum, *values.minmax].map(&str)
  end
  src = "FROM t ORDER BY id LIMIT 987 OFFSET 29"
  key = "(k%37)*4096"
  [
    ["SELECT id,k,v+id AS z #{src}", "a", "id>95"],
    ["SELECT id,k,v #{src}", "(SELECT id,k,v+id AS z FROM a) d", "id>95"],
    ["SELECT id,k,v+id AS z #{src}", "a", "CASE WHEN id>95 THEN TRUE ELSE FALSE END"]
  ].each do |producer, reader, pred|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    sql = "WITH a AS MATERIALIZED (#{producer}) SELECT #{key},count(*),count(z),sum(z),min(z),max(z)"
    q(out, "IIIIII", "#{sql} FROM #{reader} WHERE #{pred} GROUP BY #{key} ORDER BY 1", expected)
  end
  # Preserve a nullable key and operand across two windows. The CASE
  # predicate forces the ordered evaluator, including after a spill.
  a = "SELECT id,k,v*5 AS w FROM t ORDER BY id LIMIT 1030 OFFSET 11"
  fold = "SELECT g,count(*),count(z),sum(z),min(z),max(z)"
  selected = rows.drop(11).take(1030).reject { |id,| (id % 3).zero? }.drop(19).take(621)
  groups = selected.group_by { |_, k,| k&.remainder(47) }
  expected = groups.sort_by { |key,| key || 100 }.flat_map do |key, group|
    values = group.filter_map { |_, _, _, v| v && v * 10 }
    [key, group.size, values.size, values.empty? ? nil : values.sum, *values.minmax].map(&str)
  end
  test = "id%3<>0"
  control = "CASE WHEN #{test} THEN TRUE ELSE FALSE END"
  [["", test], ["MATERIALIZED ", test], ["MATERIALIZED ", control]].each do |fence, pred|
    body = "SELECT k%47 AS g,w*2 AS z FROM a WHERE #{pred} LIMIT 621 OFFSET 19"
    prefix = "WITH base AS (#{a}), a AS #{fence}(SELECT id,k,w FROM base LIMIT 1030)"
    q(out, "IIIIII", "#{prefix} #{fold} FROM (#{body}) b GROUP BY g ORDER BY g", expected)
  end
  # Revisit earlier groups after crossing a capacity boundary. Check
  # mixed integer and text columns against the ordinary predicate path.
  expected = rows.reject { |id,| (id % 3).zero? }.group_by { |id,| id % 257 }.sort.flat_map do |key, group|
    numbers = group.filter_map { |_, _, _, v| v }
    names = group.filter_map { |_, _, tag,| tag }
    [key, group.size, numbers.size, numbers.empty? ? nil : numbers.sum, *names.minmax].map(&str)
  end
  [test, control].each do |pred|
    sql = "SELECT id%257,count(*),count(v),sum(v),min(s),max(s) FROM t WHERE #{pred} GROUP BY id%257 ORDER BY 1"
    q(out, "IIIITT", sql, expected)
  end
  # A true left branch skips the first read of id until grouping. NULL
  # values may still survive the right branch and feed both operands.
  selected = rows.select { |id, _, _, v| v&.positive? || (id % 7).zero? }
  expected = selected.group_by { |id,| id % 17 }.sort.flat_map do |key, group|
    sums = group.filter_map { |id, _, _, v| v && v + id }
    [key, group.size, sums.min, group.map(&:first).max + 2].map(&str)
  end
  pred = "v>0 OR id%7=0"
  [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |condition|
    sql = "SELECT id%17,count(*),min(v+id),max(id+2) FROM t WHERE #{condition} GROUP BY id%17 ORDER BY 1"
    q(out, "IIII", sql, expected)
  end
  # Run the same reverse window with an ordinary CASE predicate. Include
  # NULL and empty strings, a multibyte prefix and a mixed integer fold.
  source = "SELECT id,s AS tag,v*2 AS n FROM t ORDER BY id DESC LIMIT 1001 OFFSET 23"
  pred = "tag IS NULL OR tag LIKE '東%' OR n>0"
  selected = rows.reverse.drop(23).take(1001).select do |_, _, tag, v|
    tag.nil? || tag.start_with?("東") || (v && v.positive?)
  end.drop(13).take(480)
  expected = selected.group_by { |id,| id % 29 }.sort.flat_map do |key, group|
    names = group.filter_map { |_, _, tag,| tag }
    numbers = group.filter_map { |_, _, _, v| v && v * 2 }
    bounds = names.minmax.map { |v| v && "[#{v}]" }
    [key, *bounds, names.size, numbers.empty? ? nil : numbers.sum].map(&str)
  end
  [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |condition|
    body = "SELECT id%29 AS k,tag AS name,n FROM a WHERE #{condition} LIMIT 480 OFFSET 13"
    sql = "WITH a AS (#{source}) SELECT k,'['||min(name)||']','['||max(name)||']',count(name),sum(n) FROM (#{body}) b GROUP BY k ORDER BY k"
    q(out, "ITTII", sql, expected)
  end
  # Integer-valued prices at scale two let the same exact division oracle
  # cover wide products, nullable operands and an initially empty total.
  stmt(out, "CREATE TABLE prices (id i32 PRIMARY KEY, price numeric(20,2), qty i32, wide numeric(36,5))")
  prices = rows.map { |id, k, _, v| [id, k && k * 10_000_001, v, k && k * (10**19 + 1)] }
  prices.each_slice(200) do |chunk|
    values = chunk.map do |id, p, n, wide|
      "(#{id},#{str.call(p)},#{str.call(n)},#{wide ? "#{wide}.00000" : 'NULL'})"
    end
    stmt(out, "INSERT INTO prices VALUES #{values.join(',')}")
  end
  # Equal canonical keys have distinct declared scales. An aggregate
  # FILTER forces the ordinary join consumer without changing its rows.
  equal = prices.count { |_, p,| p == 0 }
  ["", " FILTER (WHERE TRUE)"].each do |f|
    q(out, "I", "SELECT count(*)#{f} FROM prices a JOIN prices b ON a.price=b.wide", [(equal * equal).to_s])
  end
  # Forward repeated products and wide coefficients through two windows.
  # The CASE predicate forces ordered evaluation over the same positions.
  [prices, prices.reverse].each_with_index do |input, direction|
    dir = direction.zero? ? "ASC" : "DESC"
    source = "SELECT id,price*qty AS x,price*qty AS y,wide FROM prices ORDER BY id #{dir} LIMIT 950 OFFSET 17"
    projected = input.drop(17).take(950).reject { |id,| (id % 3).zero? }.drop(37).take(500)
    results = projected.drop(281).take(41).flat_map do |id, p, n, wide|
      product = p && n && p * n
      [id.to_s, product ? "#{product}.00" : "NULL", wide ? "#{wide}.00000" : "NULL",
       product && wide ? "#{product + wide}.00000" : "NULL"]
    end
    [test, control].each do |condition|
      middle = "SELECT id,x,y+wide AS z,wide FROM (#{source}) a WHERE #{condition} LIMIT 500 OFFSET 37"
      out << "# max_cost: 1000000"
      out << "# max_query_memory_bytes: 1"
      q(out, "IDDD", "SELECT id,x,wide,z+0.125-0.125 FROM (#{middle}) b LIMIT 41 OFFSET 281", results)
    end
    # Test a computed alias and a promoted integer. A NULL product
    # must still reach the second comparison in the OR.
    pred = "x+0.125>0.12500 OR wide<0"
    ids = input.drop(17).take(950).select do |_, p, n, wide|
      (p && n && (p * n).positive?) || (wide && wide.negative?)
    end.drop(151).take(53).map { |row| row.first.to_s }
    [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |condition|
      out << "# max_cost: 1000000"
      out << "# max_query_memory_bytes: 1"
      q(out, "I", "SELECT id FROM (#{source}) a WHERE #{condition} LIMIT 53 OFFSET 151", ids)
    end
  end
  # Compare two expressions at different scales before creating groups.
  selected = prices.select { |_, p, n, _| p && n && p * n > p }
  counts = selected.group_by { |id,| id % 37 }.sort.flat_map { |k, group| [k.to_s, group.size.to_s] }
  pred = "price*qty>price+0.00001"
  [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |condition|
    q(out, "II", "SELECT id%37,count(*) FROM prices WHERE #{condition} GROUP BY id%37 ORDER BY 1", counts)
  end
  kept = prices.reverse.reject { |id,| (id % 3).zero? }.drop(7).take(623)
  expected = kept.group_by { |id,| id % 37 }.sort.flat_map do |key, group|
    products = group.filter_map { |_, p, n| p * n if p && n }
    sum = products.sum
    [key.to_s, products.empty? ? "NULL" : "#{sum}.00",
     tlp_avg(sum, products.size, min_scale: 2), products.size.to_s]
  end
  # The same aggregate order with a CASE barrier checks both position
  # selection and the ordinary sorter. Use the exact rendered SUM's
  # integer part, then the unique key to resolve ties.
  window = expected.each_slice(4).sort_by do |key, sum, _, count|
    [-count.to_i, sum.to_i, key.to_i]
  end.drop(5).take(7).flatten
  # Keep only nonempty positive groups, then add the count to the
  # exact decimal total. The CASE barrier drives ordinary group output.
  ranked = expected.each_slice(4).select { |_, sum,| sum.to_i.positive? }
                   .sort_by { |key, sum, _, count| [-(sum.to_i + count.to_i), key.to_i] }
                   .drop(2).take(4).flatten
  # A primary-key range and residual predicate select the same rows
  # directly. Repeating the product in three folds retains all three charges.
  range = "id>=#{kept.last.first} AND id<=#{kept.first.first}"
  # Group a product directly, through a projected alias, and behind a
  # CASE barrier. Check even the NULL group and repeated zero products.
  products = kept.group_by { |_, p, n| p * n if p && n }
  groups = products.sort_by { |key, _| [key ? 0 : 1, key.to_i] }.flat_map do |key, members|
    [key ? "#{key}.00" : "NULL", members.size.to_s, members.map(&:first).min.to_s]
  end
  [test, control].each do |condition|
    sql = "SELECT price*qty,count(*),min(id) FROM prices WHERE #{range} AND #{condition}"
    q(out, "DII", "#{sql} GROUP BY price*qty ORDER BY 1", groups)
    body = "SELECT id,price*qty AS p FROM prices WHERE #{condition} ORDER BY id DESC LIMIT 623 OFFSET 7"
    q(out, "DII", "SELECT p+0.00,count(*),min(id) FROM (#{body}) d GROUP BY p+0.00 ORDER BY 1", groups)
  end
  # Preserve tuple boundaries when a decimal component is computed in
  # the consumer or forwarded from a producer. Reverse the grouping order
  # and hide the filter behind CASE in the control.
  pairs = kept.group_by { |id, p, n| [id % 5, p && n && p * n] }
  tuples = pairs.map { |(bucket, value), rows| [bucket, value, rows.length] }
                .sort_by { |k, v, n| [-n, k, v ? 0 : 1, v.to_i] }.take(17)
                .flat_map { |k, v, n| [k.to_s, v ? "#{v}.00" : "NULL", n.to_s] }
  sql = "SELECT id%5,price*qty,count(*) FROM prices WHERE #{range} AND #{test}"
  q(out, "IDI", "#{sql} GROUP BY id%5,price*qty ORDER BY 3 DESC,1,2 LIMIT 17", tuples)
  [test, control].each do |condition|
    body = "SELECT id,price*qty AS p FROM prices WHERE #{condition} ORDER BY id DESC LIMIT 623 OFFSET 7"
    q(out, "IDI", "SELECT id%5,p,count(*) FROM (#{body}) d GROUP BY p,id%5 ORDER BY 3 DESC,1,2 LIMIT 17", tuples)
  end
  # Direct products and arithmetic over an inline alias must retain the
  # same signed winners. CASE forces ordinary evaluation on the same rows.
  extrema = kept.group_by { |id,| id % 37 }.map do |k, group|
    products = group.filter_map { |_, p, n| p * n if p && n }
    [k, *products.minmax]
  end.sort_by { |k, low, high| [high ? 1 : 0, -high.to_i, low.to_i, k] }.take(11)
  bounds = extrema.flat_map { |k, low, high| [k.to_s, *[low, high].map { |v| v ? "#{v}.00" : "NULL" }] }
  [test, control].each do |condition|
    sql = "SELECT id%37,min(price*qty),max(price*qty) FROM prices WHERE #{range} AND #{condition}"
    q(out, "IDD", "#{sql} GROUP BY id%37 ORDER BY 3 DESC,2,1 LIMIT 11", bounds)
    body = "SELECT id%37 AS k,price*qty AS p FROM prices WHERE #{condition} ORDER BY id DESC LIMIT 623 OFFSET 7"
    q(out, "IDD", "SELECT k,min(p+0.00),max(p+0.00) FROM (#{body}) d GROUP BY k ORDER BY 3 DESC,2,1 LIMIT 11", bounds)
  end
  # Cross the sign bit and low 64-bit word of the packed coefficient.
  # Compare grouped AVG with exact division on the ordinary CASE path.
  averages = kept.group_by { |id,| id % 37 }.sort.flat_map do |key, group|
    values = group.filter_map { |row| row[3] }
    [key.to_s, tlp_avg(values.sum, values.size, min_scale: 5)]
  end
  [[test, "avg(wide)"], [control, "sum(wide)/count(wide)"]].each do |condition, expr|
    sql = "SELECT id%37,#{expr} FROM prices WHERE #{range} AND #{condition} GROUP BY id%37 ORDER BY 1"
    q(out, "ID", sql, averages)
  end
  direct = "SELECT id%37,sum(price*qty),avg(price*qty),count(price*qty) FROM prices"
  [test, control].each do |condition|
    q(out, "IDDI", "#{direct} WHERE #{range} AND #{condition} GROUP BY id%37 ORDER BY 1", expected)
  end
  # AVG first, with COUNT between the two consumers of the same total.
  # Adding and subtracting price preserves both product scale and NULLs.
  # The last SUM shares only the inner product. The CASE control blocks
  # typed evaluation and checks the same groups against the plain product.
  nested = "price*qty+price-price"
  repeated = expected.each_slice(4).flat_map { |key, sum, avg, n| [key, avg, n, sum, sum] }
  [[test, nested], [control, "price*qty"]].each do |condition, expr|
    sql = "SELECT id%37,avg(#{expr}),count(#{expr}),sum(#{expr}),sum(price*qty) FROM prices"
    q(out, "IDIDD", "#{sql} WHERE #{range} AND #{condition} GROUP BY id%37 ORDER BY 1", repeated)
  end
  [test, control].each do |condition|
    body = "SELECT id%37 AS k,price*qty AS x FROM prices WHERE #{condition} ORDER BY id DESC LIMIT 623 OFFSET 7"
    fold = "SELECT k,sum(x),avg(x),count(x) FROM (#{body}) d GROUP BY k"
    q(out, "IDDI", "#{fold} ORDER BY k", expected)
    q(out, "IDDI", "#{fold} ORDER BY count(x) DESC,sum(x),k LIMIT 7 OFFSET 5", window)
    q(out, "IDDI", "#{fold} HAVING sum(x)>0 ORDER BY sum(x)+count(x) DESC,k LIMIT 4 OFFSET 2", ranked)
  end
  out.join("\n") + "\n"
end

# Compare an inline reduction with a CASE predicate over the same materialized
# window. Include NULL survivors so count(*) and count(z) differ.
def gen_leaf_pipeline_aggregate(seed)
  extra = %w[query.derived_table query.table_alias query.cte query.order_by query.order_by_pk_scan
             query.limit query.offset query.limit_short_circuit query.aggregates expr.case]
  out, rows, str = seed_leaf_projections(seed, "aggregate over one inline scan", extra)
  # Compare both inline forms to a CASE fold with no filtering scan.
  kept = rows.select { |_, k,| k&.positive? }
  products = kept.filter_map { |_, _, _, v| v * 5 if v }
  expected = [kept.size, products.size, products.sum].map(&str)
  body = "SELECT v*5 AS z FROM t WHERE k>0"
  fold = "SELECT count(*),count(z),sum(z)"
  q(out, "III", "#{fold} FROM (#{body}) d", expected)
  q(out, "III", "WITH d AS NOT MATERIALIZED (#{body}) #{fold} FROM d", expected)
  q(out, "III", "SELECT count(CASE WHEN k>0 THEN 1 END),count(CASE WHEN k>0 THEN v END),sum(CASE WHEN k>0 THEN v*5 END) FROM t", expected)
  # Reuse the filter column on the right, then both operands of a
  # nullable square. The CASE controls bypass the single-projection fold.
  differences = rows.filter_map { |id, _, _, v| id - v if v&.positive? && id - v > 20 }
  expected = [differences.size, differences.size, differences.sum].map(&str)
  q(out, "III", "#{fold} FROM (SELECT id-v AS z FROM t WHERE v>0) d WHERE z>20", expected)
  q(out, "III", "#{fold} FROM (SELECT CASE WHEN v>0 THEN id-v END AS z FROM t) d WHERE z>20", expected)
  squares = rows.filter_map { |_, _, _, v| v * v if v }
  expected = [rows.size, squares.size, squares.sum].map(&str)
  q(out, "III", "#{fold} FROM (SELECT v*v AS z FROM t) d", expected)
  q(out, "III", "#{fold} FROM (SELECT CASE WHEN v IS NOT NULL THEN v*v END AS z FROM t) d", expected)
  # Reuse v from the filter and id across two column writers. k can
  # skip the first use of id through NULL propagation, including at
  # the start of a new leaf. Arithmetic stays in range for every row.
  selected = rows.select { |_, _, _, v| v&.positive? }
  mixed = selected.filter_map { |id, k,| k && k + id }
  expected = [selected.size, selected.sum { |_, _, _, v| v * v },
              mixed.sum, selected.sum { |id,| id * 2 }].map(&str)
  ["v>0", "CASE WHEN v>0 THEN TRUE ELSE FALSE END"].each do |pred|
    body = "SELECT v*v AS x,k+id AS y,id*2 AS z FROM t WHERE #{pred}"
    q(out, "IIII", "WITH d AS MATERIALIZED (#{body}) SELECT count(*),sum(x),sum(y),sum(z) FROM d", expected)
  end
  # Cross a batch boundary twice. The identities hold for any unordered
  # window, including when the first projected source position is nonzero.
  ["id+id", "CASE WHEN id>0 THEN id+id ELSE id*2 END"].each do |twice|
    body = "SELECT id,#{twice} AS x FROM t LIMIT 518 OFFSET 293"
    q(out, "II", "WITH d AS MATERIALIZED (#{body}) SELECT count(*),sum(x)-sum(id)*2 FROM d", %w[518 0])
  end
  [["ASC", rows], ["DESC", rows.reverse]].each do |dir, input|
    body = "SELECT id,(k%47)*v AS z FROM t WHERE id>=10 ORDER BY id #{dir} LIMIT 891 OFFSET 81"
    window = input.select { |id,| id >= 10 }.drop(81).take(891)
    kept = window.filter_map do |id, k, _, v|
      z = k && v && k.remainder(47) * v
      [id, z] if z.nil? || z > 200
    end
    values = kept.map(&:last).compact
    sum = kept.filter_map { |id, z| z + id if z }.sum
    expected = [kept.length, values.length, sum, *values.minmax].map(&str)
    fold = "SELECT count(*),count(z),sum(z+id),min(z),max(z)"
    test = "z IS NULL OR z>200"
    q(out, "IIIII", "#{fold} FROM (#{body}) d WHERE #{test}", expected)
    q(out, "IIIII", "WITH d AS (#{body}) #{fold} FROM d WHERE #{test}", expected)
    q(out, "IIIII", "WITH d AS MATERIALIZED (#{body}) #{fold} FROM d WHERE CASE WHEN #{test} THEN TRUE ELSE FALSE END", expected)
  end
  out.join("\n") + "\n"
end

# Keep the predicate above the inner window. Compare each prefix against
# a CASE predicate over the same rows behind a materialization fence.
def gen_leaf_pipeline(seed)
  extra = %w[query.derived_table query.table_alias query.cte query.order_by query.order_by_pk_scan
             query.limit query.offset query.limit_short_circuit expr.case]
  out, rows, str = seed_leaf_projections(seed, "two windows across an inline scan", extra + %w[resource.cost_limit resource.query_memory])
  [["ASC", rows], ["DESC", rows.reverse]].each do |dir, input|
    # Compare forwarded UTF-8 aliases with a CASE that forces row
    # evaluation. Skip at all three stages, including NULL matches.
    tags = input.drop(29).take(950).select { |id, _, s,| s.nil? || s.start_with?("東") || id.even? }
    expected = tags.drop(54).take(360).select { |_, _, s,| s.nil? || s != "red" }
                   .drop(90).take(37).flat_map { |id, _, s, v| [s, id, v && v * 2 + id, s].map(&str) }
    pred = "tag IS NULL OR tag LIKE '東%' OR id%2=0"
    [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |filter|
      source = "SELECT id,s AS tag,v*2 AS n FROM t ORDER BY id #{dir} LIMIT 950 OFFSET 29"
      middle = "SELECT tag AS label,n,id FROM (#{source}) a WHERE #{filter} LIMIT 360 OFFSET 54"
      out << "# max_cost: 100000"
      out << "# max_query_memory_bytes: 1"
      q(out, "TIIT", "SELECT label,id,n+id,label FROM (#{middle}) b WHERE label IS NULL OR label<>'red' LIMIT 37 OFFSET 90", expected)
    end
    # Three independent windows. Project the nullable column twice and
    # change its ordinal between stages. A CASE forces ordinary evaluation.
    source = "SELECT v*2 AS x,id FROM t ORDER BY id #{dir} LIMIT 961 OFFSET 41"
    prefix = input.drop(41).take(961).filter_map do |id, _, _, v|
      [id, v && v * 2 + id] if v&.positive? || id % 3 == 0
    end
    expected = prefix.drop(73).take(472).reject { |id,| id % 5 == 0 }
                     .drop(263).take(37).flat_map { |id, y| [id, y && y + id].map(&str) }
    pred = "x>0 OR id%3=0"
    [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |filter|
      middle = "SELECT id,x+id AS y FROM (#{source}) a WHERE #{filter} LIMIT 472 OFFSET 73"
      out << "# max_cost: 100000"
      out << "# max_query_memory_bytes: 1"
      q(out, "II", "SELECT id,y+id FROM (#{middle}) b WHERE id%5<>0 LIMIT 37 OFFSET 263", expected)
    end
    body = "SELECT id,(k%47)*v AS z FROM t WHERE id>=10 ORDER BY id #{dir} LIMIT 930 OFFSET 27"
    window = input.select { |id,| id >= 10 }.drop(27).take(930)
    expected = window.filter_map do |id, k, _, v|
      z = k && v && k.remainder(47) * v
      [id, z + id] if z&.positive?
    end.drop(67).take(39).flatten.map(&str)
    suffix = "LIMIT 39 OFFSET 67"
    q(out, "II", "SELECT id,z+id FROM (#{body}) d WHERE z>0 #{suffix}", expected)
    q(out, "II", "WITH d AS (#{body}) SELECT id,z+id FROM d WHERE z>0 #{suffix}", expected)
    q(out, "II", "WITH d AS MATERIALIZED (#{body}) SELECT id,z+id FROM d WHERE CASE WHEN z>0 THEN TRUE ELSE FALSE END #{suffix}", expected)
  end
  out.join("\n") + "\n"
end

# Compare a direct fold with the same expression passed through differently
# owned buffers. Each reference of the shared result sees a different subset.
def gen_leaf_relation(seed)
  extra = %w[types.composite dml.insert_select query.derived_table query.union query.table_alias query.cte query.subquery_scalar query.subquery_in
             query.subquery_quantified query.subquery_array func.array_quantified types.array expr.comparison_value
             query.aggregates query.aggregate_filter func.abs expr.case null.three_valued cast.explicit types.i64
             query.group_by query.order_by query.order_by_keys query.order_by_expr query.distinct query.aggregate_distinct query.limit query.offset types.boolean_storable]
  out, rows, str = seed_leaf_projections(seed, "typed results across operator boundaries", extra + %w[expr.text_concat resource.query_memory resource.cost_limit])
  # Three independent passes including NULL products, with a direct CASE control.
  positives = rows.filter_map { |_, k, _, v| v * 5 if k&.positive? && v }
  negatives = rows.count { |_, k, _, v| k&.negative? && v }
  expected = [positives.sum, negatives, rows.count { |_, _, _, v| v }].map(&str)
  out << "# max_cost: 1000000"
  out << "# max_query_memory_bytes: 1000000"
  q(out, "III", "WITH c AS MATERIALIZED (SELECT k,v*5 AS z FROM t) SELECT (SELECT sum(z) FROM c WHERE k>0),(SELECT count(z) FROM c WHERE k<0),(SELECT count(z) FROM c)", expected)
  q(out, "III", "SELECT sum(CASE WHEN k>0 THEN v*5 END),count(CASE WHEN k<0 THEN v END),count(v) FROM t", expected)
  # Keep both producers live. Reuse the first reader after the second
  # has filled its own columns, then repeat in the opposite allocation order.
  pair = ["p AS MATERIALIZED (SELECT k,v*5 AS z FROM t)", "q AS MATERIALIZED (SELECT v FROM t WHERE k<0)"]
  [pair, pair.reverse].each do |bindings|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "III", "WITH #{bindings.join(',')} SELECT (SELECT sum(z) FROM p WHERE k>0),(SELECT count(v) FROM q),(SELECT count(z) FROM p)", expected)
  end
  # An empty reader, a computed suffix, an overlapping prefix and the
  # complete input each need their own positions over the same slots.
  size = 767 + seed % 3
  start = rows.size - size
  sealed = rows.last(size)
  suffix = sealed.drop(511).filter_map(&:last)
  expected = [0, suffix.empty? ? nil : 2 * suffix.sum,
              sealed.take(513).filter_map(&:last).min, sealed.filter_map(&:last).size].map(&str)
  ["MATERIALIZED", "NOT MATERIALIZED"].each do |mode|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    sql = "WITH p AS #{mode} (SELECT v AS x,id,v AS y FROM t WHERE id>=#{start}) " \
          "SELECT (SELECT count(*) FROM p WHERE id<#{start})," \
          "(SELECT sum(z) FROM (SELECT x+y AS z FROM p WHERE id>=#{start + 511}) d)," \
          "(SELECT min(y) FROM p WHERE id<#{start + 513}),(SELECT count(x) FROM p)"
    q(out, "IIII", sql, expected)
  end
  # Both LIMIT windows can end mid-block. Compare an inline producer
  # with the same rows behind an explicit materialization fence.
  kept = rows.drop(47).take(923).select { |_, k,| k&.positive? }.drop(31).take(319)
  values = kept.filter_map { |_, _, _, v| v * 5 + 1 if v }
  expected = [kept.length, values.length, values.sum].map(&str)
  ["NOT MATERIALIZED", "MATERIALIZED"].each do |mode|
    sql = "WITH a AS #{mode} (SELECT k,v*5 AS z FROM t ORDER BY id LIMIT 923 OFFSET 47), " \
          "b AS MATERIALIZED (SELECT z+1 AS w FROM a WHERE k>0 LIMIT 319 OFFSET 31) " \
          "SELECT count(*),count(w),sum(w) FROM b"
    q(out, "III", sql, expected)
  end
  # Compare stored spans with results copied from expression scratch.
  wide = "d" * 320
  chosen = rows.filter_map { |i, _, s, _| i if s && s >= (i.even? ? wide : "b") }
  expected = [chosen.length, chosen.sum].map(&str)
  body = "SELECT id,s AS a,CASE WHEN id % 2 = 0 THEN '#{wide}' ELSE 'b' END AS b FROM t"
  ["WITH c AS MATERIALIZED (#{body}) ", ""].each do |prefix|
    source = prefix.empty? ? "(#{body}) c" : "c"
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "II", "#{prefix}SELECT count(*), sum(id) FROM #{source} WHERE a >= b", expected)
  end

  # Two readers, different selection bitmaps and repeated text output.
  tags = rows.filter_map { |id, _, tag, _| tag if id >= 37 }
  expected = [tags.count("東京"), tags.count { |tag| tag < "東" }, tags.size].map(&str)
  ["s", "s||''"].each do |expr|
    sql = "WITH c AS MATERIALIZED (SELECT #{expr} AS a,#{expr} AS b FROM t WHERE id>=37) " \
          "SELECT (SELECT count(*) FROM c WHERE a='東京'),(SELECT count(*) FROM c WHERE b<'東'),(SELECT count(b) FROM c)"
    q(out, "III", sql, expected)
  end
  # Repeating a text slot in a dense projection owes both payloads, even
  # if the next materialized reader can share the underlying blocks.
  ["s", "s||''"].each do |expr|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    sql = "WITH d AS MATERIALIZED (SELECT id,s FROM t WHERE id>=37), " \
          "c AS MATERIALIZED (SELECT s AS a,#{expr} AS b FROM d) " \
          "SELECT count(*) FILTER (WHERE a='東京'),count(*) FILTER (WHERE b<'東'),count(b) FROM c"
    q(out, "III", sql, expected)
  end
  # Split a repeated projection inside a block. The second arm writes
  # independent columns. A CASE over the original table is the reference.
  cut = 240 + seed % 16
  expected = [rows.count { |id, _, tag, _| id < cut && tag == "東京" },
              rows.count { |id, _, tag, _| id >= cut && tag == "東京" }].map(&str)
  fold = "SELECT count(*) FILTER (WHERE a='東京' AND b='東京'),count(*) FILTER (WHERE a='東京' AND b='東京!') FROM c"
  q(out, "II", "WITH c AS MATERIALIZED (SELECT s AS a,s AS b FROM t WHERE id<#{cut} UNION ALL SELECT s,s||'!' FROM t WHERE id>=#{cut}) #{fold}", expected)
  q(out, "II", "WITH c AS (SELECT s AS a,CASE WHEN id<#{cut} THEN s ELSE s||'!' END AS b FROM t) #{fold}", expected)
  products = rows.filter_map { |_, k, _, v| k.remainder(47) * v if k && v }
  positive = products.select(&:positive?)
  expected = [positive.length, positive.sum, *positive.minmax].map(&str)
  body = "SELECT (k%47)*v AS z FROM t"
  fold = "SELECT count(*),sum(z),min(z),max(z)"
  q(out, "IIII", "SELECT count(*)#{ROW_FOLD_FILTER},sum((k%47)*v),min((k%47)*v),max((k%47)*v) FROM t WHERE CASE WHEN (k%47)*v>0 THEN TRUE ELSE FALSE END", expected)
  q(out, "IIII", "#{fold} FROM (#{body}) d WHERE z>0", expected)
  %w[MATERIALIZED NOT_MATERIALIZED].each do |mode|
    with = "WITH d AS #{mode.tr('_', ' ')} (#{body})"
    q(out, "IIII", "#{with} #{fold} FROM d WHERE z>0", expected)
    q(out, "II", "#{with} SELECT (SELECT count(*) FROM d WHERE z<0),(SELECT sum(z) FROM d WHERE z>0)",
      [products.count(&:negative?), positive.sum].map(&str))
  end
  # Two overlapping arms retain duplicates and NULLs. Count contributions
  # independently on the original input without a set operation.
  expected = [rows.size + positive.size, products.size + positive.size, products.sum + positive.sum].map(&str)
  q(out, "III", "WITH d AS MATERIALIZED (#{body}) SELECT count(*),count(z),sum(z) FROM (SELECT z FROM d UNION ALL SELECT z FROM d WHERE z>0) u", expected)
  q(out, "III", "SELECT count(*)+count(*) FILTER (WHERE z>0),count(z)+count(*) FILTER (WHERE z>0),sum(z)+sum(CASE WHEN z>0 THEN z ELSE 0 END) FROM (#{body}) d", expected)
  # Disjoint ordinal ranges make the ordered window a suffix of one arm
  # and a prefix of the next. The reference selects their source ids.
  tail = 1 + seed % 33
  head = 40 - tail
  split = rows.size - tail
  window = (rows.last(tail) + rows.first(head)).filter_map { |_, k, _, v| k.remainder(47) * v if k && v }
  expected = [40, window.size, window.empty? ? nil : window.sum].map(&str)
  q(out, "III", "WITH d AS MATERIALIZED (SELECT id,(k%47)*v AS z FROM t) SELECT count(*),count(z),sum(z) FROM (SELECT id,z FROM d UNION ALL SELECT id+#{rows.size},z FROM d ORDER BY id LIMIT 40 OFFSET #{split}) u", expected)
  q(out, "III", "SELECT count(*),count((k%47)*v),sum((k%47)*v) FROM t WHERE CASE WHEN id>=#{split} OR id<#{head} THEN TRUE ELSE FALSE END", expected)
  # A non-native predicate must preserve independent reader selections. The
  # bounded products cannot reach the signed minimum where abs traps.
  cutoff = 13 + seed % 97
  far, near = products.partition { |v| v.abs > cutoff }
  expected = [far.size, far.empty? ? nil : far.sum, near.size].map(&str)
  q(out, "III", "WITH d AS MATERIALIZED (#{body}) SELECT (SELECT count(*) FROM d WHERE abs(z)>#{cutoff}),(SELECT sum(z) FROM d WHERE abs(z)>#{cutoff}),(SELECT count(*) FROM d WHERE abs(z)<=#{cutoff})", expected)
  q(out, "III", "SELECT count(*) FILTER (WHERE z>#{cutoff} OR z< -#{cutoff}),sum(z) FILTER (WHERE z>#{cutoff} OR z< -#{cutoff}),count(*) FILTER (WHERE z>= -#{cutoff} AND z<=#{cutoff}) FROM (#{body}) d", expected)
  # Compare nullable columns across widths. Each reader must see the original
  # blocks, including the partial tail, regardless of the other reader's mask.
  pairs = rows.filter_map { |_, k, _, v| [k, v] if k && v }
  counts = [pairs.count { |k, v| k < v }, pairs.count { |k, v| v <= k }].map(&str)
  q(out, "II", "SELECT count(CASE WHEN k<v THEN 1 END),count(CASE WHEN v<=k THEN 1 END) FROM t", counts)
  q(out, "II", "WITH c AS MATERIALIZED (SELECT k::i64 AS n,v FROM t) SELECT (SELECT count(*) FROM c WHERE n<v),(SELECT count(*) FROM c WHERE v<=n)", counts)
  # Copy reordered, repeated columns across partial blocks. Compare both
  # whole and partially selected windows with conditional counts.
  [0, 253].each do |first|
    selected = rows.filter_map { |id, k, _, v| [k, v] if id >= first && k && v }
    expected = [selected.count { |k, v| k < v }, selected.count { |k, v| v <= k }].map(&str)
    q(out, "II", "SELECT count(CASE WHEN id>=#{first} AND k<v THEN 1 END),count(CASE WHEN id>=#{first} AND v<=k THEN 1 END) FROM t", expected)
    q(out, "II", "WITH c AS MATERIALIZED (SELECT v,k,k AS dup FROM t WHERE id>=#{first}) SELECT (SELECT count(*) FROM c WHERE dup<v),(SELECT count(*) FROM c WHERE v<=k)", expected)
  end
  # Materialize a nullable truth value, then read each partition. A conditional
  # count independently checks the partitions, including UNKNOWN.
  unknown = rows.length - pairs.length
  q(out, "III", "SELECT count(CASE WHEN k<v THEN 1 END),count(CASE WHEN NOT (k<v) THEN 1 END),count(CASE WHEN k IS NULL OR v IS NULL THEN 1 END) FROM t", counts + [unknown.to_s])
  body_flags = "SELECT k<v AS flag FROM t"
  q(out, "III", "WITH c AS MATERIALIZED (#{body_flags}) SELECT (SELECT count(*) FROM c WHERE flag),(SELECT count(*) FROM c WHERE NOT flag),(SELECT count(*) FROM c WHERE flag IS NULL)", counts + [unknown.to_s])
  q(out, "BI", "SELECT flag,count(*) FROM (#{body_flags}) d GROUP BY flag ORDER BY flag", ["false", counts[1], "true", counts[0], "NULL", unknown.to_s])
  # Independent NULL-safe keys. An unordered subquery counts all distinct
  # pairs. The ordered variants must skip duplicate runs before slicing.
  keys = rows.map { |_, k, s, _| [k, s] }.uniq
  with = "WITH c AS MATERIALIZED (SELECT id,k,s FROM t)"
  # A computed identity forces the expression sorter. Check that the
  # direct leading key preserves ties across blocks before applying OFFSET.
  tail = rows.sort_by { |id, k,| [k.nil? ? 0 : 1, -k.to_i, -id] }.drop(1060).map { |row| row.first.to_s }
  ["k", "k+0"].each do |key|
    q(out, "I", "#{with} SELECT id FROM c ORDER BY #{key} DESC NULLS FIRST,id DESC OFFSET 1060", tail)
  end
  # Adding a shared prefix to every non-NULL key preserves its order.
  # Exercise prefixes that shift part or all of the first eight bytes.
  prefix = "x" * (5 + seed % 6)
  tail = rows.sort_by { |id, _, s, _| [s.nil? ? 0 : 1, s.to_s, -id] }.drop(1060).map { |row| row.first.to_s }
  ["s", "'#{prefix}'||s"].each do |expr|
    q(out, "I", "WITH c AS MATERIALIZED (SELECT id,#{expr} AS label FROM t) SELECT id FROM c ORDER BY label NULLS FIRST,id DESC OFFSET 1060", tail)
  end
  # Narrow nullable ranks need one or two stable byte passes. The identity
  # expression uses the row sorter over the same materialized input.
  [101, 1009].each do |mod|
    ranks = "WITH d AS MATERIALIZED (SELECT id,k%#{mod} AS r FROM t)"
    ranked = rows.sort_by { |id, k,| [k.nil? ? 0 : 1, k.to_i.remainder(mod), -id] }
    tail = ranked.drop(1060).map { |row| row.first.to_s }
    ["r", "r+0"].each do |key|
      q(out, "I", "#{ranks} SELECT id FROM d ORDER BY #{key} NULLS FIRST,id DESC OFFSET 1060", tail)
    end
  end
  # Compare native membership with computed projections that force ordinary
  # row keys. The filter changes which block contributes the first copy.
  filtered = rows.select { |id,| id >= 253 }
  [["k", "k+0", 1], ["s", "CASE WHEN s IS NULL THEN NULL ELSE s END", 2]].each do |col, expr, slot|
    values = filtered.map { |row| row[slot] }.uniq
    # Compare repeated native probes with the same result collected as
    # an array. Project the truth value to distinguish NULL from false.
    answers = rows.first(32).flat_map do |row|
      v = row[slot]
      hit = v.nil? ? nil : values.include?(v)
      hit = nil if hit == false && values.include?(nil)
      [row.first.to_s, str.call(hit)]
    end
    members = "SELECT #{col} FROM c WHERE id>=253"
    ["IN (#{members})", "= ANY(#{members})", "= ANY(ARRAY(#{members}))"].each do |probe|
      q(out, "IB", "#{with} SELECT id,#{col} #{probe} FROM t WHERE id<32 ORDER BY id", answers)
    end
    # Force repeated misses before probing values that occur in the set.
    # A NULL in the body must survive a cached miss, but never mask a hit.
    lhs = "CASE WHEN id<48 THEN #{slot == 1 ? "999999" : "'absent'"} ELSE #{col} END"
    negative = rows.first(96).flat_map do |row|
      v = row.first < 48 ? (slot == 1 ? 999999 : "absent") : row[slot]
      miss = v.nil? ? nil : !values.include?(v)
      miss = nil if miss && values.include?(nil)
      [row.first.to_s, str.call(miss)]
    end
    ["NOT IN (#{members})", "<> ALL(#{members})", "<> ALL(ARRAY(#{members}))"].each do |probe|
      q(out, "IB", "#{with} SELECT id,#{lhs} #{probe} FROM t WHERE id<96 ORDER BY id", negative)
    end
    expected = [values.size.to_s, values.compact.size.to_s]
    q(out, "II", "#{with} SELECT count(*),count(#{col}) FROM (SELECT DISTINCT #{col} FROM c WHERE id>=253) d", expected)
    # The aggregate excludes NULL. Compare the direct column over both
    # sources with a computed argument that requires the ordinary fold.
    # Meter the same set as an aggregate and as a projected, sorted
    # relation. The outer COUNT(column) excludes the retained NULL.
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "I", "#{with} SELECT count(DISTINCT #{col}) FROM c WHERE id>=253", [expected.last])
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "I", "#{with} SELECT count(#{col}) FROM (SELECT DISTINCT #{col} FROM c WHERE id>=253 ORDER BY #{col}) d", [expected.last])
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "I", "SELECT count(DISTINCT #{expr}) FROM t WHERE id>=253", [expected.last])
    q(out, "I", "#{with} SELECT count(DISTINCT #{col}) FROM c WHERE id>=253", [expected.last])
    q(out, "I", "SELECT count(DISTINCT #{col}) FROM t WHERE id>=253", [expected.last])
    q(out, "I", "SELECT count(DISTINCT #{expr}) FROM t WHERE id>=253", [expected.last])
    q(out, "II", "SELECT count(*),count(x) FROM (SELECT DISTINCT #{expr} AS x FROM t WHERE id>=253) d", expected)
  end
  q(out, "I", "#{with} SELECT count(*) FROM (SELECT DISTINCT k,s FROM c) d", [keys.length.to_s])
  q(out, "I", "SELECT count(*) FROM (SELECT DISTINCT k+0,s FROM t) d", [keys.length.to_s])
  q(out, "I", "SELECT count(*) FROM (SELECT k,s FROM t GROUP BY k,s) d", [keys.length.to_s])
  window = keys.sort_by { |k, s| [k.nil? ? 1 : 0, k, s.nil? ? 1 : 0, s] }.drop(17).take(37).flatten.map(&str)
  q(out, "IT", "#{with} SELECT DISTINCT k,s FROM c ORDER BY k,s LIMIT 37 OFFSET 17", window)
  q(out, "IT", "SELECT k,s FROM t GROUP BY k,s ORDER BY k,s LIMIT 37 OFFSET 17", window)
  # A partial order must retain the first input position within each tie,
  # even if a duplicate was seen in another block or external run.
  tied = keys.each_with_index.sort_by { |(k, _), i| [k.nil? ? 1 : 0, k, i] }
             .drop(17).take(37).flat_map { |(k, s), _| [s, k] }.map(&str)
  q(out, "TI", "#{with} SELECT DISTINCT s,k FROM c ORDER BY k LIMIT 37 OFFSET 17", tied)
  q(out, "TI", "SELECT s,k FROM t GROUP BY s,k ORDER BY k,min(id) LIMIT 37 OFFSET 17", tied)
  # A filtered bare producer reorders columns and repeats a nullable text
  # slot. Check the compacted output against conditional aggregates.
  selected = rows.select { |_, k, _, v| k.nil? || (v && v >= 0) }
  tags = selected.filter_map { |_, _, s, _| s }
  expected = [selected.length, tags.length, *tags.minmax, selected.sum(&:first)].map(&str)
  pred = "k IS NULL OR v>=0"
  q(out, "IITTI", "SELECT count(CASE WHEN #{pred} THEN 1 END),count(CASE WHEN #{pred} THEN s END),min(CASE WHEN #{pred} THEN s END),max(CASE WHEN #{pred} THEN s END),sum(CASE WHEN #{pred} THEN id END) FROM t", expected)
  q(out, "IITTI", "WITH c AS MATERIALIZED (SELECT s,id,s AS dup FROM t WHERE #{pred}) SELECT count(*),count(dup),min(s),max(dup),sum(id) FROM c", expected)
  q(out, "II", "SELECT min(z),max(z) FROM (SELECT z*2 AS z FROM (#{body}) d WHERE z>0) f",
    positive.minmax.map { |v| (2 * v).to_s })
  q(out, "I", "SELECT count(*) FROM t WHERE id IN (#{body})", [products.uniq.count { |v| v.between?(0, rows.length - 1) }.to_s])
  # Repeat every nullable rank and both outliers. Check the secondary
  # order of copies against the expression sorter across a wider range.
  stmt(out, "INSERT INTO t SELECT id+#{rows.length},k,s,v FROM t")
  copies = rows.flat_map { |id, k,| [[id, k], [id + rows.length, k]] }
  tail = copies.sort_by { |id, k| [k.nil? ? 0 : 1, k.to_i, -id] }.last(40).map { |row| row.first.to_s }
  ["k", "k+0"].each do |key|
    q(out, "I", "WITH d AS MATERIALIZED (SELECT id,k FROM t) SELECT id FROM d ORDER BY #{key} NULLS FIRST,id DESC OFFSET #{copies.length - 40}", tail)
  end
  out.join("\n") + "\n"
end

# The row constructor keeps the reference on the ordinary path. Compare
# a direct fold and an independent arithmetic expression. Vary callback
# NULLs independently across arguments, including exact wide integers,
# constants and partial windows after selection.
def gen_host_fold(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
           query.select query.group_by query.group_by_expr query.where_eq query.order_by
           query.order_by_expr query.aggregates query.aggregate_filter query.comparison_order expr.arithmetic
           expr.case query.logical_connectives query.is_null types.composite
           host.types host.lane_kernels host.class_lanes types.i32 types.i64 types.boolean types.decimal
           types.f32 types.f64 cast.string_literal cast.explicit
           null.three_valued resource.cost_limit resource.query_memory]
  req += %w[query.derived_table query.table_alias query.cte query.order_by_pk_scan query.order_by_keys query.limit query.offset types.i16]
  req += %w[host.type_codecs types.text types.bytea ddl.secondary_index maintenance.analyze]
  req += %w[query.join_left query.hash_join query.index_nested_loop query.qualified_column query.aggregate_distinct
            query.subquery_exists query.subquery_correlated query.correlated_pushdown]
  out = header(seed, req, "host kernels over direct and projected inputs")
  out.insert(-2, "# load-extension: layouts")
  stmt(out, "CREATE TABLE t(id i32 PRIMARY KEY, k i32, v i64, f flag, keep bool)")
  rows = Array.new(820) do |i|
    v = [nil, 9_007_199_254_740_993, -9_007_199_254_740_993, rng.rand(-100..100)].sample(random: rng)
    [i, rng.rand(7).zero? ? nil : rng.rand(-5..5), v,
     [false, true, nil].sample(random: rng), [nil, false, true, true].sample(random: rng)]
  end
  rows.each_slice(128) do |batch|
    tuples = batch.map do |i, k, v, flag, keep|
      f = flag.nil? ? "NULL" : flag ? "'yes'" : "'no'"
      "(#{i},#{k || 'NULL'},#{v || 'NULL'},#{f},#{keep.nil? ? 'NULL' : keep})"
    end
    stmt(out, "INSERT INTO t VALUES #{tuples.join(',')}")
  end
  expected = [true, false, nil].flat_map do |flag|
    members = rows.select { |r| r[4] && r[3] == flag }
    next [] if members.empty?
    products = members.filter_map { |_, k, v, *| k * v if k && v }
    scaled = members.filter_map { |_, _, v, *| 3 * v if v }
    integers = members.filter_map { |row| row[1] }
    key = flag.nil? ? "NULL" : flag ? "no" : "yes"
    [key, members.size.to_s, products.empty? ? "NULL" : products.sum.to_s,
     scaled.empty? ? "NULL" : scaled.sum.to_s, integers.empty? ? "NULL" : integers.sum.to_s]
  end
  ["sum(lane_scale(v,k)),sum(lane_scale(v,3)),sum(k)",
   "sum(lane_scale(v,k))#{ROW_FOLD_FILTER},sum(lane_scale(v,3))#{ROW_FOLD_FILTER},sum(k)#{ROW_FOLD_FILTER}",
   "sum(v*k),sum(v*3),sum(k)"].each do |expr|
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "TITTI", "SELECT lane_flag_not(f),count(*),#{expr} FROM t WHERE keep " \
      "GROUP BY lane_flag_not(f) ORDER BY lane_flag_not(f)", expected)
  end
  # Independent compacted lanes, nested arithmetic and an ordinary
  # column. The right lane can have a value when the left one is NULL.
  factor = rng.rand(-4..4)
  expected = [false, true, nil].filter_map do |flag|
    selected = rows.select { |r| r[4] && r[3] == flag }
    next if selected.empty?
    values = selected.filter_map { |id, k, v, *| (v * k - v * 2) * factor + id if k && v }
    key = flag.nil? ? "NULL" : flag ? "yes" : "no"
    [key, values.size.to_s, values.empty? ? "NULL" : values.sum.to_s]
  end
  composed = "(lane_scale(v,k)-lane_scale(v,2))*#{factor}+id"
  [[composed, ""], [composed, ROW_FOLD_FILTER], ["v*(k-2)*#{factor}+id", ""]].each do |expr, filter|
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "TIT", "SELECT f,count(#{expr})#{filter},sum(#{expr})#{filter} FROM t " \
      "WHERE keep GROUP BY f ORDER BY f", expected)
  end
  # Vary the selection on a nullable argument. Compare applying it before
  # compaction to an aggregate FILTER and a plain arithmetic expression.
  cutoff = rng.rand(-5..6)
  products = rows.filter_map { |_, k, v, *| v * k if k && k < cutoff && v }
  totals = [products, products.map { |v| v + 1 }].map { |vs| vs.empty? ? "NULL" : vs.sum.to_s }
  pred = "k<#{cutoff}"
  # A strict lane compacts only present pairs. Check both a lone
  # reduction and multiple consumers against an independent FILTER
  # schedule and arithmetic on the original columns.
  extrema = [products.min, products.max].map { |x| x.nil? ? "NULL" : x.to_s }
  [["lane_scale(v,k)", false], ["v*k", false], ["lane_scale(v,k)", true]].each do |expr, filtered|
    filter = filtered ? " FILTER (WHERE #{pred})" : ""
    from = filtered ? " FROM t" : " FROM t WHERE #{pred}"
    out << "# max_cost: 20000"
    q(out, "T", "SELECT sum(#{expr})#{filter}#{from}", [totals.first])
    stats = %w[count sum min max].map { |op| "#{op}(#{expr})#{filter}" }
    out << "# max_cost: 80000"
    q(out, "ITII", "SELECT #{stats.join(',')}#{from}", [products.size.to_s, totals.first, *extrema])
  end
  # Compact the same callback under disjoint selections. A later
  # projection sees only the survivors of a reverse, limited scan.
  # Compare both producer forms to arithmetic on the row path.
  source = "SELECT v AS x,id,k AS g FROM t ORDER BY id DESC LIMIT 751 OFFSET 17"
  selected = rows.reverse.drop(17).take(751).select { |id,| id > 99 }
  [true, false].each do |grouped|
    groups = grouped ? selected.group_by { |r| r[1] }.sort_by { |k,| [k.nil? ? 1 : 0, k] } : [[nil, selected]]
    expected = groups.flat_map do |key, members|
      xs = members.filter_map { |r| r[2] if r[2] && !r[2].zero? }
      sums = xs.partition(&:positive?).map { |part| part.empty? ? nil : part.sum * 3 }
      values = [members.size, *sums,
                members.count { |_, k, v, *| k && k < cutoff && v }]
      values.unshift(key) if grouped
      values.map { |v| v.nil? ? "NULL" : v.to_s }
    end
    [["NOT MATERIALIZED", "lane_scale(v,3)", "lane_scale(v,k)", ""],
     ["MATERIALIZED", "lane_scale(v,3)", "lane_scale(v,k)", ""],
     ["MATERIALIZED", "v*3", "v*k", ROW_FOLD_FILTER]].each do |mode, scaled, product, guard|
      sql = "WITH p AS #{mode} (#{source}) SELECT #{'k,' if grouped}count(*)#{guard}," \
            "sum(#{scaled}) FILTER (WHERE v>0),sum(#{scaled}) FILTER (WHERE v<0)," \
            "count(#{product}) FILTER (WHERE #{pred}) FROM (SELECT g AS k,x AS v FROM p WHERE id>99) d"
      sql += " GROUP BY k ORDER BY k" if grouped
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, grouped ? "IITTI" : "ITTI", sql, expected)
    end
  end
  # Two nonadjacent uses of each tuple. A NULL k must remove a row
  # from (v,k) without removing it from (v,id). All products fit i64.
  active = rows.select(&:last)
  # A lower bound can start a gather in the middle of a bitmap word.
  starts = [1, 7, 8, 31, 32, 63, 64, 65, 127, 255, 256, 257]
  start = starts[seed % starts.size]
  [["keep", active], ["id>=#{start}", rows.drop(start)]].each do |predicate, selected|
    by_key = selected.filter_map { |_, k, v, *| v * k if k && v }
    by_id = selected.filter_map { |id, _, v, *| v * id if v }
    answers = [by_key.size, by_id.size, by_key.min, by_id.max].map { |v| v.nil? ? "NULL" : v.to_s }
    [["lane_scale(v,k)", "lane_scale(v,id)", false],
     ["lane_scale(v,k)", "lane_scale(v,id)", true],
     ["v*k", "v*id", false]].each do |x, y, filtered|
      ops = ["count(#{x})", "count(#{y})", "min(#{x})", "max(#{y})"]
      ops.map! { |op| "#{op} FILTER (WHERE #{predicate})" } if filtered
      out << "# max_cost: 80000"
      where = filtered ? "" : " WHERE #{predicate}"
      q(out, "IIII", "SELECT #{ops.join(',')} FROM t#{where}", answers)
    end
  end
  # Direct and composed consumers of the same tuple share a grouped
  # window. A NULL group key leaves every strict result absent.
  grouped = active.group_by { |r| r[1] }
  answers = grouped.keys.sort_by { |k| [k.nil? ? 1 : 0, k] }.flat_map do |k|
    values = grouped[k].filter_map { |_, _, v, *| v * k if v && k }
    total = values.sum { |v| v + k } unless values.empty?
    [k, values.size, total, *values.minmax].map { |v| v.nil? ? "NULL" : v.to_s }
  end
  [["lane_scale(v,k)", ""], ["lane_scale(v,k)", ROW_FOLD_FILTER], ["v*k", ""]].each do |x, filter|
    aggs = ["count(#{x})", "sum((#{x})+k)", "min(#{x})", "max(#{x})"].map { |op| op + filter }
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "IITII", "SELECT k,#{aggs.join(',')} FROM t WHERE keep GROUP BY k ORDER BY k", answers)
  end
  # Stop on either side of a scan checkpoint. Compare a combined debit
  # over non-null inputs to a separate aggregate FILTER and plain SQL.
  stop = [255, 256, 257, 511, 512, 513, 819].sample(random: rng)
  # Reordering the operands of a product must not lose an intermediate
  # width, change the sign of a remainder, or skip a selected NULL.
  # Ruby % rounds toward the divisor. SQL truncates toward zero.
  factor = [-997, -1, 0, 1, 997].sample(random: rng)
  divisor = [-97, -1, 1, 97].sample(random: rng)
  rem = ->(x) { x.negative? ? -(x.abs % divisor.abs) : x % divisor.abs }
  terms = rows.take(stop).filter_map do |id, k, v, *|
    rem.call(v * k) - rem.call(id * factor) if v && k
  end
  answers = [terms.size, terms.sum, terms.min, terms.max].map(&:to_s)
  ["v*k", "k*v", "lane_scale(v,k)"].each_with_index do |product, i|
    expr = "((#{product})%((#{divisor})::i64)) - ((id*(#{factor})::i64)%((#{divisor})::i64))"
    aggs = %w[count sum min max].map do |fn|
      "#{fn}(#{expr})" + (i == 1 ? ROW_FOLD_FILTER : "")
    end
    out << "# max_cost: 100000" << "# max_query_memory_bytes: 1048576"
    q(out, "ITII", "SELECT #{aggs.join(',')} FROM t WHERE id<#{stop}", answers)
  end
  # Revisit small signed keys and sparse wide keys, including NULL.
  # The two lanes compact differently. An empty sum still makes a group.
  %w[k v].each_with_index do |key, j|
    groups = rows.take(stop).group_by { |r| r[j + 1] }
    expected = groups.keys.sort_by { |x| [x.nil? ? 1 : 0, x] }.flat_map do |x|
      members = groups.fetch(x)
      count = members.count { |_, _, v, *| v }
      terms = members.filter_map { |id, k, v, *| v * k + id if v && k }
      [x.nil? ? "NULL" : x.to_s, count.to_s, terms.empty? ? "NULL" : terms.sum.to_s]
    end
    [["lane_scale(v,2)", "lane_scale(v,k)", ""],
     ["lane_scale(v,2)", "lane_scale(v,k)", ROW_FOLD_FILTER],
     ["v*2", "v*k", ""]].each do |first, second, filter|
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, "IIT", "SELECT #{key},count(#{first})#{filter},sum(#{second}+id)#{filter} " \
        "FROM t WHERE id<#{stop} GROUP BY #{key} ORDER BY #{key}", expected)
    end
  end
  sum = stop.times.sum { |i| i * 2 + 1 }
  [["lane_scale(2::i64,id)", false], ["lane_scale(2::i64,id)", true], ["id::i64*2", false]].each do |x, filtered|
    filter = filtered ? " FILTER (WHERE id<#{stop})" : ""
    where = filtered ? "" : " WHERE id<#{stop}"
    out << "# max_cost: 20000"
    q(out, "IT", "SELECT count(#{x})#{filter},sum(#{x}+1)#{filter} FROM t#{where}", [stop.to_s, sum.to_s])
  end
  # Fixed operator and callback costs can share one debit in the direct
  # form. Vary strict NULLs and compare to a separately filtered fold.
  chain = "(((lane_scale(v,k)+v)*3-v)/2+v)"
  ["count(#{chain}) FROM t WHERE #{pred}",
   "count(#{chain}) FILTER (WHERE #{pred}) FROM t",
   "count(v*k) FROM t WHERE #{pred}"].each do |expr|
    out << "# max_cost: 20000"
    q(out, "I", "SELECT #{expr}", [products.size.to_s])
  end
  [["lane_scale(v,k)", false], ["v*k", false], ["lane_scale(v,k)", true]].each do |expr, filter|
    ops = ["count(#{expr})", "sum(#{expr})", "sum((#{expr})+1)"]
    ops.map! { |op| "#{op} FILTER (WHERE #{pred})" } if filter
    sql = "SELECT #{ops.join(',')} FROM t"
    sql += " WHERE #{pred}" unless filter
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "ITT", sql, [products.size.to_s, *totals])
  end
  # Both floating widths must agree on the partition, including signed
  # zero. Give each bucket a unique binary key with embedded zeros and
  # high bytes. Reversing its bytes must preserve the same partition.
  stmt(out, "CREATE TABLE readings(id i32 PRIMARY KEY, c celsius, k kelvin, bucket i32, h hex8, d decimal, m money2)")
  domain = [nil, "-0", "0", "12.5", "-1.5", "0.5", "42"]
  readings = Array.new(256) do |i|
    value = domain.sample(random: rng)
    [i, value, domain.index(value == "-0" ? "0" : value)]
  end
  readings.each_slice(128) do |batch|
    tuples = batch.map do |i, value, bucket|
      v = value ? "'#{value}'" : "NULL"
      h = value ? format("'ff00%08x0080'", bucket) : "NULL"
      # Vary the scale without changing the partition, including zero.
      decimal = value ? format("%.*f", 1 + i % 2, value.to_f) : "NULL"
      money = value ? "'#{decimal}'" : "NULL"
      "(#{i},#{v},#{v},#{bucket},#{h},#{decimal},#{money})"
    end
    stmt(out, "INSERT INTO readings VALUES #{tuples.join(',')}")
  end
  sums = readings.group_by(&:last).values.map { |group| group.sum(&:first) }.sort.map(&:to_s)
  %w[c k bucket h lane_flip(h) d m].each do |key|
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "I", "SELECT sum(id) FROM readings GROUP BY #{key} ORDER BY sum(id)", sums)
  end
  # Power-of-two divisors make each quotient and sum exact. Rejected
  # rows have a zero divisor. Surviving rows have independent NULLs
  # and one group that accepts no inputs at all.
  stmt(out, "CREATE TABLE ratios(id i32 PRIMARY KEY, k i32, x f32, y f64, keep bool, spaced i64, z f64, w i32, o ord16)")
  samples = Array.new(821) do |id|
    k = [nil, -1, 0, 1, 2].sample(random: rng)
    x = k == 2 || rng.rand(7).zero? ? nil : rng.rand(-64..64)
    keep = rng.rand(5) != 0
    y = keep ? [nil, -8, -2, 1, 2, 4].sample(random: rng) : 0
    [id, k, x, y, keep]
  end
  # Preserve the partition and sort order, including NULL, but put
  # all key differences above the low 32 bits of a wide integer.
  spaced = ->(k) { k && 9_007_199_254_740_993 + (k << 32) }
  other = ->(id) { id % 3 == 0 ? nil : 4 }
  bucket = ->(id) { id % 7 == 0 ? nil : id % 3 }
  samples.each_slice(128) do |chunk|
    tuples = chunk.map do |row|
      host = row[1] && "'##{row[1]}'"
      slots = [spaced.call(row[1]), other.call(row.first), bucket.call(row.first), host]
      "(#{(row + slots).map { |v| v.nil? ? 'NULL' : v }.join(',')})"
    end
    stmt(out, "INSERT INTO ratios VALUES #{tuples.join(',')}")
  end
  # Rows outside keep have zero divisors. Filter before dispatch, but
  # retain every group for the unfiltered count. The overlapping call
  # additionally rejects the NULL bucket and a varying subset of keys.
  prefix = samples.take(stop)
  [nil, "k"].each do |key|
    groups = prefix.group_by { |r| r[1] if key }
    expected = groups.keys.sort_by { |k| [k.nil? ? 1 : 0, k] }.flat_map do |k|
      members = groups.fetch(k)
      kept = members.filter_map { |_, _, x, y, keep| x.fdiv(y) if keep && x && y }
      subset = members.filter_map { |_, g, x, y, keep| x.fdiv(y) if keep && g && g < cutoff && x && y }
      values = [members.size, kept.empty? ? nil : kept.sum, subset.size, subset.empty? ? nil : subset.sum]
      values.unshift(k) if key
      values.map { |v| v.nil? ? "NULL" : v.to_s }
    end
    selected = "keep AND k<#{cutoff}"
    filtered = ["lane_ratio(x,y)", "x::f64/y"].map do |r|
      "count(*),sum(#{r}) FILTER (WHERE keep),count(#{r}) FILTER (WHERE #{selected}),sum(#{r}) FILTER (WHERE #{selected})"
    end
    guarded = "CASE WHEN #{selected} THEN x::f64/y END"
    reference = "count(*)#{ROW_FOLD_FILTER},sum(CASE WHEN keep THEN x::f64/y END),count(#{guarded}),sum(#{guarded})"
    [*filtered, reference].each do |expr|
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      sql = "SELECT #{'k,' if key}#{expr} FROM ratios WHERE id<#{stop}"
      sql += " GROUP BY k ORDER BY k" if key
      q(out, key ? "IIRIR" : "IRIR", sql, expected)
    end
  end
  kept = samples.select(&:last)
  # Reverse the input ordinals. The extra column is unused, and a
  # NULL second key must not suppress the other operands. Use the
  # original integers as an independent reference for the host input.
  [true, false].each do |grouped|
    groups = kept.group_by { |id, k, *| grouped ? [k, bucket.call(id)] : [] }
    expected = groups.sort_by { |keys,| keys.map { |k| k || 9 } }.flat_map do |keys, members|
      integers = members.filter_map { |_, k, *| k }
      ratios = members.filter_map { |_, _, x, y, _| x.fdiv(y) if x && y }
      [*keys, members.size, integers.empty? ? nil : integers.sum { |k| spaced.call(k) * 3 },
       ratios.empty? ? nil : ratios.sum, integers.empty? ? nil : -integers.sum,
       members.count { |r| r[2] }].map { |v| v.nil? ? "NULL" : v.to_s }
    end
    source = "SELECT y AS d,w,o,x AS f,spaced AS v,k,z FROM ratios WHERE keep"
    [["NOT MATERIALIZED", "lane_scale(v,3)", "lane_ratio(x,y)", "lane_ord(o)", ""],
     ["MATERIALIZED", "lane_scale(v,3)", "lane_ratio(x,y)", "lane_ord(o)", ""],
     ["MATERIALIZED", "v*3", "x::f64/y", "-k", ROW_FOLD_FILTER]].each do |mode, product, ratio, narrow, guard|
      sql = "WITH p AS #{mode} (#{source}) SELECT #{'k,w,' if grouped}count(*)#{guard}," \
            "sum(#{product}),sum(#{ratio}),sum(#{narrow}),count(x) " \
            "FROM (SELECT k,v,f AS x,o,w,d AS y,z FROM p) q"
      sql += " GROUP BY k,w ORDER BY k,w" if grouped
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, grouped ? "IIITRII" : "ITRII", sql, expected)
    end
  end
  [nil, "k", "spaced"].each do |key|
    grouped = !key.nil?
    groups = kept.group_by { |r| r[1] if grouped }
    # Interleave two repeated divisions with different compact positions.
    # Create groups before skipping NULL inputs, including the empty group.
    compact = []
    direct = []
    answers = groups.keys.sort_by { |k| [k.nil? ? 1 : 0, k] }.flat_map do |k|
      inputs = groups[k].select { |_, _, x, y, _| x && y }
      ratios = inputs.map { |_, _, x, y, _| x.fdiv(y) }
      second = groups[k].filter_map { |id, _, x, _, _| x.fdiv(other.call(id)) if x && other.call(id) }
      # (x / y) * y + x with exact intermediates.
      total = inputs.empty? ? nil : inputs.sum { |r| 2 * r[2] }
      sum = ratios.empty? ? nil : ratios.sum
      group_key = key == "spaced" ? spaced.call(k) : k
      compact << group_key if grouped
      compact.concat([ratios.size, second.size, sum, second.empty? ? nil : second.sum])
      values = [ratios.size, sum, sum&.fdiv(ratios.size), *ratios.minmax, total]
      values.unshift(group_key) if grouped
      rendered = values.map { |v| v.nil? ? "NULL" : v.to_s }
      direct.concat(rendered[0...-1]) if grouped
      rendered
    end
    expected = compact.map { |v| v.nil? ? "NULL" : v.to_s }
    [["x::f64/y", "x::f64/z", ""], ["lane_ratio(x,y)", "lane_ratio(x,z)", ""],
     ["lane_ratio(x,y)", "lane_ratio(x,z)", ROW_FOLD_FILTER]].each do |a, b, filter|
      aggs = %w[count sum].product([a, b]).map { |op, ratio| "#{op}(#{ratio})#{filter}" }
      sql = "SELECT #{key + ',' if grouped}#{aggs.join(',')} FROM ratios WHERE keep"
      sql += " GROUP BY #{key} ORDER BY #{key}" if grouped
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, grouped ? "IIIRR" : "IIRR", sql, expected)
    end
    [["x::f64/y", ""], ["lane_ratio(x,y)", ""], ["x/y", ROW_FOLD_FILTER]].each do |ratio, filter|
      aggs = %w[count sum avg min max].map { |op| "#{op}(#{ratio})#{filter}" }
      # Run direct transitions alone as well as beside an expression
      # which may require a different, row-ordered transition loop.
      if grouped
        out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
        q(out, "IIRRRR", "SELECT #{key},#{aggs.join(',')} FROM ratios WHERE keep GROUP BY #{key} ORDER BY #{key}", direct)
      end
      aggs << "sum((#{ratio})*y+x::f64)#{filter}"
      sql = "SELECT #{key + ',' if grouped}#{aggs.join(',')} FROM ratios WHERE keep"
      sql += " GROUP BY #{key} ORDER BY #{key}" if grouped
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, grouped ? "IIRRRRR" : "IRRRRR", sql, answers)
    end
  end
  # Vary body lengths, null masks and repeated values independently.
  # Move an alias and the selection across the materialization fence.
  # A guarded row fold reads the original table as an independent route.
  stmt(out, "CREATE TABLE packets(id i32 PRIMARY KEY,v i64,t label,b rawbytes,s text,d numeric(12,2))")
  cents = ->(x) { x ? format("%s%d.%02d", x.negative? ? "-" : "", x.abs / 100, x.abs % 100) : "NULL" }
  packets = Array.new(531) do |i|
    [i, rng.rand(-30..30), [nil, "", "é", "éa", "aa", "a" * 79].sample(random: rng),
     [nil, "", "00", "00ff", "ff00", "00" * 67].sample(random: rng),
     [nil, "", "ab", "漢"].sample(random: rng), [nil, 0, -1, 1, -5234567, 5234567].sample(random: rng)]
  end
  packets.each_slice(128) do |chunk|
    values = chunk.map do |i, v, t, b, s, d|
      "(#{i},#{v},#{t ? "'#{t}'" : 'NULL'},#{b ? "'\\x#{b}'" : 'NULL'},#{s ? "'#{s}'" : 'NULL'},#{cents.call(d)})"
    end
    stmt(out, "INSERT INTO packets VALUES #{values.join(',')}")
  end
  start = rng.rand(17..179)
  %w[t b].each_with_index do |key, pos|
    groups = packets.drop(start).group_by { |row| row[2 + pos] }
    expected = groups.values.map do |rows|
      [rows.sum(&:first), rows.count { |r| r[2] }, rows.count { |r| r[3] }, rows.sum { |r| r[1] * 3 }]
    end.sort.flatten.map(&:to_s)
    [["SELECT id,v,t,b,t AS a FROM packets WHERE id>=#{start}", "p"],
     ["SELECT b,t,v,id FROM packets", "(SELECT id,v,t,b,t AS a,t AS spare FROM p WHERE id>=#{start}) q"]].each do |body, reader|
      sql = "WITH p AS MATERIALIZED (#{body}) SELECT sum(id),count(a),count(b),sum(lane_scale(v,3)) " \
            "FROM #{reader} GROUP BY #{key} ORDER BY sum(id),count(a),count(b),sum(lane_scale(v,3))"
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, "IIIT", sql, expected)
    end
    sql = "SELECT sum(id),count(t)#{ROW_FOLD_FILTER},count(b),sum(v*3) FROM packets WHERE id>=#{start} " \
          "GROUP BY #{key} ORDER BY sum(id),count(t)#{ROW_FOLD_FILTER},count(b),sum(v*3)"
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "IIIT", sql, expected)
  end
  # Hex strings sort in byte order. Use integer cents for both the
  # partition and the sum, including zero and the all-NULL partition.
  by_tuple = packets.drop(start).group_by { |row| row.last(3) }
  expected = by_tuple.keys.sort_by { |ks| ks.map { |v| [v.nil? ? 1 : 0, v] } }.flat_map do |keys|
    members = by_tuple.fetch(keys)
    totals = members.map(&:last).compact
    [members.sum(&:first), *[2, 3, 4, 5].map { |i| members.count { |r| r[i] } },
     members.sum { |r| r[1] * 3 }, cents.call(totals.empty? ? nil : totals.sum)]
  end.map(&:to_s)
  ["WITH p AS MATERIALIZED (SELECT d,t,b,v,s,id FROM packets) " \
   "SELECT sum(id),count(t),count(b),count(u),count(d),sum(lane_scale(v,3)),sum(z) " \
   "FROM (SELECT id,t,b,v,s,s AS u,d,d AS z,t AS spare FROM p WHERE id>=#{start}) q",
   "SELECT sum(id),count(t)#{ROW_FOLD_FILTER},count(b),count(s),count(d),sum(v*3),sum(d) " \
   "FROM packets WHERE id>=#{start}"].each do |sql|
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "IIIIITD", "#{sql} GROUP BY b,s,d ORDER BY b,s,d", expected)
  end
  host_payload_join(out, packets, rng.dup)
  host_key_join(out, packets)

  # A selected argument, an unfiltered count and a decimal extremum
  # share a computed key. Move the argument across a CTE boundary.
  buckets = rng.rand(2..11)
  expected = packets.group_by { |row| row.first % buckets }.sort.flat_map do |key, members|
    amounts = members.map(&:last).compact
    selected = members.filter_map { |id, v, _, _, _, d| (v * 2 + id) * 3 if d && d >= 0 }
    [key, selected.empty? ? "NULL" : selected.sum, members.count { |r| r[2] },
     members.count { |r| r[4] }, cents.call(amounts.max)]
  end.map(&:to_s)
  ["SELECT id%#{buckets},sum(lane_scale(v*2+id,3)) FILTER (WHERE d>=0),count(t),count(s),max(d) FROM packets",
   "WITH p AS MATERIALIZED (SELECT v*2+id AS u,id,s,d,t FROM packets) " \
   "SELECT id%#{buckets},sum(lane_scale(u,3)) FILTER (WHERE d>=0),count(t),count(s),max(d) FROM p",
   "SELECT id%#{buckets},sum(CASE WHEN d>=0 THEN (v*2+id)*3 END),count(t)#{ROW_FOLD_FILTER},count(s),max(d) FROM packets"].each do |sql|
    out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
    q(out, "ITIID", "#{sql} GROUP BY id%#{buckets} ORDER BY id%#{buckets}", expected)
  end

  # Cross the same computed callback, grouping key and independent
  # selections with two index layouts and the unindexed table. Vary
  # NULLs, the range boundary, residual predicate and fetch order.
  # The wider ranges cross a 256-position gather boundary.
  stmt(out, "CREATE TABLE hits(id i32 PRIMARY KEY,k i32,v i64)")
  input = Array.new(4099) do |i|
    [i, i % 101 == 0 ? nil : i * 37 % 257, rng.rand(9).zero? ? nil : rng.rand(-400..400)]
  end
  input.each_slice(128) do |chunk|
    stmt(out, "INSERT INTO hits VALUES " + chunk.map { |i, k, v| "(#{i},#{k || 'NULL'},#{v || 'NULL'})" }.join(","))
  end
  cutoff = rng.rand(234..253)
  lower = rng.rand(-396..-310)
  step = rng.rand(2..6)
  kept = input.select { |_, k, v| k && k >= cutoff && v && v > lower }
  expected = kept.group_by { |_, k, _| k % step }.sort.flat_map do |key, rows|
    parts = rows.filter_map { |_, k, v| (v * 2 + k) * 3 if v > 0 }
    [key, parts.empty? ? "NULL" : parts.sum, rows.count { |_, _, v| v < 0 }, rows.size]
  end.map(&:to_s)
  fold = "SELECT k%#{step},sum(lane_scale(v*2+k,3)) FILTER (WHERE v>0)," \
         "count(v) FILTER (WHERE v<0),count(*)"
  selection = "FROM hits WHERE k>=#{cutoff} AND v>#{lower}"
  # Probe the same duplicates before and after building the index. Some
  # probes have no key or no candidate. Others reject the candidate with
  # the same ID. Zero, one and many matches all contribute to the fold.
  stmt(out, "CREATE TABLE probes(id i32 PRIMARY KEY,k i32,v i64)")
  probes = input.take(rng.rand(38..67)).map do |id, k, v|
    [id, id % 7 == 0 ? nil : id % 5 == 0 ? 500 : k, v]
  end
  stmt(out, "INSERT INTO probes VALUES " + probes.map { |i, k, v| "(#{i},#{k || 'NULL'},#{v || 'NULL'})" }.join(","))
  stmt(out, "ANALYZE probes")
  by_key = input.group_by { |_, k, _| k }
  by_key.delete(nil)
  [nil, "k", "k,v"].each do |index|
    if index
      stmt(out, "CREATE INDEX #{index == 'k' ? 'hit_k' : 'hit_kv'} ON hits(#{index})")
      stmt(out, "ANALYZE hits")
    end
    ref = "SELECT k%#{step},sum(CASE WHEN v>0 THEN (v*2+k)*3 END),count(CASE WHEN v<0 THEN v END)," \
          "count(*)#{ROW_FOLD_FILTER} FROM hits WHERE k+0>=#{cutoff} AND v>#{lower}"
    queries = ["#{fold} #{selection}", ref]
    queries << "WITH p AS MATERIALIZED (SELECT v,k #{selection}) #{fold} FROM p" unless index
    queries.each do |text|
      out << "# max_cost: 80000" << "# max_query_memory_bytes: 1048576"
      q(out, "ITII", "#{text} GROUP BY k%#{step} ORDER BY k%#{step}", expected)
    end
    next if index == "k,v"
    host_join_fold(out, probes, by_key, step)
  end
  out.join("\n") + "\n"
end

def host_key_join(out, packets)
  # Evaluate a composite LEFT JOIN in Ruby, including the missing
  # position when the only candidate is rejected by the residual.
  by_key = packets.group_by { |r| r[2, 2] }
  expected = by_key.flat_map do |key, group|
    pairs = group.flat_map do |p|
      hits = key.include?(nil) ? [] : group.reject { |q| q.first == p.first }
      hits.empty? ? [[p, nil]] : hits.map { |q| [p, q] }
    end
    values = pairs.filter_map { |p, q| (p[1] + q[1]) * 3 if q && p[1].positive? }
    [pairs.size, pairs.count(&:last), values.empty? ? "NULL" : values.sum]
  end.map(&:to_s)
  src = "FROM packets p LEFT JOIN packets q ON p.t=q.t AND p.b=q.b AND p.id<>q.id"
  direct = "SELECT count(*),count(q.b),sum(lane_scale(p.v+q.v,3)) FILTER (WHERE p.v>0) " \
           "#{src} GROUP BY p.t,p.b"
  owned = "WITH x AS MATERIALIZED (SELECT q.b AS z,p.t,p.v,p.b,q.v AS w #{src}) " \
          "SELECT count(*),count(z),sum(lane_scale(v+w,3)) FILTER (WHERE v>0) FROM x GROUP BY t,b"
  ref = "SELECT count(*)#{ROW_FOLD_FILTER},count(q.b),sum(CASE WHEN p.v>0 THEN (p.v+q.v)*3 END) " \
        "#{src} GROUP BY p.t,p.b"
  [direct, owned, ref].each do |sql|
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 16777216"
    out << "query IIT rowsort" << sql << "----"
    out.concat(expected) << ""
  end
end

def host_payload_join(out, packets, rng)
  # Compare four independent payload slots through a fanout and a
  # permutation. Hex strings partition identically to the decoded bytes.
  stmt(out, "CREATE TABLE tags(id i32 PRIMARY KEY,k i32,w i64,s text,b bytea)")
  tags = Array.new(180) do |i|
    [i, rng.rand(144), rng.rand(-30..30), [nil, "", "a", "aa", "漢"].sample(random: rng),
     [nil, "", "00", "0000", "00ff", "ff00"].sample(random: rng)]
  end
  # A guaranteed fanout with distinct text states followed by a miss.
  [nil, "", "漢"].each { |s| tags << [tags.size, 144, 1, s, nil] }
  tags.each_slice(100) do |chunk|
    tuples = chunk.map do |i, k, w, s, b|
      "(#{i},#{k},#{w},#{s ? "'#{s}'" : 'NULL'},#{b ? "'\\x#{b}'" : 'NULL'})"
    end
    stmt(out, "INSERT INTO tags VALUES #{tuples.join(',')}")
  end
  by_key = tags.group_by { |r| r[1] }
  pairs = packets.flat_map do |id, v, label, raw, *|
    by_key.fetch(id, [[nil] * 5]).map { |_, _, w, s, b| [label, raw, s, b, v, w] }
  end
  expected = pairs.group_by { |r| r.take(4) }.values.flat_map do |group|
    values = group.filter_map { |r| (r[4] + r[5]) * 3 if r[4].positive? && r[5] }
    [group.size, *4.times.map { |i| group.count { |r| r[i] } }, values.empty? ? "NULL" : values.sum]
  end.map(&:to_s)
  src = "FROM packets p LEFT JOIN tags a ON p.id=a.k"
  keys = "GROUP BY p.t,p.b,a.s,a.b"
  counts = "count(p.t),count(p.b),count(a.s),count(a.b)"
  scaled = "sum(lane_scale(p.v+a.w,3)) FILTER (WHERE p.v>0)"
  direct = "SELECT count(*),#{counts},#{scaled} #{src} #{keys}"
  owned = "WITH x AS MATERIALIZED (SELECT a.b AS z,p.v,p.b,a.s,p.t,a.w,p.t AS again #{src}) " \
          "SELECT count(*),count(again),count(b),count(s),count(z)," \
          "sum(lane_scale(v+w,3)) FILTER (WHERE v>0) FROM x GROUP BY t,b,s,z"
  ref = "SELECT count(*)#{ROW_FOLD_FILTER},#{counts},sum(CASE WHEN p.v>0 THEN (p.v+a.w)*3 END) #{src} #{keys}"
  [direct, owned, ref].each do |sql|
    out << "# max_cost: 200000" << "# max_query_memory_bytes: 4194304"
    out << "query IIIIIT rowsort" << sql << "----"
    out.concat(expected) << ""
  end

  # The secondary probe must preserve unread siblings during each PK
  # lookup. Compare both payloads against a join with computed keys.
  stmt(out, "CREATE INDEX tags_k ON tags(k)")
  stmt(out, "ANALYZE tags")
  expected = (136..145).flat_map do |id|
    hits = by_key.fetch(id, [])
    [id, [hits.size, 1].max, hits.count { |r| r[3] }, hits.count { |r| r[3] == "" },
     hits.count { |r| packets[r.first][4] }]
  end.map(&:to_s)
  [["a.k", "b.id", ""], ["a.k+0+0", "b.id+0+0", ROW_FOLD_FILTER]].each do |secondary, pk, filter|
    sql = "SELECT p.id,count(*)#{filter},count(a.s),count(*) FILTER (WHERE a.s=''),count(b.s) " \
          "FROM packets p LEFT JOIN tags a ON #{secondary}=p.id LEFT JOIN packets b ON #{pk}=a.id " \
          "WHERE p.id>=136 AND p.id<146 GROUP BY p.id ORDER BY p.id"
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "IIIII", sql, expected)
  end

  # The text key dies after the fanout, but each copy of the original
  # id must reach the point probe, even on the NULL-extended row.
  copies = tags.drop(180).flat_map do |id, _, _, s, _|
    hits = tags.count { |row| s && row[3] == s }
    Array.new([hits, 1].max, packets.fetch(id))
  end
  expected = [copies.size, copies.sum { |row| row[1] * 3 }].map(&:to_s)
  [["b.s", "c.id", "lane_scale(c.v,3)", ""],
   ["(b.s||'')", "c.id+0+0", "c.v*3", ROW_FOLD_FILTER]].each do |key, pk, value, filter|
    sql = "SELECT count(*)#{filter},sum(#{value}) FROM tags a LEFT JOIN tags b ON #{key}=a.s " \
          "LEFT JOIN packets c ON #{pk}=a.id WHERE a.id>=180"
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "IT", sql, expected)
  end

  # Adjacent probes can share raw hits or misses. Both ON predicates
  # still depend on this driver and the point result on this sibling.
  # Key 145 misses only tags, 600 misses both, and NULL probes neither.
  stmt(out, "CREATE TABLE repeat_keys(id i32 PRIMARY KEY,k i32,skip_a i32,skip_b i32)")
  keys = [[144, 180, 181], [144, 181, 182], [145, 182, 180], [145, 180, 182],
          [nil, 181, 182], [600, 180, 182], [600, 180, 181], [144, 182, 180], [144, 183, 181]]
  values = keys.each_with_index.map { |(k, a, b), id| "(#{id},#{k || 'NULL'},#{a},#{b})" }
  stmt(out, "INSERT INTO repeat_keys VALUES #{values.join(',')}")
  expected = keys.each_with_index.flat_map do |(k, a, b), id|
    hits = by_key.fetch(k, []).reject { |tag| tag.first == a }
    terms = hits.filter_map { |tag| (packets.fetch(k)[1] + tag.first) * 3 if tag.first != b }
    [id, [hits.size, 1].max, hits.count { |tag| tag[3] }, terms.size, terms.empty? ? "NULL" : terms.sum]
  end.map(&:to_s)
  [["t.k", "p.id", "lane_scale(p.v+t.id,3)", ""],
   ["t.k+0+0", "p.id+0+0", "(p.v+t.id)*3", ROW_FOLD_FILTER]].each do |secondary, pk, value, filter|
    sql = "SELECT r.id,count(*)#{filter},count(t.s),count(p.id),sum(#{value}) FROM repeat_keys r " \
          "LEFT JOIN tags t ON #{secondary}=r.k AND t.id<>r.skip_a " \
          "LEFT JOIN packets p ON #{pk}=r.k AND t.id<>r.skip_b GROUP BY r.id ORDER BY r.id"
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "IIIIT", sql, expected)
  end

  # Wide siblings can share the low bytes of a sparse signed PK without
  # naming a row. Each real hit is rejected once and accepted once.
  stmt(out, "CREATE TABLE sparse_pk(id i32 PRIMARY KEY,w i64)")
  stmt(out, "INSERT INTO sparse_pk SELECT (g-256)*65536,((g-256)*2+3)::i64 FROM generate_series(1,512) g")
  stmt(out, "CREATE TABLE wide_keys(id i32 PRIMARY KEY,k i64,v i64)")
  keys = [-65536, -65536, 0, 0, 65536, 65536, nil, 1, 1, 4_294_967_296, -4_294_967_296]
  values = keys.each_with_index.map { |k, i| "(#{i + 1},#{k || 'NULL'},#{i + 1})" }
  stmt(out, "INSERT INTO wide_keys VALUES #{values.join(',')}")
  expected = keys.each_with_index.flat_map do |k, i|
    w = {-65536 => 1, 0 => 3, 65536 => 5}[k]
    hit = w && w != i + 1
    [i + 1, hit ? (i + 1 + w) * 3 : "NULL", hit ? 1 : 0, 1]
  end.map(&:to_s)
  [["d.id", "lane_scale(s.v+d.w,3)", ""], ["d.id+0+0", "(s.v+d.w)*3", ROW_FOLD_FILTER]].each do |pk, value, filter|
    sql = "SELECT s.id,sum(#{value}),count(d.w),count(*)#{filter} FROM wide_keys s " \
          "LEFT JOIN sparse_pk d ON #{pk}=s.k AND d.w<>s.v GROUP BY s.id ORDER BY s.id"
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "ITII", sql, expected)
  end
end

def host_join_fold(out, probes, by_key, step)
  pairs = probes.flat_map do |id, k, v|
    matches = by_key.fetch(k, []).reject { |i, _, _| i == id }
    matches.empty? ? [[id, v, nil]] : matches.map { |_, _, w| [id, v, w] }
  end
  expected = pairs.group_by { |id, _, _| id % step }.sort.flat_map do |key, group|
    terms = group.filter_map { |_, v, w| (w - v) * 3 if v && v > 0 && w }
    [key, terms.empty? ? "NULL" : terms.sum, group.count { |_, v, w| w && v && v < 0 }, group.size]
  end.map(&:to_s)
  join = "probes s LEFT JOIN hits d ON d.k=s.k AND d.id<>s.id"
  # Each side has its own membership set. Preserve every occurrence
  # for sibling transitions, including the unmatched position. Compare
  # direct membership to a computed key in the ordinary row fold.
  counts = pairs.group_by { |id, _, _| id % step }.sort.flat_map do |key, group|
    hits = group.filter_map(&:last)
    [key, group.map(&:first).uniq.size, hits.uniq.size, hits.size, group.size,
     group.sum { |id, v, w| v && v == w ? id * 2 + 1 : 0 }]
  end.map(&:to_s)
  ["SELECT s.id%#{step},count(DISTINCT s.id),count(DISTINCT d.v),count(d.v),count(*)," \
   "sum(CASE WHEN s.v=d.v THEN s.id*2+1 ELSE 0 END)",
   "SELECT s.id%#{step},count(DISTINCT s.id+0),count(DISTINCT d.v+0),count(d.v)," \
   "count(*)#{ROW_FOLD_FILTER},sum(CASE WHEN d.v=s.v THEN s.id+s.id+1 ELSE 0 END)"].each do |projection|
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "IIIIII", "#{projection} FROM #{join} GROUP BY s.id%#{step} ORDER BY s.id%#{step}", counts)
  end
  ref = "SELECT s.id%#{step},sum(CASE WHEN s.v>0 THEN (d.v-s.v)*3 END)," \
        "count(CASE WHEN s.v<0 THEN d.v END),count(*)#{ROW_FOLD_FILTER} FROM #{join} GROUP BY s.id%#{step}"
  direct = "SELECT s.id%#{step},sum(lane_scale(d.v-s.v,3)) FILTER (WHERE s.v>0)," \
           "count(d.v) FILTER (WHERE s.v<0),count(*) FROM #{join} GROUP BY s.id%#{step}"
  owned = "WITH p AS MATERIALIZED (SELECT d.v AS w,s.id,s.v FROM #{join}) " \
          "SELECT id%#{step},sum(lane_scale(w-v,3)) FILTER (WHERE v>0)," \
          "count(w) FILTER (WHERE v<0),count(*) FROM p GROUP BY id%#{step}"
  [direct, owned, ref].each do |sql|
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    out << "query ITII rowsort" << sql << "----"
    out.concat(expected) << ""
  end
  # A missing middle position cannot match by its own key. A later
  # probe on the preserved ID still can. The same table occurs twice
  # with different aliases and different uses of its nullable value.
  by_id = probes.to_h { |id, _, v| [id, v] }
  tuples = probes.flat_map do |id, k, v|
    hits = by_key.fetch(k, []).reject { |i, _, _| i == id }
    hits = [[nil, nil, nil]] if hits.empty?
    hits.map { |_, key, w| [v, w, by_id[key], by_id[id]] }
  end
  terms = tuples.filter_map { |v, w, x, _| (v - w + x) * 3 if v && v > 0 && w && x }
  totals = [terms.empty? ? "NULL" : terms.sum.to_s, tuples.count { |_, _, x, _| x }.to_s,
            tuples.count { |_, _, _, y| y }.to_s, tuples.size.to_s]
  chain = "#{join} LEFT JOIN probes e ON e.id=d.k LEFT JOIN probes z ON z.id=s.id"
  direct = "SELECT sum(lane_scale(s.v-d.v+e.v,3)) FILTER (WHERE s.v>0),count(e.v),count(z.v),count(*) FROM #{chain}"
  owned = "WITH p AS MATERIALIZED (SELECT e.v AS x,z.v AS y,s.v AS v,d.v AS w FROM #{chain}) " \
          "SELECT sum(lane_scale(v-w+x,3)) FILTER (WHERE v>0),count(x),count(y),count(*) FROM p"
  ref = "SELECT sum(CASE WHEN s.v>0 THEN (s.v-d.v+e.v)*3 END),count(e.v),count(z.v)," \
        "count(*)#{ROW_FOLD_FILTER} FROM #{chain}"
  [direct, owned, ref].each do |sql|
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "TIII", sql, totals)
  end
  # Move a bounded driver and its arithmetic across a projection.
  # A pushed inner predicate can reject all hits, preserving NULLs.
  bound = probes.size / 2
  contributions = probes.take(bound).flat_map do |_, k, v|
    hits = by_key.fetch(k, []).select { |_, _, w| w && w > 0 }
    hits.empty? ? [nil] : hits.map { |_, _, w| v + w if v }
  end
  values = contributions.compact
  totals = [values.empty? ? "NULL" : (values.sum * 3).to_s, values.size.to_s, contributions.size.to_s]
  body = "SELECT s.v+d.v AS x FROM probes s LEFT JOIN hits d ON d.k=s.k AND d.v>0 WHERE s.id<#{bound}"
  ["SELECT sum(lane_scale(x,3)),count(x),count(*) FROM (#{body}) z",
   "WITH a AS MATERIALIZED (SELECT k,v FROM probes WHERE id<#{bound}) " \
   "SELECT sum(lane_scale(s.v+d.v,3)),count(s.v+d.v),count(*) FROM a s LEFT JOIN hits d ON d.k=s.k AND d.v>0",
   "SELECT sum((s.v+d.v)*3),count(s.v+d.v),count(*)#{ROW_FOLD_FILTER} " \
   "FROM probes s LEFT JOIN hits d ON d.k+0+0=s.k AND d.v>0 WHERE s.id+0<#{bound}"].each do |sql|
    out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "TII", sql, totals)
  end
  # Existence ignores multiplicity. The two selections partition the
  # probes including NULL keys. Check each against independent arithmetic.
  [true, false].each do |exists|
    # A second correlation may reject the first candidate or the entire
    # prefix. Wrapping the key disables both first-match strategies.
    matching = probes.select do |_, k, v|
      by_key.fetch(k, []).any? { |_, _, w| w && v && w > v } == exists
    end
    sums = matching.filter_map { |_, _, v| (v + 2) * 3 if v }
    ["d.k=s.k", "d.k+0+0=s.k"].each do |eq|
      tail = "FROM probes s WHERE #{'NOT ' unless exists}EXISTS (SELECT 1 FROM hits d WHERE #{eq} AND d.v>s.v)"
      out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
      q(out, "TI", "SELECT sum(lane_scale(s.v+2,3)),count(*) #{tail}", [sums.empty? ? "NULL" : sums.sum.to_s, matching.size.to_s])
    end
    selected = probes.select { |_, k, _| by_key.key?(k) == exists }
    sums = selected.filter_map { |_, _, v| (v + 2) * 3 if v }
    tail = "FROM probes s WHERE #{'NOT ' unless exists}EXISTS (SELECT 1 FROM hits d WHERE d.k=s.k)"
    ["sum(lane_scale(s.v+2,3)),count(*)", "sum((s.v+2)*3),count(*)#{ROW_FOLD_FILTER}"].each do |items|
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "TI", "SELECT #{items} #{tail}", [sums.empty? ? "NULL" : sums.sum.to_s, selected.size.to_s])
    end
  end
end

# Compare a built-in spelling, a registered alias and a host carrier
# against a FILTER aggregate and the original integers. Include values
# outside the exact Number range as well as all-NULL groups.
def gen_registered_kernel(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row
           query.select query.group_by query.order_by query.aggregates query.aggregate_filter
           host.types host.engine_kernels host.aggregates host.engine_aggregates
           expr.arithmetic types.i32 types.i64 types.decimal null.three_valued
           resource.cost_limit resource.query_memory]
  out = header(seed, req | ROW_FOLD_REQ, "registered engine kernels in grouped reductions")
  out.insert(-2, "# load-extension: layouts")
  stmt(out, "CREATE TABLE t(id i32 PRIMARY KEY, g i32, v i64, o ord64)")
  domain = [nil, -9_007_199_254_740_993, 9_007_199_254_740_993, 0] +
           Array.new(17) { rng.rand(-200..200) }
  rows = Array.new(768) do |i|
    g = i % 13
    [i, g, g.zero? ? nil : domain.sample(random: rng)]
  end
  rows.each_slice(128) do |chunk|
    tuples = chunk.map { |id, g, v| "(#{id},#{g},#{v || 'NULL'},#{v ? "'##{v}'" : 'NULL'})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(',')}")
  end
  groups = rows.group_by { |_, g, _| g }.sort.flat_map do |g, members|
    values = members.map(&:last).compact
    [g.to_s, members.size.to_s, values.empty? ? "NULL" : (3 * values.sum).to_s]
  end
  ["sum((v+v)+v)", "sum(i64_plus(i64_plus(v,v),v))", "ksum(ord_plus(ord_plus(o,o),o))",
   "ksum(ord_plus(ord_from_sum(v,v),o))#{ROW_FOLD_FILTER}"].each do |expr|
    out << "# max_cost: 100000" << "# max_query_memory_bytes: 1048576"
    q(out, "IIT", "SELECT g,count(*),#{expr} FROM t GROUP BY g ORDER BY g", groups)
  end
  counts = rows.map(&:last).tally.sort_by { |v, _| [v.nil? ? 1 : 0, v || 0] }
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 100000" << "# max_query_memory_bytes: 1048576"
    q(out, "TI", "SELECT ord_plus(o,o),count(*)#{filter} FROM t GROUP BY ord_plus(o,o) ORDER BY ord_plus(o,o)",
      counts.flat_map { |v, n| [v ? "##{2 * v}" : "NULL", n.to_s] })
  end
  out.join("\n") + "\n"
end

# CASE keeps the control on ordinary evaluation. The dividend can be
# negative, so use signed remainder and integer division towards zero.
def gen_leaf_typed(seed)
  extra = %w[types.composite query.order_by query.order_by_pk_scan query.limit query.offset query.limit_short_circuit
             query.aggregates query.aggregate_filter expr.case]
  out, rows, str = seed_leaf_projections(seed, "typed arithmetic through selection and projection", extra)
  kept = rows.filter_map do |id, k, _, v|
    next unless k && v && v != 0 && k.remainder(47) * v > 200

    [id, (k.remainder(47) + v) * (v - 2), k.quo(v).to_i]
  end
  where = "v <> 0 AND (k % 47) * v > 200"
  control = "CASE WHEN v <> 0 THEN (k % 47) * v > 200 ELSE FALSE END"
  product = "(k % 47 + v) * (v - 2)"
  [["ASC", kept], ["DESC", kept.reverse]].each do |dir, ordered|
    expected = ordered.drop(65).take(27).flatten.map(&str)
    [[where, "id"], [control, "id+0"]].each do |condition, key|
      q(out, "III", "SELECT id, #{product}, k/v FROM t WHERE #{condition} ORDER BY #{key} #{dir} LIMIT 27 OFFSET 65", expected)
    end
  end
  expected = [kept.size, kept.sum { |r| r[1] }, kept.map(&:last).min].map(&str)
  [[where, ""], [control, ROW_FOLD_FILTER]].each do |condition, filter|
    q(out, "III", "SELECT count(*)#{filter}, sum(#{product}), min(k/v) FROM t WHERE #{condition}", expected)
  end
  out.join("\n") + "\n"
end

# FILTER on the first count forces ordinary aggregation. Compare the two
# paths against the generated data, including independent NULL patterns.
def gen_leaf_whole(seed)
  extra = %w[types.composite query.aggregates query.aggregate_filter resource.cost_metering resource.cost_limit]
  out, rows, str = seed_leaf_projections(seed, "whole-table leaf reductions", extra)
  k = rows.map { |row| row[1] }.compact
  v = rows.map(&:last).compact
  selected = k.select { |x| x >= -35 }
  others = rows.filter_map { |_, key, _, value| value if key && key >= -35 }
  [
    ["count(id),count(k),count(v)", "", [rows.size, rows.size, k.size, v.size]],
    ["count(k),sum(k),min(k),max(k),count(v),sum(v)", "",
     [rows.size, k.size, k.sum, k.min, k.max, v.size, v.sum]],
    ["count(k),sum(k),count(v),min(v),max(v)", " WHERE k >= -35",
     [selected.size, selected.size, selected.sum, others.size, others.min, others.max]],
    ["count(k),sum(k),min(k),max(k)", " WHERE k >= -35",
     [selected.size, selected.size, selected.sum, selected.min, selected.max]],
  ].each do |exprs, where, expected|
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 1000000"
      q(out, "I" * expected.size, "SELECT count(*)#{filter},#{exprs} FROM t#{where}", expected.map(&str))
    end
  end
  # Dense, full-width words exercise the unsigned reduction with a common
  # bias. Include both signs and a partial final window.
  rng = Random.new(seed)
  words = Array.new(513) { |i| rng.rand(1_000_000_000..2_000_000_000) * (i.even? ? 1 : -1) }
  stmt(out, "CREATE TABLE dense (id i32 PRIMARY KEY, v i32)")
  words.each_with_index.each_slice(128) do |batch|
    stmt(out, "INSERT INTO dense VALUES " + batch.map { |v, i| "(#{i},#{v})" }.join(","))
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    q(out, "II", "SELECT count(*)#{filter},sum(v) FROM dense", [words.size, words.sum].map(&str))
    out << "# max_cost: 1000000"
    q(out, "IIII", "SELECT count(*)#{filter},sum(v),min(v),max(v) FROM dense",
      [words.size, words.sum, words.min, words.max].map(&str))
  end
  out.join("\n") + "\n"
end

# Adding zero to the order key forces sorting all survivors before slicing.
def gen_leaf_stream(seed)
  extra = %w[query.order_by query.order_by_pk_scan query.limit query.offset query.limit_short_circuit
             query.interval_set query.bounded_limit_streaming]
  out, rows, str = seed_leaf_projections(seed, "packed streaming windows", extra + %w[resource.cost_metering resource.cost_limit])
  # Read complete packed rows through the ordered pull cursor and a blocking sort.
  first = rows.take(100).flat_map { |row| row.map(&str) }
  ["id", "id + 0"].each do |key|
    out << "# max_cost: 1000000"
    q(out, "IITI", "SELECT id,k,s,v FROM t ORDER BY #{key} LIMIT 100", first)
  end
  # Force the cursor past several read windows. Compare the same text,
  # NULLs and signed outliers read in opposite physical directions.
  lo = 10 + seed % 32
  hi = 1079 - seed % 17
  kept = rows.select { |i,| (lo..hi).cover?(i) }
  ["ASC", "DESC"].each do |dir|
    ordered = dir == "ASC" ? kept : kept.reverse
    expected = ordered.flat_map { |row| row.map(&str) }
    out << "# max_cost: 1000000"
    q(out, "IITI", "SELECT id,k,s,v FROM t WHERE id >= #{lo} AND id <= #{hi} ORDER BY id #{dir}", expected)
  end
  {
    "k >= -35" => rows.select { |_, k, _, _| k && k >= -35 },
    "id <= 39 OR id >= 1040" => rows.select { |i, _, _, _| i <= 39 || i >= 1040 },
    "id >= 13 AND id < 1051 AND (s LIKE '東%' OR k IS NULL)" =>
      rows.select { |i, k, s, _| (13...1051).cover?(i) && (s&.start_with?("東") || !k) },
  }.each do |where, kept|
    [["ASC", 63], ["DESC", 257], ["DESC", [0, kept.size - 2].max]].each do |dir, offset|
      ordered = dir == "ASC" ? kept : kept.reverse
      expected = ordered.drop(offset).take(9).flat_map { |i, _, s, v| [i, s, v].map(&str) }
      ["id", "id + 0"].each do |key|
        q(out, "ITI", "SELECT id, s, v FROM t WHERE #{where} ORDER BY #{key} #{dir} LIMIT 9 OFFSET #{offset}", expected)
      end
    end
  end
  out.join("\n") + "\n"
end

# Integer-valued floats and power-of-two divisors keep each intermediate
# and total exact. A zero divisor is only present outside the selection.
def gen_leaf_float_operand(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.aggregate_filter query.group_by query.order_by
           query.logical_connectives query.comparison_order expr.arithmetic
           query.cte query.derived_table query.table_alias resource.cost_limit resource.query_memory
           types.i32 types.f32 types.f64 cast.operator null.three_valued]
  out = header(seed, req | ROW_FOLD_REQ, "float operand batches versus ordinary aggregation")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, a f32, b f32, x f64, y f64)")
  rows = Array.new(1097) do |i|
    a = rng.rand(9).zero? ? nil : rng.rand(-30..30)
    b = rng.rand(13).zero? ? nil : rng.rand(-7..7)
    x = rng.rand(11).zero? ? nil : rng.rand(-40..40)
    [i, rng.rand(seed.even? ? 4 : 61), a, b, x, [-4, -1, 0, 1, 2, 8].sample(random: rng)]
  end
  rows.each_slice(200) do |chunk|
    tuples = chunk.map { |row| "(#{row.map { |v| v || 'NULL' }.join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  kept = rows.select { |_, _, a, _, x, y| y != 0 && ((a && a < 0) || (x && x > 0)) }
  [false, true].each do |grouped|
    expected = kept.group_by { |row| row[1] if grouped }.sort_by(&:first).flat_map do |k, group|
      products = group.filter_map { |_, _, a, b, _, _| a * b if a && b }
      ratios = group.filter_map { |_, _, _, _, x, y| x.fdiv(y) if x }
      plus = group.filter_map { |_, _, a, _, _, y| a + y if a }
      minus = group.filter_map { |_, _, _, b, x, _| x - b if x && b }
      vs = [group.size, products.size, products.empty? ? nil : products.sum,
            ratios.empty? ? nil : ratios.sum, plus.min, minus.max]
      vs.unshift(k) if grouped
      vs.map { |v| v.nil? ? "NULL" : v.to_s }
    end
    # Explicit widening on either side has the same value as implicit
    # promotion. Keep the original single-width inputs live too.
    [["", "a+y", "x-b"], ["", "a::f64+y", "x-b::f64"],
     [ROW_FOLD_FILTER, "a::f64+y", "x-b::f64"]].each do |filter, plus, minus|
      sql = "SELECT #{grouped ? 'k, ' : ''}count(*)#{filter}, count(a*b), sum(a*b), " \
            "sum(x/y), min(#{plus}), max(#{minus}) FROM t WHERE y<>0 AND (a<0 OR x>0)"
      sql += " GROUP BY k ORDER BY k" if grouped
      q(out, grouped ? "IIIRRRR" : "IIRRRR", sql, expected)
    end
    # Share the selection across signed, floating and stored columns. The
    # two products have independent NULL masks. FILTER forces row evaluation.
    mixed = kept.group_by { |row| row[1] if grouped }.sort_by(&:first).flat_map do |k, group|
      squares = group.map { |row| row[1] ** 2 }
      products = group.filter_map { |_, _, a, b, _, _| a * b if a && b }
      doubles = group.filter_map { |_, _, _, _, x, y| x * y if x }
      vs = [squares.sum, squares.max, products.size, products.min, doubles.size, doubles.max, group.map(&:last).min]
      vs.unshift(k) if grouped
      vs.map { |v| v.nil? ? "NULL" : v.to_s }
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      sql = "SELECT #{grouped ? 'k, ' : ''}sum(k*k)#{filter}, max(k*k), count(a*b), min(a*b), " \
            "count(x*y), max(x*y), min(y) FROM t WHERE y<>0 AND (a<0 OR x>0)"
      sql += " GROUP BY k ORDER BY k" if grouped
      q(out, grouped ? "IIIIRIRR" : "IIIRIRR", sql, mixed)
    end
  end
  # Independent NULL masks, exact partial sums and a mixed-width projection.
  # Revisit the same groups across blocks. FILTER forces the ordinary reader.
  groups = rows.group_by { |r| r[1] }.sort
  # Both widths use all five reductions. Bind AVG before SUM for the
  # real slot and after it for the double slot.
  repeated = groups.flat_map do |k, group|
    real = group.filter_map { |r| r[2] }
    wide = group.filter_map { |r| r[4] }
    real_sum = real.empty? ? nil : real.sum
    wide_sum = wide.empty? ? nil : wide.sum
    # Round once to binary32, then compare the widened result.
    real_avg = [real_sum.fdiv(real.size)].pack("e").unpack1("e") if real_sum
    [k, real_avg, real.size, real_sum, *real.minmax,
     wide.size, wide_sum, wide_sum&.fdiv(wide.size), *wide.minmax]
      .map { |v| v.nil? ? "NULL" : v.to_s }
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    sql = "SELECT k,avg(a)#{filter}::f64,count(a),sum(a),min(a),max(a)," \
          "count(x),sum(x),avg(x),min(x),max(x) FROM t GROUP BY k ORDER BY k"
    q(out, "IRIRRRIRRRR", sql, repeated)
  end
  products = rows.filter_map { |_, _, a, b, _, _| a * b if a && b }
  total = products.empty? ? nil : products.sum
  avg = [total.fdiv(products.size)].pack("e").unpack1("e") if total
  whole = [products.size, total, avg, *products.minmax].map { |v| v.nil? ? "NULL" : v.to_s }
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    sql = "SELECT count(a*b)#{filter},sum(a*b),avg(a*b)::f64,min(a*b),max(a*b) FROM t"
    q(out, "IRRRR", sql, whole)
  end
  expected = groups.flat_map do |k, group|
    real = group.filter_map { |r| r[2] }
    wide = group.filter_map { |r| r[4] }
    [k, group.size, real.size, real.empty? ? nil : real.sum, real.min,
     wide.empty? ? nil : wide.sum.fdiv(wide.size), wide.max, group.sum(&:first)]
      .map { |v| v.nil? ? "NULL" : v.to_s }
  end
  body = "WITH c AS MATERIALIZED (SELECT k,id,a,x FROM t)"
  [["c", ""], ["(SELECT x,id,k,a FROM c) d", ""], ["c", " FILTER (WHERE TRUE)"]].each do |reader, filter|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    sql = "#{body} SELECT k,count(*)#{filter},count(a),sum(a),min(a),avg(x),max(x),sum(id)"
    q(out, "IIIRRRRI", "#{sql} FROM #{reader} GROUP BY k ORDER BY k", expected)
  end
  # A comparison on a nullable real slot selects inputs to a double sum.
  selected = groups.flat_map do |k, group|
    hits = group.select { |r| r[2]&.positive? }
    next [] if hits.empty?

    wide = hits.filter_map { |r| r[4] }
    [k.to_s, hits.size.to_s, wide.empty? ? "NULL" : wide.sum.to_s]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    q(out, "IIR", "#{body} SELECT k,count(*)#{filter},sum(x) FROM c WHERE a>0 GROUP BY k ORDER BY k", selected)
  end
  projected = groups.flat_map do |k, group|
    values = group.filter_map { |_, _, a, _, x, _| a * a + x if a && x }
    [k, values.size, values.empty? ? nil : values.sum, *values.minmax]
      .map { |v| v.nil? ? "NULL" : v.to_s }
  end
  ["", "MATERIALIZED "].each do |fence|
    out << "# max_cost: 100000"
    out << "# max_query_memory_bytes: 4000000"
    body = "WITH c AS #{fence}(SELECT k,a*a+x AS z FROM t)"
    q(out, "IIRRR", "#{body} SELECT k,count(z),sum(z),min(z),max(z) FROM c GROUP BY k ORDER BY k", projected)
  end
  out.join("\n") + "\n"
end

# The unfiltered aggregate shares products across reductions. A no-op
# aggregate FILTER forces the same query through ordinary row evaluation.
def gen_leaf_operand(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.aggregate_filter query.group_by query.group_by_expr query.order_by
           query.order_by_expr query.logical_connectives query.comparison_order expr.arithmetic
           types.i32 null.three_valued]
  out = header(seed, req | ROW_FOLD_REQ, "shared arithmetic operands versus ordinary evaluation")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, p i32, q i32)")
  rows = Array.new(1053) do |i|
    p = rng.rand(11).zero? ? nil : rng.rand(-500..500)
    q = rng.rand(7).zero? ? nil : rng.rand(-20..20)
    [i, rng.rand(117), p, q]
  end
  rows.each_slice(200) do |chunk|
    tuples = chunk.map { |row| "(#{row.map { |v| v || 'NULL' }.join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  kept = rows.select { |_, _, p, q| (p && p > 0) || (q && q < 0) }
  [nil, seed.even? ? 4 : 53].each do |mod|
    groups = kept.group_by { |_, k, _, _| k % mod if mod }
    expected = groups.sort_by(&:first).flat_map do |k, group|
      pairs = group.filter_map { |_, _, p, q| [p, q] if p && q }
      products = pairs.map { |p, q| p * q }
      vs = [group.size, products.size, products.empty? ? nil : products.sum, *products.minmax,
            pairs.map { |p, q| p + q }.max, pairs.map { |p, q| p - q }.min]
      vs.unshift(k) if mod
      vs.map { |v| v.nil? ? "NULL" : v.to_s }
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      sql = "SELECT #{mod ? "k % #{mod}, " : ""}count(*)#{filter}, count(p*q), sum(p*q), " \
            "min(p*q), max(p*q), max(p+q), min(p-q) FROM t WHERE p>0 OR q<0"
      sql += " GROUP BY k % #{mod} ORDER BY k % #{mod}" if mod
      q(out, mod ? "IIIIIIII" : "IIIIIII", sql, expected)
    end
  end
  out.join("\n") + "\n"
end

# FILTER keeps the ordinary aggregate path even when every key is eligible.
# Exact half steps keep the floating results independent of summation details.
def gen_leaf_expr_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.cte query.aggregates query.aggregate_filter query.having query.group_by query.group_by_expr query.order_by
           query.order_by_expr query.order_by_keys query.limit query.offset query.logical_connectives query.comparison_order expr.arithmetic expr.decimal_arithmetic
           expr.case expr.like expr.text_concat func.casing func.abs types.i16 types.i32 types.i64 types.text types.f64 types.decimal cast.operator resource.cost_metering resource.cost_limit resource.query_memory null.three_valued]
  out = header(seed, req | ROW_FOLD_REQ, "computed groups versus a no-op aggregate filter")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, s text, n i32, x f64, v i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1300) do |i|
    s = [nil, "AB", "ab", "north", "North", "東京"].sample(random: rng)
    n = rng.rand(13).zero? ? nil : rng.rand(-90..90)
    x = rng.rand(11).zero? ? nil : rng.rand(-3..3)
    [i, s, n, x, rng.rand(-50..50)]
  end
  rows.each_slice(200) do |chunk|
    tuples = chunk.map do |i, s, n, x, v|
      "(#{i}, #{s ? "'#{s}'" : "NULL"}, #{str.call(n)}, #{str.call(x)}, #{v})"
    end
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  divisor = seed.even? ? 23 : 3
  kept = rows.select { |_, _, n, _, v| v > 0 || (n && n < 0) }
  # Division truncates toward zero for both signs. Share the original
  # source column with SUM, including the group of NULL operands.
  bucket_divisor = [3, -7, 1000, -1][seed % 4]
  divided = rows.group_by { |_, _, n, _, _| n && n.quo(bucket_divisor).truncate }
  expected = divided.sort_by { |k, _| k || Float::INFINITY }.flat_map do |key, group|
    [str.call(key), group.size.to_s, key.nil? ? "NULL" : group.sum { |r| r[2] }.to_s]
  end
  ["n", "(n + 0)"].each do |operand|
    key = "#{operand} / (#{bucket_divisor})"
    out << "# max_cost: 1000000"
    q(out, "III", "SELECT #{key}, count(*), sum(n) FROM t GROUP BY #{key} ORDER BY #{key} NULLS LAST", expected)
  end
  # Swap between one shared input and two different inputs. Signed
  # remainder follows the dividend. Keep the original n for the sum.
  source = seed.odd? ? "n" : "v"
  keys = "#{source} % 5, n / (#{bucket_divisor})"
  pairs = rows.select { |r| r[4] >= -25 }.group_by do |_, _, n, _, v|
    [(seed.odd? ? n : v)&.remainder(5), n && n.quo(bucket_divisor).truncate]
  end
  expected = pairs.sort_by { |key, _| key.map { |x| x || Float::INFINITY } }.flat_map do |key, group|
    values = group.filter_map { |r| r[2] }
    [*key, group.size, values.empty? ? nil : values.sum].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1048576"
    sql = "SELECT #{keys}, count(*)#{filter}, sum(n) FROM t WHERE v >= -25 GROUP BY #{keys} ORDER BY #{keys}"
    q(out, "IIII", sql, expected)
  end
  # Stop during grouping, before the LIMIT can return one finished bucket.
  out << "# max_cost: 500"
  out << "statement error 54P01"
  out << "SELECT n/7, count(*), sum(n) FROM t GROUP BY n/7 LIMIT 1"
  out << ""
  groups = kept.group_by { |_, s, n, x, _| [s&.downcase, n&.remainder(divisor), x && x * 0.5] }
  expected = groups.sort_by { |key, _| key.map { |a| [a.nil? ? 1 : 0, a] } }.flat_map do |key, rs|
    vs = rs.map(&:last)
    [*key, rs.size, rs.count { |r| r[2] }, vs.sum, *vs.minmax].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    keys = "lower(s), n % #{divisor}, x * 0.5::f64"
    sql = "SELECT #{keys}, count(*)#{filter}, count(n), sum(v), min(v), max(v) " \
          "FROM t WHERE v > 0 OR n < 0 GROUP BY #{keys} ORDER BY #{keys}"
    q(out, "TIRIIIII", sql, expected)
  end
  # Distinct source strings share a slice. Compare typed grouping with
  # the ordinary FILTER path across pages, NULL keys and spill budgets.
  slices = rows.group_by { |_, s, n, _, _| [n, s && s[1]] }
  expected = slices.sort_by { |(n, part), _| [n || Float::INFINITY, part.nil? ? 1 : 0, part] }.flat_map do |key, rs|
    [*key, rs.size, rs.sum(&:last)].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1048576"
    sql = "SELECT n, substr(s,2,1), count(*)#{filter}, sum(v) FROM t " \
          "GROUP BY n, substr(s,2,1) ORDER BY n, substr(s,2,1)"
    q(out, "ITII", sql, expected)
  end
  # Exhaust the budget while grouping, before producing any results.
  out << "# max_cost: 500"
  out << "statement error 54P01"
  out << "SELECT substr(s,2), count(*) FROM t GROUP BY substr(s,2)"
  out << ""
  # Only the selected CASE arm may divide. The stored component
  # repeats across leaves, including rows with a NULL divisor.
  keys = "CASE WHEN n = 0 THEN 0 ELSE 420 / n END, v"
  buckets = kept.group_by { |_, _, n, _, v| [n && (n.zero? ? 0 : 420.quo(n).to_i), v] }
  expected = buckets.sort_by { |(key, v), _| [key || Float::INFINITY, v] }.flat_map do |(key, v), rs|
    [str.call(key), v.to_s, rs.size.to_s, (v * rs.size).to_s]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT #{keys}, count(*)#{filter}, sum(v) FROM t WHERE v > 0 OR n < 0 " \
          "GROUP BY #{keys} ORDER BY #{keys}"
    q(out, "IIII", sql, expected)
  end
  # Test the opposite branch orientation with a nullable condition. The
  # original divisor still contributes to SUM even in the NULL bucket.
  # Independently exercise an arm that reads a different column.
  [
    ["CASE WHEN n<>0 THEN 120/n END", ->(n, _) { 120.quo(n).truncate if n && !n.zero? }],
    ["CASE WHEN n>=0 THEN v/7 ELSE n END", ->(n, v) { n && n >= 0 ? v.quo(7).truncate : n }]
  ].each do |key, evaluate|
    grouped = rows.select { |r| r.last > -17 }.group_by { |r| evaluate.call(r[2], r.last) }
    expected = grouped.sort_by { |k, _| k || Float::INFINITY }.flat_map do |k, members|
      ns = members.filter_map { |r| r[2] }
      [k, members.size, ns.size, ns.empty? ? nil : ns.sum, members.sum(&:last)].map(&str)
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 1000000"
      out << "# max_query_memory_bytes: 1048576"
      sql = "SELECT #{key},count(*)#{filter},count(n),sum(n),sum(v) FROM t " \
            "WHERE v>-17 GROUP BY #{key} ORDER BY #{key} NULLS LAST"
      q(out, "IIIII", sql, expected)
    end
  end
  # The sign of SUM(v) follows the guard for every non-NULL key. The
  # mixed NULL group must still be tested, even when the estimate says
  # it will fail. Adding zero to the summand bypasses that inference.
  sign = seed.odd? ? 1 : -1
  op = sign.positive? ? ">" : "<"
  key = "CASE WHEN v#{op}0 THEN n/7 END"
  [["", rows], [" WHERE v#{op}=0", rows.select { |r| sign * r.last >= 0 }]].each do |where, subset|
    groups = subset.group_by { |_, _, n, _, v| n.quo(7).truncate if n && sign * v > 0 }
    expected = groups.sort_by { |k, _| k || Float::INFINITY }.flat_map do |k, members|
      total = members.sum(&:last)
      sign * total > 0 ? [k, members.size, total].map(&str) : []
    end
    ["v", "v+0"].each do |arg|
      out << "# max_cost: 1000000"
      sql = "SELECT #{key},count(*),sum(v) FROM t#{where} GROUP BY #{key} " \
            "HAVING sum(#{arg})#{op}0 ORDER BY #{key} NULLS LAST"
      q(out, "III", sql, expected)
    end
  end
  # Two conditions share n, but must retain independent results and masks.
  keys = "CASE WHEN n=0 THEN 0 ELSE 120/n END, CASE WHEN n>0 THEN v/15 ELSE 0 END"
  pairs = rows.group_by do |_, _, n, _, v|
    [n && (n.zero? ? 0 : 120.quo(n).truncate), n && n > 0 ? v.quo(15).truncate : 0]
  end
  expected = pairs.sort_by { |(a, b), _| [a || Float::INFINITY, b] }.flat_map do |(a, b), members|
    [a, b, members.size, members.sum(&:last)].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    q(out, "IIII", "SELECT #{keys},count(*)#{filter},sum(v) FROM t GROUP BY #{keys} ORDER BY #{keys}", expected)
  end
  out << "# max_cost: 500"
  out << "statement error 54P01"
  out << "SELECT CASE WHEN n=0 THEN 0 ELSE 120/n END,count(*) FROM t GROUP BY CASE WHEN n=0 THEN 0 ELSE 120/n END"
  out << ""
  # A lexical aggregate key orders differently from its numeric input.
  # Compare the same window with the ordinary aggregate filter path.
  ranked = rows.group_by { |r| r[2] }.map do |n, rs|
    [n, rs.size, rs.sum(&:last)]
  end
  expected = ranked.sort_by { |n, _, total| [total.to_s, n || Float::INFINITY] }
                   .drop(13).take(17).flatten.map(&str)
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT n, count(*)#{filter}, sum(v) FROM t GROUP BY n " \
          "ORDER BY sum(v)::text, n LIMIT 17 OFFSET 13"
    q(out, "III", sql, expected)
  end
  # Duplicates span input windows. The text expression must preserve
  # the NULL group and the signed decimal spelling of the other keys.
  labels = kept.group_by { |_, _, n, _, _| n && "K#{n.remainder(73)}" }
  expected = labels.sort_by { |label, _| [label.nil? ? 1 : 0, label] }.flat_map do |label, rs|
    [str.call(label), rs.size.to_s, rs.sum(&:last).to_s]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    key = "upper('k'||(n%73)::text)"
    sql = "SELECT #{key}, count(*)#{filter}, sum(v) FROM t WHERE v>0 OR n<0 " \
          "GROUP BY #{key} ORDER BY #{key}"
    q(out, "TII", sql, expected)
  end
  # More than a block of UTF-8 representatives. Compare a window
  # spanning the block boundary after repeats across distant leaves.
  labels = rows.group_by { |i, s, _, _, _| s && "#{s.downcase}#{i % 521}" }
  expected = labels.sort_by { |label, _| [label.nil? ? 1 : 0, label] }.drop(251).take(13).flat_map do |label, rs|
    [str.call(label), rs.size.to_s, rs.sum(&:last).to_s]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    key = "lower(s)||(id%521)::text"
    sql = "SELECT #{key}, count(*)#{filter}, sum(v) FROM t GROUP BY #{key} " \
          "ORDER BY #{key} LIMIT 13 OFFSET 251"
    q(out, "TII", sql, expected)
  end
  # Colliding low bits force hash promotion. Read across an ordinal
  # block boundary after later batches have revisited those keys.
  buckets = rows.group_by { |r| (r.first % 521) * 4096 }
  expected = buckets.sort.drop(251).take(13).flat_map do |key, rs|
    [key, rs.size, rs.sum(&:last)].map(&str)
  end
  { "(id%521)*4096" => "III", "((id%521)*4096)::f64" => "RII" }.each do |key, types|
    ["", ROW_FOLD_FILTER].each do |filter|
      sql = "SELECT #{key}, count(*)#{filter}, sum(v) FROM t " \
            "GROUP BY #{key} ORDER BY #{key} LIMIT 13 OFFSET 251"
      q(out, types, sql, expected)
    end
  end
  # Carry the same buckets through a metered, materialized reader.
  # Compare the typed fold with a no-op aggregate FILTER under both limits.
  ["", " FILTER (WHERE TRUE)"].each do |filter|
    sql = "WITH c AS MATERIALIZED (SELECT (id%521)*4096 AS k,v FROM t) " \
          "SELECT k,count(*)#{filter},sum(v) FROM c GROUP BY k ORDER BY k LIMIT 13 OFFSET 251"
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 1000000"
    q(out, "III", sql, expected)
  end
  # Use pairs of exactly representable inputs so AVG is exact too.
  # Cross an output block boundary with NULL-only and mixed groups.
  pairs = rows.take(1042).group_by { |r| r.first % 521 }
  expected = pairs.sort.drop(249).take(17).flat_map do |key, rs|
    xs = rs.filter_map { |r| r[3] }
    [key, xs.size, xs.empty? ? nil : xs.sum, xs.empty? ? nil : xs.sum.fdiv(xs.size), *xs.minmax].map(&str)
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, count(x)#{filter}, sum(x), avg(x), min(x), max(x) " \
          "FROM t WHERE id<1042 GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249"
    q(out, "IIRRRR", sql, expected)
  end
  # A shared fixed decimal operand should give the same two extrema
  # as independent row folds. Cross a block boundary in the group table.
  [false, true].each do |grouped|
    groups = grouped ? buckets.sort.drop(249).take(17) : [[nil, rows]]
    expected = groups.flat_map do |key, rs|
      ns = rs.filter_map { |r| r[2] }
      bounds = ns.minmax.reverse.map { |v| v.nil? ? "NULL" : "#{v}.00" }
      grouped ? [(key / 4096).to_s, *bounds] : bounds
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      sql = "SELECT #{grouped ? 'id%521, ' : ''}max(n*1.00)#{filter}, min(n*1.00)#{filter} FROM t"
      sql += " GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249" if grouped
      q(out, grouped ? "IDD" : "DD", sql, expected)
      out << "# max_cost: 10000000"
      q(out, grouped ? "IDD" : "DD", sql, expected)
    end
  end
  # Different scales and operands need independent grouped winners.
  expected = buckets.sort.drop(249).take(17).flat_map do |key, rs|
    lo = rs.filter_map { |r| r[2] }.min
    [(key / 4096).to_s, lo.nil? ? "NULL" : "#{lo}.00", "#{rs.map(&:last).max}.0"]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, min(n*1.00)#{filter}, max(v*1.0)#{filter} FROM t " \
          "GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249"
    q(out, "IDD", sql, expected)
  end
  # Revisit adjacent rows and distant groups. The window spans keys
  # whose ordinals collide after wrapping back to the first group.
  groups = rows.group_by { |r| (r.first / 2) % 521 }
  expected = groups.sort.take(17).flat_map do |key, rs|
    tags = rs.filter_map { |r| r[1] }
    ns = rs.filter_map { |r| r[2] }
    [key.to_s, tags.size.to_s, str.call(tags.max), ns.empty? ? "NULL" : "#{ns.min}.00"]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT (id/2)%521, count(s)#{filter}, max(s)#{filter}, min(n*1.00)#{filter} FROM t " \
          "GROUP BY (id/2)%521 ORDER BY (id/2)%521 LIMIT 17"
    q(out, "IITD", sql, expected)
  end
  # Reused expression scratch must not change an earlier winner.
  # Appending ten bytes gives both short and longer UTF-8 values.
  expected = buckets.sort.drop(249).take(17).flat_map do |key, rs|
    labels = rs.filter_map { |r| r[1] && "#{r[1]}0123456789" }
    [(key / 4096).to_s, *labels.minmax.map(&str)]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, min(s||'0123456789')#{filter}, max(s||'0123456789')#{filter} FROM t " \
          "GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249"
    q(out, "ITT", sql, expected)
  end
  # Compare finite-account HAVING and a variable-width order with the
  # ordinary spool. The offset crosses a group result block.
  labels = buckets.filter_map do |key, rs|
    tags = rs.filter_map { |r| r[1] }
    [key / 4096, tags.min] unless tags.empty?
  end
  expected = labels.sort_by { |key, label| ["#{label}!", key] }.drop(251).take(13).flatten.map(&:to_s)
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_query_memory_bytes: 1000000"
    sql = "SELECT id%521, min(s)#{filter} FROM t GROUP BY id%521 HAVING count(s)>0 " \
          "ORDER BY min(s)||'!', id%521 LIMIT 13 OFFSET 251"
    q(out, "IT", sql, expected)
  end
  # These small integers have the same division scale at input scales
  # zero and two. Compare packed and computed inputs with the ordinary
  # filtered fold and an independent quotient and remainder calculation.
  expected = buckets.sort.drop(249).take(17).flat_map do |key, rs|
    ns = rs.filter_map { |r| r[2] }
    [(key / 4096).to_s, tlp_avg(ns.sum, ns.size)]
  end
  ["avg(n)", "avg(n::i16)", "avg(n::i64)", "avg(n::numeric(12,2))", "avg(n)#{ROW_FOLD_FILTER}"].each do |avg|
    sql = "SELECT id%521, #{avg} FROM t GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249"
    q(out, "ID", sql, expected)
  end
  # Rank exact results by their rational values. These small denominators
  # keep distinct averages farther apart than the final rounding step.
  ranked = buckets.map do |key, rs|
    ns = rs.filter_map { |r| r[2] }
    [key / 4096, ns.empty? ? nil : Rational(ns.sum, ns.size), tlp_avg(ns.sum, ns.size), ns.empty? ? "NULL" : ns.sum.to_s]
  end
  expected = ranked.sort_by { |key, mean, _, _| [mean || Float::INFINITY, key] }
                   .drop(249).take(17).flat_map { |key, _, mean, total| [key.to_s, mean, total] }
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, avg(n)#{filter} AS a, sum(n::i64) FROM t GROUP BY id%521 " \
          "ORDER BY a, id%521 LIMIT 17 OFFSET 249"
    q(out, "IDD", sql, expected)
  end
  # Share a widened total, including the hidden AVG used for ordering.
  # An always-true FILTER forces independent folds of the same values.
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, avg(n::i64)#{filter} AS a, sum(n::i64)#{filter} FROM t GROUP BY id%521 " \
          "ORDER BY a, id%521 LIMIT 17 OFFSET 249"
    q(out, "IDD", sql, expected)
  end
  # With a ceiling, repeated fixed-slot totals still owe all prefix
  # charges. The non-NULL count can come from the shared average.
  operand = "n::numeric(16,6)"
  metered = expected.each_slice(3).flat_map do |key, mean, sum|
    total = sum == "NULL" ? sum : "#{sum}.000000"
    count = buckets.fetch(key.to_i * 4096).count { |r| r[2] }
    [key, mean, total, total, count.to_s]
  end
  # With a finite account each digit-group change also affects admission.
  # The no-op filter forces ordinary per-row reservations.
  [false, true].each do |bounded|
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_query_memory_bytes: 1000000" if bounded
      out << "# max_cost: 10000000"
      sql = "SELECT id%521, avg(#{operand})#{filter} AS a, sum(#{operand}), sum(#{operand}), count(#{operand}) " \
            "FROM t GROUP BY id%521 ORDER BY a, id%521 LIMIT 17 OFFSET 249"
      q(out, "IDDDI", sql, metered)
    end
  end
  ns = rows.filter_map { |r| r[2] }
  expected = [ns.sum.to_s, tlp_avg(ns.sum, ns.size)]
  ["", ROW_FOLD_FILTER].each do |filter|
    q(out, "DD", "SELECT sum(n::i64)#{filter}, avg(n::i64)#{filter} FROM t", expected)
  end
  # COUNT and AVG see the same non-NULL values. Keep COUNT(*) as
  # an independent control and force row folds with an identity filter.
  expected = [tlp_avg(ns.sum, ns.size), ns.size.to_s, rows.size.to_s]
  ["", ROW_FOLD_FILTER].each do |filter|
    q(out, "DII", "SELECT avg(n)#{filter}, count(n)#{filter}, count(*) FROM t", expected)
  end
  expected = buckets.sort.drop(249).take(17).flat_map do |key, rs|
    xs = rs.filter_map { |r| r[2] }
    [(key / 4096).to_s, xs.size.to_s, tlp_avg(xs.sum, xs.size), rs.size.to_s]
  end
  ["", ROW_FOLD_FILTER].each do |filter|
    sql = "SELECT id%521, count(n)#{filter}, avg(n)#{filter}, count(*) " \
          "FROM t GROUP BY id%521 ORDER BY id%521 LIMIT 17 OFFSET 249"
    q(out, "IIDI", sql, expected)
  end
  # SELECT, HAVING and ORDER BY each collect the same AVG. The filter
  # forces independent row folds, while the rank and mean are known above.
  expected = ranked.select { |_, mean, _, _| mean && mean > 0 }
                   .sort_by { |key, mean, _, _| [-mean, key] }
                   .drop(7).take(17).flat_map { |key, _, mean, _| [key.to_s, mean, mean] }
  ["", ROW_FOLD_FILTER].each do |filter|
    avg = "avg(n)#{filter}"
    sql = "SELECT id%521, #{avg} AS a, #{avg} FROM t GROUP BY id%521 " \
          "HAVING #{avg}>0 ORDER BY a DESC,id%521 LIMIT 17 OFFSET 7"
    q(out, "IDD", sql, expected)
  end
  # An ABS around the CASE takes the ordinary predicate path. Check
  # selection before OFFSET and projection, including NULL concatenation.
  prefix = seed.even? ? "ab" : "north"
  chosen = rows.select { |_, s, n, _, _| s&.downcase == prefix && n&.negative? }
  expected = chosen.drop(7).take(19).flat_map { |i, s, n, _, _| [i.to_s, "#{s.upcase}#{n}"] }
  test = "lower(s)||n::text LIKE '#{prefix}-%'"
  [test, "abs(CASE WHEN #{test} THEN 1 ELSE 0 END)=1"].each do |predicate|
    sql = "SELECT id,upper(s)||n::text FROM t WHERE #{predicate} ORDER BY id LIMIT 19 OFFSET 7"
    q(out, "IT", sql, expected)
  end
  out.join("\n") + "\n"
end

# Compute one component, reverse projection order and keep NULLs in every position.
def gen_leaf_multi_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.aggregate_filter query.group_by query.group_by_expr query.order_by query.order_by_expr
           query.logical_connectives query.comparison_order expr.like expr.text_concat types.i32
           types.text types.f64 null.three_valued resource.cost_metering resource.cost_limit]
  out = header(seed, req | ROW_FOLD_REQ, "mixed key tuples versus computed group keys")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k text, x f64, n i32, v i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1400) do |i|
    names = i < 600 ? [nil, "東京", "a", "A"] : [nil, "A", "東京駅", "東京", "ab"]
    n = rng.rand(7).zero? ? nil : rng.rand(seed.even? ? 67 : 3)
    [i, names.sample(random: rng), [nil, -1, 0, 1].sample(random: rng), n, rng.rand(-12..12)]
  end
  rows.each_slice(200) do |chunk|
    tuples = chunk.map do |i, k, x, n, v|
      "(#{i}, #{k ? "'#{k}'" : "NULL"}, #{str.call(x)}, #{str.call(n)}, #{v})"
    end
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  kept = rows.select { |_, k, _, _, v| v >= 0 || k&.start_with?("東") }
  groups = kept.group_by { |_, k, x, n, _| [n, k, x] }
  expected = groups.sort_by { |key, _| key.map { |a| [a.nil? ? 1 : 0, a] } }.flat_map do |(n, k, x), rs|
    vs = rs.map(&:last)
    [n, k, x, rs.size, k ? rs.size : 0, n ? rs.size : 0, vs.sum, *vs.minmax].map(&str)
  end
  ["k", "k || ''"].each do |key|
    sql = "SELECT n, #{key}, x, count(*), count(#{key}), count(n), sum(v), min(v), max(v) " \
          "FROM t WHERE v >= 0 OR k LIKE '東%' GROUP BY x, #{key}, n ORDER BY n, #{key}, x"
    q(out, "ITRIIIIII", sql, expected)
  end
  # Compare both native tuple widths with an ordinary filtered fold.
  # The independently generated groups retain each NULL position.
  [["n, v", [3, 4], "II"], ["n, x, v", [3, 2, 4], "IRI"]].each do |keys, slots, signature|
    groups = kept.group_by { |row| row.values_at(*slots) }
    expected = groups.sort_by { |key, _| key.map { |a| [a.nil? ? 1 : 0, a] } }.flat_map do |key, rs|
      [*key, rs.size, rs.sum(&:last)].map(&str)
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      sql = "SELECT #{keys}, count(*)#{filter}, sum(v) FROM t WHERE v >= 0 OR k LIKE '東%' " \
            "GROUP BY #{keys} ORDER BY #{keys}"
      q(out, signature + "II", sql, expected)
    end
  end
  # The same key reappears after both compact integer boundaries,
  # a long text value and more distinct strings than the symbol cache.
  stmt(out, "CREATE TABLE u (id i32 PRIMARY KEY, a i32, b i32, s text)")
  mixed = Array.new(1800) do |i|
    j = i % 900
    a = [-32769, -32768, 32767, 32768, nil, 0, 65536, 1][j % 8]
    b = j % 3 == 0 ? nil : j % 11
    s = j < 810 ? "v#{j}" : [nil, "東京駅ab", "東京駅abc", "a", "a very long component", "b"].sample(random: rng)
    [a, b, s]
  end
  mixed.each_with_index.each_slice(200) do |chunk|
    values = chunk.map { |(a, b, s), i| "(#{i},#{str.call(a)},#{str.call(b)},#{s ? "'#{s}'" : "NULL"})" }
    stmt(out, "INSERT INTO u VALUES #{values.join(',')}")
  end
  buckets = mixed.tally.sort_by { |key, _| key.map { |v| [v.nil? ? 1 : 0, v] } }
  expected = buckets.flat_map { |key, count| [*key, count].map(&str) }
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 1000000"
    q(out, "IITI", "SELECT a,b,s,count(*)#{filter} FROM u GROUP BY a,s,b ORDER BY a,b,s", expected)
  end
  out.join("\n") + "\n"
end

# Compare a typed key, a general fold and independently rendered groups.
# In particular negative division truncates towards zero before the cast.
def gen_leaf_cast_group(seed)
  extra = %w[query.derived_table query.table_alias query.cte query.order_by query.order_by_alias
             query.aggregates query.aggregate_filter query.group_by query.group_by_expr
             cast.operator expr.text_concat func.casing resource.cost_limit resource.query_memory]
  out, rows, str = seed_leaf_projections(seed, "text grouping on projected integers", extra)
  floor = seed % 71 - 60
  kept = rows.select { |_, _, _, v| !v || v > floor }
  producer = "SELECT v AS x,k AS y FROM t"
  [["y::text", ->(k) { k&.to_s }],
   ["lower('ID'||(y/3)::text)", ->(k) { k && "id#{k.quo(3).truncate}" }]].each do |key, render|
    groups = kept.group_by { |_, k,| render.call(k) }
    expected = groups.sort_by { |label, _| [label.nil? ? 1 : 0, label] }.flat_map do |label, rs|
      vs = rs.filter_map(&:last)
      [label, rs.size, vs.size, vs.empty? ? nil : vs.sum, *vs.minmax].map(&str)
    end
    [["WITH c AS MATERIALIZED (#{producer}) ", "c"], ["", "(#{producer}) c"]].each do |prefix, source|
      ["", " FILTER (WHERE TRUE)"].each do |filter|
        sql = "#{prefix}SELECT #{key} AS label,count(*)#{filter},count(x),sum(x),min(x),max(x) " \
              "FROM #{source} WHERE x IS NULL OR x>#{floor} GROUP BY #{key} ORDER BY label"
        out << "# max_cost: 1000000" << "# max_query_memory_bytes: 1048576"
        q(out, "TIIIII", sql, expected)
      end
    end
  end
  out.join("\n") + "\n"
end

# Long, equal-length strings share both ends. Include hard-to-compress
# overflow values and mixtures of inline and compressed representatives.
def gen_long_text_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by query.order_by_expr
           query.distinct query.aggregate_distinct query.order_by_alias query.limit query.offset
           query.derived_table query.table_alias maintenance.analyze
           query.where_eq query.comparison_order query.is_null expr.case expr.text_concat expr.like
           types.i32 types.text types.boolean
           harness.params resource.cost_limit resource.query_memory]
  out = header(seed, req, "long text groups, DISTINCT and repeated reads")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k text, v i32)")
  keys = [nil, "", "é", "e\u0301", "abcd" * 380, rng.bytes(6000).unpack1("H*")]
  # This alphabet yields consecutive short LZ4 matches at changing
  # distances. The marker selects exactly the generated body below.
  short_matches = "z" + Array.new(12_000) { (97 + rng.rand(4)).chr }.join
  keys << short_matches
  keys << "x#{short_matches[1..]}😀"
  keys << "a" * 8192
  keys << "π/" + "aé東京😀" * rng.rand(580..720) + "尾"
  24.times { |i| keys << "東" * 600 + (100 + i).to_s + "abc" * 600 }
  rows = (keys * 3).shuffle(random: rng).each_with_index.map do |s, id|
    [id, s, rng.rand(5).zero? ? nil : rng.rand(-40..90)]
  end
  rows.each_slice(12) do |chunk|
    values = chunk.map { |id, s, v| "(#{id},#{s ? "'#{s}'" : 'NULL'},#{v || 'NULL'})" }
    stmt(out, "INSERT INTO t VALUES #{values.join(',')}")
  end
  [0, rng.rand(7..40)].each do |start|
    groups = rows.drop(start).group_by { |_, s,| s }
    expected = groups.values.sort_by { |rs| rs.first.first }.flat_map do |rs|
      vs = rs.filter_map(&:last)
      [rs.first.first, rs.last.first, rs.size, rs.first[1] ? rs.size : 0, vs.empty? ? "NULL" : vs.sum].map(&:to_s)
    end
    # Skip the empty string, which would be a blank line in the corpus.
    offset = rng.rand(1..6)
    survivors = groups.keys.sort_by { |s| [s.nil? ? 1 : 0, s] }.drop(offset).take(25)
    ["k", "k || ''"].each do |expr|
      sql = "SELECT min(id),max(id),count(*),count(k),sum(v) FROM t WHERE id>=#{start} GROUP BY #{expr} ORDER BY min(id)"
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "IIIII", sql, expected)
      distinct = "SELECT DISTINCT #{expr} AS x FROM t WHERE id>=#{start}"
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "II", "SELECT count(*),count(x) FROM (#{distinct}) d", [groups.size.to_s, groups.keys.compact.size.to_s])
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "I", "SELECT count(DISTINCT #{expr}) FROM t WHERE id>=#{start}", [groups.keys.compact.size.to_s])
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "T", "#{distinct} ORDER BY x LIMIT 25 OFFSET #{offset}", survivors.map { |s| s || "NULL" })
    end
  end
  # Verify every byte against the source, including the final literals.
  ["k", "k || ''"].each do |expr|
    out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
    q(out, "T", "SELECT #{expr} FROM t WHERE k LIKE 'z%' ORDER BY id", [short_matches] * 3)
  end
  # Verify direct metadata reads against the source and an expression
  # which needs the bytes. The second count evaluates the predicate as
  # a scalar on every row, including NULL and the empty string.
  threshold = [0, 1, 4500, 12_000].sample(random: rng)
  # Compare a count on the stored column with a scalar condition that
  # must construct the string. Use a bound lower endpoint on the left
  # and a bit threshold on the right so the two units cannot be confused.
  upper = [1, 17, 28_824, 96_000, 96_001, 96_009].sample(random: rng)
  matches = rows.count { |_, s,| s && threshold <= s.bytesize && s.bytesize * 8 < upper }.to_s
  ["k", "(k || '')"].each do |arg|
    pred = "$1 <= octet_length(#{arg}) AND bit_length(#{arg}) < $2"
    out << "# params: #{threshold}, #{upper}" << "# max_cost: 6000000"
    q(out, "I", "SELECT count(*) FROM t WHERE #{pred}", [matches])
    out << "# params: #{threshold}, #{upper}" << "# max_cost: 6000000"
    q(out, "I", "SELECT sum(CASE WHEN #{pred} THEN 1 ELSE 0 END) FROM t", [matches])
  end
  sizes = rows.map { |id, s,| [id.to_s, s&.bytesize&.to_s || "NULL", s.nil?.to_s] }.flatten
  large = rows.filter_map { |_, s,| s if s && s.bytesize >= threshold }
  # Force one side to read and construct each survivor, leaving the
  # other free to count from a validated compressed block. A late
  # multibyte literal invalidates an otherwise all-ASCII prefix.
  cutoff = [0, 1, 4096, 8192, 12_001, 12_005, 16_000].sample(random: rng)
  selected = rows.filter_map { |_, s,| s if s && s.bytesize >= cutoff }
  expected = selected.empty? ? %w[NULL NULL] : [selected.sum(&:length).to_s, selected.sum(&:bytesize).to_s]
  ["k", "(k || '')"].each do |arg|
    out << "# params: #{cutoff}" << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "II", "SELECT sum(length(#{arg})),sum(octet_length(#{arg})) FROM t WHERE octet_length(k)>=$1", expected)
  end
  ["k", "(k || '')"].each do |arg|
    test = "octet_length(#{arg}) >= #{threshold}"
    out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "IIB", "SELECT id,octet_length(#{arg}),#{arg} IS NULL FROM t ORDER BY id", sizes)
    out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "II", "SELECT count(*),sum(bit_length(#{arg})) FROM t WHERE #{test}",
      [large.length.to_s, (large.sum(&:bytesize) * 8).to_s])
    out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "I", "SELECT sum(CASE WHEN #{test} THEN 1 ELSE 0 END) FROM t", [large.length.to_s])
  end
  # Direct extrema and computed operands share a source column. Check
  # both full winners as well as character and byte counts. Prefix the
  # results so an empty winner is representable in a test file.
  [["", rows.map { |r| r[1] }.compact],
   [" WHERE k LIKE '東%'", rows.filter_map { |_, k,| k if k&.start_with?("東") }]].each do |where, values|
    expected = ["!#{values.min}", "!#{values.max}", values.sum(&:length).to_s, values.sum(&:bytesize).to_s]
    ["k", "k || ''"].each do |expr|
      sql = "SELECT '!'||min(#{expr}), '!'||max(#{expr}), sum(length(k)), sum(octet_length(k)) FROM t#{where}"
      out << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
      q(out, "TTII", sql, expected)
    end
  end
  # An escaped literal reaches the general code-point matcher. Compare
  # it to direct matching, including reuse of the predicate's decoded key.
  [["東%", "\\東%", ->(s) { s.start_with?("東") }],
   ["%abc", "%ab\\c", ->(s) { s.end_with?("abc") }],
   ["é", "\\é", ->(s) { s == "é" }]].each do |pattern, escaped, matches|
    groups = rows.select { |_, s,| s && matches.call(s) }.group_by { |_, s,| s }
    expected = groups.values.map { |rs| [rs.first.first, rs.size] }.sort.flatten.map(&:to_s)
    [pattern, escaped].each do |p|
      sql = "SELECT min(id),count(*) FROM t WHERE k LIKE '#{p}' GROUP BY k ORDER BY min(id)"
      out << "# max_cost: 2000000" << "# max_query_memory_bytes: 4194304"
      q(out, "II", sql, expected)
    end
  end
  # Reversed and non-byte-aligned parameter, with statistics. A size
  # estimate must never exclude a row from either form of the fold.
  stmt(out, "ANALYZE t (k)")
  bits = rng.rand(7800..9600) * 8 + 3
  total = rows.filter_map { |_, s,| s.length if s && s.bytesize * 8 <= bits }.sum
  ["k", "(k || '')"].each do |expr|
    out << "# params: #{bits}" << "# max_cost: 6000000" << "# max_query_memory_bytes: 4194304"
    q(out, "I", "SELECT sum(length(#{expr})) FROM t WHERE $1 >= bit_length(k)", [total.to_s])
  end
  # Alternate a whole-period shortcut with a split scalar. The second
  # string's initial ê and the following Ī end with the same UTF-8 byte.
  runs = [
    "éα" * rng.rand(80..150) + "/" + "\uFEFF語😀" * rng.rand(640..900) + "/終",
    "êabc" + "Īabc" * rng.rand(1400..1800),
    "π/" + "aé東😀" * rng.rand(500..800) + "e\u0301"
  ]
  stmt(out, "CREATE TABLE runs (id i32 PRIMARY KEY, k text)")
  values = runs.each_with_index.map { |s, i| "(#{i},'#{s}')" }
  stmt(out, "INSERT INTO runs VALUES #{values.join(',')}")
  expected = [runs.sum(&:length), runs.map(&:length).max, runs.sum(&:bytesize)].map(&:to_s)
  ["k", "(k || '')"].each do |expr|
    out << "# max_cost: 500000" << "# max_query_memory_bytes: 4194304"
    q(out, "III", "SELECT sum(length(#{expr})),max(length(#{expr})),sum(octet_length(k)) FROM runs", expected)
  end
  out.join("\n") + "\n"
end

# Hex order is byte order, so the expected groups do not need a database
# comparison function. A true aggregate FILTER forces the general fold.
def gen_leaf_byte_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.aggregate_filter query.group_by query.order_by query.order_by_keys
           query.where_eq query.comparison_order types.i32 types.bytea types.uuid
           resource.cost_limit resource.query_memory]
  out = header(seed, req | ROW_FOLD_REQ, "grouping stored byte bodies and mixed tuples")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea, u uuid, v i32)")
  keys = [nil, "", "00", "00ff", "ff", "ff00", "800080"]
  uuids = [nil] + Array.new(8) { |i| format("80000000-0000-0000-0000-%012x", i) }
  rows = Array.new(640) do |i|
    b = keys.sample(random: rng)
    b = rng.bytes(17).unpack1("H*") if seed.even? && i >= 320 && i.odd?
    [i, b && "\\x#{b}", uuids.sample(random: rng), rng.rand(-20..40)]
  end
  rows.each_slice(128) do |chunk|
    values = chunk.map { |i, b, u, v| "(#{i},#{b ? "'#{b}'" : 'NULL'},#{u ? "'#{u}'" : 'NULL'},#{v})" }
    stmt(out, "INSERT INTO t VALUES #{values.join(',')}")
  end
  kept = rows.select { |row| row.last >= 0 }
  [[1], [2], [1, 2]].each do |slots|
    columns = %w[id b u v].values_at(*slots)
    keys_sql = columns.join(", ")
    groups = kept.group_by { |row| row.values_at(*slots) }
    ordered = groups.sort_by { |tuple, _| tuple.map { |x| [x.nil? ? 1 : 0, x] } }
    expected = ordered.flat_map do |tuple, members|
      [*tuple, members.size, tuple.first ? members.size : 0, members.sum(&:last)].map { |x| x.nil? ? "NULL" : x.to_s }
    end
    ["", ROW_FOLD_FILTER].each do |filter|
      out << "# max_cost: 1000000" << "# max_query_memory_bytes: 1048576"
      sql = "SELECT #{keys_sql}, count(*)#{filter}, count(#{columns.first}), sum(v) " \
            "FROM t WHERE v >= 0 GROUP BY #{keys_sql} ORDER BY #{keys_sql}"
      q(out, "T" * slots.size + "III", sql, expected)
    end
  end
  out.join("\n") + "\n"
end

# First use repeated names, then change the dictionary and interleave
# mostly unique values. Concatenation preserves exact bytes and NULLs.
def gen_leaf_text_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by query.order_by_expr
           query.logical_connectives query.comparison_order expr.like expr.text_concat types.i32 types.text
           query.aggregate_filter resource.cost_metering resource.cost_limit]
  out = header(seed, req | ROW_FOLD_REQ, "stored and computed text grouping keys")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k text, v i32, n i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1600) do |i|
    names = i < 600 ? [nil, "東京", "a", "A", "café"] : [nil, "a", "東京駅", "東京", "z", "a b"]
    key = names.sample(random: rng)
    key = "key-#{rng.rand(700)}" if seed.even? && i >= 600 && i.odd?
    [i, key, rng.rand(7).zero? ? nil : rng.rand(-50..50), rng.rand(-9..9)]
  end
  rows.each_slice(200) do |chunk|
    tuples = chunk.map { |i, k, v, n| "(#{i}, #{k ? "'#{k}'" : "NULL"}, #{str.call(v)}, #{n})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  kept = rows.select { |_, k, _, n| n >= 0 || k&.start_with?("東") }
  groups = kept.group_by { |r| r[1] }.sort_by { |key, _| [key ? 0 : 1, key] }
  expected = groups.flat_map do |key, rs|
    vs = rs.map { |r| r[2] }.compact
    [key, rs.length, key ? rs.length : 0, vs.length, vs.empty? ? nil : vs.sum, *vs.minmax, rs.sum(&:last)].map(&str)
  end
  ["k", "k || ''"].each do |key|
    agg = "count(*), count(#{key}), count(v), sum(v), min(v), max(v), sum(n)"
    q(out, "TIIIIIII", "SELECT #{key}, #{agg} FROM t WHERE n >= 0 OR k LIKE '東%' GROUP BY #{key} ORDER BY #{key}", expected)
  end
  expected = kept.group_by(&:last).sort.flat_map do |n, group|
    names = group.map { |r| r[1] }.compact
    [n, names.size, *names.minmax].map(&str)
  end
  ["k", "k || ''"].each do |arg|
    q(out, "IITT", "SELECT n,count(#{arg}),min(#{arg}),max(#{arg}) FROM t WHERE n >= 0 OR k LIKE '東%' GROUP BY n ORDER BY n", expected)
  end
  # Repeated bounds in a metered fold versus independent row folds.
  bounds = expected.each_slice(4).flat_map { |n, count, lo, hi| [n, count, lo, hi, lo] }
  ["", ROW_FOLD_FILTER].each do |filter|
    out << "# max_cost: 10000000"
    sql = "SELECT n,count(k),min(k)#{filter},max(k),min(k) FROM t " \
          "WHERE n >= 0 OR k LIKE '東%' GROUP BY n ORDER BY n"
    q(out, "IITTT", sql, bounds)
  end
  # The same UTF-8 prefix preserves the order of all non-NULL inputs.
  # Move it across MIN and MAX, varying its length across word boundaries.
  prefix = "🦊é東" * (1 + seed % 5)
  labels = rows.filter_map { |_, key, _, _| prefix + key if key }
  ["min('#{prefix}'||k),max('#{prefix}'||k)", "'#{prefix}'||min(k),'#{prefix}'||max(k)"].each do |pair|
    q(out, "TT", "SELECT #{pair} FROM t", labels.minmax)
  end
  out.join("\n") + "\n"
end

# Quarter steps are exact in both formats. Both forms must retain the same group members.
def gen_leaf_float_group(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by query.order_by_expr
           query.comparison_order types.i32 types.f32 types.f64 cast.operator expr.arithmetic]
  out = header(seed, req, "grouping by stored and computed floats")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, x f32, y f64, v i32)")
  domain = [7, 79, 769].fetch((seed - 1) % 3)
  rows = Array.new(1800) do |i|
    keys = Array.new(2) do
      n = i < 550 ? 5 : domain
      rng.rand(13).zero? ? nil : (rng.rand(n) - n / 2) * 0.25
    end
    [i, *keys, rng.rand(-40..40)]
  end
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows.each_slice(300) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  [%w[x f32 y], %w[y f64 x]].each_with_index do |(k, type, measure), i|
    groups = rows.select { |r| r[3] >= -20 }.group_by { |r| r[i + 1] }
    expected = groups.sort_by { |key, _| key || Float::INFINITY }.flat_map do |key, rs|
      vs = rs.map { |r| r[2 - i] }.compact
      [key, rs.length, rs.sum(&:last), vs.length, vs.empty? ? nil : vs.sum, *vs.minmax].map(&str)
    end
    [k, "#{k} + 0.0::#{type}"].each do |key|
      agg = "count(*), sum(v), count(#{measure}), sum(#{measure}), min(#{measure}), max(#{measure})"
      q(out, "RIIIRRR", "SELECT #{key}, #{agg} FROM t WHERE v >= -20 GROUP BY #{key} ORDER BY #{key}", expected)
    end
  end
  out.join("\n") + "\n"
end

# Keep every partial sum exactly representable at both widths. Adding
# zero removes the bare-column shape without changing any input.
def gen_leaf_float(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by query.order_by_keys
           query.order_by_topk query.order_by_expr query.limit query.offset query.comparison_order
           query.logical_connectives query.is_null types.i32 types.f32 types.f64 expr.arithmetic cast.operator]
  out = header(seed, req, "stored and computed float selections and reductions")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, x f32, y f64)")
  domain, stride = [[5, 1], [79, 1], [64, 4096]].fetch((seed - 1) % 3)
  rows = Array.new(1800) do |i|
    k = rng.rand(i < 600 ? 3 : domain) * stride
    [i, k, rng.rand(7).zero? ? nil : rng.rand(-50..50), rng.rand(9).zero? ? nil : rng.rand(-80..80)]
  end
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows.each_slice(300) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  kept = rows.select { |_, _, x, y| x.nil? || x > 0.1 && y && y <= 30 }
  totals = lambda do |rs|
    xs = rs.map { |r| r[2] }.compact
    ys = rs.map(&:last).compact
    [rs.length, xs.length, xs.empty? ? nil : xs.sum, *xs.minmax,
     ys.empty? ? nil : ys.sum, *ys.minmax].map(&str)
  end
  groups = kept.group_by { |r| r[1] }.sort
  ordered = kept.sort_by { |i, _, _, y| [y ? -y : 100, i] }
  [false, true].each do |computed|
    k, x, y = computed ? ["k + 0", "x + 0.0::f32", "y + 0.0::f64"] : %w[k x y]
    from = "FROM t WHERE #{x} IS NULL OR #{x} > 0.1::f64 AND #{y} <= 30.0::f32"
    agg = "count(*), count(#{x}), sum(#{x}), min(#{x}), max(#{x}), sum(#{y}), min(#{y}), max(#{y})"
    q(out, "IIRRRRRR", "SELECT #{agg} #{from}", totals.call(kept))
    q(out, "IIIRRRRRR", "SELECT #{k}, #{agg} #{from} GROUP BY #{k} ORDER BY #{k}",
      groups.flat_map { |key, rs| [str.call(key), *totals.call(rs)] })
    q(out, "I", "SELECT id #{from} ORDER BY #{y} DESC NULLS LAST, id LIMIT 13 OFFSET 5",
      ordered.drop(5).take(13).map { |row| row.first.to_s })
  end
  out.join("\n") + "\n"
end

def gen_leaf_small(seed)
  rng = Random.new(seed)
  # Keys on both sides of zero, then a sparse range sharing direct slots.
  domain, stride = [[5, 1], [79, 1], [64, 1024]].fetch((seed - 1) % 3)
  rows = Array.new(1800) do |i|
    k = (rng.rand(i < 600 ? 3 : domain) - domain / 2) * stride
    radius = [0, 100, 32_767][i / 600]
    v = rng.rand(-radius..radius)
    [i, rng.rand(11).zero? ? nil : k, rng.rand(7).zero? ? nil : v, rng.rand(-30..30)]
  end
  rows[254][2] = rows[255][2] = 32_767
  rows[256][2] = -32_768
  packed_integer_queries(seed, rows, "i16", seed.odd? ? -32_769 : -1, "IIIIII")
end

def gen_leaf_wide(seed)
  rng = Random.new(seed)
  stride = seed.even? ? 1 : 1 << 32
  rows = Array.new(1800) do |i|
    k = (1 << 38) + rng.rand(i < 600 ? 3 : 79) * stride
    radius = [0, 100, 30_000, 1_000_000_000, 1 << 61][i / 360]
    v = (1 << 36) + rng.rand(-radius..radius)
    [i, rng.rand(11).zero? ? nil : k, rng.rand(7).zero? ? nil : v, rng.rand(-30..30)]
  end
  rows[254][2] = rows[255][2] = (1 << 63) - 1
  rows[256][2] = -(1 << 63)
  packed_integer_queries(seed, rows, "i64", 1 << 38, "IIDIII")
end

# Adding zero preserves both endpoints. Force expression evaluation on
# the filter, aggregate operand, group key and first sort key.
def packed_integer_queries(seed, rows, type, cutoff, tags)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.group_by query.group_by_expr query.order_by query.order_by_keys
           query.order_by_topk query.order_by_expr query.limit query.offset query.comparison_order
           query.logical_connectives query.is_null types.i32 expr.arithmetic]
  req << "types.#{type}"
  req.concat(%w[types.decimal resource.cost_limit]) if type == "i64"
  req << "expr.case"
  out = header(seed, req, "mixed integer widths with #{type} keys and measures")
  stmt(out, "CREATE TABLE t (id #{type} PRIMARY KEY, k #{type}, v #{type}, n i32)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows.each_slice(300) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO t VALUES #{tuples.join(', ')}")
  end
  if type == "i64"
    # Independent validity matters when MAX is both a legal input and
    # the spare marker used by narrower slots. Also mix safe and unsafe
    # JS integer domains in consecutive windows of the same scan.
    ["v <= 9223372036854775807", "v > 68719476736 AND n < 20"].each_with_index do |test, i|
      pred = "(#{test}) OR k IS NULL"
      kept = rows.select { |_, k, v, n| k.nil? || v && (i.zero? || v > (1 << 36) && n < 20) }
      vs = kept.map { |r| r[2] }.compact
      expected = [kept.length, vs.length, *vs.minmax, kept.sum(&:last)].map(&str)
      [pred, "CASE WHEN #{pred} THEN TRUE ELSE FALSE END"].each do |filter|
        out << "# max_cost: 1000000"
        q(out, "IIIII", "SELECT count(*),count(v),min(v),max(v),sum(n) FROM t WHERE #{filter}", expected)
      end
    end
  end
  # The primary key has no stored column. Read it through a predicate,
  # a computed group key and both extrema, then force ordinary evaluation.
  selected = rows.map(&:first).reject { |id| (id % 3).zero? }
  expected = selected.group_by { |id| id % 17 }.sort.flat_map do |k, ids|
    [k, ids.size, *ids.minmax].map(&str)
  end
  ["id%3<>0", "CASE WHEN id%3<>0 THEN TRUE ELSE FALSE END"].each do |pred|
    q(out, "IIII", "SELECT id%17,count(*),min(id),max(id) FROM t WHERE #{pred} GROUP BY id%17 ORDER BY 1", expected)
  end
  kept = rows.select { |_, k, _, n| k.nil? || k > cutoff && n >= 0 }
  totals = lambda do |rs|
    vs = rs.map { |r| r[2] }.compact
    [rs.length, vs.length, vs.empty? ? nil : vs.sum, *vs.minmax, rs.sum(&:last)].map(&str)
  end
  groups = kept.group_by { |r| r[1] }.sort_by { |k, _| k || (1 << 63) }
  ordered = kept.sort_by { |i, _, v, _| [v ? -v : (1 << 63) + 1, i] }
  ["", " + 0"].each do |suffix|
    k, v = ["k", "v"].map { |x| x + suffix }
    from = "FROM t WHERE #{k} IS NULL OR #{k} > #{cutoff} AND n >= 0"
    agg = "count(*), count(#{v}), sum(#{v}), min(#{v}), max(#{v}), sum(n)"
    q(out, tags, "SELECT #{agg} #{from}", totals.call(kept))
    # Exercise sparse and dense extrema over the same nullable order keys.
    [-20, 0, 5, 20, 31].each do |bound|
      values = rows.filter_map { |_, _, value, n| value if n < bound }
      q(out, "II", "SELECT min(#{v}), max(#{v}) FROM t WHERE n < #{bound}", values.minmax.map(&str))
    end
    q(out, "I#{tags}", "SELECT #{k}, #{agg} #{from} GROUP BY #{k} ORDER BY #{k}",
      groups.flat_map { |key, rs| [str.call(key), *totals.call(rs)] })
    q(out, "II", "SELECT id, v #{from} ORDER BY #{v} DESC NULLS LAST, id LIMIT 13 OFFSET 5",
      ordered.drop(5).take(13).flat_map { |i, _, x, _| [i, x].map(&str) })
  end
  out.join("\n") + "\n"
end

# A computed first key forces eager key evaluation. The direct form
# can narrow the heap input using the stored integer slots.
def gen_leaf_sort(seed)
  extra = %w[query.order_by query.order_by_keys query.order_by_expr query.order_by_topk
             query.limit query.offset]
  out, rows, str = seed_leaf_projections(seed, "packed blocking sort", extra)
  kept = rows.select { |_, _, _, v| v.nil? || v >= -75 }
  ascending = kept.sort_by { |i, k, _, _| [k || (1 << 31), -i] }
  descending = kept.sort_by { |i, k, _, _| [k ? -k : -(1 << 31), i] }
  # Project text that plays no role in ranking. Compare the blocking heap
  # with a computed sort key and an independently ordered slice.
  window = rows.sort_by { |i, k, _, _| [k ? -k : (1 << 31), i] }.drop(7).take(19)
  ["k", "k + 0"].each do |key|
    q(out, "ITI", "SELECT id, s, k FROM t ORDER BY #{key} DESC NULLS LAST, id LIMIT 19 OFFSET 7",
      window.flat_map { |i, k, s, _| [i, s, k].map(&str) })
  end
  text = rows.select { |_, _, s, v| s&.start_with?("東") || v.nil? }
  text.sort_by! { |i, k, _, _| [k ? -k : (1 << 31), -i] }
  ["k", "k + 0"].each do |key|
    base = "SELECT id, k FROM t WHERE v IS NULL OR v >= -75 ORDER BY #{key}"
    flat = ->(rs) { rs.flat_map { |i, k, _, _| [i, k].map(&str) } }
    q(out, "II", "#{base} ASC NULLS LAST, id DESC LIMIT 17 OFFSET 9", flat.call(ascending.drop(9).take(17)))
    q(out, "II", "#{base} DESC NULLS FIRST, id LIMIT 11 OFFSET 64", flat.call(descending.drop(64).take(11)))
    q(out, "II", "#{base} ASC NULLS LAST, id DESC LIMIT 0", [])
    q(out, "II", "SELECT id, k FROM t WHERE s LIKE '東%' OR v IS NULL ORDER BY #{key} DESC NULLS LAST, id DESC", flat.call(text))
  end
  out.join("\n") + "\n"
end

def gen_leaf_minmax(seed)
  out, values = seed_leaf_integers(seed, "packed integer MIN/MAX")
  extrema = values.minmax.map(&:to_s)
  %w[v v+0].each do |arg|
    q(out, "II", "SELECT min(#{arg}), max(#{arg}) FROM t", extrema)
  end
  out.join("\n") + "\n"
end

def gen_leaf_sum(seed)
  out, values, rows = seed_leaf_integers(seed, "packed integer COUNT and SUM")
  # COUNT(1) forces an expression operand and includes rows with a NULL v.
  ["*", "1"].each { |arg| q(out, "I", "SELECT count(#{arg}) FROM t", [rows.to_s]) }
  expected = [rows.to_s, values.length.to_s, values.sum.to_s]
  ["v", "v + 0"].each do |arg|
    q(out, "III", "SELECT count(*), count(#{arg}), sum(#{arg}) FROM t", expected)
  end
  out.join("\n") + "\n"
end

# Adding zero to the filtered column forces expression evaluation. Choose
# an actual dense value to distinguish strict and inclusive comparisons.
def gen_leaf_range(seed)
  out, values = seed_leaf_integers(seed, "packed integer range folds", %w[query.where_eq query.comparison_order])
  k = values.first
  { "=" => :==, "<>" => :!=, "<" => :<, "<=" => :<=, ">" => :>, ">=" => :>= }.each do |sql, op|
    matches = values.select { |v| v.public_send(op, k) }
    expected = [matches.length.to_s, matches.empty? ? "NULL" : matches.sum.to_s]
    extrema = matches.minmax.map { |v| v.nil? ? "NULL" : v.to_s }
    ["v", "(v + 0)"].each do |expr|
      q(out, "II", "SELECT count(*), sum(v) FROM t WHERE #{expr} #{sql} #{k}", expected)
      q(out, "II", "SELECT min(v), max(v) FROM t WHERE #{expr} #{sql} #{k}", extrema)
      q(out, "IIII", "SELECT count(*), sum(v), min(v), max(v) FROM t WHERE #{expr} #{sql} #{k}",
        expected + extrema)
    end
  end
  out.join("\n") + "\n"
end

# --- scenario: plan-time constant folding ------------------------------------------------------
# `opt` spells each constant expression with literals, which fold at plan time (planner.md §3.7);
# `ref` binds every literal as a parameter (`$k::i32`), which is never folded and so is evaluated
# per row. Both must return the rows computed here under three-valued logic.
def gen_constant_folding(seed)
  rng = Random.new(seed)
  rows = (1..30).to_a.sample(8, random: rng).sort.map { |id| [id, rng.rand < 0.2 ? nil : rng.rand(-20..20)] }
  lit = ->(v) { v.nil? ? "NULL" : v.to_s }

  # A random integer expression: [literal spelling, parameter spelling, value]. Literals stay small
  # and the depth shallow, so no node can overflow i32.
  gen_expr = lambda do |depth, params|
    if depth.zero? || rng.rand < 0.3
      v = rng.rand < 0.1 ? nil : rng.rand(-6..6)
      params << v
      next [v.nil? ? "NULL::i32" : v.to_s, "$#{params.size}::i32", v]
    end
    case rng.rand(4)
    when 0
      op = %w[+ - *].sample(random: rng)
      l = gen_expr.call(depth - 1, params)
      r = gen_expr.call(depth - 1, params)
      v = l[2].nil? || r[2].nil? ? nil : l[2].send(op, r[2])
      ["(#{l[0]} #{op} #{r[0]})", "(#{l[1]} #{op} #{r[1]})", v]
    when 1
      a = gen_expr.call(depth - 1, params)
      b = gen_expr.call(depth - 1, params)
      t = gen_expr.call(depth - 1, params)
      e = gen_expr.call(depth - 1, params)
      cond = a[2].nil? || b[2].nil? ? nil : a[2] < b[2]
      ["CASE WHEN #{a[0]} < #{b[0]} THEN #{t[0]} ELSE #{e[0]} END",
       "CASE WHEN #{a[1]} < #{b[1]} THEN #{t[1]} ELSE #{e[1]} END", cond ? t[2] : e[2]]
    when 2
      a = gen_expr.call(depth - 1, params)
      b = gen_expr.call(depth - 1, params)
      ["COALESCE(#{a[0]}, #{b[0]})", "COALESCE(#{a[1]}, #{b[1]})", a[2].nil? ? b[2] : a[2]]
    else
      a = gen_expr.call(depth - 1, params)
      ["(- #{a[0]})", "(- #{a[1]})", a[2].nil? ? nil : -a[2]]
    end
  end
  cmp = { "=" => :==, "<>" => :!=, "<" => :<, "<=" => :<=, ">" => :>, ">=" => :>= }
  cmp3 = ->(a, op, b) { a.nil? || b.nil? ? nil : a.send(cmp[op], b) }
  and3 = ->(a, b) { a == false || b == false ? false : (a.nil? || b.nil? ? nil : true) }
  or3 = ->(a, b) { a == true || b == true ? true : (a.nil? || b.nil? ? nil : false) }
  pair = lambda do |out, sql_opt, sql_ref, params, coltypes, exp|
    out << "# folded (literals)"
    q(out, coltypes, sql_opt, exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: #{params.map { |v| lit.call(v) }.join(', ')}"
    q(out, coltypes, sql_ref, exp)
  end

  out = header(seed, CONSTANT_FOLDING_REQ, "plan-time constant folding (folded vs bound)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, x i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, x| "(#{id}, #{lit.call(x)})" }.join(', ')}")

  # A column compared with a constant expression.
  4.times do
    params = []
    e = gen_expr.call(3, params)
    op = cmp.keys.sample(random: rng)
    exp = rows.select { |_, x| cmp3.call(x, op, e[2]) == true }.map { |id, _| id.to_s }
    pair.call(out, "SELECT id FROM t WHERE x #{op} #{e[0]} ORDER BY id",
              "SELECT id FROM t WHERE x #{op} #{e[1]} ORDER BY id", params, "I", exp)
  end

  # A constant expression in the select list.
  2.times do
    params = []
    e = gen_expr.call(3, params)
    exp = rows.flat_map { |id, _| [id.to_s, lit.call(e[2])] }
    pair.call(out, "SELECT id, #{e[0]} FROM t ORDER BY id", "SELECT id, #{e[1]} FROM t ORDER BY id",
              params, "II", exp)
  end

  # A constant comparison as an AND / OR / NOT operand beside a column predicate, on either side.
  6.times do
    params = []
    a = gen_expr.call(2, params)
    b = gen_expr.call(2, params)
    op = cmp.keys.sample(random: rng)
    c = cmp3.call(a[2], op, b[2])
    k = rng.rand(-10..10)
    params << k
    conn = %w[AND OR].sample(random: rng)
    neg = rng.rand < 0.3
    const_opt = "#{neg ? 'NOT ' : ''}(#{a[0]} #{op} #{b[0]})"
    const_ref = "#{neg ? 'NOT ' : ''}(#{a[1]} #{op} #{b[1]})"
    cval = neg && !c.nil? ? !c : c
    col_ref = "x > $#{params.size}::i32"
    left = rng.rand < 0.5
    pred_opt = left ? "#{const_opt} #{conn} x > #{k}" : "x > #{k} #{conn} #{const_opt}"
    pred_ref = left ? "#{const_ref} #{conn} #{col_ref}" : "#{col_ref} #{conn} #{const_ref}"
    exp = rows.select do |_, x|
      col = cmp3.call(x, ">", k)
      (conn == "AND" ? and3.call(cval, col) : or3.call(cval, col)) == true
    end.map { |id, _| id.to_s }
    pair.call(out, "SELECT id FROM t WHERE #{pred_opt} ORDER BY id",
              "SELECT id FROM t WHERE #{pred_ref} ORDER BY id", params, "I", exp)
  end

  # A constant subtree in an ORDER BY key and a GROUP BY key (planner.md §3.7).
  2.times do
    params = []
    e = gen_expr.call(3, params)
    shifted = rows.map { |id, x| [id, x.nil? || e[2].nil? ? nil : x + e[2]] }
    exp = shifted.sort_by { |id, v| [v.nil? ? 1 : 0, v || 0, id] }.map { |id, _| id.to_s }
    pair.call(out, "SELECT id FROM t ORDER BY x + #{e[0]}, id",
              "SELECT id FROM t ORDER BY x + #{e[1]}, id", params, "I", exp)
    groups = shifted.group_by { |_, v| v }.map { |v, members| [v, members.size] }
    exp = groups.sort_by { |v, _| [v.nil? ? 1 : 0, v || 0] }.flat_map { |v, n| [lit.call(v), n.to_s] }
    pair.call(out, "SELECT x + #{e[0]}, count(*) FROM t GROUP BY x + #{e[0]} ORDER BY 1",
              "SELECT x + #{e[1]}, count(*) FROM t GROUP BY x + #{e[1]} ORDER BY 1", params, "II", exp)
  end

  # CASE / COALESCE arm pruning (planner.md §3.7): constant conditions and arguments beside column
  # arms. The literal spelling prunes the constant FALSE / NULL arms (and everything after a TRUE
  # one) at plan time; the bound spelling evaluates every arm per row.
  4.times do
    pc = []
    c1 = gen_expr.call(1, pc)
    d1 = gen_expr.call(1, pc)
    c2 = gen_expr.call(1, pc)
    d2 = gen_expr.call(1, pc)
    r2 = gen_expr.call(1, pc)
    pn = []
    n1 = gen_expr.call(1, pn)
    n2 = gen_expr.call(1, pn)
    w1 = cmp3.call(c1[2], "<", d1[2])
    w2 = cmp3.call(c2[2], "<", d2[2])
    case_of = lambda do |x|
      if w1 == true then x
      elsif w2 == true then r2[2]
      else x.nil? ? nil : x + 1
      end
    end
    coalesce_of = ->(x) { [n1[2], x, n2[2]].compact.first }
    cs = ->(i) { "CASE WHEN #{c1[i]} < #{d1[i]} THEN x WHEN #{c2[i]} < #{d2[i]} THEN #{r2[i]} ELSE x + 1 END" }
    co = ->(i) { "COALESCE(#{n1[i]}, x, #{n2[i]})" }
    k = rng.rand(-6..6)
    [[cs, case_of, pc, "<="], [co, coalesce_of, pn, ">"]].each do |sp, fn, params, op|
      exp = rows.flat_map { |id, x| [id.to_s, lit.call(fn.call(x))] }
      pair.call(out, "SELECT id, #{sp.call(0)} FROM t ORDER BY id",
                "SELECT id, #{sp.call(1)} FROM t ORDER BY id", params, "II", exp)
      exp = rows.select { |_, x| cmp3.call(fn.call(x), op, k) == true }.map { |id, _| id.to_s }
      pair.call(out, "SELECT id FROM t WHERE #{sp.call(0)} #{op} #{k} ORDER BY id",
                "SELECT id FROM t WHERE #{sp.call(1)} #{op} #{k} ORDER BY id", params, "I", exp)
    end
  end

  # Non-trapping built-in calls and LIKE over constants (planner.md §3.7): `length`, `strpos`,
  # `sign`, `lower`, `left`, `md5` and a LIKE match fold; the bound spelling evaluates them per row.
  words = %w[ab Abc aBC xyz abab Hello hello]
  3.times do
    w = words.sample(random: rng)
    v = words.sample(random: rng)
    n = rng.rand(-3..3)
    pat = ["#{v[0]}%", "%#{v[-1]}", "_#{v[1..]}", v].sample(random: rng)
    k = rng.rand(-2..4)
    like = File.fnmatch?(pat.tr("%_", "*?"), w, File::FNM_DOTMATCH)
    val = w.length + (w.index(v[0]) ? w.index(v[0]) + 1 : 0) + (n <=> 0) + (w.downcase[0, 2] == v.downcase[0, 2] ? 1 : 0)
    opt = "length('#{w}') + strpos('#{w}', '#{v[0]}') + sign(#{n}) + " \
          "CASE WHEN lower(left('#{w}', 2)) = lower(left('#{v}', 2)) THEN 1 ELSE 0 END"
    ref = "length($1::text) + strpos($1::text, $2::text) + sign($3::i32) + " \
          "CASE WHEN lower(left($1::text, 2)) = lower(left($4::text, 2)) THEN 1 ELSE 0 END"
    params = [w, v[0], n, v]
    lq = ->(x) { "'#{x}'" }
    out << "# folded (literals)"
    exp = rows.select { |_, x| cmp3.call(x, "<", val) == true }.map { |id, _| id.to_s }
    q(out, "I", "SELECT id FROM t WHERE x < #{opt} ORDER BY id", exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: #{lq.call(w)}, #{lq.call(v[0])}, #{n}, #{lq.call(v)}"
    q(out, "I", "SELECT id FROM t WHERE x < #{ref} ORDER BY id", exp)
    exp = rows.select { |_, x| like || cmp3.call(x, ">", k) == true }.map { |id, _| id.to_s }
    out << "# folded (literals)"
    q(out, "I", "SELECT id FROM t WHERE '#{w}' LIKE '#{pat}' OR x > #{k} ORDER BY id", exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: #{lq.call(w)}, #{lq.call(pat)}"
    q(out, "I", "SELECT id FROM t WHERE $1::text LIKE $2::text OR x > #{k} ORDER BY id", exp)
    out << "# folded (literals)"
    q(out, "T", "SELECT md5(lower('#{w}')) FROM t WHERE id = #{rows.first[0]}", [Digest::MD5.hexdigest(w.downcase)])
    out << "# evaluated per row (every literal bound)"
    out << "# params: #{lq.call(w)}"
    q(out, "T", "SELECT md5(lower($1::text)) FROM t WHERE id = #{rows.first[0]}", [Digest::MD5.hexdigest(w.downcase)])
  end

  # Immutable built-in calls that may trap (builtin-registration.md D7): `abs`, `gcd`, `chr` and
  # `ascii` fold over constants; a raising call (`chr(-1)`, 22023) is left as written, so behind a
  # conjunct no row passes it is never reached in either spelling.
  3.times do
    n = rng.rand(-9..9)
    g = rng.rand(1..12)
    c = rng.rand(65..90)
    val = n.abs + g.gcd(6) + (c - 64)
    lq = ->(x) { "'#{x}'" }
    exp = rows.select { |_, x| cmp3.call(x, "<", val) == true }.map { |id, _| id.to_s }
    out << "# folded (literals)"
    q(out, "I", "SELECT id FROM t WHERE x < abs(#{n}) + gcd(#{g}, 6) + ascii(chr(#{c})) - 64 ORDER BY id", exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: #{n}, #{g}, #{c}"
    q(out, "I", "SELECT id FROM t WHERE x < abs($1::i32) + gcd($2::i32, 6) + ascii(chr($3::i32)) - 64 ORDER BY id", exp)
    out << "# folded (literals): the raising call stays unfolded and unreached"
    q(out, "I", "SELECT id FROM t WHERE id > 1000 AND chr(-1) = #{lq.call('a')} ORDER BY id", [])
    out << "# evaluated per row (every literal bound)"
    out << "# params: -1"
    q(out, "I", "SELECT id FROM t WHERE id > 1000 AND chr($1::i32) = #{lq.call('a')} ORDER BY id", [])
  end

  # Date, timestamp, and interval arithmetic over constants (planner.md §3.7): the day count of a
  # date difference and an interval product's rendering, folded vs bound.
  2.times do
    base = Date.new(2024, 1, 1) + rng.rand(0..400)
    n = rng.rand(-6..6)
    m = rng.rand(1..9)
    k = rng.rand(1..4)
    ds = base.strftime("%Y-%m-%d")
    exp = rows.select { |_, x| cmp3.call(x, "<", n + m) == true }.map { |id, _| id.to_s }
    out << "# folded (literals)"
    q(out, "I", "SELECT id FROM t WHERE x < ((date '#{ds}' + #{n}) + #{m}) - date '#{ds}' ORDER BY id", exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: '#{ds}', #{n}, #{m}"
    q(out, "I", "SELECT id FROM t WHERE x < (($1::date + $2::i32) + $3::i32) - $1::date ORDER BY id", exp)
    hours = m * k
    render = hours.zero? ? "00:00:00" : format("%02d:00:00", hours)
    # PostgreSQL's interval output signs the time part `+` after a negative day count.
    exp = ["#{n.abs} #{n == 1 ? 'day' : 'days'}".then { |d| n.zero? ? render : "#{n.negative? ? '-' : ''}#{d} #{n.negative? ? '+' : ''}#{render}" }]
    out << "# folded (literals)"
    q(out, "T", "SELECT CAST(interval '#{n} days' + interval '#{m} hours' * #{k} AS text) FROM t WHERE id = #{rows.first[0]}", exp)
    out << "# evaluated per row (every literal bound)"
    out << "# params: '#{n} days', '#{m} hours', #{k}"
    q(out, "T", "SELECT CAST($1::interval + $2::interval * $3::i32 AS text) FROM t WHERE id = #{rows.first[0]}", exp)
    ts = "#{ds} 0#{rng.rand(0..9)}:30:00"
    exp = rows.select { |_, x| cmp3.call(x, "<=", k) == true }.map { |id, _| id.to_s }
    out << "# folded (literals)"
    q(out, "I", "SELECT id FROM t WHERE timestamp '#{ts}' + interval '#{k} days' > timestamp '#{ts}' + x * interval '1 day' ORDER BY id", exp.reject { |id| rows.find { |r| r[0].to_s == id }[1] == k })
    out << "# evaluated per row (every literal bound)"
    out << "# params: '#{ts}', '#{k} days'"
    q(out, "I", "SELECT id FROM t WHERE $1::timestamp + $2::interval > $1::timestamp + x * interval '1 day' ORDER BY id", exp.reject { |id| rows.find { |r| r[0].to_s == id }[1] == k })

    # The same wall clock at two offsets. Both the ordering and the difference use UTC.
    early = "'#{ts}+0#{k}'"
    late = "'#{ts}+00'"
    pair.call(out, "SELECT timestamptz #{early} < timestamptz #{late}, timestamptz #{late} - timestamptz #{early} FROM t WHERE id = #{rows.first[0]}",
              "SELECT $1::timestamptz < $2::timestamptz, $2::timestamptz - $1::timestamptz FROM t WHERE id = #{rows.first[0]}",
              [early, late], "BT", ["true", format("%02d:00:00", k)])
  end

  # INSERT … VALUES, UPDATE … SET and RETURNING: the constant spelling inserts / assigns / returns
  # what the bound spelling does (each into its own row).
  stmt(out, "CREATE TABLE w (id i32 PRIMARY KEY, a i32)")
  2.times do |j|
    params = []
    e = gen_expr.call(3, params)
    k = 100 + 2 * j
    pair.call(out, "INSERT INTO w VALUES (#{k}, #{e[0]}) RETURNING id - #{k}, a",
              "INSERT INTO w VALUES (#{k + 1}, #{e[1]}) RETURNING id - #{k + 1}, a", params, "II",
              ["0", lit.call(e[2])])
    params = []
    f = gen_expr.call(3, params)
    g = f[2].nil? ? nil : f[2] * 2
    pair.call(out, "UPDATE w SET a = #{f[0]} WHERE id = #{k} RETURNING a, (#{f[0]}) * 2",
              "UPDATE w SET a = #{f[1]} WHERE id = #{k + 1} RETURNING a, (#{f[1]}) * 2", params, "II",
              [lit.call(f[2]), lit.call(g)])
  end

  out.join("\n") + "\n"
end

# --- scenario: WHERE contradiction ------------------------------------------------------------
def gen_contradiction(seed)
  rng = Random.new(seed)
  rows = (1..30).to_a.sample(8, random: rng).sort.map do |id|
    [id, rng.rand < 0.2 ? nil : rng.rand(-5..15), %w[p q r s].sample(random: rng)]
  end
  ids = ->(sel) { sel.map { |id, _, _| id.to_s } }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }

  out = header(seed, CONTRADICTION_REQ, "WHERE contradiction (proven-empty vs scanned)")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, x i32, s text)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, x, s| "(#{id}, #{lit.call(x)}, '#{s}')" }.join(', ')}")

  lo = rng.rand(-5..10)
  hi = lo + rng.rand(0..5)
  k1 = rng.rand(-5..15)
  k2 = k1 + rng.rand(1..4)
  sv = %w[p q r s].sample(2, random: rng)
  contradictions = [
    "x > #{hi} AND x < #{lo}",
    "x >= #{hi + 1} AND x <= #{hi}",
    "x = #{k1} AND x = #{k2}",
    "x = #{k1} AND x > #{k1}",
    "x = NULL",
    "s = '#{sv[0]}' AND s = '#{sv[1]}'",
  ]
  contradictions.each do |pred|
    # `x + 0` / `(s = 'v') = true` keep the predicate but hide the bare column from the proof.
    scan = pred.gsub(/\bx /, "x + 0 ").gsub(/\bs = ('\w')/) { "(s = #{Regexp.last_match(1)}) = true" }
    out << "# proven contradiction: `#{pred}` reads nothing"
    q(out, "I", "SELECT id FROM t WHERE #{pred} ORDER BY id", [])
    out << "# unproven spelling scans — MUST also be empty"
    q(out, "I", "SELECT id FROM t WHERE #{scan} ORDER BY id", [])
    out << "# an ungrouped aggregate still returns its row"
    q(out, "I", "SELECT count(*) FROM t WHERE #{pred}", ["0"])
    q(out, "I", "SELECT count(*) FROM t AS u JOIN t ON u.id = t.id WHERE #{pred.gsub(/\b(x|s) /) { "t.#{Regexp.last_match(1)} " }}", ["0"])
  end

  near = [
    ["x >= #{lo} AND x <= #{lo}", ->(x) { !x.nil? && x == lo }],
    ["x > #{lo} AND x < #{hi + 2}", ->(x) { !x.nil? && x > lo && x < hi + 2 }],
    ["x = #{k1} AND x >= #{k1}", ->(x) { !x.nil? && x == k1 }],
  ]
  near.each do |pred, fn|
    exp = ids.call(rows.select { |_, x, _| fn.call(x) })
    out << "# satisfiable near miss `#{pred}`"
    q(out, "I", "SELECT id FROM t WHERE #{pred} ORDER BY id", exp)
    q(out, "I", "SELECT id FROM t WHERE #{pred.gsub(/\bx /, 'x + 0 ')} ORDER BY id", exp)
  end

  out.join("\n") + "\n"
end

# --- scenario: filter conjunct order -------------------------------------------------------------
# `K / d` truncates toward zero (PostgreSQL integer division). Each predicate is written with the
# trapping division first and again guard-first; the cost order runs the cheaper guard first in both.
def gen_conjunct_order(seed)
  rng = Random.new(seed)
  rows = (1..30).to_a.sample(10, random: rng).sort.map do |id|
    d = rng.rand < 0.15 ? nil : [0, 0, *(-6..20).to_a].sample(random: rng)
    g = rng.rand < 0.2 ? nil : rng.rand(-2..3)
    [id, d, g]
  end
  rows[rng.rand(rows.size)][1] = 0 # at least one row a written-first division would trap on
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  div = ->(a, b) { q = a.abs / b.abs; (a.negative? ^ b.negative?) ? -q : q }
  k = rng.rand(20..100)
  m = rng.rand(-3..8)
  ok = ->(d) { !d.nil? && d != 0 && div.call(k, d) > m }
  ids = ->(sel) { sel.map { |id, _, _| id.to_s } }

  out = header(seed, CONJUNCT_ORDER_REQ, "filter conjunct order (guard written second vs first)",
               note: ["# The cost-ordered filter runs `d <> 0` before `#{k} / d > #{m}` either way round.",
                      "# Expected rows known by construction; no oracle."])
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, d i32, g i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, d, g| "(#{id}, #{lit.call(d)}, #{lit.call(g)})" }.join(', ')}")

  where = ids.call(rows.select { |_, d, _| ok.call(d) })
  out << "# WHERE: guard second, then first — MUST match"
  q(out, "I", "SELECT id FROM t WHERE #{k} / d > #{m} AND d <> 0 ORDER BY id", where)
  q(out, "I", "SELECT id FROM t WHERE d <> 0 AND #{k} / d > #{m} ORDER BY id", where)

  chain = ids.call(rows.select { |_, d, g| !g.nil? && g.positive? && ok.call(d) })
  out << "# a three-conjunct chain whose NULL-bearing guard `g > 0` also stops the filter"
  q(out, "I", "SELECT id FROM t WHERE #{k} / d > #{m} AND g > 0 AND d <> 0 ORDER BY id", chain)
  q(out, "I", "SELECT id FROM t WHERE g > 0 AND d <> 0 AND #{k} / d > #{m} ORDER BY id", chain)

  pairs = rows.select { |_, d, _| ok.call(d) }.flat_map { |id, _, _| [id.to_s, id.to_s] }
  out << "# an INNER join's ON"
  q(out, "II", "SELECT a.id, b.id FROM t a JOIN t b ON a.id = b.id AND #{k} / b.d > #{m} AND b.d <> 0 ORDER BY a.id", pairs)

  out << "# HAVING"
  q(out, "I", "SELECT id FROM t GROUP BY id, d HAVING #{k} / d > #{m} AND d <> 0 ORDER BY id", where)

  out << "# a guard pushed into a derived body sorts with the body's own WHERE"
  q(out, "I", "SELECT id FROM (SELECT id, d FROM t WHERE #{k} / d > #{m}) s WHERE d <> 0 ORDER BY id", where)

  out.join("\n") + "\n"
end

# --- scenario: UPDATE/DELETE WHERE contradiction ------------------------------------------------
# `opt` runs each mutation with a proven-contradictory WHERE; `ref` runs it with every bare column
# spelled `x + 0` / `(s = 'v') = true`, which the proof cannot see, so it scans. Neither may change a
# row. Satisfiable near-miss mutations then run on both and must reach the same end state.
def gen_dml_contradiction(seed)
  rng = Random.new(seed)
  rows = (1..30).to_a.sample(8, random: rng).sort.map do |id|
    [id, rng.rand < 0.2 ? nil : rng.rand(-5..15), %w[p q r s].sample(random: rng)]
  end
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  flat = ->(rs) { rs.flat_map { |id, x, s| [id.to_s, lit.call(x), s] } }
  hide = ->(pred) { pred.gsub(/\bx /, "x + 0 ").gsub(/\bs = ('\w')/) { "(s = #{Regexp.last_match(1)}) = true" } }
  check = lambda do |out, label, rs|
    out << "# #{label}: proven and scanned mutations reach the same state"
    q(out, "IIT", "SELECT id, x, s FROM opt ORDER BY id", flat.call(rs))
    q(out, "IIT", "SELECT id, x, s FROM ref ORDER BY id", flat.call(rs))
  end

  out = header(seed, DML_CONTRADICTION_REQ, "UPDATE/DELETE WHERE contradiction (proven-empty vs scanned)")
  %w[opt ref].each do |name|
    stmt(out, "CREATE TABLE #{name} (id i32 PRIMARY KEY, x i32, s text)")
    stmt(out, "INSERT INTO #{name} VALUES #{rows.map { |id, x, s| "(#{id}, #{lit.call(x)}, '#{s}')" }.join(', ')}")
  end

  lo = rng.rand(-5..10)
  hi = lo + rng.rand(0..5)
  k1 = rng.rand(-5..15)
  k2 = k1 + rng.rand(1..4)
  sv = %w[p q r s].sample(2, random: rng)
  contradictions = [
    "x > #{hi} AND x < #{lo}",
    "x >= #{hi + 1} AND x <= #{hi}",
    "x = #{k1} AND x = #{k2}",
    "x = #{k1} AND x > #{k1}",
    "x = NULL",
    "s = '#{sv[0]}' AND s = '#{sv[1]}'",
  ]
  contradictions.each_with_index do |pred, i|
    if i.even?
      stmt(out, "UPDATE opt SET x = 100, s = 'z' WHERE #{pred}")
      stmt(out, "UPDATE ref SET x = 100, s = 'z' WHERE #{hide.call(pred)}")
    else
      stmt(out, "DELETE FROM opt WHERE #{pred}")
      stmt(out, "DELETE FROM ref WHERE #{hide.call(pred)}")
    end
  end
  check.call(out, "contradictory UPDATE/DELETE", rows)

  # Satisfiable near misses: a touching closed range, and an equality inside a closed range.
  stmt(out, "UPDATE opt SET s = 'z' WHERE x >= #{lo} AND x <= #{lo}")
  stmt(out, "UPDATE ref SET s = 'z' WHERE x + 0 >= #{lo} AND x + 0 <= #{lo}")
  rows = rows.map { |id, x, s| !x.nil? && x == lo ? [id, x, "z"] : [id, x, s] }
  stmt(out, "DELETE FROM opt WHERE x = #{k1} AND x >= #{k1}")
  stmt(out, "DELETE FROM ref WHERE x + 0 = #{k1} AND x + 0 >= #{k1}")
  rows = rows.reject { |_, x, _| !x.nil? && x == k1 }
  check.call(out, "satisfiable near-miss UPDATE/DELETE", rows)

  out.join("\n") + "\n"
end

# --- scenario: ON pushdown ---------------------------------------------------------------------
def gen_on_pushdown(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  a = (1..20).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  b = (101..120).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(2..6), val.call] }
  c = (201..220).to_a.sample(4, random: rng).sort.map { |id| [id, rng.rand(1..6)] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = lambda do |col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0 + 0")]
  end
  ids = ->(pairs) { pairs.map { |row| row.map { |r| r&.first } } }

  out = header(seed, ON_PUSHDOWN_REQ, "ON pushdown (pushed vs ON-resident conjuncts)")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32, w i32)")
  stmt(out, "CREATE TABLE c (id i32 PRIMARY KEY, k i32)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |id, k, w| "(#{id}, #{k}, #{lit.call(w)})" }.join(', ')}")
  stmt(out, "INSERT INTO c VALUES #{c.map { |id, k| "(#{id}, #{k})" }.join(', ')}")

  # Every join kind with one conjunct per side in the ON: `on` decides a pair.
  %w[INNER LEFT RIGHT FULL].each do |kind|
    pa_sql, pa, pa_scan = pick.call("a.v")
    pb_sql, pb, pb_scan = pick.call("b.w")
    on = ->(ar, br) { ar[1] == br[1] && pa.call(ar[2]) == true && pb.call(br[2]) == true }
    pairs = a.flat_map { |ar| b.select { |br| on.call(ar, br) }.map { |br| [ar, br] } }
    rows = pairs.dup
    rows += a.reject { |ar| b.any? { |br| on.call(ar, br) } }.map { |ar| [ar, nil] } if %w[LEFT FULL].include?(kind)
    rows += b.reject { |br| a.any? { |ar| on.call(ar, br) } }.map { |br| [nil, br] } if %w[RIGHT FULL].include?(kind)
    sql = ->(pa_x, pb_x) { "SELECT a.id, b.id FROM a #{kind} JOIN b ON a.k = b.k AND #{pa_x} AND #{pb_x} ORDER BY a.id, b.id" }
    out << "# #{kind}: one ON conjunct per side (pushed only to a side the join NULL-extends, or INNER)"
    q(out, "II", sql.call(pa_sql, pb_sql), flat.call(ids.call(rows)))
    out << "# the same conjuncts over `+ 0 + 0` stay in the ON — MUST match"
    q(out, "II", sql.call(pa_scan, pb_scan), flat.call(ids.call(rows)))
  end

  # A derived table on the NULL-extended side: the ON conjunct moves into its body.
  pb_sql, pb, pb_scan = pick.call("d.w")
  on = ->(ar, br) { ar[1] == br[1] && pb.call(br[2]) == true }
  rows = a.flat_map { |ar| (m = b.select { |br| on.call(ar, br) }).empty? ? [[ar, nil]] : m.map { |br| [ar, br] } }
  sql = ->(pb_x) { "SELECT a.id, d.id FROM a LEFT JOIN (SELECT id, k, w FROM b) d ON a.k = d.k AND #{pb_x} ORDER BY a.id, d.id" }
  out << "# LEFT JOIN a derived table: the NULL-extended side's conjunct moves into the body"
  q(out, "II", sql.call(pb_sql), flat.call(ids.call(rows)))
  out << "# unpushed spelling — MUST match"
  q(out, "II", sql.call(pb_scan), flat.call(ids.call(rows)))

  # Three relations: b is NULL-extended by the LEFT JOIN, so the later INNER ON's b conjunct must
  # stay in the ON; the a and c conjuncts move.
  pa_sql, pa, pa_scan = pick.call("a.v")
  pb_sql, pb, pb_scan = pick.call("b.w")
  pc_sql, pc, pc_scan = pick.call("c.k")
  ab = a.flat_map { |ar| (m = b.select { |br| br[1] == ar[1] }).empty? ? [[ar, nil]] : m.map { |br| [ar, br] } }
  rows = ab.flat_map do |ar, br|
    c.select { |cr| cr[1] == ar[1] && pa.call(ar[2]) == true && pb.call(br&.at(2)) == true && pc.call(cr[1]) == true }
     .map { |cr| [ar, br, cr] }
  end
  three = lambda do |pa_x, pb_x, pc_x|
    "SELECT a.id, b.id, c.id FROM a LEFT JOIN b ON a.k = b.k JOIN c ON c.k = a.k AND #{pa_x} AND #{pb_x} AND #{pc_x} " \
      "ORDER BY a.id, b.id, c.id"
  end
  out << "# three relations: a conjunct on the earlier NULL-extended b stays in the later ON"
  q(out, "III", three.call(pa_sql, pb_sql, pc_sql), flat.call(ids.call(rows)))
  out << "# unpushed spelling — MUST match"
  q(out, "III", three.call(pa_scan, pb_scan, pc_scan), flat.call(ids.call(rows)))

  out.join("\n") + "\n"
end

# --- scenario: pushdown into derived tables and onto computed relations ---------------------------
# --- scenario: WHERE pushdown into a DISTINCT ON body vs an OFFSET 0 fence ------------------------
def gen_distinct_on_pushdown(seed)
  rng = Random.new(seed)
  ids = (1..40).to_a.sample(rng.rand(10..16), random: rng).sort
  # k repeats and is sometimes NULL (one class); v decides the kept row, ties broken by id.
  t = ids.map { |id| [id, rng.rand(5).zero? ? nil : rng.rand(1..5), rng.rand(0..9)] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] } # ASC NULLS LAST
  # DISTINCT ON (k) ... ORDER BY k, v DESC, id: per class the highest v, then the lowest id.
  kept = t.sort_by { |id, k, v| [nkey.call(k), -v, id] }.chunk_while { |a, b| a[1] == b[1] }.map(&:first)
  flat = ->(rows) { rows.flat_map { |id, k, v| [id.to_s, lit.call(k), v.to_s] } }
  c = rng.rand(1..5)
  d = rng.rand(1..5)
  e = rng.rand(0..9)
  preds = [
    ["k = #{c}", ->(_, k, _) { k == c }],
    ["k > #{c}", ->(_, k, _) { !k.nil? && k > c }],
    ["k IS NULL", ->(_, k, _) { k.nil? }],
    ["k IS NOT NULL AND k <= #{c}", ->(_, k, _) { !k.nil? && k <= c }],
    ["(k = #{c} OR k = #{d})", ->(_, k, _) { k == c || k == d }],
    ["k >= #{c} AND v < #{e}", ->(_, k, v) { !k.nil? && k >= c && v < e }],
    ["v >= #{e}", ->(_, _, v) { v >= e }],
  ]
  body = "SELECT DISTINCT ON (k) id, k, v FROM t ORDER BY k, v DESC, id"

  out = header(seed, DISTINCT_ON_PUSHDOWN_REQ, "WHERE pushdown into a DISTINCT ON body")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "INSERT INTO t VALUES #{t.map { |id, k, v| "(#{id}, #{lit.call(k)}, #{v})" }.join(', ')}")
  preds.each do |sql, fn|
    exp = flat.call(kept.select { |r| fn.call(*r) }.sort_by { |id, _, _| id })
    out << "# WHERE #{sql}: pushed when it reads only the ON key"
    q(out, "III", "SELECT * FROM (#{body}) s WHERE #{sql} ORDER BY id", exp)
    out << "# ... behind an OFFSET 0 fence (never pushed) — MUST match"
    q(out, "III", "SELECT * FROM (#{body} OFFSET 0) s WHERE #{sql} ORDER BY id", exp)
    out << "# ... through an inlined CTE"
    q(out, "III", "WITH s AS (#{body}) SELECT * FROM s WHERE #{sql} ORDER BY id", exp)
  end

  out.join("\n") + "\n"
end

def gen_derived_pushdown(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  t = (1..30).to_a.sample(9, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  u = (1..6).to_a.sample(4, random: rng).sort.map { |id| [id, val.call] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = lambda do |col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0")]
  end
  pair = lambda do |out, cols, sql, exp|
    out << "# pushed spelling"
    q(out, cols, sql.call(0), flat.call(exp))
    out << "# `+ 0` spelling is never pushed — MUST match"
    q(out, cols, sql.call(1), flat.call(exp))
  end

  out = header(seed, DERIVED_PUSHDOWN_REQ, "pushdown into derived bodies and onto computed relations")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE u (id i32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO t VALUES #{t.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO u VALUES #{u.map { |id, w| "(#{id}, #{lit.call(w)})" }.join(', ')}")

  # A single derived relation with a bare-column conjunct per column.
  pi_sql, pi, pi_scan = pick.call("d.id")
  pv_sql, pv, pv_scan = pick.call("d.v")
  exp = t.select { |id, _, v| pi.call(id) == true && pv.call(v) == true }.map { |id, _, _| [id] }
  out << "# a single derived table: both conjuncts move into the body"
  pair.call(out, "I", lambda { |m|
    "SELECT d.id FROM (SELECT id, k, v FROM t) d WHERE #{[pi_sql, pi_scan][m]} AND #{[pv_sql, pv_scan][m]} ORDER BY d.id"
  }, exp)

  # A body with its own WHERE and DISTINCT over (k, v).
  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = t.reject { |_, _, v| v.nil? }.map { |_, k, v| [k, v] }.uniq.select { |k, _| pk.call(k) == true }
  out << "# DISTINCT body with its own WHERE"
  pair.call(out, "II", lambda { |m|
    "SELECT d.k, d.v FROM (SELECT DISTINCT k, v FROM t WHERE v IS NOT NULL) d WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.v"
  }, exp)

  # A LIMIT body is never pushed into: the first n rows are chosen first.
  n = rng.rand(2..6)
  pv_sql, pv, pv_scan = pick.call("d.v")
  exp = t.first(n).select { |_, _, v| pv.call(v) == true }.map { |id, _, _| [id] }
  out << "# LIMIT body: filtered after the LIMIT"
  pair.call(out, "I", lambda { |m|
    "SELECT d.id FROM (SELECT id, v FROM t ORDER BY id LIMIT #{n}) d WHERE #{[pv_sql, pv_scan][m]} ORDER BY d.id"
  }, exp)

  # A derived table that joins, joined to u: the bare conjuncts move into the body and on to t.
  pv_sql, pv, pv_scan = pick.call("d.v")
  pw_sql, pw, pw_scan = pick.call("x.w")
  exp = t.flat_map { |tr| u.select { |ur| ur[0] == tr[1] }.map { |ur| [tr, ur] } }
         .select { |tr, ur| pv.call(tr[2]) == true && pw.call(ur[1]) == true }
         .map { |tr, ur| [tr[0], ur[0]] }
  out << "# a derived table joined to u: one conjunct each"
  pair.call(out, "II", lambda { |m|
    "SELECT d.id, x.id FROM (SELECT t.id, t.k, t.v FROM t) d JOIN u x ON d.k = x.id " \
      "WHERE #{[pv_sql, pv_scan][m]} AND #{[pw_sql, pw_scan][m]} ORDER BY d.id, x.id"
  }, exp)

  # A NULL-extended derived table keeps its conjunct after the join.
  pw_sql, pw, pw_scan = pick.call("d.w")
  exp = t.flat_map { |tr| (m = u.select { |ur| ur[0] == tr[1] }).empty? ? [[tr, nil]] : m.map { |ur| [tr, ur] } }
         .select { |_, ur| pw.call(ur&.at(1)) == true }
         .map { |tr, ur| [tr[0], ur&.first] }
  out << "# NULL-extended derived table: the conjunct must see NULL-extended rows"
  pair.call(out, "II", lambda { |m|
    "SELECT t.id, d.id FROM t LEFT JOIN (SELECT id, w FROM u) d ON t.k = d.id WHERE #{[pw_sql, pw_scan][m]} ORDER BY t.id, d.id"
  }, exp)

  # A CTE reference and an SRF in a join are filtered as their rows are produced.
  pv_sql, pv, pv_scan = pick.call("c.v")
  exp = t.flat_map { |tr| u.select { |ur| ur[0] == tr[1] }.map { |ur| [tr, ur] } }
         .select { |tr, _| pv.call(tr[2]) == true }
         .map { |tr, ur| [tr[0], ur[0]] }
  out << "# a CTE reference in a join"
  pair.call(out, "II", lambda { |m|
    "WITH c AS (SELECT id, k, v FROM t) SELECT c.id, u.id FROM c JOIN u ON c.k = u.id WHERE #{[pv_sql, pv_scan][m]} ORDER BY c.id, u.id"
  }, exp)
  pg_sql, pg, pg_scan = pick.call("g.g")
  exp = (1..8).select { |g| pg.call(g) == true }.flat_map { |g| u.select { |ur| ur[0] == g }.map { |ur| [g, ur[0]] } }
  out << "# an SRF in a join"
  pair.call(out, "II", lambda { |m|
    "SELECT g.g, u.id FROM generate_series(1, 8) AS g JOIN u ON g.g = u.id WHERE #{[pg_sql, pg_scan][m]} ORDER BY g.g, u.id"
  }, exp)

  # Keep the correlation in the body. Only the test of its local output can move below the join.
  pv_sql, pv, pv_scan = pick.call("d.v")
  exp = u.flat_map { |id, _| t.select { |_, k, v| k == id && pv.call(v) == true }.map { |tid, _, _| [id, tid] } }
  out << "# a LATERAL body bound to the preceding relation"
  pair.call(out, "II", lambda { |m|
    "SELECT u.id, d.id FROM u CROSS JOIN LATERAL (SELECT id, v FROM t WHERE k = u.id) d " \
      "WHERE #{[pv_sql, pv_scan][m]} ORDER BY u.id, d.id"
  }, exp)

  # Compare both writes against independently computed source rows, including the empty case.
  pv_sql, pv, pv_scan = pick.call("c.v")
  exp = t.select { |_, _, v| pv.call(v) == true }.map { |id, _, _| [id] }
  [pv_sql, pv_scan].each_with_index do |predicate, i|
    out << "# a CTE in an INSERT source, #{i.zero? ? 'pushed' : 'residual'} spelling"
    stmt(out, "CREATE TABLE dst#{i} (id i32 PRIMARY KEY)")
    stmt(out, "WITH c AS (SELECT id, v FROM t) INSERT INTO dst#{i} SELECT id FROM c WHERE #{predicate}")
    q(out, "I", "SELECT id FROM dst#{i} ORDER BY id", flat.call(exp))
  end

  out.join("\n") + "\n"
end

# A view reference against its inlined derived-table spelling (spec/design/views.md §4). Every view
# body is written once and reused verbatim as the derived-table body, so the pair differs only in
# how the relation is named; the rows must match the by-construction result.
def gen_view(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  t = (1..30).to_a.sample(10, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  u = (1..6).to_a.sample(4, random: rng).sort.map { |id| [id, val.call] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = ->(col) { WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng) }
  cut = rng.rand(0..12)
  bodies = {
    "v1" => ["(id, k, v)", "SELECT * FROM t WHERE v IS NOT NULL"],
    "v2" => ["(a, b)", "SELECT t.id, u.w FROM t JOIN u ON t.k = u.id"],
    "v3" => ["(k, n, s)", "SELECT k, count(*) AS n, sum(v) AS s FROM t GROUP BY k"],
    "v4" => ["(id, v)", "SELECT id, v FROM (SELECT * FROM t WHERE v IS NOT NULL) AS v1 (id, k, v) WHERE id > #{cut}"]
  }
  # A FROM item over view `name`, optionally aliased with a column alias list: the view reference
  # itself, or its inlined derived table `(<body>) AS <label> (<columns>)`.
  as_view = lambda do |name, label = nil, cols = nil|
    label ? "#{name} AS #{label}#{cols ? " (#{cols})" : ''}" : name
  end
  as_derived = ->(name, label = nil, cols = nil) { "(#{bodies[name][1]}) AS #{label || name} #{cols ? "(#{cols})" : bodies[name][0]}" }
  pair = lambda do |out, cols, sql, exp|
    out << "# over the view"
    q(out, cols, sql.call(as_view), flat.call(exp))
    out << "# over the inlined derived table — MUST match"
    q(out, cols, sql.call(as_derived), flat.call(exp))
  end

  out = header(seed, VIEW_REQ, "view reference vs its inlined derived table")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE u (id i32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO t VALUES #{t.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO u VALUES #{u.map { |id, w| "(#{id}, #{lit.call(w)})" }.join(', ')}")
  stmt(out, "CREATE VIEW v1 AS #{bodies['v1'][1]}")
  stmt(out, "CREATE VIEW v2 (a, b) AS #{bodies['v2'][1]}")
  stmt(out, "CREATE VIEW v3 AS #{bodies['v3'][1]}")
  stmt(out, "CREATE VIEW v4 AS SELECT id, v FROM v1 WHERE id > #{cut}")

  v1 = t.reject { |_, _, v| v.nil? }
  # A predicate on each view column is pushed into the body (planner.md §3.2).
  pi_sql, pi = pick.call("v1.id")
  pv_sql, pv = pick.call("v1.v")
  exp = v1.select { |id, _, v| pi.call(id) == true && pv.call(v) == true }.map { |id, k, _| [id, k] }
  out << "# predicates over a view's columns"
  pair.call(out, "II", lambda { |r|
    "SELECT v1.id, v1.k FROM #{r.call('v1')} WHERE #{pi_sql} AND #{pv_sql} ORDER BY v1.id"
  }, exp)

  # A join body, joined back to t.
  pb_sql, pb = pick.call("v2.b")
  v2 = t.flat_map { |tr| u.select { |ur| ur[0] == tr[1] }.map { |ur| [tr[0], ur[1]] } }
  exp = v2.select { |_, b| pb.call(b) == true }
          .flat_map { |a, b| t.select { |tr| tr[0] == a }.map { |tr| [a, b, tr[2]] } }
  out << "# a join view joined to a table"
  pair.call(out, "III", lambda { |r|
    "SELECT v2.a, v2.b, t.v FROM #{r.call('v2')} JOIN t ON t.id = v2.a WHERE #{pb_sql} ORDER BY v2.a, v2.b"
  }, exp)

  # An aggregate body: a predicate over the grouping column.
  pk_sql, pk = pick.call("v3.k")
  groups = t.group_by { |_, k, _| k }.map do |k, rows|
    vs = rows.map { |r| r[2] }.compact
    [k, rows.size, vs.empty? ? nil : vs.sum]
  end
  exp = groups.select { |k, _, _| pk.call(k) == true }
  out << "# an aggregate view"
  pair.call(out, "III", lambda { |r|
    "SELECT v3.k, v3.n, v3.s FROM #{r.call('v3')} WHERE #{pk_sql} ORDER BY v3.k"
  }, exp)

  # A view over a view, under a column alias list on the reference.
  pv_sql, pv = pick.call("x.w")
  exp = v1.select { |id, _, _| id > cut }.select { |_, _, v| pv.call(v) == true }.map { |id, _, v| [id, v] }
  out << "# a view over a view, renamed by a column alias list"
  pair.call(out, "II", lambda { |r|
    "SELECT x.i, x.w FROM #{r.call('v4', 'x', 'i, w')} WHERE #{pv_sql} ORDER BY x.i"
  }, exp)

  out.join("\n") + "\n"
end

# Writes through an updatable view against the same writes on its base table (spec/design/views.md
# §15). Two identically seeded tables: `vt` is written through `wv` (and `wv2`, a view over `wv`), `bt`
# directly, with the views' WHERE clauses AND-ed in and the read-only column `s` spelled out as
# `v + k` — exactly the equivalent base statement of views.md §15.2, whose WHERE is the views' WHERE
# clauses AND-ed ahead of the statement's.
def gen_view_write(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  rows = (1..30).to_a.sample(10, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  plus = ->(a, b) { a.nil? || b.nil? ? nil : a + b }
  # A predicate over the placeholder `@`, spelled over the view's column and over the base table's.
  pick = lambda do |view_col, base_col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call("@", rng)
    [sql.gsub("@", view_col), sql.gsub("@", base_col), fn]
  end
  rowsort = lambda do |out, cols, sql, rs|
    out << "query #{cols} rowsort" << sql << "----"
    out.concat(rs.map { |r| r.map { |x| lit.call(x) } }.sort.flatten)
    out << ""
  end
  pair = lambda do |out, cols, view_sql, base_sql, rs|
    out << "# through the view"
    rowsort.call(out, cols, view_sql, rs)
    out << "# on the base table — MUST match"
    rowsort.call(out, cols, base_sql, rs)
  end
  cut = rng.rand(1..4)
  floor = rng.rand(0..15)
  in_wv = ->(r) { r[1] > cut }
  in_wv2 = ->(r) { in_wv.call(r) && r[0] > floor }

  out = header(seed, VIEW_WRITE_REQ, "write through an updatable view vs the same write on its base table")
  %w[vt bt].each do |name|
    stmt(out, "CREATE TABLE #{name} (id i32 PRIMARY KEY, k i32, v i32)")
    stmt(out, "INSERT INTO #{name} VALUES #{rows.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(', ')}")
  end
  stmt(out, "CREATE VIEW wv AS SELECT id, k, v, v + k AS s FROM vt WHERE k > #{cut}")
  stmt(out, "CREATE VIEW wv2 (i, w) AS SELECT id, v FROM wv WHERE id > #{floor}")

  # UPDATE with a predicate over the read-only column s.
  vs, bs, fs = pick.call("s", "(v + k)")
  hit = rows.select { |r| in_wv.call(r) && fs.call(plus.call(r[2], r[1])) == true }.map(&:first)
  rows = rows.map { |id, k, v| hit.include?(id) ? [id, k, plus.call(v, 1)] : [id, k, v] }
  out << "# UPDATE through a view, a predicate over its read-only column"
  pair.call(out, "III", "UPDATE wv SET v = v + 1 WHERE #{vs} RETURNING id, v, s",
            "UPDATE bt SET v = v + 1 WHERE k > #{cut} AND #{bs} RETURNING id, v, v + k",
            rows.select { |id, _, _| hit.include?(id) }.map { |id, k, v| [id, v, plus.call(v, k)] })

  # UPDATE through the view over a view, renamed by its column list.
  vw, bw, fw = pick.call("w", "v")
  hit = rows.select { |r| in_wv2.call(r) && fw.call(r[2]) == true }.map(&:first)
  rows = rows.map { |id, k, v| hit.include?(id) ? [id, k, 7] : [id, k, v] }
  out << "# UPDATE through a view over a view"
  pair.call(out, "II", "UPDATE wv2 SET w = 7 WHERE #{vw} RETURNING i, w",
            "UPDATE bt SET v = 7 WHERE k > #{cut} AND id > #{floor} AND #{bw} RETURNING id, v",
            rows.select { |id, _, _| hit.include?(id) }.map { |id, _, v| [id, v] })

  # DELETE through the view over a view.
  vd, bd, fd = pick.call("w", "v")
  gone = rows.select { |r| in_wv2.call(r) && fd.call(r[2]) == true }
  rows -= gone
  out << "# DELETE through a view over a view"
  pair.call(out, "II", "DELETE FROM wv2 WHERE #{vd} RETURNING i, w",
            "DELETE FROM bt WHERE k > #{cut} AND id > #{floor} AND #{bd} RETURNING id, v",
            gone.map { |id, _, v| [id, v] })

  # INSERT through the view: its WHERE is not checked, so a new row may be one it does not show.
  fresh = (31..40).to_a.sample(3, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  values = fresh.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(", ")
  rows = (rows + fresh).sort_by(&:first)
  out << "# INSERT through a view"
  pair.call(out, "II", "INSERT INTO wv (id, k, v) VALUES #{values} RETURNING id, s",
            "INSERT INTO bt (id, k, v) VALUES #{values} RETURNING id, v + k",
            fresh.map { |id, k, v| [id, plus.call(v, k)] })

  # INSERT … ON CONFLICT through a view (views.md §15.7): the arbiter, SET, and WHERE name view
  # columns, and `excluded.s` is the read-only column over the proposed row. The existing row DO
  # UPDATE would update must be visible through the view (else 55000), so the proposed ids mix new
  # ones with existing ones the view shows; a hidden one is checked to fail on its own.
  bound = rng.rand(0..12)
  hidden = rows.reject { |r| in_wv.call(r) }.map(&:first)
  candidates = (1..45).to_a - hidden
  proposed = candidates.sample(5, random: rng).sort.map { |id| [id, rng.rand(1..5), val.call] }
  values = proposed.map { |id, k, v| "(#{id}, #{k}, #{lit.call(v)})" }.join(", ")
  unless hidden.empty?
    out << "# a conflict with a row the view hides is 55000; nothing changes"
    out << "statement error 55000"
    out << "INSERT INTO wv (id, k, v) VALUES (#{hidden.sample(random: rng)}, 1, 1) ON CONFLICT (id) DO UPDATE SET v = 0"
    out << ""
  end
  affected = []
  proposed.each do |id, k, v|
    at = rows.index { |r| r[0] == id }
    if at.nil?
      rows << [id, k, v]
      affected << [id, plus.call(v, k)]
      next
    end
    _, ek, ev = rows[at]
    es = plus.call(ev, ek)
    next unless !es.nil? && es > bound

    nv = plus.call(plus.call(v, k), ev)
    rows[at] = [id, ek, nv]
    affected << [id, plus.call(nv, ek)]
  end
  rows = rows.sort_by(&:first)
  out << "# INSERT … ON CONFLICT through a view"
  pair.call(out, "II",
            "INSERT INTO wv (id, k, v) VALUES #{values} ON CONFLICT (id) DO UPDATE SET v = excluded.s + wv.v " \
            "WHERE wv.s > #{bound} RETURNING id, s",
            "INSERT INTO bt (id, k, v) VALUES #{values} ON CONFLICT (id) DO UPDATE SET v = (excluded.v + excluded.k) + bt.v " \
            "WHERE (bt.v + bt.k) > #{bound} RETURNING id, v + k",
            affected)

  out << "# both tables reach the same contents"
  %w[vt bt].each do |name|
    q(out, "III", "SELECT id, k, v FROM #{name} ORDER BY id", rows.flat_map { |r| r.map { |x| lit.call(x) } })
  end
  out.join("\n") + "\n"
end

# Pushdown into grouped bodies and set-operation arms (planner.md §3.2). A conjunct over a grouping
# column moves below the grouping; a conjunct over a set operation's output moves into every arm. The
# `+ 0` spelling never moves. Grouped bodies (with HAVING, and joined to u), a ROLLUP body (never
# pushed: the total row's NULL key must be judged after grouping), and every set operator over
# NULL-bearing data must match by-construction rows.
def gen_grouped_setop_pushdown(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  t = (1..30).to_a.sample(10, random: rng).sort.map { |id| [id, rng.rand < 0.15 ? nil : rng.rand(1..5), val.call] }
  u = (1..6).to_a.sample(4, random: rng).sort.map { |id| [id, val.call] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = lambda do |col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0")]
  end
  pair = lambda do |out, cols, sql, exp|
    out << "# pushed spelling"
    q(out, cols, sql.call(0), flat.call(exp))
    out << "# `+ 0` spelling is never pushed — MUST match"
    q(out, cols, sql.call(1), flat.call(exp))
  end
  # The groups of t by k (NULL is one group), in first-appearance order: [k, rows].
  groups = t.group_by { |_, k, _| k }.to_a
  sum = ->(xs) { (vs = xs.compact).empty? ? nil : vs.sum }

  out = header(seed, GROUPED_SETOP_PUSHDOWN_REQ, "pushdown into grouped bodies and set-operation arms")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE u (id i32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO t VALUES #{t.map { |id, k, v| "(#{id}, #{lit.call(k)}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO u VALUES #{u.map { |id, w| "(#{id}, #{lit.call(w)})" }.join(', ')}")

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = groups.select { |k, _| pk.call(k) == true }.map { |k, rows| [k, rows.size, sum.call(rows.map { |r| r[2] })] }
  out << "# a grouped body: the grouping-column conjunct moves below the grouping"
  pair.call(out, "III", lambda { |m|
    "SELECT d.k, d.n, d.s FROM (SELECT k, count(*) AS n, sum(v) AS s FROM t GROUP BY k) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.n, d.s"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = groups.select { |k, rows| rows.size >= 2 && pk.call(k) == true }.map { |k, rows| [k, rows.size] }
  out << "# a grouped body with HAVING"
  pair.call(out, "II", lambda { |m|
    "SELECT d.k, d.n FROM (SELECT k, count(*) AS n FROM t GROUP BY k HAVING count(*) >= 2) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.n"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = groups.select { |k, _| pk.call(k) == true }
              .flat_map { |k, rows| u.select { |ur| ur[0] == k }.map { |ur| [k, rows.size, ur[1]] } }
  out << "# a grouped body joined to u"
  pair.call(out, "III", lambda { |m|
    "SELECT d.k, d.n, u.w FROM (SELECT k, count(*) AS n FROM t GROUP BY k) d JOIN u ON d.k = u.id " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.n, u.w"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = (groups.map { |k, rows| [k, rows.size] } + [[nil, t.size]]).select { |k, _| pk.call(k) == true }
  out << "# ROLLUP: never pushed (the total row's NULL key is judged after grouping)"
  pair.call(out, "II", lambda { |m|
    "SELECT d.k, d.n FROM (SELECT k, count(*) AS n FROM t GROUP BY ROLLUP (k)) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.n"
  }, exp)

  # Set operations over t.k and u.w (both i32, both NULL-bearing). Multisets keep NULL as one value.
  left = t.map { |_, k, _| k }
  right = u.map { |_, w| w }
  count = ->(xs, x) { xs.count { |y| y == x } }
  ops = {
    "UNION ALL" => -> { left + right },
    "UNION" => -> { (left + right).uniq },
    "INTERSECT" => -> { left.uniq.select { |x| right.include?(x) } },
    "INTERSECT ALL" => -> { left.uniq.flat_map { |x| [x] * [count.call(left, x), count.call(right, x)].min } },
    "EXCEPT" => -> { left.uniq.reject { |x| right.include?(x) } },
    "EXCEPT ALL" => -> { left.uniq.flat_map { |x| [x] * [count.call(left, x) - count.call(right, x), 0].max } },
  }
  ops.each do |op, combine|
    px_sql, px, px_scan = pick.call("s.x")
    exp = combine.call.select { |x| px.call(x) == true }.map { |x| [x] }
    out << "# #{op}: the conjunct moves into both arms"
    pair.call(out, "I", lambda { |m|
      "SELECT s.x FROM (SELECT k AS x FROM t #{op} SELECT w FROM u) s WHERE #{[px_sql, px_scan][m]} ORDER BY s.x"
    }, exp)
  end

  pa_sql, pa, pa_scan = pick.call("s.a")
  pb_sql, pb, pb_scan = pick.call("s.b")
  arm1 = groups.map { |k, rows| [k, rows.size] }
  arm2 = u.map { |id, w| [id, w] }
  exp = (arm1 + arm2).select { |a, b| pa.call(a) == true && pb.call(b) == true }
  out << "# a grouped arm UNION ALL a plain arm, one conjunct per output column"
  pair.call(out, "II", lambda { |m|
    "SELECT s.a, s.b FROM (SELECT k AS a, count(*) AS b FROM t GROUP BY k UNION ALL SELECT id, w FROM u) s " \
      "WHERE #{[pa_sql, pa_scan][m]} AND #{[pb_sql, pb_scan][m]} ORDER BY s.a, s.b"
  }, exp)

  out.join("\n") + "\n"
end

# Pushdown below a window and into inlined CTE bodies (planner.md §3.2/§3.4). A conjunct over a column
# every window partitions by moves below the window; a conjunct over a CTE inlined at its one reference
# moves into its body. The `+ 0` spelling never moves. Row numbers, running and whole-partition
# aggregates, a non-partition column (never pushed below the window), a grouped window body, and
# single- and two-reference CTEs over NULL-bearing data must match by-construction rows.
def gen_cte_window_pushdown(seed)
  rng = Random.new(seed)
  val = -> { rng.rand < 0.2 ? nil : rng.rand(0..10) }
  t = (1..30).to_a.sample(10, random: rng).sort.map { |id| [id, rng.rand < 0.15 ? nil : rng.rand(1..5), val.call] }
  u = (1..6).to_a.sample(4, random: rng).sort.map { |id| [id, val.call] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  nkey = ->(x) { x.nil? ? [1, 0] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |r| r.flat_map { |x| nkey.call(x) } }.flat_map { |r| r.map { |x| lit.call(x) } }
  end
  pick = lambda do |col|
    sql, fn = WHERE_PUSHDOWN_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0")]
  end
  pair = lambda do |out, cols, sql, exp|
    out << "# pushed spelling"
    q(out, cols, sql.call(0), flat.call(exp))
    out << "# `+ 0` spelling is never pushed — MUST match"
    q(out, cols, sql.call(1), flat.call(exp))
  end
  sum = ->(xs) { (vs = xs.compact).empty? ? nil : vs.sum }
  # t's rows of the partition of k (NULL is one partition), in id order (t is id-sorted).
  part = ->(k) { t.select { |r| r[1] == k } }

  out = header(seed, CTE_WINDOW_PUSHDOWN_REQ, "pushdown below a window and into inlined CTE bodies")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, k i32, v i32)")
  stmt(out, "CREATE TABLE u (id i32 PRIMARY KEY, w i32)")
  stmt(out, "INSERT INTO t VALUES #{t.map { |id, k, v| "(#{id}, #{lit.call(k)}, #{lit.call(v)})" }.join(', ')}")
  stmt(out, "INSERT INTO u VALUES #{u.map { |id, w| "(#{id}, #{lit.call(w)})" }.join(', ')}")

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = t.select { |_, k, _| pk.call(k) == true }.map { |id, k, _| [id, k, part.call(k).index { |r| r[0] == id } + 1] }
  out << "# row_number() partitioned by k: the k conjunct moves below the window"
  pair.call(out, "III", lambda { |m|
    "SELECT d.id, d.k, d.rn FROM (SELECT id, k, row_number() OVER (PARTITION BY k ORDER BY id) AS rn FROM t) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.id, d.k, d.rn"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = t.select { |_, k, _| pk.call(k) == true }.map do |id, k, _|
    rows = part.call(k)
    [id, k, sum.call(rows.take_while { |r| r[0] <= id }.map { |r| r[2] }), rows.size, sum.call(rows.map { |r| r[2] })]
  end
  out << "# running and whole-partition window aggregates"
  pair.call(out, "IIIII", lambda { |m|
    "SELECT d.id, d.k, d.run, d.n, d.tot FROM (SELECT id, k, sum(v) OVER (PARTITION BY k ORDER BY id) AS run, " \
      "count(*) OVER (PARTITION BY k) AS n, sum(v) OVER (PARTITION BY k) AS tot FROM t) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.id, d.k, d.run, d.n, d.tot"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  exp = t.select { |_, k, _| pk.call(k) == true }
         .map { |id, k, v| [id, k, t.count { |r| r[1] == k && r[2] == v }] }
  out << "# two windows, partitioned by k and by (k, v): a k conjunct is in both partitions"
  pair.call(out, "III", lambda { |m|
    "SELECT d.id, d.k, d.n FROM (SELECT id, k, count(*) OVER (PARTITION BY k, v) AS n, " \
      "row_number() OVER (PARTITION BY k ORDER BY id) AS rn FROM t) d " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.id, d.k, d.n"
  }, exp)

  pv_sql, pv, pv_scan = pick.call("d.v")
  exp = t.select { |_, _, v| pv.call(v) == true }.map { |id, k, v| [id, v, part.call(k).index { |r| r[0] == id } + 1] }
  out << "# a conjunct over v, which the window does not partition by, is never pushed below it"
  pair.call(out, "III", lambda { |m|
    "SELECT d.id, d.v, d.rn FROM (SELECT id, k, v, row_number() OVER (PARTITION BY k ORDER BY id) AS rn FROM t) d " \
      "WHERE #{[pv_sql, pv_scan][m]} ORDER BY d.id, d.v, d.rn"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("d.k")
  groups = t.map { |_, k, v| [k, v] }.uniq
  exp = groups.select { |k, _| pk.call(k) == true }
              .map { |k, v| [k, v, t.count { |r| r[1] == k && r[2] == v }, groups.count { |g| g[0] == k }] }
  out << "# a grouped body with a window partitioned by a grouping column"
  pair.call(out, "IIII", lambda { |m|
    "SELECT d.k, d.v, d.n, d.g FROM (SELECT k, v, count(*) AS n, count(*) OVER (PARTITION BY k) AS g " \
      "FROM t GROUP BY k, v) d WHERE #{[pk_sql, pk_scan][m]} ORDER BY d.k, d.v, d.n, d.g"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("c.k")
  pv_sql, pv, pv_scan = pick.call("c.v")
  exp = t.select { |_, k, v| pk.call(k) == true && pv.call(v) == true }
  out << "# a single-reference CTE: both conjuncts move into its body"
  pair.call(out, "III", lambda { |m|
    "WITH c AS (SELECT id, k, v FROM t) SELECT c.id, c.k, c.v FROM c " \
      "WHERE #{[pk_sql, pk_scan][m]} AND #{[pv_sql, pv_scan][m]} ORDER BY c.id, c.k, c.v"
  }, exp)

  pv_sql, pv, pv_scan = pick.call("c.v")
  exp = t.select { |_, _, v| pv.call(v) == true }
         .flat_map { |id, k, _| u.select { |ur| ur[0] == k }.map { |ur| [id, ur[1]] } }
  out << "# a single-reference CTE joined to u"
  pair.call(out, "II", lambda { |m|
    "WITH c AS (SELECT id, k, v FROM t) SELECT c.id, u.w FROM c JOIN u ON c.k = u.id " \
      "WHERE #{[pv_sql, pv_scan][m]} ORDER BY c.id, u.w"
  }, exp)

  pv_sql, pv, pv_scan = pick.call("a.v")
  pk_sql, pk, pk_scan = pick.call("b.k")
  exp = t.select { |_, k, v| pv.call(v) == true && pk.call(k) == true }.map { |id, k, _| [id, k] }
  out << "# a chain: b's own conjunct and the outer one both move into a"
  pair.call(out, "II", lambda { |m|
    "WITH a AS (SELECT id, k, v FROM t), b AS (SELECT id, k FROM a WHERE #{[pv_sql, pv_scan][m]}) " \
      "SELECT b.id, b.k FROM b WHERE #{[pk_sql, pk_scan][m]} ORDER BY b.id, b.k"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("s.k")
  exp = t.group_by { |_, k, _| k }.select { |k, _| pk.call(k) == true }
         .map { |k, rows| [k, rows.size, sum.call(rows.map { |r| r[2] })] }
  out << "# a grouped CTE body"
  pair.call(out, "III", lambda { |m|
    "WITH s AS (SELECT k, count(*) AS n, sum(v) AS total FROM t GROUP BY k) SELECT s.k, s.n, s.total FROM s " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY s.k, s.n, s.total"
  }, exp)

  pk_sql, pk, pk_scan = pick.call("r.k")
  exp = t.select { |_, k, _| pk.call(k) == true }.map { |id, k, _| [id, k, part.call(k).size] }
  out << "# a CTE body with a window partitioned by the pushed column"
  pair.call(out, "III", lambda { |m|
    "WITH r AS (SELECT id, k, count(*) OVER (PARTITION BY k) AS n FROM t) SELECT r.id, r.k, r.n FROM r " \
      "WHERE #{[pk_sql, pk_scan][m]} ORDER BY r.id, r.k, r.n"
  }, exp)

  pv_sql, pv, pv_scan = pick.call("c.v")
  exp = u.flat_map do |uid, _|
    hits = t.select { |_, k, v| k == uid && pv.call(v) == true }
    hits.empty? ? [[uid, nil]] : hits.map { |id, _, _| [uid, id] }
  end
  out << "# the NULL-extended side of a LEFT JOIN takes the ON conjunct into its body"
  pair.call(out, "II", lambda { |m|
    "WITH c AS (SELECT id, k, v FROM t) SELECT u.id, c.id FROM u LEFT JOIN c ON c.k = u.id " \
      "AND #{[pv_sql, pv_scan][m]} ORDER BY u.id, c.id"
  }, exp)

  p1_sql, p1, p1_scan = pick.call("c.k")
  p2_sql, p2, p2_scan = pick.call("c.v")
  exp = t.select { |_, k, _| p1.call(k) == true }.map { |id, _, _| [id] } +
        t.select { |_, _, v| p2.call(v) == true }.map { |id, _, _| [id] }
  out << "# two references materialize the CTE: no body pushdown, the same rows"
  pair.call(out, "I", lambda { |m|
    "WITH c AS (SELECT id, k, v FROM t) SELECT x.id FROM (SELECT c.id FROM c WHERE #{[p1_sql, p1_scan][m]} " \
      "UNION ALL SELECT c.id FROM c WHERE #{[p2_sql, p2_scan][m]}) x ORDER BY x.id"
  }, exp)

  out.join("\n") + "\n"
end

# --- scenario: the broader safe-conjunct gate + widened set-operation arms ----------------------
# A WHERE conjunct that calls a `traps = false` function or cast, or a LIKE / ILIKE with a proven
# literal pattern, moves to its relation (planner.md §3.5); a conjunct over a set operation moves into
# an arm the set operation widens, through the widening cast (§3.6). The unpushed spelling reads the
# text column through `col || ''` (a concat, never classified) or an integer through `col + 0`
# (arithmetic traps), the same values. Each template is [sql over column c, 3VL evaluator].
def norec_like_regex(pattern, insensitive)
  body = pattern.chars.map { |ch| ch == "%" ? ".*" : (ch == "_" ? "." : Regexp.escape(ch)) }.join
  Regexp.new('\A' + body + '\z', insensitive ? Regexp::IGNORECASE : 0)
end

SAFE_TEXT_TEMPLATES = [
  lambda { |c, r| k = r.rand(0..4); ["length(#{c}) > #{k}", ->(x) { x.nil? ? nil : x.length > k }] },
  lambda { |c, r| k = r.rand(0..4); ["octet_length(#{c}) <= #{k}", ->(x) { x.nil? ? nil : x.bytesize <= k }] },
  lambda { |c, r| w = %w[ab abc b ba].sample(random: r); ["lower(#{c}) = '#{w}'", ->(x) { x.nil? ? nil : x.downcase == w }] },
  lambda { |c, r| w = %w[AB ABC B BA].sample(random: r); ["upper(#{c}) <> '#{w}'", ->(x) { x.nil? ? nil : x.upcase != w }] },
  lambda { |c, r| p = %w[a ab A b].sample(random: r); ["starts_with(#{c}, '#{p}')", ->(x) { x.nil? ? nil : x.start_with?(p) }] },
  lambda { |c, r| p = %w[a ab A b].sample(random: r); ["NOT starts_with(#{c}, '#{p}')", ->(x) { x.nil? ? nil : !x.start_with?(p) }] },
  lambda { |c, r| s = %w[b a c].sample(random: r); k = r.rand(0..2); ["strpos(#{c}, '#{s}') = #{k}", ->(x) { x.nil? ? nil : ((i = x.index(s)) ? i + 1 : 0) == k }] },
  lambda { |c, r| p = %w[a% %b _b% %b% ab].sample(random: r); ["#{c} LIKE '#{p}'", ->(x) { x.nil? ? nil : norec_like_regex(p, false).match?(x) }] },
  lambda { |c, r| p = %w[a% %b _b% %B%].sample(random: r); ["#{c} NOT ILIKE '#{p}'", ->(x) { x.nil? ? nil : !norec_like_regex(p, true).match?(x) }] },
  lambda { |c, r| p = %w[A% %B].sample(random: r); ["upper(#{c}) LIKE '#{p}'", ->(x) { x.nil? ? nil : norec_like_regex(p, false).match?(x.upcase) }] },
  lambda { |c, _| ["#{c} IS NOT NULL AND length(#{c}) = length(btrim(#{c}))", ->(x) { x.nil? ? false : true }] },
  # Regular expressions whose literal pattern compiles at plan time (planner.md §3.5).
  lambda { |c, r| p = %w[^a b$ ^.b [bx]].sample(random: r); ["#{c} ~ '#{p}'", ->(x) { x.nil? ? nil : Regexp.new(p).match?(x) }] },
  lambda { |c, r| p = %w[^a b$ B].sample(random: r); ["#{c} !~* '#{p}'", ->(x) { x.nil? ? nil : !Regexp.new(p, Regexp::IGNORECASE).match?(x) }] },
  lambda { |c, r| k = r.rand(1..2); w = %w[a ab b A].sample(random: r); ["left(#{c}, #{k}) = '#{w}'", ->(x) { x.nil? ? nil : x[0, k] == w }] },
  lambda { |c, r| w = %w[b c B x].sample(random: r); ["right(#{c}, 1) = '#{w}'", ->(x) { x.nil? ? nil : x[-1..].to_s == w }] },
].freeze

SAFE_INT_TEMPLATES = [
  lambda { |c, r| k = r.rand(0..6); ["CAST(#{c} AS text) = '#{k}'", ->(x) { x.nil? ? nil : x.to_s == k.to_s }] },
  lambda { |c, r| k = r.rand(0..6); ["CAST(#{c} AS decimal) >= #{k}", ->(x) { x.nil? ? nil : x >= k }] },
  lambda { |c, r| k = r.rand(0..6); ["CAST(#{c} AS f64) < #{k}", ->(x) { x.nil? ? nil : x < k }] },
  lambda { |c, r| k = r.rand(0..6); ["length(CAST(#{c} AS text)) = 1 AND CAST(#{c} AS i64) <> #{k}", ->(x) { x.nil? ? nil : (x.to_s.length == 1 && x != k) }] },
  # Integer division and modulus by a literal outside {0, -1} cannot trap (planner.md §3.5). The
  # columns are non-negative, so Ruby's floor division agrees with SQL's truncation.
  lambda { |c, r| d = [2, 3, -2].sample(random: r); k = r.rand(-2..2); ["(#{c}) / #{d} = #{k}", ->(x) { x.nil? ? nil : (x.abs / d.abs) * (d.negative? ? -1 : 1) * (x.negative? ? -1 : 1) == k }] },
  lambda { |c, r| d = [2, 3].sample(random: r); k = r.rand(0..2); ["(#{c}) % #{d} = #{k}", ->(x) { x.nil? ? nil : x.remainder(d) == k }] },
  lambda { |c, r| k = r.rand(1..6); ["to_hex(#{c}) = '#{k.to_s(16)}'", ->(x) { x.nil? ? nil : x == k }] },
].freeze

SAFE_CONJUNCT_REQ = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
                       query.where_eq query.comparison_order query.logical_connectives query.order_by
                       query.order_by_keys query.qualified_column query.join_inner query.join_left
                       query.join_right query.join_full query.distinct query.aggregates
                       query.group_by query.union query.derived_table query.is_null
                       query.where_pushdown query.derived_pushdown query.safe_conjunct_gate expr.like
                       expr.ilike expr.text_concat expr.arithmetic expr.similar_to func.regexp_like
                       harness.params func.casing cast.explicit
                       cast.scalar_text null.three_valued types.i32 types.i64 types.text
                       types.decimal types.f32 types.f64].freeze

def gen_safe_conjunct_pushdown(seed)
  rng = Random.new(seed)
  vocab = ["ab", "Abc", "b", "abcd", "BA", "x", nil, "xab", "aB"]
  decs = ["1.5", "1.50", "2", "2.0", "0.25", nil, "3"]
  floats = [0.5, 1.25, 2.5, -0.75, 3, nil]
  a = (1..20).to_a.sample(7, random: rng).sort.map do |id|
    [id, rng.rand < 0.15 ? nil : rng.rand(1..5), vocab.sample(random: rng), decs.sample(random: rng)]
  end
  b = (101..120).to_a.sample(6, random: rng).sort.map { |id| [id, rng.rand(2..6), vocab.sample(random: rng)] }
  r = (1..10).to_a.sample(4, random: rng).sort.map { |id| [id, floats.sample(random: rng)] }
  lit = ->(x) { x.nil? ? "NULL" : x.to_s }
  tlit = ->(x) { x.nil? ? "NULL" : "'#{x}'" }
  rat = ->(x) { x.nil? ? nil : Rational(x.to_s) }
  fmt_f = ->(x) { x.nil? ? "NULL" : (x == x.to_i ? x.to_i.to_s : x.to_s) }
  nkey = ->(x) { x.nil? ? [1, ""] : [0, x] }
  flat = lambda do |rows|
    rows.sort_by { |row| row.flat_map { |x| nkey.call(x) } }.flat_map { |row| row.map { |x| lit.call(x) } }
  end
  pick_text = lambda do |col|
    sql, fn = SAFE_TEXT_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "(#{col} || '')")]
  end
  pick_int = lambda do |col|
    sql, fn = SAFE_INT_TEMPLATES.sample(random: rng).call(col, rng)
    [sql, fn, sql.gsub(col, "#{col} + 0")]
  end
  pair = lambda do |out, cols, sql, exp, sort: "nosort"|
    out << "# pushed spelling"
    out << "query #{cols} #{sort}" << sql.call(0) << "----"
    out.concat(exp) << ""
    out << "# unpushed spelling (a concat / arithmetic operand) — MUST match"
    out << "query #{cols} #{sort}" << sql.call(1) << "----"
    out.concat(exp) << ""
  end

  out = header(seed, SAFE_CONJUNCT_REQ, "safe-conjunct gate and widened set-operation arm pushdown")
  stmt(out, "CREATE TABLE a (id i32 PRIMARY KEY, k i32, s text, d decimal)")
  stmt(out, "CREATE TABLE b (id i32 PRIMARY KEY, k i32, t text)")
  stmt(out, "CREATE TABLE r (id i32 PRIMARY KEY, v f32)")
  stmt(out, "CREATE TABLE n (id i64 PRIMARY KEY, f f64)")
  stmt(out, "INSERT INTO a VALUES #{a.map { |id, k, s, d| "(#{id}, #{lit.call(k)}, #{tlit.call(s)}, #{lit.call(d)})" }.join(', ')}")
  stmt(out, "INSERT INTO b VALUES #{b.map { |id, k, t| "(#{id}, #{k}, #{tlit.call(t)})" }.join(', ')}")
  stmt(out, "INSERT INTO r VALUES #{r.map { |id, v| "(#{id}, #{lit.call(v)})" }.join(', ')}")
  n = [[2, 0.5], [5_000_000_000, -2], [7, nil]]
  stmt(out, "INSERT INTO n VALUES #{n.map { |id, f| "(#{id}, #{lit.call(f)})" }.join(', ')}")

  # Join shapes: a function / LIKE conjunct per side, pushed only where the side is preserved.
  matched = a.flat_map { |ar| b.select { |br| br[1] == ar[1] }.map { |br| [ar, br] } }
  # Evaluate the same predicate before and after the join. The concatenation
  # prevents the reference spelling from moving into a scan.
  exp = matched.select { |ar, _| ar[2]&.downcase&.start_with?("ab") }.map { |ar, br| [ar.first, br.first] }
  pair.call(out, "II", lambda { |m|
    s = m.zero? ? "a.s" : "(a.s || '')"
    "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k WHERE regexp_like(substr(#{s}, 1, 2), '^ab$', 'i') ORDER BY a.id, b.id"
  }, flat.call(exp))
  exp = matched.select { |ar, _| ar[2]&.start_with?("a") }.map { |ar, br| [ar.first, br.first] }
  ["a.s", "(a.s || '')"].each do |s|
    out << "# params: 'a%', '#'"
    q(out, "II", "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k WHERE #{s} SIMILAR TO $1 ESCAPE $2 ORDER BY a.id, b.id", flat.call(exp))
  end
  left = a.flat_map { |ar| (m = b.select { |br| br[1] == ar[1] }).empty? ? [[ar, nil]] : m.map { |br| [ar, br] } }
  right_only = b.reject { |br| a.any? { |ar| ar[1] == br[1] } }.map { |br| [nil, br] }
  left_only = a.reject { |ar| b.any? { |br| br[1] == ar[1] } }.map { |ar| [ar, nil] }
  [["INNER", "JOIN", matched], ["LEFT", "LEFT JOIN", left], ["RIGHT", "RIGHT JOIN", matched + right_only],
   ["FULL", "FULL JOIN", matched + left_only + right_only]].each do |title, join, rows|
    pa_sql, pa, pa_scan = pick_text.call("a.s")
    pb_sql, pb, pb_scan = pick_text.call("b.t")
    exp = rows.select { |ar, br| pa.call(ar&.at(2)) == true && pb.call(br&.at(2)) == true }
              .map { |ar, br| [ar&.first, br&.first] }
    out << "# #{title}: a classified-function conjunct per side"
    pair.call(out, "II", lambda { |m|
      "SELECT a.id, b.id FROM a #{join} b ON a.k = b.k WHERE #{[pa_sql, pa_scan][m]} AND #{[pb_sql, pb_scan][m]} " \
        "ORDER BY a.id, b.id"
    }, flat.call(exp))
  end

  # A classified cast of an integer column in a join.
  pk_sql, pk, pk_scan = pick_int.call("a.k")
  exp = matched.select { |ar, _| pk.call(ar[1]) == true }.map { |ar, br| [ar.first, br.first] }
  out << "# INNER: a classified-cast conjunct"
  pair.call(out, "II", lambda { |m|
    "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k WHERE #{[pk_sql, pk_scan][m]} ORDER BY a.id, b.id"
  }, flat.call(exp))

  # A costed hash join's residual ON may hold any gate-safe conjunct (planner.md §4 rule 3): the
  # cross-input modulus comparison rides the hash join; `a.k + 0 + 0` removes its key.
  dm = [2, 3].sample(random: rng)
  exp = matched.select { |ar, br| ar.first % dm != br.first % dm }.map { |ar, br| [ar.first, br.first] }
  out << "# INNER: a gate-safe residual ON beside the hash key"
  pair.call(out, "II", lambda { |m|
    "SELECT a.id, b.id FROM a JOIN b ON #{["a.k", "a.k + 0 + 0"][m]} = b.k AND a.id % #{dm} <> b.id % #{dm} ORDER BY a.id, b.id"
  }, flat.call(exp))

  # A function over a grouping column moves below the grouping.
  ps_sql, ps, ps_scan = pick_text.call("g.s")
  groups = a.group_by { |row| row[2] }.map { |s, rows| [s, rows.size] }
  exp = groups.select { |s, _| ps.call(s) == true }
  out << "# a grouped body: the function conjunct moves below the grouping"
  pair.call(out, "TI", lambda { |m|
    "SELECT g.s, g.n FROM (SELECT s, count(*) AS n FROM a GROUP BY s) g WHERE #{[ps_sql, ps_scan][m]} ORDER BY g.s"
  }, exp.sort_by { |s, _| nkey.call(s) }.flat_map { |s, c| [s.nil? ? "NULL" : s, c.to_s] })

  # A decimal render can separate equal values: kept above a DISTINCT body (which keeps the first of
  # equal rows in scan order), moved into a UNION ALL body.
  want = decs.compact.sample(random: rng)
  firsts = []
  a.each { |row| firsts << row[3] unless firsts.any? { |f| rat.call(f) == rat.call(row[3]) } }
  exp = firsts.select { |d| !d.nil? && d == want }
  out << "# a DISTINCT body: the lossy decimal render stays above it"
  pair.call(out, "D", lambda { |m|
    col = ["q.d", "q.d + 0"][m]
    "SELECT q.d FROM (SELECT DISTINCT d FROM a) q WHERE CAST(#{col} AS text) = '#{want}' ORDER BY q.d"
  }, exp)
  exp = (a + a).map { |row| row[3] }.select { |d| d == want }
  out << "# a UNION ALL body: the lossy render moves into each arm"
  pair.call(out, "D", lambda { |m|
    col = ["q.d", "q.d + 0"][m]
    "SELECT q.d FROM (SELECT d FROM a UNION ALL SELECT d FROM a) q WHERE CAST(#{col} AS text) = '#{want}' ORDER BY q.d"
  }, exp)

  # Widened arms: i32 under decimal (CAST), i32 under i64 (bare), f32 under f64 (CAST).
  k = rng.rand(1..4)
  vals = a.map { |row| [row[1].nil? ? nil : row[1].to_s, rat.call(row[1])] } + a.map { |row| [row[3], rat.call(row[3])] }
  exp = vals.select { |_, v| !v.nil? && v >= k }.map(&:first)
  out << "# UNION ALL of i32 and decimal arms: the i32 arm reads k through CAST(… AS decimal)"
  pair.call(out, "D", lambda { |m|
    col = ["s.x", "s.x + 0"][m]
    "SELECT s.x FROM (SELECT k AS x FROM a UNION ALL SELECT d FROM a) s WHERE #{col} >= #{k}"
  }, exp, sort: "rowsort")
  uniq = []
  vals.each { |str, v| uniq << [str, v] unless uniq.any? { |_, u| u == v } }
  exp = uniq.select { |_, v| !v.nil? && v < k }.map(&:first)
  out << "# UNION of i32 and decimal arms (first of equal values kept)"
  pair.call(out, "D", lambda { |m|
    col = ["s.x", "s.x + 0"][m]
    "SELECT s.x FROM (SELECT k AS x FROM a UNION SELECT d FROM a) s WHERE #{col} < #{k}"
  }, exp, sort: "rowsort")
  ids = a.map(&:first) + n.map(&:first)
  want_id = [ids.sample(random: rng), 5_000_000_000].sample(random: rng)
  exp = ids.select { |id| id == want_id }.map(&:to_s)
  out << "# UNION ALL of i32 and i64 arms: the i32 arm takes the conjunct as written"
  pair.call(out, "I", lambda { |m|
    col = ["s.id", "s.id + 0"][m]
    "SELECT s.id FROM (SELECT id FROM a UNION ALL SELECT id FROM n) s WHERE #{col} = #{want_id}"
  }, exp, sort: "rowsort")
  fk = [0, 1, 2].sample(random: rng)
  fvals = r.map { |_, v| v } + n.map { |_, f| f }
  exp = fvals.select { |v| !v.nil? && v > fk }.map { |v| fmt_f.call(v) }
  out << "# UNION ALL of f32 and f64 arms: the f32 arm reads v through CAST(… AS f64)"
  pair.call(out, "R", lambda { |m|
    col = ["s.v", "s.v + 0"][m]
    "SELECT s.v FROM (SELECT v FROM r UNION ALL SELECT f FROM n) s WHERE #{col} > #{fk}"
  }, exp, sort: "rowsort")

  out.join("\n") + "\n"
end

# The ordered streaming scan can reuse private input storage; ordering by the
# equivalent expression forces a blocking sort with independently retained rows.
# Include NULL transitions, rejected rows, and both scan directions/window edges.
def gen_row_materialization(seed)
  rng = Random.new(seed)
  rows = (1..32).map { |id| [id, id % 5 == 0 ? nil : rng.rand(-10..10)] }
  req = LIMIT_REQ + %w[expr.arithmetic null.three_valued query.where_eq]
  out = header(seed, req, "private scan input versus retained blocking input")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |id, v| "(#{id},#{v || 'NULL'})" }.join(',')}")
  ["ASC", "DESC"].each do |direction|
    ["", "WHERE v > 0"].each do |filter|
      selected = rows.select { |_, v| filter.empty? || (!v.nil? && v > 0) }
      selected = selected.reverse if direction == "DESC"
      [[0, 0], [0, 32], [3, 7], [40, 2]].each do |offset, limit|
        expected = (selected.drop(offset).take(limit)).flat_map { |id, v| [id.to_s, v.nil? ? "NULL" : (v + 1).to_s] }
        ["id", "id+0"].each do |order|
          q(out, "II", "SELECT id,v+1 FROM t #{filter} ORDER BY #{order} #{direction} LIMIT #{limit} OFFSET #{offset}", expected)
        end
      end
    end
  end
  out.join("\n") + "\n"
end

# A G1 typed root versus a CASE-wrapped complete root (always ordinary in G1).
# Expected answers come from nullable integer arithmetic, not either evaluator.
def gen_execution_specialization(seed)
  rng = Random.new(seed)
  rows = (1..24).map { |id| [id, rng.rand(4).zero? ? nil : rng.rand(-20..20), rng.rand(-10..10)] }
  lit = ->(v) { v.nil? ? "NULL" : v.to_s }
  out = header(seed, PREDICATE_REQ + %w[expr.case expr.coalesce], "typed execution roots versus multi-arm CASE fallback")
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r.map(&lit).join(',')})" }.join(',')}")
  expected = rows.flat_map { |id, a, b| [id.to_s, lit.call(a.nil? ? nil : (a + b) * (a - b))] }
  ["(a+b)*(a-b)", "CASE WHEN id > 0 THEN (a+b)*(a-b) WHEN id < 0 THEN 0 ELSE 0 END"].each do |expr|
    q(out, "II", "SELECT id, #{expr} FROM t ORDER BY id", expected)
  end
  survivors = rows.select { |_id, a, b| !a.nil? && a + b > 5 }.map { |id, _a, _b| id.to_s }
  ["a+b > 5", "CASE WHEN a+b > 5 THEN true WHEN id < 0 THEN false ELSE false END"].each do |predicate|
    q(out, "I", "SELECT id FROM t WHERE #{predicate} ORDER BY id", survivors)
  end
  compound = rows.select { |_id, a, b| a.nil? || (a + b > 5 && b != 0) }.map { |id, _a, _b| id.to_s }
  ["(a+b > 5 AND b <> 0) OR a IS NULL",
   "CASE WHEN a IS NULL THEN true WHEN a+b > 5 AND b <> 0 THEN true ELSE false END"].each do |predicate|
    q(out, "I", "SELECT id FROM t WHERE #{predicate} ORDER BY id", compound)
  end
  values = rows.map { |_id, a, b| lit.call(a && a > 0 ? a + b : b) }
  ["coalesce(CASE WHEN a > 0 THEN a+b ELSE NULL END,b)",
   "CASE WHEN a > 0 THEN a+b WHEN a IS NULL THEN b ELSE b END"].each do |expr|
    q(out, "I", "SELECT #{expr} FROM t ORDER BY id", values)
  end
  # A wide target list repeats the same column in different nullable
  # subtrees. Every projected slot must keep its own literal and position.
  offsets = (1..8)
  expected = rows.flat_map { |_id, a, b| offsets.map { |i| ((a || b) + i).to_s } }
  [offsets.map { |i| "coalesce(a,b)+#{i}" },
   offsets.map { |i| "CASE WHEN a IS NULL THEN b+#{i} ELSE a+#{i} END" }].each do |items|
    q(out, "I" * items.size, "SELECT #{items.join(',')} FROM t ORDER BY id", expected)
  end
  out.join("\n") + "\n"
end

# --- scenario: pivoted query synthesis (PQS) ----------------------------------------------------
# A random predicate is evaluated by the in-harness evaluator (scripts/pqs.rb, conformance.md §8.1)
# on a pivot row and rectified to be TRUE there: `p`, `NOT (p)` or `(p) IS NULL`. The evaluator also
# evaluates it on every other row, so the rectified query's rows — the pivot among them — are known
# exactly. Random projected expressions of each type are checked value by value the same way. The
# table has secondary indexes on a and c, so a predicate's index-able conjuncts may take an index path
# the evaluator knows nothing of.
PQS_REQ = %w[ddl.create_table ddl.primary_key ddl.secondary_index dml.insert dml.insert_multi_row
             query.select query.where_eq query.comparison_order query.order_by query.is_null
             query.is_distinct_from query.logical_connectives expr.arithmetic expr.unary_minus
             expr.comparison_value expr.between expr.in_list expr.like expr.text_concat expr.case
             expr.coalesce expr.nullif expr.greatest_least func.abs cast.explicit types.i32
             types.i64 types.text types.boolean types.boolean_storable types.time types.interval
             null.three_valued].freeze
PQS_NOTE = ["# Pivoted query synthesis: each predicate is rectified to hold on a pivot row by the in-harness",
            "# evaluator (scripts/pqs.rb), which also gives every query's exact rows. No oracle."].freeze
PQS_PREDICATES = 14
PQS_PROJECTIONS = 6

def gen_pqs(seed)
  rng = Random.new(seed)
  gen = PQS::Gen.new(rng)
  rows = (1..9).map do |id|
    { id: id,
      a: rng.rand < 0.2 ? nil : rng.rand(-3..12),
      b: rng.rand < 0.2 ? nil : rng.rand(-50..50),
      c: rng.rand < 0.2 ? nil : PQS::TEXTS.sample(random: rng),
      d: rng.rand < 0.2 ? nil : rng.rand < 0.5,
      e: rng.rand < 0.2 ? nil : PQS::TimeV.new(PQS::TIMES_US.sample(random: rng)) }
  end
  lit = lambda do |v|
    case v
    when nil then "NULL"
    when String, PQS::TimeV then "'#{v}'"
    else v.to_s
    end
  end

  out = header(seed, PQS_REQ, "pivoted query synthesis (rectified predicates hold on their pivot)", note: PQS_NOTE)
  stmt(out, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i64, c text, d boolean, e time)")
  stmt(out, "INSERT INTO t VALUES #{rows.map { |r| "(#{r[:id]}, #{lit.call(r[:a])}, #{lit.call(r[:b])}, #{lit.call(r[:c])}, #{lit.call(r[:d])}, #{lit.call(r[:e])})" }.join(', ')}")
  stmt(out, "CREATE INDEX t_a ON t (a)")
  stmt(out, "CREATE INDEX t_c ON t (c)")
  stmt(out, "CREATE INDEX t_e ON t (e)")

  PQS_PREDICATES.times do |i|
    p = PQS.draw(gen, :bool, 1 + (i % 4), rows) or next
    pivot = rows.sample(random: rng)
    rect = case p.ev.(pivot)
           when true then p.sql
           when false then "NOT #{p.sql}"
           else "#{p.sql} IS NULL"
           end
    holds = ->(r) { v = p.ev.(r); rect.equal?(p.sql) ? v == true : (rect.start_with?("NOT ") ? v == false : v.nil?) }
    ids = rows.select { |r| holds.call(r) }.map { |r| r[:id].to_s }
    out << "# pivot id = #{pivot[:id]}: p is #{PQS.render(p.ev.(pivot)).sub('NULL', 'NULL (unknown)')} there, so the rectified predicate holds — the pivot is among the rows"
    q(out, "I", "SELECT id FROM t WHERE #{rect} ORDER BY id", ids)
  end

  PQS_PROJECTIONS.times do |i|
    type = %i[int text bool time][i % 4]
    e = PQS.draw(gen, type, 2 + (i % 2), rows) or next
    tag = { int: "I", text: "T", bool: "B", time: "T" }[type]
    out << "# projection: every row is a pivot for #{type} expression e"
    q(out, "I#{tag}", "SELECT id, #{e.sql} FROM t ORDER BY id",
      rows.flat_map { |r| [r[:id].to_s, PQS.render(e.ev.(r))] })
  end

  out.join("\n") + "\n"
end

require_relative "norec_range_gather"
require_relative "norec_derived"
require_relative "norec_group_batch"
require_relative "norec_text_range"
require_relative "norec_integer_beyond"
SCENARIOS = {
  "group_batch" => method(:gen_group_batch),
  "range_gather" => method(:gen_range_gather),
  "derived" => method(:gen_derived),
  "row_materialization" => method(:gen_row_materialization),
  "execution_specialization" => method(:gen_execution_specialization),
  "pushdown" => method(:gen_pushdown),
  "time_key" => method(:gen_time_key),
  "composite_pk" => method(:gen_composite_pk),
  "limit" => method(:gen_limit),
  "join" => method(:gen_join),
  "correlated" => method(:gen_correlated),
  "index_nested_loop" => method(:gen_index_nested_loop),
  "index" => method(:gen_index),
  "cost_plan" => method(:gen_cost_plan),
  "parameter_ranges" => method(:gen_parameter_ranges),
  "candidate_selectivity" => method(:gen_candidate_selectivity),
  "indexed_scalar_aggregate" => method(:gen_indexed_scalar_aggregate),
  "cost_plan_p6b" => method(:gen_cost_plan_p6b),
  "cost_plan_p7" => method(:gen_cost_plan_p7),
  "cost_plan_p8" => method(:gen_cost_plan_p8),
  "cost_plan_dml" => method(:gen_cost_plan_dml),
  "index_mut" => method(:gen_index_mutation),
  "index_expr" => method(:gen_index_expr),
  "index_range" => method(:gen_index_range),
  "index_prefix" => method(:gen_index_prefix),
  "index_vartail" => method(:gen_index_vartail),
  "index_container_tail" => method(:gen_index_container_tail),
  "partial_index" => method(:gen_partial_index),
  "partial_refutation" => method(:gen_partial_refutation),
  "or_in" => method(:gen_or_in),
  "interval_set" => method(:gen_interval_set),
  "any_array" => method(:gen_any_array),
  "body_fold" => method(:gen_body_fold),
  "values_slot_params" => method(:gen_values_slot_params),
  "pk_point_descent" => method(:gen_pk_point_descent),
  "composite_key_set" => method(:gen_composite_key_set),
  "index_key_set" => method(:gen_index_key_set),
  "bounded_limit" => method(:gen_bounded_limit),
  "topk" => method(:gen_topk),
  "hash_join" => method(:gen_hash_join),
  "index_order" => method(:gen_index_order),
  "index_backward" => method(:gen_index_backward),
  "index_key_order" => method(:gen_index_key_order),
  "distinct_order" => method(:gen_distinct_order),
  "distinct_on_order" => method(:gen_distinct_on_order),
  "distinct_on_pushdown" => method(:gen_distinct_on_pushdown),
  "agg_order" => method(:gen_agg_order),
  "join_order" => method(:gen_join_order),
  "join_inl_topn" => method(:gen_join_inl_topn),
  "gin_inl" => method(:gen_gin_inl),
  "gist_inl" => method(:gen_gist_inl),
  "gin" => method(:gen_gin),
  "gin_any" => method(:gen_gin_any),
  "unnest_fold" => method(:gen_unnest_fold),
  "late_join" => method(:gen_late_join),
  "gin_eq" => method(:gen_gin_eq),
  "gin_contained" => method(:gen_gin_contained),
  "gin_container" => method(:gen_gin_container),
  "gin_bpchar" => method(:gen_gin_bpchar),
  "gin_bitmap_or" => method(:gen_gin_bitmap_or),
  "gin_multi_and" => method(:gen_gin_multi_and),
  "gin_correlated" => method(:gen_gin_correlated),
  "gin_or" => method(:gen_gin_or),
  "gin_multi" => method(:gen_gin_multi),
  "gin_float" => method(:gen_gin_float),
  "gin_interval" => method(:gen_gin_interval),
  "gin_mut" => method(:gen_gin_mutation),
  "gin_mutation_scan" => method(:gen_gin_mutation_scan),
  "gin_packed_update" => method(:gen_gin_packed_update),
  "gin_jsonb" => method(:gen_gin_jsonb),
  "gin_jsonpath" => method(:gen_gin_jsonpath),
  "gin_skip" => method(:gen_gin_skip),
  "gin_runs" => method(:gen_gin_runs),
  "gin_run_edits" => method(:gen_gin_run_edits),
  "leaf_key_patch" => method(:gen_leaf_key_patch),
  "packed_array_delete" => method(:gen_packed_array_delete),
  "packed_array_edits" => method(:gen_packed_array_edits),
  "gin_text" => method(:gen_gin_text),
  "gin_stats" => method(:gen_gin_stats),
  "gin_dec" => method(:gen_gin_decimal),
  "gin_bytea" => method(:gen_gin_bytea),
  "varwidth_span" => method(:gen_varwidth_span),
  "lane_key_having" => method(:gen_lane_key_having),
  "grouped_fold" => method(:gen_grouped_fold),
  "gist" => method(:gen_gist),
  "gist_scalar" => method(:gen_gist_scalar),
  "gist_scalar_wide" => method(:gen_gist_scalar_wide),
  "gist_partial" => method(:gen_gist_partial),
  "gist_multicol" => method(:gen_gist_multicol),
  "gist_host" => method(:gen_gist_host),
  "host_array_ops" => method(:gen_host_array_ops),
  "gist_nearest" => method(:gen_gist_nearest),
  "host_srf_stream" => method(:gen_host_srf_stream),
  "host_key" => method(:gen_host_key),
  "host_span" => method(:gen_host_span),
  "exclude_btree" => method(:gen_exclude_btree),
  "tlp" => method(:gen_tlp),
  "pqs" => method(:gen_pqs),
  "cte" => method(:gen_cte),
  "window" => method(:gen_window_frame),
  "window_share" => method(:gen_window_share),
  "predicate" => method(:gen_predicate),
  "setop_logic" => method(:gen_setop_logic),
  "join_comm" => method(:gen_join_comm),
  "paren_lateral" => method(:gen_paren_lateral),
  "right_lateral" => method(:gen_right_lateral),
  "where_pushdown" => method(:gen_where_pushdown),
  "leaf_minmax" => method(:gen_leaf_minmax),
  "text_range" => method(:gen_text_range),
  "integer_beyond" => method(:gen_integer_beyond),
  "leaf_range" => method(:gen_leaf_range),
  "leaf_sum" => method(:gen_leaf_sum),
  "leaf_offset" => method(:gen_leaf_offset),
  "leaf_nullable" => method(:gen_leaf_nullable),
  "leaf_cross" => method(:gen_leaf_cross),
  "leaf_group" => method(:gen_leaf_group),
  "leaf_dense_group" => method(:gen_leaf_dense_group),
  "leaf_hash_group" => method(:gen_leaf_hash_group),
  "leaf_text" => method(:gen_leaf_text),
  "leaf_float_operand" => method(:gen_leaf_float_operand),
  "leaf_operand" => method(:gen_leaf_operand),
  "leaf_expr_group" => method(:gen_leaf_expr_group),
  "leaf_multi_group" => method(:gen_leaf_multi_group),
  "leaf_text_group" => method(:gen_leaf_text_group),
  "leaf_byte_group" => method(:gen_leaf_byte_group),
  "leaf_cast_group" => method(:gen_leaf_cast_group),
  "long_text_group" => method(:gen_long_text_group),
  "leaf_project" => method(:gen_leaf_project),
  "leaf_whole" => method(:gen_leaf_whole),
  "leaf_stream" => method(:gen_leaf_stream),
  "leaf_typed" => method(:gen_leaf_typed),
  "registered_kernel" => method(:gen_registered_kernel),
  "host_fold" => method(:gen_host_fold),
  "network_fold" => method(:gen_network_fold),
  "leaf_pipeline_chain" => method(:gen_leaf_pipeline_chain),
  "leaf_pipeline_group" => method(:gen_leaf_pipeline_group),
  "leaf_pipeline_aggregate" => method(:gen_leaf_pipeline_aggregate),
  "leaf_pipeline" => method(:gen_leaf_pipeline),
  "leaf_relation" => method(:gen_leaf_relation),
  "leaf_small" => method(:gen_leaf_small),
  "leaf_float" => method(:gen_leaf_float),
  "leaf_float_group" => method(:gen_leaf_float_group),
  "leaf_wide" => method(:gen_leaf_wide),
  "leaf_sort" => method(:gen_leaf_sort),
  "constant_folding" => method(:gen_constant_folding),
  "contradiction" => method(:gen_contradiction),
  "conjunct_order" => method(:gen_conjunct_order),
  "dml_contradiction" => method(:gen_dml_contradiction),
  "on_pushdown" => method(:gen_on_pushdown),
  "derived_pushdown" => method(:gen_derived_pushdown),
  "grouped_setop_pushdown" => method(:gen_grouped_setop_pushdown),
  "cte_window_pushdown" => method(:gen_cte_window_pushdown),
  "safe_conjunct_pushdown" => method(:gen_safe_conjunct_pushdown),
  "view" => method(:gen_view),
  "view_write" => method(:gen_view_write),
  "virtual_column" => method(:gen_virtual_column),
}.freeze

# Run one core's harness once; return {basename => "PASS"/"FAIL"/"SKIP"} and the detail line per
# non-pass file, for every metamorphic file in the tree.
def run_core(repo, core, args: [], env: {})
  out, = Open3.capture2e(core[:env].merge(env), *core[:cmd], *args, chdir: File.join(repo, *core[:dir]))
  status = {}
  detail = {}
  out.each_line do |l|
    next unless (m = l.match(%r{^(PASS|FAIL|SKIP)\s+metamorphic/(_norec_\w+\.test)}))

    status[m[2]] = m[1]
    detail[m[2]] = l.strip if m[1] != "PASS"
  end
  [status, detail]
end

# --- argument parsing -------------------------------------------------------------------------
args = ARGV.dup
keep = !args.delete("--keep").nil?
sweep = (i = args.index("--sweep")) ? args[i + 1].to_i : nil
seeds_arg = (i = args.index("--seeds")) ? args[i + 1].split(",").map(&:to_i) : nil
cores_arg = (i = args.index("--cores")) ? args[i + 1].split(",") : nil
scenarios_arg = (i = args.index("--scenarios")) ? args[i + 1].split(",") : nil
bare = args.find { |x| x =~ /\A\d+\z/ }

seeds = seeds_arg || (sweep ? (1..sweep).to_a : [bare ? bare.to_i : 1])
# A sweep is the full differential CI check (all three cores); a single seed defaults to the fast
# dev pair (Go + TS) unless cores are named explicitly.
cores = cores_arg || ((sweep || seeds_arg) ? CORES.keys : %w[go ts])
cores.each { |c| abort "unknown core #{c.inspect} (have: #{CORES.keys.join(', ')})" unless CORES[c] }
(scenarios_arg || []).each { |n| abort "unknown scenario #{n.inspect}" unless SCENARIOS.key?(n) }
scenarios = scenarios_arg ? SCENARIOS.slice(*scenarios_arg) : SCENARIOS

repo = File.expand_path("..", __dir__)
# By default the files go to a scratch corpus root that every core walks via JED_CONFORMANCE_SUITES,
# so the sweep never writes into spec/conformance/suites and can run alongside the corpus walks and
# `verify`, which read that tree. --keep writes into the real tree instead, so the files stay where
# `mise run conformance` and scripts/reduce.rb find them.
scratch = keep ? nil : Dir.mktmpdir("jed-norec")
suites_env = scratch ? { "JED_CONFORMANCE_SUITES" => scratch } : {}
dir = File.join(scratch || File.join(repo, "spec/conformance/suites"), "metamorphic")

# --- generate every (scenario × seed), run each core once, report -----------------------------
FileUtils.mkdir_p(dir)
specs = []
seeds.each do |s|
  scenarios.each do |scn, gen|
    text = gen.call(s)
    base = "_norec_#{scn}_seed#{s}.test"
    File.write(File.join(dir, base), text)
    specs << { scn: scn, seed: s, base: base, rels: text.scan(/^query /).size }
  end
end
total_rels = specs.sum { |sp| sp[:rels] }
span = seeds.size == 1 ? "seed #{seeds.first}" : "seeds #{seeds.first}..#{seeds.last}"
puts "NoREC metamorphic sweep — #{span} × {#{scenarios.keys.join(', ')}} = #{specs.size} files " \
     "(#{total_rels} relations), cores: #{cores.join(', ')}"

# One core's verdict on every generated file: its memory walk, then a disk scenario's files again on
# disk (memory.md §6.6.2), once per work_mem; each must pass every pass. Returns [status, detail].
def check_core(repo, core, specs, suites_env)
  status, detail = run_core(repo, core, env: suites_env)
  DISK_SCENARIOS.each do |scn, passes|
    next unless specs.any? { |sp| sp[:scn] == scn }

    passes.each do |env|
      filter = { "JED_CONFORMANCE_FILTER" => "metamorphic/_norec_#{scn}_" }
      disk_status, disk_detail = run_core(repo, core, args: core[:disk], env: suites_env.merge(filter, env))
      specs.select { |sp| sp[:scn] == scn }.each do |sp|
        next if disk_status[sp[:base]] == "PASS"

        status[sp[:base]] = "FAIL"
        detail[sp[:base]] = "disk#{env.empty? ? '' : " #{env.map { |k, v| "#{k}=#{v}" }.join(' ')}"}: " \
                            "#{disk_detail[sp[:base]] || "#{sp[:base]} (not run)"}"
      end
    end
  end
  [status, detail]
end

failures = 0
begin
  # The cores are independent processes over the same read-only files, so they run at once, up
  # to the host's JED_JOBS; the report below is still in `cores` order.
  verdicts = cores.each_slice(Jobs.cap(cores.size)).flat_map do |batch|
    batch.map { |name| Thread.new { check_core(repo, CORES[name], specs, suites_env) } }.map(&:value)
  end
  cores.zip(verdicts).each do |name, (status, detail)|
    failed = specs.reject { |sp| status[sp[:base]] == "PASS" }
    failures += failed.size
    printf("  %-4s %3d/%-3d files PASS%s\n", name, specs.size - failed.size, specs.size,
           failed.empty? ? "" : "  — FAILED: #{failed.map { |sp| "#{sp[:scn]}@#{sp[:seed]}" }.join(', ')}")
    failed.each { |sp| puts "       #{detail[sp[:base]] || "#{sp[:base]} (not run / skipped)"}" }
  end
ensure
  FileUtils.rm_rf(scratch) if scratch
end

checks = specs.size * cores.size
if failures.zero?
  puts "\nsweep PASS — #{checks} checks (#{specs.size} files × #{cores.size} cores), " \
       "#{scenarios.size} relations/seed, all green."
  exit 0
else
  puts "\nsweep FAIL — #{failures}/#{checks} checks failed."
  exit 1
end
