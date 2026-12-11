# Codegen — design

> The reasoning behind the codegen "middle path". The generator
> ([../../scripts/gen_catalog.rb](../../scripts/gen_catalog.rb)) and the canonical data it
> reads ([../functions/catalog.toml](../functions/catalog.toml)) are authoritative; this
> doc is the *why*. When a decision here changes, change it alongside the generator and
> update [CLAUDE.md](../../CLAUDE.md) if it revises a load-bearing commitment.

CLAUDE.md §5 names **codegen the "middle path"** for large, purely mechanical surfaces —
"generate per-language stubs from the shared definition," sitting between runtime-loaded
data (portable but indirect) and hand-writing N times (drift-prone). This doc records the
decision to build it, where its boundary lies, and how it stays honest.

## 1. The decision: codegen data, hand-write logic

Spec data reaches the cores three possible ways:

1. **Runtime-loaded** — a core parses the TOML at runtime. Rejected: no shipped core may
   depend on TOML (CLAUDE.md §5), and Go/TS are pure, dependency-free (§2).
2. **Hand-mirrored + cross-checked** — each core hand-writes the table and a test asserts
   it matches the TOML. This is how scalar types and error codes work today
   ([../types/scalars.toml](../types/scalars.toml), [../errors/registry.toml](../errors/registry.toml)
   vs. `spec_constants.{rs,go,ts}`). Correct, but the per-language boilerplate grows N-fold
   with every entry.
3. **Codegen** — a build-time generator emits the per-language source. This is the middle
   path, and the right tool once a surface is large and purely mechanical.

The **function/operator catalog** is the first surface to take the codegen path: it is the
one CLAUDE.md §5 singles out ("the function catalog especially"), and it is about to grow
(arithmetic, logical connectives, `IS [NOT] DISTINCT FROM`, named functions), so the
mechanical cost is real. **Error codes have since taken the same path** (the `SqlState` enum +
its code mapping are generated from [../errors/registry.toml](../errors/registry.toml) —
[../../scripts/gen_errors.rb](../../scripts/gen_errors.rb), §5 below). Scalar types stay
hand-mirrored for now; extending the generator to them is the remaining next step (§5).

## 2. The boundary: what is generated, what is not

This is the load-bearing line, set by CLAUDE.md §5: **do NOT codegen the parser, planner,
executor, storage layer, or expression evaluator** — those are irreducibly per-language and
are where the real N-times cost (and the interesting divergence) lives.

So codegen emits **data only** — a per-language **operator descriptor table** (each
operator's `name`, `symbol`, `kind`, `arity`, `arg_families`, `arg_resolution`, `result`,
`null`, `errors`), mirroring [../functions/catalog.toml](../functions/catalog.toml):

| Generated (data) | Hand-written (logic) — consumes the data |
|---|---|
| `impl/rust/src/operators.rs` `register_catalog_rows` | `reserved_tier.rs` (the registry's reserved tier), `value.rs` `eq3/lt3/gt3`, `executor.rs` dispatch + `or3` |
| `impl/go/operators.go` `registerCatalogRows` | `reserved_tier.go` (the registry's reserved tier), `value.go`, `executor.go` |
| `impl/ts/src/operators.ts` `registerCatalogRows` | `reserved_tier.ts` (the registry's reserved tier), `value.ts`, `executor.ts` |
| | the `CompareOp` enum, lexer, parser symbol mapping |

The generated table describes the operators; the hand-written evaluator decides *how* to
evaluate them. A generated descriptor never contains executable comparison logic.

In every core the catalog is a set of **registrations**, not a table the resolver reads
([builtin-registration.md](builtin-registration.md) §7 step 6a). The generated file holds the
rows as static data plus `registerCatalogRows` (Rust `register_catalog_rows`), which registers each row into the reserved
component's tier of the registry. `registerBuiltins` runs it once per process, and every
environment registers that one tier. The resolver, the name questions (a name's kind, aggregate
and window detection) and the operator facts read the tier through a registry, indexed by name and
symbol. No other code reads the generated arrays, and a unit test in each core enforces it.

The same files also carry the planner's trap classification ([functions.md](functions.md) §15):
each descriptor's `traps` / `preserves_equality` fields, and a `NON_TRAPPING_CASTS` table
(`nonTrappingCasts` in Go) generated from the `traps = false` rows of
[../types/casts.toml](../types/casts.toml). The hand-written safe-conjunct gate
([planner.md](planner.md) §3.5) reads them; the generator rejects a classified cast row that
carries an `on_overflow` trap or omits `preserves_equality`.

## 3. The mechanism

- **Generator:** [../../scripts/gen_catalog.rb](../../scripts/gen_catalog.rb) (Ruby +
  `toml-rb`, build-time only — no shipped core runs Ruby or parses TOML). Boring, explicit
  string assembly, one builder per language emitting that language's idiom (Rust
  `&'static` slices, Go gofmt-aligned structs, TS the erasable interface + typed const so
  Node type-stripping runs it unchanged). Output is deterministic (catalog order, stable
  formatting).
- **Checked-in output.** The generated files are committed and carry an
  `@generated … DO NOT EDIT` header (Go uses the canonical `// Code generated … DO NOT EDIT.`
  form). They are checked in — not generated during build — because none of the cores has a
  build step (Go and TS run from source; Rust has no `build.rs`). Regenerate with
  `mise run codegen`.
- **Drift gate.** `mise run verify` runs `gen_catalog.rb --check`, which regenerates in memory
  and byte-compares against the checked-in files, failing if any is stale. This is the
  guarantee that the committed source always equals the catalog.
- **Per-core cross-check.** Each core's `spec_constants` test compiles the generated table
  in and asserts it matches `catalog.toml` field-for-field. This makes the generated file a
  genuinely compiled-and-verified artifact in each language (a generated file that fails to
  compile, or drifts, fails that core's test), the same value system as the type/error
  cross-checks.

## 4. Why now, and who consumes it

Built now to establish the toolchain *before* the catalog grows — retrofitting a generator
across many hand-written entries is the cost we are avoiding. Honest about today's
consumers: the descriptor table is read by the cross-check tests, and the metadata
(`result`, `null`, `arg_families`, `arg_resolution`) is load-bearing for the **general
expression evaluator / type-checker** and the **runtime function/aggregate registry** — both
landed — which consume exactly this (operator result types and NULL behavior) as input. The
eval *logic* they dispatch to stays hand-written (§2).

## 5. Forward

- **Error codes — done** ([../../scripts/gen_errors.rb](../../scripts/gen_errors.rb)). The
  `SqlState` enum, its `code()` mapping, and an iterable `ERRORS` descriptor table are generated
  per core from [../errors/registry.toml](../errors/registry.toml) (each variant carries its
  registry `template` as a one-line doc); the hand-written `EngineError` scaffolding (message
  assembly, Display/Error rendering, the raise sites) consumes it. The same drift gate + per-core
  cross-check (§3) apply, and the generated `sqlstate.{rs,go,ts}` sit beside the hand-written
  `error.rs`/`errors.go`/`errors.ts` (which re-export `SqlState`, so consumers' import paths are
  unchanged). The boundary (§2) holds: the enum is data; nothing that *interprets* an error is
  generated.
- **Datetime unit names — done** ([../../scripts/gen_datetime_units.rb](../../scripts/gen_datetime_units.rb)).
  PostgreSQL's `deltatktbl` / `datetktbl` keyword tables, copied into
  [../types/datetime_units.toml](../types/datetime_units.toml), are generated per core as
  `datetime_units_gen.{rs,go,ts}` (`DELTA_TOKENS` / `DATE_TOKENS`). The generator also checks the
  tables' invariants (strict byte order for the binary search, tokens at most `TOKMAXLEN` bytes,
  known units). The lookup that reads them — case-fold, truncate, search — and what `EXTRACT` /
  `date_part` / `date_trunc` do with the result stay hand-written ([timezones.md](timezones.md) §9.6).
- **PostgreSQL's quoted keywords — done** ([../../scripts/gen_keywords.rb](../../scripts/gen_keywords.rb)).
  The non-unreserved keywords of PostgreSQL 18's `kwlist.h`, copied into
  [../grammar/pg_keywords.toml](../grammar/pg_keywords.toml), are generated per core as
  `pg_keywords_gen.{rs,go,ts}` (`QUOTED_KEYWORDS`). The generator checks strict byte order and the
  category names. `quote_ident` and `format`'s `%I` consult the table by hand
  ([string-functions.md](string-functions.md) §3); jed's parser does not.
- **Formatting templates — done** ([../../scripts/gen_formatting.rb](../../scripts/gen_formatting.rb)).
  PostgreSQL's `DCH_keywords` / `DCH_suff` / `NUM_keywords` and the fixed word lists `to_char` and
  `to_timestamp` read, copied into [../types/formatting.toml](../types/formatting.toml), are generated
  per core as `formatting_gen.{rs,go,ts}` (the keyword arrays, their first-byte index, the action ids,
  the suffix bits). The generator checks that keywords sharing a first byte are contiguous, which the
  sequential search relies on. The template parser and the processors stay hand-written
  ([formatting.md](formatting.md) §2).
- **Layout classes — done** ([../../scripts/gen_layout.rb](../../scripts/gen_layout.rb)). The class
  set of [../types/layout_classes.toml](../types/layout_classes.toml) and the `class` / `equality` /
  `order` / `key` fields of [../types/scalars.toml](../types/scalars.toml) are generated per core as
  `layout_gen.{rs,go,ts}` (`LAYOUT_CLASSES`, `SCALAR_LAYOUTS`). The generator checks every type names
  a known class, a `bytes(n)` parameter in 1..255, and that a class whose key is its body has equal
  key and body widths. Each core maps its hand-written scalar enum onto the rows by canonical id and
  answers every layout question from the class ([layout-classes.md](layout-classes.md) §3); the
  questions themselves stay hand-written. The Go rows also carry each type's `aliases`, from which
  a built-in with no scalar member resolves its other spellings (`time without time zone`;
  [builtin-registration.md §7](builtin-registration.md) step 6c item 5; Go only until the other
  cores retire their members).
- **Engine kernels — done** ([../../scripts/gen_kernels.rb](../../scripts/gen_kernels.rb)). The
  public kernel catalog [../functions/kernels.toml](../functions/kernels.toml)
  ([extensibility.md](extensibility.md) §4.2.5) is generated per core as `kernels_gen.{rs,go,ts}`
  (`ENGINE_KERNEL_ROWS` / `engineKernelRows`): each kernel's name, contract slots (layout classes,
  plus the built-in types derived for each class from `scalars.toml`'s ranges, or the listed types,
  or a polymorphic pseudo-type) and facts, with the cost units resolved from the schedule.
  `spec/functions/verify.rb` cross-checks each kernel against the built-in catalog row it names, and
  that every operator row and every scalar function row no resolver hook types is implemented by
  exactly one kernel per argument-type tuple, every aggregate row by exactly one aggregate kernel per
  argument-type tuple, and every window row by exactly one window kernel per
  call form (check 28: an operator row's tuples are every pair of its families' member types —
  PostgreSQL's per-pair operators, builtin-registration.md §8 item 14 — a polymorphic row's its
  families, an aggregate row's `numeric` pseudo-family its integer, decimal and float members, a
  window row's forms its `args` shape's), and every set-returning row no `FROM` hook types by
  exactly one set kernel (`set_returning = true`) per argument-type tuple; each
  generated kernel row carries its `builtin` entries, its `host` offer, for a window kernel its
  `window` and `frame_sensitive` flags and for an aggregate kernel its `aggregate` flag and
  ordered-set fields (`direct_args`, `hypothetical`, `variadic`), from which a core attaches a catalog row's kernels
  and checks a registration naming one (`NewEngineKernelAggregate`, whose contract check reads the
  same slots: a polymorphic slot is met only by its own pseudo-type). Binding a kernel name to the node that runs it stays hand-written per
  core, with a test that the two name sets agree. The files also carry the reserved component's
  function registrations naming the row kernels, generated from the kernels' `builtin` entries and
  `catalog.toml`'s results ([builtin-registration.md §7](builtin-registration.md) step 6c item 3):
  Go's `registerReservedFunctions`, the `RegisterFunction` calls themselves, and Rust's and
  TypeScript's `RESERVED_FUNCTION_ROWS`, the rows each core's reserved tier registers through its
  public registration's validation — and its operator registrations (Go's `reservedOperatorRows`,
  Rust's and TypeScript's `RESERVED_OPERATOR_ROWS`): one per type tuple of every operator row with a symbol, naming its kernel, which
  the reserved tier registers through `RegisterFunction` and `RegisterOperator` — and its
  aggregate registrations (Go's `registerReservedAggregates`, Rust's and TypeScript's
  `RESERVED_AGGREGATE_ROWS`): one
  `NewEngineKernelAggregate` per argument type tuple of every catalog aggregate row a plain
  aggregate kernel implements (a row named by exact types at those types, a family row at each
  member type, a polymorphic family once at the kernel's pseudo-type, the statistics aggregates'
  `numeric` pseudo-family as `(f64, f64)`), registered through `RegisterAggregate`. A function row
  named by its families registers a polymorphic family as its pseudo-type (`lower(anyrange)`), and a
  `promoted` result over exact types is the tuple's higher-ranked member. While a step lands Go
  first, an entry's transitional `cores` field (kernels.toml's hooks, kernels and their `builtin`
  entries, catalog.toml's rows) makes each core's
  generated files its own view — `gen_kernels.rb` and `gen_catalog.rb` emit only the entries of the
  file's core, and verify.rb runs checks 27 and 28 over each core's view. A row with parameter names
  (`arg_names`) registers declaring them (`WithParamNames`), so named notation reaches it, and a
  VARIADIC row (`variadic = true`) its VARIADIC last parameter (`WithVariadic`), so a spread or the
  keyword's array reaches it, and a row with `arg_defaults` its defaults (`WithDefaults(reservedDefault(type, literal))`,
  each literal read by its parameter's type); a `"text[]"` family in a function row's `arg_families` is a fixed
  container slot ([builtin-registration.md §7](builtin-registration.md) step 6c item 4). The same files carry
  the set-returning registrations (Go's `registerReservedSetFunctions`, Rust's and TypeScript's
  `RESERVED_SET_FUNCTION_ROWS`): one per `[[set_returning]]`
  row no `FROM` hook types and set kernel naming it, a `TABLE(...)` kernel's `columns` its OUT
  parameters, with the row's names, defaults and volatility (step 6c item 4). The same files carry the
  **type codecs** (`[[codec]]`, `ENGINE_CODEC_ROWS` / `engineCodecRows`;
  [builtin-registration.md §3.6](builtin-registration.md) item 1): each codec's name, its type, that
  type's class and `bytes(n)` width (derived from `scalars.toml`), its typmod packing, session input
  and host flag; verify.rb check 26 holds one codec per type, and binding a codec to its input and
  output is hand-written per core. They also carry the provisional **resolver hooks**
  (`[[resolver_hook]]`, `resolverHookRows`; [builtin-registration.md §7](builtin-registration.md)
  step 6b): each hook's name, call position (an expression or `FROM`), the reserved component's
  function names registered with it and whether it serves the range constructors. verify.rb check
  27 holds that every name the generic catalog path cannot resolve has one; the reserved tier
  registers the names from the rows, and binding a hook name to the resolver it runs is hand-written
  per core, checked at start-up.
- **Scalar types — remaining.** Extend the generator to the scalar set, replacing its hand-mirror
  (§1 option 2). Harder than errors: `scalars.toml` is ragged (integer-only / decimal-only /
  text-only fields) and `ScalarType`'s variant identity is threaded through the codec/comparator,
  so codegen emits the *attribute table* while the enum + per-variant logic stay hand-written and
  consume it by `id`. When that lands too, the impl READMEs' claim that this data arrives "via
  build-time codegen" is literally true for every table.
- As the catalog gains `arithmetic` / `logical` / `function` kinds and fields (`cost`,
  `precedence` — see [functions.md](functions.md) §6), the generator emits them with no
  schema change here: it copies whatever fields the catalog defines.
