# Chained integer projections and grouping

[Typed integer chains](../../../../spec/design/go-typed-execution.md#integer-chains-and-grouping-in-rust-and-typescript)
eliminated input row construction on all three target workloads in Rust
and TypeScript. The two grouped queries now push only the 64 final groups
through the three output and ordering steps.

## Prepared execution with both limits

Milliseconds per execution, median of five process means. Compare the
[owned CTE baseline](../2026-12-22-owned/report.md) at `f0579c330` with
`34d44e12e` on CPU 2. Both used the [same plan](../../plan.json), 64 MiB
page cache, one billion cost units and one billion query-memory bytes.
TypeScript ran synchronously on Node. See the [environment](environment.json)
and [individual rounds](summary.jsonl).

| Query | Rust before | Rust after | Speedup | TS before | TS after | Speedup |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Whole fold, `full_scan_relation_chain` | 13.871 | 2.335 | 5.94× | 94.071 | 4.768 | 19.73× |
| Inline, `full_scan_chainpipe_group` | 15.962 | 3.679 | 4.34× | 118.090 | 12.609 | 9.37× |
| Owned, `full_scan_chainpipe_materialized` | 11.488 | 3.144 | 3.65× | 72.549 | 12.166 | 5.96× |

All 51 records matched the baseline on workload fingerprint, checksum,
result count, cursor cost and peak charged memory. The separate [trace](trace.tsv)
also checked session cost deltas. The counts below apply to both ports.

| Query | Packed rows before → after | Spool pushes before → after | Cost | Peak bytes |
| --- | ---: | ---: | ---: | ---: |
| Whole fold | 100,000 → 0 | 0 → 0 | 677,490 | 160 |
| Inline | 83,986 → 0 | 192 → 192 | 662,700 | 28,672 |
| Owned | 0 → 0 | 50,880 → 192 | 700,700 | 8,509,536 |

The inline windows stop after 83,986 source rows. The owned reader consumes
all 38,000 retained rows once. Removing the two intermediate spools saves
50,688 pushes. The memory charge still accounts for the logical overlap
of the reference, intermediate result and resident blocking phases.

## Controls and scope

The five-round diff flagged two TypeScript controls. The short derived
scan took 5.1% longer and resident grouping took 5.0% longer. In
[four alternating pairs](ts-pairs.json) of the complete plan on CPU 2,
both differences narrowed to +1.3% by median. The arrays give process
means in ns, starting with the baseline build `9e6e95341` in the first
pair and reversing order each round. All three target queries improved
in every pair. The largest Rust control increase was 1.7%.

This pass covers forward full scans and resident integer groups, including
a projection over owned blocks. On spill, an unsafe integer conversion or
a possible cost or arithmetic error, the ordinary evaluator can repeat
work from the beginning of the attempted fold. The timings measure the
successful resident case. The text extrema chain still reconstructs
91,776 packed rows in each port. The decimal totals query reconstructs
100,000 and makes 49,152 spool pushes.
