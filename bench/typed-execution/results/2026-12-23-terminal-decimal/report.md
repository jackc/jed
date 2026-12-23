# Terminal decimal windows in Rust and TypeScript

[Streaming fixed decimals through projections](../../../../spec/design/go-typed-execution.md#terminal-decimal-windows-in-rust-and-typescript)
cut elapsed time by 62–71% in Rust and 75–84% in TypeScript across
three prepared queries in two execution orders. Each query returned 100
rows. Both cores stopped at the same position as before and constructed
no generic input rows.

## Elapsed time

Each cell shows milliseconds per execution including cursor drain,
from the [baseline](before/windows-first/environment.json) (`7508bba68`)
to the [updated build](after/windows-first/environment.json) (`a9e0a90b5`).
We used the median of five fresh process means with six warmups and
eleven timed executions of each decimal query per process.

| Decimal workload | Rust, windows first | Rust, aggregates first | TypeScript, windows first | TypeScript, aggregates first |
| --- | ---: | ---: | ---: | ---: |
| Product and addition | 1.913 → 0.725 | 1.910 → 0.725 | 12.081 → 2.648 | 13.101 → 2.942 |
| Reverse chain with a repeated product | 4.713 → 1.348 | 4.716 → 1.354 | 25.686 → 4.058 | 25.566 → 3.982 |
| Two 16-byte decimal inputs | 0.979 → 0.361 | 0.981 → 0.363 | 5.495 → 1.342 | 5.484 → 1.319 |

Workers ran serially on CPU 2 with a 64 MiB page cache, 64 MiB work
memory, a cost ceiling of one billion units and a query memory ceiling
of one billion bytes. A point lookup ran first in both orders. The
[windows-first baseline](before/windows-first/summary.jsonl) and
[result](after/windows-first/summary.jsonl) ran eleven LIMIT queries
before six aggregate controls. The [aggregates-first baseline](before/aggregates-first/summary.jsonl)
and [result](after/aggregates-first/summary.jsonl) reversed the blocks.

## Work and accounting

The [baseline](before/trace.tsv) and [updated](after/trace.tsv) traces
cover the full [52-query plan](../../plan.json). All 156 records preserved
result count, ordered checksum, statement cost, session cost delta and
peak charged query memory. The other 49 queries retained identical
execution counters. The memory account excludes temporary execution
scratch and caller-owned rows.

| Workload | Input positions | Typed decimal operations | Statement cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| Product and addition | 12,149 | 12,249 | 95,843 | 0 |
| Reverse chain | 15,299 | 24,599 | 264,809 | 21,640 |
| Two 16-byte inputs | 8,100 | 200 | 17,481 | 0 |

Rust and TypeScript previously reconstructed one row per visited
position. Both now read these inputs directly without a row spool or
scratch file. Operation counts include calls with NULL operands.

* The producer computes `price*v` at all 12,149 positions. Only 100
  additions survive the consumer's filter and OFFSET.
* The reverse chain skips 300, 500 and 7,500 rows at successive stages.
  It computes 14,999 products once each for two aliases and charges
  both occurrences. It then performs 9,500 additions and 100 subtractions.
* The wide query forwards `w` and `u` through aliases. It computes
  `w*n+u` only on the 100 emitted rows. Go, unchanged in this experiment,
  still reconstructs all 8,100 rows for this query.

The [shared corpus](../../../../spec/conformance/suites/subquery/terminal_decimal.test)
checks display scale, NULLs, integer overflow, cost and memory ceilings
and a carry beyond the bounded coefficient width. Wider intermediates
resume ordinary evaluation at the current position. NoREC compares
typed execution with equivalent CASE predicates in both scan directions.

## Effect on later TypeScript queries

After the windows, the TypeScript inline, owned and chained relation
aggregates took 3.9%, 2.9% and 4.7% longer. With aggregates first their
changes were +0.3%, +0.5% and −0.2%. The direct aggregate took 14.4%
less time with windows first and was flat with aggregates first. Rust's
six aggregate controls changed by at most 1.1% in either order.

We also ran six pairs of fresh Node processes, alternating which build
went first in each pair. Each ran the windows-first sequence followed
by grouped integer, text and decimal controls. The linked files give
process means in nanoseconds, in query order for each revision.

The [initial pairs](ts-initial.json) showed an 8.7% slowdown on
`decimal_repeated` (30.214 → 32.855 ms). TypeScript now reuses operand
widths for multiplication charges and uses the work count to skip
unnecessary coefficient bounds checks. In the [final pairs](ts-final.json)
the slowdown was 1.4% (30.221 → 30.653 ms). The two extra controls
`decimal_few` and `decimal_sum_only` took 1.8% and 2.1% less time.

Some slowdowns persisted in the final pairs. The inline, owned and
chained relation aggregates took 2.5%, 4.3% and 3.5% longer, and
`control_totals_pipeline` took 4.2% longer. The three decimal windows
took 78.4%, 84.6% and 74.9% less time. These comparisons use ratios of
medians. The order dependence makes a single result for the aggregate
controls a poor predictor of performance in a different workload.

## Reproduction

Run each command separately at each revision on an idle host. Compare
matching orders with `mise run bench:diff`. The trace uses the full plan.

```sh
BENCH_CPU=2 mise run bench:typed-executor --terminal-only
BENCH_CPU=2 mise run bench:typed-executor --terminal-only --aggregates-first
BENCH_CPU=2 mise run bench:typed-executor --trace
```
