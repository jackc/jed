# Materialized integer CTEs in Rust and TypeScript

The [owned block implementation](../../../../spec/design/go-typed-execution.md#owned-integer-ctes-in-rust-and-typescript)
writes nullable integer results once. Readers can apply different filters
without copying or modifying the producer's columns. The shared query
sums positive products and counts negative ones in separate subqueries.
It improved by **21.32× in Rust** and **35.07× in TypeScript**.

## Prepared execution with both limits

Median of five process means in milliseconds per execution. Compare the
[inline baseline](../2026-12-22-inline/report.md) at `aa12210c9` to
`f0579c330`. The [workload plan](../../plan.json), CPU 2, toolchains and
limits stayed the same. Each worker used a 64 MiB cache and ceilings of
one billion cost units and one billion query-memory bytes. TypeScript
measurements use synchronous Node.

| Query | Rust before | Rust after | Speedup | TS before | TS after | Speedup |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| One reader, `owned` | 22.024 | 1.336 | 16.48× | 105.410 | 3.279 | 32.14× |
| Two readers, `full_scan_relation_shared` | 36.283 | 1.702 | 21.32× | 152.929 | 4.361 | 35.07× |
| Limited input, `full_scan_chainpipe_materialized` | 25.487 | 11.488 | 2.22× | 133.013 | 72.549 | 1.83× |

All 51 [timing records](summary.jsonl) matched the prior fingerprints,
answer checksums, row counts, cursor costs and peak charges. The separate
[trace](trace.tsv) agreed with those records and verified session charges.
See the [environment](environment.json) and [benchmark instructions](../../../README.md#typed-execution).
Use `bench/typed-execution/results/2026-12-22-inline` as the comparison
directory for this change.

## What changed

The following counts apply to each of Rust and TypeScript. A read counts
an input position examined by the typed aggregate reader, including
positions the predicate rejects. Peak bytes measure the logical query
account. Physical allocations and transient scratch can differ.

| Query | Packed rows before → after | Rows written to blocks | Typed reads | Spool pushes before → after | Cost | Peak bytes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| One reader | 100,000 → 0 | 47,360 | 47,360 | 94,722 → 1 | 437,018 | 9,093,120 |
| Two readers | 100,000 → 0 | 100,000 | 200,000 | 292,422 → 2 | 792,638 | 15,757,600 |
| Limited input | 83,986 → 0 | 38,000 | 0 | 50,880 → 50,880 | 700,700 | 8,509,536 |

The first two queries still spool one final group per reader on the
file-backed host. For the third query, the writer honors both windows
and stops at the last demanded input. Its reader still converts the
blocks to rows for a derived projection and grouped fold. This is the
next transition to investigate.

## Checks on other workloads

[Intermediate measurements](diagnostics.json) explain the two follow-up
changes. Each array contains per-process means in ns. Pairs ran in
alternating order on CPU 2 against the same fixture, beginning with the
pre-port build `3335b3f4b`, which adds only results to the inline baseline.

- The first port (`568bdb4f9`) slowed Rust direct aggregation by 25.6%
  and resident grouping by 8.0% in eight pairs. CPU samples showed more
  time in generic value cloning. Copying integer and NULL slots directly
  in the guarded evaluator (`99f5010a8`) brought both below baseline.
  Each Rust process ran direct, resident and owned with ten warmups
  and 42 measured drains each. In the final five-round benchmark the
  direct and resident controls improved by 16.9% and 7.7%.
- TypeScript's limited chain showed little difference in isolation
  (eight pairs, ten warmups and ten measured drains), but took 13.3%
  longer after running the preceding workloads in plan order (six pairs,
  standard settings). That comparison used `568bdb4f9`. Feeding the
  limited producer directly into the writer eliminated packed row
  expansion and improved the complete query in both cores.

The final five-round diff flagged two TypeScript controls. The ordinary
derived chain took 5.4% longer and the forced spill took 7.2% longer.
Across [four alternating pairs of the full plan](ts-pairs.json), the
differences narrowed to +3.7% and +1.6%. Other controls also varied.
The derived, inline grouped and mixed top-K cases were +11.6%, +7.3%
and +8.6% in this recheck versus −5.3%, −1.8% and +0.9% in the five-round
run. No TypeScript control slowed by over 5% in both comparisons.
The three materialized cases improved in both.
