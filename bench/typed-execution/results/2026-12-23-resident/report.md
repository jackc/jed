# Resident execution in Rust and TypeScript

On the [17 diagnostic queries](../../parity.json), the median ratio of
elapsed time to Go fell from 4.07× to **0.84×** in Rust and from
16.55× to **4.03×** in TypeScript. Each query has equal weight.
These figures measure the selected cases only. They do not estimate
application throughput or imply equal coverage for every SQL shape.

All three cores returned the same ordered answers, row counts, statement
costs, session cost deltas and peak query memory on the 17 queries and
[12 additional cases](../../resident.json). The original 17 also matched
their baseline checksums, costs and memory peaks. Both limits were active.

## Timings against the previous assessment

Milliseconds per prepared execution including cursor drain. Arrows compare
the [previous run](../2026-12-23-tuples/parity/summary.jsonl) with the
[new run](parity/summary.jsonl). Go is unchanged and shown for the new run.

| Query | Rust | TypeScript | Go |
| --- | ---: | ---: | ---: |
| `inline_integer` | 1.12 → 1.13 | 3.11 → 3.83 | 0.41 |
| `owned_integer` | 1.33 → 1.33 | 6.97 → 5.77 | 1.17 |
| `inline_decimal` | 7.75 → 7.77 | 19.93 → 19.98 | 5.29 |
| `owned_decimal` | 43.50 → 9.51 | 312.36 → 28.68 | 8.36 |
| `inline_text` | 5.23 → 5.24 | 10.83 → 11.01 | 3.90 |
| `owned_text` | 39.92 → 7.86 | 200.87 → 43.19 | 5.13 |
| `bool_group_by` | 7.26 → 5.59 | 23.97 → 5.81 | 0.58 |
| `float_groups` | 28.18 → 10.09 | 235.06 → 32.00 | 14.41 |
| `projection_top` | 5.36 → 1.55 | 26.16 → 5.92 | 0.06 |
| `direct_distinct` | 18.05 → 2.08 | 70.56 → 6.55 | 20.88 |
| `count_distinct` | 19.62 → 1.93 | 96.44 → 6.82 | 23.37 |
| `control_join_top` | 16.80 → 1.76 | 95.52 → 16.87 | 3.70 |
| `join_aggregate` | 13.85 → 1.66 | 79.13 → 19.29 | 3.31 |
| `owned_window` | 2.43 → 0.27 | 9.02 → 1.58 | 0.39 |
| `membership_in` | 6.15 → 0.96 | 31.54 → 4.80 | 2.13 |
| `membership_any` | 8.91 → 0.96 | 34.21 → 4.81 | 2.10 |
| `union_top` | 3.32 → 0.51 | 17.22 → 3.25 | 0.62 |

The repository comparison matched 51 measurements. It classified
27 as improvements, 22 within the 5% noise band and 2 as regressions.
TypeScript's inline integer control took 23.3% longer. A
[repeat](parity/repeat.jsonl) took 4.37 ms against 3.11 ms at baseline.
The integer fold itself is unchanged and both traces show 431 batches
and 100,000 rows. The timing loss remains unexplained. The other flagged
change was Go's owned window, up 7.5% or 0.027 ms. The repeat ratios to
Go were 0.83× for Rust and 4.15× for TypeScript.

TypeScript's aggregate join took 44.27 ms in an intermediate run after
adding decimal keys. Separating the match fold from key handling and
moving the equality helper out of the probe loop brought that back to
19.29 ms and 19.67 ms in the two final runs. The latest change also
lets the membership reader build its ordered scalar list directly from
owned blocks. The result still carries one scalar value per element.

## What changed in each area

1. Owned CTEs carry nullable coefficients and UTF-8 through the grouped
   reader. The [previous trace](../2026-12-23-tuples/parity/trace.tsv)
   showed 265,536 spool pushes for decimal and 200,256 for text in each
   port. The [new trace](parity/trace.tsv) shows zero and records 100,000
   owned rows written and read on each query.
2. Inner and left joins keep pairs of positions through residual tests,
   exact integer SUM and COUNT, or ordering. The two integer join probes
   dropped from 230,000 and 150,002 spool pushes to zero. Decimal equality
   uses framed canonical keys across scales and retains the input scale
   for output. Hash collisions still incur candidate work.
3. Filtered integer top-K rejects a strictly losing first key before
   reconstructing a projection. Equal and missing keys still reach the
   heap. This query has the largest relative gap to Go even after the
   reduction in work.
4. Direct groups carry Boolean and floating-point keys and extrema.
   NaNs and signed zeros use SQL grouping rules. The supplemental branch
   query combines a checked narrowing cast with CASE and COALESCE.
5. The two direct DISTINCT queries use nullable integer sets. They now
   avoid 220,004 and 200,002 pushes respectively. Scalar IN and equality
   ANY read the same ordered representation and batch comparison charges
   only with sufficient headroom.
6. The ROW_NUMBER reader reuses the final ordering when keys and NULL
   placement match. In the partitioned case, OFFSET 514 cuts across a
   partition of four. The reader restores the first surviving rank before
   returning the ten rows.
7. UNION ALL keeps 20,000 arm rows in owned blocks, then orders and slices
   their positions. The new reader counters cover window, set, join and
   membership inputs in addition to aggregation. A zero spool count alone
   could miss a conversion here.

## Additional controls

[Timings](resident/summary.jsonl) in milliseconds and a separate
[trace](resident/trace.tsv). Each owned reader consumed 10,000 values.
The decimal join keys use scales two and four. The inputs contain NULLs
and repeated values.

| Query | Rust | TypeScript | Go |
| --- | ---: | ---: | ---: |
| `decimal_join` | 2.96 | 43.63 | 5.08 |
| `decimal_left` | 3.31 | 38.42 | 5.58 |
| `owned_join` | 1.68 | 22.24 | 3.94 |
| `derived_mixed` | 1.31 | 16.30 | 1.31 |
| `partitioned` | 0.46 | 3.32 | 1.10 |
| `branch` | 0.64 | 4.99 | 0.39 |
| `owned_distinct` | 0.25 | 0.89 | 0.31 |
| `owned_count` | 0.22 | 1.26 | 0.24 |
| `one_in` | 0.17 | 1.30 | 0.17 |
| `many_in` | 0.96 | 5.59 | 2.11 |
| `one_any` | 0.17 | 1.21 | 0.20 |
| `many_any` | 0.96 | 5.25 | 2.10 |

The one-probe controls include producing and converting 10,000 right-hand
values and one late hit. Subtracting that time from the 128-probe case
estimates the additional 127 probes plus the extra outer scan and filter
work. The differences were 0.79 ms for IN and 0.79 ms for ANY
in Rust and 4.29 ms and 4.04 ms in TypeScript.
The outer spool still records four pushes with one probe and 258 with
128. The [memory contract](../../../../spec/design/memory.md) excludes
an additional membership index under an active memory ceiling.

## Boundaries

The clearest remaining common opportunity is filtered top-K. Both ports
still visit the scan and evaluate the predicate, even though fewer rows
reach the heap. In TypeScript the cross-scale joins also remain expensive.
Profile the probe loop and key construction separately before introducing
another representation.

The [eligibility rules](../../../../spec/design/go-typed-execution.md#resident-operators-in-rust-and-typescript)
describe the retained paths. They include direct one-column integer
DISTINCT, a single hash key, one leading integer window partition key,
and compatible two-arm integer UNION ALL. Mixed owned aggregation can
forward a derived permutation of its columns. Other layouts, conversions,
unsupported expressions and plans that exceed resident capacity keep
the ordinary execution and spill rules. The trace recorded no scratch
files on these probes. Forced-spill conformance exercises the handover.

## Reproduction

The [original suite](parity/environment.json) and [additional cases](resident/environment.json)
use the same toolchains and CPU. The limits are one
billion cost units and one billion query bytes, with 64 MiB each for
the page cache and work memory. Each timing is the median of five fresh
process means, each with two warmups and five timed executions. Run the
commands serially, substituting each timing directory for its variable.

```sh
BENCH_CPU=2 mise run bench:typed-executor --parity
BENCH_CPU=2 mise run bench:typed-executor --parity --trace "$parity"
mise run bench:diff "$parity" bench/typed-execution/results/2026-12-23-tuples/parity
BENCH_CPU=2 mise run bench:typed-executor --resident
BENCH_CPU=2 mise run bench:typed-executor --resident --trace "$resident"
```
