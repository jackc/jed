# Sharing decimal arithmetic across grouped aggregates

The [previous direct scan measurements](../2026-12-22-direct-fold/report.md)
found that projecting a decimal product once before grouping saved time
in both ports. With [stage-local sharing](../../../../spec/design/go-typed-execution.md#shared-computed-decimal-operands-in-rust-and-typescript),
the direct query now finishes within 1.1% of the single-projection query
in both Rust and TypeScript.

## Prepared execution with both limits

The [baseline](before/summary.jsonl) at `0b12022f2` and the
[new run](summary.jsonl) at `c25790948` used the same [plan](../../plan.json)
and [environment](environment.json). Each worker ran on CPU 2 with a
64 MiB page cache, 64 MiB of work memory, a one billion unit statement
cost ceiling and a one billion byte query-memory ceiling. TypeScript
ran synchronously on Node. The table shows median elapsed milliseconds
over five fresh processes, each with six warmups and eleven timed executions.

| Grouped query over 100,000 rows | Rust before → after | Change | TypeScript before → after | Change |
| --- | ---: | ---: | ---: | ---: |
| SUM and AVG of `price*v` | 13.368 → 9.534 | −28.7% | 113.076 → 82.633 | −26.9% |
| Product projected once | 9.476 → 9.432 | −0.5% | 83.112 → 83.120 | 0.0% |
| AVG, COUNT and SUM of `price*v+0.250` | 19.779 → 10.867 | −45.1% | 152.187 → 90.683 | −40.4% |
| Same nested expression under three aliases | 19.629 → 10.853 | −44.7% | 151.954 → 89.836 | −40.9% |

## Physical operations and logical charges

The [before](before/trace.tsv) and [after](trace.tsv) traces counted binary
decimal operations including NULL propagation, and additions to exact totals
for non-NULL inputs. The following counts apply to each port independently.

| Case | Binary operations | Total updates | Cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| `control_totals_expr` | 200,000 → 100,000 | 189,474 → 94,737 | 1,814,850 | 6,553,600 |
| `control_totals_pipeline` | 100,000 → 100,000 | 94,737 → 94,737 | 1,532,543 | 6,553,600 |
| `decimal_repeated` | 600,000 → 200,000 | 189,474 → 94,737 | 3,721,129 | 7,602,176 |
| `decimal_aliases` | 600,000 → 200,000 | 189,474 → 94,737 | 3,821,129 | 7,602,176 |

The two product queries now perform the same physical arithmetic.
The direct query still owes two logical products. The inline query owes
one product and one intermediate row per input. SUM and AVG each owe
their logical accumulator work and memory changes in both queries.
All 81 records matched the baseline on ordered checksums, row counts,
cursor and session charges and peak logical memory. Every other trace
counter remained unchanged.

## TypeScript controls

The short integer `resident` control rose from 2.32 to 3.83 ms (+65.3%).
Its baseline round means ranged from 2.14 to 3.88 ms. To check this,
[four alternating pairs](ts-pairs.json) measured ten cases on CPU 2.
The baseline ran first in rounds one and three. Only `resident` used
longer runs of 35 warmups and 51 measured executions. Its paired time
changes were −52.4%, −3.2%, −1.2% and +3.4%. The first baseline
process took 4.22 ms. All seven other processes took 2.00–2.15 ms.
The original slowdown did not reproduce consistently.

The three repeated-expression cases improved in every pair. Median
paired changes were −28.1% for the product, −41.3% for the nested
expression and −41.8% for the three aliases.
