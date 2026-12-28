# bench/ — cross-core, cross-engine wall-clock benchmarks

Compares the three jed cores (Rust, Go, TS) against each other and against PostgreSQL
and SQLite on a shared, language-neutral benchmark corpus. **Canonical design:
[spec/design/benchmarks.md](../spec/design/benchmarks.md).**

`mise run bench:spill` runs the separate Linux spill workload from
`corpus/spill.toml`: JOIN, GROUP BY, DISTINCT and ordered-set aggregation over 32,768 wide rows with a
1 MiB `work_mem` and page cache. Each query runs in a fresh process, drains its
cursor, and records elapsed time, peak RSS, result checksum, and deterministic cost.
The driver compares unlimited, forced-spill and default-budget execution across all three cores
and fails if their results or costs differ. Setup is excluded from query memory
and timings. Input exceeds the operator budget; this does not assert that it
exceeds physical machine RAM or that `work_mem` caps process RSS.
Use `mise run bench:spill <rows> <payload_bytes> <work_mem>` to change scale; raw results
and workload metadata go into `bench/results/spill-<timestamp>/`.

`mise run bench:ts_compare_matrix` compares frozen master and branch TypeScript sources on Node
and Chromium: master direct, branch direct, and the branch's production worker API. It checks
typed results and costs, rotates run order, and measures throughput and responsiveness separately.
See [the comparison harness](ts/compare/README.md) for controls and limitations. Generated
snapshots, browser bundles and raw measurements stay in ignored `bench/results/`; compact reports
can retain conclusions and reproduction details without committing the raw runs.

```
mise run bench:setup # generate benchmark databases (once; fingerprint-gated)
mise run bench:run   # run every harness binary, then print the comparison table + HTML
mise run bench:report # re-print the newest results
mise run bench:html  # static HTML report (bars, multipliers, Δ vs the previous run)
mise run bench:markdown # the same report as Markdown (terminal / VS Code preview)
mise run bench:diff  # machine-readable JSONL diff of two runs (newest vs previous)
```

See the [serial scan and join controls](../spec/design/benchmarks.md#serial-scan-and-join-controls)
for focused runs and their application counterparts.

- `corpus/` — the shared benchmark + dataset definitions (TOML).
- `go/`, `rust/`, `ts/` — per-language harnesses; **separate modules** with their own
  dependency manifests (PG/SQLite drivers live here, never in `impl/*`). One binary per
  engine/driver variant, all emitting identical JSONL.
- `ruby/` — the **Ruby-gem overhead** harness (`jed/ruby/wrap`): the same corpus through the
  gem, so its delta vs `jed/rust/core` is the binding tax (FFI + marshalling + coercion). Reuses
  the shared PRNG + checksum; no new dependency. See [benchmarks.md §7.1](../spec/design/benchmarks.md)
  and [ruby/README.md](ruby/README.md).
- `data/`, `results/` — generated; gitignored.

Wall-clock numbers are environment-relative and deliberately **not** part of `mise run ci`
or the conformance contract — but every result carries an answer checksum and
`bench:report` fails on any cross-engine disagreement.

## Timing and resuming runs

```sh
mise run bench:run contradiction --time-ms 100
mise run bench:run custom_plan_gin_common_tag,constant_folding_scan_bound
mise run bench:run join_nway_cte_8 --fixed
mise run bench:report bench/results/RUN
mise run bench:run --resume bench/results/RUN
mise run bench:workloads --resume bench/results/WORKLOAD_RUN
mise run bench:run:test
```

Start the local PostgreSQL cluster with `mise run dev` and run
`mise run bench:setup` before the standard suite. A filter matches a
substring. Use a comma-separated list for multiple exact names.

Each driver targets **700 ms per ordinary query or rollback benchmark**,
stopping after a whole operation once it has collected the verification
sample. The corpus count is the ceiling. Setup and up to five warmups
are extra. A slow operation can exceed the target. Each driver reports
its actual count. The run's `benchmarks.toml` records the budget, ceiling,
warmup and verification sample for every selected case.

Read checksums compare the first answer for constant SQL or the first eight
seeded executions for parameterized SQL, limited by the authored count.
Every iteration still drains and processes the rows. A rollback checks
the final table count. Use `--fixed` to reproduce the full authored
sequence and checksum. Cache-sensitive point lookups, serial inputs, cold
opens, concurrent reads and committed writes keep their fixed schedules.

The task prints its resume command before measurement. Each complete JSONL
line survives a later error or interrupt. Pass just `--resume` and that
directory to reuse the saved settings. The interrupted case starts over,
and successful drivers and application plans are reused. A changed checkout,
corpus, input fingerprint or damaged completed file requires a fresh run.
The terminal report accepts an explicit partial directory and returns a
failure status to signal incomplete coverage. Automatic reports and diffs
skip unfinished runs.

## Cursor instrumentation

After `mise run bench:setup`, run `mise run bench:instrumentation` to compare an
ordinary drain, reading the cursor stats once, capturing execution paths,
capturing the selected read plan with actual costs and row counts, capturing
both diagnostics, and executing SQL
`EXPLAIN (ANALYZE, VERBOSE)`. The SQL mode
returns plan rows and has a separate cross-core checksum. The task keeps
statement and lifetime limits on, rotates mode order over six passes and
reports median ns/op. The default target is 100 ms per case per pass, subject
to iteration caps. Set `--time-ms` to change the target. A separate untimed
pass checks native operator profiles across all three cores for the same
verification bindings. Run `mise run bench:instrumentation --verify-only`
to check those profiles without timing. The controls include the cost of
the window feeding DISTINCT and a packed array reduction over 200,000 rows.
The raw results, limits and profiles are saved under
`bench/results/instrumentation-*`.

## Diagnostic plan comparisons

```sh
mise run bench:plans --smoke
mise run bench:plans --filter where_pushdown_join --request '["v1","2 scan full","1 nested full"]'
mise run bench:plans --filter where_pushdown_join,join_selective_start_9,join_selective_continuation_9,join_sparse_probes,issues_release --time-ms 100
mise run bench:plans --filter issues_release_light,issues_release_dense,issues_release_rare --time-ms 100
```

The two default cases build small scratch databases.
`join_selective_continuation_9` keeps the driver fixed and delays a
sparse hash join until after seven primary key probes. The optional
`join_sparse_probes` case moves a dense primary key join ahead of a sparse,
filtered secondary lookup on analyzed scratch tables. The optional
`issues_release` case uses the existing indexed medium issue tracker.
Its three optional controls use the same edited plan. Compare `light` and
`dense` to see the effect of more assignments and labels per issue, then
compare `dense` and `rare` to isolate the effect of label frequency. These
controls use organization-local ranges and run only through `bench:plans`.
The runner first captures the optimizer's choices, then replays them
and compares a separately edited [plan request](../spec/design/plan-replay.md).
Use `--request` with one case to override the edit in
[plan-requests.toml](corpus/plan-requests.toml). Ordinals count from one
in the original FROM list. For example, `["v1","5 * *"]` forces only
the driver. Full profiles and timing samples are in the printed results
directory. See the [measurement protocol](../spec/design/benchmarks.md#diagnostic-plan-comparisons).

### Join and statement reuse experiments

```sh
mise run bench:existence --time-ms 100
mise run bench:first_match --time-ms 100
mise run bench:run hash_semi_join,hash_anti_join --limited --memory-mib 512 --time-ms 100
mise run bench:run indexed_first_match --limited --memory-mib 512 --time-ms 100
mise run bench:reuse
```

These run all three Jed cores with cost limits and 512 MiB of query memory.
The standard pair includes PostgreSQL and SQLite for compound integer
and text keys. Add `--smoke` to `bench:existence` or `bench:reuse` for
a quick correctness check. Each diagnostic saves its inputs and a
`report.tsv` under `bench/results/`. The existence experiment compares
equivalent ways to count matched and unmatched parents, with duplicate and
NULL child keys, before and after indexing. It checks answers, profiles
and selection of both hash existence joins. The `indexed_first_match`
case exercises both predicates of `issues_blocked` with 64 dependencies
per issue, including a rejected first candidate.

`bench:first_match` reruns that query with and without `ANALYZE`.
It compares estimated and actual outer rows for the first page, a
descending page and a second page that exhausts the scan.
It also tests semi-joins and anti-joins with a qualifying child in
position 2 or 64. Each run checks the answers and all three native
profiles, then reports the selected method, estimate, actual cost,
first use and reuse time. Use `--smoke` to skip timing.

The reuse experiment compares fresh session calls with a benchmark-only
LRU of prepared statements keyed by exact SQL. It checks the answer and
cost of every call across modes, passes and cores. Compare median trace
time over three passes. The 16-entry and 4 KiB bounds cover entries and
their SQL keys. Parsed statements and plans can take additional memory.
See the [diagnostic protocol](../spec/design/benchmarks.md#join-and-reuse-diagnostics).

## Durable mutations

After `mise run bench:setup`, run `mise run bench:mutations` to time
prepared INSERTs, DELETEs and UPDATEs through synchronous commit on the three
native Jed cores. The thirteen cases cover batch insertions, clustered and scattered deletes,
new, existing and unchanged tags, fixed and variable primary keys, sparse replacements
with and without GIN, and rebasing the offsets of surviving packed
arrays. Both cost ceilings and a 512 MiB query memory limit apply.

Each trial starts from a synced private copy. The worker commits a small
marker write and warms the prepared mutation with a rollback before
timing BEGIN, the mutation and COMMIT. The task checks affected rows,
statement cost and file bytes, then reopens the final images to check
counts and tag or ID lookups. The default is three warmups and 11 measured
trials per case. Use `--samples 21` for a longer run or `--smoke` for
one verification pass. Read `medians.tsv` and the raw `samples.tsv` in
`bench/results/mutations-*/`. Total time uses the sum within each trial.
`pages_written` counts the timed commit's dirty pages, manifest overflow
pages and alternate meta page. File growth padding is excluded.
Repeat with `--preallocate` to give each file one extra seed length
of space before timing. Compare `seed_bytes` and `final_bytes` in the
raw samples to check for file growth, including the warmup marker.

## Cost calibration

Run the native Jed drivers against prepared data. The optional application
directory supplies the saved SQL and dataset manifests only. The task checks
dataset fingerprints and makes fresh measurements. Pick a run with the desired
taxi scale, tracker size and indexes. The default timing target is 100 ms.

```sh
mise run bench:cost --filter control_pk_range,full_scan_agg
mise run bench:cost --workloads bench/results/WORKLOAD_RUN
mise run bench:cost --resume bench/results/cost-RUN
mise run bench:cost_report bench/results/cost-RUN
```

Each run writes `costs.csv`, `operators.csv` and `calibration.md`. The [calibration protocol](../spec/design/benchmarks.md#cost-calibration)
uses a 250 million unit statement budget, one billion lifetime units and
512 MiB of query memory. Timing runs use the regular prepared drivers.
Profiling runs use separate processes and the same parameter stream. Reads
skip the warmup bindings and drain up to eight bindings of the original prepared
query with native plan capture. Each `profiles/*.jsonl` line holds the benchmark
name and a list of `[depth, est_rows, est_cost, actual_cost, node, detail, counts]`
records. In profile version 3, `counts` holds output rows, input rows, rows removed,
loops, hash build rows and hash probe rows. The report checks all six across cores
and exports [these counts](../spec/design/explain.md#31-actual-cardinalities)
as individual columns in `operators.csv`. Unavailable values (−1) appear as blank
cells. Measured zeros are preserved. Depth zero identifies each statement total.
DML uses EXPLAIN (ANALYZE, VERBOSE)
with its wrapper removed. ALTER supplies only the cursor cost, with -1 for
both estimate fields. Treat plan details as sensitive. Nested costs are
inclusive. `operators.csv` also identifies the source, binding, statement and
parent and subtracts direct child charges for the operator's own cost. These
costs do not measure operator timings. Write costs cover SQL
in one initial operation, including all batch statements. They omit
transaction controls and physical durability. Profiles record the observer
query against the initial committed state before applying the edit.

## Typed execution

`mise run bench:typed-executor` runs the [shared plan](typed-execution/plan.json)
with per-statement ceilings of 1,000,000,000 cost units and 1,000,000,000
query-memory bytes. [The first baseline](typed-execution/results/2026-12-22/report.md)
includes the comparison and the resolution of a session cost discrepancy.
The [inline integer results](typed-execution/results/2026-12-22-inline/report.md)
measure the first Rust and TypeScript port against that baseline.
The [materialized CTE results](typed-execution/results/2026-12-22-owned/report.md)
compare owned blocks and independent readers with the inline port.
The [integer grouping results](typed-execution/results/2026-12-22-groups/report.md)
measure chained projections feeding whole and grouped aggregates.
The [text chain results](typed-execution/results/2026-12-22-text/report.md)
cover reverse scans, text predicates and grouped text extrema.
The [fixed decimal results](typed-execution/results/2026-12-22-decimal/report.md)
measure exact arithmetic projections feeding grouped SUM and AVG.
The [group output results](typed-execution/results/2026-12-22-group-output/report.md)
measure ordering those groups by position and returning the LIMIT window.
The [HAVING results](typed-execution/results/2026-12-22-having/report.md)
measure filtering finalized groups and computing integer, decimal and text sort keys.
The [direct scan results](typed-execution/results/2026-12-22-direct-groups/report.md)
measure that same output path over resident base-table groups.
The [direct accumulation results](typed-execution/results/2026-12-22-direct-fold/report.md)
measure native grouping over full scans and primary-key ranges.
The [shared decimal results](typed-execution/results/2026-12-22-shared-decimal/report.md)
compare repeated arithmetic with a single projected product.
The [TypeScript decimal profile](typed-execution/results/2026-12-22-ts-decimal/report.md)
separates scanning and AVG finalization, with CPU and allocation samples.
The [TypeScript group-state profile](typed-execution/results/2026-12-22-ts-groups/report.md)
compares integer, text and decimal groups, including live storage before finalization.
The [TypeScript primary-key profile](typed-execution/results/2026-12-22-ts-keys/report.md)
compares elided and separately stored copies of the same integers.
The [TypeScript integer input profile](typed-execution/results/2026-12-22-ts-inputs/report.md)
measures repeated reads across filters, grouping and CTE projections.
The [terminal projection results](typed-execution/results/2026-12-22-terminal/report.md)
compare forward, reverse and chained LIMIT windows in Rust and TypeScript.
The [TypeScript query order results](typed-execution/results/2026-12-22-ts-order/report.md)
compare filtered integer aggregates before and after those windows.
The [terminal text results](typed-execution/results/2026-12-23-terminal-text/report.md)
measure text predicates and output aliases in both query orders.
The [terminal decimal results](typed-execution/results/2026-12-23-terminal-decimal/report.md)
measure exact arithmetic through LIMIT and OFFSET and the effect on later aggregates.
The [decimal predicate results](typed-execution/results/2026-12-23-decimal-predicates/report.md)
measure filters on stored values, products and aliases before LIMIT and GROUP BY.
The [decimal extrema results](typed-execution/results/2026-12-23-decimal-extrema/report.md)
measure whole and grouped MIN and MAX, including shared computed operands,
ordering and Rust group storage.
The [decimal grouping results](typed-execution/results/2026-12-23-decimal-keys/report.md)
compare stored and computed group keys, shared products and inline aliases.
The [composite grouping results](typed-execution/results/2026-12-23-tuples/report.md)
cover mixed keys and materialized readers. The [executor parity assessment](typed-execution/results/2026-12-23-tuples/parity.md)
compares seventeen queries across operators under both resource limits.
The [resident execution results](typed-execution/results/2026-12-23-resident/report.md)
repeat that comparison and add twelve checks for decimal joins, owned
readers, partitions, casts and scalar membership. Use `--parity` for the
original set and `--resident` for the additional cases.

Run serially on an otherwise idle host. Optional `BENCH_CPU=2` pins each
worker with Linux `taskset`. Use the timing directory printed by the second
command as `$run` below.

```sh
mise run bench:typed-executor --check
mise run bench:typed-executor
mise run bench:typed-executor --aggregates-first
mise run bench:typed-executor --trace "$run"
mise run bench:diff "$run" bench/typed-execution/results/2026-12-22-terminal/before
```

Use `--aggregates-first` to run the integer reductions immediately after
the point lookup, before the terminal projections. This tests sensitivity to
query order in fresh workers. The workload fingerprint includes the order,
so compare matching orders across revisions. For a shorter comparison,
add `--terminal-only` to either order. This runs the point lookup, fifteen
terminal windows and six aggregate controls. Use `--decimal-only` to
compare decimal filters and projections alongside integer and text windows
and sixteen decimal aggregates, including six MIN and MAX workloads and
five decimal grouping workloads.
In that subset `--aggregates-first` moves those aggregates to the front.
Use `--group-keys` for seven composite keys and four single-key
controls. Use the full plan for pipeline traces.

Use `--parity` for a separate [cross-operator comparison](typed-execution/parity.json)
with the same cost and memory ceilings. Its `--trace` mode checks answers,
costs, peaks and lifetime cost deltas across cores. It records conversions
without requiring each operator to use a particular physical path.

The Go setup worker creates one file from five existing 100,000-row
corpus fixtures and the 10,000-row `amounts` fixture for 16-byte decimal
slots. All workers open that file with a 64 MiB page cache.
The driver checks that its bytes stay unchanged. Five rounds rotate the
order of fresh Rust release, Node TypeScript and pure Go processes.
Each prepares once per case, warms up, then times execution through
cursor exhaustion. The reported time is the median of the five round
means. Review the fingerprint and individual round means before interpreting
a diff. Each core is compared to itself.

Row count, cursor cost and peak charged memory must stay constant across
executions and match across cores. One extra untimed drain per case
also checks answers in returned order, using SHA-256 over length-prefixed
UTF-8 rendered cells and a row separator. The plan uses one-line SQL
and results without tabs or line breaks. `--check` runs just this pass.

`--trace` adds counters in disposable source copies and runs the same
untimed pass. Supply the timing directory to check every result against
it. Counters cover packed leaf row reconstruction, row spool pushes,
scratch files, and committed input batches and rows at each core's inline
pipeline boundary. The derived, inline and empty cases must consume all
100,000 inputs in batches with zero packed row reconstructions.
For finite windows in Rust and TypeScript, `terminal_inputs` counts
committed source positions, including those skipped by OFFSET or a filter.
The trace checks the exact prefix and requires zero packed rows, spool
pushes and scratch files for all fifteen integer, text and decimal windows.
For the reverse decimal chain, it counts one physical product per
reached producer row and checks the charges for both expressions
against the other cores. For materialized and shared CTEs, spool pushes
stay bounded by the number of readers. Rust and TypeScript count the
rows stored in typed CTE blocks and read from them. The limited integer
chain must consume 83,986 inputs, the reverse text chain 91,776 and the
decimal totals query 100,000. Each must use typed batches with zero packed
row reconstructions. The materialized variant checks that one typed
reader consumes all 38,000 retained rows in Rust and TypeScript.
Rust and TypeScript must emit the grouped chains without spool pushes
and box exactly the output window, including only ten rows for decimal
totals. The HAVING cases add a materialized integer CTE, an inline decimal
rank and an inline text rank. All three must build just ten group rows
per port and avoid spooling. The same check covers direct base scans
with a primary-key range, integer ranking, decimal SUM and AVG, and a
computed text rank. The direct scans must also read the full bound in
typed batches, including 80,000 inputs before the residual filter in
`base_filtered`. Integer and text ranks and grouped decimal products
match the equivalent CTE and derived queries. The smaller Go integer and text groupings use 192 and 96 spool
pushes respectively. A dash marks a counter without a probe. Session
cost deltas must match across cores and equal cursor costs. Traces
exclude open and preparation. They measure specific operations, so zero
packed rows can still include individual cell reads and result construction.
For Rust and TypeScript, `decimal_ops` counts physical binary arithmetic
evaluations including NULL propagation. `total_adds` counts non-NULL
updates to exact totals. The repeated product must execute once per row,
and the nested expression once per operator per row, even when three
different aliases feed AVG, COUNT and SUM.
The `decimal_sum_only` and `decimal_few` controls isolate the effect
of removing AVG and reducing the group count. The latter and
`decimal_wide_slots` use 48 and 111 in-memory spool pushes respectively
in Go. Both Rust and TypeScript use zero. None writes scratch files.

The `groups_few` and `groups_integer` controls run the same five integer
aggregates over 16 and 32,769 groups. The latter crosses a capacity
boundary by one group. `groups_text` combines text winners and integer
state. `groups_totals` interleaves SUM and AVG for two distinct operands.
Rust and TypeScript must consume all 100,000 rows in typed batches and
construct just ten output rows in each case. The two totals require
100,000 multiplications including NULL propagation and 189,474 non-NULL
updates. Go uses 48 spool pushes for the 16-group control.

The `key_group` and `key_project` cases read the bigint primary key of
`bounded_orders`. Their `column_group` and `column_project` counterparts
read identical values in a stored column. Each pair must return the
same ordered result. The TypeScript trace counts numeric reads of
elided key members in `key_slots`. Within the integer input reader,
`integer_reads` counts numeric slot probes including NULLs and
`integer_value_reads` counts fallbacks to the ordinary value reader.
The four cases must process
all 100,000 rows in batches with no such value reads. Each key case
must read exactly one key slot per row.

`reuse_key` and `reuse_column` reference one bigint in two predicates,
a group key and two aggregate operands. `reuse_guard` moves the first
use of a key between a short-circuited predicate and the grouping key.
`reuse_inline` and `reuse_owned` square a filtered operand in an inline
projection and a materialized CTE. The trace checks physical reads
separately from statement cost and peak charged memory.

## Application workloads

These optional comparisons are separate from `bench:run` and CI. Start
`mise run dev` in this checkout. In a second terminal run one task at a
time, with no other work competing for the machine.

```sh
mise run bench:workloads:test                  # harness tests and offline fixture comparison
mise run bench:workloads                       # just the fixture comparison
mise run bench:workloads:status                # show and verify cached inputs
mise run bench:workloads:fetch taxi --scale small
mise run bench:workloads all --scale small     # all three suites
mise run bench:workloads all --scale medium --time-ms 100
mise run bench:workloads bank
mise run bench:workloads issues
mise run bench:workloads taxi --scale small --no-indexes
```

Application runs use fixed counts by default. Pass `--time-ms N` to a named
suite or `all` for the same per-driver read budget and verification sample
as `bench:run`. Authored counts still cap repetitions. First executions,
cold opens and writes stay fixed. Smoke requires fixed counts. Resume with
just `--resume DIR` to reuse the saved settings.

Use the test task before committing harness changes. The 49 smoke cases
check [pinned PostgreSQL answers](workloads/workloads.toml) on all nine
native drivers. They exercise the same loaders as the full runs. Only
`bench:workloads:fetch` downloads benchmark data. Building the drivers
may install existing project dependencies.

For a performance-sensitive change, run the same suite and scale on the
baseline and candidate revisions. Use the printed result directories as
arguments to `mise run bench:workloads:compare <candidate> <baseline>`.
This checks that SQL, parameters, input fingerprints, driver coverage
and answers match before emitting the usual `bench:diff` JSONL. Review
repeated measurements on the same machine. Timings are not pass criteria.

| Scale | Bank accounts | Yellow taxi trips | Issues | Comments |
|---|---:|---:|---:|---:|
| smoke | 1,000 | 8 synthetic | 300 | 3,000 |
| small | 1,000 | 10,000 | 1,000 | 10,000 |
| medium | 100,000 | 3,066,726 | 10,000 | 100,000 |
| large | 1,000,000 | 38,310,226 | 100,000 | 1,000,000 |
| xl | — | — | 1,000,000 | 10,000,000 |

The default suite is smoke. Named suites and `all` default to medium.
Use `--scale xl` only with `issues`. The fetch task defaults to small.
Large downloads, generation and database setup can take considerable
time and disk space. Allow room for the CSVs, three databases, indexes
and journals. Run `bench:workloads:status` before fetching.

### Banking

The [bank workload](workloads/workloads.toml) adapts PostgreSQL's
[pgbench transactions](https://www.postgresql.org/docs/current/pgbench.html)
to compact tables and a deterministic history sequence. Each driver gets
fresh tables for each case, 20 warmups, 5,000 prepared balance reads or
200 durable transactions. Simple transactions update an account, read its
balance and insert history. Full transactions also update the teller and
branch. Check history counts and balance invariants after timing.

### NYC yellow taxis

Fetch the desired scale explicitly, for example
`mise run bench:workloads:fetch taxi --scale medium`. This caches the
[2023 NYC Open Data CSV](https://data.cityofnewyork.us/Transportation/2023-Yellow-Taxi-Trip-Data/4b4i-vvec)
and [TLC zone lookup](https://www.nyc.gov/site/tlc/about/tlc-trip-record-data.page)
under ignored `bench/data/workloads/nyc-2023/<scale>/`. Small uses the first
10,000 trips ordered by Socrata row ID, medium uses January pickup times,
and large uses the full dataset. These subsets are not random samples.
All scales verify row counts. Small and the lookup also check pinned
SHA-256 values. The two larger extracts record hashes at fetch time.
Reusing the cache verifies those hashes. Keep source files, databases and
run directories out of Git. Only synthetic fixtures belong in
[fixtures](workloads/fixtures/).

The loader keeps the 19 trip fields and adds a file-order key and
elapsed wall-clock seconds. Amounts and distances are integer hundredths.
The [25 queries](workloads/taxi.toml) cover range scans, high-cardinality
route groups, top destinations, borough joins, window functions, correlated
maxima, conditional sums and data quality. To inspect index effects, run
the same inputs twice with and without `--no-indexes`. Review the two
plans separately since differing index definitions change the fingerprint.

### Issue tracker

The [generator](workloads/issues/generator.rb) streams 13 related tables
from a [fixed seed and reference date](workloads/issues/distributions.toml).
Each organization has four teams, ten projects and forty people. Two
projects receive 80% of issues and four people post 70% of replies.
Threads range from zero to 490 comments. Older tickets close more often,
critical tickets attract more comments, and bodies include Markdown,
Unicode and traces. The distributions are synthetic. Generation and
normalization are cached by source and settings under `bench/data/workloads/`.

The [read cases](workloads/issues/queries.toml) measure opening the
dashboard, pagination, detail, search and statistics, then analytical
reports. Compare `issues_team_cte` and `issues_team_flat` for repeated
eight-table planning. Compare their `issues_first_*` counterparts for
first execution. The paired answers must agree. `issues_triage` keeps
redundant join edges and `issues_release` joins ten relations.
`issues_handoffs` and `issues_ownership` test six-table CTEs with a
bidirectional filter and a two-column membership join, respectively. Preserve
these shapes when changing the generator.

[Writes](workloads/issues/write.toml) use independent scratch tables seeded
with 100 issues. Measure 50 durable creates or comments after one warmup
and a 10,000-issue import in one transaction. A second session reads
committed counts during a pending comment. This tests visibility and
latency under a fixed interleaving.

### Interpreting results

Go, Rust and TypeScript each run Jed, PostgreSQL and SQLite serially.
Timings include driver calls and local PostgreSQL socket round trips.
SQLite uses DELETE journaling and FULL synchronization. Setup, indexing,
ANALYZE and plain EXPLAIN are outside timing. Report queries normally
use one warmup and three measurements. The five tracker application reads
use 20 measurements. First-execution cases have no warmup.

Results live in `bench/results/workloads-*/`. Open `report.html` for
SQL, timings and links to plans collected via Go. See `run.json` for the
revision and settings, `datasets.toml` for input hashes and `benchmarks.toml`
for exact cases. Inspect `outcomes.json` and driver logs on failures.
A non-smoke taxi or tracker run isolates each case in its own process.
`WORKLOAD_TIMEOUT` defaults to 60 seconds per isolated driver process,
including startup, warmup and all iterations. Increase it for larger
inputs. Smoke and standalone banking group cases per driver with at
least 300 seconds per group. Incomplete comparisons fail.
See [the design](../spec/design/benchmarks.md#14-opt-in-application-workloads).
