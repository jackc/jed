# Go executor review after the memory-limit work

**Keep typed execution across operators. Focus next on reading a
materialized CTE under a statement cost ceiling.** The clearest remaining
gap is the same integer grouping over the same data with a different
input. With both limits enabled, the packed table takes 1.68 ms and
the materialized CTE takes 45.79 ms. With only a memory limit they take
1.72 and 3.11 ms. The CTE still has to be produced and read. It should
be possible to avoid much of the additional work when cost is bounded.

This is a diagnostic comparison of the Go executor. No SQL behavior,
executor code or shared resource contract changed.

## What held up

- The [first two assessments](../../../../../spec/design/go-typed-execution.md#what-held-up)
  distinguished hardware arithmetic from the benefits of reading native
  columns. The prior [session review](../../2026-12-21/session/report.md)
  measured a 33× improvement on the product scan and 32× on a numeric
  pipeline from before SIMD through packed text validation. Those cases
  still run in about 0.1 and 1 ms by default. The earlier emulation
  experiment remains the evidence for the hardware contribution.
- The [conversion audit](../../2026-12-18/report.md) and its
  [follow-up](../../2026-12-18/remaining.md) correctly identified
  representation changes and repeated work as larger opportunities
  than adding type-specific kernels. The [post-sort](../../2026-12-20/report.md)
  and [post-join](../../2026-12-20/postjoin/report.md) reviews redirected
  effort toward filtering, passing columns between operators and retaining
  positions through ordering. In this run an ordered join handles 40,000
  matches and converts 20 cells to return ten rows. The ordered window
  converts 30 cells. Both results hold with a query memory limit.
- The last [session review](../../2026-12-21/session/report.md#recommended-sequence)
  recommended cost ceilings first, then memory admission. The
  [memory study](../../2026-12-21/memory/report.md) then identified packed
  accumulation, group output and materialized inputs as the three priorities.
  All three paid off. On the new build, integer grouping over a packed
  scan keeps all 16,384 groups typed under all four settings. The
  [last memory trace](../window-trace.tsv) recorded zero expansions of
  owned blocks across 29 queries with a memory ceiling alone. Adding a
  cost ceiling exposes the limits of that result.

## The effect of the two limits

[Six alternating pairs](runs.tsv) compare the last session review
(`09a4a6700`) with `caf18c32c`. Each cell is a median in milliseconds.
Cost means a statement ceiling of one billion units, memory a query
limit of one billion bytes. Both budgets comfortably cover these queries.
Every variant within a row returned the same checksum and row count,
and the [counter run](trace.tsv) measured the same total cost.

| Query | Previous memory | Current memory | Current default | Current cost | Previous both | Current both |
|---|---:|---:|---:|---:|---:|---:|
| Packed integer groups, first ten | 6.21 | 1.72 | 1.64 | 1.71 | 5.79 | 1.68 |
| Same grouping from a materialized CTE | 45.77 | 3.11 | 2.57 | 39.71 | 46.58 | 45.79 |
| Repeated exact AVG | 31.08 | 11.51 | 4.52 | 4.85 | 32.09 | 12.26 |
| Materialized CTE sum | 1.01 | 0.36 | 0.29 | 1.34 | 1.66 | 1.66 |
| Matching ROW_NUMBER order | 4.21 | 0.46 | 0.39 | 4.06 | 4.25 | 4.16 |
| COUNT(DISTINCT) over a CTE | 2.08 | 0.29 | 0.22 | 1.62 | 2.16 | 2.17 |
| Ordered join, first ten | 16.81 | 3.89 | 3.63 | 16.24 | 17.31 | 17.52 |
| Join then count | 13.43 | 3.42 | 3.20 | 12.10 | 13.71 | 13.74 |
| Two derived tables, numeric reduction | 1.02 | 0.98 | 0.97 | 6.65 | 6.53 | 6.69 |

With memory alone, eight of nine cases improved by at least 2.7×. With
both limits, two did better than 2×. The packed group and AVG cases also
improved with cost alone, from 5.59 to 1.71 ms and 30.44 to 4.85 ms.
The other seven changed by less than 3% with cost alone or both limits.
These are deliberately selected controls, with no workload weighting.

## Where work returns

[Profiles](profiles.tsv) sample the current build. CPU shares include
callees and overlap. Allocation shares use the allocating site. Counters
in the separate [trace](trace.tsv) measure calls or rows at specific
sites. The number of charges can vary while the total remains fixed.

1. **Materialized inputs.** With memory alone the grouped CTE retains
   16,384 typed groups. Adding a cost ceiling causes 100,000 input row
   expansions, 500,000 ordinary aggregate updates and 265,536 row-spool
   pushes. Cost stays at 800,137. Allocations rise from 3.44 to 62.57 MB
   per query. Blocking aggregation takes 58% of CPU and pushing rows
   allocates 47% of bytes. The window, DISTINCT and simple sum each
   expand 10,000 rows. The [reader](../../../../../impl/go/typed_relation.go#L426)
   declines a cost ceiling before binding the consumer. The
   [group finalizer](../../../../../impl/go/pipeline_group.go#L381)
   also explicitly disables typed output in this case.
2. **Joins.** The [resident join](../../../../../impl/go/typed_join.go#L34)
   has its own cost check. With both limits the ordered join makes
   230,000 row-spool pushes and allocates 36.67 MB versus 5.65 MB
   with memory alone. Join steps take 55% of CPU and ordering takes
   25%. In the default join-to-SUM case, the 40,000 matches still
   pass through an intermediate batch. Emitting matches accounts for
   37% of CPU. Direct consumption merits a separate experiment.
3. **Pipelines.** A [cost ceiling](../../../../../impl/go/pipeline_aggregate.go#L79)
   changes the numeric chain from 46,212 batched rows to 46,212
   single-row calls. The meter receives 677,276 charges versus 864
   for the same 677,490 units. Expression evaluation accounts for 43%
   of CPU. Allocation traffic is only about 50 kB and no owned blocks
   expand. A counter for expanded rows alone would miss this regression.
4. **Exact totals.** Repeated AVG retains typed groups even with both
   limits. With memory alone, preparing pending reductions takes 43%
   of CPU and committing them takes 17%. The remaining opportunity is
   the work to track changes to group state while preserving the peak
   and admission order. A new decimal decoder would miss this cost.

## Controls and complexity

Of 42 default cases, 34 moved less than 5% in either direction. The
three apparent slowdowns over 5% shrank in [longer repeats](check.tsv).
Correlated projections changed from +18.7% to +0.4%, UNION ALL from
+5.5% to +1.0% and DISTINCT ON from +5.4% to +0.6%. Cross-scale decimal
joins improved 7.4% in the longer comparison, faster in all six pairs.
Keep watching paired text extrema (+1.8%, slower in all six), shared
text validation (+3.2%, slower in five) and tiny point hits (+1.7%).
One rollback update control changed by +1.1%. These comparisons cover
all intervening changes and cannot attribute small differences to a
particular commit.

The paired benchmark executables' text sections measured 11,356,433
and 11,382,161 bytes (+0.23%). The last session review measured
10,719,313 bytes before SIMD with its own harness. The overall growth
is about 6%. Instruction-cache effects remain unmeasured. Since the last
review, Go implementation files grew by a net 870 lines and tests by
746. Since the start those counts are 16,979 and 8,937. The main
engineering risk is the interaction of cost, memory, spill and ordered
errors across many paths. Keep the ordinary evaluator for small reads,
unsupported expressions and ordered replay. The data give little
reason to introduce a bytecode VM or more SIMD variants now.

## Recommended sequence

1. **Try one reusable cost-aware reader for sealed CTEs.** Begin with
   a single materialized input and direct integer grouping with ordered
   LIMIT. Use the simpler filtered sum as a second control. The
   [resident fold](../../../../../impl/go/pipeline_group.go#L464) already
   has a meter checkpoint and can replay a rejected memory admission.
   Investigate extending it through blocking work under a ceiling,
   following [cost §6.1](../../../../../spec/design/cost.md#61-the-columnar-lanes-under-a-ceiling).
   Bound speculative work per batch. Never repeat the CTE producer,
   host effects or visible output. Preserve cancellation, the first
   error, partial cost, query peaks and scratch files. Check statement
   and lifetime limits separately and together with memory, including
   exact thresholds and early close. A change to observable behavior
   requires a shared decision before implementation.
2. **Test reuse before adding another path.** If the same reader can
   retain columns for DISTINCT and ROW_NUMBER, measure them next.
   Reassess joins separately because they have two inputs and match
   storage. Inline pipelines cannot assume a rewindable input. For
   those, investigate charging a batch only when the remaining budget
   covers it and evaluating the crossing prefix in order.
3. **Broaden the workload before further specialization.** If users
   mostly run without cost ceilings, prioritize expression coverage
   and data movement. An 8,000-row ABS stage still takes 584 µs versus
   68 µs using a typed CASE. A computed DISTINCT key expands 10,000
   rows and allocates 7.21 MB. Adding zero to the outer key of 16
   correlated lookups takes 2.08 ms versus 23 µs for the bare key.
   This last problem belongs to shared planning and cost semantics.
   Include first reads, mixed reads and writes, larger results and data
   beyond the page cache in the next workload. The CTE sum still takes
   2.29 ms under 64 KiB work memory. Measure genuine spilling separately.

## Reproduction and scope

Run sequentially on an idle machine. The [fixture driver](../../../audit_limits.rb)
extends the earlier [review](../../../audit_review.rb) with the same 52
cases and 18 additional controls. The two builds share a harness, SQL,
setup, warmups, iteration counts and cursor drain. The 52 repeated
cases also matched the archived row totals and checksums. Timing covers
prepared execution including checksumming on warmed file-backed
databases. Setup and preparation are excluded. Linux amd64, Go 1.28rc1,
cgo disabled, CPU 0. This study measures successful queries. It does
not measure failure behavior or reproduce a production workload.

```sh
mise run experiment:go-executor-audit review-limits
mise run experiment:go-executor-audit review-limits-check
mise run experiment:go-executor-audit review-limits-trace
mise run experiment:go-executor-audit review-limits-profile
```

- The first two modes run six pairs in alternating order and use
  `mise run bench:diff`. All 420 broad and 66 longer comparisons
  matched fingerprints, checksums, iterations and row totals. The
  tables use medians of per-process means. Bytes and allocations are
  cumulative traffic per execution. Ratios use unrounded measurements.
- The trace mode compares a plain build with a separate counter build
  on 42 cases after two warmups. Each records one execution. The cost
  column is the session cost delta. The four settings for each of nine
  queries agree on cost. Counts can overlap. No spill file was created
  in these cases. The separate 64 KiB control appears only in the
  timing survey.
- Profiles cover 12 queries with CPU and allocation samples collected
  separately. Allocation sampling uses an 8 KiB interval and subtracts
  a snapshot taken after warmup. The extract retains the leading ten
  flat sites and sites with at least 3% cumulative share. Profiling
  overhead distorts small allocation samples. Use the timing survey
  for allocation totals.
