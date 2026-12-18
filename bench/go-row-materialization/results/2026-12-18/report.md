# Go executor audit, December 2026

**Two different problems need different fixes.** A comparison inside an
already typed loop explains most of the two measured slowdowns. The larger
opportunity is at operator boundaries where a single change in the SQL
can cause every input to be converted to a row. For example, adding an
unsupported expression to a ten-row projection expanded 10,000 rows
before the sort.

This is a measurement of the Go core at `e7d2a8ad5`. The
[prior evaluation](../../../../spec/design/go-typed-execution.md) compares
earlier designs. The experiments below change no shipped executor or
observable contract.

## 1. Reproducing the regressions

The original four-pair, 400-iteration comparison reported +3.5% for the
numeric grouped pipeline and +2.5% for the shared CTE. A fresh repeat with
the saved binaries gave +4.3% and +2.6%. Rebuilding the two revisions
with the same harness reproduced the executable code sections byte for
byte on this machine.

The experimental third build replaces only `typedComparison.eval` in the current core
with its body from `f2693bd50`. It still uses the new shared comparator for
ordering and NULLIF. [Raw timing results](comparisons.tsv) cover all six
orders of the three builds, with 20 warmups and 400 executions per query
per process. These are medians of the six process means.

| Query | Before | Current | Current with earlier loop | Current vs before | Earlier loop vs current |
|---|---:|---:|---:|---:|---:|
| Grouped inline chain | 2.125 ms | 2.197 ms | 2.131 ms | +3.4% | −3.0% |
| Shared materialized CTE | 2.791 ms | 2.870 ms | 2.766 ms | +2.8% | −3.6% |

The earlier loop beat the current loop in six of six grouped runs and
five of six shared runs. All row counts and checksums matched. Allocation
counts and bytes were effectively the same across the two current builds.

### CPU profiles

Go pprof sampled 3,400 executions per build and query, after warmup.
Times below are cumulative CPU seconds, including callees. Rows overlap.

| Measured function | Group before | Group current | Shared before | Shared current |
|---|---:|---:|---:|---:|
| Total samples | 7.24 | 7.56 | 9.47 | 9.73 |
| `typedExpressions.load` | 2.85 | 2.89 | 1.47 | 1.44 |
| `typedExpr.evalInto` | 1.93 | 2.15 | 0.88 | 0.77 |
| `typedComparison.eval` | 1.44 | 1.79 | 1.29 | 1.48 |
| ↳ `batchColumn.compare` | — | 0.73 | — | 0.93 |

The grouped pipeline commits 83,986 scan positions, tests 121,083
positions across comparisons and converts just 64 batch cells to
`Value`, one representative per group. The shared CTE owns 100,000
rows, filters them twice, and converts **zero** batch cells to `Value`.
Neither expands a typed block to rows. The regression occurs on queries
that still use their intended paths.

In [typed_expr.go](../../../../impl/go/typed_expr.go), the shared
comparison handles integer, floating-point and text pairs. The current
amd64 disassembly of `typedComparison.eval` contains a call to
`(*batchColumn).compare` inside the present-pair loop. The other builds
do the integer comparison locally. The loop experiment isolates the source
change. It cannot separate the call cost from branching, register allocation
and instruction layout. There is no measurement of instruction-cache misses.
Keep the common comparison semantics. Test a small inlinable numeric
comparison or dispatch once per column pair before adding new kernels.

### Allocation profiles

The grouped query allocates 442,190 → 442,591 bytes per execution, about
1,624 allocations in both cases. The largest current flat sites include
`pipelineGroups.bind` (~85 KB) and `collectColumn` (~65 KB). The planning
stack under `planSelectPushed` accounts for ~175 KB inclusive even on this
prepared workload. The grouped fold is a poor place to look for a
per-input row allocation.

The shared CTE allocates 671,859 → 689,219 bytes, with 1,272 → 1,268
allocations. Subtracting the post-warmup allocation profile from the
end profile and dividing by 80 gives the following flat allocation sites.

| Site | Before, B/query | Current, B/query |
|---|---:|---:|
| `batchColumn.init` | 409,600 | 409,600 |
| `typedRelation.appendSlot` | 80,448 | 97,904 |
| `newTypedBatch` | 68,816 | 68,816 |
| `typedReader.selectRows` | 27,136 | 27,136 |

The 17,456-byte increase at the append site accounts for the net
17,360-byte increase with small offsets elsewhere. A retained relation
stores a growing slice of `typedBatch` headers. On amd64 each header grew
from 64 to 80 bytes with the conditional charge and the pointer to
per-position charges. A 100,000-row relation needs 391 blocks. Growing
the slice allocates several backing arrays, so cumulative bytes exceed
the final extra 6,256 bytes. Keep execution scratch on the reader and
consider a compact owned block containing only row count and columns.
The comparison experiment recovered the time without recovering these
bytes. Treat the two effects independently.

## 2. Where representation changes cost the most

[All 43 traces](transitions.tsv) include counts and uninstrumented query
measurements. Each comparison below produced identical result counts and
checksums on the fixture. The SQL variants are diagnostic controls.
They include the entire query and can differ in planning, evaluation and admission work.

| Inputs and query | First form | Second form | Time, ms | Allocated KiB | What changed |
|---|---|---|---:|---:|---|
| 10k-row CTE, same consumer | `SELECT id,v` | `SELECT id,v+0 AS v` | 0.959 → 0.364 | 3,044 → 185 | 20k gathered Value cells copied into owned blocks → direct typed production |
| Top 10, three outputs | `abs(x)` | numeric CASE | 1.053 → 0.375 | 1,985 → 191 | 10k rows expanded → 10 positions gathered |
| Top 10, two outputs | `ORDER BY x+0,id` | `ORDER BY x,id` | 1.519 → 0.369 | 3,230 → 158 | 10k rows expanded → 10 positions gathered |
| SUM through LIMIT 8k | `abs(v)` | numeric CASE | 0.615 → 0.086 | 472 → 34 | 8k whole rows decoded → 8k committed batch positions |
| Count 40k equijoin matches | One computed CTE input | Two base tables | 13.609 → 3.480 | 25,360 → 3,170 | 20k expanded input rows → direct match gathers |
| Same numeric grouped chain | Forced middle materialization | Inline | 7.758 → 2.094 | 8,222 → 432 | 38k outputs repacked → no owned input blocks |

**Bare projection.** A column-oriented result can still hold generic
values. The bare producer uses dense `[]Value` columns, then
`execRelation` calls `put` on every cell. The identity expression changes
producer selection. The order of magnitude difference in bytes costs only
nine more allocations here, because the allocations are large slices.
A direct owned destination for the gather can eliminate a round trip.
Keep the logical gather reservation live while admitting individual rows.

**Mixed expressions.** The sort in the `mixed` case still evaluates
`abs` only for output rows. The expensive part is that binding the
projection failed before the reader could sort positions. Preserve the
typed filter and order even if one projection needs the existing row
evaluator. For a residual predicate the boundary comes earlier. The
`residual` case expands 10k rows and pushes 19,903 rows through spools.
An unsupported expression in an inline producer can also cause the
entire chain to use ordered pulls. The direct aggregate operand path
already has an example of bridging selected operands in
[leaf_operand.go](../../../../impl/go/leaf_operand.go).

**Join ownership.** A base-table count holds 20k input rows and 40k
matched rows in owned blocks. Introducing one bare CTE input expands
both the CTE and the other input, producing 140,002 ordinary spool
pushes across stages. Giving that CTE a computed projection removes its
bare gather but leaves both expansions. Two CTEs still expand 20k rows.
The `pushed` case reads one side through 10k masked rows, then expands
the other 10k. The `join_rows` top-10 case uses 50k calls to
`readInto` and 160k spool pushes. Fixing just the hash function will
leave these transfers intact.

**Pipelines and demand.** The derived query with LIMIT 100 OFFSET 21k
pulls 45,661 producer rows and converts 91,320 batch cells. It allocates
only 44.5 KiB thanks to reusable scratch. A single-table typed projection
with a similar window converts 150 cells for its 50 three-column outputs.
They are different queries. The contrast identifies where to investigate
early termination. In the forced materialization case
the pipeline emits rows into an eager drain, followed by 38k repacks.
In the owned text grouping control only 32 finalized groups are repacked.
Prioritize bridges proportional to input cardinality.

**Limits and blocking.** With the same 10k-row numeric CTE, a generous
statement cost limit or query-memory ceiling still causes 10k expansions.
The former precludes bulk parent evaluation. The latter requires individual
admission on transfer to the filtered spool. With 64 KiB of work memory
there are also 15,049 row writes and 15,049 reads in the spill codec.
The three cases take 1.612, 1.072 and 2.371 ms respectively, compared with
0.311 ms on default limits. These behaviors preserve observable failure
order and memory accounting. A faster implementation must verify those
observables, including an aborted prefix.

## 3. Executor inventory

The table follows the read path and its boundaries with writes. A
`storedRow` contains generic `Value` slots. A numeric Value holds its
number inline, so converting one cell need not allocate. A generic
column lane is a slice of Values. A typed block instead stores native
payloads and NULL bits. A position vector or selection can reference
the same immutable payload many times. These distinctions matter when
interpreting allocation counts.

| Boundary in `impl/go` | Representation and lifetime | When rows appear |
|---|---|---|
| [Storage](../../../../impl/go/pmap.go), [page decode](../../../../impl/go/format.go) | A packed leaf keeps encoded columns. A decoded leaf already owns rows. `rowInto` can fill private scratch. `readMasked` resolves touched cells. | Ordinary range pulls reconstruct columns in storage order, including lazy wrappers. Decoded snapshots must remain immutable. Point, index and host read-ahead paths have separate ownership rules. |
| [Scan selection](../../../../impl/go/exec_scan.go), [typed scan](../../../../impl/go/typed_scan.go) | `bindStreamingScan` can use a skip-only bitmap or a typed window with per-position charges. `typedScan.next` advances the cursor to one output. | `typedScan.row` converts output slots. A skip-only cursor still reads matching rows. An unaccepted leaf, failed expression or insufficient headroom resumes ordinary visitation. |
| [Direct aggregate and projection](../../../../impl/go/batch.go) | Packed kernels can reduce without creating a typed block. Computed operands can write typed scratch. Bare projections gather generic columns. | A decline can run ordinary expressions on selected inputs. Probe rollback, key representatives, final groups and aggregate state handover retain Values. The product control reaches neither the typed loader nor the general packed Value decoder. |
| [Typed expressions](../../../../impl/go/typed_expr.go), [branches](../../../../impl/go/typed_branch.go) | A bounded expression tree shares up to 64 slots, selection masks and checked native arithmetic. Text can borrow inline spans. | Unsupported layout, operation, collation, binding width or host semantics can reject the enclosing consumer. A trap replays reached work in order. Preserve short circuiting and per-prefix charges. |
| [Inline sources](../../../../impl/go/pipeline.go), [aggregate drive](../../../../impl/go/pipeline_aggregate.go) | `foldBatches` borrows through filters, projections and windows, committing only successful work. Reverse input needs one reorder. | Nonaggregate inline LIMIT uses `nextInput` and per-stage rows. An unsupported aggregate chain can switch to the same drive. LIMIT bounds demand even on this path. |
| [Owned relations](../../../../impl/go/typed_relation.go) | `relationBuffer` holds rows or native blocks. CTE references have private bitmaps. Owned text must survive page reuse. | `execRelation` drains typed output directly, copies generic lanes, or uses the eager row bridge. A failed reader bind can lead to `expand` of a full CTE. Singletons and unsupported schemas keep rows. |
| [Grouping](../../../../impl/go/pipeline_group.go), [reduction](../../../../impl/go/typed_batch_reduce.go) | Dense ordinals and accumulators survive batches. A sealed input can retry a declined group probe. | Finalization produces group rows for HAVING and ordering. The owned integer-to-decimal sum calls `col.value` for each selected input. The 10k `wide_sum` trace records 10k such conversions. |
| [Ordering](../../../../impl/go/typed_order.go), [leaf sort](../../../../impl/go/leaf_sort.go) | Direct uncollated keys over owned blocks sort private positions. A packed sort can narrow candidates by bitmap and first key. | Computed or collated keys keep row sorters. The typed base sort reads 69 masked candidates for 25 outputs. The owned text sort gathers 150 positions for OFFSET 100 LIMIT 50 and converts 100 result cells. |
| [Joins](../../../../impl/go/typed_join.go), [blocking driver](../../../../impl/go/blocking_exec.go) | Two eligible resident base inputs in the bounded hash path keep key bytes and ordinals. A typed aggregate can gather and recheck matches. | CTEs, pushed predicates, ordinary projections, multiway, lateral, index-driven and streaming joins can use rows. The typed join also reconstructs rows for some rechecks and output. Preserve NULL extension, collision checks, build order and full ON semantics. |
| [DISTINCT and windows](../../../../impl/go/window.go) | DISTINCT can stream projected keys or use blocking state. Window partitions reference rows. | Owned input to DISTINCT or a window can expand before processing. Both controls expanded 10k rows. DISTINCT pushed 40,101 rows across spools for 101 outputs. The window control expanded all inputs despite LIMIT 10. |
| [Subqueries and set operations](../../../../impl/go/plan_query.go), [initializers](../../../../impl/go/exec_emit.go) | Hidden queries can use `execRelation`. EXISTS can inspect the count. A scalar subquery reads one row after cardinality checks. | IN, ANY and ARRAY can copy a whole column into a flat Value vector. The IN control converts 100k cells. Correlated point queries repeat per outer row. UNION ALL combines row results. Recursive working tables, set-returning functions and writable CTEs keep row contracts. |
| [Spool](../../../../impl/go/blocking_spill.go), [spill](../../../../impl/go/spill.go) | A resident spool can retain a typed reader. Charged maps, sorter runs and spill files track their own residency. | `each` can expand a native source. A failed admission transfers the prefix in order. Scratch stores encoded rows and packed aggregate state. Keep work memory distinct from the query-memory peak. |
| [Output](../../../../impl/go/api.go), [conversion](../../../../impl/go/ergonomic.go) | Eager and lazy drives share seven emitter modes. The deferred cursor can run a whole statement on first demand. | `Rows.Row` exposes Values. `Scan` converts into host destinations and `Values` allocates a host slice. Do not give a retained result a borrowed scratch lifetime. |
| [DML](../../../../impl/go/dml.go), [MERGE](../../../../impl/go/merge.go) | Target rows, conflict checks, old/new versions and RETURNING projections use row-shaped data. | INSERT SELECT and MERGE consumers are additional boundaries. These were inspected statically, outside the timed read suite. |

The two drives in `emitter.drainEager` and `bufferedScanCursor.nextRow`
span 196 and 170 source lines respectively, including comments. The
`emitColumnar` cases alone occupy 28 and 26 lines, plus 19 in
`execRelation`. Those 73 lines are a concrete consolidation target.
Some charging and ownership work must remain. The inventory gives no
credible net deletion estimate until a replacement has passed the same
checks. In particular the ordered evaluator still handles uncommitted
suffixes, scalar-only expressions, errors and unsupported types.

## 4. Recommended sequence

1. **Repair comparison throughput.** Benchmark a shared numeric primitive
   that inlines in the present-pair loop. Verify NULLs, mixed widths, NaNs,
   signed zero, byte ordering and charges. Keep the compact owned-header
   change a separate allocation experiment.
2. **Write bare projections to typed destinations.** Start with a
   materialized producer whose consumer already accepts blocks. Use the
   same gather selection and row-by-row admission. The `bare` control
   should lose its 20k intermediate cells while point and range controls
   stay healthy.
3. **Keep the selected positions when an output expression declines.**
   Begin after ORDER BY and LIMIT. Evaluate a residual projection with
   borrowed scratch for just the ten returned rows. Check alias ordering,
   expression traps, retained outputs and early close. Extend this to
   filters and inline pulls only after the output boundary works.
4. **Let a resident join take an owned input.** Use the existing key
   encoders and match order. Test `cte_calc_join` first to separate the
   join from the bare producer. Then cover two CTEs, pushed filters,
   nonaggregate outputs, and work-memory handoff. Keep joins with
   independent outer bindings on their existing paths initially.
5. **Reassess blocking and type coverage.** DISTINCT, windows, Boolean
   layouts, flat membership vectors and numeric SUM expose different
   costs. Measure their prevalence before extending the common design.
   Keep inter-core cost, guard order, memory peaks and spill behavior
   under test. Run differential and NoREC checks for each optimization.

## Reproduction and scope

Run these individually on an idle Linux host with the pinned revisions
available locally. The default is CPU 0. Set `JED_AUDIT_CPU` to select
another available CPU. The measured host used Go 1.28rc1, Linux amd64,
CGO disabled, an Intel Core Ultra 9 285K and the file-backed scratch
engine. The task archives only the needed sources into a fresh directory
under `.dev`. Output goes to a fresh directory under `bench/results`.

```sh
mise run experiment:go-executor-audit compare
mise run experiment:go-executor-audit profile
mise run experiment:go-executor-audit trace
```

- [Compare](../../audit_compare.rb) runs all three builds with the same
  corpus and harness. The names `before`, `after`, and `inline` in the TSV
  denote the earlier revision, the current revision, and the temporary
  loop substitution. Inspect the binaries with Go's objdump on
  `typedComparison\).eval$` to check the generated calls.
- [Profile](../../audit_profile.rb) writes CPU profiles, allocation
  snapshots and pprof reports. Allocation runs use MemProfileRate 1.
  The snapshot writer contributes profiler allocations. Interpret named
  application sites and use uninstrumented runtime counters for totals.
- [Trace](../../audit_trace.rb) defines the extra fixtures and every
  probe. It runs 16 scratch controls and 27 focused cases with three
  warmups and eleven measured executions each. It checks results and row
  counts against the plain build and checks six groups of equivalent
  controls. The first five columns of the trace TSV come from the plain
  run. Counts come from a separate, single-session build with probes
  active during measurement. A short trace run is useful for ranking
  large effects. Use alternating pairs to decide small differences.
- Query timing includes parameter generation, cursor use, draining and
  checksum work. Allocation totals include process background activity.
  Bytes are cumulative Go allocations per query, distinct from peak live
  heap or the engine's logical reservations. This is a selected workload
  with no production frequency weighting. No new SQL behavior was tested
  against an external oracle.

### Reading the trace counters

Counts are per execution. Some events are nested. Adding the columns
would double-count work.

| Unit | Columns |
|---|---|
| Storage | `packed` counts calls to packed Value decoders. `full_row` counts whole-row reconstructions and `masked` counts masked row requests. `lane_row` counts generic projection gathers. `lane_to_owned` counts their copied cells. |
| Execution | `load` counts physical positions passed to the typed expression loader. `committed` counts input positions advanced by the inline aggregate batch drive. `pull` counts successful producer rows handed to inline stages. `stage_row` counts intermediate row projections attempted. `tested` counts active positions entering computed comparisons, including NULL tests. |
| Ownership | `owned` counts appended typed row positions. `repack` counts appends from generic rows. `cte_read` counts CTE reference rows, `filter` the size of typed reader inputs, `gather` indirect positions and `match` join candidates in native ON windows. |
| Conversion | `join_expand` counts join row fills, `expand` calls to `typedBatch.row`, `to_value` calls to `batchColumn.value`, `operand_row` calls to the leaf expression bridge, and `eval` recursive evaluator entries. Other code can construct Values directly. |
| Blocking | `spool` counts ordinary row pushes across stages. `spill_write` and `spill_read` count calls to the row codec. They exclude other scratch formats. |
