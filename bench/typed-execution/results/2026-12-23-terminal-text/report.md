# Terminal text windows in Rust and TypeScript

[Streaming text through inline projections](../../../../spec/design/go-typed-execution.md#terminal-text-windows-in-rust-and-typescript)
reduced time by 61–73% in Rust and 82–84% in TypeScript on three
prepared queries. Each returned 100 rows. Both cores stopped at the
same input position as before and constructed no generic input rows.

## Elapsed time

Times are milliseconds per execution, including cursor drain.
Each cell compares the median of five fresh process means at the
[baseline](before/windows-first/environment.json) (`150158acd`) and
the [updated build](after/windows-first/environment.json) (`3dcf12b14`).

| Text workload | Rust, windows first | Rust, aggregates first | TypeScript, windows first | TypeScript, aggregates first |
| --- | ---: | ---: | ---: | ---: |
| LIKE prefix with OFFSET | 4.702 → 1.514 | 4.739 → 1.514 | 23.697 → 4.158 | 23.830 → 4.054 |
| Text comparison, integer output | 3.946 → 1.523 | 3.988 → 1.535 | 25.670 → 4.609 | 25.531 → 4.363 |
| Reverse chain with duplicate aliases | 8.257 → 2.199 | 8.283 → 2.213 | 42.444 → 7.224 | 44.545 → 7.198 |

The [plan](../../plan.json) reads the same 100,000-row shipments table
in every core. The first query filters a projected alias using
`LIKE 'sh%'`. The second compares a source column with `'shipped'`
and carries only integers past the scan. Both skip 8,000 matches.
The reverse chain has three separate windows. It mixes a Japanese
prefix, NULL checks and integer arithmetic and returns the same
nullable text twice.

Workers ran serially on CPU 2 with a 64 MiB page cache, 64 MiB work
memory, a cost ceiling of one billion units and a query-memory
ceiling of one billion bytes. The text cases used six warmups and
eleven timed executions per process. Both orders put a point lookup
first. The [windows-first baseline](before/windows-first/summary.jsonl)
and [result](after/windows-first/summary.jsonl) ran eight windows
before six aggregate controls. The [aggregates-first baseline](before/aggregates-first/summary.jsonl)
and [result](after/aggregates-first/summary.jsonl) reversed the blocks.

Rust's reverse integer window took 3.2% and 3.7% longer, about 25–29 µs.
The TypeScript derived aggregate took 3.8% longer with windows first
and 1.8% less time with aggregates first. The short TypeScript derived
window also changed direction (+4.2% and −7.5%). The unchanged Go
control moved by less than 2% for each text query in both orders.

## Input positions and accounting

The [baseline](before/trace.tsv) and [updated](after/trace.tsv) traces
cover the full 49-case plan. All 147 records agreed on result count,
ordered checksum, cursor and session cost and peak charged query memory.
For each text window, Rust and TypeScript previously reconstructed
one packed row for each position below. Both now read the same prefix
directly with no row spool or scratch file.

| Workload | Input positions | Statement cost | Peak charged bytes |
| --- | ---: | ---: | ---: |
| Prefix | 28,347 | 65,048 | 0 |
| Comparison | 20,250 | 149,632 | 0 |
| Reverse chain | 20,805 | 274,887 | 16,824 |

The memory account excludes temporary execution scratch and caller-owned
rows. Rust keeps up to four distinct source text references on the stack
and uses a temporary vector for wider inputs. TypeScript reuses one
span per touched source column. The timing cases use one text column.
Both cores switch to ordered row evaluation at the first uncommitted
position if the text needs decompression or a deferred read.

The [shared corpus](../../../../spec/conformance/suites/subquery/terminal_text.test)
covers multi-stage offsets, Unicode comparison charges, a rejected
last producer row and the cost ceiling. Cursor tests retain a five-column
text result across a subsequent cost error. NoREC compares both scan
directions with CASE predicates that force ordinary evaluation.

## Reproduction

Run each command separately at each revision on an idle host. Compare
matching orders with `mise run bench:diff`. The trace uses the full plan.

```sh
BENCH_CPU=2 mise run bench:typed-executor --terminal-only
BENCH_CPU=2 mise run bench:typed-executor --terminal-only --aggregates-first
BENCH_CPU=2 mise run bench:typed-executor --trace
```
