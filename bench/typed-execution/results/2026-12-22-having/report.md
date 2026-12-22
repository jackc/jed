# Filtering and ranking typed groups

The [plan](../../plan.json) adds three queries with 100,000 source rows,
16,384 groups and a ten-row output window. Both builds used the expanded
plan and the same four fixtures. Compare the [baseline](before/summary.jsonl)
at `5d0261ce9` with the [final run](summary.jsonl) at `7316ed3c3`.

## Prepared execution with both limits

Times are median process means in milliseconds over five rounds. Each new
case ran six warmups and eleven measured executions per process on CPU 2.
The page cache and work memory were each 64 MiB. Both the cost ceiling and
query-memory ceiling in bytes were one billion. TypeScript ran synchronously
on Node. See the [environment](environment.json) for tool versions.

| Query | Rust before → after | Time change | TypeScript before → after | Time change | Go control change |
| --- | ---: | ---: | ---: | ---: | ---: |
| Materialized integer CTE | 8.935 → 6.992 | −21.8% | 36.516 → 16.625 | −54.5% | −1.1% |
| Decimal SUM ranked after filtering AVG | 16.063 → 12.007 | −25.2% | 112.677 → 94.930 | −15.8% | −0.3% |
| Concatenated text extrema | 19.427 → 13.681 | −29.6% | 121.554 → 90.470 | −25.6% | 0.0% |

## Work and accounting

The [baseline trace](before/trace.tsv) built all 16,384 synthetic group rows
in Rust and TypeScript. The [final trace](trace.tsv) built ten in each.
The [group output path](../../../../spec/design/go-typed-execution.md#having-and-computed-keys-in-rust-and-typescript-inline-chains)
still finishes every group and evaluates every surviving sort expression.
The scalar evaluator reads referenced slots through a reusable scratch row.
Typed columns hold the keys while positions determine the output window.

| Query | Spool pushes per port before → after | Cost units | Peak charged bytes |
| --- | ---: | ---: | ---: |
| `control_ghaving_cte` | 40,765 → 0 | 1,124,648 | 37,025,792 |
| `decimal_rank` | 65,536 → 0 | 2,499,067 | 11,665,408 |
| `text_rank` | 65,536 → 0 | 2,493,254 | 12,236,232 |

All 60 records retained their workload fingerprint, row count, ordered
checksum, cost and peak charged memory. These peaks measure logical
reservations. The trace checks session deltas against cursor costs.

## Controls

The first Rust build slowed down the smaller integer and text chains.
Its release binary called the integer projection evaluator inside the
per-slot loop. Keeping that evaluator inline recovered both controls.
The final five-round run took 1.2% and 5.6% less time respectively.

The [Rust paired samples](rust-pairs.json) give process means in ns for
eight cases with ten warmups and 21 measured executions. The old build
ran first in rounds one and three and second in rounds two and four.
Median paired time changes were −0.9% and −6.0% for the smaller chains
and +0.2% for decimal totals without HAVING. The three new cases took
21.8%, 25.1% and 31.0% less time respectively.

In the five-round run the TypeScript direct aggregate and mixed top-K
controls took 2.2% and 2.5% longer. The unchanged Go spill control took
5.6% longer. These queries bypass the changed group output path.
The resident base-table grouping control still made 1,563 spool pushes
in each port for 521 groups.
