# Native composite grouping in Rust and TypeScript

Grouping 100,000 rows by an integer and a fixed decimal took 10.48 ms in
Rust and 18.42 ms in TypeScript. Both cores now read the components
directly and keep just the first surviving tuple in typed key columns.
Rust hashes borrowed slots and compares candidates against those columns.
TypeScript uses one map per distinct prefix, with numbers, bigints, strings
and NULL as keys. Output follows group creation order in both cores.

## Elapsed time

Milliseconds per prepared execution including cursor drain. Arrows
compare [bd90b1370](before/summary.jsonl) with
[0f2725f4f](after/summary.jsonl). Go is unchanged and shown for the
second run. All seven queries return ten ordered groups.

| Key and source | Rust | TypeScript | Go |
| --- | ---: | ---: | ---: |
| Computed and stored integers | 15.47 → 5.64 | 79.14 → 10.98 | 1.81 |
| Integer and stored price | 30.03 → 10.48 | 231.14 → 18.42 | 10.72 |
| Two decimals and an integer, including a 16-byte slot | 1.86 → 1.04 | 15.64 → 3.92 | 0.79 |
| Product shared with SUM, plus integer | 29.66 → 9.71 | 254.25 → 23.67 | 11.30 |
| Integer and addition over an inline product | 17.54 → 5.45 | 167.33 → 12.02 | 5.60 |
| Text and integer | 11.00 → 6.93 | 79.87 → 20.40 | 2.33 |
| Two integer columns from a materialized CTE | 27.12 → 5.96 | 150.22 → 11.52 | 4.01 |

Elapsed time fell by 37–78% in Rust and 74–93% in TypeScript. Across
these seven queries the median of the individual time ratios to Go
was 1.32× for Rust and 2.87× for TypeScript. Rust edged ahead of Go
on three decimal cases. Integer pairs and text keys still took about
three times as long as Go in Rust and six to nine times as long in
TypeScript.

The four single-key controls moved by less than 1% in Rust. All four
TypeScript controls took 1.5–3.6% longer. These shifts fell inside the
benchmark's noise threshold and warrant watching as the shared index
evolves. The unchanged Go wide-key case moved by 11.4% between runs.
Across all 33 comparisons, `bench:diff` reported 15 improvements, 18
within noise and zero regressions.

## Execution checks

The [baseline trace](before/trace.tsv) and [updated trace](after/trace.tsv)
agree on checksums, row counts, statement costs, session deltas and
peak query-account bytes across all 76 workloads and all three cores.
The other 69 workloads also retained their conversion counters.

- Direct grouping already avoided input spools. Rust and TypeScript now
  bind each tuple component in the typed program. The product query ran
  100,000 multiplications and 94,737 non-NULL total updates. Grouping
  and SUM keep their separate logical charges.
- The inline query previously reconstructed 50,000 packed rows per
  core. It now evaluates 50,000 products and 50,000 additions without
  reconstructing any packed rows.
- The materialized query previously made 202,624 spool pushes per core.
  Both now store 100,000 integer rows in blocks, read all 100,000 from
  those blocks and push zero rows to spools. The charged peak stays at
  38,400,000 bytes under the [shared memory schedule](../../../../spec/design/memory.md).
  The account measures logical reservations, not actual resident memory.
- All seven cases produced only ten generic group rows in Rust and
  TypeScript. There were no scratch files. The
  [corpus](../../../../spec/conformance/suites/subquery/pipeline_tuple_keys.test)
  separately exercises hand-over, limits and arbitrary-precision replay.

## Reproduction

Use the [shared plan](../../plan.json) at each revision on an idle host.
The [baseline](before/environment.json) and [updated build](after/environment.json)
used CPU 2, 64 MiB of work memory, a 64 MiB page cache, a one-billion-unit
cost ceiling and a one-billion-byte query memory ceiling. Times are the
median of five process means with six warmups and eleven measured
executions per query per process. Run instrumentation separately.

```sh
BENCH_CPU=2 mise run bench:typed-executor --group-keys
BENCH_CPU=2 mise run bench:typed-executor --trace
mise run bench:diff "$after" "$before"
```

Use the two timing directories for `$after` and `$before`. See the
[executor parity assessment](parity.md) for the separate comparison
across operators.
