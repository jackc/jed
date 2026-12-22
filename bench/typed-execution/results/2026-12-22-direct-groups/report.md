# Direct grouped scans with typed output

The [resident window](../../../../spec/design/go-typed-execution.md#direct-resident-group-output-in-rust-and-typescript)
now accepts finalized columns from a base-table fold. The scan still
uses its existing group index and accumulators. Results below cover
file-backed execution with both cost and query-memory ceilings enabled.

## Timings

Compare the [baseline](before/summary.jsonl) at `6a0ba7961` with the
[final run](summary.jsonl) at `49f7e70d9`. Both ran the expanded
[plan](../../plan.json) on CPU 2, with a 64 MiB page cache, 64 MiB of
work memory and ceilings of one billion cost units and one billion
query-memory bytes. The [environment](environment.json) records the
toolchain. TypeScript ran synchronously on Node.

Times in milliseconds are medians of five process means. Each direct
case had six warmups and eleven measured executions per process.

| Direct scan | Rust before → after | Time change | TypeScript before → after | Time change | Go control change |
| --- | ---: | ---: | ---: | ---: | ---: |
| Primary-key range, 521 groups | 1.125 → 1.073 | −4.6% | 9.176 → 10.189 | +11.0% | +1.9% |
| Integer HAVING and rank | 28.605 → 22.881 | −20.0% | 172.856 → 159.175 | −7.9% | +2.8% |
| Decimal SUM and AVG | 15.492 → 14.162 | −8.6% | 91.130 → 81.311 | −10.8% | −2.9% |
| Computed key and text extrema | 41.301 → 30.146 | −27.0% | 373.975 → 349.735 | −6.5% | −0.6% |

## Alternating builds

The [Rust](rust-pairs.json) and [TypeScript](ts-pairs.json) samples
record process means in ns for four pairs. The baseline ran first in
rounds one and three, second in two and four. Rust used ten warmups
and 21 measured executions. TypeScript used the plan counts except
for the range query, which used 35 warmups and 51 measured executions.

| Median paired time change | Rust | TypeScript |
| --- | ---: | ---: |
| Primary-key range | −4.2% | −1.6% |
| Integer HAVING and rank | −9.7% | −7.1% |
| Decimal SUM and AVG | −8.3% | −14.2% |
| Computed key and text extrema | −24.5% | −11.5% |

All three 16,384-group queries improved in every pair on both ports.
The TypeScript range query varied from −4.8% to +10.0% in pairs.
Its timing is inconclusive. The ungrouped `full_scan_relation_chain`
control took 2.9% longer in Rust and 2.3% longer in TypeScript across
the paired medians. The smaller Rust text grouping took 2.1% longer.

## Work and accounting

The [initial](before/trace.tsv) and [final](trace.tsv) traces count
physical operations separately from timing. For each query below both
ports now build ten synthetic rows from typed columns. The old direct
fold built rows outside the typed row counter, so the before comparison
uses spool pushes. All groups still finalize before filtering or ranking.

| Query | Spool pushes per port before → after | Cost | Peak charged bytes |
| --- | ---: | ---: | ---: |
| `resident` | 1,563 → 0 | 50,033 | 200,064 |
| `control_ghaving_rank` | 40,765 → 0 | 924,648 | 11,534,336 |
| `control_totals_pair` | 49,152 → 0 | 300,382 | 6,032,272 |
| `base_text_rank` | 65,536 → 0 | 2,393,254 | 13,284,808 |

The 16 KiB spill control still created 15 scratch files per core and
returned the same ordered answer as the resident range query. The direct
integer and text ranks matched the equivalent CTE and derived queries.
All 69 records preserved workload fingerprints, ordered checksums, row
counts, costs and peak charged memory. The peaks are logical reservations.

The integer rank still took 22.881 ms in Rust and 159.175 ms in
TypeScript. Grouping the same data through the materialized CTE took
6.979 ms and 15.769 ms respectively. Both routes now avoid output spools,
so the next comparison should isolate scan, grouping and accumulation.
