# Go executor review after wide radix sorting

**Start with filtered hash joins between two base tables.** On a join
with 10,000 rows per side, letting the existing typed collector keep
the filtered rows cut time from 7.83 to 2.52 ms and allocation traffic
from 14.41 to 2.36 MB. The predicate still ran in row order. This was
an experiment on an archived copy. The working executor is unchanged.

The next two priorities are writing an inline pipeline directly into
a materialized CTE and keeping typed inputs available to residual
predicates. All three reuse representations already in the executor.
Leave further sorting, additional SIMD kernels and a VM on hold.
This ranking reflects the measured gaps, the breadth of the fix and
how directly the experiment isolates it. We have no production query mix.

## How the earlier recommendations held up

The [initial audit](../2026-12-18/report.md) identified the cost of
moving between representations. The [follow-up](../2026-12-18/remaining.md)
showed that Boolean, DISTINCT, exact SUM, membership and windows each
needed different treatment. The last broad review at `61b39fd58`
prioritized COUNT(DISTINCT), membership and ROW_NUMBER. Here are fresh
paired measurements against `17b16c0c6` on the same 10,000-row fixtures.

| Query | Previous µs | Current µs | Speedup | Allocated kB, previous → current |
|---|---:|---:|---:|---:|
| COUNT(DISTINCT v) on owned input | 2,044 | 214 | 9.56× | 3,876 → 140 |
| IN, 32 probes | 2,201 | 71 | 31.06× | 418 → 90 |
| Equality ANY, 32 probes | 246 | 71 | 3.45× | 418 → 90 |
| ROW_NUMBER, matching final order | 4,280 | 395 | 10.84× | 3,977 → 358 |
| Partitioned ROW_NUMBER | 1,787 | 609 | 2.93× | 3,964 → 587 |
| ROW_NUMBER on an already ordered CTE | 1,518 | 268 | 5.67× | 3,967 → 345 |

COUNT(DISTINCT) now costs about as much as counting the non-NULL
values after SELECT DISTINCT (225 µs). The repeated IN and ANY probes
converged. These fixtures include early hits. The IN result includes
a [shared change in charged work](../../../../spec/design/go-typed-execution.md#repeated-probes)
as well as the Go improvements. The matching window converted 30 cells
for ten output rows and expanded zero blocks to rows. Across the four
ordinary 10,000-row full sorts, elapsed time fell 57–79%. Those measurements cover
all changes since the prior review.

The original [pipeline hypothesis](../../../../spec/design/go-typed-execution.md#what-held-up)
still fits. The 100,000-row numeric chain took 0.97 ms, compared with
roughly 32 ms at the float arithmetic review. The earlier figure is
historical. This review compared only the two more recent revisions.

### Regression check

Short runs suggested slowdowns of 7% for the shared CTE and 18–24%
for three small flag and SUM controls. In six longer pairs, the shared
CTE changed by +0.3%, the flag filter by −2.4%, the unused Boolean by
−0.3% and integer SUM by −0.4%. The largest median slowdown among the
12 retested controls was 3.2% for the two-column top-ten projection.
Keep it as a control. The two point queries were each within 1%.
Executable code in the audit harness grew by 22,912 bytes (0.20%).
These measurements do not establish an instruction-cache effect.

## 1. Admit filtered base inputs to resident hash joins

The same count of 19,800 matching pairs took 7.88 ms with a pushed
filter on table `a` and 2.06 ms when a materialized CTE supplied the
filtered keys. Different SQL can change plan and cost. To isolate the
cause, the [check](../../audit_review.rb) removed only the rejection
of pushed base inputs without a CTE in an archived copy of
[`typedBlockingScan`](../../../../impl/go/typed_join.go#L78).
[`scanBlockingBase`](../../../../impl/go/blocking_exec.go#L155)
already evaluates the predicate before admitting each survivor. The
two typed inputs can then reach
[`joinTyped`](../../../../impl/go/typed_join.go#L187).

| Same SQL on both builds | Current ms | Probe ms | Allocated MB, current → probe |
|---|---:|---:|---:|
| 100 rows survive on a | 2.29 | 1.32 | 2.98 → 1.55 |
| 4,950 survive on a | 7.83 | 2.52 | 14.41 → 2.36 |
| All 10,000 survive on a | 13.70 | 3.78 | 26.83 → 3.20 |
| 5,000 survive on b | 7.78 | 2.21 | 15.74 → 1.69 |
| Filter on a, return ten ordered pairs | 9.23 | 6.48 | 18.85 → 13.77 |
| No filter, count control | 3.49 | 3.44 | 3.20 → 3.20 |
| Filtered CTE, count control | 2.08 | 2.08 | 2.17 → 2.17 |

All five filtered base cases improved in every pair. On the middle
selectivity count the two builds each read 10,000 masked rows. The
current build also expanded 10,000 owned rows and made 69,302 spool
pushes. Spool pushes accounted for 28% of CPU samples and 44% of
allocated bytes. The probe copied 4,950 survivors into blocks, expanded
zero owned rows and made two spool pushes.

**Before adopting**, cover both physical sides, duplicates, NULL join
keys, LEFT JOIN extension, residual errors, untouched columns and
empty bounds. Verify scan and predicate charge order, cancellation,
input, hash and output spill transitions, active query limits and
EXPLAIN ANALYZE. Compare against an independent join using NoREC.
The benchmark checks result rows and checksums only. Removing the gate
can also affect joins that later decline typed matching.

**Follow-up on match output.** Even the unfiltered typed count spent
43% of samples in `typedMatches.emit` for 40,000 matches. The projected
top ten used 50,000 typed input row reads and 160,000 spool pushes.
Its 12.29 ms includes both join processing (40%) and blocking order
(37%). Row comparison itself accounted for 6% including callees.
Measure carrying match positions to the consumer before changing the
sorter again. Any fusion must preserve ON rechecks, spill admission and
the order in which join and aggregate errors surface.

## 2. Write pipeline batches into the required materialization

On the same 100,000-row grouped chain the inline query took 1.80 ms
and allocated 0.40 MB. Forcing the middle CTE to materialize took
7.55 ms and 8.35 MB. Both produced the same 64 groups. Materialization
still requires storage and charging. The inline control cannot predict
how much time a direct typed writer would save.

[`execRelation`](../../../../impl/go/typed_relation.go#L268)
accepts a typed destination, but its default arm sends an inline
pipeline through [`drainEager`](../../../../impl/go/exec_emit.go#L314).
The trace counted 38,000 row appends back into owned blocks, 166,230
cell conversions and 401,573 expression evaluator entries per query.
The eager drain accounted for 80% of CPU samples including its callees.
The drain and pipeline pull together accounted for 87% of allocated
bytes at their own allocation sites. Even the smaller 8,000-row stage
took 152 µs materialized and 38 µs inline.

Prototype a typed destination for eligible pipeline stages. Keep the
materialization boundary, ownership of text, LIMIT/OFFSET demand,
per-row admission, failed suffix replay, and the independent selection
of each CTE reader. Measure conversion counts and allocations again
with a forced materialization. Eliminating the fence would answer a
different question.

## 3. Isolate unsupported expressions

| Equivalent results on these fixtures | First form | Second form | Time in µs | Allocated kB |
|---|---|---|---:|---:|
| Filter an owned CTE, then SUM | `abs(x)>0` | `x<>0` | 1,900 → 294 | 3,642 → 164 |
| Project through LIMIT 8,000 into SUM | `abs(v)` | Numeric CASE | 599 → 77 | 483 → 35 |
| Direct SUM operand | `abs(v)` | Numeric CASE | 249 → 63 | 7 → 15 |
| SUM over the same CTE twice | UNION ALL | Two scalar sums | 3,050 → 295 | 6,828 → 185 |

The first query expanded 10,000 owned rows and pushed 19,903 rows
through spools. Its typed counterpart made two pushes. In the ABS
projection the packed reader reconstructed 8,000 complete rows.
The direct aggregate operand shows that evaluator overhead can also
be substantial when allocation is low. UNION ALL made 40,002 spool
pushes and spent 46% of CPU samples in the push routine.

Start with an ordered residual predicate on a typed input. Borrow the
referenced cells for each selected position, evaluate once, and keep
the selection bitmap for the next operator. Use these comparisons only on
the fixture. ABS can overflow and separate sums can change error
behavior. Compare trapping inputs, short-circuit
order and inactive rows. Recheck UNION ALL independently.

## Other costs worth separating

- **Fixed decimals.** On 200,000 rows, SUM alone took 4.82 ms and
  allocated 4 kB. The filter with MAX took 15.42 ms and 9.61 MB.
  Grouping with SUM and MAX took 17.12 ms and 9.81 MB. Boxing at
  `decimalValueU64` accounted for 98% and 96% of sampled allocation
  bytes respectively. The paired product and addition sums took
  40.63 ms and 35.19 MB. Boxing accounted for 55% of those bytes and
  arithmetic evaluation for another 36% flat. For decimal-heavy workloads
  move fixed-slot comparisons and extrema ahead of residuals. Measure
  arithmetic separately with the existing scale and overflow rules.
- **Correlated points.** Returning 2,000 scalar subquery results took
  4.18 ms and 9.34 MB. [Typed scan compilation](../../../../impl/go/typed_scan.go#L24)
  accounted for 38% of CPU and 78% of allocation bytes including callees.
  Test avoiding batch setup for proven single-row probes. Retain the
  existing hit and miss controls and verify each outer binding.
- **High-cardinality grouping.** Returning 16,384 groups took 10.64 ms
  and 22.56 MB. Dense finalization accounted for 25% of CPU samples.
  Separate group construction, finalization, and public result conversion
  before adding another grouping kernel.
- **Resource limits.** The numeric CTE took 0.28 ms on defaults,
  1.61 ms with a generous cost limit, 1.04 ms with a generous query
  memory limit, and 2.28 ms with 64 KiB work memory. The last case
  wrote and read 15,049 rows each. Keep limited execution in the
  evaluation even when default paths improve.

## Reproduction and scope

Run separately on an idle Linux host with the pinned revisions available.

```sh
mise run experiment:go-executor-audit review
mise run experiment:go-executor-audit review-check
mise run experiment:go-executor-audit review-profile
```

The [runner](../../../../mise-tasks/experiment/go-executor-audit)
uses private git archives. The [review](../../audit_review.rb) combines
61 earlier diagnostic queries, 12 new comparisons and 34 selected
scratch benchmarks. Go 1.28rc1, Linux amd64, Intel Core Ultra 9 285K,
CPU 0, cgo disabled. Each timing is the median of process means for
complete prepared SQL executions including output checksumming.
Allocation volumes use decimal MB and kB. Peak residency was not
measured. The review leaves executor code and SQL contracts unchanged.

- [Paired runs](pairs.tsv) include 107 queries in four alternating
  pairs, 12 longer repeats in six pairs and seven admission probes
  in six pairs. The admission columns compare stock and probe, both
  at `17b16c0c6`. All 542 pairs matched checksums, row counts,
  iterations and fingerprints. Use the longer repeats when judging
  small regressions. The suite contains deliberate contrasts and
  varying row counts. A single average speedup would be misleading.
- [Traces](transitions.tsv) give event totals for the listed iterations
  in separate builds, current for the broad set and experimental for
  admission. Divide by iterations for per-query means. The counters
  label function entries or positions, including all hits submitted
  to typed match emission. They overlap and do not count every copy.
  Both trace builds matched the respective timing builds.
- [Profile excerpts](profiles.tsv) cover 17 current queries with
  separate CPU and allocation runs. They include the three largest
  flat core sites and selected boundaries. CPU sampling covers only
  the measured loop. Allocation sampling uses a 16 KiB rate, subtracts
  a post-warmup snapshot, and includes some profiler overhead. Small
  allocation shares are approximate. Cumulative shares overlap.
