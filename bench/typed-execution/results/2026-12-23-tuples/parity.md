# Rust and TypeScript executor coverage after composite grouping

**Start with owned decimal and text blocks, then resident hash joins.**
The current inline reader can carry these types through several stages,
but a materialized CTE still forces both cores back to rows. Closing
that gap would also give joins, windows and set operations a common
input representation.

## How close are the cores?

- **Observable behavior.** All three cores agreed on results, statement
  cost, session cost and peak query memory on all 17 probes. Every
  cross-core comparison below uses both limits. The [shared contract](../../../../spec/design/spec-tiers.md)
  allows different physical execution.
- **Native execution.** The [original port plan](../../../../spec/design/go-typed-execution.md#proposed-transition-from-the-go-experiment)
  has its first stage and much of its second in place. Integer chains
  and independent materialized integer readers work. Inline text,
  fixed-decimal expressions, shared totals, composite groups, HAVING
  and limited group ordering work on the measured shapes. The main
  outstanding part of stage two is the owned column representation.
  Stage three spans most operators that combine, reorder or deduplicate
  relations.
- **Elapsed time.** On the [seven composite group queries](report.md),
  the median per-query ratios to Go are 1.32× for Rust and 2.87× for
  TypeScript. On the separate 17 probes below they are 4.07× and 16.55×.
  These are deliberately selected diagnostic cases. The median weights
  each query equally. It cannot predict an application's throughput or
  measure a percentage of the port completed.

## Measurements

Milliseconds per prepared execution including cursor drain. The last
column gives row-spool pushes in each of Rust and TypeScript, then Go.
A push can be entirely in memory. None of these queries created scratch
files. Zero pushes alone do not establish typed execution.

| Probe | Rust | TypeScript | Go | Pushes per core, Rust and TS / Go |
| --- | ---: | ---: | ---: | ---: |
| Inline integer | 1.121 | 3.108 | 0.416 | 0 / 0 |
| Materialized integer | 1.329 | 6.966 | 1.173 | 1 / 2 |
| Inline decimal groups | 7.749 | 19.933 | 5.291 | 0 / 0 |
| Materialized decimal groups | 43.502 | 312.355 | 8.419 | 265,536 / 0 |
| Inline text extrema | 5.231 | 10.831 | 3.921 | 0 / 192 |
| Materialized text extrema | 39.915 | 200.865 | 5.181 | 200,256 / 192 |
| Two Boolean keys | 7.258 | 23.968 | 0.584 | 0 / 18 |
| Float and integer groups | 28.176 | 235.060 | 14.202 | 0 / 0 |
| Filtered projection, top ten | 5.357 | 26.160 | 0.061 | 0 / 0 |
| Direct SELECT DISTINCT | 18.050 | 70.558 | 21.867 | 220,004 / 220,004 |
| Direct COUNT(DISTINCT) | 19.622 | 96.436 | 23.227 | 200,002 / 200,002 |
| Ordered join, top ten | 16.803 | 95.524 | 3.528 | 230,000 / 0 |
| Join feeding COUNT and SUM | 13.847 | 79.133 | 3.400 | 150,002 / 2 |
| ROW_NUMBER over an owned input | 2.429 | 9.025 | 0.365 | 0 / 0 |
| IN subquery | 6.150 | 31.542 | 2.207 | 258 / 258 |
| ANY subquery | 8.909 | 34.215 | 2.096 | 258 / 258 |
| Ordered UNION ALL | 3.319 | 17.217 | 0.619 | 0 / 0 |

The materialized decimal query reconstructed 100,000 packed rows in
both Rust and TypeScript. Its inline counterpart processed all 100,000
positions in the typed pipeline. The integer pair already uses native
blocks for the 47,360 materialized rows. Materialization has its own
logical cost and longer lifetime, so the goal is to eliminate redundant
conversions while keeping those charges.

The projection result is an outlier. Go can [narrow the candidate
bitmap](../../../../impl/go/leaf_sort.go) by the first order key once
the heap fills. This fixture repeatedly visits the same rising sequence
of integer values. Test shuffled values, ties, wider
windows and reverse order before extrapolating. The float probe also
combines a layout change with high cardinality. Neither time difference
isolates one instruction or kernel.

## Remaining work in dependency order

These seven areas describe implementation scope. Each can take multiple
independently tested changes. Matching Go's wall time on every query
would be a separate performance target.

1. **Owned columns.** Generalize the [Rust](../../../../impl/rust/src/executor/pipeline/owned.rs)
   and [TypeScript](../../../../impl/ts/src/integer_cte.ts) integer blocks.
   Start with nullable fixed decimals, then owned UTF-8. Verify direct
   and computed writers, multiple independent readers, and reads through
   derived tables without reconstructing input rows.
2. **Resident joins.** Accept packed and materialized inputs, carry
   matches as pairs of positions, and feed aggregates and ordered windows
   from those positions. Check outer joins, residuals and decimal equality
   across scales before generalizing.
3. **Selection, projection and ordering.** Share selection across filters
   and projections. Test the first-key pruning opportunity above, then
   preserve positions through ordering and evaluate expensive outputs
   only where the shared schedule permits.
4. **Layout and expression coverage.** Add Boolean and floating-point
   slots, including signed zero, NaN and NULL grouping. Extend the
   arithmetic subset to conditional expressions and casts with ordered
   errors. Retain general evaluation when a native slot cannot represent
   the result.
5. **DISTINCT and membership.** Start with owned readers. The two direct
   DISTINCT controls show the same spool counts in every core and Rust
   is already faster than Go there. Measure conversion separately from
   repeated IN and ANY probing under active memory limits.
6. **Windows.** Keep partition and order positions across ROW_NUMBER
   and reuse matching output order. Both ports stored 10,000 integer
   rows for this case but did not consume them through the typed reader.
7. **Set operations.** Keep compatible UNION ALL arms in owned blocks
   through set-level order and LIMIT. Both ports reconstructed 10,000
   packed rows on this control even with zero spool pushes.

For each area, repeat the paired query forms with the same active
ceilings. Verify actual path use, cost, memory and early termination.
Include spill, unsupported layouts and boundary errors in conformance.
Reassess after the first two areas. Optimize individual arithmetic or
sorting kernels only where a profile still shows substantial time.

## Reproduction

The [plan](../../parity.json) uses the standard one-billion-unit
statement ceiling, one-billion-byte memory ceiling, 64 MiB page cache
and 64 MiB work memory. The [timings](parity/summary.jsonl) are medians
of five fresh process means with two warmups and five measured runs per
query. The [trace](parity/trace.tsv) ran separately and was checked
against the timing results. See the [environment](parity/environment.json)
for toolchains and revision.

```sh
BENCH_CPU=2 mise run bench:typed-executor --parity
BENCH_CPU=2 mise run bench:typed-executor --parity --trace "$timing_dir"
```

Use the directory printed by the first command as `$timing_dir`.
