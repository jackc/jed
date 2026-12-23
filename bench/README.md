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
