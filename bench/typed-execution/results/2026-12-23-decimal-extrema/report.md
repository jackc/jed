# Decimal MIN and MAX in Rust and TypeScript

[Keeping winners as signed coefficients](../../../../spec/design/go-typed-execution.md#decimal-extrema-in-rust-and-typescript)
cut elapsed time by 43–84% in Rust and 26–94% in TypeScript across six
prepared queries. Comparing coefficients works because each operand has
one display scale for all input rows. Direct ordering reads those same
columns, so LIMIT can discard groups before their winners become decimal
values.

## Elapsed time

Each cell gives milliseconds per execution including cursor drain, from
the [baseline](before/summary.jsonl) (`7d32f3e5e`) to the
[updated build](after/summary.jsonl) (`42b689721`). Percentages use
unrounded times.

| MIN and MAX workload | Rust | TypeScript |
| --- | ---: | ---: |
| Stored price, whole table | 4.214 → 2.398 (−43.1%) | 6.223 → 4.614 (−25.9%) |
| Filtered product, whole table | 11.460 → 4.812 (−58.0%) | 29.681 → 9.042 (−69.5%) |
| Two 16-byte inputs, 37 groups | 2.149 → 0.620 (−71.2%) | 12.823 → 2.561 (−80.0%) |
| Product, top 10 of 16,384 groups | 38.114 → 9.044 (−76.3%) | 220.148 → 18.418 (−91.6%) |
| Product with SUM, AVG and COUNT, 16 groups | 42.285 → 6.807 (−83.9%) | 192.505 → 16.697 (−91.3%) |
| Addition over an inline CTE product, top 10 | 23.802 → 6.300 (−73.5%) | 215.582 → 13.078 (−93.9%) |

The [plan](../../plan.json) ran serially on CPU 2 with 64 MiB work
memory, a 64 MiB page cache, a one-billion-unit cost ceiling and a
one-billion-byte query memory ceiling. Each timing is the median of
five fresh process means with six warmups and eleven measured executions
of each query. The [baseline](before/environment.json) and
[updated](after/environment.json) workers used the same toolchains.

## Execution and accounting

All 192 records in the [baseline](before/trace.tsv) and
[updated](after/trace.tsv) traces matched on row count, ordered checksum,
statement cost, session cost delta and peak charged query memory.
Execution counters changed only for the six new workloads in Rust and
TypeScript. Peak charges exclude temporary execution scratch and
caller-owned rows.

| Workload | Input positions | Typed arithmetic calls | Statement cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| Stored price | 100,000 | 0 | 300,179 | 104 |
| Filtered product | 100,000 | 47,360 | 671,901 | 128 |
| Two wide inputs | 10,000 | 0 | 70,944 | 38,440 |
| Ranked products | 100,000 | 100,000 | 2,629,320 | 16,333,568 |
| Mixed aggregates | 100,000 | 100,000 | 3,521,013 | 11,432 |
| CTE product and addition | 50,000 | 97,364 | 1,680,334 | 11,568,736 |

The five direct scans already avoided full input rows. They now read
the operands in typed batches and share repeated arithmetic. The mixed
query evaluates one product per position, including NULLs, and updates
the shared SUM/AVG total 94,737 times. Each logical operation retains
its charge. The inline CTE previously reconstructed 50,000 rows. It now
computes 50,000 products and adds only on the 47,364 matches. Both cores
construct only the returned group rows, with no row spool or scratch file
in these resident queries.

The [shared suite](../../../../spec/conformance/suites/subquery/pipeline_decimal_extrema.test)
checks empty input, all-NULL groups, negative scales, mixed aggregates,
wide products, HAVING, ordering, spill and both ceilings. NoREC compares
ordered extrema from direct and inline products with CASE controls.

## Existing workloads

The [first implementation](initial/summary.jsonl) (`38c6f6963`)
increased time on two Rust SUM/AVG controls by 10.3% and 12.2%.
Moving [shared totals into columns](totals/summary.jsonl) (`89f08d190`)
removed an allocation per group. Moving integer state and text winners
into columns and transferring keys directly to output removed the
remaining placeholder rows. Both controls finished faster than baseline.

| Rust query, ms | Baseline | Initial | Shared total columns | Final |
| --- | ---: | ---: | ---: | ---: |
| Repeated product and addition | 10.276 | 11.337 | 10.792 | 9.726 |
| Aliases of the same expression | 10.132 | 11.372 | 10.787 | 9.803 |
| Ranked products | 38.114 | 9.863 | 9.683 | 9.044 |
| CTE product and addition | 23.802 | 7.168 | 7.154 | 6.300 |

Two TypeScript controls crossed the benchmark's regression threshold
in the final run. The chained decimal projection took 16.1% longer
and the grouped aliases took 6.3% longer. We also ran [six pairs of
fresh Node processes](ts-controls.json) on the 14 controls in the same
order, alternating the revision that ran first. The file records process
means in nanoseconds. The TypeScript code was unchanged after the initial
revision. Ratios of paired-run medians showed 12.6% and 3.9% less time
respectively. The wide projection moved the other way, from 1.7% less
time in the final run to 13.3% more time in the pairs. These controls
remain variable. Go was unchanged and its timings moved by at most 3.7%.

## Reproduction

Run these commands separately on an idle host at each revision.
Compare the two timing directories with `mise run bench:diff`. The
trace covers all 64 queries.

```sh
BENCH_CPU=2 mise run bench:typed-executor --decimal-only
BENCH_CPU=2 mise run bench:typed-executor --trace
```
