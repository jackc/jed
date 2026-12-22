# Rust and TypeScript execution baseline with both limits

The best first port is the nullable integer filter and product feeding
`COUNT(*)` and `SUM` through a derived table or inline CTE. All four
forms, including the direct and materialized controls, returned the same
answer. Moving from direct to derived took **1.91× as long in Rust**
and **4.31× in TypeScript**. The corresponding packed row reconstruction
counts went from zero to 100,000 in both cores. Neither inline form
pushed rows to a spool. The extra work is in the streaming path.

Use the direct query to track scan and aggregate improvements separately.
Inlining adds 47,360 units of statement cost for projected rows, so the
timing difference includes real extra work. Removing row expansion alone
may recover only part of it. Go processed the derived and inline cases in
431 batches apiece. Compare future changes within each core.

## Measurements

Median of five process means in **milliseconds per prepared execution**.
The last two columns are the drained cursor cost and peak query-account
bytes, identical across cores. A zero peak means no charge to that
account. It says nothing about heap allocation or RSS.

| Case | Rust | TypeScript | Go | Cost | Peak bytes |
|---|---:|---:|---:|---:|---:|
| `point` | 0.002604 | 0.01774 | 0.001363 | 37 | 32 |
| `tiny_limit` | 0.009461 | 0.09004 | 0.01714 | 232 | 0 |
| `full_scan_pipe_derived` | 0.05845 | 0.4517 | 0.0364 | 1,637 | 0 |
| `empty` | 11.6 | 60.92 | 0.4661 | 342,298 | 96 |
| `direct` | 5.858 | 15.06 | 0.1211 | 342,298 | 96 |
| `derived` | 11.16 | 64.98 | 0.4238 | 389,658 | 96 |
| `inline` | 11.04 | 66.04 | 0.4132 | 389,658 | 192 |
| `owned` | 21.74 | 117.1 | 1.205 | 437,018 | 9,093,120 |
| `full_scan_relation_chain` | 16.37 | 93.45 | 0.9231 | 677,490 | 160 |
| `full_scan_relation_shared` | 36.05 | 154.8 | 2.469 | 792,638 | 15,757,600 |
| `full_scan_chainpipe_group` | 19.05 | 120.8 | 1.785 | 662,700 | 28,672 |
| `full_scan_chainpipe_materialized` | 25.49 | 130.1 | 2.198 | 700,700 | 8,509,536 |
| `full_scan_textmm_chain` | 44.13 | 287.3 | 6.103 | 1,750,582 | 15,168 |
| `control_totals_pipeline` | 27.03 | 320 | 7.983 | 1,532,543 | 6,553,600 |
| `mixed_top_k` | 2.014 | 10.34 | 1.363 | 30,247 | 1,920,000 |
| `resident` | 1.217 | 9.1 | 0.1495 | 50,033 | 200,064 |
| `spill` | 6.81 | 132 | 9.124 | 50,033 | 20,736 |

- **Early termination.** Rust and TypeScript expanded just three packed rows
  for the tiny LIMIT and 305 for the 100-row projection with OFFSET.
  Rust was faster than Go on the tiny LIMIT. Keep short inputs cheap.
- **Materialization.** The owned case pushed 94,722 rows into spools in
  each of Rust and TypeScript. The shared CTE pushed 292,422. These are
  push counts across stages, including repeated pushes of the same data.
  Owned blocks and independent readers are the next useful comparison.
- **Spill.** Moving from 64 MiB to 16 KiB of operator memory produced
  15 scratch files per core, down from 200,064 to 20,736 peak charged
  bytes, with identical rows and cost. The two Rust times differ by
  5.6× and the TypeScript times by 14.5×. Keep this as a distinct control.
- **Variability.** The full range of the five means for direct, derived
  and inline was below 4% of the median in Rust and TypeScript. Rust's
  short OFFSET projection had four means of 58–60 µs and one of 120 µs.
  TypeScript's mixed top-K and resident grouping ranges exceeded 20%
  of the median. Repeat those controls before attributing small changes.

## Accounting finding

On `full_scan_chainpipe_materialized` all three cores reported **700,700**
on the drained cursor and **890,636** as the change in cumulative session
cost. The other 16 cases agreed on the two meters. The difference of
189,936 is consistent with charging the derived body twice to the session.
The body runs with a live session meter and the parent then charges its
returned cost again. See [Rust](../../../../impl/rust/src/executor/exec_scan.rs#L2360),
[TypeScript](../../../../impl/ts/src/executor.ts#L32958) and
[Go](../../../../impl/go/typed_relation.go#L541).

### Resolution in `f36d9d8e6`

The [shared budget schedule](../../../../spec/conformance/suites/session/lifetime_nested.test)
reproduced the duplicate charge on a six-unit statement. The parent now
includes already metered child work in its own cost without charging the
session again. All three cores now report **700,700** on both meters.
Those three session deltas are the only changed fields in the 51 trace
records. The checked-in trace preserves the original readings.

All 21 CI steps passed. The [five-round rerun](accounting.tsv) matched
all answers, cursor costs and charged peaks. With the same plan, CPU and
toolchains, `mise run bench:diff` put 49 of 51 timings within 5% of
baseline. On the materialized grouping case Rust moved from 25.49 to
25.44 ms and Go from 2.20 to 2.18 ms. The two larger changes were both
in TypeScript.

| TypeScript case | Full suite change | Paired before | Paired after | Change |
|---|---:|---:|---:|---:|
| `owned` | −9.3% | 106.11 ms | 105.61 ms | −0.5% |
| `full_scan_chainpipe_materialized` | +6.3% | 165.85 ms | 168.47 ms | +1.6% |

The [paired check](accounting-pairs.json) ran those two cases in table
order on CPU 2 against one fixture. Each array contains eight process
means in ns, one per pair. Each process used ten warmups and fifteen
timed drains per case. The baseline core (`50dc2a314`) ran first in
odd pairs, the corrected core first in even pairs. Both used the same
Node worker and checked answers, costs and peaks against the original
baseline. Compare medians within this check because the shorter case
list changes the JavaScript warmup history. Neither initial difference
reproduced above 5%.

## Reproduction and scope

Run [the benchmark task](../../../README.md#typed-execution) with
`BENCH_CPU=2`. This run used Linux amd64 on an Intel Core Ultra 9 285K.
[Environment](environment.json) records the core revision, CPU number,
limits and toolchains. [Summary](summary.jsonl) includes the five means
in ns, per-case iteration counts, charges and result digests.
[Trace](trace.tsv) comes from separate disposable builds, verified against
all 51 timing records. TypeScript uses Node's synchronous API. The results
do not cover browsers, asynchronous execution, cold startup or limit
failures. All observations use the [same plan](../../plan.json).
