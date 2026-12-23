# Decimal predicates in Rust and TypeScript

[Comparing decimal coefficients directly](../../../../spec/design/go-typed-execution.md#decimal-predicates-in-rust-and-typescript)
reduced elapsed time by 54–68% in Rust and 72–90% in TypeScript on six
prepared queries. The largest gain came from filtering a computed alias
before grouping. Both cores now keep all 50,000 projected products in
typed execution and update SUM only for the 37,900 matches.

## Timings

Each cell gives milliseconds per execution including cursor drain,
from the [baseline](before/summary.jsonl) (`95e8d0d3c`) to the
[updated build](after/summary.jsonl) (`c34829e58`). Each LIMIT query
returned 100 rows and each grouped query returned ten. Percentages use
the unrounded times.

| Predicate and consumer | Rust | TypeScript |
| --- | ---: | ---: |
| `price >= 0.125` before LIMIT | 1.993 → 0.925 (−53.6%) | 9.711 → 2.039 (−79.0%) |
| `price*v` against a constant before LIMIT | 1.518 → 0.619 (−59.2%) | 8.754 → 2.438 (−72.2%) |
| Product alias in a reverse scan | 1.723 → 0.664 (−61.4%) | 9.968 → 2.269 (−77.2%) |
| `w*n >= u*0.01` with 16-byte decimals | 1.650 → 0.543 (−67.1%) | 10.123 → 2.070 (−79.6%) |
| Product before direct GROUP BY | 18.014 → 8.368 (−53.5%) | 64.946 → 16.249 (−75.0%) |
| Product alias before GROUP BY | 11.457 → 3.697 (−67.7%) | 79.630 → 8.300 (−89.6%) |

The [plan](../../plan.json) ran serially on CPU 2 with a one-billion-unit
cost ceiling, one-billion-byte query memory ceiling, 64 MiB work memory
and a 64 MiB page cache. Each query had six warmups and eleven timed
executions. We report the median of five fresh process means. The
[baseline](before/environment.json) and [updated](after/environment.json)
workers used the same toolchains and workload fingerprint.

## Work and accounting

All 174 records in the [before](before/trace.tsv) and [after](after/trace.tsv)
traces agree on result count, ordered checksum, statement cost, session
cost delta and peak charged memory. The other 52 queries also preserved
every execution counter. Peak charges exclude temporary execution scratch
and caller-owned rows.

| Query | Positions visited | Generic input rows before → after | Statement cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| Stored price | 18,575 | 18,575 → 0 | 59,339 | 0 |
| Product | 10,549 | 10,549 → 0 | 109,793 | 0 |
| Reverse alias | 10,848 | 10,848 → 0 | 112,530 | 11,600 |
| Two wide products | 6,475 | 6,475 → 0 | 125,330 | 0 |
| Direct groups | 100,000 | 0 → 0 | 1,264,037 | 6,320 |
| Alias groups | 50,000 | 50,000 → 0 | 830,827 | 5,888 |

Both cores stopped at the original LIMIT positions without spooling
rows or opening scratch files. The reverse producer skipped 300 positions
before computing 10,548 products. The two-sided comparison executed
12,950 multiplications, including calls with NULL operands.

The direct grouped scan already avoided full input rows. It now evaluates
the predicate and updates groups in the same typed batches. The trace
checks 100,000 products and 75,799 additions. The grouped alias query
executes its product once per producer row and reads the same slot for
filtering and accumulation.

## Controls and query order

In the standard run, the TypeScript wide projection without a decimal
filter took 6.5% longer (2.455 → 2.613 ms). The grouped aliases control
took 2.0% longer. The largest Rust control slowdown was 1.2%. The
unchanged Go product filter took 5.7% longer. The other Go timings
moved by less than 2%.

We investigated the TypeScript controls using pairs of fresh Node
processes on CPU 2, alternating which revision ran first. The linked
files give per-process means in nanoseconds in query order. Each
percentage compares medians against the baseline from the same run.

* Six pairs with [windows first](ts-initial-windows.json) and
  [aggregates first](ts-initial-aggregates.json) compared the initial
  implementation (`42d29c9eb`) with `95e8d0d3c`. The 16-group SUM/AVG
  control (`decimal_few`) took 4.8% and 11.4% longer respectively.
* TypeScript now reuses the previous total's width when like-signed
  addition stays within that width. Four further pairs with
  [windows first](ts-width-windows.json) and
  [aggregates first](ts-width-aggregates.json) tested this change
  (labelled `candidate`, before formatting). The same control took 1.3%
  less time and 4.5% more time respectively. The wide projection changed
  by −5.5% and +0.3%.
* All six decimal filters improved in every pair. Some controls remained
  sensitive to order. With aggregates first, the integer OFFSET control
  rose from 1.783 to 2.261 ms (+26.8%, individual pairs −16.9% to +44.5%).
  With windows first it took 1.4% less time. The chained decimal projection
  changed by +4.9% and −7.2% in those orders.

## Reproduction

Run each command separately on an idle host at both revisions. The first
command reproduces the timing table. The second changes the query order.
Compare matching orders with `mise run bench:diff`. The trace uses all
58 queries.

```sh
BENCH_CPU=2 mise run bench:typed-executor --decimal-only
BENCH_CPU=2 mise run bench:typed-executor --decimal-only --aggregates-first
BENCH_CPU=2 mise run bench:typed-executor --trace
```
