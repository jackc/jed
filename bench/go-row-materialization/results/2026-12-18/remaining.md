# Where Go still converts columns to rows

**Start with Boolean columns.** One Boolean can force a whole materialized
relation into rows, even when its reader uses only an integer column.
Boolean filters also miss a packed scan optimization, and grouping by a
Boolean can spool the entire input. The same layout work can help all
three. For the other four areas, the most expensive work often occurs
*after* the first conversion.

This completes step 5 of the [earlier audit](report.md#4-recommended-sequence).
It measures Go at `711f462a5`, after the comparison, projection, ordering
and join changes. No execution or specification behavior changed.

## How common are the transitions?

The [screen and fixtures](../../audit_remaining.rb) selected 57 of 344 Go
scratch read benchmarks by SQL and setup text. The table counts queries
that reached each probe in the measured executions. These are coverage
counts for the pinned suite. They cannot estimate production frequency.
In particular, the suite contains many index tests and intentionally
expensive controls that defeat index bounds or predicate pushdown.

| Screen | Candidates | Observed path |
|---|---:|---|
| Boolean in SQL or setup | 6 | All six read packed bits as scalar values. One grouped scan pushed 200,024 rows through spools for six groups. Four queries also reconstructed storage rows, including a single point lookup. |
| DISTINCT | 3 | All three use DISTINCT ON. Two tested runs while streaming. The pushed case read 100 masked rows. None exercises ordinary SELECT DISTINCT or COUNT(DISTINCT). |
| Window OVER | 2 | Both are partition pushdown tests. One window saw 100 rows, the other 100,000. Both returned the same 100 rows. |
| IN, ANY or ALL | 20 | Five converted a typed subquery into a flat vector, with 8, 8, 50, 50 and 100,000 elements. Eleven used the quantified comparison loop. Literal lists and arrays need separate analysis. |
| SUM with a possible wide or decimal type | 26 | Nine actually called the decimal accumulator. Five reached it through a generic scalar for at least one operand. Two fed it directly from packed bigint. A wide declaration elsewhere in the table explains many false positives. |

None of the 57 expanded an owned block through `typedBlock.row`. Many
went directly from storage to generic data, or converted individual cells.
This is why an expansion counter alone misses important costs. The 34
extra cases below test gaps in the suite on the **same 10,000-row table**.
The comparisons are entire queries, including planning and output. Their
differences show where to investigate. They are not predicted speedups.

## 1. Boolean belongs in the common batch representation

The Boolean column and the integer flag have identical TRUE/1, FALSE/0
and NULL positions. Each pair returned the same checksummed results.
Times are medians of three uninstrumented process means. KiB are
cumulative allocations per query.

| Task | Boolean | Integer flag | KiB, Boolean / flag |
|---|---:|---:|---:|
| Filter and reduce a table | 0.202 ms | 0.009 ms | 4 / 5 |
| Group by the flag | 1.698 ms | 0.011 ms | 3,869 / 9 |
| Filter and reduce a materialized CTE | 2.032 ms | 0.262 ms | 5,451 / 156 |
| Materialize the flag but sum only the other column | 2.225 ms | 0.239 ms | 6,792 / 143 |

The scan evaluates the predicate per row while allocating very little.
Grouping reads 10,000 masked rows and makes 20,012 ordinary spool pushes
across stages, versus nine for the integer key. At 100,000 inputs the
existing two-Boolean group control spent 35.7% of sampled CPU in spool
pushes and 17.8% in masked reads.

In the CTE filter case, the producer returned 10,000 generic rows instead
of 10,000 owned positions. The allocation profile attributes 2.94 MB per
query to the generic projection gather alone. Projecting a comparison
(`v>=0 AS ok`) also produced 10,000 generic rows. Testing the identical
predicate inside the reader kept the producer typed, taking 0.254 ms
versus 1.289 ms when projecting the Boolean.

**Next experiment.** Use the existing [packed bits](../../../../impl/go/leaf_bits.go)
and [three-valued predicate masks](../../../../impl/go/leaf_logic.go).
First support a Boolean input as a filter and an owned projected column,
including comparison results. Keep validity separate from truth, mask
inactive tail positions, and retain only owned bytes. Then test Boolean
group keys through the shared grouping machinery. Avoid allocating an
extra payload on every unrelated column. Admission should follow layout
and operation eligibility, including the existing host-type guards.

## 2. DISTINCT needs ordering and duplicate detection measured separately

| Equivalent outputs on the fixture | DISTINCT | Grouping control | KiB, DISTINCT / grouping |
|---|---:|---:|---:|
| Ordered unique nullable values | 5.773 ms | 0.324 ms | 9,570 / 294 |
| Count non-NULL values after unordered deduplication | 1.852 ms | 0.312 ms | 4,006 / 275 |
| COUNT(DISTINCT v) | 2.033 ms | 0.312 ms | 3,788 / 275 |

The ordered query expanded all 10,000 rows, tested 10,000 keys and
returned 102 rows including one NULL. In its CPU profile, `blockingOrder`
accounted for 67.1% of samples and `relationBuffer.expand` for 7.9%.
Removing the sort still left 20,308 spool pushes for the unordered
subquery. COUNT(DISTINCT) tested only the 9,474 non-NULL inputs.
With 10,000 unique IDs, even an ordered LIMIT 10 required 10,000 key
tests. DISTINCT ON is a separate sorted-run operation.

**Next experiment.** Start with direct, uncollated SELECT DISTINCT keys
on one resident typed input. Preserve source positions through ordering
and pass only the projected key to the existing bounded set. Measure the
unordered case first, then reuse the typed order vector. Compare with
grouping as a control. A rewrite to GROUP BY would change the order of
work. [DISTINCT](../../../../spec/design/grammar.md#11-distinct) sorts
source rows first, keeps the first representative under NULL-safe
equality, and applies OFFSET and LIMIT after deduplication. Preserve
set admission, spill order and the existing streaming DISTINCT ON path.

## 3. Numeric SUM spends most of its time maintaining an exact total

The numeric columns contain the same signed values and 526 NULLs.
Casting widened sums back to bigint for the checksum gives identical
results on these small integral inputs. The widening rules still apply.

| Input | Base scan | Materialized CTE | Allocations per query, base / CTE |
|---|---:|---:|---:|
| integer | 0.005 ms | 0.144 ms | 22 / 317 |
| bigint | 0.204 ms | 0.407 ms | 9,491 / 9,797 |
| numeric(12,2) | 0.334 ms | 2.474 ms | 9,524 / 39,266 |

The [packed bigint fold](../../../../impl/go/leaf_wide.go) already bypasses
generic values. It made 9,474 direct additions. The owned bigint reader
converted 10,000 cells but spent just 3.1% of CPU in `batchColumn.value`
and 44.7% in `addDecimal`. For the existing 200,000-row bigint scan the
latter accounted for 76.6%. Both the packed bigint and fixed decimal
fixtures allocated about 37,856 bytes per query at `u128ToMag` for new
digit slices. The owned fixed-decimal case also materialized 10,000
generic rows. That second problem warrants its own layout study.

**Next experiment.** Test reusable small magnitude storage local to the
[accumulator](../../../../impl/go/aggregate.go) across direct and owned
inputs. Keep saved group state independent on copy, spill and rollback.
Measure allocation rate and time on mixed signs, scales, large totals
and many groups. Require identical per-prefix decimal work, memory growth,
cancellation and [final-only overflow checks](../../../../spec/design/aggregates.md#3-the-sum--avg-widening-the-postgresql-model).
The profiles give little reason to add a separate SIMD SUM kernel.

## 4. Membership has two different bottlenecks

For a single probe, the 10,000-element vector accounted for 327,680
allocated bytes per query in `relationBuffer.values`, about 82% of the
uninstrumented total. The existing 100,000-element control converted
100,000 cells and expanded zero rows. It allocated 3,643 KiB per query.

For 32 probes the same 10,000-element result was converted **once**.
[IN](../../../../impl/go/exec_emit.go) visited 320,000 elements
(2.282 ms). Equality ANY reached 10,509 (0.342 ms). For a miss with NULL
present both visited 10,000 elements and returned NULL. In the existing
50-element subquery, the indexed query tested 2,500 elements. Defeating
the bound with `id+0` raised that to five million, with 86.9% of CPU
in `inMembership`. Both still flattened only 50 cells.

**Next experiment.** For large scalar subqueries, let a reader iterate
the owned column in place. Compare retained bytes against the flat
vector and preserve the [first-use and bound rules](../../../../spec/design/cost.md).
Treat repeated comparisons separately. A hash set or earlier exit can
change the number of charged comparisons and cancellation points.
Establish cost and error-order parity before adopting either. Keep
row-valued membership, arrays and index-bound consumers in the controls.

## 5. Windows should follow the ordering work

The ordered CTE top ten took 0.328 ms and gathered 20 scalar outputs.
Adding ROW_NUMBER with the same order took 4.560 ms and expanded all
10,000 rows. The window stage accounted for 40.6% of CPU and the final
row sort for 42.0%. Expansion alone accounted for 6.3%. The partitioned
fixture also visited every row. In contrast, the prefix-safe primary-key
query visited ten rows, versus 10,000 for the materialized version
returning identical IDs and row numbers.

**Next experiment.** Preserve the existing
[window top-N](../../../../spec/design/window.md#52a-the-windowed-top-n-a-limit-short-circuit)
and partition pushdown first. Once typed ordering is shared, test a
position vector with a separate result column for ROW_NUMBER on resident
inputs. Check ties, stable output order and the logical charges for both
sorts. Reusing an ordering requires equivalent peer, NULL and collation
rules. General frames and multiple windows are a later decision.

## Decision and checks

In priority order, test Boolean support, resident DISTINCT, small decimal
accumulation, scalar membership, then ROW_NUMBER. The first two reuse
existing batch operations across large inputs. Decimal accumulation is
independent and has stronger coverage in the current benchmark suite.
Move it earlier for decimal-heavy workloads. A workload dominated by
large one-shot subqueries would favor the membership reader instead.

For each candidate, compare the ordinary and typed drives on results,
cost prefixes, query-memory peaks, ordered spill, and early close. Add
a cross-core NoREC relation. Run the paired Go controls and check code
size before extending coverage. Reconsider a candidate if it removes a
conversion without improving time or allocated bytes, or regresses
unrelated controls. An observable change to metering, error order or
memory admission needs a separate cross-core decision.

## Reproduction and evidence

Run separately on an idle Linux host with the pinned commit available.

```sh
mise run experiment:go-executor-audit remaining
mise run experiment:go-executor-audit remaining-profile
```

The host used Go 1.28rc1, Linux amd64, CGO disabled, CPU 0 on an Intel
Core Ultra 9 285K. The task builds private copies and prints its output
directory. [Trace data](remaining.tsv) contains one row per query.
The 57 screen matches used one warmup and three executions. Each
`audit_` fixture used three warmups and 17 executions in each of three
processes. The first run supplies allocated bytes and allocations per
execution. Timings are process means in nanoseconds. All 91 cases matched
on checksums and row counts with and without probes. The fixtures matched
across the three plain runs and within the ten equivalence groups.
These are diagnostic controls, not an independent correctness oracle.

The event columns and `rows_total` are **totals across the listed
iterations**. Divide by `iterations` for the numbers used above. Counts
can overlap. No row-codec spill writes were observed.

| Columns | Counted events |
|---|---|
| packed, full_row, masked, bit_value | Packed scalar decoder calls, whole-row decodes, masked reads, present bits decoded to values |
| owned, cte, row_result, expand, to_value | Appended owned positions, CTE reference rows, generic relation results, typed block row reconstructions, scalar conversions |
| eval, spool, set_insert, run_test, window, spill_write | Recursive evaluator calls, ordinary row pushes across stages, set insert attempts, streaming DISTINCT ON checks, window input rows, row-codec writes |
| flat, in_elements, quantified | Flat result elements, list lengths entering IN, elements actually visited by quantified comparisons |
| decimal, via_value, wide | Exact accumulator additions, generic operand conversions, direct encoded bigint additions |

[Selected pprof samples](remaining-profiles.tsv) give flat and inclusive
values in seconds for CPU and bytes for allocations. Inclusive samples
overlap. The profile mode writes complete reports with five warmups
for CPU and, for seven fixtures, three warmups and 12 measured executions
at full allocation sampling. Allocation reports subtract a post-warmup
snapshot. Snapshot overhead remains, so use individual allocation sites
and the plain run for totals. The short census and fixed-case medians
are useful for large effects. Use alternating paired builds to decide
small regressions or claim an implementation speedup.
