# Go scan row allocation

The [December 2026 executor audit](results/2026-12-18/report.md)
extends this investigation to typed batches, materialization, joins,
ordering and spill. Its [reproduction steps](results/2026-12-18/report.md#reproduction-and-scope)
use an isolated copy of the measured Go revisions.

The [follow-up audit](results/2026-12-18/remaining.md) measures Boolean
columns, DISTINCT, numeric SUM, scalar membership and windows after the
resident CTE join change. Run the `remaining` and `remaining-profile`
modes separately to reproduce the traces and profiles.

The [post-radix review](results/2026-12-20/report.md) compares 107 Go
queries across two revisions and tests a filtered hash join change in
a disposable build. Run `review`, `review-check` and `review-profile`
separately with `mise run experiment:go-executor-audit`.

The [review after fixed-decimal joins](results/2026-12-20/postjoin/report.md)
replays those queries with 17 additional cases and tests two ways to
avoid batch setup for point lookups in archived builds. Its
[reproduction steps](results/2026-12-20/postjoin/report.md#reproduction)
cover the four `review-joins` modes.

The [session review](results/2026-12-21/session/report.md) compares
52 cases before SIMD, after fixed-decimal joins and after packed text
validation. It measures the effect of enabling cost and query memory
limits separately, and includes longer repeats of ten controls.

Run `mise run experiment:go-executor-audit groupcost` to compare
[resident group results under cost ceilings](../../spec/design/go-typed-execution.md#measurements-for-metered-group-results)
on the two pinned revisions. The isolated runner measures the same
ten queries with and without a statement ceiling.

Run `mise run experiment:go-executor-audit groupcost-decimal` for
[exact aggregate state under cost ceilings](../../spec/design/go-typed-execution.md#measurements-for-metered-exact-aggregates).
The `groupcost-decimal-check` mode repeats six unlimited cases with
longer samples. Run the modes separately.

Run `mise run experiment:go-executor-audit groupcost-extrema` for
[decimal and text extrema under cost ceilings](../../spec/design/go-typed-execution.md#measurements-for-metered-extrema).
The `groupcost-extrema-check` mode repeats three cases with longer
samples both with and without the ceiling.

The [query memory profile](results/2026-12-21/memory/report.md) compares
28 queries with and without a live memory account. It separates changes
in execution paths from accounting overhead, checks spill and rejection
at the measured boundaries, and includes CPU and allocation profiles.
See the [four replay modes](results/2026-12-21/memory/report.md#reproduction-and-scope).

The [bounded totals comparison](../../spec/design/go-typed-execution.md#measurements-for-bounded-group-totals)
repeats the boundary checks with an additional inline projection.
Run `mise run experiment:go-executor-audit memory-decimal-trace` for the
counters, then `mise run experiment:go-executor-audit groupcost-memory`
for paired timings and allocations.

For [resident group output](../../spec/design/go-typed-execution.md#measurements-for-resident-group-output),
run `mise run experiment:go-executor-audit memory-output-trace`. The
`groupcost-output` mode compares timings and allocations across both
memory settings. The `groupcost-output-check` mode repeats the unlimited
HAVING and top-K controls with longer samples.

For [materialized CTE aggregates](../../spec/design/go-typed-execution.md#measurements-for-materialized-cte-aggregates),
run `mise run experiment:go-executor-audit memory-cte-trace` for the
conversion and spill counters, then `mise run experiment:go-executor-audit groupcost-cte`
for six paired comparisons with and without a query memory limit.

For [resident hash joins under memory limits](../../spec/design/go-typed-execution.md#measurements-for-resident-hash-joins-under-memory-limits),
run `mise run experiment:go-executor-audit memory-join-trace` for the
counters, followed by `groupcost-join` for both memory settings and
`groupcost-join-check` for longer unlimited comparisons.

For [DISTINCT under memory limits](../../spec/design/go-typed-execution.md#measurements-for-distinct-under-memory-limits),
run `mise run experiment:go-executor-audit memory-distinct-trace` for
the counters and `mise run experiment:go-executor-audit groupcost-distinct`
for paired timing and allocation comparisons.

For [ROW_NUMBER under memory limits](../../spec/design/go-typed-execution.md#measurements-for-row_number-under-memory-limits),
run `mise run experiment:go-executor-audit memory-window-trace` for the
conversion and spill counters, then `mise run experiment:go-executor-audit groupcost-window`
for six paired comparisons with and without a query memory limit.

The [review after the memory-limit work](results/2026-12-22/review/report.md)
repeats the session review and compares nine queries with cost and
memory limits separately and together. Its [four replay modes](results/2026-12-22/review/report.md#reproduction-and-scope)
cover paired timings, longer controls, execution counters and profiles.

For [materialized CTE aggregates under cost ceilings](../../spec/design/go-typed-execution.md#measurements-for-materialized-cte-aggregates-under-cost-ceilings),
run `mise run experiment:go-executor-audit review-limits-cte-trace`
for the counters. Run the `review-limits-cte` and `review-limits-cte-check`
modes separately for paired timings and longer direct-table controls.

For [materialized CTE readers](../../spec/design/go-typed-execution.md#accounting-for-readers-of-materialized-ctes),
run `mise run experiment:go-executor-audit review-limits-readers-trace`
to check costs, typed operators and row expansions across all four
settings. Then run `mise run experiment:go-executor-audit review-limits-readers`
for six alternating pairs. Use the `both_` cases as the primary comparison.

For [resident hash joins under both limits](../../spec/design/go-typed-execution.md#measurements-for-resident-hash-joins-with-both-limits),
run `mise run experiment:go-executor-audit review-limits-joins-trace`
to check costs, resident joins and ordering by match position. Then run
`mise run experiment:go-executor-audit review-limits-joins` for six
paired measurements of 13 joins and a separate numeric sum control.
Use the `both_` cases as the primary comparison. In these two modes
the `group` suffix denotes `join_group`.

For [inline pipelines with both limits](../../spec/design/go-typed-execution.md#measurements-for-inline-pipelines-with-both-limits),
run `mise run experiment:go-executor-audit review-limits-pipeline-trace`
to check equal cost and confirm that each eligible producer uses batches.
Then run `mise run experiment:go-executor-audit review-limits-pipeline`
for six alternating pairs. Compare the eleven `both_` pipelines first.
The `lazy` and `sum` cases are controls. Here `group` denotes
`full_scan_chainpipe_group` and `owned` materializes its middle stage.

For [derived projections above materialized CTEs](../../spec/design/go-typed-execution.md#measurements-for-derived-projections),
run `mise run experiment:go-executor-audit review-limits-derived-trace`
to check equal costs, block output and typed consumers, then
`mise run experiment:go-executor-audit review-limits-derived` for six
alternating pairs. Use the `both_` cases for the primary comparison.
The `inline`, `cte` and `sum` cases are controls. The task creates the
extra projections in a scratch copy of the benchmark corpus.

## Original streaming cursor study

Production baseline: `109aa27f79d4c6071f5755b9829eb20cde109b8c`, clean detached
checkout before creating `codex/go-row-materialization`. Reference investigation:
`c8101fb0c96136eafbae603791f04c51c66c365c`,
`bench/go-specialization/results/2026-10-20/report.md` at that commit. No
specialization implementation or build tags are used here.

The adopted change reuses one input row per ordinary streaming range cursor.
It preserves the existing full-column reconstruction order, including lazy
wrappers for untouched variable-length columns and eager fixed-width decoding.
It does not replace that sequence with masked decoding: that could change error
visitation. The packed decoder fills a private slice; decoded leaves are copied
into it. Resolution may mutate this private slice, but never a tree-owned row.

`streamingCursor` owns the scratch, not a plan, prepared statement, tree, or pool.
It lasts through filter and projection evaluation, including synchronous nested
queries. Expressions copy Values out of the row; ROW/ARRAY constructors allocate
their own element slices. Overwriting input slots does not mutate their payloads.
Every projected output retains its own slice. `Rows.Row()` exposes that slice;
`Values()` creates a separate `[]any`; `Scan()` converts into caller destinations.
Advancing and closing must preserve retained outputs from all three surfaces.
Host-call read-ahead keeps independently owned input rows and is excluded, as are
point scans (which have only one input), columnar and blocking lanes.

No plan, cost charge/guard, decode/resolve boundary, or query-memory reservation
changes. The single transient input row is not an input-growing row buffer under
memory.md §5.4. LIMIT and OFFSET still run at their existing points. Reuse saves
the row backing allocation, not individual variable-length payload allocations.

The [adoption report](results/2026-10-19/report.md) and compact raw timing samples
are tracked. Generated summaries, profiles, inventories, test logs, and resource
traces belong in ignored `bench/results/go-row-materialization/2026-10-19/`, the
task's default output directory. The original complete evidence bundle remains
there locally; binary profiles and executables stay under `.dev/`.

Reproduce through mise:

```
mise run experiment:go-row-materialization build
mise run experiment:go-row-materialization profile
mise run experiment:go-row-materialization run
mise run experiment:go-row-materialization trace
mise run experiment:go-row-materialization checks
mise run verify
```

Build archives the pinned production Go sources and installs exactly the same
benchmark source in both builds. Profile sets `MemProfileRate=1` before setup,
warms both bindings, snapshots cumulative allocations, runs 100 complete queries,
then snapshots again; pprof subtracts setup from total. Profiling overhead is not
decision timing. Raw profiles include the first snapshot writer's allocations;
the additional `steady-query` reports filter `runtime/pprof` stacks and recompute
percentages. Binary profiles and executables stay under `.dev/`.

Timing uses five fresh sequential process pairs, alternating order, 150 ms per
workload. Setup, prepare and warmup are outside the timed region; cursor open,
drain, value checksum, cost check, and close are inside. File hosts reopen and
warm the database; SkipFsync applies only to fixture preparation. Ad-hoc and
first-call lanes include parse and plan work. Both bindings' checksums and costs
must agree across builds. Each query runs over 4,096 deterministic rows.

`JED_ROW_BASELINE` and `JED_ROW_WORK` select a different comparison revision and
isolated build directory for integration checks; defaults retain the measured
production baseline. `JED_ROW_RESULTS`, `JED_ROW_BENCH`, `JED_ROW_PAIRS`, and
`JED_ROW_TIME` select a separate result directory and affected lanes for one short
targeted recheck.
The recorded control recheck used:

```
JED_ROW_RESULTS=bench/results/go-row-materialization/2026-10-19/recheck \
JED_ROW_BENCH='BenchmarkRowMaterialization/(memory|file)/(point_hit|point_miss|columnar)$' \
JED_ROW_PAIRS=3 JED_ROW_TIME=250ms mise run experiment:go-row-materialization run
```

Adoption requires meaningful complete-query gains and no reproducible control
regression; do not extend measurements repeatedly to chase significance.

`report` rebuilds summaries from existing timing logs. An optional input directory
reads the committed samples while writing summaries to the ignored output directory:

```
mise run experiment:go-row-materialization report bench/go-row-materialization/results/2026-10-19
JED_ROW_RESULTS=bench/results/go-row-materialization/2026-10-19/recheck \
mise run experiment:go-row-materialization report bench/go-row-materialization/results/2026-10-19/recheck
```

`profile-report` rebuilds
the filtered reports from the local binary profiles. `checks-corpus` resumes
checks after unit/race tests without repeating them. Checks run serially: unit,
full race suite, PostgreSQL oracle, two Go NoREC seeds, complete Go memory/disk
corpus, then baseline/candidate resource suites with finite memory in memory,
disk, and forced-spill modes, comparing every record's peak and storage bytes.
`resources` runs only those resource comparisons. The finite accounting budget
is 1 TiB, allowing scalar-limit tests to reach their intended limit; explicit
per-record query-memory budgets still test admission failures. Start this
checkout's PostgreSQL stack with `mise run dev` before oracle/corpus checks.
`trace` compares both builds over all 0–96 statement/lifetime cost prefixes and
context cancellation before open or a cursor pull, at three memory budgets on
both hosts; it records plans, types, rows,
per-pull cost/account balances, memory peaks and terminal errors. It stores the
identical transcript once as gzip plus its SHA-256 digest.
