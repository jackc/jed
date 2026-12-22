# Native accumulation over direct scans

The [direct fold](../../../../spec/design/go-typed-execution.md#native-direct-grouped-folds-in-rust-and-typescript)
uses the same transient slots and aggregate states as an inline chain.
The [previous measurements](../2026-12-22-direct-groups/report.md)
found a large gap between direct integer grouping and a materialized CTE
even after both paths eliminated output spools.

## Prepared execution with both limits

The [baseline](before/summary.jsonl) at `f04190fd6` and the
[final run](summary.jsonl) at `a7de3a4b7` used the same expanded
[plan](../../plan.json), four fixtures and [environment](environment.json).
Each worker ran on CPU 2. The page cache and work memory were each
64 MiB. The ceilings were one billion cost units and one billion
query-memory bytes. TypeScript ran synchronously on Node.

Times in milliseconds are medians of five process means. Each direct
case used six warmups and eleven measured executions per process.

| Direct query | Rust before → after | Time change | TypeScript before → after | Time change |
| --- | ---: | ---: | ---: | ---: |
| 10,000-row primary-key range | 1.073 → 0.487 | −54.6% | 8.701 → 2.463 | −71.7% |
| 80,000-row range, residual predicate and product | 13.790 → 4.408 | −68.0% | 74.282 → 22.822 | −69.3% |
| Integer HAVING and rank | 22.848 → 6.510 | −71.5% | 168.074 → 14.121 | −91.6% |
| Decimal SUM and AVG | 14.160 → 7.865 | −44.5% | 80.217 → 66.639 | −16.9% |
| SUM and AVG of a decimal product | 24.485 → 13.363 | −45.4% | 206.630 → 111.674 | −46.0% |
| Text extrema and computed rank | 30.136 → 13.762 | −54.3% | 356.381 → 90.484 | −74.6% |

The equivalent materialized CTE integer rank took 6.945 ms in Rust
and 15.588 ms in TypeScript. The direct and CTE approaches are now
close. For decimal products, the inline projection computes the product
once and shares the total. It still took less time at 9.418 ms and
84.075 ms respectively. The direct query evaluates each occurrence
of the product independently and owes both logical expression charges.

## Conversion and accounting checks

Both ports had zero typed input batches in the [baseline trace](before/trace.tsv)
for these six queries. The [final trace](trace.tsv) measures the full
scan range before residual filtering. Each port still built only ten
synthetic rows per query with zero packed row reconstructions and zero spool
pushes. These counters allow reads of individual slots.

| Query | Typed inputs | Batches | Cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| `resident` | 10,000 | 43 | 50,033 | 200,064 |
| `base_filtered` | 80,000 | 345 | 821,176 | 197,376 |
| `control_ghaving_rank` | 100,000 | 502 | 924,648 | 11,534,336 |
| `control_totals_pair` | 100,000 | 530 | 300,382 | 6,032,272 |
| `control_totals_expr` | 100,000 | 530 | 1,814,850 | 6,553,600 |
| `base_text_rank` | 100,000 | 458 | 2,393,254 | 13,284,808 |

All 75 records retained their fingerprints, row counts, ordered checksums,
costs and peak charged memory. Peaks measure logical reservations.
The trace also matched session deltas to cursor costs. With 16 KiB of
work memory, the spill control still created 15 scratch files per core.
It took 2.6% longer in Rust, 1.9% longer in TypeScript and 2.0% longer
in unchanged Go. A declined resident attempt can repeat work before
the ordinary fold hands its groups to disk.

## Alternating builds

The [Rust](rust-pairs.json) and [TypeScript](ts-pairs.json) samples give
process means in ns. The baseline ran first in rounds one and three,
second in two and four. Rust used ten warmups and 21 measured executions
per case. TypeScript used the plan counts except for `resident`, which
used 35 warmups and 51 measured executions. The TypeScript samples use
`5b6a12e2b`. Only Rust changed between that revision and `a7de3a4b7`.

All six direct queries improved in every pair. Median paired changes
were as follows.

| Query | Rust | TypeScript |
| --- | ---: | ---: |
| `resident` | −54.6% | −68.2% |
| `base_filtered` | −68.1% | −71.6% |
| `control_ghaving_rank` | −72.0% | −91.4% |
| `control_totals_pair` | −45.7% | −36.1% |
| `control_totals_expr` | −46.0% | −42.6% |
| `base_text_rank` | −58.7% | −74.5% |

The first Rust build added a call per packed integer read and slowed
five controls by around 3%. Inlining the slot decoder into its sole
caller brought their paired changes into the range −1.1% to +0.5%.
TypeScript's `text_rank` and `tiny_limit` controls took 6.1% and 3.2%
longer in the five-round run. Their median paired changes were −2.0%
and +0.7%, with changes in both directions.
