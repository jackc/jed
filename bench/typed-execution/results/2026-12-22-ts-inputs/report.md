# Sharing TypeScript integer inputs

The [primary-key comparison](../2026-12-22-ts-keys/report.md) left
197,888 key reads in a filtered scan of 80,000 rows. That query now
reads the key once per input. Across all integer columns, the scan
went from 467,328 reads to 197,888. In six alternating pairs of fresh
Node processes, median execution time fell from 10.624 to 8.792 ms.

## What changed

The [source reader](../../../../spec/design/go-typed-execution.md#shared-integer-inputs-in-typescript)
saves a repeated operand on first use. A simple comparison can pass
its input directly to the projection. A compound predicate needs a
position check because different branches may reach the column first.
An owned CTE can select rows and then write each column separately,
so it saves repeated inputs in bounded batch scratch. Unfiltered
producers with no intermediate stage can write a contiguous range
without constructing a selection.

The [before](before/trace.tsv) and [after](trace.tsv) traces count
physical numeric slot probes in the TypeScript integer input reader,
including NULLs. The key count is a subset for these queries.
None needed the ordinary integer value reader or full row reconstruction.

| Query | Integer reads before | After | Key reads before | After |
| --- | ---: | ---: | ---: | ---: |
| Filtered grouping | 467,328 | 197,888 | 197,888 | 80,000 |
| Repeated bigint key | 326,666 | 100,000 | 326,666 | 100,000 |
| Repeated stored bigint | 326,666 | 100,000 | 0 | 0 |
| Short-circuited predicate | 277,884 | 194,720 | 77,390 | 47,360 |
| Filter and square, inline or owned | 194,720 | 100,000 | 0 | 0 |
| Filter and multiply two columns, inline or owned | 194,720 | 147,360 | 0 | 0 |

In `reuse_guard`, 47,360 of 100,000 rows pass `p > 0`. Those rows
read `q`. When `q > 0` succeeds, the first use of `id` moves from
the predicate to the group key. Other rows reaching the OR use
`id % 7` first. The trace checks exactly 47,360 reads of `id`.
The [corpus](../../../../spec/conformance/suites/aggregates/shared_integer_inputs.test)
also checks a skipped overflow, a reachable overflow and a statement
that costs 89 units and fails at a ceiling of 89.

## Prepared execution

The [baseline](before/summary.jsonl) at `b6cbd6ce4` and
[updated run](summary.jsonl) at `f91fcbe4a` used the same
[plan](../../plan.json) and [environment](environment.json). The
recorded revision precedes a lint cleanup that split assignments
and returns. All workers ran serially on CPU 2 with a 64 MiB page
cache, a cost limit of one billion units and a query memory limit
of one billion bytes. Resident work memory was 64 MiB. Each full
suite result is the median of five fresh process means. The five
new queries used 12 warmups and 21 timed executions per process.

A [second comparison](ts-pairs.json) ran 20 queries in six pairs of
fresh Node processes, alternating which build ran first. Both builds
used the same fixture and iteration counts as the full suite. The
table compares the two medians within each experiment. Process history
affects the absolute times, so compare builds within a column pair.

| TypeScript query | Full before (ms) | Full after (ms) | Paired before (ms) | Paired after (ms) | Paired change |
| --- | ---: | ---: | ---: | ---: | ---: |
| Filtered grouping | 13.624 | 10.204 | 10.624 | 8.792 | −17.2% |
| Repeated bigint key | 15.478 | 10.335 | 15.185 | 11.160 | −26.5% |
| Repeated stored bigint | 11.829 | 9.251 | 11.539 | 10.226 | −11.4% |
| Short-circuited predicate | 8.206 | 7.711 | 7.716 | 6.965 | −9.7% |
| Filter and square inline | 2.947 | 2.364 | 2.627 | 2.205 | −16.0% |
| Filter and square in owned CTE | 3.572 | 3.106 | 3.775 | 3.595 | −4.8% |
| Inline product of two columns | 2.657 | 2.373 | 3.192 | 2.961 | −7.2% |
| Owned product of two columns | 3.101 | 3.094 | 3.574 | 3.474 | −2.8% |
| Two readers of one unfiltered CTE | 4.112 | 4.195 | 4.591 | 4.556 | −0.8% |
| Integer, 16 groups | 8.749 | 8.730 | 8.161 | 8.296 | +1.7% |
| Decimal, 16 groups | 14.915 | 15.775 | 15.109 | 15.492 | +2.5% |
| Repeated decimal aliases | 27.710 | 30.167 | 28.192 | 28.245 | +0.2% |
| HAVING over materialized input | 14.419 | 15.842 | 13.396 | 13.158 | −1.8% |

All 129 records across Rust, Go and TypeScript matched on row count,
ordered checksum, cost and peak charged memory. Filtered grouping
still cost 821,176 units and peaked at 197,376 charged bytes. The
inline and materialized square queries kept their respective peaks
of 96 and 9,093,120 bytes. These are logical charges. Temporary
JavaScript arrays and runtime heap use are outside this measurement.

## Remaining variance

The decimal grouping control was slower in both comparisons. The
apparent 8.9% penalty for decimal aliases in the full run narrowed to
0.2% across pairs. The materialized HAVING query was particularly
sensitive to warmup and query order. A [four-query sequence](having-pairs.json)
starting with direct grouping and then switching to owned input took
11.307 → 15.545 ms (+37.5%) for the owned query. With
[24 warmups and 45 timed drains](warm-pairs.json) in the same order,
it took 10.997 → 11.308 ms (+2.8%). V8 optimization traces showed
batch deoptimizations during the switch in both builds. The broader
paired run did not reproduce this slowdown. Short sequences that
switch input representations remain worth profiling separately.
