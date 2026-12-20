# Go executor review after fixed-decimal joins

**Start with computed projections on correlated primary-key lookups.**
A disposable build skipped batch setup on intervals that can return at
most one row. For 2,000 hits it saved 40% of elapsed time and 80% of
allocated bytes. The next larger opportunity is carrying join results
as positions through ordering. Group finalization deserves its own
experiment after that.

The typed execution strategy is still paying off across operators.
The point experiment shows where to stop. On a one-row input the
setup cost can exceed the work that batching could save. Keep the
existing row evaluator for small inputs, errors and uncommon expressions.
There is no production workload weighting here. These priorities reflect
measured costs, how well the experiments isolate them and how much of
the executor a change would affect.

## How the earlier reviews held up

The [first three reviews](../../../../../spec/design/go-typed-execution.md#what-held-up)
predicted that avoiding row decoding would help independently of SIMD
and that typed batches could cross operators without a VM. The
100,000-row numeric chain went from about 32 ms at the float arithmetic
review to 1.30 ms at the text extrema review and 0.95 ms here. The
materialized chain went from 30.56 to 13.11 to 2.59 ms. Only the latest
figure in each series comes from this run. The hardware and emulated
SIMD comparisons there still provide the better evidence for which
arithmetic benefits from vector instructions.

The [first audit](../../2026-12-18/report.md) and
[follow-up](../../2026-12-18/remaining.md) shifted attention to conversion,
repeated comparisons and intermediate storage. The [post-radix review](../report.md)
measured the resulting gains. Its 10,000-row COUNT(DISTINCT) took
214 µs, repeated IN and equality ANY each took 71 µs, and matching-order
ROW_NUMBER took 395 µs. The same cases here took 219, 66, 67 and 387 µs.
The window still converted just 30 cells to return ten rows.

### Fresh paired measurements

These compare the previous measured revision (`17b16c0c6`) with
`67c2c1da0` using a common harness. Each row covers all intervening
changes. The added controls also run against both revisions.

| Query | Previous ms | Current ms | Speedup | Allocated MB, previous → current |
|---|---:|---:|---:|---:|
| Filtered base hash join | 7.86 | 2.58 | 3.05× | 14.41 → 2.36 |
| Materialized grouped chain | 7.38 | 2.59 | 2.85× | 8.35 → 0.99 |
| Residual ABS predicate over a CTE | 1.83 | 0.53 | 3.47× | 3.64 → 0.17 |
| Shared CTE UNION ALL then SUM | 3.00 | 0.35 | 8.58× | 6.83 → 0.24 |
| Ordered UNION ALL with a ten-row window | 6.13 | 0.51 | 12.05× | 5.97 → 0.34 |
| Decimal arithmetic scan | 40.84 | 8.48 | 4.81× | 35.19 → 0.023 |
| Decimal COUNT(DISTINCT) | 3.46 | 0.52 | 6.65× | 5.58 → 0.55 |
| Cross-scale decimal join | 11.85 | 3.71 | 3.19× | 21.56 → 4.17 |

The previous filtered join experiment predicted 2.52 ms and 2.36 MB.
The current code came close. The [previous traces](../transitions.tsv)
and [current traces](transitions.tsv) also explain the other results.

- Materialization kept the CTE boundary and eliminated all 38,000
  row appends back into blocks. Scalar conversions fell from 166,230 to
  64. The inline control took 1.95 ms and 0.40 MB.
- The residual filter went from expanding 10,000 complete rows to
  expanding zero. It still converted 10,000 individual cells. A typed
  comparison on these data took 0.29 ms.
- UNION ALL went from 40,002 row spool pushes to two, and 20,000
  converted cells to zero. Across the original 107 queries the number
  entering a spool stayed at 56. Counting affected queries alone would
  miss the improvement.

### Regression checks

Short runs were noisy. Recursive execution looked 116% slower but was
2.8% faster in the longer set. The two-column text projection flagged
in the previous review was 2.9% faster in the longer runs. Integer SUM
and both standalone primary-key controls were also slightly faster.

Of the 21 longer repeats, text extrema and grouped LIMIT showed the
largest median slowdowns at 5.6% and 4.9%. With 90 iterations per
process those fell to 1.3% and 2.2%, each slower in five of six pairs.
Unordered grouping was 0.9% slower and full ordered grouping was 0.7%
faster. Keep these controls. Allocation counts were unchanged. The
benchmark binary's `.text` grew from 11,217,201 to 11,253,233 bytes
(0.32%). These data cannot attribute slowdowns to instruction-cache
pressure. They also give little reason to add specialized SIMD paths
or to replace the evaluator wholesale.

## 1. Skip batch setup for computed point lookups

For each of 2,000 outer rows the subquery selects `b.p+b.q` by
`b.id=a.id`. The [profile](profiles.tsv) attributes 40% of CPU and
78% of allocated bytes to `compileTypedScan` including callees, close
to the previous review's 38% and 78%. Even a miss pays the setup cost.

Two disposable builds tested the [interval visitor](../../../../../impl/go/exec_scan.go#L1339).
The first used the ordinary row visitor for every whole-key point.
Correlated hits and misses improved 39% and 48%, but standalone primary-key
hits and sparse probes slowed 2.0% and 1.6% in all six pairs. The second
checked the physical bound in [the binder](../../../../../impl/go/typed_scan.go#L190)
only after the bare-column path. Direct cursors kept their eligibility.
Here are the second experiment's six-pair medians against its own stock
build at `67c2c1da0`.

| 2,000 results | Stock ms | Experiment ms | Allocated MB | Scan compilation attempts |
|---|---:|---:|---:|---:|
| Computed, all hits | 3.88 | 2.34 | 9.34 → 1.87 | 2,001 → 1 |
| Computed, all misses | 3.20 | 1.68 | 8.80 → 1.33 | 2,001 → 1 |
| Bare column, all hits | 1.57 | 1.57 | 1.77 → 1.77 | 1 → 1 |

Both computed cases improved in every pair. Both standalone point
controls were within 0.3%. The direct arithmetic projection and a
derived-table control were 2.8% and 1.7% slower. Retest both before
adopting the narrower change. Validate exact charges, masks, NULLs,
cancellation, projection failures, multiple intervals and memory
limits. The experiments checked result equivalence only.

**A separate planner issue can dominate this cost.** With 16 outer
rows and a 1,000-row table, `b.id=a.id` read 32 full rows and took
30 µs. The equivalent `b.id=a.id+0` read 16,016 and took 2.29 ms.
The [bound rule](../../../../../spec/design/indexes.md#L296) accepts a
correlated column directly. The arithmetic expression falls outside
that rule. The narrower point experiment left that scan intact. The
miss fixture therefore supplies absent IDs from a separate table.
Investigate safe expression simplification as a shared planner decision
if this shape matters. Moving arbitrary expressions into a bound can
change errors, evaluation order, estimates and cost across all cores.

## 2. Carry match positions into join consumers

On 10,000 rows per side, the ordered join returned ten of 40,000
matches in 10.77 ms and allocated 21.99 MB. Row spool pushes fell from
160,000 to 120,000, but it still called the join input row reader
50,000 times and converted 110,000 cells. CPU samples split almost
evenly between the join (47%) and blocking order (48%). The order
builder accounted for 41% of allocated bytes at its own allocation site.

Start with a resident inner join ordered by direct columns and a small
LIMIT. Keep pairs of positions into the two live inputs, compare
through those positions, and project the survivors. Measure how many
positions must be retained and what happens at spill. Preserve ON
rechecks, tie order, charges, memory admission and error order. Sharing
the existing ordered-position code would also test whether it can serve
more than one input.

For aggregate consumers, [match emission](../../../../../impl/go/typed_join.go#L435)
still gathers inputs and copies surviving slots into an owned result.
It accounted for 38% of CPU in the integer count and 42% in the
cross-scale count. Decimal key construction took 6% including callees.
Measure consuming selected batches directly before adding decimal
specializations. Preserve the boundary between join and aggregate
errors or review it explicitly across cores.

## 3. Measure shared group finalization and output

The same 100,000 inputs produce 16,384 groups. In the focused runs
full ordered output took 10.37 ms and 22.56 MB, unordered output
8.92 ms and 18.89 MB, and ordered LIMIT 10 took 7.89 ms and 18.38 MB.
LIMIT reduced projection evaluator calls from 98,304 to 60. It left
16,384 group finalizations and 49,152 row spool pushes in both ordered
queries. Finalization took 35% of CPU for full output and 28% for ten,
while hash interning took 6% and 5%.

Measure keeping finalized columns in typed blocks and ordering positions
before assembling output rows. Every group may still need to be finalized
to surface overflow. Skipping finalization for losing groups would require
a separate semantic review.

## Other opportunities

- Resource limits still affect the choice of representation. The same
  CTE sum took 0.29 ms with defaults, 1.40 ms with a cost ceiling,
  1.03 ms with a query memory limit and 2.28 ms with 64 KiB of work
  memory. All three limited cases expanded 10,000 rows. The last wrote
  and read 15,049 spill rows each. If deployments routinely set these
  limits, prioritize preserving typed execution under metering alongside
  the join work.
- A single unsupported `abs(v)` in an 8,000-row derived stage took
  576 µs and reconstructed 8,000 storage rows. A matching typed CASE
  took 71 µs. Row decoding alone accounted for 33% of CPU in the ABS
  stage. Direct `sum(abs(v))` took 281 µs versus 64 µs for CASE.
  Try one shared typed expression implementation if this pattern is
  common. Check signed minima, NULLs and overflow before broadening it.
- Computed DISTINCT still expanded 10,000 rows and took 3.56 ms.
  DISTINCT ON took 3.17 ms and pushed 30,101 rows through spools,
  compared with 0.46 ms and 303 pushes for GROUP BY with MIN on this
  fixture. These queries are diagnostic contrasts. They do not justify
  a general rewrite. Revisit after testing shared position handling.

## Reproduction

Run each mode separately on an idle Linux host with both commits available.

```sh
mise run experiment:go-executor-audit review-joins
mise run experiment:go-executor-audit review-joins-check
mise run experiment:go-executor-audit review-joins-focus
mise run experiment:go-executor-audit review-joins-profile
```

The [runner](../../../../../mise-tasks/experiment/go-executor-audit) uses
private archives, Go 1.28rc1, Linux amd64, Intel Core Ultra 9 285K,
CPU 0 and cgo disabled. The [queries](../../../audit_review.rb) include
all 107 from the post-radix review, ten additional set and decimal
controls and seven point and grouping diagnostics. Checksums, iteration
counts and row totals for the original 107 also match the archived
[previous results](../pairs.tsv). No production code
or SQL contracts changed.

- [Paired results](pairs.tsv) use the median of per-process means for
  prepared executions including output checksumming. Order alternates.
  The broad series has four pairs per query. Longer (21 queries) and
  focus (four queries) have six each. Point and narrow compare stock to
  each experimental build on nine queries in six pairs each. All 754
  comparisons matched checksums, row totals, fingerprints and iteration
  counts. Run `mise run bench:diff <after-dir> <before-dir>` for each
  pair, using probe and stock directories for experiments. MB denotes
  decimal allocation traffic per execution. Peak residency was not measured.
- [Transition counts](transitions.tsv) are totals across the listed
  iterations in separate instrumented builds. Divide by iterations for
  per-query means. Counters record selected function entries or positions
  and may overlap. All 142 traces matched their timing builds.
- [Profile excerpts](profiles.tsv) cover 18 queries on the current
  revision, with separate CPU and allocation runs. They retain the
  three largest flat core sites and selected boundaries. CPU sampling
  covers the measured loop. Allocation profiles use eight iterations
  at a 16 KiB sampling rate with a post-warmup baseline subtracted.
  Small shares can include sampling noise and profiler overhead.
  Cumulative percentages overlap.
