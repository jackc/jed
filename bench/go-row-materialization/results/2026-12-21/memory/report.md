# Go executor profile with a live query memory account

**Start with native decimal accumulation for resident groups.** A large
query memory limit disables the packed fold for the entire aggregate
list when even one exact running total can change size. The mixed
decimal query took 85.71 ms with the account active and 6.59 ms by
default. Its logical peak was 21.50 MB against a 1,000 MB limit.
The private control that declined the same optimizations without
tracking memory reproduced the time and allocation gap.

The [session review](../session/report.md#recommended-sequence) proposed
separating cost ceilings from live memory admission. The three changes
through [metered extrema](../../../../../spec/design/go-typed-execution.md#measurements-for-metered-extrema)
addressed the cost side for packed groups. This study holds statement
and lifetime cost limits at their defaults. The query memory account
still changes which representations reach the next operator. All
measurements here are diagnostic. The production executor is unchanged.

## Where the time goes

Medians from [six alternating pairs](survey.tsv). One prepared execution
includes a complete cursor drain. MB denotes decimal megabytes. Traffic
is Go allocation volume per execution. Peak is the maximum live logical
balance in a separate [instrumented run](trace.tsv). The two measures
answer different questions.

| Query | Default ms | Finite ms | Ratio | Allocated MB, default → finite | Logical peak MB |
|---|---:|---:|---:|---:|---:|
| Mixed decimal MIN, MAX, SUM, COUNT | 6.59 | 85.71 | 13.01× | 4.13 → 144.22 | 21.50 |
| AVG of a product in SELECT, HAVING and ORDER BY | 5.67 | 53.94 | 9.51× | 3.06 → 75.17 | 11.67 |
| Integer groups from a materialized CTE | 2.43 | 47.27 | 19.44× | 3.44 → 62.57 | 31.26 |
| Repeated AVG of a column | 4.51 | 30.19 | 6.70× | 3.05 → 52.79 | 6.49 |
| Grouped decimal SUM and AVG | 3.91 | 20.71 | 5.30× | 3.17 → 37.81 | 6.03 |
| Ordered join, first ten | 4.16 | 17.21 | 4.14× | 5.65 → 36.67 | 20.48 |
| Grouped HAVING and computed rank | 1.72 | 9.94 | 5.78× | 2.40 → 14.74 | 11.53 |
| Integer groups from a base table, first ten | 1.54 | 5.93 | 3.85× | 2.08 → 10.40 | 8.39 |
| Matching window and output order | 0.44 | 4.24 | 9.61× | 0.36 → 3.70 | 2.24 |
| COUNT(DISTINCT) on a CTE | 0.19 | 2.11 | 11.05× | 0.14 → 3.88 | 2.88 |
| Materialized CTE sum | 0.31 | 1.03 | 3.37× | 0.17 → 1.33 | 2.40 |
| Numeric pipeline | 0.97 | 1.00 | 1.03× | 0.06 → 0.06 | 0.00016 |

The five memory cases in the earlier review remain close to their
previous timings. The [trace](trace.tsv) explains why their ratios
differ. The numeric pipeline still reduced 46,212 rows in batches.
The materialized sum expanded 10,000 rows to fold 5,049 survivors.
The join lost its 40,000 typed match positions. The direct integer
group query kept the dense input fold and lost typed output. Repeated
AVG lost both. No measured case rejected a reservation or created a
spill file with the large limit.

## Separating representation changes from accounting

[Five rotating runs](focus.tsv) use one diagnostic binary. Read the
columns left to right. In an unlimited session, successively disable
[typed group results](../../../../../impl/go/typed_group_result.go#L86),
[aggregate sharing](../../../../../impl/go/aggregate_reuse.go#L13) and
[packed folds with decimal growth](../../../../../impl/go/batch.go#L685).
The last column enables the real account with the ordinary eligibility
checks. The diagnostic switches only decline optimizations. Each number
is a median in ms.

| Query | Default | Row results | Also separate states | Also record folds | Finite account |
|---|---:|---:|---:|---:|---:|
| Integer groups, first ten | 1.66 | 6.04 | 7.00 | 5.92 | 6.18 |
| Repeated AVG | 4.49 | 10.39 | 16.13 | 30.14 | 30.77 |
| Mixed decimal | 6.56 | 22.90 | 27.67 | 85.34 | 83.63 |
| Whole-table SUM and AVG | 0.99 | 1.01 | 1.98 | 1.96 | 1.95 |

For mixed decimal, dropping the packed fold added about 58 ms and
111 MB after the other two changes. The corresponding allocation
figures for the last two columns were both 144.22 MB. Repeated AVG
rose from 13.46 to 52.79 MB at the same step. The whole-table case
has no bounded group table. Its two admissions peaked at just 124
bytes, yet disabling sharing doubled additions from 94,737 to 189,474.

These are conditional effects of a specific sequence. They do not
predict independent speedups. The integer control has no shared exact
totals or decimal growth, so variation after the row-results step
shows run noise. The difference between the last two columns cannot
establish the cost of an individual reservation.

## Evidence by operator

[CPU and allocation profiles](profiles.tsv) cover six finite-account
queries. CPU percentages below include callees. Allocation percentages
refer to the allocating site. Nested CPU shares overlap.

- **Packed decimal groups.** Repeated AVG creates 49,155 accumulators
  instead of three. The mixed case creates 131,080 instead of eight.
  In the latter, the record callback accounts for 76.3% of CPU samples
  and `newAcc` accounts for 63.9% of allocated bytes. The direct decimal
  reader still adds signed slots for SUM. The loss is broader than
  decimal decoding. The same query now makes 600,000 ordinary folds
  for the other aggregate occurrences.
- **Group output.** On 100,000 integer inputs, both settings use dense
  accumulation. With the limit, 16,384 groups become rows and the query
  makes 49,152 spool pushes to return ten results. `finishGroups` takes
  42.5% of CPU samples and `sortDecorated` takes 26.9%. Row finalization,
  sort decoration and spool pushes together allocate 80.6% of bytes.
  The 64-group control already used row output and stayed near 0.3 ms.
- **Materialized inputs.** The same grouping query over a CTE loses
  [typed consumption](../../../../../impl/go/typed_order.go#L22).
  It expands 100,000 rows, makes 500,000 ordinary folds and pushes
  265,536 spool rows. `blockingAggregate` takes 62.6% of CPU samples.
  Spool pushes allocate 46.9% of bytes. Even without grouping, the
  [filter pass](../../../../../impl/go/blocking_exec.go#L119) takes
  51.1% of CPU samples on the materialized sum. A separate owned sort
  keeps typed ordering and unchanged allocation counts across 200,200
  admission attempts, going from 7.01 to 7.99 ms.
- **Joins.** The ordered join makes 230,000 spool pushes with the
  account enabled. Join steps take 59.4% of CPU samples. Spool pushes
  and sort decoration allocate 63.2% of bytes. The filtered join also
  loses its typed input path, rising from 2.58 to 8.05 ms.
- **Windows and deduplication.** The matching-order window and both
  CTE DISTINCT cases expand all 10,000 rows and lose their native
  operators. Their large ratios represent smaller absolute gaps here.
  The 10,000-row top-ten sort without a window keeps typed ordering.

## Memory boundaries and next experiments

Every query passed at its observed peak with unchanged cost, results
and counters. At one byte below the peak, 22 queries created scratch
files and completed with identical results and cost. Six raised
`54P05` — the numeric pipeline, filtered sort, whole-table decimal
totals, owned sort, top-ten CTE sort and matching window. No account
underflow was observed. A peak is a no-spill boundary for these runs.
Spill-capable queries can still succeed below it.

1. **Keep the packed fold for bounded decimal groups.** Use the
   [existing pending reductions](../../../../../impl/go/typed_pending_reduce.go)
   as the model. Preflight a conservative bound on peak logical growth
   for one batch, including new keys, every logical aggregate and
   transient winner replacements. On success, settle the exact net
   change and retain the true logical peak for tooling. On uncertainty,
   replay before any mutation, preserving each reservation, rejection
   and row-end handoff in [memory §6.6.1](../../../../../spec/design/memory.md#661-the-bounded-group-table).
   Start with independent states. Whole-table sharing is a smaller
   separate opportunity because its single entry has no growth schedule.
2. **Keep group results typed through HAVING and ordering.** Account for
   each logical output spool, filtered copy and sort decoration in order.
   The integer control isolates this work. Include the exact 8,388,608
   byte boundary and the spill one byte below it. Never charge only the
   ten selected rows.
3. **Apply the same admission rules to materialized inputs and joins.**
   Start with the CTE group case and the simpler CTE sum. Preserve the
   overlap between retained inputs and new spools. A physical alias
   still owes the full logical charge. Test simultaneous cost and memory
   limits, early cursor close and cross-core peaks before extending this
   to ordered join matches, windows or DISTINCT.

## Reproduction and scope

Run these sequentially with no other benchmark work. Each mode unpacks
revision `49ff6344b` in a private build directory. The runner uses Go
1.28rc1 on Linux amd64, cgo disabled, CPU 0. Query names refer to the
[benchmark corpus](../../../../corpus/benchmarks.toml) and
[executor fixtures](../../../audit_trace.rb). There is no workload
weighting. Timings measure file-backed, warmed, prepared queries under
default work memory. They exclude database setup and preparation.

```sh
mise run experiment:go-executor-audit memory
mise run experiment:go-executor-audit memory-trace
mise run experiment:go-executor-audit memory-focus
mise run experiment:go-executor-audit memory-profile
```

- `memory` runs three warmups and eight measured executions for each
  case and setting. `memory-focus` uses three and twelve. Each writes
  `runs.tsv`, archived here as [survey](survey.tsv) and [focus](focus.tsv).
  All 168 survey pairs and 20 finite versus default control pairs matched
  fingerprints, row totals, iterations and checksums. Intermediate
  controls also matched. Ratios divide the unrounded medians.
- `memory-trace` uses a separate counter build. It measures one execution
  after two warmups, then reuses the prepared query for boundary checks.
  [Trace columns](trace.tsv) count calls or rows entering the named sites
  in [audit_memory.rb](../../../audit_memory.rb). Counts can overlap.
  Admissions count active attempts including rejections. Peak and cost
  are logical bytes and the session cost delta. The `below` setting
  uses the finite peak minus one. Its peak column shows the actual high
  water mark during that execution. A failed execution has `failed=1`.
- `memory-profile` collects CPU and allocation samples separately.
  Allocation profiles use an 8 KiB sampling interval and subtract a
  snapshot after warmup. The [extract](profiles.tsv) retains the ten
  leading flat sites plus selected executor functions from each
  `go tool pprof -top` report. Sampling makes small differences uncertain.
  Full profiles remain in the local evidence directory.
