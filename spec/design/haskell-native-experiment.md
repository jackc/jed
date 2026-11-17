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
