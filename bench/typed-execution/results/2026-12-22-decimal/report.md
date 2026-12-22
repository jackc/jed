# Exact decimal arithmetic and grouped totals

The [fixed decimal chain](../../../../spec/design/go-typed-execution.md#fixed-decimals-in-rust-and-typescript-inline-chains)
projects a nullable `numeric(12,2)` price times a bigint quantity.
The products exceed the safe integer range of a JavaScript number.
SUM and AVG share one exact running total and non-NULL count per group.
The cost and query-memory accounts still see two logical aggregates.

## Prepared execution with both limits

Median of five process means in milliseconds per execution of
`control_totals_pipeline`. Compare the [text baseline](../2026-12-22-text/report.md)
at `f00c9be7a` with `f5c7964ce`. The same [plan](../../plan.json)
used six warmups and eleven measured executions per worker on CPU 2.
The page cache and work memory were each 64 MiB. The cost and query-memory
ceilings were one billion units and one billion bytes respectively.
TypeScript ran synchronously on Node. See the [environment](environment.json)
and [round means](summary.jsonl).

| Core | Before | After | Speedup |
| --- | ---: | ---: | ---: |
| Rust | 26.149 | 10.804 | 2.42× |
| TypeScript | 333.143 | 103.085 | 3.23× |
| Go control | 7.986 | 7.970 | 1.00× |

All 51 timing records matched the baseline's workload fingerprint, answer
checksum, row count, cursor cost and peak query charge. The independent
[trace](trace.tsv) also matched session deltas to cursor costs. Each core
processed 100,000 rows in 530 typed batches, with zero packed rows
reconstructed, 1,532,543 cost units, a 6,553,600-byte peak and no spill
files. Both ports had reconstructed 100,000 rows each in the baseline.

The query forms 16,384 groups and returns ten rows in key order. Rust and
TypeScript still push 49,152 rows through spools during group output and
ordering. Go has zero spool pushes here. The trace counts operations and
does not attribute time to them.

## Controls and alternating runs

In [four pairs](pairs.json) per experiment, the baseline ran first in
rounds one and three. Arrays contain process means in nanoseconds in
round order. Percentages below are medians of the paired changes.

- The initial Rust version (`f17072956`, `rust-pairs`) slowed the whole
  and grouped integer chains by 3.9% and 3.5%. Skipping the empty decimal
  program (`rust-focus`, the change in `f5c7964ce`) brought the differences
  to −0.2% and +1.0%. Both runs used ten warmups and 21 measured iterations
  on the five listed cases. In the final five-round plan every other Rust
  case was within 0.7% of baseline.
- The TypeScript implementation is identical at both revisions.
  In the full plan (`ts-pairs`) decimal totals improved in every pair by
  66–69%. The integer and text chains were within 0.4% by paired median.
  The separate resident grouping control took 16.1% longer in the final
  five-round run and 18.1% longer by paired median. That query reads a
  base table directly. Running it alone with 25 warmups and 50 measured
  iterations (`ts-focus`) gave −1.2%. This leaves the full-plan slowdown
  unexplained. The spill control took 1.6% longer in the final plan.
