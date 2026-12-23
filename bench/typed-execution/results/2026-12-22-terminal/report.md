# Terminal projection windows in Rust and TypeScript

For the [short derived query](../../plan.json), both ports used to
reconstruct 305 input rows to emit 100 results after skipping 50 matches.
[Typed terminal execution](../../../../spec/design/go-typed-execution.md#terminal-projection-windows-in-rust-and-typescript)
now visits those same 305 positions with zero input rows reconstructed.
Time fell from 51.3 to 19.8 µs in Rust and from 468.2 to 172.8 µs in
TypeScript. Larger offsets benefit more because the ratio of scanned
positions to output rows rises.

## Prepared execution with both limits

The [baseline](before/summary.jsonl) at `d2981d4bc` and the
[updated run](summary.jsonl) at `bda007178` used the same fixture and
[environment](environment.json). The workers ran serially on CPU 2 with
a 64 MiB page cache and 64 MiB resident work memory. Each statement
had a one billion unit cost ceiling and a one billion byte query-memory
ceiling. TypeScript ran synchronously on Node. The table gives the
median of five fresh process means in microseconds per execution,
including draining the cursor. The three new cases used six warmups
and eleven measured drains per process. The short query used 80 and
200, and the three-row query used 300 and 1,000.

| Terminal window | Rust before → after (µs) | Change | TypeScript before → after (µs) | Change |
| --- | ---: | ---: | ---: | ---: |
| Three results | 9.43 → 9.11 | −3.4% | 87.83 → 91.59 | +4.3% |
| Short derived query | 51.26 → 19.76 | −61.5% | 468.20 → 172.79 | −63.1% |
| OFFSET 8,000 | 2,102.79 → 521.95 | −75.2% | 11,900.24 → 1,439.14 | −87.9% |
| Reverse inline CTE | 2,527.88 → 775.46 | −69.3% | 15,076.55 → 2,326.12 | −84.6% |
| Three projection stages | 2,550.50 → 603.86 | −76.3% | 17,774.88 → 2,123.79 | −88.1% |

## Stopping positions and charges

The [before](before/trace.tsv) and [after](trace.tsv) traces ran
separately from timing. For each query and each port the original
number of reconstructed rows equals the number of committed typed
input positions. The trace asserts these counts along with zero
packed row reconstructions, spool pushes and scratch files. Only the
terminal projection builds output rows. The direct cursor streams its
outputs. The WITH statement still collects 100 two-column results.

| Case | Positions | Results | Cost | Peak charged bytes |
| --- | ---: | ---: | ---: | ---: |
| `tiny_limit` | 3 | 3 | 232 | 0 |
| `full_scan_pipe_derived` | 305 | 100 | 1,637 | 0 |
| `window_offset` | 17,536 | 100 | 70,561 | 0 |
| `window_reverse` | 17,847 | 100 | 88,741 | 9,600 |
| `window_chain` | 17,870 | 100 | 93,827 | 0 |

All 138 records across Rust, Go and TypeScript matched the baseline
on row count, ordered checksum, cost and peak charged memory. Session
cost deltas also matched the cursor totals. Scratch and result objects
still use heap memory. The zeroes above refer to the logical query
account.

The [corpus](../../../../spec/conformance/suites/subquery/terminal_window.test)
checks reverse traversal, a bigint beyond the JavaScript safe range,
NULLs, rejected rows and skipped overflow. The cursor tests additionally
check partial cost on early close, a subsequent arithmetic error, and
the first unpaid position under statement and lifetime ceilings.

## TypeScript query order

The full run showed a slowdown in aggregate controls immediately after
the terminal windows. Two additional comparisons used six alternating
pairs of fresh Node processes on the same CPU and fixture. They used
the plan's iteration counts and checked results, cost and peak charges
against the baseline. Each file lists queries in execution order.

| TypeScript control | [Windows first](ts-windows-first.json) | [Aggregates first](ts-aggregates-first.json) |
| --- | ---: | ---: |
| Empty aggregate selection | +28.9% | +0.2% |
| Derived aggregate | +8.1% | 0.0% |
| Inline CTE aggregate | +10.7% | −1.9% |
| Owned CTE aggregate | +2.9% | −0.9% |
| Two-stage aggregate | +5.8% | +0.1% |
| Three-row terminal window | −7.8% | −2.5% |
| Short derived window | −56.5% | −62.5% |
| OFFSET 8,000 | −87.8% | −86.9% |

The empty aggregate increased from 2.088 to 2.693 ms after the
windows. It was effectively unchanged at 2.354 and 2.359 ms when
the aggregates ran first. V8 traces showed different inlining choices
for integer readers. The observed slowdown depends on execution history,
and the exact cause remains open. The three-row timings varied across
pairs. The two decimal controls that slowed in the full run moved by
+1.0% for repeated aliases and −0.2% for SUM alone in the windows-first
comparison. The large terminal gains held in either query order.
