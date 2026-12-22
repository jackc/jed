# TypeScript group storage

After the [decimal changes](../2026-12-22-ts-decimal/report.md), creating
16,384 groups for SUM and AVG of a product still accounted for 11.7 MiB
of sampled allocations per query. With two independent totals it reached
16.5 MiB. At 16 groups the cost of creating state was negligible.

The [new layout](../../../../spec/design/go-typed-execution.md#compact-group-state-in-typescript)
maps each key to its first-seen position. That position indexes a column
per aggregate or shared total. The output window takes over the keys,
integer results and owned text winners directly. Only decimal results
need to be finalized for each group. Replacing a text winner of the
same byte length also reuses its buffer.

## Prepared execution

The [baseline](before/summary.jsonl) at `b65cc6cb0` and
[new run](summary.jsonl) at `70216f4b2` used the same [plan](../../plan.json)
and [environment](environment.json). Each query below reads 100,000 rows
and returns ten. Times are medians of five fresh Node process means on
CPU 2 with six warmups and eleven timed drains per process. Each run
used a 64 MiB page cache, 64 MiB work memory and ceilings of one billion
cost units and one billion query-memory bytes.

| TypeScript query | Groups | Before (ms) | After (ms) | Time change |
| --- | ---: | ---: | ---: | ---: |
| Five integer aggregates | 16 | 13.714 | 13.779 | +0.5% |
| Five integer aggregates | 32,769 | 20.579 | 16.638 | −19.1% |
| Text COUNT, MIN, MAX and integer SUM | 16,384 | 44.414 | 31.606 | −28.8% |
| SUM and AVG of a product | 16 | 14.751 | 14.864 | +0.8% |
| SUM and AVG of a product | 16,384 | 31.243 | 25.277 | −19.1% |
| Two totals with SUM, AVG and one COUNT | 16,384 | 52.409 | 42.055 | −19.8% |
| HAVING and computed text rank, base scan | 16,384 | 94.687 | 65.743 | −30.6% |
| HAVING and computed text rank, inline | 16,384 | 90.678 | 64.856 | −28.5% |

The two 16-group results fall within the spread of the measured rounds.
The 16 KiB spill control took 131.94 and 133.36 ms respectively. It
still wrote 15 scratch files in TypeScript. The short `resident` and
`mixed_top_k` controls used 35 warmups and 51 timed drains in both builds.
Even then the baseline for `resident` split into two clusters at about
2.4 and 3.7 ms, so its median change is a poor estimate of the benefit.

All 102 records across 34 cases and three cores matched on row count,
ordered checksum, cost and peak charged bytes. The separate [trace](trace.tsv)
also matched session and cursor costs. In all four new cases Rust and
TypeScript read 100,000 typed inputs with zero packed row reconstructions
or spool pushes and built ten output rows. The two-total query evaluated
the product once per input and added 94,737 non-NULL values to each total.

## Physical memory

The [before](before/live.json) and [after](live.json) live estimates
include typed array backing stores. In disposable Node builds with
`--expose-gc`, measure the change in `heapUsed + arrayBuffers` from just
before allocating the map to just before finalization. Keep the map and
columns reachable and force two collections at each endpoint. After six
warmups, take the median of five executions, each on a fresh event-loop
turn. These deltas include other live scan state and exclude subsequent
output construction. They cannot measure peak process memory. For 16
groups, variation in unrelated allocations swamps the difference.

| Workload | Live before (MiB) | Live after (MiB) | Sampled allocation before (MiB/query) | Sampled allocation after (MiB/query) |
| --- | ---: | ---: | ---: | ---: |
| 32,769 integer groups | 6.21 | 4.97 | 24.41 | 13.57 |
| Mixed text and integer | 14.07 | 8.43 | 49.75 | 29.24 |
| One shared decimal total | 6.96 | 1.47 | 53.69 | 39.72 |
| Two shared decimal totals | 8.91 | 2.18 | 80.98 | 62.32 |

The integer case deliberately crosses a doubling boundary. Its six
64-bit columns occupy 3 MiB for 65,536 positions, almost half unused.
Growth also temporarily holds both old and new buffers. The logical
memory schedule still charges the admitted groups and their payloads.
For example, the integer case peaked at 18,874,944 charged bytes in
every core and both builds.

The separate V8 inspector profiles ([before](before/profile.json),
[after](profile.json)) cover whole executions. After ten warmups, sample
CPU every 250 µs for 25 executions or allocations every 16 KiB for eight,
including objects collected by minor and major GC. Allocation samples
estimate cumulative JS heap traffic and can miss backing buffers.
GC fell from 21.6% to 16.5% of CPU samples with two decimal totals.

The 16-group integer control still spent 22% of CPU samples in
`decodeIntAt`. `readInlineScalar` and `colNow` together accounted for
9.1 MiB of the 9.8 MiB sampled per query. A useful next experiment is to
group by an integer primary key and then by a column containing the same
integers. This isolates the cost of reconstructing elided keys when the
ordinary fixed-width column can use a direct numeric reader.
