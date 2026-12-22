# TypeScript decimal execution

After [sharing operands and totals](../2026-12-22-shared-decimal/report.md),
the largest cost in the 16,384-group product query was finalizing AVG.
The [optimized implementation](../../../../spec/design/go-typed-execution.md#typescript-decimal-scan-and-finalization-costs)
reduced elapsed time from 81.35 to 31.24 ms and estimated allocations
from 351 to 52 MiB per execution. Its logical cost stayed at 1,814,850
units and peak charged memory at 6,553,600 bytes.

## Prepared query times

The [baseline](before/summary.jsonl) at `4b1768708` and the
[new run](summary.jsonl) at `c6bf1b48c` used the same [plan](../../plan.json)
and [environment](environment.json). Both ran on CPU 2 with a 64 MiB page
cache, 64 MiB of work memory and ceilings of one billion cost units and
one billion query-memory bytes. Each time is the median of five fresh
Node process means. Each process ran six warmups and eleven measured
iterations, or twelve and 31 for the smaller wide-slot fixture.

| TypeScript query | Before (ms) | After (ms) | Time change |
| --- | ---: | ---: | ---: |
| SUM and AVG of price | 66.578 | 27.229 | −59.1% |
| SUM and AVG of price × quantity | 81.351 | 31.236 | −61.6% |
| Product projected once | 83.400 | 32.143 | −61.5% |
| SUM alone over the product | 35.363 | 24.050 | −32.0% |
| Product with 16 groups | 26.297 | 14.793 | −43.7% |
| Repeated product plus a scaled constant | 91.816 | 37.175 | −59.5% |
| Same arithmetic under three aliases | 90.644 | 36.214 | −60.0% |
| HAVING and computed decimal rank | 94.070 | 39.336 | −58.2% |
| SUM and AVG over 16-byte slots | 4.507 | 2.007 | −55.5% |

The first eight cases read 100,000 rows with 94,737 non-NULL prices.
The low-cardinality case uses a computed key and also changes group
lookup and ordering work. The last case reads 10,000 rows with 9,474
non-NULL coefficients across 37 groups. Each case returns ten rows.
The [trace](trace.tsv) verifies the exact number of physical total
updates, including shared totals. All 90 records retained their ordered
checksums, row counts, costs and peak charges. Session deltas equal
cursor charges. The small Go groups use in-memory spools. Both ports
avoid spooling for these grouped queries.

## CPU and allocation profiles

The [before](before/profile.json) and [after](profile.json) summaries
come from separate CPU and heap sampling passes with Node's inspector
on the same prepared SQL, fixture and limits. Each pass drained ten
warmups before profiling, then 25 CPU or eight allocation executions.
The 16-byte case used ten times those counts. CPU sampling requested a
250 µs interval. Heap sampling used a 16 KiB interval with objects
collected by minor and major GC included. Allocation estimates describe
cumulative traffic per query, distinct from live heap or charged memory.
JIT inlining can move attribution between frames. Inclusive samples
overlap and should not be added together.

| Profiled query | Estimated MiB before | Estimated MiB after | Change |
| --- | ---: | ---: | ---: |
| Product with 16,384 groups | 350.68 | 51.91 | −85.2% |
| Product with 16 groups | 51.59 | 20.28 | −60.7% |
| 16-byte slots | 13.30 | 2.93 | −78.0% |

* **Many groups.** Division and remainder computation in `magDivMod`
  accounted for 40.9% of CPU samples and about 251 MiB per execution.
  Short division for up to two base-10,000 divisor limbs reduced these
  to 2.3% and 3.2 MiB. The scale calculation reads the leading limbs
  directly. SUM and AVG share the converted coefficient.
* **Few groups.** Rendering coefficients to count digits took 39.7% of
  CPU samples. Comparing magnitudes with exact powers of 10,000 took
  4.3% after the change. The scan counts nonnegative work in safe integer
  units and multiplies by the bigint cost weight once per batch.
* **Wide coefficients.** The stored coefficient reader fell from 29.0%
  to 12.3% of CPU samples. It reads two big-endian words and reuses
  page views through weak keys. Conversion between decimal limbs and
  bigint coefficients processes twelve digits at a time.

The largest remaining allocation sites for the many-group product are
group creation and the arithmetic operation, at about 10 MiB each.
Garbage collection accounts for 16.3% of the shorter CPU profile.

## Timing controls

The five-round run showed increases of 68.3% for `resident` and 9.4%
for `mixed_top_k`. In [four alternating pairs](ts-pairs.json) on CPU 2,
both controls used 35 warmups and 51 measured executions. The other
five queries used the plan counts. The baseline ran first in rounds
one and three. Median paired changes were −2.1% and −0.1% for those
two controls. The short-run increases did not persist with longer
warmups. All four decimal cases improved in every pair, with median
reductions of 43.0–61.0%.
