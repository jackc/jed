# Query order and TypeScript integer folds

The [terminal projection change](../2026-12-22-terminal/report.md#typescript-query-order)
made three TypeScript aggregates slower when they ran after computed
LIMIT queries. All three now run faster than before terminal streaming
in the full benchmark. They also improved when run first, although
the size of the improvement still depends on query order.

## Prepared execution with both limits

Median milliseconds per execution across five fresh process means,
including cursor drain. The change column compares the last two runs.

| TypeScript workload | [Before streaming](../2026-12-22-terminal/before/summary.jsonl) | [With streaming](../2026-12-22-terminal/summary.jsonl) | [With bound readers](summary.jsonl) | Change |
| --- | ---: | ---: | ---: | ---: |
| Empty aggregate selection | 2.091 | 2.696 | 2.018 | −25.1% |
| Derived aggregate | 2.241 | 2.438 | 1.656 | −32.1% |
| Inline CTE aggregate | 2.302 | 2.569 | 1.835 | −28.6% |
| Repeated inline operand | 2.398 | 2.390 | 1.704 | −28.7% |
| Two readers of a materialized CTE | 4.187 | 4.187 | 4.184 | −0.1% |
| Short derived window | 0.468 | 0.173 | 0.187 | +8.0% |
| OFFSET 8,000 | 11.900 | 1.439 | 1.475 | +2.5% |
| Reverse inline window | 15.077 | 2.326 | 2.347 | +0.9% |
| Three projection stages | 17.775 | 2.124 | 2.207 | +3.9% |

The [shared plan](../../plan.json) ran serially on CPU 2 with the
[same toolchains](environment.json), fixture, warmups and iteration
counts. Each statement had ceilings of one billion cost units and one
billion query-memory bytes. The page cache and resident work memory
were each 64 MiB. All 138 records across Go, Rust and TypeScript
matched the streaming baseline on row count, ordered checksum, cost
and peak charged memory. The [trace](trace.tsv) was byte-identical to
the [previous trace](../2026-12-22-terminal/trace.tsv). Each of the
three affected queries reads 100,000 predicate slots and 47,360 other
operand slots with no input row reconstruction.

## Isolating the slowdown

The [diagnostic runs](probe.json) used three fresh Node processes per
sequence at `d2137649e`. Each ran the indicated prefix followed by
`empty`, `derived` and `inline`. The empty aggregate took 2.374 ms
after the point lookup alone, 2.345 ms after a bare column window
and 2.300 ms after a two-column window. The bare windows returned
100 rows at offset 17,000. The standard computed offset window raised
the time to 2.477 ms and the chained window to 2.586 ms.

With [V8 TurboFan inlining disabled](probe-no-inline.json) the point
and chain cases took 3.155 and 3.160 ms. This supports sensitivity to
runtime optimization. It does not identify a specific compiler decision.
All other comparisons used normal Node settings.

The [integer fold](../../../../spec/design/go-typed-execution.md#query-order-and-typescript-integer-folds)
now resolves unpatched frame-of-reference columns once per borrowed
range. It reuses earlier reads and updates counts, sum and prefix
extrema directly, removing the temporary projected array. Arithmetic
uses the same checked operations as other projections. The executor
commits a range only after confirming headroom for cost and every sum
prefix. Other encodings retain their existing readers.

A three-pair prototype comparison kept the one-pass fold and used the
general slot reader for every input. Elapsed time changed by +2.8%
for the empty selection, −2.2% for the derived aggregate and −2.6% for
the inline CTE. With the bound reader enabled the changes were −21.0%,
−30.8% and −27.5% against the corresponding baseline processes.
Resolving the packed layout outside the row loop supplied most of the
gain in this comparison.

## Checking both orders

Six pairs of fresh Node processes alternated which revision ran first.
Each file gives the queries in execution order and the mean nanoseconds
per execution for each process. Both builds used the same workers,
fixture and ceilings. The baseline was `d2137649e`, the report-only
successor to `bda007178`. The final build was `c80b1ecb6`. The table
compares medians in milliseconds. To repeat the order comparison over
all 46 cases, run `mise run bench:typed-executor` once normally and
once with `--aggregates-first`.

| TypeScript workload | [Windows first](ts-windows-first.json) | Change | [Aggregates first](ts-aggregates-first.json) | Change |
| --- | ---: | ---: | ---: | ---: |
| Empty aggregate selection | 2.686 → 2.049 | −23.7% | 2.359 → 2.329 | −1.3% |
| Derived aggregate | 2.430 → 1.684 | −30.7% | 2.568 → 2.068 | −19.5% |
| Inline CTE aggregate | 2.568 → 1.841 | −28.3% | 2.750 → 2.166 | −21.2% |
| Two readers of a materialized CTE | 4.200 → 4.257 | +1.3% | 4.534 → 4.474 | −1.3% |
| Two-stage aggregate | 5.386 → 5.439 | +1.0% | 5.317 → 5.437 | +2.3% |
| Grouped chain | 8.769 → 8.953 | +2.1% | 9.095 → 9.268 | +1.9% |
| Short derived window | 0.195 → 0.196 | +0.6% | 0.172 → 0.157 | −8.9% |

The three affected queries improved in every pair. A trial that bound
a different comparison function per operator (`657ecf7c7`) slowed the
two-reader CTE in all six full-sequence pairs. The baseline times
were 4.188, 4.215, 4.291, 4.327, 4.259 and 4.179 ms. The trial times
were 4.404, 4.476, 4.438, 4.486, 4.440 and 4.396 ms. Keeping the original
shared comparison function removed that consistent penalty.
The two-stage and grouped chains still took about 1–2% longer.
The short window varied enough between pairs that its 8% slowdown
in the full benchmark needs more evidence before attributing it
to this change.
