# Streaming decimal GROUP BY keys

A 100,000-row query grouping by `price*v` and summing the same product
fell from 42.10 to 7.23 ms in Rust and from 244.78 to 16.38 ms in
TypeScript. Each core charged 3,349,653 cost units in both builds.
The peak query account fell from 37.8 MB to 2.7 MB.

The [shared grouping schedule](../../../../spec/design/memory.md#54-lanes)
now admits decimal keys in all three cores. This lets eligible scans
and inline producers feed groups directly. Rust and TypeScript also use
[one coefficient column](../../../../spec/design/go-typed-execution.md#decimal-grouping-keys-in-rust-and-typescript)
per fixed-scale key and share arithmetic with aggregate operands.
Go can use its existing typed key reader on the new schedule. These
measurements include the combined effect of the schedule and the
implementation changes.

## Elapsed time

Each cell shows milliseconds per execution, including cursor drain,
from [35fa287c8](before/summary.jsonl) to [3e74d3783](after/summary.jsonl).
All five queries order groups and return ten rows.

| Group key | Rust | TypeScript | Go |
| --- | ---: | ---: | ---: |
| Stored price | 31.93 → 7.08 | 173.90 → 16.94 | 40.93 → 6.94 |
| Stored 16-byte coefficient | 2.88 → 0.60 | 10.17 → 2.42 | 4.73 → 0.38 |
| Product shared with SUM | 42.10 → 7.23 | 244.78 → 16.38 | 67.93 → 8.03 |
| Product from an inline CTE | 17.63 → 3.50 | 112.21 → 8.37 | 24.20 → 3.20 |
| Addition over a derived product | 22.94 → 4.30 | 140.25 → 10.36 | 33.14 → 3.73 |

Across 25 queries and three cores, `bench:diff` classified 23 comparisons
as improvements, 52 as noise and none as regressions. All 15 decimal
grouping comparisons improved. The other 20 queries are controls.
Changes in their timings can include process and build variation.

## What the traces show

The [before](before/trace.tsv) and [after](after/trace.tsv) runs agree
on result checksums, row counts, statement costs and session cost deltas
for all 69 queries. All three cores agree on the peaks in each build.
Only the five new cases changed peaks. The table reports logical query
account bytes, which do not measure process memory.

| Group key | Inputs | Before, bytes | After, bytes | Cost units |
| --- | ---: | ---: | ---: | ---: |
| Stored price | 100,000 | 32,757,824 | 5,600,896 | 1,118,332 |
| Stored 16-byte coefficient | 10,000 | 4,762,696 | 58,360 | 263,784 |
| Product shared with SUM | 100,000 | 37,775,984 | 2,694,728 | 3,349,653 |
| Product from an inline CTE | 50,000 | 11,418,168 | 1,984,512 | 1,396,394 |
| Addition over a derived product | 50,000 | 13,953,384 | 2,513,136 | 1,661,721 |

In Rust and TypeScript, each case fed all input positions through typed
batches, materialized ten output rows and pushed zero rows to spools.
The shared product took 100,000 multiplications including NULL propagation
and 94,737 non-NULL total updates. The derived key took 50,000 products
and 50,000 additions. Go still pushed 306 rows to in-memory spools in
the 16-byte case. Neither build wrote scratch files for these five cases.
The [shared corpus](../../../../spec/conformance/suites/subquery/pipeline_decimal_keys.test)
also exercises spill, oversized products, mixed scales and limit errors.

## Reproduction

Run the [plan](../../plan.json) serially on an idle machine at each
revision. Timings are medians of five fresh process means with six
warmups and eleven measured executions per query. The [baseline](before/environment.json)
and [updated build](after/environment.json) used the same toolchains,
CPU 2, 64 MiB each of work memory and page cache, a one-billion-unit
cost limit and a one-billion-byte query memory limit.

```sh
BENCH_CPU=2 mise run bench:typed-executor --decimal-only
BENCH_CPU=2 mise run bench:typed-executor --trace
mise run bench:diff "$after" "$before"
```

Use the timing directories for `$after` and `$before`. Tracing runs
separately with instrumentation over the full plan.
