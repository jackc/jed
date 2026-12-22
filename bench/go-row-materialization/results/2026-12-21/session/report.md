# Go executor review from the first SIMD experiment through packed text validation

**Prioritize keeping typed execution available under resource limits.**
Start with grouped results under a statement cost ceiling. Keep the
existing execution and SQL contracts while testing the idea. The large
gap appears even with enough budget for the entire query. A second
priority is preventing a single unsupported expression from making
the surrounding operators abandon typed execution.

## What changed across the session

[Six runs in all build orders](runs.tsv) compare the same 52 cases
before SIMD (`f9fef5e5d`), at the [previous review](../../2026-12-20/postjoin/report.md)
(`67c2c1da0`) and after packed text validation (`09a4a6700`).
These are selected diagnostics including variants of the same SQL.
They give no estimate of the speedup for a production workload.
39 cases ran at least twice as fast as at the start, 14 at least twice
as fast as at the previous review. No median was over 5% slower than
at the start. Several cases improved little or regressed since the
previous review.

| Prepared query | Start ms | Previous ms | Current ms | Start / current |
|---|---:|---:|---:|---:|
| Integer SUM of a product | 3.57 | 0.109 | 0.107 | 33.4× |
| Two derived tables, numeric reduction | 31.81 | 1.00 | 0.98 | 32.4× |
| Materialized grouped pipeline | 30.86 | 2.57 | 2.43 | 12.7× |
| Text extrema pipeline | 72.84 | 6.06 | 6.18 | 11.8× |
| ROW_NUMBER with matching final order | 6.01 | 0.43 | 0.39 | 15.4× |
| COUNT(DISTINCT) over a CTE | 3.14 | 0.23 | 0.21 | 15.0× |
| 2,000 correlated point projections | 2.46 | 4.45 | 2.51 | 0.98× |
| Ordered join, first ten of 40,000 matches | 26.67 | 10.03 | 4.19 | 6.4× |
| 16,384 groups, first ten in order | 40.54 | 7.67 | 1.62 | 25.0× |
| Same groups, return all in order | 41.38 | 10.71 | 4.67 | 8.9× |
| Exact AVG repeated in SELECT, HAVING and ORDER BY | 78.23 | 73.66 | 4.54 | 17.2× |
| Computed text equality feeding SUM | 7.17 | 7.19 | 0.76 | 9.5× |
| Cross-scale decimal join | 11.36 | 3.73 | 3.84 | 3.0× |

- The [early reviews](../../../../../spec/design/go-typed-execution.md#what-held-up)
  separated dense arithmetic from the cost of moving values across
  operators. The hardware and emulation experiment there still provides
  the evidence for SIMD itself. Here the numeric pipeline went from
  63.04 MB allocated and 260,764 allocations per execution to 60 kB
  and 233. The product scan got much faster even though allocation
  traffic rose from 3 to 10 kB. Both mechanisms matter.
- The [conversion audit](../../2026-12-18/report.md) and
  [second audit](../../2026-12-18/remaining.md) correctly broadened
  the work to shared expressions, retained columns, membership and
  ordering. The [post-radix review](../../2026-12-20/report.md)
  redirected effort from sorting to the data entering it. The gains
  for windows, DISTINCT and pipelines held up. Membership also benefited
  from a shared change in how much work is required before stopping.
- All three priorities from the previous review landed. Skipping batch
  setup on correlated lookups mostly recovered a regression. The
  ordered join cut allocation traffic from 21.99 to 5.65 MB. Ordered
  group LIMIT cut it from 18.38 to 2.08 MB. The advantage over full
  output is much larger now. Subsequent work on reuse and text helped
  cases that had barely moved before. Repeated AVG fell from about
  4 million allocations at the previous review to 16,945.
- These are warm queries. [First reads of text](../../../../../spec/design/go-typed-execution.md#measurements-for-shared-validation)
  can still pay the full validation cost. Several readers of a column
  in a single query can share it even on a first read.

## What the averages hide

The following rows compare identical SQL and input on the current build.
Each limit was set separately before preparing the statement. The cost
budget was one billion units and the memory ceiling one billion bytes.
Neither was exhausted. The SQL, setup, seed, warmup, iterations, row
totals and checksums matched the default case on all three builds.
The separate 64 KiB spill diagnostic used fewer iterations.

| Query | Default ms | Statement cost ceiling ms | Query memory ceiling ms |
|---|---:|---:|---:|
| Numeric pipeline | 0.98 | 6.51 | 0.98 |
| Materialized CTE sum | 0.30 | 1.40 | 1.05 |
| Ordered join | 4.19 | 15.73 | 16.95 |
| Ordered group LIMIT | 1.62 | 6.03 | 6.02 |
| Repeated exact AVG | 4.54 | 31.71 | 31.65 |

The [previous review](../../2026-12-20/postjoin/report.md#other-opportunities)
identified this difference on one CTE. It now affects the largest recent
wins. For repeated AVG either limit raised allocation traffic from 3.05
to 52.79 MB. For group LIMIT the number of allocations rose from 805 to
about 33,000. In contrast, the cost-limited numeric pipeline allocated
fewer bytes than the default. Profile each mechanism separately.

[Group output](../../../../../impl/go/typed_group_result.go#L84) and
[resident joins](../../../../../impl/go/typed_join.go#L34) explicitly
decline with either limit. A cost ceiling also rules out bulk charges in
[pipeline aggregation](../../../../../impl/go/pipeline_aggregate.go#L79).
These checks protect real invariants. The measurements include the
whole statement and cannot apportion the gap to a single check.

## Recommended sequence

1. **Keep group results typed with a cost ceiling.** Use the ordered
   group LIMIT as the first case and repeated AVG as a second test.
   Measure where each leaves typed execution. Separate accumulation,
   finalization, HAVING, sorting and emission. Start with fixed-width
   results and compare the same queries with and without ceilings.
   [Cost §6.1](../../../../../spec/design/cost.md#61-the-columnar-lanes-under-a-ceiling)
   offers a precedent for bounded speculative work before publication.
   Test exact charges, lifetime limits, data errors, cancellation and
   partial output around every boundary. Avoid rerunning visible work.
2. **Handle memory admission independently.** Keep individual logical
   reservations and releases in order even if the underlying data stay
   in blocks. Check memory peaks, combined limits and spill handoff
   across cores. Only then generalize what works to joins and CTEs.
   The CTE sum took 2.39 ms with 64 KiB work memory. Optimizing actual
   spill I/O is a separate problem.
3. **Make performance less sensitive to expression spelling.** An
   8,000-row stage using ABS took 599 µs versus 69 µs with a typed CASE
   on the same values. Try a shared typed implementation or an ordered
   residual that only converts required operands. Separately, 16
   correlated lookups took 27 µs with a bare outer key and 2,226 µs
   with zero added to it. The [earlier trace](../../2026-12-20/postjoin/report.md#1-skip-batch-setup-for-computed-point-lookups)
   explains the lost index bound. Review safe simplification at the
   shared planner level, including types, errors, estimates and charges.
4. **Choose further work against representative workloads.** Include
   mixed reads and writes, different result sizes, first reads, active
   limits, spill and data larger than the page cache. Track why an
   operator declined and how many rows or cells it converted. Assess
   direct join-to-aggregate consumption, computed DISTINCT and text
   character counting against that workload. Retain the ordinary
   evaluator for small inputs and ordered error paths. The evidence
   so far supports deferring a VM rewrite and additional bespoke SIMD
   paths.

## Regression and complexity checks

[Six longer alternating pairs](long.tsv) rechecked ten cases against
the previous review. The apparent 21% slowdown for repeated IN shrank
to 0.2%. DISTINCT ON was 1.7% faster. Cross-scale decimal joins took
3.80 versus 3.63 ms (+4.6%) and the expression-bound scan was 1.5%
slower, both in all six pairs. Keep both as controls and isolate the
decimal join change before extending join execution. The tiny point
hit and sparse probe changed by −0.4% and +0.7% respectively. In the
broad run, the single-key rollback update was about 3% faster than
at the start. It is the only write control.

Across 106 commits, non-test Go sources under impl/go grew by a net
16,109 lines and Go tests by 8,191. The common benchmark executable's
code section measured 10,719,313, 11,253,521 and 11,356,561 bytes
(+5.9% across the session). This measures linked code size. Instruction
cache misses were not measured. The more immediate maintenance cost is
validating every combination of representation, operator, limits and
error handling. Prefer a shared mechanism with observable coverage over
adding another route for one expression shape.

## Method

The three private archives used the same Go 1.28rc1 Linux amd64 build,
cgo disabled, CPU 0, and the Go benchmark harness from `09a4a6700`.
The harness used the drain check and limit hook from
[audit_trace.rb](../../../audit_trace.rb). Cases come from the
[benchmark corpus](../../../../../bench/corpus/benchmarks.toml),
[audit_trace.rb](../../../audit_trace.rb),
[audit_remaining.rb](../../../audit_remaining.rb) and
[audit_review.rb](../../../audit_review.rb) in post-join mode.
The additional cost and memory variants copy the named case verbatim
and extend the limit hook to the corresponding case names.

| Suffix for cost_ and mem_ | Source case |
|---|---|
| chain | full_scan_relation_chain |
| join | join_rows |
| group | groups_ten |
| avg | control_reuse_three |

The tables use medians of per-process means including output checksumming.
Each TSV lists execution order, warmup, measured iterations and the observations
underlying the medians. Bytes are allocation traffic per execution.
All 624 broad comparisons and 60 longer comparisons matched row totals,
checksums, iteration counts and fingerprints using the benchmark records
and `mise run bench:diff`. This checks the benchmark outputs. The
experiment did not compare cost totals, test failure behavior, measure
peak residency or rerun the conformance suites.
