# Text projections and grouped extrema in inline chains

The [text chain](../../../../spec/design/go-typed-execution.md#text-in-rust-and-typescript-inline-chains)
reads nullable text in descending primary-key order. It applies two
filters with short-circuit alternatives, projects aliases through
independent windows and folds MIN, MAX, COUNT and an integer SUM into
32 groups. Both ports now read all 91,776 demanded inputs through typed
batches. The previous builds reconstructed 91,776 packed rows each.

## Prepared execution with both limits

Median of five process means in milliseconds per execution of
`full_scan_textmm_chain`. Compare the [integer baseline](../2026-12-22-groups/report.md)
at `34d44e12e` with `f00c9be7a`. The [plan](../../plan.json) uses a
64 MiB page cache, 64 MiB of work memory for this query and ceilings
of one billion cost units and one billion query-memory bytes. Each
worker ran six warmups and eleven measured executions on CPU 2.
TypeScript ran synchronously on Node. See the [environment](environment.json)
and [round means](summary.jsonl).

| Core | Before | After | Speedup |
| --- | ---: | ---: | ---: |
| Rust | 41.751 | 7.221 | 5.78× |
| TypeScript | 295.408 | 26.067 | 11.33× |

The independent [trace](trace.tsv) found zero packed row reconstructions,
96 final spool pushes, no scratch files, 1,750,582 cost units and a
15,168-byte peak charge in each core. The comparison charges count
Unicode code points. The memory account tracks each winner's retained
UTF-8 bytes as the value grows and shrinks. All 51 timing records matched
the baseline's fingerprint, row count, answer checksum, cursor cost and
peak charge. Session deltas matched cursor costs in the trace.

## Effects on other workloads

The first Rust version enlarged every accumulator to hold a possible
text winner. Separating winner storage and precomputing integer test
costs brought the whole integer chain, inline grouped chain and owned
grouped chain below baseline by 3.9%, 9.8% and 8.6% respectively.

The same three TypeScript integer chains took 5.4%, 3.8% and 3.1% longer.
In [four alternating pairs](ts-pairs.json) the increases were 4.4%, 3.5%
and 2.1% by median. The first two ran slower in every pair. A follow-up
that separated text folds and bypassed the whole-table group lookup
still trailed the baseline in a focused recheck. It was left out.

The paired runs used the full plan with the same settings. The arrays
give process means in ns, starting with the baseline build in the first
pair and reversing order each round. The text query improved by 90–92%
in every pair. The short LIMIT and decimal totals controls changed from
+12.0% and +5.3% in the five-round run to −4.3% and +2.1% in the pairs.
Mixed top-K varied from −0.9% to +13.2%. The unchanged Go resident
grouping control also took 7.8% longer in the five-round run.

## Scope

The typed path forwards bare text columns and supports default-order
literal comparisons, NULL tests and simple LIKE prefixes. Grouping
uses one integer key. Materialized text CTEs, text grouping keys,
collated extrema and compressed or out-of-line text still use ordinary
execution. A spill or possible error can require replay. The timings
measure the successful resident path.
