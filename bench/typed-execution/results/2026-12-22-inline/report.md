# Inline integer aggregates in Rust and TypeScript

The [first port](../../../../spec/design/go-typed-execution.md#first-rust-and-typescript-port)
removes 100,000 packed row reconstructions per execution from each of
three workloads. Both cores now read the full input in 431 batches, even
when the outer filter rejects every product. The batch count reflects
this fixture's leaf boundaries. The benchmark checks input coverage and
row reconstruction independently of batch size.

## Prepared execution with both limits

Median of five process means in milliseconds, comparing the
[baseline](../2026-12-22/report.md) at `50dc2a314` with `aa12210c9`.
The [plan](../../plan.json) and toolchains are unchanged. Each worker
used CPU 2, a warm cache, and ceilings of one billion cost units and one
billion query-memory bytes. TypeScript timings use synchronous Node.

| Query | Rust before | Rust after | Speedup | TS before | TS after | Speedup |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Derived table | 11.163 | 1.133 | 9.85× | 64.982 | 2.843 | 22.86× |
| Inline CTE | 11.039 | 1.143 | 9.66× | 66.044 | 3.085 | 21.41× |
| Empty selection | 11.596 | 1.115 | 10.40× | 60.918 | 2.379 | 25.61× |
| Direct aggregate control | 5.858 | 5.868 | 1.00× | 15.061 | 14.930 | 1.01× |

All 51 [timing records](summary.jsonl) match the baseline's fingerprints,
answers, row counts, cursor costs and peak charges. A separate
[trace](trace.tsv) verified those records and session costs. Derived
and inline each charge 389,658 units, with peaks of 96 and 192 bytes
respectively. Empty selection charges 342,298 units and peaks at 96
bytes. These peaks measure logical query accounts and exclude transient
scratch. See the [environment](environment.json) and
[reproduction steps](../../../README.md#typed-execution).

## Controls

The five-round diff flagged TypeScript mixed top-K at +5.6%, resident
grouping at −5.3% and the materialized CTE at −10.0%. None used the new
batch path. To isolate this change, [eight process pairs](control-pairs.json)
compared the immediate parent `2a1e2bef0` to `aa12210c9` on the same
fixture and CPU. The first process alternated each round, starting with
the parent. Each process ran mixed top-K (25 warmups, 45 timed drains),
resident grouping and the materialized CTE (10 warmups, 15 timed drains
each), in that order. Each array holds one process mean in ns per round.

| TypeScript control | Parent median ms | Port median ms | Change |
| --- | ---: | ---: | ---: |
| Mixed top-K | 10.900 | 10.955 | +0.5% |
| Resident grouping | 6.474 | 6.832 | +5.5% |
| Materialized CTE | 110.029 | 109.533 | −0.5% |

Mixed top-K and the materialized CTE stayed within 1% on recheck.
Resident grouping reversed direction, so its change remains inconclusive.
The shorter workload list changes Node warmup history. Compare timings
within each experiment.

The materialized control still rebuilds 100,000 rows and pushes 94,722
rows to spools in each core. Owned blocks with independent readers are
the next planned boundary. The direct aggregate already avoids packed
row reconstruction, but is now slower than either inline form. It is
also a candidate for sharing the integer fold.
