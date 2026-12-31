# Go typed execution — evaluation and implementation plan

This is an internal execution plan under [layout classes §7](layout-classes.md#7-column-kernels-and-simd).
It changes no SQL behavior, physical plan, cost, memory threshold, format or public API.
The common [cost](cost.md), [memory](memory.md) and [streaming](streaming.md)
contracts apply even when another core uses rows. The current [checkpoint
rules](cost.md#61-the-columnar-lanes-under-a-ceiling) supersede earlier experiments
that disabled optimizations or repeated work to preserve exact abort charges.
A failed cost guard is terminal. Local fallback before committing a speculative
batch remains available for semantic traps, unsupported layouts and spill.

The [operator attribution contract](explain.md#3-analyze-and-actual-attribution)
also supersedes the historical exclusions for EXPLAIN ANALYZE below. Collect
charges in the selected kernel with all active limits.

## Temporary planning storage

The [deferred cursor](streaming.md) can carry one fresh plan from open to
first pull. Walk resolved children and syntax in place for read-only checks
such as CTE reference counting, preserving traversal order, shadowing and
all repetitions. Avoid allocating a list of children or copying whole
expressions to inspect them. Keep plans private when execution can change
an expression, including uncorrelated subqueries and regex compile charges.

## Resolved expressions and plans

Keep the common node small. Store directly traversed children, the
operator tag, column or parameter slot and execution-local state on
the node. Separate immutable details specific to uncommon expressions,
such as domain checks, assignment coercions, SQL/JSON options and host
call signatures. A shallow copy during rewrite or rebinding must leave
independent mutable fields. Keep the zero value valid for generic
walkers. Constants can retain their immutable typed value through
folding and evaluation, preserving exact values and type identity.

During SELECT planning, borrow immutable syntax and names for the
duration of resolution. Keep the original references needed for view
expansion, and avoid parallel copies of the same per-relation state.
Retained plans must own any writable data. These choices must preserve
scope and shadowing, expression traversal, error order, plan-cache
eligibility and all costs, including on custom plans.

For a single-row callback, use the bound signature or the registration
already selected for the call. Copy arguments into the evaluation's
private scratch and perform any required conversion in the same pass.
Finish evaluating nested arguments first. The callback must never see
the source row or scratch belonging to another execution. Keep cost,
size and preparation checks in their normal order.

## What held up

At the first review (integer hash grouping, 1369fd11c) the hypothesis was
that avoiding row decoding would help even without a vector instruction.
At the second (float arithmetic, aaa0ec49f) the question was whether typed
execution could cross operators without a VM. Measurements through text
extrema (f2693bd50) support both. Development builds on one Linux amd64
machine, Go 1.28rc1, CPU 0, median milliseconds over three alternating runs
of the same scratch queries, matching checksums. The last column uses Go's
software SIMD emulation. The original scalar implementation was a separate experiment.

| Workload | First | Second | Third | Third emulated |
|---|---:|---:|---:|---:|
| Numeric chain | 31.50 | 32.28 | 1.30 | 4.58 |
| Grouped chain | 30.77 | 31.42 | 2.12 | 2.02 |
| Materialized chain | 31.36 | 30.56 | 13.11 | 12.96 |
| Text extrema chain | 73.97 | 74.04 | 7.40 | 6.64 |
| Shared CTE | 41.27 | 40.67 | 2.85 | 4.16 |
| Product sum | 3.51 | 0.118 | 0.110 | 3.98 |
| Conditional sum | 5.46 | 4.29 | 4.13 | 6.80 |

Hardware matters most for dense arithmetic. Shared selection, native
intermediates and eliminating materialization also help grouping and text.
The benchmark executable's text section grew from 10,864,145 through
10,993,233 to 11,103,153 bytes. That 2.2% increase alone cannot establish
instruction-cache pressure. Over six build-order permutations the tiny
point hit took 1337 / 1448 / 1504 ns and sparse probes took 1458 / 1569 /
1619 ns. Mixed prefix took 20.15 / 0.686 / 0.734 ms. Treat these as
regressions to investigate. Code generation capacity does not remove the
cost of testing the cross product of paths.

## Work sequence and acceptance criteria

1. Measure point hits, misses and prefix filters. Remove avoidable setup and
   check allocations. Keep lazy snapshots, cancellation and exact charges.
2. Keep a repeatable Go control suite alongside the benchmark corpus, covering
   small and range reads, writes, ordinary scans, joins and typed workloads.
   Compare checksums, time, allocations and executable size on the same build
   settings. Investigate reproducible slowdowns across several paired runs.
3. Record internal path use, materialization, declines and ordered replay
   per session. Test actual path selection independently of output equality.
4. Share column admission, NULL handling and movement for borrowed page views,
   owned blocks and indirect row positions. A retained payload owns its bytes.
   Keep selection and ordering private to each reader.
5. Consolidate layout and operation checks for scans, expressions, groups
   and aggregate inputs. Preserve type identity, host and collation guards.
6. Evaluate searched CASE, COALESCE, NULLIF and common numeric casts over
   native slots. Restrict each branch to reached rows. Charge only reached
   work and replay traps in order before committing a batch.
7. Carry owned batches through materialized CTEs including text, grouping
   and sorting. Gather by position for reordering. Preserve stable ties,
   NULL placement, windows and individual admission at memory boundaries.
8. Use typed keys and matching build positions for hash joins. Preserve NULL
   rejection, canonical bytes, collision checks, duplicate order, ON rechecks,
   and the existing bounded spill path. Verify against an independent join.

Keep ordinary evaluation for unsupported expressions and execution shapes.
Prefer one shared implementation to combinations of specialized loops.
Test optimized vs ordinary execution with NoREC, SQL oracle checks, exact
meter and memory tests, and SIMD emulation. Defer a VM, additional layout
families and window specialization until new measurements justify them.

## Implementation

All eight steps are implemented in the Go core. The original hypothesis
about point lookups was too broad. A whole-key gather can avoid binding
a bitmap, building a scratch row and decoding columns twice. A miss can
skip filter setup entirely. This gives a measurable allocation saving.
These measurements leave the effect on instruction-cache misses unresolved.

The common layer handles layout admission, reduction eligibility, selection,
branch charging, slot copies and indirect reads. Numeric conditional
expressions share it with filters and aggregates. Materialized readers can
keep text and numeric blocks, sort positions and feed the same grouping
table as inline pipelines. A producer that still emits rows can fill owned
blocks once for its readers. The bounded executor can keep two eligible
base tables in blocks for resident inner and left hash joins. It rechecks
ON in build order and can hand matches to an aggregate in blocks.

The boundaries are deliberate. Batches contain up to 256 positions.
The new ordered reader handles direct uncollated keys. Native grouping of
owned results handles a single ordinary grouping set with column keys.
Spills, unsupported shapes and active limits that require individual
admission retain their existing execution paths. Group and join probes
can retreat to those paths before publishing results. The shared
[layout rules](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
describe accounting, ownership and replay.

SQL-visible checks live in [typed_operators.test](../conformance/suites/subquery/typed_operators.test)
and the NoREC generator. Go tests compare path counters, cursor progress,
results, errors and lifetime costs with ordinary execution, including
a 300-match probe that crosses a batch boundary and a failing post-join
filter. The independent join control hides an equality key from the
planner to force a nested loop.


## Before and after

The control suite compares f2693bd50 with this implementation, each
built once with the same updated harness, Go 1.28rc1 and CGO disabled.
Each entry is the median of four runs on CPU 0 of the same Linux amd64
machine. Execution order alternated between pairs. All 17 checksums
matched in each [benchmark diff](benchmarks.md#go-execution-controls).
Times and allocations are per operation. Process-wide allocation counts
include the harness.

| Control | Before (µs) | After (µs) | Time change | Allocations before | Allocations after |
|---|---:|---:|---:|---:|---:|
| `point_lookup_pk_miss` | 1.62 | 1.30 | -19.6% | 35.5 | 24.4 |
| `hash_join_equijoin` | 1,454.89 | 408.69 | -71.9% | 24,956.0 | 5,050.0 |
| `full_scan_prefix_mixed` | 745.15 | 672.67 | -9.7% | 89.0 | 89.0 |
| `full_scan_chainpipe_group` | 2,038.36 | 2,156.12 | +5.8% | 1,624.0 | 1,624.0 |
| `full_scan_chainpipe_materialized` | 12,961.86 | 7,774.99 | -40.0% | 91,291.0 | 40,246.5 |
| `full_scan_textmm_chain` | 6,707.73 | 6,172.19 | -8.0% | 1,799.0 | 1,786.1 |
| `full_scan_relation_shared` | 2,873.71 | 2,974.33 | +3.5% | 1,272.2 | 1,268.1 |
| `full_scan_operand_product` | 112.04 | 104.27 | -6.9% | 43.0 | 43.0 |
| `full_scan_operand_case` | 4,062.43 | 1,278.16 | -68.5% | 56.0 | 71.0 |
| `decimal_sum_scan` | 7,219.63 | 6,876.64 | -4.8% | 200,031.0 | 200,031.0 |
| `pk_point_tiny` | 1.56 | 1.20 | -23.2% | 35.0 | 24.0 |
| `bool_filter_scan` | 2,886.15 | 2,866.63 | -0.7% | 36.0 | 36.0 |
| `control_pk_range` | 76.20 | 31.30 | -58.9% | 87.9 | 69.9 |
| `control_update` | 62.61 | 60.73 | -3.0% | 157.0 | 157.0 |
| `control_conditional` | 14,474.53 | 2,770.79 | -80.9% | 13,238.3 | 259.0 |
| `control_owned_group` | 30,734.75 | 6,213.78 | -79.8% | 400,921.0 | 101,977.1 |
| `control_owned_sort` | 22,895.55 | 7,596.30 | -66.8% | 282,361.8 | 92,922.3 |

The benchmark executable grew from 27,188,499 to 27,303,121 bytes (+0.42%).
Its `.text` section grew from 11,107,473 to 11,155,921 bytes (+0.44%).
The earlier historical builds used the older harness. Only compare sizes
within a series.

The first paired run exposed two issues that the point benchmark missed.
A CPU profile of the 16-row range showed substantial time decoding keys
and evaluating a parameter expression for each candidate. Binding the
integer bound once per execution lets the existing sorted-key comparison
handle it. The chained text workload improved after using the native NULL
bitmap for text and indexing the first 256 group ordinals directly during
text reductions. Larger ordinals still use a batch-local map.

Two smaller regressions persisted. Four more alternating pairs with 20
warmups and 400 iterations each measured the numeric grouped pipeline at
2.127 → 2.202 ms (+3.5%) and the shared numeric CTE at 2.799 → 2.869 ms
(+2.5%). All eight checksum comparisons matched. Group allocations stayed
flat. The shared CTE used four fewer allocations but about 17 KiB more
per query. The conditional sum also used 15 more allocations despite its
lower time. Keep these controls in future comparisons. The [subsequent executor audit](../../bench/go-row-materialization/results/2026-12-18/report.md)
isolates the comparison loop and the cost of retained batch headers.
It also traces 43 workloads and ranks the remaining conversions.

The Go unit suite includes the affected tests under SIMD emulation.
All three cores passed 1,089 in-memory and 954 disk conformance suites
each, with 3 and 138 skips respectively. The new SQL suite also matched
PostgreSQL. The focused NoREC run covered 565 relations across five
seeds and eight scenarios, with 40 files passing on each core. The
38 subquery suites agreed across cores on query-memory peaks in both
storage modes.

## Comparison throughput and retained blocks

The two regressions above are resolved on the audit machine. The predicate
loop now compares present pairs directly with the same integer, float and
byte ordering primitives as the general key comparator. Go 1.28rc1 on amd64
had emitted a call to that comparator per present pair. The compiled numeric
loop now has no such call. Sorting and NULLIF still use the general comparator.
An internal test checks the two implementations against each other, including
NULL masks, mixed widths, signed zero, NaNs and UTF-8 charges.

A retained `typedBlock` holds a row count and column slice, four words
(32 bytes on amd64). Only an active `typedBatch` needs selection and
conditional charging state. The old 80-byte header included those fields in
every block. The logical charges for rows and text and each reader's private
selection are unchanged.

### Measurements

[Raw results](../../bench/go-row-materialization/results/2026-12-18/compact.tsv)
record execution order, warmups, iterations and process means. The comparison
runs (`comp`) used eight balanced rounds on CPU 0 with 20 warmups and 400
iterations per query. Same machine and toolchain as above. The columns show
medians for the pre-regression core (`historical`, f2693bd50), the audited
core (`before`, unchanged at 9e278b79b), the audit's comparison-only build
(`inline`) and both changes together (`after`).

| Per query | Historical | Before | Comparison only | Both |
|---|---:|---:|---:|---:|
| Grouped inline chain, ms | 2.126 | 2.201 | 2.130 | 2.126 |
| Shared numeric CTE, ms | 2.789 | 2.869 | 2.771 | 2.764 |
| Shared numeric CTE, bytes allocated | 671,859 | 689,219 | 689,219 | 628,787 |

Both queries beat the audited build in all eight rounds (−3.4% and −3.6%).
The loop accounts for most of the time recovered. The compact blocks saved
60,432 allocated bytes per shared query at the same allocation count.
The 391 occupied headers alone save 18,768 bytes. Cumulative allocations
also include spare capacity and earlier backing arrays as the slice grows.
The harness executable's code section shrank by 640 bytes.

Four alternating pairs of `mise run bench:go-controls` (`ctrl`) covered
18 queries. Six longer pairs (`extra`) rechecked seven controls. The new
mixed-width shared comparison took 10.179 → 9.567 ms (−6.0%) in the longer
runs. It still allocates about 37 MB per query with a bare two-column producer.
Text extrema and tiny point lookups moved by +0.1% and +0.5% on repeat.
Boolean scans (+0.9%) and single-key updates (+1.4%) were slower in all
six longer pairs with unchanged allocation counts. The cause is unresolved.
All 162 benchmark comparisons matched on row counts and checksums.

## Bare projections into owned blocks

When a bare projection feeds a typed relation, the final blocks now serve
as the gather buffer. The audit's 10,000-row producer no longer builds
20,000 intermediate Value cells. A packed leaf uses the expression
loader's layout checks. Selected rows copy numeric slots and inline text
in scan order. Repeated output columns share immutable text payloads.
A leaf that needs a record decoder can still use the selection bitmap
and put each resolved value straight into its block. Public result
cursors keep their existing emission path.

The gather still reserves each distinct source column once after scanning.
Emission admits every output position, including aliases, in row order.
For a completed bare gather, Go can admit up to 256 results at once
when the entire block fits the cost and memory budgets and precedes the
next cancellation poll. Charge every repeated projection's payload even
if aliases share storage. At a boundary, admit that block in order from
the start, without rerunning the gather. Tests
compare exact memory peaks, costs and errors against the ordinary emitter
and overwrite a source page to check dictionary text ownership.

### Projection measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/bare.tsv)
compare 1c014c801 with this change on the same Linux amd64 host, Go 1.28rc1,
CGO disabled, CPU 0. The table shows medians of six alternating pairs
(`long`), with the same result counts and checksums. All three workloads
ran faster in every pair. Bytes are cumulative process allocations per
query, including the harness. Logical query-memory charges are unchanged.

| Materialized producer | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Audit projection, 10k rows | 0.933 ms | 0.289 ms | −69.0% | 3,109,743 | 167,592 |
| Mixed-width comparison, 100k rows | 9.663 ms | 2.544 ms | −73.7% | 37,018,471 | 1,488,518 |
| Filtered text with aliases, 100k inputs | 9.593 ms | 3.700 ms | −61.4% | 22,108,733 | 3,515,163 |

Four alternating pairs of the 20 [Go controls](benchmarks.md#go-execution-controls)
(`ctrl`) also showed gains of 61–75% for these queries. The short grouped
pipeline runs showed +9.7%. Six pairs at 400 iterations (`recheck`) measured
+0.5%, close to the +0.1% at 160 iterations. In the same recheck text
extrema moved +0.4% and updates +0.3%. Decimal SUM measured +2.4%, slower
in four of six pairs with unchanged allocations. Its cause is unresolved.
All 146 benchmark comparisons matched. The harness code section grew
by 3,488 bytes.

## Mixed projections after ordering

The audit's top-ten query added `abs(x)` to two native outputs. The ordinary
sorter already deferred the call to emission, but expanding 10,000 rows to
reach that sorter cost more than the ten calls. Go now keeps the typed
reader for supported filters and direct order keys. It sorts positions,
applies OFFSET and LIMIT, then gathers the output window in blocks of up to
256. The logical reservation still covers all retained sort positions.

Native output expressions share the block. On each pull, the remaining
expressions read their inputs from a reusable row populated only at the
referenced columns. Each conditional native expression in a mixed list
tracks its own per-position work. A failure in the middle of the list
leaves later charges uncommitted. A speculative native failure replays
that block through the ordinary evaluator in output order. A parent
materializing the result keeps owned slots, including copied text.

This change covers ordered typed readers of derived tables and CTEs.
[Ordered residual predicates](#ordered-residual-predicates-on-typed-inputs)
can supply the same reader with a selection. Computed and collated
sort keys and expressions eligible for host batch prefetch keep their
existing paths. The binding limit of 64 output slots is unchanged.

### Ordered projection measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/mixed.tsv)
compare c88808ed3 with this change on the same Linux amd64 host, Go
1.28rc1, CGO disabled, CPU 0. The table gives medians of six alternating
pairs (`long`). Both mixed queries improved in all six pairs. Allocated
bytes include the harness and are cumulative per query.

| Ordered projection | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Top 10 with ABS, 10k inputs | 0.940 ms | 0.345 ms | −63.3% | 2,025,294 | 163,855 |
| Top 10 with numeric CASE, 10k inputs | 0.359 ms | 0.353 ms | −1.6% | 188,280 | 188,312 |
| Filtered text, LIMIT 300 OFFSET 513, 100k inputs | 20.708 ms | 8.015 ms | −61.3% | 28,839,006 | 4,549,703 |

The CASE control replaces `abs(x)` in `control_mixed_order` with
`CASE WHEN x<0 THEN -x ELSE x END`. Its checksums matched the ABS query.
Four pairs of the 22 [Go controls](benchmarks.md#go-execution-controls)
(`ctrl`) measured −61.8% and −60.0% for the two mixed queries. In six
longer pairs (`recheck`), the grouped chain, shared numeric CTE and
guarded division were within 0.7% of baseline. Primary-key misses
(+1.9%, slower in five pairs) and shared mixed-width comparisons (+1.5%,
slower in all six) warrant monitoring. Their causes are unresolved.
All 160 comparisons matched on row counts and checksums. The harness
code section grew by 3,200 bytes.

## Resident CTE hash joins

The audit found that a materialized CTE could already produce owned
blocks, yet a hash join expanded every reference into rows. A resident
two-input hash join can now borrow those blocks on either side. An
eligible inline CTE can also write its result into blocks for the join.

Each reader applies its own pushed predicate after the full scan charge.
Build and probe visit the selected positions in producer order. A reader
that needs only some columns hides the others with private NULL bits and
empty text spans, so untouched data contributes no payload to the logical
row size. This leaves the shared CTE intact for other readers.

The ordinary spool can consume the same masked rows in order when an
input or the hash table exceeds work_mem. An output spill transfers the
resident prefix and continues with the first row that did not fit.
Independent outer bindings, active cost or query-memory limits and
EXPLAIN ANALYZE retain ordinary CTE reads. The planner, key encoders,
collision checks and LEFT JOIN match rules are unchanged.

### CTE join measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/cte-join.tsv)
compare ef3992bfd with this change on Linux amd64, Go 1.28rc1, CGO
disabled, CPU 0. Medians below cover six alternating pairs (`long`)
with 10,000 rows per input and 2,500 distinct keys. The base control
replaces the CTE in `control_cte_join` with table `a` and joins on
`a.k=b.k`. All four count queries returned 40,000. The filtered LEFT
self-join orders matching IDs and returns the first 20 rows. Bytes are
cumulative allocations per query including harness work.

| Query | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Two base tables | 3.433 ms | 3.449 ms | +0.5% | 3,201,756 | 3,201,756 |
| Bare CTE and table | 12.968 ms | 3.311 ms | −74.5% | 25,939,957 | 3,014,970 |
| Computed CTE key and table | 13.063 ms | 3.377 ms | −74.1% | 25,954,104 | 3,029,128 |
| Two CTEs | 13.538 ms | 3.408 ms | −74.8% | 27,817,395 | 3,045,602 |
| Filtered CTE self-join | 13.262 ms | 9.157 ms | −30.9% | 33,708,194 | 25,178,018 |

All four CTE queries improved in every pair, including four pairs of
the 26 [Go controls](benchmarks.md#go-execution-controls) (`ctrl`).
Six longer pairs of eight controls (`recheck`) put the shared CTE and
operand product within 0.5% of baseline and decimal SUM 2.0% faster.
The mixed top-ten projection ran 1.5% slower in all six pairs with
unchanged allocations. Its cause is unresolved. All 200 comparisons
matched on checksums and row counts. The harness code section grew
by 3,040 bytes.

The Go path test compares results, errors, costs and spill behavior at
input, hash-table and output limits. The hash-join NoREC case checks
independent selections and NULL extension against a nested loop and a
generated match count. The 38 subquery suites agreed on query-memory
peaks across all three cores with the memory account enabled.

## Boolean batches

The [follow-up audit](../../bench/go-row-materialization/results/2026-12-18/remaining.md)
found that a single Boolean column could force a whole CTE into rows,
even when no reader used that column. A Boolean slot now holds 256
truth bits alongside its NULL bitmap. Only Boolean slots allocate a
truth bitmap. A reader's selection stays private.

Packed inputs and computed predicates use the same representation.
WHERE keeps TRUE positions. A projected expression also preserves NULL.
For example, a projected AND skips its right operand when the left side
is FALSE. When the left side is NULL it must evaluate the right side to
distinguish FALSE from UNKNOWN. Only reached rows incur the charge.
Bare projections can gather directly into owned blocks. Chained stages
and ordered readers transfer both truth and validity.

For GROUP BY, use 0 and 1 in the existing group indexes and track NULL
separately. This works for a single key, a tuple or a supported expression.
COUNT(flag) needs only validity. A resident hash join uses the ordinary
Boolean key encoding. The [grouping eligibility rule](memory.md) applies
to all three cores because it determines memory reservations and spill
handover. Host-defined Boolean carriers retain their own equality semantics.

The Go tests compare row results, costs, error prefixes and spill
transitions. The NoREC checks compare three independent CTE filters
and grouped results against conditional counts, and compare a mixed
Boolean and integer hash key against a nested loop. All cores agreed
on query-memory peaks across 39 subquery and 63 aggregate suites,
including forced spill.

### Boolean measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/boolean.tsv)
compare 994eb9113 with this change on Linux amd64, Go 1.28rc1, CGO
disabled, CPU 0. These are medians over six alternating pairs (`long`).
The first three controls use 100,000 rows. The others start with 10,000.
Bytes are cumulative allocations per query, including harness work.

| Query | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Filter on a AND NOT b | 2.868 ms | 0.127 ms | −95.6% | 4,824 | 6,104 |
| Group by a, b | 20.413 ms | 1.701 ms | −91.7% | 42,752,420 | 106,040 |
| Point lookup | 1,316 ns | 1,328 ns | +0.9% | 2,104 | 2,104 |
| Filter on a stored CTE flag | 1.663 ms | 0.214 ms | −87.1% | 5,581,422 | 111,445 |
| Filter on a projected comparison | 1.272 ms | 0.222 ms | −82.5% | 3,641,941 | 112,125 |
| Unused flag alongside an integer | 2.218 ms | 0.210 ms | −90.5% | 6,955,279 | 106,533 |
| Group a flag after two inline stages | 2.702 ms | 0.122 ms | −95.5% | 4,428,829 | 140,054 |

All six scans improved in every pair, including four pairs of the 32
[Go controls](benchmarks.md#go-execution-controls) (`ctrl`). The filter
allocated 1,280 extra bytes per query. The point lookup used the ordinary
path and changed direction between runs. Shared comparisons and mixed
ordering were within 0.5% of baseline in the longer runs.

Six longer pairs of ten controls (`recheck`) put text extrema and decimal
SUM within 1% of baseline. CASE aggregate operands ran 1.8% slower and
the conditional derived table ran 2.5% slower. The base equijoin and two-CTE join
were 0.6% and 1.2% slower respectively in the medians and lost all six
pairs. Each column header now holds one more pointer. These measurements
do not isolate the cause of the slowdowns. The harness code section grew
by 5,696 bytes. All 242 comparisons matched on checksums and row counts.

## Resident SELECT DISTINCT

The reader borrows a CTE or derived table, or collects typed blocks
from a base scan. The membership set uses the same equality classes
as grouped batches. Fixed-width keys use normalized words, including
a single class for both zero signs and one for all NaNs. A single text
key probes the original byte span. Both keep NULL separately. Tuples
use the GROUP BY framing in reusable scratch, with a presence tag on
words and length plus one for text. Empty text and NULL remain distinct.
Only new byte keys need an owned copy. Equality always checks the full
key. The first source row supplies the output, including the original
floating-point bits.
Clear duplicates in the reader’s private selection bitmap. Unordered
queries project that selection directly. Ordered queries build a position
vector sized to the survivors and use the existing indirect projection
to emit the window or populate another owned relation. The source
position breaks ties. The [shared rule](grammar.md#11-distinct) also applies to the row executor,
including active resource ceilings, joins and EXPLAIN ANALYZE.

Under the [ordinary size schedule](memory.md), a resident masked input
bounds each of the membership set, the survivor spool, the sorter and
the output spool when projected columns are unique. For repeated slots,
check the projected size assuming every input survives. If that bound
exceeds work_mem, use the ordinary spill operators before charging keys.

These initial bounds apply with cost and memory ceilings disabled.
[Finite accounts](#resident-distinct-with-a-live-query-memory-account)
use actual first occurrences for admission. The set cannot outgrow the projected rows under
the size schedule because ENTRY and ROW have the same charge.
Each candidate still pays for all text and decimal payloads, including repeated
columns and duplicate rows. The spill-capable row executor builds its
ordinary canonical key once per membership test and retains the same
entry accounting and scratch format.

### Initial DISTINCT measurements

The first implementation sorted the full input before deduplication.
The [subsequent change](#sorting-distinct-survivors) reverses those phases
for eligible queries.

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/distinct.tsv)
compare 4c61f45b2 with this change on Linux amd64, Go 1.28rc1, CGO
disabled, CPU 0. The fixture contains 10,000 rows, 101 non-NULL integer
keys and 526 NULL positions. The count pair measures the same
`count(v)` over a derived DISTINCT result, with or without ORDER BY in
the subquery. Both return 101. The ordered output and GROUP BY controls
both return 102 rows including NULL. The unique-key control uses the ID.

Medians use six alternating pairs with 120 iterations each for the
counts (`recheck`) and six alternating pairs for the other queries
(`long`). Bytes are cumulative allocations including harness work.

| Query | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Unordered DISTINCT then count | 1.835 ms | 0.640 ms | −65.1% | 4,101,489 | 285,022 |
| Ordered DISTINCT then count | 5.308 ms | 1.791 ms | −66.3% | 9,832,957 | 365,017 |
| Ordered DISTINCT on a CTE | 4.733 ms | 1.784 ms | −62.3% | 9,799,749 | 351,583 |
| Ordered GROUP BY on the same CTE | 0.298 ms | 0.294 ms | −1.3% | 301,069 | 301,067 |
| Unique CTE keys, ordered LIMIT 10 | 5.047 ms | 1.850 ms | −63.3% | 12,523,877 | 2,103,442 |
| Ordered DISTINCT on a base table | 4.713 ms | 1.683 ms | −64.3% | 8,785,085 | 325,216 |

[Isolated phase timings](../../bench/go-row-materialization/results/2026-12-18/distinct-phases.tsv)
use six runs of `mise run bench:go-distinct`. Each benchmark starts from
the same prepared typed blocks and excludes the producer and emission.
The set check includes building keys and collecting the first positions
in scan order. The sort builds and sorts the complete position vector.

| Phase | Median | Bytes per query | Allocations per query |
|---|---:|---:|---:|
| Duplicate detection | 0.396 ms | 131,720 | 14,865 |
| Position sorting | 1.152 ms | 81,976 | 3 |

Sorting costs 2.9 times as much time as duplicate detection here.
The extra 1.151 ms in the ordered count agrees with the isolated sort.
The GROUP BY control benefits from sorting only the 102 groups.
That result motivated the review of key charging, tie order and spill
behavior below. The set still constructs
canonical keys per candidate and accounts for nearly all allocation
events in these two phases.

All 296 before-and-after comparisons matched on checksums and row counts,
including four pairs of the 38 [Go controls](benchmarks.md#go-execution-controls).
In longer rechecks, the Boolean pipeline was 2.1% slower and the Boolean
comparison CTE was 0.9% slower in the median. The latter lost all six
pairs. Neither allocated more. The cause remains unresolved. The harness
code section grew by 6,368 bytes.

The Go tests compare pull costs, first error, masked spool contents and
spill decisions at a one-byte budget difference. NoREC compares ordered
windows and unordered counts with grouping and independently generated
keys. Query-memory peaks agreed across cores for the DISTINCT and
subquery suites, including forced spill.

### Sorting DISTINCT survivors

[Paired observations](../../bench/go-row-materialization/results/2026-12-18/dedup-first.tsv)
compare 1b9b89c5a with deduplication before sorting on the same 10,000
rows, Linux amd64, Go 1.28rc1, CGO disabled, CPU 0. All three cores
follow the new [key charging](cost.md) and [spill order](spill.md).
These timings measure Go only. Medians use six alternating pairs per
query. The two counts and unique keys use the longer runs (`recheck`).
The other queries use `final`. Bytes include the harness.

| Query | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Unordered DISTINCT then count | 0.635 ms | 0.639 ms | +0.6% | 285,022 | 280,557 |
| Ordered DISTINCT then count | 1.786 ms | 0.646 ms | −63.8% | 365,017 | 283,989 |
| Ordered DISTINCT on a CTE | 1.784 ms | 0.641 ms | −64.1% | 351,582 | 270,539 |
| Ordered GROUP BY on the same CTE | 0.288 ms | 0.288 ms | +0.1% | 301,068 | 301,068 |
| Unique CTE keys, ordered LIMIT 10 | 1.858 ms | 1.843 ms | −0.8% | 2,103,450 | 2,103,455 |
| Ordered DISTINCT on a base table | 1.691 ms | 0.546 ms | −67.7% | 325,216 | 244,192 |

[Isolated phase timings](../../bench/go-row-materialization/results/2026-12-18/dedup-first-phases.tsv)
use six runs on the same prepared blocks. Duplicate detection includes
resetting the selection bitmap. The two sort cases build their position
vectors from prepared selections.

| Phase | Median | Bytes per query | Allocations per query |
|---|---:|---:|---:|
| Duplicate detection | 398.10 µs | 129,680 | 14,857 |
| Sort 102 first occurrences | 3.94 µs | 952 | 3 |
| Sort all 10,000 rows | 1,147.59 µs | 81,976 | 3 |

The smaller sort saves 81,024 bytes and about 1.14 ms. Building and
probing canonical keys now dominates those two phases. Keeping the
selection in the reader's bitmap also avoids growing a second position
vector when every key is unique.

All 284 paired comparisons matched on row counts and checksums,
including four pairs of all 38 controls and six longer pairs of 14
queries. In the longer runs the update control was 3.2% slower, the
materialized pipeline 2.7% slower and the three CTE joins 1.0–1.2%
slower. The materialized pipeline and the direct CTE join lost all
six pairs. Allocation counts were effectively unchanged for these
controls. These measurements do not isolate the cause. The harness
code section grew by 2,496 bytes.

### DISTINCT membership probes

[Go profiles](../../bench/go-row-materialization/results/2026-12-19/distinct-keys-profiles.txt)
of the nullable integer benchmark put 66.9% of sampled allocation
objects in string builder growth and 33.0% in integer formatting.
The resident reader converted every selected slot to a Value and
encoded every candidate. The spill-capable membership map encoded
a new key again on insertion. It now reuses the key and on disk
consults the entry location without decoding a value.

[Phase measurements](../../bench/go-row-materialization/results/2026-12-19/distinct-keys-phases.tsv)
compare 0a98edea5 with this change using the same expanded
`BenchmarkTypedDistinct` fixture on both builds. Medians use six
alternating pairs at 240 ms per benchmark, CPU 0, Linux amd64,
Go 1.28rc1. Each iteration probes 10,000 candidates. The ordinary
row case uses prepared rows and stays below its spill threshold.

| Membership test | Before | After | Allocations before | Allocations after |
|---|---:|---:|---:|---:|
| 102 nullable integer keys | 395 µs | 73 µs | 14,857 | 9 |
| 10,000 unique integers | 1,518 µs | 325 µs | 39,886 | 79 |
| 101 double precision keys | 875 µs | 72 µs | 27,817 | 9 |
| Four text keys including NULL and empty | 793 µs | 64 µs | 30,016 | 2 |
| 408 integer/text pairs | 1,167 µs | 273 µs | 38,062 | 425 |
| Ordinary row set, unique integers | 1,530 µs | 1,079 µs | 39,886 | 19,985 |

On the nullable integer workload, map insertion now accounts for 74%
of sampled CPU time including callees. The set assigns the word once
and checks whether the map grew. The two sorting controls changed
by less than 0.4%.

[SQL measurements](../../bench/go-row-materialization/results/2026-12-19/distinct-keys.tsv)
include production, consumption and harness work. The table uses
the six alternating pairs in `final` with CGO disabled. Each DISTINCT
query improved in every pair. The text and tuple controls share a
producer that includes NULL, empty, multibyte and 170-byte strings.

| Query | Before | After | Time change | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Unordered DISTINCT then count | 640 µs | 301 µs | −53.0% | 280,557 | 153,399 |
| Ordered DISTINCT then count | 645 µs | 306 µs | −52.5% | 283,989 | 156,831 |
| Ordered DISTINCT on a CTE | 638 µs | 301 µs | −52.8% | 270,542 | 143,399 |
| Unique CTE keys, ordered LIMIT 10 | 1,845 µs | 617 µs | −66.6% | 2,103,455 | 545,736 |
| Ordered DISTINCT on a base table | 549 µs | 218 µs | −60.3% | 244,192 | 117,048 |
| Text DISTINCT then count | 1,254 µs | 531 µs | −57.7% | 1,688,750 | 887,775 |
| Integer/text DISTINCT then count | 1,648 µs | 777 µs | −52.9% | 1,855,239 | 970,737 |
| Same pairs through GROUP BY | 863 µs | 862 µs | −0.1% | 1,325,461 | 1,325,460 |
| Computed unique integers then count | 5,029 µs | 4,558 µs | −9.4% | 11,491,084 | 11,331,883 |

All 330 SQL comparisons matched on row counts and checksums, including
four pairs of all 42 controls. Thirteen controls had six longer pairs
(`recheck`). Four queries had a further six pairs (`extended`).
The mixed DISTINCT gain held at 53.0% and the same GROUP BY stayed
within 0.4%. Boolean GROUP BY ran 3.9% slower in the first recheck
and 1.4% slower in the extended median with unchanged allocations.
The conditional query changed direction between those runs. The
timings do not establish a cause. The harness code section grew by
1,984 bytes.

## Exact numeric SUM

The [representation audit](../../bench/go-row-materialization/results/2026-12-18/remaining.md)
found one new digit slice per non-NULL input in packed and owned scans.
Keep the running coefficient inline in the shared decimal SUM and AVG
accumulator. This covers bigint SUM, decimal SUM and the numerator of
exact AVG. Inputs still arrive in scan order. Compute the aligned
`decimal_work` from the operands before each addition. Memory counts
the actual base-10⁴ digit groups of each prefix, including zero groups
for zero. In a bounded integer window, the sum of at most 2⁶³−1 inputs
of magnitude at most 2⁶³ fits in 127 bits. A whole-table or grouped
scan may accumulate the work locally and debit the window once at its
[cost and cancellation checkpoint](cost.md#61-the-columnar-lanes-under-a-ceiling).

Use the ordinary [uncapped arithmetic](decimal.md) for coefficients or
scale shifts that do not fit. Convert to an ordinary Decimal at the
packed state and final result boundaries. No operand scratch escapes
into a saved total. A copy shares only immutable wide magnitudes.
The resident map may reuse a group's private short digit buffer after
unpacking it by value. The initial zero belongs to the shared template.
Leave it untouched, and always replace wide or spilled state.

### Exact SUM measurements

Compared with `f053bc705` on CPU 0 of an Intel Core Ultra 9 285K,
Linux amd64, Go 1.28rc1. Times are medians of six pairs alternating
which binary ran first. The [profiles](../../bench/go-row-materialization/results/2026-12-19/exact-sum-profiles.txt)
attribute 99.93% of sampled allocations in the original fixed-scale
fold to `u128ToMag`. In the [isolated benchmark](../../bench/go-row-materialization/results/2026-12-19/exact-sum-phases.tsv),
each operation includes 10,000 additions and one final result.

| Prepared inputs | Before | After | Allocations before | After |
|---|---:|---:|---:|---:|
| Fixed scale | 203 µs | 96 µs | 10,002 | 3 |
| Mixed scales | 206 µs | 101 µs | 10,002 | 3 |
| 24 digits | 317 µs | 96 µs | 10,002 | 3 |
| Beyond 128 bits | 564 µs | 389 µs | 30,001 | 20,002 |

The [paired SQL measurements](../../bench/go-row-materialization/results/2026-12-19/exact-sum.tsv)
use the Go harness with CGO disabled. The first eight queries scan
200,000 ledger rows. The last four use matching nullable inputs on
10,000 rows and produce the same checksum. Allocation counts include
the harness and are rounded to the nearest whole allocation.

| Query | Before | After | Time change | Allocations before | After |
|---|---:|---:|---:|---:|---:|
| SUM bigint | 4.50 ms | 2.40 ms | −46.7% | 200,031 | 32 |
| SUM numeric(12,2) | 6.80 ms | 4.77 ms | −29.8% | 200,031 | 32 |
| AVG numeric(12,2) | 6.41 ms | 4.21 ms | −34.3% | 200,133 | 134 |
| COUNT and SUM numeric(24,4) | 14.22 ms | 10.26 ms | −27.9% | 600,033 | 400,034 |
| AVG numeric(24,4) | 13.56 ms | 9.81 ms | −27.7% | 600,144 | 400,145 |
| SUM of products and sums | 41.83 ms | 38.76 ms | −7.3% | 1,600,028 | 1,200,030 |
| COUNT, SUM, MAX in 50 groups | 23.24 ms | 19.80 ms | −14.8% | 400,954 | 200,710 |
| COUNT, SUM in 5,000 groups | 17.78 ms | 16.04 ms | −9.8% | 255,303 | 40,307 |
| SUM bigint, base | 209 µs | 113 µs | −45.9% | 9,491 | 28 |
| SUM numeric(12,2), base | 324 µs | 219 µs | −32.3% | 9,524 | 61 |
| SUM bigint, materialized CTE | 391 µs | 289 µs | −26.1% | 9,797 | 334 |
| SUM numeric(12,2), materialized CTE | 2,412 µs | 2,242 µs | −7.0% | 39,267 | 19,825 |

Packing each resident total in a fresh decimal box initially increased
allocated bytes for the numeric CTE. Reusing the group's short buffer
reduced them from 5.33 MB in the original to 4.98 MB. Row spooling and
projection still account for 68% of the final allocation profile by
flat bytes. The wide scan still allocates twice per row. Measure the
16-byte slot decoder and numeric CTE materialization separately before
adding more arithmetic paths.

All 328 SQL comparisons matched checksums and row counts. Four pairs
covered all 46 controls, with six longer pairs for ten slower controls
and another six for two of those. The Boolean filter and shared CTE
were 0.6% and 0.9% slower in the longest runs, each slower in five
pairs with unchanged allocation counts. The timings do not isolate
a cause. The harness code section grew by 1,696 bytes.

## Fixed-width decimal inputs

For a bare column with a [fixed decimal slot](decimal.md), retain its
signed unscaled integer and the column scale. A 16-byte slot supplies
two words directly, including for coefficients above 36 digits. Narrow
slots can also come from base-plus-offsets regions. Decode the sign
before accumulation. Integer SUM returning numeric and integer AVG
can use the same coefficient input at scale zero. Negative scales
append zeros to the logical integer and zero always has zero digits.
Use uncapped limb arithmetic whenever expansion, alignment or addition
exceeds 128 bits.

A materialized relation may carry these columns when the producer
proves the original slot width and scale. Its readers share immutable
coefficients and have separate selection bitmaps. Count logical decimal
groups for the gather, each result or reference, ordering and spool
admission, applying the ordinary source masks and NULL rules. Include
scale expansion when bounding a whole-group prefix. Preserve ordinary
evaluation for unproven scales, variable-width and host values, and
operators without a compatible decimal kernel.

The Go reader takes the [output declaration](create-table-as.md) of
a direct column through projection, including aliases. The 2-, 4- and
8-byte slots use one signed word per row. A 16-byte slot adds a second
word in the same backing array. This leaves the block header size
unchanged. Readers can test NULL, order positions, compare signed
coefficients and feed COUNT, SUM, AVG, MIN and MAX. Resident grouping
and DISTINCT can also use these slots as keys. Resident hash joins
can compare fixed decimal keys even when the two scales differ.

Compare a fixed coefficient with another fixed coefficient, an integer
or a representable constant. Charge [decimal work](cost.md) using
the aligned logical digit counts of each reached, non-NULL pair.
Compare signs and handle zero separately. Unequal aligned digit counts
decide the order of nonzero magnitudes. Equal counts need at most 38
powers of ten to align the shorter physical coefficient. An overflow
during this unsigned multiplication establishes which magnitude is
larger. No rounding or decimal conversion is needed.

MIN and MAX operate within one bound scale. Compare signed words
and borrow the winning position until the batch commits, using the
same pending group slots as text extrema. Track logical payload changes
at every replacement, even when the final winner has fewer digits.
Commit only changed winners as ordinary accumulator values so replay
and spill can resume at a batch boundary. Mixed groups containing SUM
or AVG preserve the ordered prefix fold and bound its growth including
negative-scale zeros before committing the batch.

If a later WHERE evaluation fails, retain the filter charge and refund
the work already spent on grouping and aggregation, as required by
[cost](cost.md) §6.2. Measure that work from the meter at each commit
because the cost of an addition depends on the sum so far.

The [shared cases](../conformance/suites/query/typed_decimal.test)
cover cross-scale ordering, NULLs and grouped winners across blocks.
The grouped fold NoREC checks compare filtered extrema with independent
aggregate FILTERs. [Go tests](../../impl/go/typed_decimal_test.go)
compare signed endpoints and alignment charges with limb arithmetic,
check parameter binding, and exercise spill and failure boundaries.

### Resident fixed decimal keys

Use the signed coefficient for equality within one fixed-scale key
position. Every block of an input shares that position's scale, including
when a producer computes a decimal column. Compare both words of wide
slots. Keep NULL separate from zero and preserve the first source value
for output. Tuple keys frame each coefficient with a presence tag in the
existing grouping scratch. Scale alignment is unnecessary within a slot.
An unconstrained numeric column still needs ordinary decimal equality.

Apply this to direct GROUP BY keys, SELECT DISTINCT and a single
COUNT(DISTINCT column) over resident blocks. COUNT ignores NULL.
Charge [hash work](cost.md) for each candidate's logical decimal
payload, including repeated positions and the integer zeros supplied by
a negative scale. Include the payload in input spool admission, retained
group entries, membership bounds and sort charges. If an input spills,
transfer the resident prefix in order. If the group or membership state
could exceed its budget, use the ordinary bounded fold.

These measurements predate the [streaming decimal grouping
extension](#decimal-grouping-keys-in-rust-and-typescript). The original
resident implementation collected scan input and completed filtering
before grouping. Materialized relations can still reuse their owned blocks.

[Shared cases](../conformance/suites/query/typed_decimal.test) include
zero and −2⁶⁴, which have identical low words, and two readers of one
materialized product. The grouped fold NoREC checks compare different
physical widths against computed projections and aggregate FILTERs.
[Go tests](../../impl/go/typed_decimal_test.go) compare results and
charges with ordinary execution and check the transition to spill.

### Resident decimal key measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-20/decimal-keys.tsv)
compare against `0265894b3`. Each row shows medians from six alternating
pairs on 10,000 inputs, Go 1.28rc1 with CGO disabled, Linux amd64,
CPU 0 of an Intel Core Ultra 9 285K. The nullable single keys have 101
non-NULL values. The wide coefficients are multiples of 2⁶⁴. The two
SELECT DISTINCT queries count the non-NULL survivors so both have the
same output size. Only the ordered one sorts the survivors.

| Query | Before | After | Speedup | Allocated bytes before → after |
|---|---:|---:|---:|---:|
| GROUP BY 8-byte decimal | 2,057 µs | 598 µs | 3.44× | 3,362,680 → 742,639 |
| GROUP BY 16-byte decimal | 3,334 µs | 638 µs | 5.22× | 4,685,070 → 750,407 |
| GROUP BY 10,000 unique wide keys | 8,681 µs | 3,720 µs | 2.33× | 13,643,793 → 10,049,818 |
| GROUP BY decimal and integer in a CTE | 3,766 µs | 969 µs | 3.88× | 4,534,185 → 1,532,029 |
| SELECT DISTINCT | 2,887 µs | 541 µs | 5.33× | 4,938,062 → 574,186 |
| SELECT DISTINCT with ORDER BY | 2,911 µs | 541 µs | 5.38× | 4,946,841 → 589,298 |
| COUNT(DISTINCT) | 3,176 µs | 482 µs | 6.59× | 4,603,721 → 548,656 |
| COUNT(DISTINCT) on unique wide keys | 4,053 µs | 784 µs | 5.17× | 6,503,498 → 1,135,689 |
| COUNT(DISTINCT) on a materialized product | 2,085 µs | 606 µs | 3.44× | 1,566,173 → 242,546 |

All nine improved in every pair. COUNT(DISTINCT) on repeated keys went
from 112,694 allocations to 320. Unique groups still need one output
representative and aggregate state per input. The executable's code
section grew by 1,120 bytes (0.01%). All 162 comparisons matched on
checksums, row counts and fingerprints.

The base scan identifies slots with variable payload charges at bind
time. In six longer pairs, integer DISTINCT and COUNT(DISTINCT) on
base tables ran 2.0% and 2.4% faster. The integer and mixed-tuple CTE
DISTINCT controls each took 1.0% longer. A derived decimal SUM took
1.4% longer after running 1.3% faster in the short series. The other
four controls ranged from 0.9% to 0.1% faster.

### Fixed decimal hash joins

The two inputs to a resident hash join can have different scales at a
given key position. Encode each coefficient at its own signed scale
using the [canonical decimal key](encoding.md#25-decimal--decimal-order-preserving).
The decimal point is the magnitude's digit count minus the scale.
Extract base-100 pairs from the low end, starting with a single digit
and a padding zero for odd scales. Drop trailing zero pairs without
changing the exponent. This needs at most 20 pairs for 39 digits and
avoids intermediate rescaling, including for negative scales.

Use the ordinary component framing and [hash charges](cost.md). Each
NULL invalidates its tuple and leaves subsequent components chargeable.
Verify full bucket keys and recheck ON in candidate order, including
the decimal comparison work. The output retains both original scales.
When a LEFT probe finds no surviving match, copy its slots into the
resident output and mark the build slots NULL without decoding either
side. Count logical decimal payloads for input, build and output residency,
including non-key columns. Keep the [existing hand-over](#filtered-base-inputs-to-resident-hash-joins)
when any of the three exceeds its budget. Unconstrained numeric inputs
keep the ordinary join.

The [shared SQL cases](../conformance/suites/joins/decimal_hash_join.test)
cover unequal scales, duplicate matches, NULLs, a wide miss, composite
keys and materialized products. The hash join NoREC scenario compares
random scales with wrapped keys that force a nested loop. Go tests
compare the [exact encoding](../../impl/go/typed_decimal_test.go)
with the limb encoder and check [join costs and ordered spill streams](../../impl/go/typed_join_test.go)
against ordinary execution. Query memory peaks for the shared cases
agreed across all three cores in memory, on disk and with forced spill.

### Fixed decimal hash join measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-20/decimal-joins.tsv)
compare against `a021de9d6` on 10,000 rows per input. Medians cover
six alternating pairs with Go 1.28rc1 and CGO disabled, Linux amd64,
CPU 0 of an Intel Core Ultra 9 285K. The wide keys use multiples of
2⁶⁴, so the low words alone cannot distinguish them. The LEFT join
retains every probe and lets only one build row match.

| Query | Before | After | Speedup | Allocated bytes before → after |
|---|---:|---:|---:|---:|
| Nullable numeric(12,2) and numeric(27,5) | 10.63 ms | 3.71 ms | 2.86× | 19,823,082 → 4,165,004 |
| Same-scale CTE self-join | 10.05 ms | 3.07 ms | 3.27× | 15,415,071 → 2,523,885 |
| Two wide keys at scales 0 and 3, then SUM | 15.40 ms | 4.72 ms | 3.27× | 25,323,505 → 4,708,765 |
| Scales −3 and 1 with a residual predicate | 12.86 ms | 4.47 ms | 2.88× | 21,059,735 → 3,762,692 |
| Two decimal key components | 17.26 ms | 5.59 ms | 3.09× | 25,575,423 → 4,633,692 |
| LEFT join with mostly unmatched probes | 4.31 ms | 0.97 ms | 4.45× | 9,104,087 → 1,351,122 |
| Materialized product joined to a wider key | 9.49 ms | 3.21 ms | 2.96× | 11,623,158 → 2,804,395 |

All seven improved in every pair. The nullable cross-scale query went
from 247,863 allocations to 36,136. The executable's code section grew
by 2,400 bytes (0.02%). The seven controls ranged from 1.0% faster
for two integer CTE inputs to 0.6% slower for decimal COUNT(DISTINCT).
Checksums, row counts and fingerprints matched in all 84 comparisons.

### Fixed decimal arithmetic

A bound expression can produce a temporary signed 128-bit coefficient
at a known scale. Integer operands have scale zero. Keep the expression
tree and its ordinary operator order for negation, addition, subtraction
and multiplication. Follow [decimal arithmetic](decimal.md) §4
for display scales. In particular, multiplying a negative-scale column
by a fractional value keeps all fractional places of the latter.
Include the logical trailing zeros of negative scales when computing
[work](cost.md) and aligning coefficients.

Evaluate only selected positions. Each expression occurrence owes its
operator charges even when another aggregate shares the result. Charge
digit work once per non-NULL pair and charge SUM or AVG separately
against each exact running prefix. A streaming projection retains the
per-position charges until the cursor reaches that row.

Check every intermediate before committing the batch. A coefficient too
wide for the temporary slot, an alignment outside the bounded kernel or
a product requiring rounding at the scale cap uses ordinary evaluation.
Discard speculative charges and replay from the first uncommitted row.
A wide intermediate is valid SQL and may cancel later. A running total
can independently grow beyond the slot through the uncapped sum fold.
For a whole group that can replay, bound the possible digits of the
ordinary result through the expression tree before admitting it to the
resident fold. An extremum from replay may exceed the temporary range.
At the same scale its sign decides the comparison with every later
representable candidate.

[Shared cases](../conformance/suites/query/typed_decimal.test) cover
negative scales, NULLs, grouped expressions, reverse scans and wide
cancellation. The grouped fold NoREC relation checks positive products
against aggregate FILTERs with reversed operands. [Go tests](../../impl/go/typed_decimal_test.go)
also check the work charges against limb arithmetic, shared product
binding, the return from wide replay, cost ceilings and spill.

### Computed decimals across operators

Borrow the bound coefficient planes and scale at each pipeline link.
A reversed scan copies both words in logical order. The whole chain
remains provisional until every stage succeeds, so even products of
16-byte inputs can use this path. On a wide result, resume ordered
pulls from the first uncommitted row, including any pending offsets.

Owned blocks must also accept rows from ordinary evaluation. Before
running the producer, bound each computed coefficient using the full
signed range of its input slots, including the most negative value.
Propagate absolute bounds through negation, scale alignment, addition
(use addition for subtraction too) and multiplication. Use the same
checked operations and scale cap as the batch evaluator. Keep a signed
16-byte result only when the bound fits for either sign. Otherwise
choose ordinary materialization before admitting any row. A later
reader can forward the slot and its scale unchanged. These are private
execution layouts and confer no SQL precision or scale declaration.

The [shared cases](../conformance/suites/query/typed_decimal.test)
and grouped fold NoREC queries exercise both kinds of transfer.
[Go tests](../../impl/go/typed_decimal_test.go) also check a late
outlier after several committed batches, negative scales, aliases,
UNION ALL with integer widening, and query memory limits. The shared
cases gave identical peak query memory across all three cores in
memory, on disk and with forced spill.

### Computed decimal transfer measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-20/decimal-carry.tsv)
compare against `774d2523a` on 10,000 items with nullable prices and
quantities. Medians include the harness, with six alternating pairs
on CPU 0 of an Intel Core Ultra 9 285K, Linux amd64, Go 1.28rc1 and
CGO disabled.

| Query | Before | After | Speedup | Allocated bytes before → after |
|---|---:|---:|---:|---:|
| SUM of derived price × quantity | 692 µs | 217 µs | 3.18× | 369,064 → 36,408 |
| Inline CTE, two windows and a second expression | 1,312 µs | 408 µs | 3.21× | 702,367 → 149,133 |
| Derived product with a 16-byte input | 746 µs | 254 µs | 2.94× | 391,271 → 38,440 |
| Filter and group a derived product | 1,201 µs | 399 µs | 3.01× | 445,746 → 208,182 |
| Two readers of a materialized product | 2,832 µs | 769 µs | 3.68× | 5,133,190 → 310,668 |
| Materialize a filtered inline window | 1,320 µs | 355 µs | 3.72× | 1,423,645 → 171,222 |

All six queries improved in every pair. The derived SUM went from
18,182 allocations to 133. The benchmark executable's code section
grew by 2,144 bytes (0.02%). Checksums, row counts and fingerprints
matched across all 114 comparisons.

Materializing the product of a 16-byte input and an integer stayed on
ordinary rows, even though this dataset's products fit. It took 0.1%
longer in the first series and 0.5% longer in six extended pairs.
The residual filter control went from 1.6% slower to 0.7% slower.
The other three extended controls ranged from 1.4% faster to 0.1%
slower. Allocation counts stayed stable across the controls.

### Fixed decimal arithmetic measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-20/decimal-arithmetic.tsv)
compare against `6e6c1cba4` with Go 1.28rc1 and CGO disabled on Linux
amd64, CPU 0 of an Intel Core Ultra 9 285K. The medians cover six
pairs alternating which binary runs first. The first two queries read
200,000 ledger rows. The other six use 10,000 items with nullable
prices and quantities. Timings and allocated bytes include the harness.

| Query | Before | After | Speedup | Allocated bytes before → after |
|---|---:|---:|---:|---:|
| SUM of product and SUM of addition | 40.48 ms | 8.45 ms | 4.79× | 35,191,864 → 23,056 |
| SUM of addition on 16-byte slots | 25.74 ms | 4.31 ms | 5.97× | 24,003,562 → 19,866 |
| SUM(price × integer quantity) | 1,148 µs | 206 µs | 5.58× | 820,209 → 14,880 |
| SUM(price × decimal factor) | 1,364 µs | 267 µs | 5.11× | 1,231,226 → 17,952 |
| Five aggregates sharing a filtered product | 2,225 µs | 254 µs | 8.75× | 1,122,499 → 35,168 |
| Grouped SUM and MAX with a product | 1,904 µs | 420 µs | 4.53× | 1,003,395 → 205,143 |
| SUM of product over a materialized CTE | 1,864 µs | 358 µs | 5.21× | 1,895,714 → 204,408 |
| Filter and sum products after LIMIT and OFFSET | 2,352 µs | 290 µs | 8.10× | 1,811,066 → 59,201 |

All eight targets improved in every pair. The ledger product and
addition query went from 1,200,030 allocations to 77. The code section
of the benchmark executable grew by 6,688 bytes (0.06%). Checksums,
row counts and fingerprints matched across all 126 pairs.

In the short runs the filtered integer CTE was 5.2% slower and the
filtered decimal MAX was 2.8% slower. In six longer pairs the CTE
was 1.5% faster. Filtered MAX had a 1.3% slower median despite winning
four pairs. The other three longer controls ranged from 1.6% faster
to 0.4% slower. Allocation counts for all five remained unchanged.

### Fixed decimal measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-19/fixed-decimal.tsv)
compare with `7849e8e1e`, which already kept exact running sums inline.
The Go harness used Go 1.28rc1 with CGO disabled on Linux amd64, CPU 0
of an Intel Core Ultra 9 285K. The table shows medians of six pairs
alternating which binary ran first. Allocation counts include the
harness. The first seven queries scan 200,000 rows. The last six use
the same 10,000 nullable inputs and have identical result checksums.

| Query | Before | After | Time change | Allocations before | After |
|---|---:|---:|---:|---:|---:|
| COUNT and SUM numeric(24,4) | 10.10 ms | 4.55 ms | −54.9% | 400,034 | 34 |
| AVG numeric(24,4) | 9.54 ms | 4.05 ms | −57.5% | 400,145 | 145 |
| COUNT and SUM numeric(12,2) | 4.74 ms | 4.64 ms | −2.2% | 32 | 32 |
| AVG numeric(12,2) | 4.22 ms | 4.14 ms | −1.8% | 134 | 134 |
| SUM bigint | 2.40 ms | 2.02 ms | −15.8% | 32 | 32 |
| COUNT, SUM, MAX in 50 groups | 20.03 ms | 20.03 ms | 0.0% | 200,709 | 200,709 |
| COUNT, SUM in 5,000 groups | 15.91 ms | 15.69 ms | −1.4% | 40,307 | 40,307 |
| SUM bigint, base | 110 µs | 92 µs | −16.8% | 28 | 28 |
| SUM numeric(12,2), base | 217 µs | 226 µs | +4.0% | 61 | 61 |
| SUM numeric(24,2), base | 483 µs | 214 µs | −55.7% | 18,915 | 61 |
| SUM bigint, materialized CTE | 287 µs | 276 µs | −4.0% | 334 | 334 |
| SUM numeric(12,2), materialized CTE | 2,216 µs | 321 µs | −85.5% | 19,825 | 370 |
| SUM numeric(24,2), materialized CTE | 2,259 µs | 315 µs | −86.1% | 29,204 | 370 |

The wide scans and both decimal CTEs improved in every pair. The
8-byte CTE went from 4.98 MB to 136 kB allocated per query. The
16-byte CTE went from 4.86 MB to 220 kB. The remaining difference
tracks the extra plane of high words. The harness code section grew
by 5,088 bytes.

All 480 comparisons matched row counts and checksums, including four
pairs of the 48 controls and six longer pairs of 35 controls. The
8-byte base control changed direction in the longer run (−1.7%).
Mixed ordering improved by 1.6%. The two Boolean CTE controls ran
2.4% and 3.8% slower and the two DISTINCT counts ran 1.5% slower in
the longer medians. All four slowed in six of six pairs with unchanged
allocation counts. A filtered CTE join slowed by 2.1% in the median.
The [shared path measurements](#shared-projection-and-join-costs)
below follow up on these changes.

### Fixed decimal comparisons and extrema

The [executor review](../../bench/go-row-materialization/results/2026-12-20/report.md#other-costs-worth-separating)
attributed 98% of sampled allocation bytes in the filtered ledger scan
to building decimal values. The new [paired measurements](../../bench/go-row-materialization/results/2026-12-20/decimal-slots.tsv)
compare against `78b397134` on CPU 0 of an Intel Core Ultra 9 285K
with Go 1.28rc1, Linux amd64 and CGO disabled. Six pairs alternate
which binary runs first. Times and allocated bytes per query are
medians including the harness. All 108 pairs, including the longer
controls, matched on row counts, checksums and fingerprints.

| Query | Before | After | Speedup | Allocated bytes before → after |
|---|---:|---:|---:|---:|
| 200k COUNT and SUM | 4.62 ms | 2.09 ms | 2.21× | 4,344 → 4,584 |
| 200k filtered MAX, numeric(12,2) | 15.51 ms | 3.56 ms | 4.36× | 9,609,762 → 19,781 |
| 200k filtered MAX, numeric(24,4) | 20.98 ms | 3.63 ms | 5.78× | 8,009,744 → 24,602 |
| 200k SUM and MAX in 50 groups | 18.35 ms | 5.53 ms | 3.32× | 9,799,731 → 298,211 |
| 10k compare with zero | 628 µs | 103 µs | 6.12× | 346,921 → 10,816 |
| 10k compare two columns across scales | 1,065 µs | 143 µs | 7.43× | 824,442 → 10,768 |
| 10k MIN and MAX | 843 µs | 162 µs | 5.20× | 686,081 → 16,008 |
| 10k filtered SUM on a materialized CTE | 723 µs | 311 µs | 2.33× | 571,952 → 231,353 |
| 10k filtered MIN and MAX on a materialized CTE | 1,864 µs | 495 µs | 3.77× | 2,399,146 → 354,830 |
| 10k SUM, MIN and MAX in 17 CTE groups | 3,142 µs | 918 µs | 3.42× | 2,600,470 → 623,256 |

Each target improved in every pair. Even the unfiltered ledger SUM
benefited from skipping the per-record callback. It added four setup
allocations. The benchmark binary's code section grew by 7,712 bytes
(0.07%).

The first implementation tested for decimals inside the shared
comparison loop. A filtered integer CTE control slowed by 2.3% in
six longer pairs. Dispatching once per batch left that control 1.7%
slower in short samples and 0.6% faster in the longer repeats. The
other longer controls ranged from 0.8% faster to 0.1% slower. All four
retained their allocation counts.

## Shared projection and join costs

When a complete checkpoint window survives selection and all projected
columns pass the packed input checks, fill the owned block one column
at a time. Split at the destination block boundary. Source and destination
bit offsets are independent. Keep earlier slots intact and exclude bits
beyond this window, including bits from the same leaf. Read aliases from
the first owned copy and retain inline text independently of the leaf.
Expression scratch starts at slot zero and replaces whole bitmap words.
Only retained blocks need to merge partial words. Both readers use
the existing integer unpackers for stored runs, including compressed
offsets and exceptions. Elided columns still read the corresponding
key bytes. Computed results and sparse selections append individual
matches in physical order. The checkpoint schedule and logical gather
sizes stay the same.

The Boolean scan also exercises 64-bit extrema. When at most half
of a window survives, visit set bits directly. Denser windows keep
the masked vector reduction and full windows omit the mask. All three
compute the same unsigned extrema of integer keys and normalized float
keys. The float winner lookup still resolves ties in row order.

For row output from a typed hash join, copy surviving matches into
private slices of bounded storage while the spool is resident. Preserve
per-row admission, order and the first spill position. Once on disk the
spool consumes the scratch row synchronously. Keep typed aggregate
output and its existing spill transition.

### Shared path measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-19/shared.tsv)
use the same Linux amd64 machine, CPU 0, Go 1.28rc1 and CGO disabled.
In `repro` the before and after columns compare `7849e8e1e` with
`6a6e9479d`. All five queries slowed in all four pairs. The other
suites compare `6a6e9479d` with this change. Each suite alternated
which binary ran first. The table shows separate medians for the
two comparisons. All five queries improved in every `final` pair.

| Query | Repro before | Repro after | Final before | Final after | Final change |
|---|---:|---:|---:|---:|---:|
| Boolean CTE filter | 208 µs | 214 µs | 212 µs | 87 µs | −59.1% |
| CTE with unused Boolean | 204 µs | 212 µs | 212 µs | 83 µs | −60.7% |
| DISTINCT count | 301 µs | 304 µs | 305 µs | 211 µs | −30.8% |
| Ordered DISTINCT count | 306 µs | 310 µs | 311 µs | 218 µs | −30.0% |
| Filtered CTE self-join | 9.04 ms | 9.17 ms | 9.28 ms | 8.62 ms | −7.1% |

[CPU profiles](../../bench/go-row-materialization/results/2026-12-19/shared-profiles.txt)
include harness setup. At equal iteration counts the Boolean gather
fell from 1.75 to 0.24 sampled CPU seconds and the DISTINCT gather
from 1.40 to 0.72. These two queries share the cost of building the
CTE. The DISTINCT membership and sort algorithms are unchanged.
The join's match writer fell from 0.55 to 0.26 sampled seconds.
Allocations fell from 91,667 to 77,144 per query. Allocated bytes
rose from 25.18 to 25.20 MB with the bounded chunks. The harness
code section grew by 4,512 bytes.

The all-match Boolean filter improved by 55.7%. The 8- and 16-byte
decimal CTE sums improved by 21.3% and 20.5%. Their base scans
changed by less than 0.5% in `recheck`. The standalone Boolean scan
improved by 18.8% there and 20.4% in `wide`. Trying set-bit iteration
at every density had slowed dense bigint scans by 8–12% in exploratory
runs. The half-window cutoff is a local tuning choice and may have
a different crossover on other CPUs.

Two small regressions remained in `extended`. Dense nullable bigint
extrema took 149.1 µs versus 147.4 µs (+1.2%, slower in six pairs).
The mostly absent primary-key lookup took 1,254 ns versus 1,228 ns
(+2.2%, slower in five pairs). That lookup bypasses the block gather
and reduction. Neither allocation count changed. The
[follow-up](#point-bounds-and-dense-extrema) measures both paths again.
The partial text gather moved in both directions (−0.6%
in `final`, +0.7% in `recheck`).

All 490 paired comparisons agreed on row counts and checksums.
They cover four pairs for reproduction and the 50 controls, and
six pairs each for `final`, `wide`, `recheck` and `extended`.

## Point bounds and dense extrema

For inclusive bounds with identical encoded endpoints, reuse the
existing B-tree search primitives. When encoding a complete equality
tuple, both endpoints can refer to the same immutable bytes.
A probe equal to a separator descends to its right child. The leaf
search returns one entry or an empty interval at the insertion
position. Search a shared key prefix once per leaf. Keep the same
range walk, residual predicates, node counts and
[point descent charges](cost.md#index_fetch--a-point-descent-to-one-table-row)
for both hits and misses. Exclusive bounds and composite prefixes
keep the ordinary two-edge search.

When a range reader or a writer needs contiguous copies of prefixed
keys, size the output directly from the fixed key width or the two
ends of the suffix directory range. Neither operation visits individual
keys until the copy itself.

For dense 64-bit extrema, the values are unsigned order keys, including
normalized float keys. Flip the high bit once per vector so both
signed comparisons preserve key order. Apply the selection mask to
the comparison results. Restore unsigned order after reducing the
lanes and before visiting any scalar tail. Keep the original
positions for the floating-point winner lookup. Preserve the sparse
iteration threshold and ordered SUM.

### Point and extrema measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-19/point-extrema.tsv)
use Go 1.28rc1, CGO disabled, Linux amd64 and CPU 0 of an Intel Core
Ultra 9 285K. The `repro` suite compares `6a6e9479d` with `2746a298c`.
The mostly absent probes slowed by 3.8% in the median and lost all
four pairs. The dense bigint difference was smaller this time (+0.4%,
two losses). The results below are medians of six alternating pairs
against `2746a298c` from `last`. Each row improved in all six pairs.

| Query | Before | After | Time change |
|---|---:|---:|---:|
| Primary key, about 90% misses | 1,288 ns | 1,120 ns | −13.1% |
| Primary key, all misses in one gap | 1,118 ns | 1,014 ns | −9.3% |
| Composite primary key hit | 1,532 ns | 1,350 ns | −11.9% |
| Single-leaf hit | 1,072 ns | 1,040 ns | −3.1% |
| Bigint extrema, 43% selected | 155.8 µs | 150.3 µs | −3.6% |
| Bigint extrema, 57% selected | 172.5 µs | 156.8 µs | −9.1% |
| Bigint extrema, 86% selected | 147.9 µs | 140.8 µs | −4.8% |
| Bigint extrema, all selected | 132.3 µs | 125.7 µs | −5.0% |

A separate direct comparison with `6a6e9479d` (`prev`) measured −9.3%
for mostly absent probes and −3.9% for dense nullable bigint extrema.
The prior regressions are small relative to these changes. The
[CPU profiles](../../bench/go-row-materialization/results/2026-12-19/point-extrema-profiles.txt)
identify costs to remove but cannot establish why the earlier build
slowed. At equal iteration counts, sampled CPU time in the leaf
window search fell from 0.79 to 0.23 seconds and the complete query
call from 3.58 to 3.20 seconds. Each point query saved one allocation.
The extrema reduction fell from 1.46 to 1.35 seconds with unchanged
allocation counts. The harness code section grew by 544 bytes.

The early update control prompted the change to sizing prefixed
keys. In the final repeat (`again`), single-key updates changed by
+0.3% and the range control by −0.8%, each splitting the six pairs.
Three Boolean CTEs and a guarded division ran 3.0–4.2% slower in
`confirm` with unchanged allocation counts. To test sensitivity to
code placement, `layout` links both versions with the same
`-ldflags=-randlayout=N` per pair, using the pair number as the seed.
Those four differences fell below 1% in the medians across layouts.
The two targeted gains persisted in every layout (−13.9% and −2.7%).
The ordinary build still shows the smaller control regressions.

All 502 comparisons matched row counts and checksums. The `all` suite
contains four pairs for each of 53 controls. Outside `repro` and
`prev`, all suites compare `2746a298c` with this change.

## Resident COUNT(DISTINCT)

For a single ungrouped `COUNT(DISTINCT column)` over one resident
input, reuse the [SELECT DISTINCT](#resident-select-distinct) membership
pass on the reader's private selection. Apply WHERE first. Charge
aggregate accumulation for every selected row, including duplicates
and NULLs. Treat NULL as already seen, and charge hash work for every
non-NULL payload probed. The remaining count is the ordinary count
accumulator, including zero on empty input. Other readers keep their
original selections. [Aggregate semantics](aggregates.md#distinct-inside-an-aggregate-countdistinct-x)
and finalization are unchanged.

This is a representation choice within the eager or bounded fold.
It leaves the [shared columnar admission rule](memory.md#54-lanes)
unchanged. For bounded execution, prove the membership map fits even if
each selected row adds a distinct `[group ordinal, aggregate index,
argument]` entry, including text bytes. Otherwise use the ordinary
spill-capable fold before any membership probe.

The [common consumer](layout-classes.md#common-aggregate-consumer)
also accepts integer membership over completed join positions, including
grouped and mixed lists. Keep both cost ceilings and query accounts
active. Scope membership to each group and aggregate and read the
argument's validity separately from its key. A repeated match still
reaches the other accumulators.

### COUNT(DISTINCT) measurements

[Paired SQL results](../../bench/go-row-materialization/results/2026-12-19/count-distinct.tsv)
compare `61b39fd58` with this change on CPU 0 of an Intel Core Ultra 9
285K, Linux amd64, Go 1.28rc1 with CGO disabled. Each row below shows
the median of six process means with alternating build order and
10 warmups followed by 100 executions over 10,000 input rows.

| Query | Before | After | Speedup | Bytes allocated before | Bytes allocated after |
|---|---:|---:|---:|---:|---:|
| Nullable integers in a materialized CTE | 2,033 µs | 216 µs | 9.42× | 3,875,750 | 140,015 |
| Same keys in a base table | 1,624 µs | 202 µs | 8.04× | 2,859,461 | 112,280 |
| Unique integer IDs | 2,534 µs | 494 µs | 5.13× | 4,486,266 | 439,081 |
| Nullable text in a materialized CTE | 2,853 µs | 413 µs | 6.90× | 5,852,915 | 874,670 |
| COUNT(v) after SELECT DISTINCT v from the first CTE | 222 µs | 219 µs | 1.01× | 153,399 | 153,399 |

All four target queries improved in every pair. The benchmark executable's
code section grew by 1,568 bytes. Nullable bigint extrema and bigint SUM
over owned blocks ran 1.4% and 2.9% slower in the initial six pairs.
Increasing these controls to 1,500 executions per process gave −0.2%
and +0.3% (`recheck`). With six paired executable layouts
(`-ldflags=-randlayout=N`, N from 1 through 6), the differences were
−1.6% and +0.4%. The integer CTE speedup held in all twelve additional
pairs. All 126 comparisons matched on row counts and checksums.

## Scalar membership readers

For a scalar IN or quantified subquery, keep an eligible producer's
owned column in the statement's existing first-use slot. A correlated
probe borrows its result only until the expression finishes. Keep the
[subquery execution order](cost.md#subqueries--initplan-once-on-first-use-correlated-per-outer-row),
including early setup of possible point sources and reset on discarded attempts. Estimates,
statistics and index bounds can read individual elements in result
order. The logical [result reservation](memory.md#53-release-points) and
its release are independent of the physical representation.

Probe native integer, float, Boolean and text slots with their NULL
bitmap. IN and ANY stop at the first true comparison and ALL at the
first false one. Preserve the charge and cancellation checkpoint for
every logical position, including positions skipped by an index.
Keep row-valued comparisons, element conversions, decimal comparisons
and collated ordering on the general evaluator. Measure conversion once
per result separately from probing a prepared result repeatedly.

### Membership measurements before early termination and indexing

[Prepared results](../../bench/go-row-materialization/results/2026-12-19/membership-probes.tsv)
from `mise run bench:go-membership` isolate a single copy of 10,000
nullable integers and a series of 32 probes. The copy took 54.1 µs
and allocated 327,680 bytes. Retaining the producer's blocks skips it.
The following medians of six runs exclude the copy and the producer.
Neither probe loop allocated.

| 32 probes | Elements visited | Flat values | Native blocks |
|---|---:|---:|---:|
| IN | 320,000 | 2,028 µs | 583 µs |
| Equality ANY | 10,509 | 77.7 µs | 4.80 µs |

The first 32 positions supply the left operands. The 31 non-NULL
probes find an early match. The other probe has a NULL left operand
and visits all 10,000 elements. This makes the ANY timing sensitive
to the cheap NULL check. The SQL miss controls below visit the entire
column with a non-NULL left operand.

[End-to-end SQL results](../../bench/go-row-materialization/results/2026-12-19/membership.tsv)
compare `9004bd8a6` with this change. Both studies used CPU 0 of an
Intel Core Ultra 9 285K with Go 1.28rc1 on Linux amd64. The SQL
harness used CGO disabled and six alternating build pairs. The first
six rows use 10,000 positions and 101 distinct non-NULL integers.
Bytes measure allocation volume per execution.

| Query | Before | After | Bytes before | Bytes after |
|---|---:|---:|---:|---:|
| IN hit | 186 µs | 69.8 µs | 400,242 | 72,531 |
| IN miss with NULL | 180 µs | 69.6 µs | 400,224 | 72,515 |
| 32 IN probes | 2,151 µs | 738 µs | 417,395 | 89,685 |
| ANY hit | 119 µs | 51.7 µs | 400,337 | 72,532 |
| ANY miss with NULL | 204 µs | 68.0 µs | 400,322 | 72,516 |
| 32 equality ANY probes | 226 µs | 67.0 µs | 417,482 | 89,684 |
| IN over 100,000 products | 2,879 µs | 1,824 µs | 3,730,968 | 527,819 |

All seven improved in every pair. Both repeated cases also improved
in six pairs linked with `-ldflags=-randlayout=N` for N from 1 to 6.
The full-scan float array control took 1.0% longer in the ordinary
build and 0.2% longer across layouts. The indexed integer and float
subqueries were within 1.2% of baseline. The executable code section
grew by 1,760 bytes. All 96 SQL comparisons matched on checksums and
row counts.

### Repeated probes

The [shared cost rule](cost.md#subqueries--initplan-once-on-first-use-correlated-per-outer-row)
now counts comparisons through the first match for IN and NOT IN.
This also makes the prepared 32-probe IN case cost 10,509 comparisons.
A NULL scalar against a nonempty native result can return UNKNOWN
after billing the full length, without reading slots.

Go can reuse an equality index on one uncorrelated typed result for
IN, NOT IN, `= ANY` or `<> ALL`. Keep the original result for point
sources. Start indexing on the next non-NULL probe after walking eight
result lengths in total, for results of at least 64 positions. Add only
positions reached by that probe. A later lookup either finds the first
ordinal or resumes at the end of the indexed prefix. A miss is UNKNOWN
if a NULL was seen. Keep byte equality for text and canonicalize signed
zeros and NaNs for float equality.

The index expires with the result, including on a discarded attempt.
Under a query memory limit use the ordered walk. Otherwise bound each
index by the smaller of 1 MiB and any positive work memory setting,
counting one entry, two value slots and any copied text per distinct
key. Exhaustion discards the index and resumes the walk without retry.
If at least three quarters of the first block are distinct fixed-width
keys, reserve room for the remaining positions when the budget permits.
These are local heuristics. Every path preserves logical comparison
charges, ceiling checks and cancellation polls.

[SQL measurements](../../bench/go-row-materialization/results/2026-12-19/membership-index.tsv)
compare `0e836a8f3` with this change on the same machine and toolchain
as the previous study. Each entry is the median of six alternating pairs,
with 10 warmups and 100 timed executions per membership control.
Both builds include the subquery producer. The new build includes the
cost of creating and filling the index when eligible.

| Probe pattern over 10,000 rows | Before | After | Speedup | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| IN, one early hit | 70.9 µs | 50.6 µs | 1.40× | 72,531 | 72,547 |
| IN, 32 mostly early hits | 742 µs | 62.6 µs | 11.86× | 89,684 | 89,700 |
| Equality ANY, 32 mostly early hits | 68.2 µs | 65.8 µs | 1.04× | 89,684 | 89,700 |
| IN, 128 probes without matches | 2,567 µs | 315 µs | 8.14× | 92,046 | 96,740 |
| Equality ANY, 128 probes without matches | 2,577 µs | 314 µs | 8.20× | 92,046 | 96,740 |
| IN, 128 late hits | 2,137 µs | 448 µs | 4.77× | 92,038 | 406,746 |
| Equality ANY, 128 late hits | 2,106 µs | 448 µs | 4.70× | 92,038 | 406,746 |

The early probes stay below the index threshold. The [prepared
measurements](../../bench/go-row-materialization/results/2026-12-19/membership-prefix.tsv)
put the 32 native probes at 1.27 µs for IN and 1.29 µs for equality
ANY with zero allocations. The latter two pairs of SQL workloads
exercise reuse. The late hits cost about 315 KB more allocation per
execution because nearly all keys are distinct. Both sets of repeated
misses and late hits improved in every pair.

One-off misses took 1.6% longer for IN and 1.8% longer for equality
ANY. The integer and float point subqueries were 1.1% slower and 0.4%
faster respectively. The float control used 7,500 timed executions
after 500 warmups because the default 64 executions varied widely.
All 102 comparisons matched on checksums and row counts. The Go
benchmark executable's code section grew by 5,568 bytes.

## Remaining representation changes

### Window ordering and intermediate spools

The [earlier audit](../../bench/go-row-materialization/results/2026-12-18/remaining.md#5-windows-should-follow-the-ordering-work)
identified two sorts and a full conversion for ROW_NUMBER over a materialized
CTE. A single ROW_NUMBER over an owned CTE or derived table can use the
typed order comparator, a private result column and the existing projection
reader. Number all surviving positions after WHERE. Keep their input
ordinals as the tie break, write results back by position and gather only
the requested output. A second reader of the same CTE sees its own order
and selection. An identical unpartitioned final order reuses the sorted
positions and charges the key payload a second time. A different order
uses the existing typed query sorter. Partitioning uses the grouping tuple
encoder in first-seen order. Fixed decimals support ordering and stay on
the row path for partition keys.
Keep the [prefix shortcut](window.md#52a-the-windowed-top-n-a-limit-short-circuit)
first. Grouped windows, DISTINCT, collated ordering, compound window keys,
multiple specifications, EXPLAIN ANALYZE and active cost ceilings keep
the row executor.

The bounded executor must still pass the same rows through WHERE, window,
order decoration, sorter and result spools. Reuse storage only within their
existing ownership and admission boundaries. Preserve each charge, release,
scratch transition and error point ([memory.md](memory.md) §§5–6).

In the row executor, an unpartitioned window admits the empty key once
and fills one index vector. A partitioned window reuses key scratch.
Resident spool passes reuse the consumed prefix of the row header array.
This is safe because each pass reads one row before writing one. When the
sorter spills and sorts that prefix it cannot disturb any unread row.
The ordering pass copies values only to append new slots and builds the
sort slot descriptors once. Every owner still calls its ordinary admission
method. A spilled stream has no resident headers to reuse.

#### Measurements

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-19/window-order.tsv)
compare `c31bfd670` with this change on the same Go 1.28rc1 Linux amd64
machine as the membership study, pinned to CPU 0 with cgo disabled.
These are medians of complete SQL executions over 10,000 rows returning
ten. The first five cases measured 40 executions per build after three
warmups. Allocation is bytes per execution.

| Query | Before | After | Speedup | Bytes before | Bytes after |
|---|---:|---:|---:|---:|---:|
| Matching window and final order | 5,021 µs | 1,767 µs | 2.84× | 3,976,643 | 357,315 |
| Different final order | 2,438 µs | 1,844 µs | 1.32× | 3,976,587 | 439,269 |
| Nullable partition key | 1,702 µs | 614 µs | 2.77× | 3,963,953 | 586,786 |
| Already ordered CTE | 1,487 µs | 268 µs | 5.54× | 3,966,525 | 345,248 |
| Blocking window, order and DISTINCT | 7,175 µs | 5,336 µs | 1.34× | 17,032,151 | 9,072,103 |
| Primary-key prefix | 3.83 µs | 3.57 µs | 1.07× | 7,144 | 6,976 |

The first five improved in every pair. The prefix case varied widely
over 40 iterations. The table uses the repeat with 500 warmups and 20,000
iterations, which improved in all six pairs. All 78 comparisons matched
on checksums and row counts. The top ten without a window took 1.8%
longer, partition pushdown 0.5% longer, its residual control 1.2% longer
and a shared named window 0.8% longer. Executable code grew by 8,096 bytes.

Separate CPU and allocation profiles used 360 executions per case with
Go's runtime profiler around the benchmark process. On the matching order
the window stage used 41.8% of baseline CPU samples, the final sort 42.5%
and row expansion 5.2%. The remaining typed position comparison used 83.3%
of the smaller CPU sample after the change. For the partitioned case the
partition builder used 39.1% of CPU samples after the change. In the
blocking case cumulative allocation attributed to ordering fell from
2,457 to 435 MiB. Across passes, spool pushes still accounted for 32.8%
of allocated bytes. These cumulative figures overlap.

The remaining gap between the ordered CTE and the primary-key prefix
also includes producing and charging 10,000 rows. Reducing that work
would require a separate review of the prefix and CTE execution rules.

### Compact sort keys

The [order contract](grammar.md#10-order-by) uses input position to
break a complete tie. Both typed ORDER BY and ROW_NUMBER temporarily
pack the leading key into the unused bits of the existing position
vector. There is no second key array. Top-K still admits candidates
with the typed comparator. Only the retained positions reach the sorter.
The logical [key charges](cost.md#sort_key--hash_key--per-row-key-work-in-sorts-grouping-and-dedup),
reservation and release points stay the same.

On 64-bit builds, check whether a vector of at least one batch (256
positions) is already in order. Otherwise, for an eligible leading key:

1. Reserve the low bits needed for the largest position in the **source**.
   A sparse partition can reference the last row of a much larger CTE.
   Keep the sign bit clear and allow room for a NULL rank.
2. Find the range of the non-NULL order words. Use sign-adjusted integers,
   Boolean bits, float total order (including zero and NaN normalization)
   or the first eight text bytes in big-endian order, padded with zeros.
   If text extends past that word, its minimum and maximum establish
   how many leading bytes every padded key shares. Slide the window
   past those bytes only as far as needed to include more data. Shift
   the bounds by the same amount and fill their new low bytes with
   zeros and ones respectively. This uses the existing two passes.
   Padding can still tie distinct keys, so compare ties in full.
3. Pack the distance from the minimum for ASC or from the maximum for
   DESC. Discard low bits only if the range exceeds the remaining space.
   Sorting these integers puts equal prefixes in input order.
4. Restore the positions. Within a tied run, compare the remaining keys
   if the leading key is exact. For text or truncated words compare the
   full order, including the leading key.

Small vectors, 32-bit builds, leading fixed decimals, insufficient space
and constant prefixes keep the ordinary typed comparator. Long shared
text prefixes and very wide numeric ranges can leave substantial work
for that comparator after the two passes over the leading column.

#### Measurements

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-19/sortkeys.tsv)
compare `2635f3cb9` with this change on Linux amd64, Go 1.28rc1, CPU 0,
cgo disabled. Each entry below is the median time per complete SQL
execution over 10,000 rows, returning ten. Each run used ten warmups
and 80 iterations. The five ordinary sorts use OFFSET 9990 to isolate
ordering from most output conversion.

| Query | Before | After | Speedup |
|---|---:|---:|---:|
| Repeated nullable integer, descending secondary key | 1,707 µs | 588 µs | 2.90× |
| Unique integer | 1,366 µs | 547 µs | 2.50× |
| Wide bigint | 1,368 µs | 580 µs | 2.36× |
| Double precision | 1,439 µs | 588 µs | 2.45× |
| Text with shared prefixes | 2,036 µs | 1,173 µs | 1.74× |
| ROW_NUMBER, matching final order | 1,751 µs | 639 µs | 2.74× |
| ROW_NUMBER, different final order | 1,839 µs | 717 µs | 2.57× |

All seven improved in every pair. Across 15 cases all 90 comparisons
matched checksums and row counts. Median allocations per execution
rounded to the same count in each case. Executable code grew by 2,656
bytes (0.024%). Small top-ten and mixed top-ten took 1.0% and 1.3%
longer, respectively. Small window partitions took 0.5% longer and the
ordered CTE took 0.7% less time. The largest slowdown among the controls
was 2.3% on COUNT(DISTINCT), which does not use this sorter.

Separate 600-execution CPU profiles put typed position comparisons at
73% of matching-window samples before and 15% after, 86% and 16% on
the integer pair, and 62% and 22% on text. The matching-window profile
attributed 30% to integer sort partitioning after packing. These are
sampled shares of different totals, with only 400 ms of CPU samples
in the new matching-window profile.

### Radix sorting packed keys

On 64-bit builds a stable byte sort can skip the ordinal digits when
positions arrive in source order. Check this before packing because the
top-K heap can return its survivors in arbitrary order. Place NULL just
outside the non-NULL rank range, reserving zero for NULLS FIRST or the
next rank above the maximum for NULLS LAST. Preserve the original
precision of the packed key. The comparison sorter and radix sorter
share packing, tie refinement and [sort accounting](memory.md#64-sort-state).

Use radix for at least 1,024 positions when the rank takes at most 16 bits
and the rank and source ordinal together fit in 32 bits. For example,
60,000 rows with a 16-bit rank fit. A larger source can still qualify
with a shorter rank. Wider keys can use
[bounded scratch](#bounded-scratch-for-wide-radix-keys). Each
window partition uses its own row count and the full source ordinal
width. Already ordered input returns before packing, and a descending
packed vector needs only a reversal.

The low 32 bits of each slot hold the original packed item. Count the
two rank bytes in a single scan using two 256-entry arrays of 32-bit
counters (2 KiB total). The source ordinal has at most 31 bits so the
counters also fit. Scatter by the low rank byte into the upper halves
without disturbing the original input. For a one-byte rank shift the
result down. Otherwise scatter the upper halves back to the low halves
by the second byte, preserving unread upper halves, then clear them.
Each scatter walks its input in order, preserving the ordinal on a tie.
The sorter uses no extra heap buffer or per-row scratch allocation.

#### Scratch tradeoff and measurements

[Six trials](../../bench/go-row-materialization/results/2026-12-19/radix.tsv)
cover all six execution orders of three Go 1.28rc1 builds on Linux
amd64, CPU 0, cgo disabled. The baseline is `be13e242a`. The in-place
build uses the upper halves as described above. An experimental build
used a conventional second vector of `len(positions)` integers and one
256-entry histogram, alternating vectors for each rank byte from least
to most significant and copying back after an odd pass count. It kept
the same size, source order and reversal checks but allowed wide ranks.
Times are medians per complete SQL execution returning ten rows, in µs.
Unless labeled otherwise the input has 10,000 rows.

| Query | Baseline | In place | Second vector | Baseline / in place |
|---|---:|---:|---:|---:|
| Repeated nullable integer, descending secondary key | 585 | 321 | 320 | 1.82× |
| Unique integer | 548 | 264 | 275 | 2.07× |
| Unique integer, 60,000 rows | 3,663 | 1,571 | 1,647 | 2.33× |
| ROW_NUMBER, matching final order | 642 | 373 | 375 | 1.72× |
| ROW_NUMBER, different final order | 715 | 454 | 452 | 1.58× |
| Unique integer, 1,024 rows | 42.8 | 41.9 | 41.1 | 1.02× |
| Reverse order | 222 | 219 | 223 | 1.02× |
| Wide bigint | 582 | 574 | 349 | 1.01× |
| Double precision | 586 | 580 | 417 | 1.01× |
| Text with shared prefixes | 1,171 | 1,168 | 882 | 1.00× |
| Shuffled integers with one distant outlier | 549 | 542 | 343 | 1.01× |

The first six improved in every trial in place. The 512-row, top-ten,
4,000-survivor heap, small partition and ordered window controls moved
by less than 1% each. All 252 comparisons across 21 queries matched
checksums and row counts. Rounded median allocation counts stayed flat
in place and executable code grew by 928 bytes. A separate 600-execution
matching-window profile attributed 30 of 250 ms of CPU samples to radix
passes. The previous build spent 120 of 400 ms in integer partitioning.

The second vector adds eight bytes per position before allocator rounding.
It cost one allocation of about 80 KiB at 10,000 rows and 472 KiB at
60,000. These gains motivated the bounded scratch experiment below.
Forcing wide ranks into 15 bits to make space is sensitive to skew. In one exploratory run
the outlier collapsed most keys into a single prefix, raising the time
from 555 to 1,511 µs as the full comparator sorted that run again.

### Bounded scratch for wide radix keys

Wide packed keys in source order can use stable radix passes from
2,048 positions onward. Keep the full packed rank. Preserve the narrow
radix path, the comparison sort for small or unordered position vectors,
the reverse shortcut, tie refinement and
[logical reservations](memory.md#64-sort-state).

Each active wide sort takes exclusive ownership of a buffer of 16,384
machine integers (128 KiB on the eligible 64-bit builds). An atomic
exchange takes the idle buffer or the sort allocates one if none is
available. The process caches at most one idle buffer across sessions.
A returning sort clears the used portion, which can contain text prefix
bytes. Under contention a returning buffer can replace an idle one.
Concurrent sorts never share mutable storage. This bounds scratch per
active sort and idle retention. Total heap usage still depends on
concurrency and garbage collection.

- When the vector fits, stable byte passes alternate between it and
  scratch, starting at the low bit of the rank. Each uses a 256-entry
  histogram (2 KiB). Skip constant bytes and copy back only after an
  odd number of scatters.
- For a larger vector, count the highest four remaining bits and move
  items in place to the next open slot of their bucket. Process buckets
  sequentially with the same scratch. The split can reorder ties, so
  include the ordinal bits in every subsequent sort. Use integer
  comparison below 1,024 items per bucket. A larger bucket that still
  exceeds capacity splits again. Each split consumes four bits from
  at most 63, and more than 16,384 distinct positions require at least
  15 bits. This bounds even a highly skewed input to 13 split levels.

#### Measurements

[Six trials](../../bench/go-row-materialization/results/2026-12-19/wide-radix.tsv)
covered all six execution orders of the baseline (`e37527109`), bounded
scratch and the previous experimental full vector on Go 1.28rc1, Linux
amd64, CPU 0 with cgo disabled. Times are medians per complete SQL
execution after warmup, in µs. All queries below returned ten rows.
The full vector allocated one integer per position for each sort.

| Query | Rows | Baseline | Bounded | Full vector | Baseline / bounded |
|---|---:|---:|---:|---:|---:|
| Wide bigint | 2,048 | 94 | 78 | 85 | 1.20× |
| Wide bigint | 10,000 | 570 | 335 | 349 | 1.70× |
| Double precision | 10,000 | 579 | 406 | 416 | 1.42× |
| Shared text prefixes | 10,000 | 1,168 | 865 | 882 | 1.35× |
| Seven repeated wide ranks | 10,000 | 595 | 378 | 407 | 1.57× |
| Wide bigint | 16,384 | 918 | 562 | 583 | 1.64× |
| Wide bigint | 16,385 | 928 | 588 | 588 | 1.58× |
| Wide bigint | 60,000 | 3,694 | 2,171 | 1,907 | 1.70× |
| Single distant outlier | 60,000 | 3,683 | 2,634 | 2,079 | 1.40× |
| ROW_NUMBER, three partitions | 60,000 | 6,144 | 4,868 | 4,580 | 1.26× |

Every case in the table improved over baseline in all six trials.
All 360 comparisons across 30 queries matched row counts and checksums.
The largest median slowdowns were 1.4% for the narrow integer pair and
1.1% for the heap retaining 4,000 positions. Executable code grew by
2,336 bytes. A preliminary in-place high-byte partition with comparison
sorting of small buckets saved only 6% on shared text prefixes and 27%
on wide bigints at 10,000 rows.

The warm SQL runs kept rounded median allocation counts unchanged.
The full vector cost about 80 KiB per sort at 10,000 rows and 472 KiB
at 60,000. At 60,000 rows the bounded sorter spent an extra 264 µs
on wide bigints relative to that vector. The three-partition case
reused one buffer across partitions, saving three allocations.

`BenchmarkWideRadixScratch` isolates copying and sorting prepacked
integers. Three runs per size measured one 128 KiB allocation on an
empty cache and zero allocations on reuse at 2,048, 10,000, 16,384,
16,385 and 60,000 positions. At 2,048 positions cold scratch costs
eight times the space of the full vector. The median time there was
33 µs cold and 18 µs warm. Reuse matters most for small sorts near
the cutoff. Cold costs can recur when several sessions sort at once.

## Executor review after wide radix sorting

The [107-query review](../../bench/go-row-materialization/results/2026-12-20/report.md)
supports pausing sorter work. After filtered base joins, measure direct
typed writes from inline pipelines into required materializations and
ordered residual evaluation on typed inputs.

## Filtered base inputs to resident hash joins

A pushed WHERE predicate on either base input of an eligible two-table
hash join can feed the same owned blocks as an unfiltered input. The
[planner](planner.md) (§3.2)
still decides which predicates may move, including the restriction on
the NULL-extended side of a LEFT JOIN. The masked scan applies the bound,
charges reads and evaluates the predicate in record order. Only survivors
enter the spool, at the ordinary logical row size. This keeps the packed
leaf copy shortcut exclusive to unfiltered scans.

Both inputs must stay resident to join by position. If an input spills,
transfer the typed prefix in order before the row that crossed the
budget. A driver that would spill at full width or a hash build that
exceeds its budget uses the ordinary join. Rewind provisional build
charges before retrying. Output can still spill independently. Active
cost ceilings, query memory accounting and EXPLAIN ANALYZE retain the
ordinary scans. There is no change to planning or shared charges.

### Filtered join measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-20/filtered-joins.tsv)
compare the Go executor at `1de0e9ea5` (unchanged since `17b16c0c6`)
with this change on Linux amd64, Go 1.28rc1, CGO disabled, CPU 0.
Medians cover six alternating pairs. Each [join control](benchmarks.md#go-execution-controls)
uses 10,000 rows per input and 2,500 distinct keys.

| Query | Before ms | After ms | Speedup | Allocated MB per query, before → after |
|---|---:|---:|---:|---:|
| Count, first table filtered | 7.77 | 2.54 | 3.06× | 14.41 → 2.36 |
| Count, second table filtered | 7.72 | 2.20 | 3.51× | 15.74 → 1.69 |
| Count, both filtered | 4.84 | 1.83 | 2.65× | 8.88 → 1.22 |
| LEFT JOIN, residual ON | 8.72 | 2.77 | 3.15× | 14.41 → 2.36 |
| First ten ordered pairs | 9.30 | 6.13 | 1.52× | 18.85 → 13.77 |
| Unfiltered count | 3.48 | 3.42 | 1.02× | 3.20 → 3.20 |

Three additional runs varied `control_join_pushed`. Keeping 100 rows
(`few`, `a.v=-49`) gave 1.72× and keeping all rows (`all`, `a.v>=-50`)
gave 3.53×. All seven eligible filtered queries improved in every pair.
Ordered output still materializes matching pairs. With an unused nullable
bytea column added to the other table (`mixed`), the join had to read
back the typed input. Time fell 1.1% and allocation traffic fell 0.43 MB,
though the allocation count rose by 73 out of about 142,000.

The filtered CTE control took 3.1% longer in the short run. Six longer
pairs of 150 iterations each (`long`) measured −1.1% for that query
and −1.6% for the simple CTE join, with stable allocation counts.
All 90 comparisons matched on checksums, fingerprints and row counts.
The benchmark executable's text section shrank by 96 bytes.

The [corpus case](../conformance/suites/joins/filtered_hash_join.test)
covers NULL keys, residual rejection and filtering after NULL extension.
The hash join NoREC scenario compares both filtered joins against wrapped
keys that force nested loops. Go tests compare row execution with typed
execution across spill boundaries, cancellation, residual errors,
EXPLAIN ANALYZE and active limits.

## Writing inline pipelines into materialized relations

An eligible LIMIT pipeline can end at an owned relation. The final
projection uses the same filter and window logic as an intermediate
stage. Its remaining LIMIT bounds the next scan along with the other
windows. Transfer selected slots in result order into dense blocks,
copying text across the producer lifetime. Readers share the immutable
blocks and keep separate selections.

Keep the [pipeline checkpoints](cost.md#limit-across-one-inline-relation)
and [output admissions](memory.md#51-reserve-points). Before committing
a window under a query memory limit, check that all its selected rows
will fit. A potential rejection or expression failure leaves the cursor,
windows and charges at the previous batch boundary. Resume ordered
pulls there to admit each row or report the first error. A cost ceiling
also uses ordered pulls. No intermediate relation is admitted for the
transient producer rows. Materialization still finishes before readers
run and each CTE reference still pays its scan.

### Pipeline write measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-20/pipeline-writes.tsv)
compare `31ea92a81` with this change on Linux amd64, Go 1.28rc1, CGO
disabled, CPU 0. Medians cover six alternating pairs of the
[Go controls](benchmarks.md#go-execution-controls). Both builds executed
the same MATERIALIZED queries.

| Materialized pipeline | Before ms | After ms | Speedup | Allocated MB per query, before → after |
|---|---:|---:|---:|---:|
| Numeric chain, 38,000 rows | 7.47 | 2.63 | 2.84× | 8.35 → 0.99 |
| Text chain, 63,000 rows | 22.73 | 8.72 | 2.61× | 20.33 → 5.11 |
| Numeric, 8,000 rows, one reader | 1.09 | 0.21 | 5.10× | 1.84 → 0.17 |
| Numeric, 8,000 rows, two readers | 1.17 | 0.29 | 4.02× | 1.90 → 0.22 |
| ABS, 8,000 rows, ordered pulls | 1.07 | 0.91 | 1.18× | 1.84 → 1.13 |

Separate instrumented builds counted calls per query, after warmup.
The numeric chain went from 38,000 `typedRelation.appendRow` calls
to zero, 166,230 `batchColumn.value` calls to 64 and 401,573
`rExpr.eval` calls to 325. The text chain went from 63,000 row appends
and 275,127 cell conversions to zero of each. ABS still required all
8,000 row appends. Appending each row as it arrives saves the temporary
slice of result rows even on that path.

The fully inline numeric and text queries took 1.83 and 4.99 ms on the
new build and matched their materialized counterparts on rows and
checksums. Owning the result, copying text and scanning the CTE remain
measurable costs. All 108 before/after comparisons matched on rows,
checksums and fingerprints. The executable text section grew 1,856 bytes.
The five controls that slowed in short runs were within 0.7% of baseline
in six longer pairs (`long`). Monitor the inline floating-point chain,
which took 0.6% longer and was slower in all six longer pairs.

The [window cases](../conformance/suites/subquery/pipeline_chain.test)
and [limit cases](../conformance/suites/subquery/pipeline_chain_limits.test)
exercise shared selections, demand and admission order. PostgreSQL
can evaluate a skipped projection or stop a materialized CTE at the
first pull. The [oracle ledger](../conformance/oracle_overrides.toml)
records the observed differences under the existing jed rules.

## Ordered residual predicates on typed inputs

Keep an eligible resident relation in typed blocks when its WHERE
expression cannot bind to the bitmap evaluator. The reader evaluates
the complete planned predicate once per active position in producer
order. Use the ordinary filter evaluator, including its top-level
AND rule for NULL, short-circuiting, costs and first-error behavior
([cost](cost.md) §3). Gather only the referenced columns into one
reusable row. A rejected position clears a bit in the reader's own
selection. Aggregation, grouping, DISTINCT, ordering and projection
can consume the remaining positions without repacking rows.

Keep the original evaluation boundary. Finish a materialized producer
before its reader filters, apply scan-pushed conditions at the input,
and evaluate a post-join filter after ON and NULL extension. Release
rejected eager rows as the predicate runs under query memory accounting
([memory](memory.md) §5). Preserve the separate spool admissions when
spill or a query budget requires them. Host batch prefetch and inline
chains that interleave successive stages keep their existing drives.

A native expression that fails speculatively also replays through
this evaluator, with polling already completed for the block. The
[cancellation and selection tests](../../impl/go/typed_filter_test.go)
check sparse positions across block boundaries, including the partial
tail. They also compare costs, error prefixes and memory peaks against
the ordinary executor. The [corpus](../conformance/suites/subquery/typed_residual.test)
pins short-circuiting, overflow, shared selections and projection after
sorting. The NoREC relation compares ABS against two range predicates
on products whose magnitudes are bounded.

### Residual filter measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-20/residual-filters.tsv)
compare `619f8d240` with the new reader on Linux amd64, Go 1.28rc1,
cgo disabled, pinned to CPU 0. The table gives medians for six pairs
in alternating order on the 10,000-row fixtures. All six residual
queries ran faster in every pair. The last row uses the existing
native predicate on the same bounded data as ABS.

| Query | Before µs | After µs | Speedup | Allocated B/op before → after |
| --- | ---: | ---: | ---: | ---: |
| ABS then SUM | 1,847 | 529 | 3.49× | 3,641,999 → 165,973 |
| Guarded division | 2,018 | 861 | 2.34× | 3,401,082 → 187,200 |
| Ordered top ten | 1,055 | 569 | 1.85× | 1,769,519 → 171,591 |
| Two CTE readers | 2,955 | 850 | 3.48× | 6,162,537 → 208,600 |
| Text length then grouping | 2,324 | 1,156 | 2.01× | 3,444,478 → 801,973 |
| Positive decimal SUM | 1,424 | 718 | 1.98× | 2,462,303 → 571,949 |
| Native comparison | 308 | 300 | 1.03× | 163,558 → 163,559 |

Separate instrumented runs found zero full block-row expansions in
all six residual cases. ABS previously expanded 10,000 rows. It now
converts only the 10,000 referenced cells and pushes two rows to a
spool, down from 19,903. Two readers reduced spool pushes from
30,004 to four. Decimal comparison still converts 10,000 cells.
The native comparison converts none and remains faster than ABS.

Longer repeats measured a 3.45× speedup for ABS. The unfiltered
mixed top ten and native comparison changed direction, from 3.2%
and 2.6% faster to 1.2% and 1.1% slower. The filtered join was
0.9% slower in the first set and 0.5% slower in the longer set.
Tiny primary-key lookup took 1.5% longer and then 1.0% longer in
the 500,000-iteration repeats, slower in all six longer pairs.
Both join and lookup retained their allocation counts. The Go
benchmark binary's `.text` grew by 3,456 bytes.

The separate `poll` series compares two builds of the new reader
to isolate skipping the polling loop when cancellation is disabled.
That change reduced native comparison time by 5.5% and increased
ABS time by 1.0%. Row counts, checksums and fingerprints matched
within all 162 pairs across the four series.

## UNION ALL as a typed relation

For a derived table, CTE or expression subquery, check the entire
UNION ALL tree before starting either operand. Each leaf must support
owned batches. Allow identical resolved column types with compatible
decimal slots and lossless integer widening. Keep other conversions,
sorts requiring collation decorations and other set operations on
the ordinary path.

Append leaves in plan order. Each SELECT has its own meter and finishes
before the next begins, even if the parent needs only a prefix. The
combine transfers the admitted rows without another row or key charge
([cost](cost.md) §3, [memory](memory.md) §5.2). Keep blocks dense
across arm boundaries so position division and remainder still locate
every row. Preserve duplicate rows, NULL bits and text ownership.
For a direct projection of every position in source order, share
immutable full columns when their slots match. Keep a private tail
for subsequent appends. Scans that can rewind start at offset zero
in their own arm. Pull emitters can write into the combined output.

The blocking reader checks the combined input against the usual
spool budget. If it does not fit, replay into the ordinary bounded
spool in source order. For an ordinary materialized row list, reuse
its private row headers up to the first spill. Avoid retaining a
backing array with discarded rows beyond the visible slice. When a
row spool already contains the complete WHERE result, it can pass
directly to the next operator. Keep separate
admissions when query memory is metered and preserve cancellation
checkpoints ([spill](spill.md) §7).

The [corpus cases](../conformance/suites/subquery/typed_union.test)
cover overlapping and empty arms, mixed integer widths, independent
readers, ordering and a failing second arm. The NoREC relation counts
the contributions of two overlapping arms using FILTER and CASE on
the original input. [Go tests](../../impl/go/typed_union_test.go)
compare the ordinary executor at the memory boundary, including
a spill one byte below the combined input size. Separate sums are
a timing control only. Regrouping additions in general could change
overflow or floating-point results.

### UNION ALL measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-20/union-all.tsv)
compare `006b828a8` with this change on Linux amd64, Go 1.28rc1,
cgo disabled, pinned to CPU 0. The table gives medians of six pairs
in alternating order on [10,000-row fixtures](benchmarks.md#go-execution-controls).
All eight UNION ALL queries ran faster in every pair. Allocated
bytes measure allocation volume over a query, independent of peak
residency or the logical memory account.

| Query | Before µs | After µs | Speedup | Allocated B/op before → after |
| --- | ---: | ---: | ---: | ---: |
| Two reads of one materialized CTE | 2,896 | 338 | 8.58× | 6,828,415 → 240,929 |
| Two bare scans | 3,606 | 126 | 28.60× | 9,620,315 → 183,221 |
| Aligned first scan | 3,459 | 115 | 30.14× | 9,627,637 → 142,957 |
| Three filtered arms then GROUP BY | 3,889 | 859 | 4.53× | 7,788,002 → 568,886 |
| Shared nullable text | 9,158 | 1,064 | 8.61× | 19,870,679 → 941,235 |
| Integer and bigint | 3,742 | 503 | 7.43× | 8,903,698 → 372,431 |
| Fixed decimal SUM | 4,545 | 512 | 8.87× | 10,307,310 → 556,484 |
| Set-level LIMIT covering both reads | 2,924 | 1,834 | 1.59× | 6,828,426 → 2,269,316 |

Separate instrumented builds counted 40,002 row spool pushes in
the shared CTE query before and two after. The aggregate no longer
pushes each combined input into a spool and then through an empty
WHERE pass. Typed cell conversions fell from 20,000 to zero. Adding
the set-level LIMIT isolated row spool reuse. It also left two pushes,
but still converted all 20,000 cells. Nullable text went from 108,006
pushes to six. The benchmark binary's `.text` grew by 5,536 bytes.

At 400 executions per run the shared CTE query took 2,940 → 339 µs
(8.68×). Two scalar sums took 302 → 306 µs, leaving a gap of 33 µs.
The native comparison control went from 1.4% faster in the shorter
series to 2.8% slower in the longer series (slower in five of six
pairs). COUNT(DISTINCT) took 0.3% longer and mixed ordering 0.1%
less time in the longer runs. All 132 pairs matched checksums,
row counts and fingerprints.

### Set-level ORDER BY, LIMIT and OFFSET

Finish both operands before applying the set node's own clauses,
even for LIMIT 0. A nested node with these clauses needs a private
input so its positions cannot include an earlier sibling's rows.
Clamp OFFSET to the combined length, then LIMIT to the remaining
length, before narrowing either count to a machine index.

Use the same stable position order as a typed SELECT. The combined
ordinal resolves ties, including ties across arms. Charge every key
in combined row order on a meter seeded with both operand costs,
including keys outside the returned window ([cost](cost.md) §3).
Use a bounded heap for a prefix through the last requested position
when it covers at most half the input. For larger prefixes, sort all
positions to keep the packed radix path available. This uses less than
twice the position storage of the heap. An empty result needs no
positions, even with an offset beyond the end.

Release dropped rows at the set node, after ordering and before the
next sibling starts ([memory](memory.md) §5.3). Transfer surviving
charges with their payloads. A typed consumer receives dense blocks
in result order. A row consumer reads only the returned positions.

The [corpus](../conformance/suites/subquery/typed_union.test) covers
a window crossing arms, independent nested windows, a materialized
text order and oversize offsets. The NoREC relation checks an ordered
suffix of the first arm and prefix of the second against a CASE
predicate on source ids. [Go tests](../../impl/go/typed_union_test.go)
compare the ordinary executor's result order, cost ceilings on repeated
text keys, first errors, peak query bytes and downstream spill boundary.

### Set-level ordering measurements

[Paired observations](../../bench/go-row-materialization/results/2026-12-20/union-window.tsv)
compare `1253b0b60` with the new implementation on Linux amd64,
Go 1.28rc1, cgo disabled, pinned to CPU 0. These are medians over
six alternating pairs on [10,000-row fixtures](benchmarks.md#go-execution-controls).
Each set operation combines 20,000 rows. All ten cases improved in
every pair. Allocated bytes are per execution and exclude setup.

| Query | Before µs | After µs | Speedup | Allocated B/op before → after |
| --- | ---: | ---: | ---: | ---: |
| LIMIT covering both CTE reads | 1,844 | 331 | 5.57× | 2,269,316 → 241,008 |
| OFFSET 10,013 then COUNT | 1,945 | 175 | 11.13× | 5,141,964 → 231,704 |
| 100 rows across the arm boundary | 1,019 | 321 | 3.18× | 1,789,289 → 235,696 |
| Full integer order then SUM | 6,050 | 481 | 12.57× | 5,061,307 → 451,353 |
| Ordered ten after three then SUM | 7,188 | 521 | 13.81× | 5,964,829 → 341,164 |
| Ordered ten after 15,000 then SUM | 6,931 | 760 | 9.12× | 5,964,829 → 504,897 |
| Ten ordered rows to cursor | 7,153 | 519 | 13.78× | 5,969,348 → 341,915 |
| Complete ordered cursor | 7,639 | 1,911 | 4.00× | 6,094,230 → 2,393,028 |
| Nullable text order into shared CTE | 5,345 | 1,288 | 4.15× | 6,398,360 → 1,183,568 |
| Fixed decimal order then SUM | 5,266 | 486 | 10.85× | 5,265,216 → 558,798 |

Separate instrumented runs found zero typed cell conversions for
the full LIMIT, down from 20,000. Emitting ten two-column rows
converted 20 cells. Emitting all 20,000 rows still converted all
40,000 cells and allocation count rose from 50,070 to 50,389,
even as allocated bytes fell. The benchmark binary's `.text`
grew by 5,216 bytes.

The `heap` series compares two versions of the typed implementation.
For the same ten-row request at offsets 10,000, 15,000 and 19,000,
sorting all positions took 756, 751 and 761 µs, versus 2,947, 2,600
and 1,932 µs for a heap through the end of the window. Allocations
increased by about 82, 41 and 8 kB respectively. These results
support the halfway cutoff for the tested order. It bounds the
space tradeoff without assuming a universal timing crossover.

The `long` series measured 5.36× for the full LIMIT, 13.15× for
the ordered ten before SUM and 3.91× for the full cursor. Unsliced
shared CTE reads were 2.4% faster in the shorter runs and 3.6%
slower in the longer runs (slower in five of six). Unsliced bare
scans took 0.9% longer in the repeats. Allocation counts for both
controls were unchanged. Checksums, row counts and fingerprints
matched in all 174 pairs across the three series.

## Executor review after fixed-decimal joins

The [follow-up measurements](../../bench/go-row-materialization/results/2026-12-20/postjoin/report.md)
revisit the post-radix workload and isolate repeated point lookups, join
output and group finalization. Experimental changes run only in archived
copies of the Go core.

## Computed projections on point intervals

In the buffered streaming scan, a complete primary-key point uses the
ordinary row visitor without binding a selection or projection batch.
Equal encoded endpoints with both ends inclusive prove there can be
at most one row, even for a bound rebuilt for every outer row of a
correlated subquery. Check each physical interval separately. Composite
prefixes, merged ranges and scans with only a small LIMIT remain
eligible for batches.

This check is local to table intervals in the buffered scan. Direct
cursors and earlier masked column reads keep their existing paths.
The interval still pays its up-front page, decompression and index charges.
For ordinary projections the visitor applies the residual and OFFSET
before evaluation. DISTINCT keeps its own projection and deduplication
order. Cost checkpoints and result admission stay unchanged.

### Correlated lookup results

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-20/correlated-points.tsv)
compare d1ccf7fca with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. The table shows medians of process means in the
`paired` series, each query returning 2,000 scalar subquery results.

| Computed projection | Before ms | After ms | Allocated MB per query |
|---|---:|---:|---:|
| All keys present | 3.83 | 2.34 | 9.34 → 1.87 |
| All keys absent | 3.16 | 1.63 | 8.80 → 1.33 |
| Present with a residual filter | 4.48 | 2.86 | 9.91 → 2.18 |

All three improved in every pair. The miss control supplies absent
keys from a second table so the equality still binds a point. This
change leaves expression eligibility for index bounds unchanged.

The `binder` experiment passed the interval into the shared binder
and skipped only computed projections. It gave similar lookup gains,
but the derived-table control took 2.3% longer in all six pairs. The
local interval check avoids changing the direct cursor and shared
binder. The benchmark binary's code section grew by 128 bytes.

In the final `long` repeats the derived-table control was 0.9% slower
and the 16-row range was 1.2% slower. Bare correlated projections,
direct arithmetic, tiny point hits and sparse probes were within 0.2%
of baseline. All six controls retained their allocation counts. All
168 comparisons across the three series matched checksums, row counts,
iteration counts and fingerprints.

## Ordering resident hash join matches

A typed two-input hash join feeding a plain ORDER BY on direct columns
can retain pairs of input positions in probe and bucket order. Keep
the two immutable sources alive through emission, record positions in
logical FROM order and use an absent right position for a NULL-extended
LEFT join row. Finish the ON recheck before the separate WHERE pass.
Preserve [spill admission](spill.md#7-blocking-hash-operators-ordered-partition-replay)
by budgeting each joined row at full logical width including the sort
keys. If this conservative check fails, expand the retained prefix in
order and resume the ordinary spool before dropping any candidate.

Charge all surviving keys before projection, even for LIMIT 0. Compare
typed cells with the specified NULL placement and direction, then break
ties by match ordinal. The [top-k heap](spill.md#41-bounded-top-k-before-spill)
retains at most OFFSET + LIMIT ordinals when the planner supplies K.
Otherwise sort all ordinals. Only the requested window reaches the
existing lazy projection drive. A direct projection reads the requested
cells straight into the output row. A computed projection gets the
joined row for that pull. As with [point lookups](cost.md),
jed skips projections outside the window. PostgreSQL raises 22012 on
the [skipped self-match](../conformance/suites/joins/ordered_hash_join.test).

The heap is bounded by K, but the join retains one pair per match up
to the logical spill boundary. Keeping the pairs lets the row spool
replay in join order if a late match crosses the budget. A WHERE that
would discard many rows can make this check conservative. The existing
resident join restrictions apply, including the exclusions for active
cost limits, query memory accounting and EXPLAIN ANALYZE. Expressions
in ORDER BY, collation decoration, windows, grouping and DISTINCT keep
their own phases.

### Ordered join measurements

[Paired measurements](../../bench/go-row-materialization/results/2026-12-20/ordered-joins.tsv)
compare f1a7469ff and this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians of six alternating pairs of prepared queries
over 10,000 rows per side include projection and output checksumming.

| Query | Before ms | After ms | Speedup | Allocated MB, before → after |
|---|---:|---:|---:|---:|
| Ten of 40,000 matches | 10.43 | 3.88 | 2.69× | 21.99 → 5.65 |
| Ten after a pushed filter | 5.53 | 2.87 | 1.93× | 11.49 → 3.46 |
| Ten after a residual WHERE | 16.70 | 5.32 | 3.14× | 24.55 → 5.65 |
| LEFT JOIN with NULLs first | 7.84 | 3.82 | 2.05× | 10.15 → 3.45 |
| Materialized CTE, text key | 20.11 | 6.13 | 3.28× | 26.27 → 8.57 |
| Reverse order, OFFSET 30,000 | 18.56 | 12.37 | 1.50× | 21.99 → 5.89 |
| All 40,000 ordered pairs | 18.09 | 13.28 | 1.36× | 24.86 → 8.85 |

[Separate instrumented builds](../../bench/go-row-materialization/results/2026-12-20/ordered-join-traces.tsv)
counted function entries per execution. For the first query, calls to
the join row reader fell from 50,000 to zero, spool pushes from 120,000
to zero and typed cell conversions from 110,000 to 20. OFFSET 30,000
also converted 20 cells. The residual WHERE still needed two cells
per candidate. Its mixed projection reconstructed ten winning rows
from the two inputs. These counters overlap and omit internal slot
copies. Both trace runs matched the timing runs.

Full output allocated 167,130 times per query, down from 177,518.
The LEFT JOIN used fewer bytes but more allocations (35,606 → 47,947).
The longer series measured 10.11 → 3.87 ms for the top ten. The six
other controls took 0.1–2.0% longer, with the largest increase on a
materialized text sort. Their allocation counts stayed flat. All 126
paired comparisons matched checksums, row totals, iteration counts
and fingerprints. The benchmark executable's code grew by 6,880 bytes.

## Resident group results

A completed, resident single grouping set can publish its synthetic
slots (keys followed by aggregate results, including hidden ORDER BY
aggregates) in owned blocks. Preserve first-appearance order and finish
every group before selecting any output, even with LIMIT 0. Dense
integer statistics with no earlier accumulator prefix can supply the
final slots directly. Other groups merge their prefixes and run the
ordinary finalizers in spec order. Small tables and unsupported layouts
keep the ordinary finalization path.

A bare reference to a synthetic slot can reuse that slot in the
position sorter. Count every logical copy, including expression
aliases and repeated sort keys, when checking the full sort against
work_mem. If that phase could spill, pass the complete results in
original order to the ordinary spools. Active query memory accounts
retain the original admission and release schedule. The planner,
EXPLAIN and the logical full-sort contract stay unchanged.

Charge keys over all surviving groups. For a small output window, select the
prefix ending at OFFSET + LIMIT by stable group ordinal. Wider windows
use the full position sort. Only the window reaches projection.

The current threshold is 128 groups (half a block). Direct or computed keys and
supported results can use the same finalizer over packed scans,
inline pipelines and owned inputs. This includes COUNT, integer SUM
returning i64, floating SUM and AVG, supported extrema and [exact numeric aggregates](#exact-numeric-group-results).
Non-C ordering, profiling and replayed pipeline inputs keep their
existing paths. The prefix heap bounds the **positions**, while the
complete typed result still occupies space proportional to the group
count. When the prefix exceeds half the groups, the full position
sort can use the same packed and radix paths as UNION ALL.

### Group result measurements

[Prepared-query measurements](../../bench/go-row-materialization/results/2026-12-20/ordered-groups.tsv)
compare 58815a435 and this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Each row shows medians of six alternating pairs
including output checksumming. The main workload folds 100,000 rows
into 16,384 sparse groups with two counts, SUM, MIN and MAX.

| Query | Before ms | After ms | Speedup | Allocated MB, before → after |
|---|---:|---:|---:|---:|
| First ten by key | 7.99 | 2.99 | 2.67× | 18.38 → 10.12 |
| First ten by SUM descending, then key | 14.83 | 2.83 | 5.23× | 24.68 → 10.26 |
| Ten by descending key after OFFSET 12,000 | 10.19 | 2.95 | 3.46× | 18.38 → 10.25 |
| First ten from an inline projection | 8.20 | 3.30 | 2.49× | 18.72 → 10.45 |
| First ten from a materialized CTE | 8.14 | 3.67 | 2.22× | 19.74 → 11.48 |
| All groups ordered by key | 10.46 | 5.72 | 1.83× | 22.56 → 14.43 |
| All groups without ordering | 8.83 | 5.41 | 1.63× | 18.89 → 14.29 |
| All 4,096 dense groups ordered by key | 2.36 | 1.45 | 1.63× | 5.11 → 3.17 |

[Separate instrumented runs](../../bench/go-row-materialization/results/2026-12-20/ordered-group-traces.tsv)
matched the timing runs' row totals and checksums. For the first query,
16,384 synthetic row constructions and 49,152 spool pushes went away.
The fold wrote all 16,384 groups directly and the output reader converted
60 cells. Allocations fell from 32,974 to 653 per query. Full output
still converts 98,304 cells. Inline and materialized inputs each have
16,384 additional key conversions before finalization. The probes count
function entries and omit internal copies.

All 114 paired comparisons matched checksums, row totals, iterations
and fingerprints. A longer series reproduced the 2.67× speedup for
the first ten. The four-group control took 1.4% longer and the
64-group control took 1.1% less time, both with unchanged allocation
counts. The computed order control (`SUM(v) + 0`) took 1.1% longer
and allocated 640 extra bytes before declining. The benchmark binary's
code section grew by 11,808 bytes.

### HAVING and computed group ordering

After finalization, HAVING uses the existing typed filter and its
three-valued selection bitmap. A predicate outside the native program
reads only its referenced slots in first-appearance order. Complete
this pass before evaluating any ORDER BY expression. Without a sort,
apply OFFSET and LIMIT to set bits in that same order.

A sort borrows direct group and aggregate slots. Computed keys occupy
temporary typed columns at the original group positions. Evaluate
only survivors, including those beyond LIMIT, and charge key payloads
after all expressions succeed. The first failing native block runs
again in group and expression order, without committing speculative
charges. Keys requiring the ordinary evaluator use that same ordered
walk from the start. Only final projection sees the output window.

For spill admission, conservatively budget the complete decorated
sort before HAVING. This can miss a resident sort when HAVING is
selective. It preserves the exact spill points and avoids replaying
a predicate or a volatile call after a late budget failure. Include
the fixed slots for computed text keys in this initial check, then
[measure their payloads during evaluation](#computed-text-ordering-after-grouping).

The planner keeps the resolved scalar type of each computed group
sort key. This supplies the result layout even when every value is
NULL. The native program writes numeric and Boolean keys directly.
If a key needs scalar evaluation, evaluate the computed list in key
order using one scratch row per reader. Direct slots still need no
copy. A direct text key, including a text extremum, has a known payload
after finalization and can also use the bounded path.

#### Measurements for HAVING and computed keys

[Paired measurements](../../bench/go-row-materialization/results/2026-12-20/group-expressions.tsv)
compare 0b8403893 and this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. These are medians of six alternating pairs of
prepared queries, including output checksums. The input has 100,000
rows and 16,384 sparse groups. Top-ten queries return six columns.

| Query | Before ms | After ms | Speedup | Allocated MB, before → after |
|---|---:|---:|---:|---:|
| Top ten by SUM + 0 | 15.35 | 3.03 | 5.07× | 24.68 → 10.51 |
| HAVING alone, 1,696 groups returned | 7.22 | 3.08 | 2.35× | 15.77 → 10.69 |
| Positive SUM, top ten by key | 7.38 | 2.79 | 2.65× | 18.03 → 10.27 |
| Positive SUM, top ten by SUM + COUNT | 12.28 | 3.00 | 4.09× | 22.73 → 10.83 |
| HAVING with CASE key and OFFSET | 8.58 | 2.99 | 2.87× | 17.59 → 10.72 |
| ABS in HAVING and ORDER BY | 10.14 | 3.39 | 2.99× | 20.91 → 10.67 |
| All groups ordered by SUM + COUNT | 17.61 | 6.60 | 2.67× | 30.42 → 14.98 |
| Materialized CTE, positive SUM, top ten by SUM + COUNT | 11.80 | 3.53 | 3.35× | 24.10 → 12.20 |

[Instrumented builds](../../bench/go-row-materialization/results/2026-12-20/group-expression-traces.tsv)
matched the timed results. With a positive SUM and ordering by SUM +
COUNT, the executor wrote all 16,384 groups into typed columns.
It eliminated 40,765 row spool pushes, converted 60 output cells and
reduced allocations from 32,877 to 1,014. For ABS, the ordinary
evaluator loaded one cell per group for HAVING and one for each of
the 6,921 surviving groups for ordering. The counters overlap and
exclude internal slot copies.

All 114 paired comparisons agreed on checksums, row totals, iteration
counts and fingerprints. The short direct-key top-ten control took
6.5% longer and full ordered output took 2.4% longer. In longer runs
those queries took 0.7% and 0.1% less time respectively, with unchanged
allocation counts. The longer combined filter and ranking run measured
11.94 → 3.05 ms (3.91×). The benchmark executable's code section grew
by 8,736 bytes.

### Computed grouping keys

[Expression grouping](aggregates.md) (§15) appends
each distinct expression to the input schema. Resolve each master key
against that schema, preserving the order of the master list even when
stored and computed columns alternate. Read stored layouts from the
input and computed layouts from the planner's expression types. Write
each group's existing representative into the corresponding result
slot. Ordinal and alias references reuse that slot.
Aggregate operands still read input rows. Finalization never evaluates
the key again, including when HAVING or ORDER BY refers to it.

For sealed typed inputs the native fold can also bind
expression keys. Before combining key evaluation and accumulation,
check the decorated input spool against work_mem using the selected
rows, one additional slot per expression and any [computed text payloads](#computed-text-grouping-keys). Keep the separate pass
when it could spill or cancellation could observe its checkpoints.
On a speculative expression failure, restore the meter and replay the
ordinary decoration and grouping passes over the sealed input. The
packed scan and inline pipeline retain their own admission rules.

### Computed grouping measurements

[Prepared-query measurements](../../bench/go-row-materialization/results/2026-12-20/computed-groups.tsv)
compare 7577a569e with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Medians cover six alternating pairs with result
checksumming. Each query groups 100,000 rows into 16,384 buckets,
computing two counts, SUM, MIN and MAX. The integer expression divides
a sparse key by 65,537. Ranked queries keep positive sums and order
by SUM + COUNT, then bucket, returning ten groups.

| Query | Before ms | After ms | Speedup | Allocated MB, before → after |
|---|---:|---:|---:|---:|
| First ten integer buckets | 13.39 | 7.60 | 1.76× | 24.38 → 11.92 |
| Ranked integer buckets | 16.45 | 7.77 | 2.12× | 25.05 → 12.63 |
| All buckets in key order | 16.28 | 10.18 | 1.60× | 28.31 → 15.98 |
| Computed and stored keys together | 15.08 | 8.19 | 1.84× | 27.13 → 12.66 |
| First ten keys cast to text | 44.56 | 40.87 | 1.09× | 82.64 → 70.79 |
| Ranked buckets over an inline projection | 11.36 | 3.82 | 2.97× | 23.63 → 11.19 |
| Ranked buckets over a materialized CTE | 54.32 | 4.28 | 12.70× | 66.79 → 12.24 |

[Instrumented runs](../../bench/go-row-materialization/results/2026-12-20/computed-group-traces.tsv)
matched the timed results. The CTE measurement includes both reading
the typed input directly and finalizing the groups. It eliminated
157,149 row spool pushes per query. Conversions from batch columns
fell from 200,000 to 16,444, one per new group and 60 for the output.
The base scan with integer ranking eliminated 40,765 spool pushes
and wrote all 16,384 groups directly from dense state.

Casting the key to text still evaluates the cast on the input rows.
It saved 49,152 spool pushes but took longer than the baseline in
one of six pairs. All 84 pairs matched on checksums, row totals,
fingerprints and iteration counts. The seven controls retained their
allocation counts, with median times ranging from 5.7% faster to
0.9% slower. The benchmark executable's code section grew by 1,824
bytes.

### Typed grouping expressions on packed leaves

Use the same typed key expressions and ordinal lookup for a packed
base scan and a pipeline. Bind the master key list once, including
stored keys interleaved with expressions. Load each referenced key
input once per window of up to 256 rows. Evaluate on the WHERE bitmap,
including branch-local masks and charges. The key program has its own
scratch slots, separate from aggregate operands.

A single numeric or Boolean result uses the direct index and its hash
promotion. Tuples use the typed tuple encoding. In both cases seed any
groups already created by the record reader with the same full-width
words as the typed batch. Normalize floating-point equality for lookup
and retain the first representative for output. Materialize key values
only for new groups.

Keep new ordinals provisional through the existing cost and group
memory checks. A failed probe leaves the window available for record
execution, including ordered spill handover. The enclosing attempt
retains the error and cost rules in [memory.md](memory.md) §5.4.
Unsupported programs retain the packed expression evaluator, including
its text dictionary cache, or continue through the record reader.

### Packed grouping measurements

[Prepared queries](../../bench/go-row-materialization/results/2026-12-20/packed-group-keys.tsv)
compare 6a833d014 with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Each row is the median of six alternating pairs
including output checksumming. The scans read 100,000 rows and fold
two counts, SUM, MIN and MAX. The harness checksums integer and text
values, so the float and Boolean queries cast their projected keys to
text after grouping and ordering by the native expression.

| Grouping query | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Remainder, 13 groups | 3.19 | 0.67 | 4.79× | 247 → 220 |
| Boolean comparison, two groups | 3.13 | 0.70 | 4.49× | 106 → 107 |
| Integer division, first ten buckets | 7.65 | 3.31 | 2.31× | 33,566 → 668 |
| Integer division, HAVING and ranking | 7.84 | 3.46 | 2.27× | 33,927 → 1,029 |
| Integer division, all buckets ordered | 10.31 | 6.06 | 1.70× | 115,310 → 82,412 |
| Filter then add one | 5.73 | 2.84 | 2.02× | 33,573 → 705 |
| CASE with a NULL arm, HAVING and ranking | 9.47 | 3.72 | 2.54× | 33,947 → 1,097 |
| Float product, first ten buckets | 7.56 | 3.50 | 2.16× | 33,713 → 898 |
| Stored and computed integer pair | 8.42 | 6.95 | 1.21× | 33,645 → 33,655 |
| Two integer expressions | 9.10 | 7.38 | 1.23× | 33,645 → 33,658 |

[Instrumented runs](../../bench/go-row-materialization/results/2026-12-20/packed-group-key-traces.tsv)
matched the timed queries. The ranked scan eliminated 100,000
row-expression evaluations and 100,000 tuple encodings. It read
16,384 new key representatives and 60 output cells from typed
columns. The filtered scan probed exactly 49,901 survivors. Both
two-column cases still encoded 100,000 tuples, with a small increase
in scratch allocations. Casting an integer to text as a grouping
expression stayed on the record path at 42.14 → 42.15 ms.

All 144 paired comparisons agreed on checksums, row counts, iteration
counts and fingerprints. In the longer series the ranked scan took
7.70 → 3.58 ms and the related inline query with an extra projection
took 3.92 → 3.87 ms. The materialized CTE took 4.9% longer in the
short run and 1.6% less time in the longer run. Direct-key ranking
moved from 8.1% faster to 3.3% slower, with unchanged allocation
counts. The benchmark executable's code section grew by 1,344 bytes.

### Fixed-width composite grouping keys

For packed scans and typed batches, bind a native tuple index when
two or three components fit in three normalized words. Each integer,
Boolean or float uses one word. A fixed decimal in a typed batch can
use two coefficient words at the column's scale. Keep the byte index
for text, wider tuples and scalar expression evaluation.

Two non-NULL components of at most 32 bits each fit in one lookup
word. Other non-NULL integer and float pairs use two words. A triple
with two narrow components packs them into one word and retains the
third in the other. Keep both words of a normalized float pair even
when the original columns are single precision. For all remaining
entries compare the full words and the NULL mask.
Ignore the payload of every missing component. The key layout is
constant for the lifetime of the index, including any groups seeded
from the record reader. Floating-point keys retain their existing
zero and NaN normalization.

Visit selected positions in order. Record the first position of each
new key, then copy its original components into one allocation shared
by the window's new groups. Preserve the same logical entry and
payload charges, including decimal hash work for every survivor.
These private lookup words never reach results, storage or spill.

### Composite grouping measurements

[Prepared-query measurements](../../bench/go-row-materialization/results/2026-12-20/composite-group-keys.tsv)
compare 08634f690 with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Times include checksumming and show medians of six
alternating pairs. The ranking queries group 100,000 rows into 16,384
groups and return ten, with COUNT, SUM, MIN and MAX. The inline case
also adds one to the measure. The low-cardinality pair returns all 20
groups. The decimal test groups 10,000 materialized rows.

| Query | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Packed integer pair | 7.19 | 4.24 | 1.70× | 33,631 → 941 |
| Inline projection | 7.43 | 4.38 | 1.70× | 33,797 → 1,094 |
| Materialized CTE | 7.48 | 4.66 | 1.60× | 35,495 → 2,789 |
| Nullable integer pair | 7.01 | 4.17 | 1.68× | 33,631 → 956 |
| Two computed integers, ordered by key | 7.47 | 4.71 | 1.59× | 33,658 → 972 |
| Bigint pair | 7.32 | 5.88 | 1.25× | 33,636 → 975 |
| Double precision and integer, native tie breaker | 7.58 | 5.90 | 1.29× | 33,667 → 991 |
| Three integers | 7.90 | 6.23 | 1.27× | 33,683 → 996 |
| Low-cardinality smallint and integer | 2.36 | 1.01 | 2.33× | 306 → 265 |
| Fixed decimal and integer | 0.78 | 0.72 | 1.08× | 5,904 → 3,261 |

[Instrumented runs](../../bench/go-row-materialization/results/2026-12-20/composite-group-key-traces.tsv)
matched the timed output. The packed, inline and materialized integer
pairs each eliminated 100,000 byte tuple encodings. The nullable
case took the one-word path 98,457 times. Bigint pairs and integer
triples used two words throughout. Allocated bytes per query fell
from 12.65 to 11.81 MB for the packed integer pair and 12.79 to
12.48 MB for bigints. The retained decimal pair used the larger
key with its high coefficient word. Allocation volume rose from
1.13 to 1.18 MB even though allocation count fell.

When the projected float cast to text also provided the sort key,
the bounded sorter still pushed 49,152 rows into spools and total
time barely changed (20.11 → 20.07 ms). Giving the cast a separate
alias lets ORDER BY refer to the numeric column in the native tie
breaker case above. These queries have different sort semantics.

All 108 paired comparisons matched on checksums, row totals,
fingerprints and iteration counts. Text, mixed text and single-key
controls ranged from 1.3% faster to 0.3% slower. The benchmark
executable's code section grew by 5,376 bytes.

### Computed text ordering after grouping

For a resident group result, bounded ordering can keep computed text
in typed columns while the complete sort fits. First reserve room in
the estimate for all known slots and payloads, including direct
aliases. Visit HAVING survivors in group order, evaluate the keys in
SQL order and count each computed text result twice, once for the
appended value and once for its sorter copy. NULL and empty text
both contribute zero payload bytes. Each occurrence has its own slot.

If a row exhausts the remaining space exactly, it still fits. On the
first excess, reconstruct the decorated prefix including that row,
inserting direct references in their original expression slots.
Continue decorating the remaining survivors once, then use the
ordinary bounded sorter and output spool. The prefix before the
crossing necessarily fits the decoration spool, so no earlier spill
or evaluation can be missed. Sort-key charges follow all expressions
on both paths, even for a zero limit. Collations and active query
memory accounts retain ordinary execution.

Store short computed text values together in block-local byte buffers.
For a plain integer or float slot cast to text, use base-ten integer
formatting or the existing PostgreSQL float renderer. Preserve the
cast charge even when its input is NULL. Casts with a length modifier
and arbitrary expressions keep the ordinary evaluator.

#### Measurements for computed text ordering

[Prepared-query results](../../bench/go-row-materialization/results/2026-12-20/group-text-order.tsv)
compare 15e6d0d9a with this change on Linux amd64, CPU 0,
Go 1.28rc1 with cgo disabled. Each query groups 100,000 rows
into 16,384 groups. Times include checksumming and show medians
of six alternating pairs with 4 warmups and 24 timed executions
per side. The full sort returns all groups. The other queries
return ten.

| Query | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Float cast as a text tie breaker | 20.08 | 7.87 | 2.55× | 110,943 → 46,120 |
| SUM cast to text | 15.68 | 3.34 | 4.70× | 82,102 → 852 |
| SUM cast to text, full sort | 18.65 | 6.91 | 2.70× | 163,945 → 82,695 |
| Concatenation over an inline projection | 12.83 | 6.19 | 2.07× | 147,813 → 99,240 |
| Two text keys after HAVING on a materialized CTE | 14.35 | 4.35 | 3.30× | 66,902 → 2,650 |
| Nullable CASE key | 11.65 | 3.81 | 3.06× | 65,614 → 17,107 |

[Separate counter runs](../../bench/go-row-materialization/results/2026-12-20/group-text-order-traces.tsv)
confirmed that the six queries went from 49,152 spool pushes each
(40,765 for the CTE with HAVING) to zero. These count pushes into
row spools, including resident rows. The CTE evaluated its ordering
expressions on exactly 8,127 survivors. Allocated bytes per query
fell from 29.03 to 13.57 MB for the float cast and from 23.62 to
10.89 MB for the limited lexical sum.

Checksums, row totals, iteration counts and fingerprints agreed in
all 60 paired comparisons. Every affected query was faster in all
six pairs. Four controls covering direct keys and numeric ordering
ranged from 6.8% faster to 2.0% slower with unchanged allocation
counts. The benchmark executable's code section grew by 5,984 bytes.

### Computed text grouping keys

Packed scans, inline pipelines and resident typed inputs can evaluate
text keys in the same selected windows as numeric keys. Bind casts
of typed numbers and Booleans, case conversion and text concatenation
as operations on typed slots. Share numeric text formatting with
computed ordering. Compare the resulting bytes, including the distinct
renderings of positive and negative floating-point zero. Preserve empty
text separately from NULL. A group owns its first representative
before the next window reuses the scratch bytes. For a case conversion
on a dictionary-encoded packed column, reuse the first selected result
for each code within the window. This saves rendering work without
changing the payload or operator charges for any row.

Charge each reached operator and any concatenation growth. Only the
final keys contribute hash work and group residency. Limit temporary
text per window and decline speculative work on an oversized result
or arithmetic error. Unsupported expressions retain ordinary execution.

For a bounded materialized input, also count every selected computed
text payload in the decorated input spool, including duplicates.
Exceeding its budget rewinds the speculative fold and runs the usual
decoration and grouping passes over the retained input. Packed and
inline inputs keep their existing per-group spill decisions.

#### Computed text on retained columns

The same key expression can consume a stored column, an inline projection
or a materialized reader. Bind it against the immediate input schema.
Apply the reader's predicate before evaluating a key. Preserve the
producer's windows and materialization boundary. A consumer can use
private slots for the rendered values without changing a shared block
or advancing a different reader.

For an ordinary integer cast, the canonical decimal rendering is
one-to-one. A probe may use the exact integer result, with a separate
NULL state, when equality of the resulting text is proved equivalent.
This proof also holds with fixed prefixes and suffixes. Preserve checked
arithmetic at each intermediate width. Do not apply the proof to custom
casts or use numeric order for the resulting text. Other expressions
can use the rendered bytes directly. In particular, case conversion
must use the resolved SQL operation and floating-point formatting must
preserve the sign of zero. Keep the first representative and compare
the final text with the requested collation when sorting.

Every survivor pays the expression charges and hash work for the final
key, including a repeated key whose rendering was reused. For a
materialized reader count the additional value slot and its actual
payload on every decorated input. Count the first representative's
payload in each applicable group, key spool and output reservation
according to [the grouping schedule](memory.md#54-lanes). Retain
ordinary accounting for ORDER BY, including a top-k prefix. Keep
temporary storage bounded and preserve spill, SQL errors and cost
checkpoints. Native profiling observes the chosen path under both
ceilings. A reader never rebuilds the materialized producer.

#### Measurements for computed text keys

[Prepared-query measurements](../../bench/go-row-materialization/results/2026-12-20/computed-text-keys.tsv)
compare 3017a02f1 with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Medians cover six alternating pairs including
checksumming. The cast queries group 100,000 rows into 16,384 groups
and return the first ten, with two counts, SUM, MIN and MAX.
Each side runs three warmups and 14 measured iterations, or 35
iterations for the two existing lower-case grouping queries.

| Grouping key or input | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Integer cast to text | 39.66 | 6.81 | 5.83× | 315,434 → 49,961 |
| Arithmetic result cast to text | 42.13 | 7.00 | 6.02× | 314,840 → 49,958 |
| Computed text and stored integer | 54.32 | 9.48 | 5.73× | 697,675 → 82,473 |
| UTF-8 prefix and integer cast | 49.98 | 8.04 | 6.22× | 715,434 → 50,322 |
| Cast over an inline projection | 44.38 | 7.06 | 6.28× | 347,911 → 50,125 |
| Cast over a materialized CTE | 50.87 | 7.27 | 6.99× | 880,301 → 51,451 |
| LOWER over concatenation and cast | 59.53 | 8.96 | 6.64× | 915,435 → 50,621 |
| Double precision cast to text | 51.36 | 14.92 | 3.44× | 515,000 → 349,512 |
| LOWER on a dictionary column | 1.61 | 1.38 | 1.16× | 724 → 114 |
| LOWER with stored and computed integer keys | 5.97 | 2.15 | 2.78× | 173,829 → 1,229 |

[Instrumented runs](../../bench/go-row-materialization/results/2026-12-20/computed-text-key-traces.tsv)
matched the measured output. Each cast query probed 100,000 positions
in typed batches and finalized 16,384 groups directly. The inline
and materialized queries eliminated 49,152 and 165,536 row spool
pushes respectively. The cast of a stored integer used 12.25 MB per
query, down from 70.79 MB. Float rendering still allocates per row.

The original single-column dictionary cache could reuse both NULL
and present results across a leaf. The new cache skips NULLs and
reuses present results within each selected window. It saved 89,590
case conversions on the single key and 41,821 on the mixed keys.
Without this cache the single-key median was 1.3% slower than baseline.

All 78 paired comparisons matched checksums, row totals, fingerprints
and iteration counts. All eight cast cases were faster in every pair.
Three controls for numeric grouping and computed ordering retained
their allocation counts, with median times ranging from 12.1% faster
to 0.6% slower. The benchmark executable's code section grew by
6,560 bytes.

### Shared text expressions

Use the same typed expression nodes for casts to text, concatenation
and case conversion in projection, predicates, grouping and computed
group ordering. Bind children through the existing slot and layout
checks. Reach only the active positions of a predicate branch or
projection window. Text comparisons use the existing byte ordering
and character-count charges. Prefix LIKE uses the same pattern rules
as a stored text column.

A window owns scratch for computed text. Inputs can be borrowed until
the next load. A retained projection copies its selected spans and a
sort keeps its own bytes. Each completed window may use up to 64 KiB
of computed text payloads across active expressions. If that bound
or a checked operation fails, let the original consumer replay before
publishing the attempt. A streaming cursor records each reached
position's variable charges separately, including concatenation.
The materialized grouping spool counts only final expression payloads.

For computed group ordering, keep the ordered walk for cancellable
bounded text keys. Otherwise speculate on one block. If the block
would exceed the remaining sort budget, replay it in order to locate
the exact transfer row. Earlier blocks stay committed.

Float rendering can append directly to text storage. Preserve the
[float output rules](float.md) including signed zero, notation cutoffs
and the exact shortest-digit search. An integral binary64 value in
the fixed notation range has just one possible shortest integer
representation. Its magnitude is below 10^15 and therefore below 2^53.

Once there is at least one full block of groups, pack small text keys
together during finalization. Preserve the logical per-key sizes and
the distinction between NULL and empty text. For bounded whole-input
extrema, the input payload bounds stored spans only. A computed text
operand can grow and therefore keeps the ordinary spill checks.

#### Measurements for shared text expressions

[Prepared-query results](../../bench/go-row-materialization/results/2026-12-20/shared-text-expressions.tsv)
compare 4242c0b42 with this change on Linux amd64, CPU 0, Go 1.28rc1
with cgo disabled. Each median covers six pairs with alternating run
order, three warmups and 14 measured iterations including checksums.
The existing dictionary grouping control used 35 iterations. Each
table has 100,000 rows. The projection returns 8,192 after skipping
2,048 in reverse order.

| Workload | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Filter on LOWER before reduction | 13.48 | 1.26 | 10.70× | 463,673 → 52 |
| Prefix LIKE on concatenation with a cast | 16.15 | 2.77 | 5.84× | 700,026 → 377 |
| Reverse projection with LIMIT and OFFSET | 3.75 | 1.83 | 2.05× | 87,116 → 22,352 |
| Inline projection, filter and grouping | 34.13 | 3.76 | 9.06× | 993,144 → 1,111 |
| Materialized projection, filter and grouping | 39.32 | 8.34 | 4.71× | 1,420,715 → 105,476 |
| Group fractional doubles rendered as text | 16.64 | 9.06 | 1.84× | 435,391 → 33,747 |
| Group integer-valued doubles rendered as text | 14.63 | 6.63 | 2.21× | 349,512 → 33,586 |
| Order inline groups by concatenation | 5.84 | 4.49 | 1.30× | 99,240 → 1,016 |

[Separate instrumented runs](../../bench/go-row-materialization/results/2026-12-20/shared-text-expression-traces.tsv)
count positions per expression node, so a chain can count a row
several times. The inline query sent 33,124 survivors to typed
grouping and eliminated 753 spool pushes. The reverse projection
evaluated three text nodes on just the requested 8,192 rows each.
The new shared node counter is zero by construction in the baseline.

In CPU profiles over 180 iterations of grouping integer-valued doubles,
formatting accounted for 1.53 of 2.71 sampled seconds before and 0.18
of 1.14 seconds after. The fractional case divides by seven to exercise
the general shortest representation. Group key interning and boxing
the retained text representative now account for most of the remaining
allocation events in the integer-valued profile.

Six additional pairs with 100 iterations each put integer grouping
0.8% slower and prefixed text grouping 1.9% faster, with allocations
for the latter falling from 50,322 to 34,002. Ordering by SUM cast to
text was 5.9% slower in the shorter runs and 1.8% faster in the longer
ones, with eight extra allocations per query. There is no clear timing
gain there. The dictionary and packed composite controls were 0.4%
and 1.5% slower with unchanged allocation counts. All 96 comparisons
matched checksums, row counts, fingerprints and iteration counts.
The benchmark executable's code section grew by 1,472 bytes.

### Retained text group representatives

For a single byte-equal text key, keep the first surviving spelling in
owned UTF-8 blocks indexed by group ordinal. Use the same storage for
packed columns, expression outputs and pipeline inputs. Page spans and
expression scratch expire, so copy each new key before reusing the
input. Keep NULL separate from a present empty span. A hash selects
candidate positions only. Compare the full bytes before accepting a
match. Neither placement nor private random seeds affect the ordinal,
charges or result order.

The group table length bounds the committed prefix. A rejected probe
may have populated later key slots. On a transition to rows, publish
only the committed keys, retaining existing accumulators and the
first-appearance order. A resident typed result can take the key blocks
directly. Preserve [group memory and hash charges](memory.md) including
per-row hash work on repeats, per-group key payloads and the original
spill boundary. Tuples keep their component representations.

The Go index uses a private `maphash` seed, linear probing and a
three-quarter growth threshold. Keep hashes alongside ordinals for
rebuilding without scanning the payloads again. A dense fold needs the
direct word table only for a single fixed-width key. Defer building
the row index even for groups with live accumulators. When resuming,
register the suffix added since promotion and preserve the existing
accumulators. The pipeline has no preceding row groups.

#### Measurements for retained text keys

[Paired results](../../bench/go-row-materialization/results/2026-12-20/retained-text-keys.tsv)
compare f79a9ec66 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. The medians cover six alternating pairs per query with
three warmups, 12 measured iterations and checksumming. Existing
full-scan benchmarks used 30 iterations. The following queries read
100,000 rows and return the first ten labels in lexical order. Each
has 16,384 groups except the unique-key case.

| Text grouping workload | Before ms | After ms | Speedup | Allocations, before → after |
|---|---:|---:|---:|---:|
| Stored UTF-8 key | 5.95 | 4.71 | 1.26× | 33,603 → 709 |
| Stored key through an inline projection | 7.87 | 6.79 | 1.16× | 33,771 → 877 |
| Stored key through a materialized CTE | 9.31 | 8.15 | 1.14× | 135,071 → 102,177 |
| Stored key with floating-point SUM | 15.32 | 12.18 | 1.26× | 99,171 → 66,131 |
| 100,000 distinct stored keys | 36.77 | 22.78 | 1.61× | 203,774 → 3,268 |
| Integer-valued double cast to text | 6.62 | 5.56 | 1.19× | 33,586 → 702 |
| UTF-8 prefix and integer cast | 7.79 | 7.09 | 1.10× | 34,002 → 1,108 |
| Cast over an inline projection | 6.86 | 6.06 | 1.13× | 33,779 → 885 |
| Cast over a materialized CTE | 7.10 | 6.29 | 1.13× | 35,105 → 2,212 |

[Instrumented queries](../../bench/go-row-materialization/results/2026-12-20/retained-text-key-traces.tsv)
confirmed that every key in the table above went directly into the
result blocks. The counters cover representative construction and
transfer, excluding conversion at the query output. Small group sets
still finalize into rows. For example, four dictionary groups made
612 probes and required three non-NULL text values at finalization.
Allocated bytes fell from 97,888 to 37,544 despite two more allocations.

In the 180-iteration double-to-text CPU profile, interning went from
410 of 1,170 sampled milliseconds to 240 of 940. Allocated space per
query fell from 11.90 MB to 10.80 MB. A separate three-query allocation
profile attributed 18,479,952 bytes to growing the `laneGroup` slice.
Those records still reserve room for generic keys and accumulators
even when the typed blocks and dense columns hold all the data.

Three small-group controls ran for six further pairs of 200 iterations.
Grouping by LOWER on dictionary text was 3.4% slower in the shorter
runs and 6.7% faster in the longer ones, with no consistent timing
effect. Four dictionary groups and 193 plain keys were 2.6% and 0.3%
faster in the longer runs. Integer grouping was 0.9% slower with
one extra allocation and packed composite grouping was 0.9% faster.
All 108 comparisons matched checksums, row counts, iteration counts
and fingerprints. The benchmark executable's code section grew by
5,024 bytes.

### Compact dense group state

The committed group count is independent of the number of row records.
After promotion, packed scans and typed readers address both keys and
aggregates by first-seen ordinal. Keep single fixed-width keys in their
native layout and reuse the owned text blocks. Keep the original
representatives for tuple keys, decimals and host values. Equality
normalization is confined to lookup so a float representative retains
the first zero sign. Preserve any earlier row accumulators. New groups
keep [compact live state](#compact-live-aggregate-state).

A probe can assign provisional ordinals. Publish the new count and
state only after admitting the entire window. A rejected window must
not affect a hash rebuild, row replay, or the count of results. Row
replay reconstructs only committed records, then resumes in input
order. A typed result can take compatible key blocks directly, while
a row result reads one representative at a time. The [group account
and spill rules](memory.md) continue to measure logical entries.

Count and integer statistics grow in 256-entry blocks. A small first
window can start with 16 entries and expand once. While all groups
fit in one block, the scatter loop addresses that block directly.
This avoids a second index lookup for every selected row. The extra
block pointers and allocations replace repeated copying of growing
arrays. The logical memory charge and the spill boundary are unchanged.

Each packed or projected fold can borrow its own reusable scratch for
the 256 provisional keys and input ordinals. The direct index starts at
256 slots and may borrow a separate 4,096-slot array on collision.
Neither pool retains the hash index, committed key blocks, accumulators
or variable-sized inputs. Clear all scratch, including provisional keys
from a rejected batch, before reuse. Result columns can outlive the
fold and must own their storage independently of this scratch.

#### Measurements for compact dense state

[Paired results](../../bench/go-row-materialization/results/2026-12-20/dense-groups.tsv)
compare 914a74317 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six pairs in alternating order with three
warmups and 12 measured queries per run. Each query below reads 100,000
rows and returns ten ordered groups. The double-precision benchmark
qualifies the numeric sort key and casts only the projected key to text
for the checksum driver. MB measures bytes allocated per query in
millions, including temporary storage.

| Grouping workload | Before ms | After ms | Speedup | Before MB | After MB |
|---|---:|---:|---:|---:|---:|
| 100,000 unique integers | 19.07 | 6.48 | 2.94× | 69.43 | 11.53 |
| 100,000 unique text keys | 25.11 | 10.76 | 2.33× | 77.17 | 19.25 |
| 16,384 small integers | 2.86 | 1.68 | 1.70× | 9.94 | 1.90 |
| 16,384 integers | 2.65 | 1.71 | 1.55× | 10.12 | 2.07 |
| 16,384 big integers | 2.91 | 1.84 | 1.58× | 10.48 | 2.43 |
| 16,384 doubles | 3.02 | 2.00 | 1.51× | 10.66 | 2.62 |
| 16,385 groups including NULL | 2.71 | 1.69 | 1.60× | 10.30 | 2.09 |
| Integer key through an inline projection | 3.41 | 2.23 | 1.53× | 10.45 | 2.40 |
| Integer key through a materialized CTE | 3.32 | 2.42 | 1.37× | 11.47 | 3.43 |
| Double cast to text | 5.62 | 4.37 | 1.29× | 10.80 | 2.76 |
| Text key with floating-point SUM | 12.09 | 11.00 | 1.10× | 32.31 | 26.23 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-20/dense-group-traces.tsv)
show that each workload above reused all key blocks and retained zero
row records at finalization. The live SUM still needed accumulators.
Composite keys retained their tuples and wrote results one key at a
time. Repeating the three-query allocation profile of double-to-text
grouping eliminated the 18,479,952 bytes previously spent growing the
group records. Smaller allocations became more frequent. The unique
integer query went from 3,236 allocations to 4,354.

The shorter full-scan controls used 40 iterations. Four dictionary
groups were 6.9% slower there and 1.6% slower in six additional pairs
of 140 iterations, with each build winning three longer pairs.
In the longer controls, filtered grouping on 513 keys was 3.7% slower
despite allocating 30% fewer bytes. Grouping on 64 keys was 4.5%
faster, count-only grouping 12.7% faster and grouped LIMIT 15.1% faster.
All 138 comparisons matched checksums, row counts, iteration counts and
fingerprints. The benchmark executable's code section grew by 5,696 bytes.

### Compact live aggregate state

Keep live reductions in ordinal blocks too. A floating input can share a
single scan-order total and non-NULL count across COUNT, SUM and AVG.
Retain the first winning value for each requested extremum. On promotion
from a row or mask fold, import its running state before processing the
next input. Adding two partial sums could change rounding. Keep the
special-value flags across batches so they take precedence over finite
overflow under [the float rules](float.md).

Exact sums and averages can [share a prefix](#shared-exact-totals).
Each operation still pays its own decimal work and digit growth. Pending text and decimal
reductions own only the committed winner or count. Their provisional
positions stay batch-local until both memory checks pass. Restore the
compact state to ordinary accumulators on replay, including a spill.
Row finalization needs one reusable set of accumulators. Typed results
read the compact state directly. Resolve floating outputs in aggregate
order, even when COUNT or MIN bound the inputs in a different order.
Check every group before applying the output window, including conversions
that can overflow outside that window.

#### Measurements for live reductions

[Paired results](../../bench/go-row-materialization/results/2026-12-20/live-groups.tsv)
compare c549e0ac5 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. The table shows medians across six pairs in alternating
order with three warmups and 12 measured iterations per run. Each query
reads 100,000 rows, produces 16,384 groups and returns the first ten by
key. The first four combine COUNT, SUM, AVG, MIN and MAX on one input.
MB measures millions of bytes allocated per query.

| Grouped reductions | Before ms | After ms | Speedup | Before MB | After MB |
|---|---:|---:|---:|---:|---:|
| Real | 25.69 | 2.03 | 12.65× | 61.11 | 2.10 |
| Double precision | 25.51 | 2.08 | 12.29× | 61.37 | 2.37 |
| Computed double through an inline projection | 26.90 | 2.71 | 9.93× | 61.72 | 2.72 |
| Double through a materialized CTE | 26.96 | 3.04 | 8.87× | 63.16 | 4.16 |
| Two floating inputs and integer SUM | 30.11 | 2.94 | 10.23× | 73.45 | 3.57 |
| Text key with real SUM | 10.62 | 4.10 | 2.59× | 26.23 | 2.75 |
| Text extrema with double SUM | 31.96 | 11.54 | 2.77× | 52.65 | 7.66 |
| Fixed decimal with SUM, AVG and extrema | 59.87 | 32.71 | 1.83× | 83.77 | 28.12 |

[Instrumented runs](../../bench/go-row-materialization/results/2026-12-20/live-group-traces.tsv)
count calls to the accumulator constructors separately from the timed
queries. The first four went from 16,384 sets to zero. Five individual
accumulators remain for the query as a whole. All 16,384 groups emitted
directly into typed results. The decimal query used one scratch set.
For the text key with real SUM, a separate three-query allocation profile
attributed 69,210,240 bytes to the accumulator constructor before the
change and 4,224 bytes after it.

Decimal AVG still divides each exact total by its count before sorting.
In a 90-query CPU profile of the decimal workload, division accounted
for 1.24 of 2.95 sampled seconds. In the separate allocation profile,
division accounted for 80% of the reported object count. The decimal
query still allocates about 1.45 million objects per execution.

The full-scan and small decimal controls used 64 measured iterations.
Floating grouping over 64 hashed keys ran 16.7% faster and over 201
dense keys 33.4% faster. The four-key mask, integer grouping and text
grouping with integer measures changed by less than 3%. All 90 paired
comparisons matched checksums, row counts, iteration counts and
fingerprints. The benchmark executable's code section grew by 9,312 bytes.

### Exact decimal AVG finalization

The divisor of an exact AVG is the non-NULL count at scale zero.
Use the same [scale selection and rounding](decimal.md#4-arithmetic--exact-computation-pg-faithful-result-scale)
as ordinary numeric division. The leading base-10⁴ group can be read
from at most two high base-10⁹ limbs. For a scaled divisor that fits
64 bits, divide a private numerator from high limb to low,
retaining the exact remainder. Round the magnitude up when the remainder
is at least the divisor minus the remainder. This comparison also works
when doubling the remainder would overflow. Keep long division for wider
divisors. Preserve the uncapped total for other readers and apply the
format limit only to the normalized quotient. Logical cost and memory
charges are unchanged.

#### Measurements for exact AVG

[Isolated finalization](../../bench/go-row-materialization/results/2026-12-21/avg-finalization.tsv)
compares 5c60838ca and this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. The benchmark calls the aggregate finalizer on an already
accumulated total, including construction of its SQL value. Medians use
six alternating pairs of 300 ms per case.

| Input to finalization | Before ns | After ns | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| −123.45 / 7 | 1,041.5 | 47.9 | 21.74× | 109 → 2 |
| 24-digit coefficient / 13 | 1,175.0 | 48.7 | 24.11× | 114 → 2 |
| Coefficient beyond 128 bits / 3 | 1,917.0 | 57.6 | 33.28× | 180 → 2 |
| Count of 2⁶³ − 1 | 2,017.0 | 67.4 | 29.93× | 149 → 2 |

[Query results](../../bench/go-row-materialization/results/2026-12-21/avg-groups.tsv)
use six alternating pairs, three warmups and 12 measured executions.
Each grouping query reads 100,000 rows, forms 16,384 groups, orders by
key and returns ten rows. The mixed query combines decimal COUNT, SUM,
AVG, MIN and MAX. The two scalar division queries sum 10,000 quotients.
MB measures millions of bytes allocated per query.

| Query | Before ms | After ms | Speedup | Before MB | After MB |
|---|---:|---:|---:|---:|---:|
| AVG of numeric(12,2) | 20.51 | 6.00 | 3.42× | 17.20 | 7.15 |
| AVG of numeric(28,6) | 30.83 | 6.07 | 5.08× | 22.64 | 7.15 |
| AVG of integer | 33.46 | 14.36 | 2.33× | 38.35 | 24.55 |
| Mixed decimal aggregates | 32.59 | 17.93 | 1.82× | 28.12 | 18.02 |
| SUM of numeric(12,2) | 5.63 | 5.65 | 1.00× | 6.95 | 6.95 |
| Scalar division by 7 | 10.46 | 1.59 | 6.58× | 7.79 | 1.30 |
| Scalar division by 2⁶⁴ | 28.75 | 13.31 | 2.16× | 29.70 | 3.52 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/avg-traces.tsv)
show 16,382 short divisions and two zero totals in each grouped AVG.
The numeric(12,2) query eliminated 1,093,382 calls to the small product
helper and went from 1,343,427 allocations to 65,896. The 2⁶⁴ divisor
still used long division for all 9,999 nonzero inputs. The compiler
inlined the allocation of the trial product buffer into the long divider
and used stack storage for up to eight limbs in this build.

Repeating the [mixed workload profile](#measurements-for-live-reductions)
over 90 executions attributed 0.03 of 1.60 sampled seconds to division,
down from 1.24 of 2.95. The query still finalizes all groups as rows
before ordering. The integer AVG query also uses the row fold on packed
scans, while the fixed decimal query can accumulate by dense ordinal.

The 200,000-row whole-table AVG controls divide once per query. Over
40 measured iterations their medians changed by less than 0.5%.
Floating grouping was 3.5% slower in the short runs. Six additional
pairs of 120 iterations measured a 0.3% slowdown with three wins each.
All 72 query comparisons matched checksums, row counts, iteration counts
and fingerprints. The benchmark executable's code section grew by
1,664 bytes.

## Packed integer AVG

A packed scan can feed integer AVG into the same exact accumulator as
fixed decimal AVG, with scale zero. Each surviving non-NULL slot advances
the count and contributes one signed coefficient in physical row order.
This preserves the [cost of each prefix](cost.md) and the existing
[division and rounding rules](decimal.md). A batch sum would lose the
intermediate prefix sizes.

For 16- and 32-bit inputs the comparison and ordinary integer reductions
can still share their run statistics. AVG reads selected slots separately
using the fixed-slot decoder, including offsets and exceptions. For 64-bit
inputs AVG shares the restored words with SUM and extrema. Computed inputs
supply the same signed coefficients from their typed columns.

Grouping uses the existing exact totals indexed by group ordinal. The
usual prefix growth check, spill handoff and row replay apply. Cost limits,
cancellation and finite memory accounts retain the same admission checks
as other exact reductions.

### Measurements for packed integer AVG

[Paired results](../../bench/go-row-materialization/results/2026-12-21/iavg-groups.tsv)
compare 07decbfa1 with this change on Linux amd64, Go 1.28rc1, cgo
disabled, pinned to CPU 0. Medians use six alternating pairs with three
warmups, 16 measured iterations for high-cardinality aggregate queries
and 48 for whole-table queries and the two integer grouping controls.
The AVG queries read 100,000 rows with every nineteenth input NULL.
Grouped AVG orders 16,384 groups by key and returns ten rows.

| Query | Before ms | After ms | Speedup | Bytes allocated before → after |
|---|---:|---:|---:|---:|
| Grouped smallint AVG | 14.41 | 5.85 | 2.47× | 24,554,128 → 7,150,006 |
| Grouped integer AVG | 14.14 | 5.99 | 2.36× | 24,554,126 → 7,150,007 |
| Grouped bigint AVG | 14.52 | 5.86 | 2.48× | 24,554,096 → 7,149,975 |
| Filtered grouped integer COUNT, SUM, AVG, MIN, MAX | 38.51 | 9.05 | 4.25× | 75,546,752 → 11,749,824 |
| Whole-table integer AVG | 2.34 | 1.12 | 2.09× | 3,456 → 3,680 |
| Filtered integer AVG, SUM, MIN, MAX | 7.89 | 0.96 | 8.24× | 6,392 → 6,784 |
| Filtered bigint AVG, SUM, MAX | 7.78 | 1.50 | 5.19× | 5,736 → 6,016 |

All seven queries improved in every pair. Whole-table queries added
two to six allocations per execution. The benchmark executable's code
section grew by 1,184 bytes. Grouped fixed-decimal AVG measured 6.06 →
6.00 ms. The mixed decimal control was 1.4% slower in the first set.
Six further pairs of 96 iterations measured 17.75 → 17.74 ms. All 78
comparisons matched checksums, row counts, iterations and fingerprints.

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/iavg-traces.tsv)
count calls per query to the signed-slot and row decimal accumulators,
dense group insertion, replay, multi-column fold and row finalization.
Each unfiltered integer AVG moved all 94,737 additions from rows to
slots. The filtered bigint query charged both exact totals separately
over the same restored inputs. Each grouped AVG still finalized 16,384
rows, even though only ten reached the projection. Keeping exact results
in compact group state through ordering is a separate opportunity.

## Exact numeric group results

A resident grouped SUM returning numeric and an exact AVG may publish
owned decimal columns alongside the existing typed keys and reductions.
Each cell keeps its own scale and immutable coefficient. Dense groups
share fresh 4 KiB chunks of digits. Each result owns a disjoint slice,
and an oversized result gets its own allocation. AVG chooses
its display scale per group, and an exact SUM can exceed a signed
128-bit coefficient. Never infer a fixed slot from the input declaration
or from the first group. This storage choice for completed results
does not admit arbitrary decimal inputs to fixed-scale arithmetic.

Finalize all groups and all aggregates in the existing order, including
hidden slots and results outside the output window. Check the final SUM
or the rounded AVG quotient against the [decimal limits](decimal.md).
An empty fold sets the NULL bit. Direct ORDER BY compares decimals by
numeric value, retaining stable ordinals and the declared NULL placement.
Residual HAVING, computed ordering and projection can read individual
cells as values. Gather only the output window after ordering.

Include the logical coefficient payload in every retained copy of an
exact result and every charged sort key. A computed numeric key, like a
computed text key, may cross the remaining sort budget during decoration.
Hand off the evaluated prefix without repeating its expressions. Keep
existing row execution for active query memory accounts. See also
[resident group results under cost ceilings](#resident-group-results-under-cost-ceilings).

### Measurements for exact numeric group results

[Paired results](../../bench/go-row-materialization/results/2026-12-21/gnum-groups.tsv)
compare ceab7b9a5 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians use six alternating pairs and three warmups.
The exact grouping cases use 12 measured executions over 100,000 rows
and 16,384 groups. The small integer grouping, arithmetic, division and
integer ordering controls use 60. The first five cases below order by
group key and return ten rows. The next four order by a numeric result.

| Query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Integer AVG | 6.00 | 3.47 | 1.73× | 65,904 → 546 |
| Fixed decimal AVG | 6.06 | 3.57 | 1.70× | 65,896 → 540 |
| Wide decimal AVG | 6.03 | 3.41 | 1.77× | 65,923 → 565 |
| Fixed decimal SUM | 5.71 | 3.13 | 1.83× | 65,866 → 475 |
| Filtered integer COUNT, SUM, AVG, MIN, MAX | 8.89 | 3.50 | 2.54× | 66,028 → 939 |
| Top ten by decimal AVG | 16.74 | 5.94 | 2.82× | 115,124 → 732 |
| Ten by bigint SUM after OFFSET 249 | 11.23 | 4.88 | 2.30× | 115,134 → 705 |
| Computed SUM key after AVG in HAVING | 14.99 | 8.41 | 1.78× | 156,108 → 50,089 |
| All groups by decimal AVG | 19.91 | 12.86 | 1.55× | 262,375 → 164,357 |
| Decimal COUNT, SUM, AVG, MIN, MAX by group key | 17.33 | 11.74 | 1.48× | 173,587 → 75,784 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/gnum-traces.tsv)
show all ten cases replacing 16,384 row finalizations with as many
direct writes to typed columns. The top-ten AVG query gathered ten
positions and converted ten decimals to values. It allocated 4.00 MB
per query, down from 12.83 MB. The ordinary expression evaluator still
needed numeric values for HAVING and the computed sort key, bringing
the conversion count to 24,578 in that case. The repeated AVG in SELECT
and ORDER BY still has two accumulator slots per group.

The column header gained one pointer. The existing integer ordering and
floating grouping controls allocated 1,072 and 1,104 additional bytes
per query respectively, with unchanged allocation counts. Floating
grouping took 3.2% longer in the short runs. Six further pairs of 480
iterations measured 0.7% longer for floating grouping and 0.3% longer
for integer ordering. The benchmark executable's code section grew
by 3,424 bytes. All 102 comparisons matched checksums, row counts,
iterations and fingerprints.

## Repeated group aggregates

[Aggregate metering](aggregates.md) counts every occurrence, including
a hidden aggregate introduced by HAVING or ORDER BY. Keep those slots
in the resolved plan. In a dense grouped fold, plain reductions with
the same operation and the same bound input slot can use the first
occurrence's state. COUNT(*) has no input. An expression qualifies
when the binder has already established a common input. Never merge
by function spelling or by the values observed in a batch.

Preserve argument and accumulation charges for each occurrence.
Every copy of an exact fold has the same running coefficient and count,
so repeat its decimal work and change in logical size. Repeated extrema
likewise owe their comparisons and winner sizes. Budget the original
logical group entries, sort keys and result columns. Keep folds independent
with cancellation or active query memory accounts. Under a ceiling,
share only inside the [packed attempt](#exact-aggregate-state-under-cost-ceilings).

Finalize at the first occurrence in aggregate order. Later slots can
borrow completed immutable columns, including their NULL bitmaps.
Restore independent accumulators before row execution resumes or spill
takes over. Repeated floating totals in particular must never point to
the same mutable accumulator after replay.

### Measurements for repeated group aggregates

[Paired results](../../bench/go-row-materialization/results/2026-12-21/reuse-groups.tsv)
compare 61f806925 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. The table gives medians of six alternating pairs, each
with three warmups and 16 measured executions over 100,000 rows in
16,384 groups. Allocated MB are per query.

| Query | Before ms | After ms | Speedup | Allocated MB before → after |
|---|---:|---:|---:|---:|
| Top ten by decimal AVG | 5.95 | 3.86 | 1.54× | 4.00 → 2.49 |
| Ten by bigint SUM after OFFSET 249 | 4.86 | 3.24 | 1.50× | 3.85 → 2.41 |
| Computed SUM key after AVG in HAVING | 8.34 | 6.74 | 1.24× | 7.24 → 5.87 |
| All groups by decimal AVG | 12.69 | 10.33 | 1.23× | 7.68 → 6.16 |
| AVG in SELECT, HAVING and ORDER BY | 8.62 | 4.55 | 1.90× | 6.06 → 3.04 |
| Same three calls on `price * v` | 9.23 | 5.40 | 1.71× | 6.06 → 3.05 |
| Same three calls over a materialized CTE | 9.44 | 5.71 | 1.65× | 7.82 → 4.80 |
| Repeated MIN, MAX, SUM and COUNT | 16.74 | 10.24 | 1.64× | 15.45 → 8.28 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/reuse-traces.tsv)
show all three queries with three AVG calls going from 284,211 to
94,737 decimal additions and from 49,152 to 16,384 finalizations.
The mixed query halved its pending reduction steps to 300,000.
Distinct operations still have independent totals. SUM and AVG of
the same decimal column together made 189,474 additions.

Six longer pairs per control used 120 to 1,440 measured executions.
The single decimal AVG took 4.2% longer in the short runs and 0.1%
longer in the repeats. The mixed decimal control took 0.8% longer.
Integer ordering, floating grouping and the 64-group scan took 0.7%,
0.5% and 1.7% less time respectively. The benchmark executable's code
section grew by 3,424 bytes. All 108 comparisons matched checksums,
row counts, iterations and fingerprints.

## Shared exact totals

For an identical bound input, decimal SUM and AVG consume the same
sequence of signed coefficients at the same scale. This includes bigint
SUM, which [widens to decimal](aggregates.md#3-the-sum--avg-widening-the-postgresql-model).
Use the AVG state for both operations because it also has the non-NULL
count. Preserve the count even if SUM appears first, including on
promotion from an ordinary row prefix. Narrow integer SUM keeps its
own checked integer accumulator.

Distinguish sharing a total from sharing a result. SUM checks the final
uncapped total against the decimal cap. AVG divides that total by the
count before checking the cap. Finalize each distinct operation in
aggregate order, with NULL for both when the count is zero. Restore
independent row accumulators with the same coefficient and the correct
count or presence flag at a batch boundary.

Use the same bound-slot and meter checks as [repeated group aggregates](#repeated-group-aggregates)
for dense groups and whole-table batches. Charge every logical fold's
prefix work, including repeated calls in HAVING or ORDER BY. Calculate
group admission, resident growth and spill using every logical prefix.
A materialized result still has separate SUM and AVG columns.

### Measurements for shared exact totals

[Paired results](../../bench/go-row-materialization/results/2026-12-21/totals-groups.tsv)
compare 911637ea3 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs, three warmups and
18 measured queries per run. Each query scans 100,000 rows. The grouped
cases use 16,384 keys and return ten rows.

| SUM and AVG query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Grouped decimal | 5.40 | 3.84 | 1.41× | 752 → 681 |
| Grouped bigint | 4.86 | 3.47 | 1.40× | 804 → 733 |
| Grouped decimal product | 5.94 | 4.69 | 1.26× | 835 → 764 |
| Grouped materialized CTE | 6.44 | 5.10 | 1.26× | 2,187 → 2,115 |
| Computed SUM key after AVG in HAVING | 6.74 | 5.25 | 1.28× | 49,937 → 49,865 |
| Grouped decimal with COUNT, MIN and MAX | 11.85 | 10.22 | 1.16× | 75,783 → 75,712 |
| Whole-table decimal | 1.89 | 1.05 | 1.80× | 42 → 42 |
| Whole-table filtered bigint with MAX | 1.47 | 0.78 | 1.89× | 54 → 54 |
| Whole-table inline decimal product | 2.81 | 2.00 | 1.41× | 157 → 158 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/totals-traces.tsv)
show half as many exact additions in all nine cases. The grouped
decimal pair went from 189,474 additions to 94,737 and kept 32,768
finalizations. Allocated bytes per query fell from 3.86 MB to 3.16 MB.
With COUNT, MIN and MAX present, those three operations still took
300,000 steps in the pending reductions.

The controls used 48 or 120 measured queries per run. Integer AVG
and floating grouping took 1.5% and 0.8% longer. Six more pairs with
960 and 480 iterations respectively measured 0.3% and 0.1% longer.
A single grouped decimal AVG took 0.7% longer in the short runs and
0.2% less time over 280 iterations. The benchmark executable's code
section grew by 2,400 bytes. All 114 comparisons matched checksums,
row counts, iterations and fingerprints.

## Reusing the AVG count

[COUNT of an expression](aggregates.md) and AVG of the same
bound slot see the same non-NULL inputs. Use the AVG count for both
when [aggregate sharing](#repeated-group-aggregates) is eligible. This
works for either call order and for multiple references to each result.
COUNT(*) counts rows independently. Different slots, filtered calls
and DISTINCT calls retain their existing execution.

The count is a separate integer result. Write zero even when AVG has
no inputs and therefore returns NULL. A floating average counts each
non-NULL input, including special values. Restore the count before
resuming ordinary execution, including a spill. Keep all argument and
accumulation charges. Borrowing a count adds no decimal prefix work or
variable-size reservation. When the only pending reduction on a packed
scan supplied that count, omit the pending pass and use the ordinary
batch admission check for new groups.

### Measurements for AVG count reuse

[Paired results](../../bench/go-row-materialization/results/2026-12-21/counts-groups.tsv)
compare 6120fbc0a with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
Each query scans 100,000 rows. Grouped cases return ten of 16,384
groups. The first four cases use 48 measured executions per run, the
five-aggregate case uses 24 and the whole-table cases use 128.

| COUNT and AVG query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Grouped decimal | 5.50 | 3.40 | 1.62× | 706 → 621 |
| Grouped bigint | 3.39 | 3.14 | 1.08× | 692 → 621 |
| Grouped decimal product | 6.05 | 4.27 | 1.42× | 739 → 654 |
| Grouped materialized CTE | 4.84 | 4.67 | 1.03× | 2,114 → 2,042 |
| Grouped decimal with SUM, MIN and MAX | 10.16 | 9.49 | 1.07× | 75,712 → 75,641 |
| Whole-table decimal | 1.70 | 1.04 | 1.63× | 43 → 44 |
| Whole-table inline decimal product | 2.00 | 1.99 | 1.01× | 143 → 144 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/counts-traces.tsv)
show the grouped decimal, grouped product and whole-table decimal
cases dropping all 100,000 pending COUNT steps and keeping 94,737
exact additions. The grouped decimal pair allocated 2.62 MB per
query, down from 3.25 MB. The two whole-table cases each gained one
allocation with unchanged allocated bytes. With all five aggregates,
the pending pass still took 200,000 steps for MIN and MAX.

Floating grouping already used the floating total's count. It took
1.2% longer in the initial runs and 0.7% longer in six further pairs
of 600 iterations, losing all six. Longer repeats measured 0.6% more
time for a single integer AVG, 0.3% less for mixed integer reductions
and 0.1% more for repeated decimal operations without AVG. The code
section of the benchmark executable grew by 416 bytes. All 114
comparisons matched checksums, row counts, iterations and fingerprints.

## Paired fixed decimal extrema

Adjacent pending MIN and MAX operations on one bound fixed decimal slot
can share a NULL test and a signed coefficient read. The scale belongs
to the input slot. Compare in integer order, keep the first winner on
ties and skip the upper comparison when the input is at or below the
minimum. Both results remain NULL until the first non-NULL input.

For dense groups, retain both coefficients by group ordinal. A probe
only borrows candidate positions until the batch passes admission.
The first winner grows both payloads. Every later input can replace at
most one winner, so a pair has the same intermediate peak as the two
adjacent updates. Include each logical result's multiplicity and any
trailing zeros from negative scales. Preserve the original row boundary
for work memory and the original charges for evaluating and accumulating
both calls. Write fixed output slots directly and reconstruct decimal
values at ordinary row or spill boundaries. Computed decimal extrema
can share the digit buffers used for exact group totals.

For a whole-table fold, scan the selected non-NULL coefficients of
each input column once for adjacent extrema. Reduce even a single
extremum within each batch before comparing its candidate to an earlier
winner. A replayed expression may have produced an earlier
winner wider than a slot. Preserve that comparison in the ordinary
decimal accumulator. Use independent operations for different slots
or an existing row prefix on promotion to dense groups.

### Measurements for paired fixed decimal extrema

[Paired results](../../bench/go-row-materialization/results/2026-12-21/bounds-groups.tsv)
compare e2f5ca6a2 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
The grouped queries read 100,000 rows, build 16,384 groups and return
ten rows. The first four use 36 measured executions, the remaining two
grouped cases use 20, the filtered scan uses 128 and the 10,000-row
scan uses 400.

| MIN and MAX query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Grouped decimal | 6.74 | 4.04 | 1.67× | 75,149 → 602 |
| Grouped 16-byte decimal | 7.94 | 4.03 | 1.97× | 150,094 → 712 |
| Grouped decimal product | 8.01 | 5.26 | 1.52× | 152,020 → 751 |
| Grouped materialized CTE | 7.80 | 5.13 | 1.52× | 76,594 → 2,047 |
| Grouped with COUNT, SUM and AVG | 9.63 | 6.56 | 1.47× | 75,641 → 1,094 |
| Repeated extrema, COUNT and SUM in ordering | 10.24 | 7.48 | 1.37× | 75,537 → 990 |
| Filtered 100,000-row scan | 1.018 | 0.396 | 2.57× | 85 → 86 |
| 10,000-row scan of 16-byte decimals | 0.167 | 0.054 | 3.07× | 47 → 48 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/bounds-traces.tsv)
show the grouped decimal pair replacing 200,000 pending operations
with 100,000 paired visits. Coefficient comparisons fell from 156,706
to 133,468. Conversions from decimal slots to values fell from 74,497
to 20, the two outputs for each returned row. Allocated bytes per
query fell from 6.04 MB to 1.91 MB. The filtered whole-table scan
still made 94,718 comparisons, but read 47,360 non-NULL inputs once
and consulted the earlier winners only 778 times. Both whole-table
pairs added one 48-byte allocation.

The materialized CTE with extrema on different columns took 6.9% less
time. Grouping those different columns took 0.5% longer, text extrema
0.6% longer and a single grouped decimal MAX 0.7% longer. The single
MAX still converted 34,865 decimal slots to values. The benchmark
executable's code section grew by 6,016 bytes. All 96 comparisons
matched checksums, row counts, iterations and fingerprints.

## Individual fixed decimal extrema

A dense MIN or MAX over a fixed decimal slot can retain its signed
coefficient and a presence flag even when there is no matching opposite
extremum. Allocate space for one coefficient per group. Keep the scale
on the reduction. Distinct operands have independent NULL maps,
comparison directions and pending positions. Process them in aggregate
order so a growing winner can still reach a reservation limit before a
later replacement shrinks another winner on the same row.

Use the same admission, typed output and row restoration rules as for
[paired extrema](#paired-fixed-decimal-extrema). An imported row prefix
can contain computed values outside the slot range and keeps the
ordinary value representation. Whole-table reductions already retain
only a candidate position per batch.

### Measurements for individual fixed decimal extrema

[Paired results](../../bench/go-row-materialization/results/2026-12-21/winner-groups.tsv)
compare c735091e6 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs. Each query below
reads 100,000 rows, builds 16,384 groups and returns ten rows, with
three warmups and 36 measured executions per run.

| Grouped query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| MAX of nullable decimal | 4.66 | 3.66 | 1.27× | 35,331 → 477 |
| MIN of 16-byte decimal | 5.33 | 3.69 | 1.44× | 80,056 → 537 |
| MAX of decimal product | 5.79 | 4.71 | 1.23× | 77,318 → 559 |
| MIN and MAX on different columns | 7.81 | 4.94 | 1.58× | 115,111 → 738 |
| MIN from a materialized CTE | 5.94 | 4.82 | 1.23× | 41,519 → 1,898 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/winner-traces.tsv)
show the first query keeping all 78,353 coefficient comparisons while
cutting conversions from decimal slots to values from 34,865 to ten.
Allocated bytes fell from 3.38 MB to 1.50 MB. With different columns,
conversions fell from 74,637 to 20. Each query still needed 98,208
lookups and 98,208 inserts to map group ordinals to temporary slots.
The same counts appear for paired decimal and text extrema.

Paired grouped decimal extrema took 0.6% longer, the 16-byte pair
was within 0.1% and the product pair took 0.1% less time. Each pair
used 32 additional bytes per query. The largest slowdown was 2.0%
for the filtered whole-table pair. The benchmark executable's code
section grew by 2,368 bytes. All 108 comparisons matched checksums,
row counts, iteration counts and fingerprints.

## Temporary group positions

A batch of 256 rows touches at most 256 group ordinals. Map them to
temporary positions for pending text and decimal reductions with 512
two-byte entries on the stack. Zero marks an empty entry. Each other
entry points to an ordinal in the existing first-seen list, using a
one-based position. Check the full ordinal on every hit. An odd probe
stride visits the entire power-of-two table, which is at most half full.

Discard the index after each probe. Keep the first-seen list and
pending candidates until admission. Repeated rows update the same
candidate, and the first occurrence of each new group still charges
its entry in scan order. Committed state, work memory checks, and
replay after a rejected probe are unchanged.

### Measurements for temporary group positions

[Paired results](../../bench/go-row-materialization/results/2026-12-21/ordinal-groups.tsv)
compare e1025a250 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
The queries below read 100,000 rows and return ten rows. Text and
the five-aggregate query used 20 measured executions per run, the
others 36. All except the small case build 16,384 groups.

| Grouped query | Before ms | After ms | Speedup |
|---|---:|---:|---:|
| Decimal MAX | 3.67 | 2.61 | 1.40× |
| Decimal MIN and MAX | 4.07 | 3.02 | 1.35× |
| Decimal product MIN and MAX | 5.28 | 4.24 | 1.24× |
| Decimal COUNT, SUM, AVG, MIN and MAX | 6.66 | 5.63 | 1.18× |
| Text COUNT, MIN and MAX with floating SUM | 11.35 | 10.19 | 1.11× |
| Text COUNT, MIN and MAX from a materialized CTE | 13.14 | 12.01 | 1.09× |
| Decimal bounds, revisit 32 consecutive ordinals | 3.23 | 2.57 | 1.25× |
| Decimal bounds, revisit 32 ordinals spaced 512 apart | 3.31 | 2.56 | 1.29× |
| Decimal bounds, 17 groups | 1.14 | 1.15 | 1.00× |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/ordinal-traces.tsv)
show the first six queries dropping all 98,208 temporary map lookups
and 98,208 inserts. Each ordinal landed in its first bucket. The
strided case took 80,817 extra probes. All queries retained the same
number of temporary positions, aggregate steps and coefficient
comparisons. The single decimal MAX saved 19,048 bytes and 15
allocations per execution. Index scratch grew from 512 to 1,024
stack bytes per grouped probe. The small case took 0.5% longer.
The largest slowdown was 0.6% for the floating-point control. The
benchmark executable's code section shrank by 256 bytes. All 102
comparisons matched checksums, row counts, iterations and fingerprints.

## Native grouped text winners

For MIN and MAX on eligible byte-ordered text, keep a UTF-8 winner per
group and reduction. NULL has no span. Empty text has a present span of
length zero. A probe borrows the input by row position, retaining the
first winner on ties. It still charges comparisons by code points and
payload changes by byte length, in the original order. Only an admitted
batch may copy the final candidate into the group's storage.

Keep up to 15 bytes inside the winner. Longer payloads own their bytes
independently so changing one winner can release its old storage. Reuse
a buffer only while its capacity remains within twice the new length.
Copy any imported row prefix into the same representation. Once folding
is complete the typed output can share the winners as immutable spans.
Row finalization, replay and spill reconstruct ordinary values as needed.
Whole-table folds keep ordinary accumulators. Collated extrema still
require the ordinary comparison path.

Packed scans can also bind text operands that the typed expression
evaluator already supports, including concatenation, casing and casts.
Prepare these expressions for selected rows in the same bounded scratch
as projections. Charge each logical evaluation, even when identical
expressions share a column. A failed input check, expression or scratch
limit declines the batch before the group probe commits. Computed
operands have a separate slot space from computed keys. Matching
synthetic indexes cannot establish that a key supplies COUNT.

### Measurements for native grouped text winners

[Paired results](../../bench/go-row-materialization/results/2026-12-21/textwin-groups.tsv)
compare 223dc420f with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
Each query below reads 100,000 rows, groups by 16,384 keys and returns
ten rows. The first five used 16 measured executions per run and the
last two used 20.

| Grouped text query | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Short MIN | 5.36 | 4.44 | 1.21× | 79,392 → 428 |
| Short MIN and MAX | 8.91 | 6.23 | 1.43× | 190,389 → 593 |
| Long MIN and MAX | 15.54 | 12.13 | 1.28× | 190,389 → 36,116 |
| Growing and shrinking winners | 9.22 | 6.12 | 1.51× | 208,939 → 31,917 |
| MIN and MAX of a concatenation | 42.78 | 7.90 | 5.41× | 1,056,083 → 34,041 |
| COUNT and extrema with double SUM | 10.26 | 7.50 | 1.37× | 190,704 → 908 |
| COUNT and extrema from a materialized CTE | 11.98 | 9.05 | 1.32× | 287,616 → 97,819 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/textwin-traces.tsv)
show the short pair retaining 158,538 comparisons and 755,719 extra
comparison units. Text conversions from slots to values fell from
78,534 to 20. The two result columns shared 32,768 spans with the
group state. Allocated bytes fell from 6.06 MB to 3.22 MB per query.
The long pair needed 35,523 buffer allocations for 78,514 winner
copies. The concatenation gained from both native winner storage and
binding the computed operand. Its baseline ran outside the typed fold.

In separate allocation profiles over 20 measured executions, sampled
every 2,048 bytes with the warmup snapshot subtracted, converting text
slots to values accounted for 82.3% of baseline allocations on the
double SUM query. Copying values back to typed output accounted for
17.2%. In the final materialized CTE profile, cloning input bytes during
projection accounted for 97.3% of sampled allocations.

Grouping 64 dictionary keys took 9.8% less time and allocated 1,952
more bytes. The 32-group chain took 3.3% less time and allocated
2,142 more bytes. The largest control slowdown was 0.6% for floating
point. The benchmark executable's code section grew by 3,136 bytes.
All 96 comparisons matched checksums, row counts, iteration counts
and fingerprints.

[Shared cases](../conformance/suites/query/typed_text_extrema.test)
exercise NULL, empty strings, the inline boundary and computed operands
with both stored and computed keys.

## Packing text in owned relations

A materialized relation owns the text copied from packed leaves,
expression scratch and ordinary rows. Share an append-only byte buffer
across short values and columns. Publish each span with capacity equal
to its length. A later append may use only the unused suffix. NULL
has no span, while empty text has a non-nil span of length zero.
Keep large values in dedicated allocations so they never displace a
partly used buffer or pin unrelated text.

Apply the same ownership rule to the [projection gather](#bare-projections-into-owned-blocks),
[inline pipelines](#writing-inline-pipelines-into-materialized-relations)
and other typed producers that outlive their input. Aliases can still
share the owned span. Transfers from immutable owned blocks and views
within a batch keep their existing borrowing rules. Each reader retains
its own selection. Measure logical payload bytes separately for every
admitted output slot. A failed scan discards its provisional buffer
together with its blocks.

### Measurements for packing text in owned relations

[Paired results](../../bench/go-row-materialization/results/2026-12-21/ctetext-groups.tsv)
compare 067b89bff with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
The six new cases ran 24 iterations each except the eight-row case,
which ran 3,000. All 96 comparisons matched checksums, row counts,
iteration counts and fingerprints.

| Materialized query | Rows read | Before ms | After ms | Allocations before → after |
|---|---:|---:|---:|---:|
| Short text | 100,000 | 3.97 | 3.45 | 94,014 → 1,671 |
| Two computed text columns | 100,000 | 13.92 | 12.37 | 193,619 → 2,832 |
| Aliases with two filtered readers | 100,000 | 6.68 | 6.15 | 94,205 → 1,862 |
| Tiny result | 8 | 0.0238 | 0.0239 | 272 → 265 |
| About 154 bytes per nonempty value | 10,000 | 0.727 | 0.666 | 9,648 → 748 |
| Over 1 KiB per nonempty value | 3,000 | 0.741 | 0.724 | 3,082 → 3,082 |
| Grouped COUNT and text extrema | 100,000 | 9.07 | 8.48 | 97,819 → 2,399 |
| Group by retained text | 100,000 | 6.76 | 6.05 | 102,376 → 2,654 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/ctetext-traces.tsv)
count contiguous and selected packed reads, slot transfers reaching
the copy and, in the new build, payloads and buffer allocations. NULL
slots now skip the transfer copy. Both the short and shared cases
packed 92,568 nonempty values into 225 buffers, with 3,085 empty
values. Computed projections packed 191,306 values into 519 buffers.
The first buffer starts at 256 bytes or the first value's size if
larger. Subsequent buffers hold 4 KiB. Values over 1 KiB bypass
packing. The tiny case allocated 208 extra bytes and took 0.4% longer.
The largest control slowdown was 1.6% for a bare numeric projection.
The benchmark executable's code section grew by 480 bytes.

For grouped extrema, allocated bytes fell from 8.92 MB to 8.34 MB.
In separate profiles over 20 executions with the warmup snapshot
subtracted and a 2,048-byte sampling interval, cloning bytes accounted
for 97.6% of baseline objects. After packing, text span arrays accounted
for 40.3% of allocated bytes here and 78.0% in the filtered projection
with a repeated text column. Aliases share payload bytes but still
allocate their own arrays of slice headers.

[Shared cases](../conformance/suites/query/typed_text_cte.test) cover
independent readers, NULL and empty strings, a large multibyte value
and ordered computed projections that cross a block boundary.

## Compact text spans in retained blocks

A retained text column can locate each value by its byte offset and
length within a small set of immutable buffers. Keep the buffer
references local to the column so a shared block can outlive its
producer. A reader can use a span directly without expanding an array
of headers on each scan. The selection bitmap stays private to the
reader. Scratch columns, borrowed page views and grouped winners can
still use ordinary slices.

Choose storage independently for each column in each block. If a
value or a set of borrowed buffers does not fit the compact form,
switch that column to ordinary spans. Preserve the payloads already
stored, including the distinction between NULL and empty text.
Independent aliases can reference the same bytes while accepting
different values from a subsequent UNION arm. This is a physical
representation choice only. Continue to charge each visible payload
and comparison under the existing rules.

### Measurements for compact retained spans

[Paired results](../../bench/go-row-materialization/results/2026-12-21/ctespan-groups.tsv)
compare af95e0823 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Medians cover six alternating pairs with three warmups.
Each new case used 24 measured executions per run. All 162 comparisons
matched checksums, row counts, iteration counts and fingerprints.

| Query | Before ms | After ms | Allocated MB before → after |
|---|---:|---:|---:|
| Short text CTE | 3.39 | 3.18 | 4.12 → 2.17 |
| Two computed text columns | 12.40 | 11.82 | 9.48 → 5.60 |
| Aliases with two readers | 6.07 | 5.65 | 6.32 → 2.41 |
| Filtered projection with an alias | 3.40 | 3.21 | 3.47 → 1.35 |
| All NULL with two readers | 2.11 | 1.69 | 3.24 → 0.69 |
| Grouped COUNT and text extrema | 8.41 | 8.26 | 8.34 → 6.40 |
| Group by retained text | 5.99 | 5.69 | 7.75 → 5.80 |
| Dense text around 298 bytes | 0.881 | 0.781 | 3.29 → 2.96 |
| Short text with occasional large values | 35.05 | 34.54 | 63.07 → 62.38 |
| Sort with five common bytes | 0.824 | 0.618 | 0.53 → 0.33 |
| Sort with nine common bytes | 1.967 | 0.676 | 0.57 → 0.37 |

A four-byte reference holds a 16-bit byte offset, a four-bit buffer
index and a twelve-bit length plus one. A column can name 16 buffers.
The first allocation still starts small. Subsequent allocations use
4 KiB or, when the triggering span is 256 to 1,024 bytes, 32 KiB.
In an initial trial with only 4 KiB buffers, the dense case ran 11%
slower because columns exhausted their directories late in the block.
The larger buffers reduced payload allocations from 714 to 86 and
kept all 40 columns compact. They can leave a larger unused suffix.

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/ctespan-traces.tsv)
count plain header arrays (including scratch), compact directories,
conversions to plain headers, compact lookups, payload buffers and
separately stored large values. Repeated projections replaced 782
header arrays with 782 compact directories. All-NULL blocks needed
neither. The mixed case expanded 45 columns for 45 large values.
In a trial before shifting the [sort word](#compact-sort-keys), sorting
the five-byte prefix took 6.8% longer. Shifting cut compact lookups
from 82,786 to 18,950 in that case. The integer, bigint and floating
sort controls took 1.3% to 3.6% less time.

Text over 1 KiB and the direct grouped text control each took 0.4%
longer. The extra pointer in a column header increased allocation for
the numeric CTE join by 20,225 bytes (0.7%). The benchmark executable's
code section grew by 5,024 bytes.

In separate allocation profiles over 20 executions with warmup
subtracted and a 2,048-byte sampling interval, header arrays accounted
for 77.9% of bytes in the filtered projection before compaction.
Compact directories accounted for 45.3% afterward. For mixed widths,
UTF-8 rune counting in the text extrema comparisons accounted for
96.0% of allocated bytes before and 97.1% after. It also accounted for
90.6% of cumulative CPU samples over 60 executions after compaction.

[Shared cases](../conformance/suites/query/typed_text_cte.test) cover
aliases that diverge within a block and independent all-NULL readers.

## Character counts for typed text extrema

The [comparison charge](cost.md#varlen_compare--a-text--bytea-comparisons-length-scaled-byte-scan)
needs only the smaller code-point count. On validated UTF-8 spans,
count character starts directly. Each byte whose high bits are 10
continues the preceding character, even at a word boundary. If one
span contains N characters, a second span of at least 4N bytes must
contain at least N characters. An empty winner incurs no extra
comparison charge.

Whole-table folds remember the winner's exact count within a batch.
Invalidate it on replacement. A length bound never enters this cache.
Grouped folds count the shorter byte span first without allocating
per-group state. Both can skip the long span when byte lengths alone
prove the bound.

Keep this calculation separate from byte ordering and payload admission.
The first non-NULL value still wins without a comparison. Subsequent
values pay the same charge in the same order, including ties, duplicate
aggregates and comparisons against an imported prefix. Leave collated
text and the ordinary row evaluator on their existing paths.

### Measurements for character counts

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/textwidth-groups.tsv)
compare b0b272d6c with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. The medians below use three warmups per run. The mixed
CTE used 10 measured executions per run, the five new cases used 24,
and the two high-cardinality cases used 16. All 120 comparisons matched
checksums, row counts, iteration counts and fingerprints.

| Text MIN and MAX | Before ms | After ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Mixed-width CTE, 50,000 rows | 34.42 | 2.43 | 14.18× | 48,673 → 1,284 |
| Short candidates and long winners, 64 groups | 16.59 | 1.48 | 11.20× | 48,547 → 715 |
| Similar multibyte widths, whole table | 7.89 | 1.85 | 4.27× | 100,870 → 874 |
| Similar multibyte widths, 64 groups | 8.35 | 2.71 | 3.08× | 100,582 → 838 |
| ASCII with partial words | 3.36 | 1.47 | 2.28× | 42 → 42 |
| Repeated dictionary value | 3.26 | 1.60 | 2.05× | 40 → 40 |
| Short winners, 16,384 groups | 6.38 | 5.15 | 1.24× | 593 → 593 |
| Long winners, 16,384 groups | 11.21 | 7.59 | 1.48× | 36,116 → 36,116 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/textwidth-traces.tsv)
matched comparison counts and extra comparison units in every case.
The mixed CTE kept 95,652 comparisons and 243,160 extra units. Reusing
46,581 counts and skipping 95,068 counts by length bounds reduced the
bytes presented to the counter from 57,782,532 to 563,222. Total
allocated bytes fell from 62.38 MB to 1.73 MB per query. The 64-group
long-winner case skipped one count on every comparison. Even when
both widths were needed, counting UTF-8 continuation bytes directly
avoided the non-ASCII suffix copy in Go 1.28rc1's utf8.RuneCount.

For the mixed CTE the old counter accounted for 97.0% of sampled bytes
and 95.0% of cumulative CPU samples. The new width calculation had no
sampled allocations and accounted for 6.0% of CPU samples. Allocation
profiles sampled every 2,048 bytes over 20 executions, subtracting the
warmup snapshot. CPU profiles covered 60 and 600 measured executions
respectively. The executable's code section grew by 800 bytes.

[An initial trial](../../bench/go-row-materialization/results/2026-12-21/textwidth-trial.tsv)
compared counting with length bounds against eagerly remembering widths
within a batch without those bounds. The latter saved 14.6% on the
whole-table multibyte case but took 145% longer on the grouped long
winners and added 2 KiB per grouped extremum. The final code combines a
single local cache for each whole-table fold with bounds for both paths.
[A second trial](../../bench/go-row-materialization/results/2026-12-21/textwidth-tails.tsv)
added a four-byte step after the eight-byte loop. It saved 6.2% on
grouped dictionary values of six or seven bytes. Repeated nine-byte
ties took 6.9% longer than the eight-byte-only variant.

The filtered CTE chain and a fixed-decimal control took 5.5% and 1.9%
longer respectively in the main comparison. In [six longer pairs](../../bench/go-row-materialization/results/2026-12-21/textwidth-recheck.tsv)
at 120 executions per run the chain took 1.4% less time and the
decimal control took 1.0% longer. Neither changed allocation counts.

[Shared cases](../conformance/suites/query/typed_text_extrema.test)
pin the charges for whole-table and grouped queries when short byte
strings contain more characters than long ones.

## Character counts for text predicates

Share the [extrema counter](#character-counts-for-typed-text-extrema)
with uncollated UTF-8 comparisons on validated spans. A predicate with
a constant operand knows its character count at binding. If the input
has at least four bytes per character in that constant, the constant
sets the comparison width. Otherwise count character starts and cap
the result at the constant's count. For two typed operands, use the
shorter byte span to bound the other count. Equal spans need only one
count.

Keep validation separate from counting, even when a length bound
settles the charge. Stored dictionary entries can reuse the result
and charge. Each reached, non-NULL comparison still contributes its own
work to the batch and to any per-row prefix used by LIMIT. Preserve
the guard before matching a stored row, the byte counts for non-text
payloads and the absence of an extra length charge for LIKE prefixes.

### Measurements for text predicates

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/textpred-groups.tsv)
compare ab145c1c0 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each of the seven new cases used 25,000 rows, three
warmups and 24 measured executions per run. The other 14 controls used
20 or 50 executions. All 126 comparisons matched checksums, row counts,
iteration counts and fingerprints. The executable's code section grew
by 32 bytes.

| Predicate | Median before ms | Median after ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Short constant against long spans | 3.46 | 1.85 | 1.87× | 23,953 → 39 |
| Wide multibyte constant | 3.45 | 2.01 | 1.72× | 23,953 → 39 |
| Materialized columns of similar widths | 6.91 | 4.46 | 1.55× | 46,871 → 1,857 |
| Materialized columns of different widths | 4.04 | 2.64 | 1.53× | 23,802 → 1,295 |
| Computed inequality with LIMIT and OFFSET | 4.16 | 2.35 | 1.77× | 27,896 → 94 |
| Computed equality with LIMIT and OFFSET | 4.46 | 2.07 | 2.15× | 40,480 → 340 |
| Computed equality feeding COUNT and SUM | 6.92 | 6.93 | 1.00× | 96,787 → 96,787 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/textpred-traces.tsv)
matched physical comparisons and extra width units in every case.
These measure work performed, which can include a partial batch beyond
LIMIT or a single evaluation reused for many dictionary positions.
[Shared cases](../conformance/suites/query/typed_text_predicates.test)
pin the observable charges. The short constant eliminated all 23,914
counts. The wide constant still required all 23,914 but avoided the
non-ASCII suffix copies. For mixed widths the counter visited 42,089
bytes instead of 2,267,707. Streaming equality counted exactly one
operand for each of 20,070 pairs.

For similar-width columns the old counter accounted for 44.5% of
sampled allocated bytes and 39.3% of cumulative CPU samples. The new
counter had no sampled allocations and took 8.6% of CPU samples.
UTF-8 validation took 39.6%. The aggregate equality control never
reached the typed comparison. Payload decoding, expression evaluation
and text value construction accounted for 97.6% of sampled allocated
bytes there. Allocation profiles sampled every 2,048 bytes over 20
executions after subtracting the warmup snapshot. CPU profiles covered
200 and 500 executions respectively.

The shared text CTE control took 11.3% less time. Unique short ASCII
strings took 0.9% longer in the main comparison and 2.4% longer in
[six longer pairs](../../bench/go-row-materialization/results/2026-12-21/textpred-recheck.tsv)
at 160 executions per run. The dictionary and byte equality controls
stayed within 0.5% in both comparisons. All three kept their allocation
counts.

## Integer primary keys as aggregate operands

A packed leaf may store a fixed-width primary-key member only in its
key bytes. A reduction that requires an ordinary column body can then
prevent an otherwise eligible WHERE expression from running in batches.
For an integer member accepted by the typed loader, bind its original
ordinal as an input of the aggregate operand program. Share that slot
across reductions and expressions. Read the member through the same
loader as a projection, including keys split between a common prefix
and a per-record suffix.

Run selection first. An empty selection needs no operand load. Otherwise
load one window and apply the selection when accumulating whole-table
or grouped results. A direct reference adds no expression work. Keep
the usual checks on layouts, expression scratch, cost, decimal growth
and spill. Preserve the original plan for record replay.

### Measurements for primary-key operands

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/keyagg-groups.tsv)
compare f58c0cf56 with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each run used three warmups and 24 measured executions.
All 102 comparisons matched checksums, row counts, iteration counts
and fingerprints. The executable's code section grew by 1,472 bytes.

The matched pair stores the same integers in the primary key and
an ordinary column. Both queries apply `a||''=a` to 25,000 rows,
then compute COUNT and SUM. Changing only the SUM operand reproduced
the gap in the [earlier control](#measurements-for-text-predicates).

| Query | Median before ms | Median after ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Original computed equality | 6.99 | 2.13 | 3.29× | 96,787 → 361 |
| Matched pair, ordinary column | 2.02 | 2.03 | 1.00× | 355 → 355 |
| Matched pair, primary key | 6.98 | 2.14 | 3.27× | 96,787 → 362 |
| Computed prefix, 65 groups | 11.47 | 2.10 | 5.48× | 195,381 → 803 |
| Unfiltered COUNT, SUM, MIN and MAX | 1.38 | 0.17 | 8.19× | 28 → 40 |
| SUM and MAX with SUM(id+v) | 2.10 | 0.28 | 7.51× | 58 → 64 |
| Short constant against long spans | 1.87 | 1.27 | 1.48× | 39 → 50 |
| Wide multibyte constant | 2.01 | 1.49 | 1.35× | 39 → 50 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/keyagg-traces.tsv)
show 25,000 record filter calls and 23,914 payload decodes falling to
zero for the original equality and the grouped prefix. The equality
performed 23,914 typed comparisons. The two constant filters loaded
14,358 key slots for 10,805 matches because empty windows skipped
operand loading. Direct and computed uses of the key in the mixed case
shared one load per input position in nonempty windows. The unfiltered
case added 2,184 bytes of setup per query.

The original equality fell from 5.07 MB to 1.28 MB allocated per query.
Text buffer reservation accounted for 90.5% of remaining sampled bytes.
Allocation profiles sampled every 2,048 bytes over 20 executions after
subtracting the warmup snapshot. CPU profiles covered 200 and 500
executions respectively. The record filter previously took 84.3% of
cumulative CPU samples. UTF-8 validation now takes 43.7% and loading
the fixed-width input takes 3.9%.

The existing text grouping control took 1.9% longer both here and in
[six longer pairs](../../bench/go-row-materialization/results/2026-12-21/keyagg-recheck.tsv)
at 120 executions per run. The wide text extrema control took 3.8%
longer here and 0.1% less time in the longer runs. Neither changed
allocation counts. [Shared cases](../conformance/suites/query/typed_text_predicates.test)
pin whole-table and grouped charges for computed equality on nullable
text with an integer primary-key operand.

## Reusing computed text scratch

The [text expression window](#shared-text-expressions) owns a reusable
buffer local to one expression program. Begin with 4 KiB inline.
Retain larger scratch only on demand, up to 64 KiB. Rewind it at the
next input window, after all consumers have finished with borrowed spans.
Growth must leave earlier results in the same window intact, including
the inputs of a later concatenation and the filter preceding a projection.

The payload limit applies to the sum of reached expression results even
when a dictionary entry supplies several positions. A failed attempt can
be replayed without publishing its spans or charges. Keep buffers holding
group keys, winners and materialized output independent of this scratch.

When space runs out, double capacity or use the requested span size,
whichever is larger, capped at the window limit. Start writing at the
beginning of the new block. Existing spans keep the previous blocks
alive until their last use. Only the newest block is available to reuse
on the next load. The limit bounds published payload, so a growing
window can temporarily hold more physical storage. A numeric formatter
can also need temporary space for more digits than it emits.

### Measurements for reusable text scratch

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/textscratch-groups.tsv)
compare 3ab6b027a with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each run had three warmups and 24 measured executions,
with 12 for the existing expression and text key controls and 200
for the short scan. All 120 comparisons matched checksums, row counts,
iteration counts and fingerprints. The executable's code section grew
by 832 bytes.

| Query | Median before ms | Median after ms | Speedup | Allocations before → after |
|---|---:|---:|---:|---:|
| Computed equality feeding SUM | 2.12 | 1.75 | 1.21× | 361 → 58 |
| Streaming computed equality | 2.05 | 1.74 | 1.18× | 340 → 86 |
| Nested concatenation filter | 2.62 | 1.74 | 1.51× | 1,185 → 75 |
| Prefix LIKE on a cast and concatenation | 2.72 | 1.91 | 1.42× | 377 → 59 |
| Computed prefix, 65 groups | 2.10 | 1.62 | 1.30× | 803 → 498 |
| Two computed operands for grouped MIN and MAX | 3.27 | 2.58 | 1.27× | 1,797 → 806 |
| Inline text projection and reduction | 3.61 | 2.60 | 1.39× | 1,995 → 543 |
| Two wide materialized projections | 4.67 | 4.13 | 1.13× | 2,980 → 1,992 |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/textscratch-traces.tsv)
matched window counts, expression attempts and completions, total
payload and peak payload in every case. The original equality evaluated
2,364,750 bytes in 399 windows with a maximum of 7,831 bytes. One
8 KiB allocation replaced 304 allocations of 4 KiB each. Total bytes
allocated per query fell from 1,278,083 to 41,088. Nested concatenation
used three extra blocks instead of 1,113. The dictionary case conversion
and reverse projection stayed within inline storage.

Two trials used six pairs of 16 executions each. [Growing on demand](../../bench/go-row-materialization/results/2026-12-21/textscratch-trial.tsv)
allocated 105,776 bytes for nested concatenation and 259,040 bytes
for grouped extrema. [Sizing the next window from the previous payload](../../bench/go-row-materialization/results/2026-12-21/textscratch-sized.tsv)
used 128,304 and 300,000 bytes respectively. The latter ran slightly
faster in those two trials but needed additional allocations while
learning the sizes. Growing on demand used fewer bytes for every trial
that exceeded inline storage across multiple windows.

The 48-row query used just one window. It took 5.5% longer here and
3.4% longer in [six longer pairs](../../bench/go-row-materialization/results/2026-12-21/textscratch-recheck.tsv)
at 3,000 executions per run (16.22 to 16.77 µs). It used the same
56,616 bytes. At 96 executions per run the wide text extrema control
took 1.3% longer, unique short text was unchanged and fractional
rendering took 0.5% less time.

On the original equality, buffer reservation fell from 90.2% to 5.9%
of sampled allocation bytes, including profiler overhead. Allocation
profiles sampled every 2,048 bytes over 20 executions after subtracting
the warmup snapshot. CPU profiles covered 200 and 500 executions.
UTF-8 validation accounted for 65.5% of the latter samples.
[Shared coverage](../conformance/suites/query/typed_text_predicates.test)
checks that multiple computed columns survive materialization across
window boundaries with identical cost.

## Sharing packed text validation

On first use by a typed reader, check the complete variable-width
column region of an immutable [packed leaf](packed-leaf.md). Each
non-NULL span must be inline, exactly framed and valid UTF-8 on its
own. For dictionaries check the entries. The page parser already
checks the codes and directory extents. Keep value validation lazy so
reading another column does no work on these payloads.

Readers of the same resident region can share this result. Concurrent
first readers may repeat the check and publish the same answer atomically.
A reloaded or replacement page starts unchecked, even at the same page
number. Store no decoded values or query-specific results. Dictionary
matches and charges still depend on the current predicate. A byte or
NULL test alone cannot establish UTF-8 validity.

A negative result declines typed execution for the region. Leave the
record reader responsible for scan units, short circuits and reporting
malformed values on access. A failed check by itself raises no error.

### Measurements for shared validation

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/utfcheck-groups.tsv)
compare 694fcb92a with this change on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each run used three warmups and 24 timed queries. The
code section grew by 480 bytes. The atomic state fits in existing
alignment padding on amd64. Median allocation counts were unchanged
for all 20 warm cases.

| Repeated query | Median before ms | Median after ms | Speedup |
|---|---:|---:|---:|
| Short bound on wide text | 1.261 | 0.302 | 4.18× |
| Computed equality feeding SUM | 1.747 | 0.808 | 2.16× |
| Nested concatenation filter | 1.840 | 0.756 | 2.43× |
| Wide text extrema | 1.832 | 0.859 | 2.13× |
| Two bounds and extrema on one column | 3.785 | 1.012 | 3.74× |
| Same query on dictionary pages | 0.740 | 0.718 | 1.03× |
| Filter and group on the same column | 2.601 | 0.741 | 3.51× |

[Separate traces](../../bench/go-row-materialization/results/2026-12-21/utfcheck-traces.tsv)
count non-NULL spans and payload bytes presented to UTF-8 validation
in packed text binding and span predicates. The first two-bound query
checked 23,914 values across 299 regions, down from 71,742 checks.
Subsequent executions reused all 897 region checks. On dictionary
pages the first query checked only 135 entries, down from 405. The
computed equality had one consumer of the stored column. It still
checked all 2,364,750 bytes on first use and zero on repeat reads.

[First queries after setup](../../bench/go-row-materialization/results/2026-12-21/utfcheck-cold.tsv)
include page faults and use no warmup. These runs do not flush the OS
cache. In [24 further pairs](../../bench/go-row-materialization/results/2026-12-21/utfcheck-first.tsv)
the two-bound query fell from 4.65 to 2.89 ms and filtering with
grouping from 3.63 to 2.89 ms. Computed equality changed by +0.2%.
The initial 5.2% increase on dictionary pages did not repeat (−0.9%).

The untouched integer control performed zero text checks throughout.
First-query medians varied from −6.2% to +14.2% between suites. In
the latter run each binary won 12 pairs. In 24 pairs running just
that control, time increased by [2.8%](../../bench/go-row-materialization/results/2026-12-21/utfcheck-alone.tsv)
and by [0.5% with GC disabled](../../bench/go-row-materialization/results/2026-12-21/utfcheck-nogc.tsv).
[Longer warm runs](../../bench/go-row-materialization/results/2026-12-21/utfcheck-recheck.tsv)
of 250 queries showed +0.2% for the untouched control and −3.2% for
the mixed scan. All 366 comparisons matched checksums, row counts,
fingerprints and iteration counts.

On computed equality, UTF-8 validation accounted for 51.2% of CPU
samples before the change and none afterward (500 and 1,300 warm
queries respectively). Counting code points for comparison charges
then led at 25.3%. The [shared cases](../conformance/suites/query/typed_text_predicates.test)
pin charges and results when successive queries change the bound
on the same column used for MIN and MAX.

## Resident group results under cost ceilings

For a packed base table, keep resident group finalization, HAVING,
key evaluation and position sorting inside the existing discardable
[aggregate attempt](cost.md#61-the-columnar-lanes-under-a-ceiling).
All input charges must fit before finalization. Check newly charged
work at each block of predicates and computed keys, and keep the
existing checks for variable sort payloads. An error or a reached
ceiling before publication discards the attempt and restores the
meter for ordinary evaluation. Cancellation still stops immediately.

Once the cursor is returned, projection is observable one row at a
time. Charge production first, then use the prepared expression costs
only if the whole charge fits strictly below the ceiling. At the
boundary evaluate the current row in expression order to preserve
each guard, even for a bare reference. A mixed list can include an
already evaluated residual, so restrict any replay to the current
expression. Never rerun earlier rows or a residual that has executed.

Statement and lifetime limits use the same remaining-budget check.
Active query memory accounting, spills, non-discardable plans and
readers outside the packed aggregate attempt keep their existing
admission and execution rules.

### Measurements for metered group results

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/groupcost.tsv)
compare 31ca779f5 and 3b36c5395 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and twelve measured
queries. The benchmark sets a statement ceiling of one billion units
before preparation and runs the same cases separately without a
ceiling. The table gives median times for complete prepared queries
including output checksums. The new binary's code grew by 896 bytes.

| Query | Ceiling before ms | Ceiling after ms | Speedup | Unlimited after ms |
|---|---:|---:|---:|---:|
| First ten of 16,384 groups by key | 6.05 | 1.64 | 3.69× | 1.65 |
| All groups ordered | 9.20 | 4.72 | 1.95× | 4.68 |
| All groups unordered | 7.22 | 4.11 | 1.76× | 4.01 |
| HAVING and computed rank | 10.75 | 1.85 | 5.83× | 1.75 |
| ABS in HAVING and ORDER BY | 9.00 | 2.41 | 3.74× | 2.20 |
| Computed grouping key and rank | 10.93 | 2.34 | 4.67× | 2.20 |
| SUM cast to text for ordering | 13.33 | 2.14 | 6.23× | 2.01 |
| Repeated exact AVG | 31.17 | 27.12 | 1.15× | 4.56 |

All eight metered group cases improved in every pair. For the first
ten by key, allocation traffic fell from 10.40 to 2.08 MB per execution
and the median allocation count from 33,191 to 806. The unlimited
mixed projection control took 7.4% longer in the short runs.
[Longer repeats](../../bench/go-row-materialization/results/2026-12-21/groupcost-recheck.tsv)
with nine warmups and 80 executions for the two grouped cases, 30
warmups and 720 executions for the mixed projection, measured +0.6%
for the first ten, +0.4% for HAVING with computed rank and +0.7%
for the mixed projection. All 138 comparisons matched checksums,
fingerprints, row totals and iteration counts.

The metered decimal query still accumulates in ordinary group states.
It allocated 47.21 MB per execution compared with 3.05 MB without
the ceiling. In a separate 65-execution CPU profile, finalization
accounted for 10.2% of samples and the subsequent group reader for
5.1%. In a six-execution allocation profile, newAcc accounted for
72.9% of allocated bytes (8 KiB sampling interval, warmup subtracted).
Measure the ordered decimal accumulation and repeated aggregate state
before further work on ordering.

The [shared fixture](../conformance/suites/aggregates/ordered_groups.test)
leaves one unit after the last projection. Go tests compare the packed
attempt with forced ordinary execution on both sides of the limit,
including per-pull progress and spill thresholds. Reproduce the main
benchmark with `mise run experiment:go-executor-audit groupcost`.

## Exact aggregate state under cost ceilings

Inside the [packed aggregate attempt](cost.md#61-the-columnar-lanes-under-a-ceiling),
use the same native exact totals and repeated aggregate bindings with
statement and lifetime ceilings as without them. This applies to both
whole-table and grouped scans. Before each selected non-NULL addition,
charge the aligned prefix work for every SUM and AVG using the total
and check the meter before expanding the coefficient. Compute the
combined price of a unit of work once per batch. Each user sees the
same sequence of inputs and prefixes. On whole-table scans visit the
selected coefficients of each bitmap word in order for each independent
accumulator. COUNT can read AVG's count without
owing any coefficient work. Keep argument, accumulation and logical
group size charges for every occurrence, including hidden aggregates.

Combined charges can exhaust the budget in one step. Stop at the
checkpoint without reconstructing the individual additions. Restore
independent states on a transition to ordinary rows or spill within
the attempt. Pending counts need no value comparisons. See also
[metered extrema](#packed-extrema-under-cost-ceilings). Keep the
existing restrictions on cancellation, query memory and pipelines.

### Measurements for metered exact aggregates

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/decimalcost.tsv)
compare 66ca3bc78 with 988ba1a86 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and twelve measured
executions per case. The runner sets a statement limit of one billion
units before preparation and runs the same workload separately without
a limit. Times are medians for complete prepared queries including
output checksums. The aggregate cases read 100,000 rows. The grouped
cases return ten rows from 16,384 keys.

| Query | Ceiling before ms | Ceiling after ms | Speedup | Unlimited after ms |
|---|---:|---:|---:|---:|
| AVG in SELECT, HAVING and ORDER BY | 26.86 | 4.70 | 5.72× | 4.54 |
| Repeated AVG of a product | 50.05 | 5.70 | 8.77× | 5.55 |
| Decimal SUM and AVG | 18.21 | 3.99 | 4.56× | 3.88 |
| Bigint AVG and SUM | 18.95 | 3.67 | 5.17× | 3.56 |
| SUM and AVG of a product | 36.88 | 4.85 | 7.61× | 4.77 |
| Decimal COUNT and AVG | 15.69 | 3.59 | 4.37× | 3.47 |
| COUNT and AVG of a product | 32.14 | 4.57 | 7.03× | 4.48 |
| Filtered integer AVG, SUM, COUNT, MIN and MAX | 37.48 | 3.57 | 10.51× | 3.51 |
| Whole-table decimal SUM and AVG | 3.77 | 1.08 | 3.49× | 0.99 |
| Whole-table decimal COUNT and AVG | 2.69 | 1.08 | 2.50× | 0.99 |

All ten metered cases improved in every pair. Allocation traffic
for repeated AVG fell from 47.21 to 3.05 MB per execution. For grouped
decimal SUM and AVG it fell from 33.35 to 3.17 MB, with 682 allocations
per execution down from 115,304. The two metered whole-table cases
added four allocations each. The benchmark binary's code shrank by
32 bytes. The ordered integer control moved from 1.68 to 1.67 ms.
A mixed decimal MIN, MAX, SUM and COUNT still needs guarded comparisons
and took 75.69 ms with the ceiling versus 6.59 ms without it. Its
metered allocation traffic stayed at 122.29 MB.

The first implementation multiplied the price at every addition.
[Longer unlimited runs](../../bench/go-row-materialization/results/2026-12-21/decimalcost-recheck.tsv)
on the final revision include the batch pricing and scan loop changes.
With nine warmups and 96 executions the four grouped medians were
0.3–1.1% slower than the original baseline. With 24 warmups and 384
executions the two whole-table scans were 4.3–4.4% faster. All 180
comparisons matched checksums, row counts, fingerprints and iterations.

The [shared fixture](../conformance/suites/aggregates/decimal_sum_prefix.test)
pins 80 units with a ceiling of 81. Go tests also sweep both ceilings
against ordinary folds, including competing limits and spill. Run
`mise run experiment:go-executor-audit groupcost-decimal` and then
`mise run experiment:go-executor-audit groupcost-decimal-check` to
reproduce the two measurements.

## Packed extrema under cost ceilings

Use the existing native MIN and MAX reductions for eligible packed
scans inside the [discardable attempt](cost.md#61-the-columnar-lanes-under-a-ceiling).
The [aggregate cost rule](cost.md#decimal_work--size-scaled-decimal-arithmetic)
assigns no decimal work to a direct comparison of decimal winners.
Keep signed coefficients, including paired bounds, and account for
each logical winner's payload on replacement.

For uncollated text, snapshot the smaller remaining statement and
lifetime budget before probing a batch. Deduct any pending filter,
operand and key charges for that batch. In scan order within each
fold, compare every selected non-NULL candidate after the first
against the current winner. Count the shorter length in code points
and include all logical copies of the comparison, even on ties.
If that charge reaches the remaining budget, stop before the byte
comparison, settle the remaining debit and report the winning limit.
Do not publish the tentative winners.

Probing may update scratch positions only. Commit the comparison
charge once with the winners after group admission. If a reservation
fails, ordinary execution resumes with the previous winners and
no charge for the rejected batch. Keep the existing scan checkpoints,
memory peaks in bytes, collation eligibility and pipeline rules.

### Measurements for metered extrema

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/extremacost.tsv)
compare fd79211ff with 7ebc9e859 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and twelve measured
executions per case. The runner used a statement ceiling of one
billion units and repeated the same workload without a ceiling.
Times are medians for complete prepared queries including checksums.

| Query | Ceiling before ms | Ceiling after ms | Speedup | Unlimited after ms |
|---|---:|---:|---:|---:|
| Decimal MIN, MAX, SUM and COUNT ordered by all four | 78.22 | 6.74 | 11.60× | 6.57 |
| Grouped decimal bounds | 23.69 | 2.90 | 8.18× | 3.08 |
| Grouped 16-byte decimal bounds | 27.05 | 3.05 | 8.88× | 3.01 |
| Grouped decimal product bounds | 36.88 | 4.33 | 8.52× | 4.34 |
| Filtered whole-table decimal bounds | 8.16 | 0.42 | 19.34× | 0.42 |
| Short text bounds | 28.39 | 4.71 | 6.03× | 4.60 |
| Long text bounds | 36.37 | 7.02 | 5.18× | 6.92 |
| Concatenated text bounds | 42.84 | 5.75 | 7.45× | 5.78 |
| Wide UTF-8 text and COUNT, whole table | 10.28 | 0.96 | 10.67× | 0.85 |
| Wide UTF-8 text and COUNT, 64 groups | 11.33 | 1.63 | 6.96× | 1.57 |
| Repeated equal text and COUNT, whole table | 13.49 | 1.60 | 8.45× | 1.60 |

The wide UTF-8 cases read 25,000 rows. The others read 100,000 rows
and the grouped queries among them return ten of 16,384 groups.
Every metered extrema case improved in all six pairs. The mixed
decimal query dropped from 122.29 to 4.13 MB allocated per execution
and from 593,014 to 976 allocations. Concatenated text dropped from
57.38 to 3.79 MB. The benchmark binary's code grew by 608 bytes.

[Longer samples](../../bench/go-row-materialization/results/2026-12-21/extremacost-recheck.tsv)
used nine warmups and 96 executions. Two increases in the short
runs, 4.7% for unlimited grouped decimal bounds and 4.5% for the
metered SUM and AVG control, measured +0.3% and −0.2% respectively.
Unlimited equal text took 1.4% longer. The metered equal text and
grouped decimal bounds cases ran 8.26× and 8.31× faster. Checksums,
fingerprints, row counts and iterations matched in all 180 comparisons.

The [shared cases](../conformance/suites/query/typed_text_extrema.test)
leave one unit of headroom for whole-table text extrema and grouped
text and decimal extrema. Go tests also cover a blocked replacement,
competing ceilings, a late filter error and spill. Reproduce with
`mise run experiment:go-executor-audit groupcost-extrema` and then
`mise run experiment:go-executor-audit groupcost-extrema-check`.

## Typed execution with a live query memory account

The [query memory study](../../bench/go-row-materialization/results/2026-12-21/memory/report.md)
measured a finite account with ample headroom, then repeated each query
at its observed peak and one byte below. The largest absolute gap came
from a mixed decimal group query. An exact running total can change
a group's logical size during a batch. Declining the packed fold for
the entire aggregate list also loses native winner storage and compact
group state. The largest relative gap came from expanding a materialized
CTE before grouping.

For [bounded group admission](memory.md#661-the-bounded-group-table)
with a finite account, packed scans and inline pipelines stage exact
SUM and AVG alongside text and decimal winners. The first non-NULL
operand for a touched group copies its committed prefix into batch
scratch. Visit rows and aggregate calls in order, accounting for each
change in the total's digit groups. The query account sees the highest
intermediate balance, while work memory sees only completed rows.
Charge prefix work before expanding a coefficient, publishing the cost
and updated prefixes only if the batch fits. A declined batch leaves
the previous totals intact for row replay and possible spill.

This keeps independent states for repeated calls and retains the
existing output representation. The
[recorded boundary cases](../../bench/go-row-materialization/results/2026-12-21/memory/trace.tsv)
include successful spills and memory errors. Both outcomes and the
logical peaks must survive a change in physical representation.

### Measurements for bounded group totals

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/decmem.tsv)
compare eb1684d1c and a9cd0af35 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and twelve measured
executions of each prepared query. The table shows medians with a
1,000,000,000-byte query account, ample for all groups to stay resident.
The last column repeats the new build with the default unlimited account.

| Query | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| Decimal MIN, MAX, SUM and COUNT ordered by all four | 88.38 | 29.18 | 3.03× | 144.22 → 33.38 | 6.70 |
| Repeated AVG | 30.97 | 17.79 | 1.74× | 52.79 → 13.50 | 4.51 |
| Repeated AVG of a product | 53.91 | 23.33 | 2.31× | 75.17 → 17.69 | 5.51 |
| Decimal SUM and AVG | 20.09 | 10.27 | 1.96× | 37.81 → 9.47 | 3.82 |
| Bigint AVG and SUM | 20.14 | 10.18 | 1.98× | 37.93 → 9.59 | 3.62 |
| SUM and AVG of a product | 37.93 | 11.00 | 3.45× | 51.58 → 9.60 | 4.83 |
| Same product through an inline projection | 25.40 | 11.57 | 2.19× | 41.86 → 9.92 | 5.12 |
| Filtered integer AVG with four other aggregates | 37.91 | 9.46 | 4.01× | 75.55 → 11.77 | 3.52 |

All eight improved in every pair. The four controls with finite memory
moved by at most 0.9% and the twelve unlimited medians by at most 2.3%.
All 144 comparisons matched checksums and row counts. The benchmark
binary's text section grew by 5,152 bytes.

The [new trace](../../bench/go-row-materialization/results/2026-12-21/memory/decimal-trace.tsv)
matches the original 28 queries on logical peak, cost, spill file count
and success or failure at all four settings. One byte below its peak,
the repeated AVG made one extra failed reservation during the batch
probe before ordinary replay. It still spilled to one file. The inline
projection added to this trace processed all 100,000 rows in dense
groups with the finite account.

The mixed query eliminated 600,000 generic folds and reduced accumulator
creation from 131,080 to 16. It still performs 189,474 additions for two
logical SUM calls and emits 16,384 groups as rows before ordering. Its
logical peak stayed at 21,497,088 bytes. The allocation figures above
measure cumulative Go heap allocation, a separate quantity.

Run `mise run experiment:go-executor-audit memory-decimal-trace` and
`mise run experiment:go-executor-audit groupcost-memory` separately.

## Resident group output with a live query memory account

After finalizing the groups and releasing their table, the Go executor
can represent the [logical output spools](memory.md#661-the-bounded-group-table)
with typed blocks and selected positions. Measure the complete group
rows, including the payload of every logical aggregate. HAVING holds
the old spool while building the kept rows. For bounded ordering the
largest simultaneous pair is the full sort run and its sorted output
spool. Both include the appended expressions and a copy of each sort
key, even when the executor only keeps the best few positions. Each
must fit work memory. The unbounded form filters and sorts in place,
charging only the appended expressions after filtering.

Combine reservations only across work that cannot observe the account.
If a stage cannot stay resident, restore the meter and feed the already
finalized groups through ordinary admission in creation order. The row
path also preserves the exact failure prefix of a failing expression.
Expressions with nested execution or effects keep ordinary admission.
The complete final buffer remains charged through projection, including
rows outside the window. Release it on drain, exhaustion or close.

### Measurements for resident group output

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/groupmem.tsv)
compare dbf98a0cf with dd37762b6 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and twelve measured
executions per prepared query, including cursor drain and checksums.
The table shows medians with a 1,000,000,000-byte query memory account.
The last column shows the same build with unlimited query memory.
Allocation is cumulative Go heap allocation per query.

| Query | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| Integer groups ordered by key, top ten | 6.19 | 1.67 | 3.71× | 10.40 → 2.08 | 1.68 |
| Same order over an inline projection | 6.63 | 2.17 | 3.06× | 10.73 → 2.41 | 2.18 |
| All integer groups without ordering | 6.81 | 4.06 | 1.68× | 10.90 → 6.24 | 4.06 |
| HAVING and computed rank | 10.79 | 1.78 | 6.08× | 14.74 → 2.80 | 1.68 |
| Scalar HAVING and ordering by absolute value | 8.53 | 2.27 | 3.76× | 12.92 → 2.64 | 2.25 |
| Ordering by SUM converted to text | 12.20 | 2.05 | 5.94× | 15.63 → 2.97 | 2.03 |
| Text MIN and MAX | 8.15 | 4.73 | 1.72× | 9.17 → 3.22 | 4.75 |
| Repeated AVG | 17.46 | 11.20 | 1.56× | 13.50 → 6.11 | 4.56 |
| Repeated AVG of a product | 23.41 | 12.46 | 1.88× | 17.69 → 6.10 | 5.56 |
| Mixed decimal MIN, MAX, SUM and COUNT | 29.98 | 11.30 | 2.65× | 33.38 → 7.18 | 6.64 |
| SUM and AVG through an inline projection | 11.52 | 8.22 | 1.40× | 9.92 → 4.29 | 5.07 |

All eleven queries improved in all six pairs. The whole-table control
changed by 0.1%. The unlimited scalar HAVING median rose 5.5% in the
short run. A [longer repeat](../../bench/go-row-materialization/results/2026-12-21/groupmem-check.tsv)
with 16 warmups and 256 executions per sample measured 2.071 ms before
and 2.056 ms after. All three unlimited controls in the repeat moved
by less than 1%. All 162 comparisons matched checksums and row counts.
The benchmark binary's text section grew by 4,320 bytes.

The [output trace](../../bench/go-row-materialization/results/2026-12-21/memory/output-trace.tsv)
matched the [prior trace](../../bench/go-row-materialization/results/2026-12-21/memory/decimal-trace.tsv)
on cost, logical peak, spill files and outcome in all 116 runs. At the
8,388,608-byte limit the integer top-ten query wrote zero spool rows,
down from 49,152. One byte below, it used the same 49,152 pushes and
one scratch file. Repeated decimal calls still maintain separate states
with a finite account. Materialized CTE inputs remain a separate source
of row conversion.

Run the following modes of `mise run experiment:go-executor-audit`
separately in this order — `memory-output-trace`, `groupcost-output`
and `groupcost-output-check`.

## Materialized CTE aggregates with a live memory account

A reader can keep a materialized CTE in typed blocks while paying for
the same logical copies as the [ordinary executor](memory.md#66-spill-capable-structures-and-work_mem).
Each reference pays for its scan and masked relation. On a spill-capable
host the WHERE spool must fit alongside the input spool, even without
a predicate. Readers share immutable values and own their selection
bitmaps. A rejected pass returns to ordinary admission in input order.

For a resident blocking aggregate, the key spool and the packed state
map are separate work-memory owners. Each new group contributes its key
to both. The map changes size at the end of each row, including signed
changes in exact totals and winner payloads. Both owners remain live
alongside the input until all finalized rows have entered the output
spool. A whole-table fold starts with the ordinary empty key and fresh
state. On an eager host the group entries instead give way to result
rows one at a time. In both cases the input is released before HAVING.

A resident attempt can rewind to its sealed input if a batch fails,
the table or output would spill, or a reservation would fail. The
ordinary executor then determines the exact spill or error prefix.

The optimization applies to eligible single-input aggregate readers.
Cost exhaustion ends the attempt and the statement. Filters
that could observe the account during a speculative pass retain ordinary
admission. DISTINCT, windows and joins keep their existing eligibility
rules. No shared charge, spill or ordering rule changes.

### Measurements for materialized CTE aggregates

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-21/ctemem.tsv)
compare 15d85e11d with e22601ac7 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each prepared query ran three warmups and twelve measured
executions with cursor drain. All 144 comparisons matched checksums.
Times below are medians with a 1,000,000,000-byte query memory limit.
The final column gives the new build's median with unlimited memory.
Allocated MB measures cumulative Go heap allocations per execution.

| Materialized CTE consumer | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| Integer groups ordered by key, top ten | 46.78 | 3.13 | 14.96× | 62.57 → 3.44 | 2.48 |
| HAVING and computed rank | 57.83 | 3.28 | 17.65× | 72.31 → 4.18 | 2.54 |
| Computed grouping key and rank | 63.35 | 3.57 | 17.73× | 92.74 → 4.22 | 2.95 |
| Two grouping keys | 52.54 | 4.47 | 11.75× | 71.59 → 5.72 | 3.67 |
| Computed text ordering | 61.39 | 3.66 | 16.78× | 74.40 → 5.24 | 2.86 |
| Grouped decimal AVG and SUM | 46.11 | 11.26 | 4.10× | 60.85 → 5.65 | 5.19 |
| Grouped decimal MAX and MIN | 40.44 | 6.94 | 5.83× | 56.83 → 3.65 | 4.38 |
| Text predicates with COUNT and SUM | 14.63 | 3.53 | 4.15× | 21.61 → 5.49 | 3.24 |
| Filtered integer SUM | 1.107 | 0.374 | 2.96× | 1.33 → 0.18 | 0.270 |
| Bigint SUM | 1.260 | 0.452 | 2.79× | 1.45 → 0.18 | 0.290 |

Each CTE improved in all six finite-account pairs. Under the same limit
the direct top-ten control took 2.1% less time and the mixed decimal
control took 0.8% more. With unlimited memory the largest median slowdown
was 0.8%. The benchmark binary's text section grew by 5,984 bytes.

The [previous](../../bench/go-row-materialization/results/2026-12-21/memory/output-trace.tsv)
and [current](../../bench/go-row-materialization/results/2026-12-21/memory/cte-trace.tsv)
traces agree on cost, peak bytes, spill-file count and failure status
in all 116 cases. The top-ten CTE accounts for the same 31,258,624
peak bytes and 800,137 cost units while eliminating 100,000 expanded
rows, 500,000 generic folds and 265,536 spool pushes. The filtered SUM
reduces 5,049 selected positions in batches and pushes just the empty
key and result. The CTE join still expands 10,000 rows and pushes
150,002 spool rows, making resident joins a useful next target.

Run `mise run experiment:go-executor-audit memory-cte-trace` followed
by `mise run experiment:go-executor-audit groupcost-cte`.

## Resident hash joins with a live query memory account

The [blocking join](memory.md#66-spill-capable-structures-and-work_mem)
can retain positions under a finite query memory limit. This extends
the earlier base-table, CTE and ordered join paths. The two input
spools own their masked row charges. Admit the full-width driver while
both inputs are live, then replace its narrow input. Admit the hash
table alongside the other input, including the encoded key and build
row for each non-NULL key. A decline before probing leaves both inputs
available to the ordinary join.

Each probe temporarily owns the matching build rows until ON and any
LEFT padding are complete. They can spill independently of the build
table and output. Each accepted output row pays for the full joined
width. After the join, WHERE copies survivors to a second logical
spool, even for an absent predicate. Eligible aggregates can read that
selection directly from typed blocks.

Direct ordering can keep match positions through the final window.
Account for overlap between joined and filtered rows, then the sort run
and sorted output, including every repeated key and rows outside LIMIT.
The sorted output stays charged through cursor consumption. Revert to
the row spools before evaluating WHERE if the resident upper bound
does not fit or a predicate could observe the account. At this stage, statement and
lifetime cost ceilings and EXPLAIN ANALYZE retain ordinary execution.

While an ordered join retains positions, ON requires only its own
bound inputs. Gather those columns for the recheck and leave projection
columns in their source blocks. If a match crosses the spill boundary
inside a batch, fill the remaining columns for the ordinary suffix
without repeating ON. For an unlimited account, keep the work-memory
size check and skip query reservations.
For aggregate consumers, apply the plan's existing touched-column mask
to the gather. Initialize untouched slots to NULL once. These slots
still count toward row width in each spool and in any spill replay.

### Measurements for resident hash joins under memory limits

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/joinmem.tsv)
compare 935121499 with 8a77f659d on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process used three warmups and twelve measured
executions per prepared query with cursor drain. These are medians
under a 1,000,000,000-byte query memory limit. Allocated MB measures
cumulative Go heap allocations per execution. The last column gives
the new build's median with unlimited query memory.

| Join | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| Base tables, COUNT | 13.34 | 3.34 | 4.00× | 27.71 → 3.23 | 3.16 |
| Pushed predicate | 7.70 | 2.55 | 3.02× | 15.29 → 2.37 | 2.47 |
| One materialized CTE | 13.28 | 3.31 | 4.01× | 26.82 → 3.05 | 3.11 |
| Two materialized CTEs | 13.56 | 3.36 | 4.04× | 27.82 → 3.08 | 3.10 |
| LEFT with a residual predicate | 8.74 | 2.81 | 3.11× | 15.29 → 2.37 | 2.72 |
| Decimal keys from CTEs | 10.96 | 4.01 | 2.73× | 15.32 → 2.84 | 3.28 |
| Ordered top ten | 17.12 | 3.91 | 4.38× | 36.67 → 5.65 | 3.73 |
| Full ordered result | 23.88 | 13.14 | 1.82× | 39.54 → 8.86 | 13.06 |
| Ordered with a residual predicate | 21.02 | 5.49 | 3.83× | 34.29 → 5.66 | 5.51 |
| Ordered LEFT with NULLs first | 14.62 | 3.90 | 3.75× | 25.24 → 3.45 | 3.80 |
| Ordered CTE with text keys | 27.18 | 6.08 | 4.47× | 41.13 → 8.35 | 5.78 |

All eleven joins improved in every finite-account pair. The grouped
CTE control took 0.5% longer. After restricting the gather, a
[longer unlimited comparison](../../bench/go-row-materialization/results/2026-12-22/joinmem-check.tsv)
with twelve warmups and 160 measured executions per process found
4.2–6.5% lower medians on base COUNT, ordered top ten, residual ordering
and text-key CTE ordering. All 168 comparisons matched checksums.
The benchmark binary's text section grew by 6,816 bytes.

The [baseline](../../bench/go-row-materialization/results/2026-12-21/memory/cte-trace.tsv)
and [new trace](../../bench/go-row-materialization/results/2026-12-22/join-trace.tsv)
agree on all 116 cost, peak memory, failure and spill-file observations.
Under the finite account the single-CTE COUNT avoids expanding 10,000
input rows and folds 40,000 matches in batches. Row-spool pushes fall
from 150,002 to two, while peak memory remains 13,760,000 bytes. The
ordered top ten avoids all 230,000 pushes at a peak of 20,480,000 bytes.
Both ordered DISTINCT and COUNT(DISTINCT) over materialized inputs
still expand 10,000 rows each.

Run `mise run experiment:go-executor-audit` separately with
`memory-join-trace`, `groupcost-join` and `groupcost-join-check`.

## Resident DISTINCT with a live query memory account

Direct-column SELECT DISTINCT and a single COUNT(DISTINCT column)
can use the typed membership probes under a finite account. Keep the
[existing memory schedule](memory.md#66-spill-capable-structures-and-work_mem)
for each lane. A base input admits each masked row after its scan
charge. A bounded WHERE copies survivors to a separate logical spool.
The bitmap of each materialized reader is private to that reference.

Every candidate pays for its logical key payload. Only a first
occurrence grows the set. SELECT also retains one projected row per
first occurrence, counting repeated slots and their payloads. COUNT
excludes NULL, and the bounded COUNT set additionally stores the
group ordinal and aggregate index. This set stays live through
admission of the result row. The eager group releases its membership
before admitting that row.

The bounded pass measures actual first occurrences against each
owner's work memory and their combined query memory. If either would
spill, restore the input selection and meter before ordinary insertion
in source order. For SELECT the input, set and survivor spool overlap.
The set and projected spool have equal measures, so this peak covers
the subsequent two copies of the projected rows during ordering.
The output spool stays charged through the window. Eager SELECT
transfers the window's rows to its result. An eager admission failure
must preserve the exact charge prefix including the offending key.

### Measurements for DISTINCT under memory limits

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/distmem.tsv)
compare ae1f260f6 with 9a618d224 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran eight warmups and 64 measured executions
per prepared query with cursor drain. These medians use a 1,000,000,000-byte
query memory limit. Allocated MB measures cumulative Go heap allocations
per execution. The final column gives the new build's unlimited median.

| Query | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| COUNT(DISTINCT) from a materialized CTE | 2.032 | 0.286 | 7.10× | 3.88 → 0.16 | 0.217 |
| COUNT(DISTINCT) from a base table | 1.671 | 0.206 | 8.11× | 2.86 → 0.11 | 0.201 |
| COUNT(DISTINCT) on unique integers | 2.463 | 0.501 | 4.92× | 4.49 → 0.44 | 0.482 |
| COUNT(DISTINCT) on text | 2.882 | 0.502 | 5.74× | 5.64 → 0.69 | 0.379 |
| DISTINCT then count | 1.808 | 0.298 | 6.07× | 4.10 → 0.18 | 0.219 |
| Ordered DISTINCT then count | 1.804 | 0.310 | 5.82× | 4.11 → 0.19 | 0.226 |
| Ordered DISTINCT from a materialized CTE | 1.787 | 0.298 | 6.01× | 4.08 → 0.16 | 0.222 |
| Ordered DISTINCT on unique integers, top ten | 3.206 | 0.616 | 5.21× | 7.61 → 0.57 | 0.532 |
| Ordered DISTINCT from a base table | 1.376 | 0.220 | 6.25× | 3.06 → 0.12 | 0.209 |
| Text DISTINCT then count | 2.651 | 0.508 | 5.22× | 5.91 → 0.70 | 0.378 |
| Integer and text DISTINCT then count | 3.125 | 0.770 | 4.06× | 6.48 → 0.84 | 0.611 |
| Ordered wide decimal DISTINCT then count | 3.171 | 0.533 | 5.95× | 5.94 → 0.61 | 0.513 |
| COUNT(DISTINCT) on wide decimals | 3.302 | 0.497 | 6.64× | 5.58 → 0.56 | 0.494 |
| COUNT(DISTINCT) on unique decimals | 4.296 | 0.788 | 5.45× | 7.48 → 1.14 | 0.774 |

Every listed query improved in each finite-account pair. Under the
same limit the computed DISTINCT and base join controls took 0.2%
and 0.7% longer respectively. Unlimited medians ranged from 0.8%
faster to 2.0% slower. All 192 comparisons matched checksums. The
benchmark binary's text section grew by 3,552 bytes.

The [previous](../../bench/go-row-materialization/results/2026-12-22/join-trace.tsv)
and [current](../../bench/go-row-materialization/results/2026-12-22/distinct-trace.tsv)
traces agree on cost, peak memory, failure status and spill-file count
in all 116 cases. Both CTE queries avoid expanding 10,000 input rows
and retain a peak charge of 2,880,000 bytes. Ordered DISTINCT removes
all 20,204 row-spool pushes. COUNT(DISTINCT) reduces 20,002 pushes
to the empty group key and result row.

Computed keys, mixed aggregates, DISTINCT ON, streaming scans and
simultaneous cost ceilings retain their existing paths. Among the
finite-account controls, ROW_NUMBER with matching output order still
expands 10,000 input rows.

Run `mise run experiment:go-executor-audit memory-distinct-trace` followed
by `mise run experiment:go-executor-audit groupcost-distinct`.

## ROW_NUMBER with a live query memory account

Over an owned typed input, finish WHERE and release rejected rows at
the input width. Follow [window partition accounting](memory.md) even
when the final sort can reuse the window order. Charge each partition
at first sight after its key cost, including one empty key for a
nonempty unpartitioned input. Keep those entries live through admission
of one fixed-width result per survivor, after all window work. A failed
bulk admission must reproduce the exact prefix that fits.

Release the partition table before the final ORDER BY. Both a reused
permutation and a fresh typed sort retain the entire extended input
through emission. The planner excludes windows from top-K selection.
OFFSET and LIMIT restrict only projection. Each reader has a private result
column and leaves the CTE's width and charge unchanged.

### Measurements for ROW_NUMBER under memory limits

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/winmem.tsv)
compare 03b183248 with 5369465e6 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process used eight warmups and 64 measured executions
per prepared query, including cursor drain. Each window reads 10,000 rows
from a materialized CTE and returns ten. Medians below use a 1,000,000,000-byte
query memory limit. Allocated MB measures cumulative Go heap allocations
per execution. The last column gives the new build's unlimited median.

| Window and output | Before ms | After ms | Speedup | Allocated MB before → after | Unlimited ms |
|---|---:|---:|---:|---:|---:|
| Matching orders on value and ID | 3.786 | 0.432 | 8.77× | 3.70 → 0.36 | 0.370 |
| Different final order | 2.451 | 0.517 | 4.74× | 3.70 → 0.45 | 0.454 |
| Nullable partition keys | 1.879 | 0.674 | 2.79× | 3.97 → 0.59 | 0.606 |
| Matching orders on presorted ID | 1.500 | 0.336 | 4.47× | 3.69 → 0.35 | 0.269 |

Each listed case improved in all six pairs with the limit enabled.
Unlimited medians for those cases changed by −1.3% to +0.4%. The
finite-account sort without a window took 1.9% longer overall and ran faster in three
of six pairs. The DISTINCT and window spool controls changed by less
than 1%. The primary-key prefix shortcut took about three microseconds,
too short to attribute its variation to this change. Checksums agreed
in all 96 comparisons. The benchmark binary's text section shrank by
1,568 bytes.

The [previous](../../bench/go-row-materialization/results/2026-12-22/distinct-trace.tsv)
and [current](../../bench/go-row-materialization/results/2026-12-22/window-trace.tsv)
traces match on cost, peak memory, failure status and spill-file count
for all 116 cases. The matching-order query still costs 40,015 units
and peaks at 2,241,280 charged bytes. It eliminates 10,000 conversions
through `typedBlock.row`, bringing that counter to zero across all 29
finite-account queries. This counter covers expansion of owned blocks
only. Other forms of row construction and spooling remain.

Run `mise run experiment:go-executor-audit memory-window-trace` followed
by `mise run experiment:go-executor-audit groupcost-window`.

## Materialized CTE aggregates under cost ceilings

Use the completed CTE as the replay boundary for a single aggregate
reader. The producer and the reference's ordered scan are outside
the attempt. Keep the [cost contract](cost.md#61-the-columnar-lanes-under-a-ceiling)
for statement and lifetime ceilings, including when a query memory
account is active. Check the meter at least once per input batch.

Debit a completed predicate or fold batch directly. Propagate a cost failure.
If an expression trap or admission failure requires ordered execution, discard the
tentative state and restore the meter. HAVING and ordering can similarly resume
from finalized groups before the first output row. Never replay cancellation, host
effects or published results. Preserve spill ownership and lazy projection.

The next section covers DISTINCT and window readers. Expressions that cannot be safely replayed keep the ordinary reader.
[Inline pipelines](#inline-pipelines-with-both-limits) check each batch
before advancing their input.

### Measurements for materialized CTE aggregates under cost ceilings

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/ctecost.tsv)
compare af0f303ff with 21e01735c on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Times are medians in milliseconds for warmed, prepared
file-backed queries with complete cursor drain. Each process ran two
warmups and seven measured executions per setting, or three and 25 for
the smaller numeric sum. The statement ceiling is one billion units.
The combined setting adds a one billion byte query memory limit.
Allocated MB measures cumulative Go allocation traffic per execution.

| Materialized input | Cost only, ms before → after | Both, ms before → after | Speedup with both | Allocated MB with both, before → after |
|---|---:|---:|---:|---:|
| Grouped integers, ordered LIMIT | 39.936 → 2.663 | 46.655 → 3.437 | 13.57× | 62.57 → 3.44 |
| HAVING and computed order | 50.286 → 2.818 | 60.218 → 3.517 | 17.12× | 72.31 → 4.18 |
| Computed grouping key | 55.524 → 3.218 | 64.761 → 3.923 | 16.51× | 92.74 → 4.22 |
| Computed text order | 53.509 → 3.252 | 60.338 → 3.929 | 15.36× | 74.40 → 5.24 |
| Decimal AVG and SUM | 34.313 → 7.116 | 46.347 → 11.756 | 3.94× | 60.85 → 5.65 |
| Filtered numeric sum | 1.361 → 0.309 | 1.688 → 0.375 | 4.50× | 3.17 → 0.18 |
| Computed text filter | 14.808 → 3.226 | 15.875 → 3.593 | 4.42× | 25.18 → 5.49 |

Each CTE query improved in every pair with a cost ceiling. CTE medians
with default settings or memory alone moved less than 2.5%. The
direct-table integer grouping control initially looked 6–10% slower
with a memory account. [Longer repeats](../../bench/go-row-materialization/results/2026-12-22/ctecost-check.tsv)
with 12 warmups and 160 executions per process put all four settings
within 0.2% of baseline. All 192 survey and 24 longer pairs matched
checksums. The benchmark binary's text section shrank by 480 bytes.

The [counter run](../../bench/go-row-materialization/results/2026-12-22/ctecost-trace.tsv)
compares each query at default settings, with each limit separately
and with both. Costs agree across settings and in the 12 cases shared
with the [previous trace](../../bench/go-row-materialization/results/2026-12-22/review/trace.tsv).
The grouped integer query with both limits keeps 16,384 typed results
and costs 800,137 units. It eliminates 100,000 input expansions,
500,000 ordinary folds and 265,536 row-spool pushes. The trace omits
counters that stay zero throughout, including input row expansion,
ordinary aggregate folds and spill-file creation.

Run `mise run experiment:go-executor-audit review-limits-cte-trace`
followed by the `review-limits-cte` and `review-limits-cte-check` modes.

## Accounting for readers of materialized CTEs

Treat a statement with **both** a cost ceiling and a query memory limit
as the primary performance case. Statement and lifetime work already
accrue with no ceiling. Keep zero's unlimited semantics and use finite
limits in performance tests so the tests actually exercise enforcement.
The [cost](cost.md#61-the-columnar-lanes-under-a-ceiling) and
[memory](memory.md) schedules remain shared across cores.

A completed CTE gives each reader a stable input. Charge whole runs of
scan steps up to the next cancellation poll or cost boundary. Reserve
the reference's masked bytes together when they fit. Otherwise admit
in row order so a rejection preserves the exact peak. Keep eligible
readers on those columns with either or both limits active. A dense
projection into another relation can share whole blocks when its
output charges fit. Count repeated columns in its byte reservation.
Otherwise preserve ordered per-row checks.

For direct DISTINCT and COUNT(DISTINCT), charge every candidate in
source order, including duplicates. COUNT charges accumulation even
for NULL. Check nonempty hash keys before membership and preserve
component order at a crossing. When a blocking attempt defers memory
admission, restore the original selection and replay from the filtered
input on a spill. A cost failure publishes the peak of the admitted prefix.
The completed result of a direct DISTINCT derived table gives its
consumer the same replay boundary. Run the producer once, charge its
result to the parent and keep the surviving tuples in typed blocks.
For ROW_NUMBER, charge partition keys before admitting each partition
and order keys before sorting. Charge fixed runs of results with the
same boundary checks as the scan. Reusing the permutation still owes the
second order's key charges. Keep output checks on the cursor pull.

### Measurements for materialized CTE readers

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/distcost.tsv)
compare 04ce8743e with 9340facaf on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran five warmups and 40 measured executions
per prepared, file-backed query with complete cursor drain. Both builds
used a statement ceiling of one billion units and a query memory limit
of one billion bytes for the primary comparison. Times are medians in
milliseconds. The last two columns compare the new build with neither
limit against the same build with both. Ratios use unrounded medians.

| Query | Both before | Both after | Speedup | Unlimited after | Overhead of both |
|---|---:|---:|---:|---:|---:|
| Integer COUNT(DISTINCT) | 2.159 | 0.255 | 8.47× | 0.201 | 26.8% |
| Text COUNT(DISTINCT) | 2.951 | 0.504 | 5.85× | 0.368 | 37.0% |
| Ordered SELECT DISTINCT | 1.843 | 0.274 | 6.73× | 0.215 | 27.5% |
| Count distinct integer/text pairs | 3.344 | 0.700 | 4.77× | 0.613 | 14.2% |
| ROW_NUMBER, matching order | 4.246 | 0.406 | 10.45× | 0.349 | 16.5% |
| ROW_NUMBER, partitioned | 1.936 | 0.635 | 3.05× | 0.587 | 8.2% |
| ROW_NUMBER, different final order | 2.488 | 0.486 | 5.12× | 0.434 | 11.8% |
| Ordered projection, first ten | 0.922 | 0.250 | 3.69× | 0.205 | 22.1% |
| Mixed projection with OFFSET | 22.013 | 8.105 | 2.72× | 7.421 | 9.2% |
| Materialized sum | 0.368 | 0.317 | 1.16× | 0.280 | 13.4% |
| Filtered materialized sum | 0.376 | 0.324 | 1.16× | 0.277 | 17.0% |

Across these eleven selected cases, the median ratio of both limits to
unlimited fell from 5.21× to 1.16×. On the new build the median overhead
was 3.6% with cost alone, 11.2% with memory alone and 16.5% with both.
These ratios weight each query equally. Integer COUNT(DISTINCT) allocations
with both limits fell from 3.88 to 0.16 MB per query and matching-order
ROW_NUMBER from 3.70 to 0.36 MB. The benchmark binary's text section
grew by 2,816 bytes. All 264 paired comparisons matched checksums.

The [counter run](../../bench/go-row-materialization/results/2026-12-22/distcost-trace.tsv)
checks all four settings for equal cost, zero input block row expansions
and use of the expected DISTINCT and window operators. It omits counters
that stay zero. All twelve costs shared with the
[earlier review](../../bench/go-row-materialization/results/2026-12-22/review/trace.tsv)
match. Under both limits the outer count of distinct pairs now consumes
408 positions in batches. Text COUNT(DISTINCT) has the largest remaining
gap. With a cost ceiling it makes 25,003 calls to Charge versus 15,043
without one because it interleaves accumulation and variable payload
charges. Both executions accrue 480,008 units.

Run `mise run experiment:go-executor-audit review-limits-readers-trace`
followed by `mise run experiment:go-executor-audit review-limits-readers`.

## Resident hash joins with both limits

Use the same resident two-input hash join with statement and session
ceilings as with query memory limits alone. Evaluate performance with
both limits active. The purpose of accounting is to bound untrusted work.
Prefer a check for a bounded run of cheap operations when the remaining
budget covers it. Retain individual checks for work whose cost can grow
with the input, including arbitrary-precision arithmetic. The shared
[hash join schedule](cost.md#3-accrual-rules-the-cross-core-determinism-contract) and [spill rules](memory.md)
still determine the cost and memory visible on success and failure.

A packed scan can settle a safe prefix together. Charge the build in key
order, including NULL components. Reconstruct the ordinary admission
prefix if a ceiling interrupts the build. Check collisions before ON,
preserving the candidate spool's own spill boundary. A native ON batch
that can reach either ceiling runs in order from its first candidate.
Earlier output and LEFT match state stay committed.

Positions carry the size of the sort keys as well as the decorated run.
Charge those keys together when the remaining budget covers them.
At a crossing, stop on the exact key and account for only the complete
rows admitted to the sorter. Direct output still owes the projection
entry check on each cursor pull.

### Measurements for resident hash joins with both limits

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/joincost.tsv)
compare c907136b4 with d04216aaa on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and ten measured executions
per prepared file-backed query with complete cursor drain. Both builds
used a one billion unit statement ceiling and a one billion byte query
memory limit for the primary comparison. Times are medians in milliseconds.
The last column compares both limits with unlimited execution on the new
build. Ratios use unrounded medians.

| Query | Both before | Both after | Speedup | Unlimited after | Overhead of both |
|---|---:|---:|---:|---:|---:|
| Base tables, COUNT | 13.729 | 3.368 | 4.08× | 3.194 | 5.4% |
| Pushed predicate | 8.060 | 2.622 | 3.07× | 2.467 | 6.3% |
| One materialized CTE | 13.410 | 3.372 | 3.98× | 3.062 | 10.1% |
| Two materialized CTEs | 14.008 | 3.338 | 4.20× | 3.098 | 7.7% |
| LEFT with a residual predicate | 9.055 | 2.974 | 3.04× | 2.723 | 9.2% |
| Decimal keys from CTEs | 11.002 | 3.926 | 2.80× | 3.352 | 17.1% |
| SUM over matches | 13.587 | 3.451 | 3.94× | 3.296 | 4.7% |
| Group and order matches | 15.545 | 3.554 | 4.37× | 3.326 | 6.9% |
| Ordered top ten | 17.751 | 3.687 | 4.82× | 3.546 | 4.0% |
| Full ordered result | 25.157 | 13.147 | 1.91× | 12.856 | 2.3% |
| Ordered with a residual predicate | 21.876 | 5.362 | 4.08× | 4.983 | 7.6% |
| Ordered LEFT with NULLs first | 15.391 | 3.924 | 3.92× | 3.773 | 4.0% |
| Ordered CTE with text keys | 28.436 | 6.036 | 4.71× | 5.669 | 6.5% |

All 13 joins improved in all six pairs with both limits. The unweighted
median time ratio against unlimited execution fell from 4.18× to 1.065×.
On the new build, median overhead was 2.1% for cost alone, 4.3% for
memory alone and 6.5% for both. The largest gap was the decimal query.
Memory alone took 3.870 ms, close to the 3.926 ms with both limits.
Investigate the memory measurements before changing CPU checkpoints
for that case. The separate numeric sum control took 0.308 ms before
and 0.306 ms after with both limits. All 336 paired comparisons matched
checksums. The benchmark binary's text section grew by 2,432 bytes.

The [counter run](../../bench/go-row-materialization/results/2026-12-22/joincost-trace.tsv)
checks identical costs across settings, resident execution for every
join, and retention of match positions for the five ordered variants.
Compared with the [previous review](../../bench/go-row-materialization/results/2026-12-22/review/trace.tsv),
the ordered top ten with both limits still charges 460,025 units.
Calls to Charge fell from 200,012 to 40,098 and row-spool pushes from
230,000 to zero. Allocations fell from 36.67 to 5.65 MB per execution.
The COUNT query charges 500,016 units, makes 40,246 calls to Charge
and consumes all 40,000 matches in batches. The trace counts calls
to guardLimits and headroom separately. Neither count measures CPU
time. Counters that stay zero throughout are omitted.

The measurements support retaining the current shared checkpoints for
these joins. If another operator needs a coarser schedule, first bound
the maximum work between checks, including variable-size inputs and
fan-out. Specify the crossing, error precedence and session charge in
[cost.md](cost.md) and test all three cores together. For cheap fixed
work the executor can already settle a whole run with one budget check.

Run `mise run experiment:go-executor-audit review-limits-joins-trace`
followed by `mise run experiment:go-executor-audit review-limits-joins`.

## Inline pipelines with both limits

Run eligible inline chains in batches under statement and lifetime cost
ceilings, including with a live query memory account. The unit of speculation
is one packed leaf window of at most 256 rows, capped by each producer's
remaining demand. Public cursor pulls remain lazy. This implements the
[existing pipeline checkpoints](cost.md#chains-of-inline-relations) without
changing their observable order.

Take the smaller remaining cost budget. Subtract the scan, each link's
actual filter and projection charges, and the consumer's key, hash and fold
work before advancing any input window. Stage text winners and exact running
totals privately, checking decimal work before each addition. An exhausted
checkpoint ends execution. A trap or memory or spill boundary can require
ordered pulls from the first row of a speculative batch. Only committed groups and totals survive.
Completed groups can replay HAVING and ordering from the finalized output.
For each run of up to 256 cancellation steps the meter can advance the
sampling counter once and poll if the run includes the sampling point.
No additional limit setting or separate unmetered executor is needed.

Owned output rows have positive, cumulative reservations. Admit the batch
once at its total size, counting repeated text and decimal payloads separately.
Grouped state can shrink, so it still needs the peak within the batch and
the separate end-of-row spill check. Neither case requires a second scan
of previously committed input.

### Measurements for inline pipelines with both limits

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/pipecost.tsv)
compare 74cf3bc1d with 1e0a2a157 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and ten measured executions
per prepared file-backed query, draining the cursor. Times are medians in
milliseconds. Both limits were set to one billion in their respective
units. The unlimited column measures the new build with both limits unset.

| Workload | Both before | Both after | Speedup | Unlimited |
|---|---:|---:|---:|---:|
| Numeric reduction through two derived tables | 6.661 | 0.924 | 7.21× | 0.924 |
| Group by 64 keys after chained windows | 9.277 | 1.723 | 5.38× | 1.727 |
| Reverse floating-point chain | 12.526 | 1.871 | 6.69× | 1.838 |
| Materialize the middle stage before grouping | 12.910 | 7.896 | 1.64× | 2.448 |
| Grouped text MIN and MAX | 27.617 | 5.865 | 4.71× | 6.213 |
| Text keys | 25.971 | 4.855 | 5.35× | 4.847 |
| Text and integer keys | 19.769 | 4.297 | 4.60× | 4.591 |
| Plain text comparison | 16.725 | 3.116 | 5.37× | 3.080 |
| Computed decimal SUM | 1.482 | 0.394 | 3.76× | 0.403 |
| Grouped decimal SUM and AVG | 26.519 | 8.065 | 3.29× | 5.149 |
| Two readers of a materialized pipeline | 1.114 | 0.301 | 3.70× | 0.256 |

With both limits, all eleven workloads improved in every pair. The
unweighted median ratio to unlimited time fell from 5.10× to 1.002×.
The median speedup was 4.71×. Two controls with both limits changed
little. Lazy LIMIT took 34 µs on both builds and the independent
numeric SUM went from 308 to 314 µs. All 312 checksum comparisons
matched. The benchmark binary's text section grew by 672 bytes.
Some other settings were slower. The composite text key took 8.9%
longer without limits and 7.1% longer with memory alone, with split
pair results. Text extrema took 6.3% longer with memory alone and
slowed in five pairs.

The [counter run](../../bench/go-row-materialization/results/2026-12-22/pipecost-trace.tsv)
checks equal cost in all four settings and confirms that each of the
eleven producers committed batches without ordered pulls. The lazy
control still pulls exactly 150 inputs for LIMIT 100 OFFSET 50. The
numeric reduction processes 46,212 survivors in 431 scan batches and
charges 677,490 units. Compared with the [earlier review](../../bench/go-row-materialization/results/2026-12-22/review/trace.tsv),
calls to Charge fell from 677,276 to 864. The counters include local
meters used for variable-cost probes. They omit counters that stay zero.

Two remaining costs stand out. When a CTE is materialized halfway
through a chain, the producer runs 367 batches in all modes. With both
limits, the derived table above that boundary still sends 25,312 rows
through 101,248 individual aggregate folds, with 50,880 spool pushes.
Investigate typed readers over that completed projection separately
from the streaming producer. Grouped decimal SUM and AVG retain all
16,384 groups in typed output and allocations fall from 41.76 to 4.29 MB
per execution. They still stage separate exact totals to preserve each
logical prefix. This is the next place to measure sharing under limits.

Run `mise run experiment:go-executor-audit review-limits-pipeline-trace`
followed by `mise run experiment:go-executor-audit review-limits-pipeline`.

## Derived projections above materialized CTEs

A non-lateral chain of filter and projection SELECTs over a materialized
CTE has a completed input even when the CTE is several levels down.
Follow these single-input projections through derived tables and inline
CTE references when deciding if a metered reader can use owned blocks.
Stop at barriers. A direct DISTINCT remains independently eligible.
The streaming decision still comes first. Do not turn a streaming base
scan into a completed input to enable this optimization.

Each projection runs once in its existing frame, with its own window,
cost and admission. The parent charges the completed body and releases
untouched payload bytes under its own column mask, as required by
[memory.md](memory.md#5-q1-rows). A consumer can retry its
filter, grouping or ordering over the owned output without reopening
the producer. A materializing projection can commit selected rows of
a block together when their cost and cumulative payload fit. On a
possible crossing, evaluate that block in order. Lazy cursor pulls
still expose one result at a time.

### Measurements for derived projections

[Six alternating pairs](../../bench/go-row-materialization/results/2026-12-22/derivedcost.tsv)
compare c424eb152 with 9e31c7e74 on Linux amd64, CPU 0, Go 1.28rc1,
cgo disabled. Each process ran three warmups and ten measured executions
of each prepared, file-backed query with complete cursor drain. Both
limits were one billion in their respective units. Times are medians
in milliseconds. Allocations are MB per execution with both limits.

| Workload | Both before | Both after | Speedup | Unlimited after | MB before → after |
|---|---:|---:|---:|---:|---:|
| Materialize the middle stage before grouping | 8.563 | 2.072 | 4.13× | 2.101 | 9.66 → 0.99 |
| Materialize the middle stage with text keys | 27.149 | 7.899 | 3.44× | 7.439 | 27.04 → 2.50 |
| Two derived projections, HAVING and top ten | 69.081 | 5.207 | 13.27× | 4.625 | 91.97 → 6.16 |
| Computed decimal SUM and AVG | 45.994 | 12.792 | 3.60× | 6.892 | 55.06 → 7.66 |
| COUNT(DISTINCT) on filtered text | 1.389 | 0.601 | 2.31× | 0.479 | 2.18 → 0.93 |

Each improved in all six pairs with both limits. The median speedup
was 3.60×. The three controls with both limits were within 5.4% of
their previous medians. All 192 checksum comparisons matched. The
benchmark executable's text section grew by 1,376 bytes.

The [counter run](../../bench/go-row-materialization/results/2026-12-22/derivedcost-trace.tsv)
verified equal costs across the four settings and no expansion via
`typedBlock.row` for the five derived queries. The [previous run](../../bench/go-row-materialization/results/2026-12-22/pipecost-trace.tsv)
counted 101,248 individual aggregate folds, 50,880 spool pushes and
152,455 calls to Charge for the first query. Those counts are now 128,
192 and 831. All 25,312 inputs reach typed grouping. Both versions
charge 890,636 units. Counters that remain zero throughout are omitted.

Decimal aggregation is still 85.6% slower with both limits than with
neither. Memory alone took 12.502 ms and cost alone took 8.434 ms.
Measure the separate costs of retaining logical prefixes and sharing
exact totals before proposing any change to the shared schedule.

Run `mise run experiment:go-executor-audit review-limits-derived-trace`
followed by `mise run experiment:go-executor-audit review-limits-derived`.

## Proposed transition from the Go experiment

Close the exploratory Go phase after the derived projection work. The
[eight original steps](#work-sequence-and-acceptance-criteria) are
implemented. The [executor reviews](../../bench/go-row-materialization/results/2026-12-22/review/report.md)
and the measurements above support preserving native columns across
operators, including when limits are enabled. Keep fixing correctness
issues and measured regressions. Additional Go specializations can wait
until other cores have exercised the design.

**Integrate the current work first.** Reconcile with current master,
review the shared spec and corpus changes against all three cores,
and run `mise run ci` on the integrated revision. Fast-forward only
after it passes. The shared [streaming rules](cost.md#chains-of-inline-relations)
are already implemented in all three cores. [Layout classes §7.6](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
allows different internal kernels. There is no requirement for identical
performance or physical execution to integrate a conforming change.

**Port one workload at a time in Rust and TypeScript.** Both already
have columnar scan and aggregate code. Their inline pipelines still
pass rows between stages. Start with a baseline of the same queries
on all cores, with both limits enabled. Include a point lookup, tiny
LIMIT, empty selection, mixed projection and forced spill as controls.
Track rows expanded, input batches, spills, peak charged memory, costs
and execution time. Compare each core to its own baseline.

1. Feed a nullable integer predicate and product through a derived
   projection into SUM and COUNT. Repeat with a single-use inline CTE.
   Exercise borrowed input, selected positions, NULL masks, ordered
   overflow and demand. Start with safe Rust slices and TypeScript
   typed arrays. Preserve exact integers beyond the JavaScript safe
   integer range. Evaluate hardware SIMD independently where it helps.
2. Cross a materialized CTE with owned blocks and independent readers.
   Add GROUP BY through finalization and top-K, including text payload
   ownership and decimal prefix accounting. Test the same queries with
   thresholds just below, at and above successful cost and peak memory.
3. Use the measured conversion counts to prioritize remaining joins,
   DISTINCT, windows, membership and set operations. Retain row evaluation
   for unsupported shapes. Require a demonstrated gain before copying a
   specialized kernel. Land independently verified changes incrementally.

Use the [shared contract](spec-tiers.md) throughout. For an internal
optimization compare the ordinary and optimized paths within each core
and use the shared corpus and NoREC across cores. For a change to an
observable checkpoint, specify the bound on unpaid work, which error
wins and what a failed statement charges. Update the spec, fixtures
and all three implementations together. A common batch boundary can
simplify those changes while allowing each core to choose its own
physical width. Keep checks before expensive variable-size work and
before enlarging retained state. The physical batch size need not become
part of the SQL contract.

## First Rust and TypeScript port

Start at the existing [inline aggregate](cost.md#whole-table-aggregation-across-one-inline-relation)
boundary. Bind one integer projection over an ascending scan, optionally
filtering the source and the projected column against integer constants.
Use the resolved integer range for addition, subtraction and multiplication.
A nullable projected column can feed COUNT(*), COUNT(column) and integer
SUM together. Preserve NULLs independently of selection. Keep the ordinary
group reservation, accumulator finalization, HAVING and result window.

Borrow a bounded range of the current leaf and stage projected values in
reusable native storage. Commit its cursor position, cost, profile and
accumulators together. On an unsupported representation, arithmetic trap
or possible ceiling crossing, leave the range untouched and resume the
existing ordered pull at its first row. Do not replay committed batches.
TypeScript can use exact safe integers for slots and bounded partial sums
while keeping the running total in bigint. Check every prefix against the
SQL accumulator range even if the final sum fits. The separate
[exact integer totals](aggregates.md#multiple-exact-integer-totals)
for bigint SUM and integer AVG may also consume these windows.

## Owned integer CTEs in Rust and TypeScript

A materialized SELECT over one base scan can write its integer
outputs into statement-owned, nullable column blocks. A scan supplying
primary-key order can do so in either direction. Choose positions in
scan order before applying the producer's window. Bind the same
integer comparisons and checked projections as the inline path. Finish
the entire body before publishing its buffer. Compact selected positions
in source order, copy the integers, and retain no page or producer
scratch. Each reader starts at the first block and owns its selection
and accumulators. A reader requiring rows converts just its own reference.
Nested WITH scopes borrow the same immutable blocks.

Keep [CTE scan costs](cost.md) and [memory lifetimes](memory.md) identical
to row execution. Charge computed outputs as streaming results. For a
bare column gather, also charge its distinct gathered lanes through the
end of emission. For an eager scan, account for the whole input and
then the survivors alongside the result. Charge each reference's full scan before admitting its
logical copy, including untouched slots. In a resident blocking aggregate,
the input and filtered spool charges overlap, then the filtered input
overlaps the group map, empty key and final group row. On an eager host
the survivors instead overlap the ordinary group entry and synthetic
row. The original CTE charge stays live until WITH exits.

Limit speculation to discard-safe integer operations. A declined body
or reader restores its own meter and peak before normal execution. A
reader never reruns the producer. Use the existing bounded operators
when a spool or map would spill. Keep the ordinary EXPLAIN ANALYZE path
and retain all shared cost, ordering, error and spill rules.

The Rust direct-aggregate and resident grouping controls still evaluate
expressions over scratch rows. Read an integer or NULL from a borrowed
slot by constructing its value directly. This avoids dispatch through
the full owned-value clone implementation for these two common cases.
Keep the expression guard, deferred-value handling and all other
ownership rules unchanged.

Both writers also accept one [limited inline input](cost.md#limit-across-one-inline-relation).
Keep the inner and outer windows independent. Store each demanded inner
projection in bounded scratch before applying the consumer predicate,
including projected columns the consumer discards. Stop inside the leaf
as soon as either limit is satisfied. Only the final CTE rows stay charged.
Decline before opening the scan for zero limits so the ordinary pull
retains the two different setup rules.

### Integer chains and grouping in Rust and TypeScript

Carry nullable integer slots across successive projections. Each stage
owns its predicate and window counters. Evaluate all demanded columns
before testing the next stage, including columns dropped later. Stop at
the first exhausted inline window even inside a leaf. A materialized
reference still scans its full buffer. A projection over that reference
keeps its eager filter and result lifetimes.

An integer consumer can project computed keys and operands after its
residual filter, including above a derived projection on a materialized
CTE. Bind the expressions to the immediate input. For a sequence of
arithmetic operations, retain the resolved width and check the result of
every intermediate operation. Count the expression work once at its
ordinary evaluation site. Preserve the input row's logical width through
the filter and charge one additional value for each computed group key
in the decorated row. The private arithmetic slots do not introduce an
extra intermediate SELECT or another CTE scan.

For one integer key (including NULL), locate the group once per surviving
row and update COUNT, SUM of narrow integers, MIN and MAX together in
input order. Keep creation order separately from lookup. Whole-table
folds start with one empty group. Box only the final synthetic rows and
use ordinary HAVING, ordering and emission.

Use [the existing charges](memory.md). For a
resident materialized reader the sizes of all overlapping phases grow
monotonically with the counts of accepted rows and groups. Reserve the
largest phase reached so far, including the key spool and output overlap
on a bounded host. For an inline fold reserve only the group state during
accumulation. Keep speculation to pure fixed-cost expressions, check
headroom in bounded batches and restore the attempted fold before ordinary
execution on a trap, representation miss or spill. Stop on a cost error. Never rebuild
the materialized producer. EXPLAIN ANALYZE keeps its existing attribution.

### Floating-point operands across intermediate results

A grouped reader can combine integer and floating-point columns from
an inline projection or a materialized CTE. Keep the resolved floating
width through each projection and in the group state. A reader of owned
columns borrows immutable blocks. Distinguish NULL from every IEEE value,
including NaN and negative zero. A projection can expose the same column
more than once. Outputs with identical inputs, filters, order and width
can share a typed fold as on [packed leaves](packed-leaf.md) while
retaining independent result types and finalization.

Use the existing [floating-point rules](float.md) for each operand.
Evaluate in producer order, including any window on the producer. Keep
the width-specific running sum, non-NULL count and special-value flags.
Round a real addition to binary32 at each step. Resolve finite overflow
and special values at the ordinary finalization point. MIN and MAX use
SQL total order and preserve the first equal representative. Use the
same group for neighboring integer aggregates. Only produce SQL values
for the output groups when the reader can complete on typed columns.

Bind filters on projected values to the current stage. A comparison
with a floating-point constant uses SQL total order, including equality
of signed zeros and the position of NaN. Preserve the input width until
the comparison promotes it, and charge the comparison even for NULL.
When every aggregate uses integer state, the reader can bind the integer
update loop once per query. Independent, non-throwing updates may run by
column. Keep per-group input order and observable error order.

Retain the logical costs, cardinalities, spool lifetimes and group
reservations of the plan. Keep bounded checkpoints under both ceilings.
Use the existing ordered path for unsupported operands, SQL traps or
spills, retaining an already materialized producer. Native capture reports
the route that completes the fold.

### Text in Rust and TypeScript inline chains

Extend the [integer chain](#integer-chains-and-grouping-in-rust-and-typescript)
with nullable text columns. A bare projection or rename forwards the
source slot through any number of inline stages. Borrow the current
leaf's validated UTF-8 during the fold. Only a new extrema winner needs
owned storage. Keep empty strings distinct from NULL. Scan batches in
primary-key order in either direction, including the order within a leaf.

Apply the planned residual predicate at each stage. Preserve left-to-right
short-circuit charges, including the top-level WHERE rule for AND. Accept
default-order comparisons with literals and simple literal LIKE prefixes.
Compare UTF-8 bytes, charge comparisons using Unicode code points, and
measure retained winners in bytes. Count a separate comparison for each
extremum with a current winner. In the bounded group table apply each
winner's size change in aggregate order, including decreases, before
checking the end-of-row spill condition. The [existing accounting](memory.md)
for whole folds and unbounded groups stays unchanged.

Use the ordered evaluator for collated extrema, unsupported patterns,
deferred or compressed text and any attempted fold that could hit an
error, limit or handover. The [ceiling rules](cost.md#61-the-columnar-lanes-under-a-ceiling)
apply to the entire attempt.

### Fixed decimals in Rust and TypeScript inline chains

Carry an exact signed coefficient and a statically known display scale
through inline projections. Normalize negative storage scales on read.
For addition and subtraction align coefficients to the larger scale.
For multiplication add the scales. An integer input has scale zero.
Keep zeros at the result scale and NULL separate. Restrict speculation
to bounded operands and intermediates as in [cost §6.1](cost.md#61-the-columnar-lanes-under-a-ceiling).
On a width miss, replay the pure chain with the ordinary decimal evaluator.
An implementation width miss is never a SQL overflow.

For each group, SUM and AVG over the same slot can share the exact total
and non-NULL count. Preserve the accumulator's initial scale zero, charge
each logical addition against the pre-update total, and apply each
logical payload change in aggregate order, including shrinkage after
cancellation. Only finalize AVG by division, using the existing
[decimal rules](decimal.md). Keep the ordinary group output and ordering
boundary, including its spill and memory charges.

### Resident group output in Rust and TypeScript inline chains

Use the [resident group result](#resident-group-results) rules after a
typed chain or owned reader has finished a single integer grouping set.
Finalize every group in creation order and every aggregate in slot order,
including hidden aggregates and groups outside LIMIT. Retain nullable
integer, UTF-8 and exact decimal columns. Each AVG keeps its own result
scale. For direct sort slots, including references appended as order
expressions, compare the columns in key order with explicit NULL placement.
Use creation ordinal as the last tie breaker. Select the prefix through
OFFSET + LIMIT for small windows. Box only the rows pulled from the
window, leaving projection and row charges with the cursor.

For a [bounded sort](memory.md#661-the-bounded-group-table), the largest
resident phase holds a full sorter run and a full output spool. Count all
logical rows, appended expressions and key copies, even when represented
by positions. Retain the output charge through emission. Without a sort,
retain just the group rows. An eager sort only retains the group rows and
appended expressions. Charge variable-width keys on all input groups.
Use the ordinary stages for collation, a potential spill, a failed
admission or a key charge that could reach a ceiling.

### HAVING and computed keys in Rust and TypeScript inline chains

Apply [resident output accounting](#resident-group-output-with-a-live-query-memory-account)
to the finalized columns. Evaluate HAVING in group creation order, then
compute order expressions for surviving positions in that order, left to
right within each position. Even LIMIT 0 owes both stages. Reuse scratch
slots for the referenced columns of each stage and the ordinary scalar
evaluator for SQL semantics. Store computed integer, exact decimal and
text keys in typed columns. Preserve original ordinals on ties.

The bounded HAVING peak includes the input spool and the survivor spool.
Check the complete input against work memory even if few groups survive.
Count every appended expression and sort-key copy over survivors, including
variable payloads. Check growth as keys are computed. The eager peak is
the larger of the original rows and the extended survivors. Keep the
result charge through cursor emission.

Only speculate on discardable expressions without nested execution or
host calls. On a declined attempt restore the meter and give the intact
finalized groups to ordinary HAVING and sorting. This preserves spill and
error precedence without rescanning inputs or repeating finalization.
Cancellation propagates immediately. Projection remains lazy.

### Retained text accounting

A completed block of owned text spans may retain the exact payload total
for each column. Use that total only when measuring every row of the
column. For a partial selection measure the selected spans. Contiguous
values may share an owned backing buffer, with the same NULL bits,
logical byte lengths and admission charges as separate copies. Avoid
holding borrowed pages or mutable scratch across producer windows.

### Division in computed group keys

For integer division by a known nonzero constant, a batch can select
the arithmetic operation and result width once. Produce the same
truncation toward zero as the scalar operation. Prove the result fits
or retain the checked path, especially for the minimum integer divided
by negative one. Keep the active mask, NULLs and expression charges.
A reduction over the source may reuse its decoded values while the
window is borrowed.

#### Direct integer buckets and shared inputs

For a grouped base scan, a quotient or remainder of a stored integer by
a constant can feed group lookup directly from a decoded window. Reuse
that same input for aggregate arguments, including when it is also used
in another key. Preserve signed truncation, NULL buckets, and a separate
validity state for each nullable argument. A zero divisor or an unproved
overflow case retains checked evaluation on the selected rows.

Use bounded scratch space for group positions. A compact range or a small
cache of recent keys may accelerate lookup, provided each hit identifies
the complete key, including NULLs. On a miss, retain all live states and
use normal group admission in first-encounter order. Keep exact aggregate
totals, the usual group memory and spill rules, and bounded cost checks
under both ceilings. Neither a computed key nor a shared decode removes
logical expression or aggregate charges. Report the actual group kernel
and measured decode work through [execution paths](api.md#native-execution-paths).

#### Conditional integer grouping keys

A searched `CASE` can feed the same grouped scan directly. Bind integer
comparisons against constants and integer results including literals,
NULL, stored values and division in either operand order. Keep the
original inputs available for other keys, filters and reductions.
Apply the scan selection first. Within a bounded window, a TRUE condition
selects its result and a FALSE or UNKNOWN condition falls through. An
omitted ELSE yields NULL. Compute arithmetic only for rows that reach
that arm, including checks for zero divisors and signed overflow. Use
checked execution for unsupported types, operations or widths.

Charge the CASE, each reached condition and each reached result according
to [the expression rules](cost.md), including when the arithmetic itself
propagates NULL. Count selected rows per arm to batch this work. Keep
both ceilings, group memory admission, spill, error handling and path
capture active. Retain ordinary execution for shapes outside the bound
program. Plan capture must preserve the selected physical path.

### Direct resident group output in Rust and TypeScript

Use the same group window for resident columnar folds over a base table,
including primary-key ranges, computed keys and multiple grouping columns.
Move each key and finalized accumulator into its own nullable column in
creation order. Preserve integer width, decimal scale, text bytes and
the [floating-point total order](float.md), including infinities and NaNs.
Keep the first key representative for equivalent values.

Preserve the [group table handover](memory.md#661-the-bounded-group-table).
Only resident groups can bypass the physical output spool. Return the
group table charge after all finalizations and before admitting output.
On an in-memory scan, account for the complete synthetic rows while the
source survivors are still live, then release the survivors before HAVING.
Unsupported layouts and orderings use ordinary emission from the finalized
values. A table handed over during the fold stays on the spill path.

### Native direct grouped folds in Rust and TypeScript

Bind a direct scan with a single nullable integer grouping key to the
same transient slots and aggregate states as a typed chain. Scan the
resolved primary-key range in the aggregate lane's forward order, apply
the residual WHERE, then read the key and operands for each survivor.
Repeated references to a bare column may share a slot. Computed keys
and operands owe their expression work. No intermediate SELECT emits
a row, and the output LIMIT and OFFSET apply only to finalized groups.

Use the [columnar attempt rules](cost.md#61-the-columnar-lanes-under-a-ceiling) and
[resident group accounting](memory.md#661-the-bounded-group-table).
Count page, point-fetch, large-value and row work for the actual scan.
Check pending costs at bounded batch boundaries. A declined width,
arithmetic trap or group admission failure must leave the ordinary
fold able to run from the start, with the original meter and spill
thresholds. Cancellation propagates. Only a completed fold hands its
groups to the resident window. An in-memory scan also accounts for
the masked input, surviving input with group state, and surviving input
with finalized rows as separate phases.

### Shared computed decimal operands in Rust and TypeScript

Within a single typed projection or direct fold, reuse the slot for
identical bounded decimal arithmetic. Match the ordered, resolved
operations, input columns and exact constants including display scale.
Keep the scope local to one stage so a filter or LIMIT still gates all
work in subsequent stages. A shared slot feeds one exact total and
non-NULL count per group for SUM and AVG. COUNT may also read its validity.

Account for each occurrence of each operator, including nested arithmetic.
NULL arithmetic still owes its base charge. Multiply the value-dependent
decimal work only when both inputs are present. Preserve each logical
aggregate transition's charge and payload change in aggregate order as
for [bare slots](#fixed-decimals-in-rust-and-typescript-inline-chains).
Finalization, width retries, memory admission and spill boundaries are unchanged.

### TypeScript decimal scan and finalization costs

Measure scanning separately from finalizing many groups. Read wider
fixed slots in big-endian words, undo the sign bias exactly, and extend
negative scales before arithmetic. Determine base-10⁴ group counts from
exact coefficient magnitudes, including zero, alignment shifts and
prefixes on either side of a power of ten. The payload of a zero total
has no limbs even though work uses at least one group.

Bounded decimal work can accumulate as nonnegative safe integer units
until the existing batch check, then enter the bigint meter with the
shared cost weight. Decline before committing an inexact count.
SUM and AVG over a shared total can reuse the final scaled decimal.
AVG still applies the ordinary [division rules](decimal.md#4-arithmetic--exact-computation-pg-faithful-result-scale).

### Compact group state in TypeScript

For the typed resident fold, assign each new integer key its position
in first-appearance order. Keep keys, counts, integer results, text
winners and exact totals in columns indexed by this position. Grow
storage on demand after admitting a group. Keep the logical group
count separate from spare capacity. The ungrouped fold still has
one position on empty input.

An exact slot needs one running coefficient, count and payload size per
group. Its last work charge and size change are needed only for the
current input row. Replay both for every consumer in logical order.
Keep owned winner bytes independent of the source page and other
groups. A replacement may reuse its own storage after comparison.

Transfer completed integer and text columns into the resident window.
Finalize numeric outputs in creation order and aggregate order, keeping
only the current group's shared conversion. The [bounded group
table](memory.md#661-the-bounded-group-table) still charges each
logical state. Storage capacity changes neither the work-memory handover
nor the overlap with input and output. Preserve cancellation and the
ordinary retry on a declined batch.

### Shared integer inputs in TypeScript

A typed scan can reuse a decoded integer column within the same input
row across predicates, key expressions and projections. Read on first
demand. In particular, a short-circuited comparison or a NULL left
operand may leave a column unread until a later expression needs it.
Share the input, keeping each arithmetic operation, comparison, error
check and logical charge in its original position.

Scope the saved values to the source scan and current range. Do not
carry a position into another leaf or confuse projected positions with
base rows. A materialized producer that selects positions before writing
columns may retain inputs until the end of its bounded batch. With no
filter or intermediate stage, the producer can apply OFFSET and LIMIT
to the range endpoints directly. Charge the skipped input rows and
evaluate projections only for the requested positions. Release
scratch independently of the owned results. Preserve the existing
retry, cost and memory rules for [inline](#first-rust-and-typescript-port)
and [materialized](#owned-integer-ctes-in-rust-and-typescript) execution.

### Terminal projection windows in Rust and TypeScript

Use the same typed integer predicates and checked projections for a
[finite outer window](cost.md#limit-across-one-inline-relation) over one
or more inline producers. Bind once when the cursor opens. Read in scan
order directly from the current leaf. A stage passes nullable slots to
its consumer and only the terminal projection constructs a result row.
Scratch is proportional to the bound expressions, independent of OFFSET
and the number of rows returned.

Commit the scan position, each reached window and the corresponding cost
together. A producer can use its last position even if the next filter
rejects it. An offset skips projection only at its own stage. Return
control at each output without evaluating the following input. Preserve
the cursor's accrued cost on partial drains and on close.

A trap, an inexact slot or a possible ceiling crossing resumes ordinary
evaluation at the same input with the last committed counters. No
previously returned row is replayed. Keep the existing page charges,
zero-limit setup, EXPLAIN ANALYZE attribution and final result ownership.

### Query order and TypeScript integer folds

Measure the same prepared integer aggregates in fresh processes both
before and after terminal projections. Hold the fixture, ceilings and
aggregate order fixed. Earlier queries can change how a runtime optimizes
calls between packed readers, checked expressions and the accumulator.

A bounded fold can resolve the numeric layout of an input once per
borrowed range. Keep reads conditional on the existing filter, NULL and
arithmetic rules. A bound reader must never outlive the range. Retain the
same exact-value retry and per-prefix overflow checks, and charge every
logical projection and fold even when a decoded input is reused.

### Terminal text windows in Rust and TypeScript

Use the [terminal cursor](#terminal-projection-windows-in-rust-and-typescript)
with the same nullable text slots and predicate rules as
[aggregate chains](#text-in-rust-and-typescript-inline-chains).
A rename, duplicate or reordered projection forwards the same source
slot. Read each touched text column once per input, including text used
only by a predicate. Keep byte ordering and Unicode comparison charges
through the final WHERE. Each stage still evaluates its checked integer
expressions for every reached projection.

Only an emitted result needs owned text. Release borrowed spans before
advancing to another leaf or handing the cursor back to ordinary
execution. Deferred, compressed or otherwise unsupported slots resume
at the uncommitted input with the same window and meter state. Verify
the exact prefix read, including a producer that runs out on a rejected
row, and compare both query orders with both ceilings enabled.

### Terminal decimal windows in Rust and TypeScript

Use the [fixed decimal projection rules](#fixed-decimals-in-rust-and-typescript-inline-chains)
at each stage of a [terminal window](#terminal-projection-windows-in-rust-and-typescript).
Forward nullable coefficients and their display scales through aliases.
Materialize decimal values only for returned columns of an emitted row.
Integer and text slots can accompany them through the same filters and
windows.

A producer computes every reached projection, including those for rows
later discarded by a filter or OFFSET. Skip a stage's arithmetic when its
own OFFSET consumes the position. Share repeated arithmetic within the
stage while charging each occurrence, including operand-dependent work.
Commit that work with the position and all reached windows. A coefficient
outside the bounded representation or a possible guard crossing resumes
the ordered evaluator at that input. Keep the exact scale, rounding and
error rules of [decimal arithmetic](decimal.md) on either path.

When TypeScript reads an exact safe integer coefficient, it can count
the operand's base-10,000 groups before converting to bigint. Use that
count only for multiplication work, which charges at least one group
even for zero. Invalidate the count when the current slot requires exact
decoding. Addition and subtraction still use the aligned widths.

The work count also bounds the width of the result. An aligned sum or
difference needs at most one more group than its widest operand. For
multiplication of operands charged at least one group each, `m+n` is
at most `m*n+1`. Thus a result with work count `W` needs at most
`W+1` groups. When that bound exceeds the slot capacity, check the
actual coefficient before accepting it. This shortcut changes no charges.

### Decimal predicates in Rust and TypeScript

Use the same [bounded decimal operands](#fixed-decimals-in-rust-and-typescript-inline-chains)
for both sides of an ordinary comparison in a terminal window, inline
chain or direct grouped scan. At least one operand must be decimal.
An integer on the other side has scale zero. Compare signed coefficients
at the larger display scale, including when the operands are aliases
from an earlier stage. Never compare through a floating-point conversion.

Bind each comparison separately from projections and other predicates.
Evaluate both operands of a reached comparison. Preserve WHERE's
short-circuit order, including UNKNOWN in AND and OR. A NULL operand
suppresses only the comparison's variable work. Otherwise charge the
[aligned digit groups](cost.md#decimal_work--size-scaled-decimal-arithmetic)
as for addition, including the shift for a zero coefficient.
Keep charges for every arithmetic occurrence even when both sides share
a product. A skipped predicate or projection does no work.

Use the existing replay boundary on a width miss. Stop on a cost
crossing. In particular, a cursor resumes at its first uncommitted input
and retains all previously returned rows. Unsupported expressions use
ordinary evaluation with the same cost and memory limits.

When folding the selected rows, a nonzero total that grows in magnitude
without changing sign or group width already bounds the input's width.
TypeScript can reuse that width for both the addition charge and the
retained size. Check the exact widths on a carry, cancellation or first
addition.

### Decimal extrema in Rust and TypeScript

For a bounded decimal MIN or MAX, the [operand program](#fixed-decimals-in-rust-and-typescript-inline-chains)
fixes one display scale across all rows. Compare signed coefficients at
that scale, keep the first equal winner and skip NULL. Empty whole folds
produce one NULL for each extremum. A group with no non-NULL input also
keeps a NULL winner. Retain each winner independently of the input page
and of the scratch slots for the next position.

Use the same rule for stored inputs, computed operands and aliases in
inline chains. Apply residual filters before computing aggregate operands.
Share repeated arithmetic with other aggregates, charging each occurrence
and each logical fold. The winner comparison itself has no extra
[decimal work](cost.md#decimal_work--size-scaled-decimal-arithmetic).
In a [bounded group table](memory.md#661-the-bounded-group-table), account
for each replacement in aggregate order by its change in coefficient
digit groups. NULL and zero have no payload. Preserve ordinary replay on
a width miss, possible guard crossing or spill.

Use the group creation ordinal to index both winners and shared totals.
In Rust, keep one contiguous total column per shared operand. Store
integer results and text winners in their own columns as well. This
avoids allocating a row of integer slots for every group, including
placeholders for decimal results.

Transfer winner columns to group output in creation order. Direct ordering
and LIMIT can select positions on the nullable coefficients. Construct a
decimal at its original scale only when a selected row, an expression or
the ordinary executor reads the value.

### Decimal grouping keys in Rust and TypeScript

All three cores now include decimal keys in the [grouped scan and
inline pipeline schedule](memory.md#54-lanes). This removes input and
computed-key spools for eligible plans, changing their memory peaks.
The ordinary columnar fold uses canonical numeric equality for variable
scales and expressions outside the native program.

For a single fixed decimal grouping expression, the bound slot gives
every row the same display scale. Group by the full signed coefficient
with a separate NULL identity. This holds for stored keys, arithmetic
and projected aliases, including scales that have been normalized on
input. No per-row rescaling or decimal string key is needed. Use the
ordinary group table when a common scale and bounded coefficient are
unavailable.

Evaluate computed keys after filtering. A key and an aggregate operand
can share arithmetic within a stage. Keep the logical expression charges
and charge [hashing](cost.md) for the key payload on every accepted row,
including duplicates. Add that payload to the [resident table](memory.md)
only on group creation. Retain nullable coefficients in creation order,
alongside the aggregate columns, so HAVING, ordering and output can reuse
the same scale. Preserve ordinary replay for a width miss, a potential
limit crossing or spill.

### Multiple grouping columns in Rust and TypeScript

Bind each key position in grouping order, including computed expressions
after filtering. The [tuple rules](memory.md#54-lanes) apply independently
to each position. Integer slots retain their exact values, decimal slots
have a fixed scale per position, and text compares by UTF-8 content.
A missing value only equals a missing value in the same position. Key
boundaries are structural, so no separator or display formatting can
change equality.

Probe directly from the bound slots. A new tuple owns one position in
each key column and in each aggregate state column. Preserve insertion
order and transfer key columns to finalization before HAVING and ordering.
Count each component's payload on every probe and retain it once per
new tuple. Keep the [inline](cost.md#group-by-across-one-inline-relation)
and materialized schedules separate. The latter also accounts for every
key in the first-occurrence spool. A failed typed attempt replays through
the ordinary evaluator with the original reservations and meter.

### Batched integer tuples and exact operands

A direct grouped scan may reuse the same ordinal and accumulator
columns for one key or a pair of integer columns. Decode one bounded
window per column. Resolve pairs in grouping order, including a separate
presence bit for each component. A compact lookup can accept a repeated
pair if the stored ordinal identifies that exact tuple. Otherwise probe
the normal tuple index, including admission and first-occurrence order.
Neither a cache miss nor a change of packed width creates a second
representative. Keep the same group columns through finalization.

For several exact operands, retain a decoded column per distinct input
and reuse any values already decoded by the predicate. Bind each logical
SUM or AVG to its own input's total. Repeated calls may share the same
transition, including its non-NULL count. Charge the work for each use
and apply the corresponding payload changes in aggregate order. Whole
scans without a predicate use the entire bounded window.
Bound the number of simultaneous windows as well as their row count.
A wide SELECT can keep the existing typed row loop without allocating
a batch for every expression in the query.

For an integer expression feeding an exact SUM or AVG, fold signed
addition, subtraction and multiplication in the resolved order. Check
the result width after each operation. Charge every operator occurrence
on surviving rows, including NULL results. Reuse a decoded window for
the next operand, keeping only the current partial results and validity.
Preserve the exact total's digit work and memory transitions in input
order. A native representation that cannot safely hold a value or an
arithmetic trap follows the ordinary typed-attempt rules above. Never
disable these operations because a cost ceiling is active. Compressed
keys and operands, with their independent NULL maps, follow the
[packed integer rules](packed-leaf.md).

## Resident operators in Rust and TypeScript

Extend the port across seven boundaries. Keep immutable typed columns and use
reader-local positions for filtering, ordering, hash matches, membership,
duplicate detection, window permutations and concatenation. A position
identifies its input as well as its ordinal. A match may have an absent side.
Preserve encounter order for equivalence classes and as the final tie breaker
when comparing positions. Reuse a window permutation only for matching keys,
directions and NULL placement. Apply set-level slicing after combining arms.

Materialized text owns its bytes. A decimal column retains its declared scale
and nullable coefficients. Boolean and floating-point lanes must distinguish
NULL from all valid values, compare NaNs and signed zero by SQL rules and keep
the original representative. Conditional evaluation visits only the selected
branch. Duplicate and membership lookups distinguish grouping NULLs from SQL
unknown and retain the specified comparison charges.

These are physical choices under the existing cost, memory and spill schedules.
Use the same logical widths and lifetimes even when a position replaces a row.
Limit speculative work to pure, bounded operations with cancellation polling.
Decline before observable output when a guard fails, so ordinary execution can
perform the prescribed handover or report the first error. Compare against the
17 probes in bench/typed-execution/parity.json with both limits enabled.

The first resident readers use the following eligibility boundaries.

- An owned mixed projection reads a single base scan. Readers can use
  [owned host columns](#owned-host-columns) with text, fixed decimals
  and numeric slots across a selection or a projection. Other consumers
  can read the same blocks through the masked row adapter.
- A direct group can carry Boolean and floating-point keys and extrema.
  A single integer comparison can select between two integer expressions
  in CASE. COALESCE reads integer expressions until one is present.
  An integer cast checks its target range and replays an overflow in
  ordinary evaluation order.
- An integer scan can reject a losing top-K leader before decoding the
  remaining slots. The heap still owns admission, eviction and ties.
- A spill-capable direct one-column integer DISTINCT or COUNT(DISTINCT)
  uses a nullable set. A binary hash join with one integer key can keep
  positions for inner and left joins, compare integer residuals and feed
  whole COUNT and SUM or ordering. The table still uses the canonical
  framed key hash to preserve the cost of colliding candidates. A single
  fixed-decimal equality between base columns can also use this table.
  Compare canonical keys across scales, keeping original values and
  charging their individual payloads and the comparison work. Keep
  decimal residuals and decimal sort keys on the general path.
- A scalar integer membership subquery can fill its ordered list from
  owned blocks, keeping the same point bounds and result reservation.
  Convert once per execution without allocating one row per element. Batch a
  fixed-cost integer prefix only within meter headroom, resuming the
  guarded walk at a mixed element or a tight ceiling.
- Matching ROW_NUMBER orders over materialized integer blocks and
  integer UNION ALL arms can use the same ordinal selection as grouped
  results. A single partition column may lead the output order. Account
  for each distinct partition including NULL and rank before slicing so an
  OFFSET inside a partition preserves the correct row number. Incompatible
  orders and set conversions use the general executor.

## Owned host columns

A materialized projection can store variable-width host bodies in
immutable column blocks alongside fixed-width slots. Bind by layout
and operation. Preserve the original bytes, NULLs, resolved host type
and output order. Arbitrary bodies need no text conversion. Neither a
key encoding nor a comparison key substitutes for a value. Use binary
grouping only for types with the corresponding equality semantics.
Retain validation, deferred read and error ordering requirements.

Own every projected slot once the producer completes. Aliases may
share immutable storage. A reference can skip a slot, test its validity,
group by its contents or pass the value to an ordinary consumer. Opaque
types and types with custom keys can supply presence independently of
their comparison support. Give each reference independent positions,
selection and scratch. Keep these
properties through permutations and additional filtering. In particular
a numeric aggregate or callback need not reconstruct rows to cross a
block containing variable-width data. A row adapter must reconstruct
the original typed values for other consumers.

Bind each projected column to its source positions, including when
host bodies, text and fixed decimals occur together. COUNT can read
validity alone. Text keeps its original UTF-8, and decimal keeps its
exact coefficient and display scale. Each part of a grouping tuple
uses its own equality and hash charge. A fixed decimal sum follows the
[decimal transition rules](#fixed-decimals-in-rust-and-typescript-inline-chains)
alongside ordinary expressions and typed callbacks. An internal offset
or payload length can never supply a numeric operand. A projection can
drop, duplicate or reorder any of these inputs independently.

Keep the stored coefficient slots distinct from slots bound later for
reader predicates and expressions. A reader of mixed columns can
maintain text and decimal extrema together with presence counts. Keep
the original representative and account for each change in winner
payload, including shrinkage. Preserve text comparison costs.

Apply the [ordinary memory accounting](memory.md#3-the-logical-size-schedule)
to each logical copy. Count aliases separately, measure reference rows
under their own touched masks and account for actual selected payloads,
including grouping keys and overlapping results. Account for the full
producer until its normal release. Keep both cost ceilings, charge
each logical visit and preserve the ordinary spill handover. Establish
safe admission before dispatching callbacks that cannot be replayed.
The [benchmark matrix](benchmarks.md#aggregate-combinations) checks
both the owned result and its readers.

## Reusing fixed-width materialized CTE payloads in Go

A materialized producer can borrow up to 32 integer or floating-point
column arrays of 256 positions each, at most 64 KiB in total. Allocate
on demand and use ordinary storage for additional blocks. Keep headers,
NULL maps, host metadata and pointer-bearing values private to the query.
The producer owns each array exactly once, including when several output
slots, readers or later CTEs share it. Return cleared arrays only after
the enclosing WITH finishes consuming and accounting for all local
buffers. An abandoned producer can leave its storage to the collector.
Keep at most eight idle sets across the process. Reuse must have no
effect on logical reservations, costs, cancellation or plan selection.

## Buffer ownership across join prefixes

Give each execution of a [join chain](layout-classes.md#common-aggregate-consumer)
one owner for its temporary column buffers. Each live indexed probe
needs its own unread hits. Its child can reuse the current candidate
window, but cannot overwrite pending siblings. Point probes and edges
consuming whole blocks can fill their portion of the match window
directly. A hash probe can encode fixed-width components directly into
its tuple. Consume windows with a cursor and keep the original hit buffer
for the next probe.

Bind lookup state once per edge and snapshot. Reuse of an exact
leaf hint still pays the logical descent for every hit. Keep seek
endpoints and a reconstructed entry key private to the edge. Borrow
an inline body through its filter and admission, then copy surviving
bytes to owned storage before the next lookup.

The owner can lend buffers to filters, match windows and intermediate
prefixes. Return them together on completion, failed binding, spill
fallback or error, after their last use. A spool can close while a
placed prefix still borrows its columns. Final output can itself be
borrowed by projections or CTE readers. Keep escaping columns and
immutable byte bodies independent of recycled scratch. Clear all
references before caching a buffer and bound idle capacity across
sessions. Share the eight sets above with materialized producers. In
addition to the numeric arrays, each set may keep up to eight cleared
arrays of 256 byte-slice headers. A cache miss changes only physical
allocation. Keep [logical row admissions, peaks and spill boundaries](memory.md)
and both cost ceilings identical with or without reuse.

Successive physical hash steps can address immutable inputs by position.
Carry the original source coordinates and logical size of each match in
bounded blocks. Flatten coordinates as each edge is added so a later
probe does not keep earlier match lists alive. A missing inner position
reads as NULL. Keep the source blocks valid for ordered evaluation and
ordinary spill handover. Gather consumer columns at the end of the chain
and preserve complete rows whenever the remaining work can spill them.

A bound point or secondary probe may borrow one routed leaf and the
separators that delimit it, including those inherited from ancestors.
Keep a bounded private copy of a short encoded equality key for exact
repeats. For a neighboring interval verify the previous end slot against
both adjacent keys before using it as a lower bound. Use the ordinary
range walker for probes spanning multiple leaves. Primary hits and
secondary fetches share the fixed-column reader.

For a complete primary key, bind compatible sibling columns directly
to the key's component encodings. Preserve the target width, range
checks, NULL handling and complete byte encodings. Keep the general
bound builder for terms requiring conversion, collation or additional
constraints. A point yields at most one hit. Write a resident hit into
the match window at position zero and use it there, with the same
logical reservation, spill decision, filter and ON evaluation as the
ordinary candidate reader. A single comparison can read its two bound
columns directly when the layout implements the same operation and
charge. Never infer the truth of a residual from a successful seek.
Poll cancellation even when a driver block produces no candidates.
