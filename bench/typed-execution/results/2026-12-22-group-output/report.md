# Finalizing and ordering resident groups by position

The [resident group output](../../../../spec/design/go-typed-execution.md#resident-group-output-in-rust-and-typescript-inline-chains)
path finalizes every aggregate in creation order. Rust partitions a vector
of positions and sorts the window. TypeScript retains a heap of positions
through OFFSET + LIMIT for small prefixes and sorts all positions for
larger ones. The cursor builds a synthetic row when it consumes a position.

## Prepared execution with both limits

Median of five process means in milliseconds for `control_totals_pipeline`.
Compare the [decimal baseline](../2026-12-22-decimal/report.md)
at `f5c7964ce` with `9168084d3`. Each worker in the [plan](../../plan.json) ran on
CPU 2 with six warmups and eleven measured executions per round.
The page cache and work memory were each 64 MiB. The ceilings were
one billion cost units and one billion query-memory bytes. TypeScript
ran synchronously on Node. See the [environment](environment.json)
and [round means](summary.jsonl).

| Core | Before | After | Change in time |
| --- | ---: | ---: | ---: |
| Rust | 10.804 | 9.339 | −13.6% |
| TypeScript | 103.085 | 83.314 | −19.2% |
| Go control | 7.970 | 7.960 | −0.1% |

In both ports the [trace](trace.tsv) observed 100,000 inputs, 530 typed
batches, zero packed rows reconstructed and ten group rows built from
16,384 groups. Spool pushes fell from 49,152 to zero. Both the integer
chains (64 groups each) and the text chain (32 groups) now emit without
spooling, down from 192 and 96 pushes respectively. The trace checks the
number of rows built against the output window in each case.

The totals query retained its 1,532,543 cost units and 6,553,600-byte
query-memory peak. This is the logical overlap of the sorter and output
spool. It does not measure heap usage. All 51 records matched the baseline
for workload fingerprint, rows, checksum, cost and peak. The independent
trace also matched session deltas to cursor costs across cores.

## Alternating builds and controls

The [paired samples](pairs.json) give process means in ns. The baseline
ran first in rounds one and three, second in two and four. Percentages
here are medians of the four paired changes. Rust used the five listed
cases with ten warmups and 21 measured executions. TypeScript used the
full plan. Decimal totals improved in every pair, by a median of 13.3%
in Rust and 16.9% in TypeScript.

- The Rust materialized integer chain took 4.4% longer in the five-round
  plan and 0.7% longer in pairs. The text chain varied from −0.6% to
  +22.4% in pairs. The TypeScript derived control took 7.9% longer in
  the plan and 5.7% longer in pairs. The resident grouping control varied
  from +0.1% in the plan to +15.2% in pairs.
- The focused runs used 30 warmups and 75 measured executions each.
  Rust text grouping was flat. The ungrouped Rust integer chain took
  1.7% longer and was slower in all four pairs. TypeScript derived and
  resident controls changed by −0.4% and +1.1%. Neither of those two
  controls enters the new group ordering code.
