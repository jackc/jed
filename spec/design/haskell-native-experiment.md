# Native Haskell core experiment

Authorized 2026-11-17. `impl/haskell-native` is an independent, handwritten Haskell engine. It
exists to **find gaps in the specification**, not to reach a new host language: every other core
evaluates eagerly, so wherever the spec quietly assumes "this expression gets evaluated", seven
cores agree by accident. A lazy core makes those assumptions visible. The idea was proposed
2026-11-14 alongside OCaml, Erlang/Elixir and Lean; Haskell was picked because non-strict
evaluation is the one property no current core has.

## Baseline and lifecycle

- **Target:** the supported-core specification at `b0b51810c`, format v55 — full implemented
  baseline parity (SQL, types, built-ins, errors, costs, plans, storage, encryption, page
  service), not a subset.
- **Opt-in:** only explicit `haskell-native:*` mise tasks install, build or run Haskell. Default
  setup, tests, benchmarks, CI and the website never depend on it. Linux x86-64 only.
- **Frozen once verified**, like the other experiments (CLAUDE.md §2): later supported-core
  changes do not update it. Local commits only; pushing and master integration are separate
  decisions.
- **Built in sequence**, one slice at a time — expressions, execution, storage, encryption and
  page service — then an independent review. Evaluator findings settle before storage builds on
  them.

### Refresh to `637bd3e7a`, 2026-12-01 (second pass)

Also explicitly requested. The experiment branch was rebased onto master `637bd3e7a` without
conflicts; git dropped the branch's copies of `cc38ecbc0` and `e78b0983f`, which had landed on master
as `cf4f1018a` and `26998b644`. The rebase combined two changes that had never met: the branch's
run-on-first-use initplans (`b9d066e67`) and master's fold in every clause (`637bd3e7a`). Every core
then lost a subquery's cost when it first ran in an ordered-set or hypothetical-set direct argument
(FINDINGS 54). That was fixed in Rust, Go and TS (`e1bdfdbe8`), and cost.md "Subqueries" was
reconciled with first use. What changed in the Haskell core:

- **Histogram interpolation** (`5529f4deb`, statistics.md §6.2): the inequality and paired-range
  estimates place a probe within its bucket, `floor(S × (v - lo) / (hi - lo))` with
  `S = 1,000,000`, for `i16`/`i32`/`i64`, `date`, the timestamps and `decimal`, computed exactly
  with `Rational`. Other types keep the step CDF. The column facts carry the bounds' typed values
  next to their keys, and the regenerated `Jed.Gen.Estimator` carries `S`.
- **Every clause** (`637bd3e7a`): an expression `ORDER BY` key's uncorrelated subquery now runs
  once, on first use, like one anywhere else (FINDINGS 32). The other clauses already did.
- **Unmetered first use** (FINDINGS 54): an initplan's run counts its charges even inside an
  `unmetered` region.
- **Harness:** the per-file timeout went from 30 s to 120 s. `query/statistics_estimates_p9.test`
  grew with `5529f4deb` and needs about 35 s here. The harness's per-record handler had caught the
  timeout and reported it as three failing records.

Result: 779 of 779 applicable corpus files pass in memory mode (22,573 records).

### Refresh to `cc38ecbc0` (format v56, `index_fetch`) and `e78b0983f`, 2026-12-01

An explicitly requested, best-effort refresh: the core is an experiment, not a supported core, so
only what could be brought up to date was. The experiment branch was rebased onto master
`6b2ffb613`, then onto `cc38ecbc0`, then onto `e78b0983f` (BETWEEN's conjunct-order and aggregate
pins, one commit above master) (conflicts in two of the branch's Go-core commits, the strict-call and initplan
changes, resolved to master's renamed `Value` fields; the branch's own `query/index_volatile_operand.test`
was re-pinned for `index_fetch` with filler rows, as master did for its files; the Rust, Go and
TypeScript cores pass the whole corpus in memory and disk modes). What changed in the Haskell core:

- **Format v56.** The fixture loader reads the catalog as a copy-on-write B+tree (format.md
  *Catalog*, [catalog-tree.md](catalog-tree.md)): table-tree leaves keyed by group and name, one
  `bytea` body per entry, table definitions joined to their state entries, the database entry
  required, a set `page_flags` bit rejected on every page. The core still writes no pages, so its
  storage model (memory.md §8, `Jed.Pages`) counts the catalog as a tree instead of a chain, with
  v56's catalog clause for the repair exemption.
- **The experiment branch's own decisions**, which had landed in the supported cores but not here:
  a strict call evaluates every argument (functions.md §3), uncorrelated subqueries run on first
  use with key-bound sources run at block setup (grammar.md §26, cost.md §3), a rewriting
  `ADD COLUMN` serves the one validating scan (alter.md §2.6), and `CREATE TABLE … AS WITH <DML> …
  WITH NO DATA` analyzes the writable WITH without running it (create-table-as.md §3).
- **`index_fetch`** (`cc38ecbc0`, cost.md §3): charged once per table row point-fetched after a
  secondary B-tree, GIN or GiST hit, with the fetch's page reads, and counted by the estimator for
  every index-fetching candidate. Three older gaps it exposed were fixed with it: collated
  statistics keys (statistics.md §4.1), unknown-array elements on analyzed columns (statistics.md
  §6), and fixture trees keeping the image's page size.
- **BETWEEN** (`e78b0983f`, grammar.md §21, planner.md §3.0): a positive BETWEEN is now two
  conjuncts in the filter sort and an aggregate subject two aggregate calls (FINDINGS 53).
- **The rest of master since `b0b51810c`** (regex metering batches, the encryption review fixes,
  the `exp` / `sinh` / `cosh` range decisions, regenerated shared data) needed no change: their
  corpus files already passed, the generated catalogs were current, and this core has no
  encryption, page service or file writer.

Result: 778 of 778 applicable corpus files pass in memory mode (22521 records), up from 746
right after the rebase (the 23 fixture files failed on the version check, and 5 branch decisions
were missing). Benchmark figures in `impl/haskell-native/BENCHMARKS.md` are historical (2026-11-18)
and were not re-run. New findings are 51 to 53 in
[`FINDINGS.md`](../../impl/haskell-native/FINDINGS.md).

## Spec findings (the point of the experiment)

When the lazy core exposes behavior the spec does not pin (an unreferenced expression that would
trap, which of two trapping operands reports, when a cost charge happens), the finding is logged
in [`impl/haskell-native/FINDINGS.md`](../../impl/haskell-native/FINDINGS.md) for the maintainer to
decide. **Until decided, the Haskell core matches the current behavior of the supported cores**,
so the corpus stays green. Any spec change that would alter the Rust, Go or TS cores needs the
maintainer's approval and lands as an ordinary spec change, never through this core.

## Evaluation strategy

- **Laziness is kept on purpose in the SQL expression evaluator**, which is where findings come
  from. Where the corpus or spec requires eager effects (errors, cost charges), the evaluator
  forces them explicitly, and each forced site names the spec rule or the finding it answers.
- Storage, pages and the cost meter are written strictly (`StrictData`, strict folds).
- **Memory accounting may be a rough estimate** in this core, and peak in-process memory is not
  held to a tight bound: it is an experiment. Cost values stay exact. The logical query-memory
  schedule is followed where it is cheap to follow; records that pin an exact
  `max_query_memory_bytes` threshold the estimate misses are listed as accepted exclusions in
  `impl/haskell-native/EXCLUSIONS.md`, not chased. GHC heap figures never determine a logical
  result.

## Implementation rules

- Parser, resolver, planner, executor, storage, type behavior and evaluator are handwritten
  Haskell (CLAUDE.md §5, §14). Mechanical catalogs may be generated from shared `spec/` data by
  opt-in Ruby tooling.
- No `unsafePerformIO`, `unsafeCoerce`, `unsafeInterleaveIO` or project FFI. The GHC runtime's
  own C (and GMP behind `Integer`) is the runtime, not an engine component.
- **Decimal** may use GHC's `Integer` for limb arithmetic, but only underneath the decimal rules
  the spec defines (scale, rounding, limits); `Integer` never decides a result by itself.
- Host strings are UTF-8 `ByteString`s; SQL text semantics use the shared UTF-8,
  Unicode-scalar, collation and timezone contracts.

## Dependencies

Approved 2026-11-17 (CLAUDE.md §14), recorded in [dependencies.md](dependencies.md):

- **GHC boot packages** shipped with the pinned compiler: `base`, `bytestring`, `containers`,
  `array`, `directory`, `filepath`, `unix` (file locks), `stm`, `deepseq`, `mtl` (and
  `transformers`, which `mtl` re-exports).
- **`crypton` (exact pin), clause 3 (cryptography)**: SHA-2, MD5, AES-GCM, HKDF, Argon2id. Its C
  and assembly kernels are accepted knowingly, as RustCrypto's intrinsics were. Its transitive
  Hackage dependencies are pinned by the committed `cabal.project.freeze`.

## Toolchain

Pinned in [`impl/haskell-native/toolchains.json`](../../impl/haskell-native/toolchains.json):
GHC 9.10.3 (deb12 bindist) and cabal-install 3.16.1.0, checksum-verified and installed by
`mise run haskell-native:setup` into the checkout's ignored `.dev/haskell-native/`.

## Benchmarks

Correctness gates only, plus **one quick comparison run** at the end (a handful of workloads
against Go and Rust) to answer "how fast is it", not a measurement matrix. Haskell speed mostly
reflects how strict the code is, so a deep matrix would teach little.
