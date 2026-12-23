# TypeScript integer primary keys

The [group-state profile](../2026-12-22-ts-groups/report.md) attributed
22% of CPU samples in the 16-group integer query to decoding integers.
To isolate the cost, `bounded_orders` has two bigint columns containing
the same integers 1 through 100,000. The primary key `id` has no separate
column on the page. The stored copy `x` has its own numeric slots. Both
queries in each pair scanned the same 462 batches, produced identical
answers and incurred identical cost and peak memory charges.

The [packed reader](../../../../spec/design/packed-leaf.md) now locates
an elided member using its validated byte offset. It uses the same
numeric decoder as a plain slot. A member crossing the end of a shared
prefix uses existing scratch space for just that member. A bigint at or
outside ±2⁵³ still goes through the exact value reader. The shared
64-bit check now rejects −2⁵³ too, closing an edge case in the old
high-word check for plain and base-plus-offset slots.

## Prepared execution

[Before](before/summary.jsonl) at `939b21023` and [after](summary.jsonl)
at `8d5e12988` used the same [plan](../../plan.json) and
[environment](environment.json). Each entry is the median of five
fresh Node process means pinned to CPU 2. Both runs used a 64 MiB page
cache, 64 MiB work memory for the resident cases, and statement limits
of one billion cost units and one billion query-memory bytes. The matched
pairs used 12 warmups and 21 timed executions per process.

| TypeScript query | Before (ms) | After (ms) | Time change |
| --- | ---: | ---: | ---: |
| Group by bigint key modulo 16 | 11.646 | 8.175 | −29.8% |
| Group by stored copy modulo 16 | 7.216 | 7.124 | −1.3% |
| Double bigint key, filter and aggregate | 9.058 | 5.871 | −35.2% |
| Double stored copy, filter and aggregate | 4.856 | 4.808 | −1.0% |
| Integer key, five aggregates, 16 groups | 13.696 | 8.766 | −36.0% |
| Integer key, five aggregates, 32,769 groups | 16.538 | 13.376 | −19.1% |
| Bounded scan with residual filter and grouped ranking | 23.012 | 13.608 | −40.9% |
| Chained inline grouping | 12.867 | 8.934 | −30.6% |
| Same chain with a materialized CTE | 12.375 | 8.435 | −31.8% |
| Reverse text chain with integer key | 26.091 | 21.389 | −18.0% |

All 114 records across the three cores matched the baseline on row
count, ordered checksum, cost and peak charged memory. Each grouping
query in the bigint pair cost 500,089 units and peaked at 7,168 charged
bytes. The projection pair cost 550,080 units and peaked at 128 bytes.
The [separate trace](trace.tsv) also checked session cost against cursor
cost. TypeScript made 100,000 direct key reads per key query and zero for
the stored copies. No query in either pair needed a generic integer value
read, a packed row reconstruction, a spool push or a scratch file.

## Heap allocation and controls

V8 inspector [baseline](before/profile.json) and [updated](profile.json)
profiles used ten warmups per case. CPU samples cover 25 executions at
250 µs intervals. The separate heap samples cover eight executions at
16 KiB intervals, including objects collected by minor and major GC.
These estimates measure cumulative JS heap allocation during execution.
They exclude some backing buffers and do not measure retained memory.

| Workload | Before (MiB/query) | After (MiB/query) |
| --- | ---: | ---: |
| Group by bigint key | 9.56 | 0.34 |
| Group by stored copy | 0.37 | 0.34 |
| Project bigint key | 9.50 | 0.48 |
| Project stored copy | 0.50 | 0.34 |
| Integer key, 16 groups | 9.75 | 0.58 |
| Integer key, 32,769 groups | 13.33 | 4.08 |

The main run showed slower medians for `tiny_limit` (+19.1%) and
`decimal_aliases` (+7.8%). Neither read any numeric key slots. A
[second comparison](ts-pairs.json) ran a subset of nine queries in six
pairs of fresh Node processes, alternating which build ran first on the
same CPU and fixture. It increased warmups and measured drains to
3,000 and 6,000 for `tiny_limit`, and 14 and 23 for `decimal_aliases`
and `decimal_rank`. Other counts followed the plan.

The two apparent slowdowns did not repeat at that size. `tiny_limit`
went from 63.7 to 65.0 µs, with each build faster in three pairs.
`decimal_aliases` improved by 0.3%. The short derived window varied
from 8% faster to 14% slower across pairs. Both primary-key queries
improved in every pair, by 29.5% and 37.3% at the medians. They still
take more time than the equivalent stored-column queries.

One opportunity reaches beyond key decoding. The bounded grouped
query `base_filtered` made 197,888 key slot reads for 80,000 scanned
rows. Its two range comparisons and the group expression all reference
`id`. Measure sharing the read across predicates and projection while
preserving the original logical comparison charges and short-circuit
order.
