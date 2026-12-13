# Native Haskell core experiment

Authorized 2026-11-17. `impl/haskell-native` is an independent, handwritten Haskell engine. It
exists to **find gaps in the specification**, not to reach a new host language: every other core
evaluates eagerly, so wherever the spec quietly assumes "this expression gets evaluated", seven
cores agree by accident. A lazy core makes those assumptions visible. The idea was proposed
2026-11-14 alongside OCaml, Erlang/Elixir and Lean; Haskell was picked because non-strict
evaluation is the one property no current core has.

## Baseline and lifecycle

- **Original target:** the supported-core specification at `b0b51810c`, format v55 — full implemented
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

### Partial refresh to d2ba131fb, 2026-12-12

The target is `d2ba131fb81233097f52e990f197be703a02fb75`, format v91 with
1,061 SQL files. The experiment intentionally remains an in-memory engine with
a read-only fixture loader. It does not install stored host functions or
implement the persisted-signature checks for concrete host argument and
result types introduced at this revision.

The planner now costs alternatives to fixed-order index probes, caps hash
matches when a complete primary key proves uniqueness and protects
NULL-extended rows from unsafe expression and partial-index scans. It can
push predicates into eligible LATERAL bodies and single-use query CTEs in
writes. Reference counting covers recursive dependencies, nested scopes,
window definitions, JSON_TABLE inputs and RETURNING expressions. The refresh
also covers constant comparisons and differences of instants, text predicate
safety and mixed-width floating-point key sets.

The join executor materializes independent inputs before starting the join
steps. The ANALYZE cost at a step includes work already done for later
inputs, counted once in the parent. The filter sorter now uses the resolved
subquery's correlation status, correcting [finding 60](../../impl/haskell-native/FINDINGS.md).
Array subqueries and array aggregates share the [shape and lower-bound
checks](aggregates.md#23-general-purpose-aggregates). Row-valued comparison and IN subqueries
report `42883` for an incomparable pair.

`mise run haskell-native:codegen --check` passed. In memory,
`mise run haskell-native:conformance --match` passed all 475 records in the
18 SQL files changed since `75c6c26fe`. A wider selection also passed all
2,754 records in 122 files. The selections overlap. The wider run covered
CTEs, joins, parameters and subqueries, plus targeted EXPLAIN, expression,
array aggregate and join memory suites. These checks cover the implemented
subset only.

### Partial refresh to 75c6c26fe, 2026-12-12

The previous refresh targeted `75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8`
(format v91, 1,055 SQL files). Haskell remains an opt-in experiment. The engine runs in memory
and can read shared fixtures. It still lacks a durable v91 writer.

The fixture reader validates the new catalog groups for functions, operators,
aggregates and casts, type references, binding roles and operator class metadata.
Reading a definition does not install its implementation. The page checks cover
shared roots and the GiST paths visited by a statement. Planning matches expression
keys structurally, checks their result type and handles NULL probe values.
The resident GiST tree retains its shape after the first fill. Later inserts
and removals copy changed paths and charge visited nodes, descents, active
frames and visited identities. Native bounds and host classes with canonical
union can rule out branches during removal. Root collapse charges each
promoted node. The fixture loader still reconstructs the resident search tree
from entries, so an image's incremental history may give different scan costs.

The generated catalogs now consume the shared argument coercion rows. The resolver
uses the cast facts for assignments and handles more mixed numeric widths. Character
input checks length at the point of conversion, including inside arrays and composites.
Other changes cover operator tokens, host integer bounds and time I/O, statistics,
metering and parameter inference in VALUES, quantified arrays and EXPLAIN of writes.

The last three commits on the target branch added or modified 22 SQL files.
Haskell now accepts size annotations and SQL-standard array declarations,
checks star arguments and window arity, and validates stored JSON path syntax,
UTF-8 and nesting depth in both inline and external values. Malformed stored
paths raise XX001. The experiment also recognizes commuted range containment
in GiST probes and reconciles numeric and floating-point quantified operands.

At `75c6c26fe`, `mise run haskell-native:conformance --match` ran all 22 files
changed since `f4763153c`. The new option accepts a glob relative to
`spec/conformance/suites`. Five files passed completely, with 535/649 records
passing overall. The five were `aggregates/ordered_set`, `expr/decimal_cost`,
`expr/star_argument`, `json/jsonpath_column` and `types/array_bounds`. Remaining
failures include scalar FROM, array subqueries, record comparisons, domain
metadata and enforcement, host aggregates and ordered DISTINCT ON plans.
All 813 records in a separate 39-file selection passed. This covered
`window/`, `params/`, `aggregates/ordered_set`, `resource/gist_edit_jed` and
`query/host_inet_gist_edit`.

The following earlier checks at `f4763153c` used `--suite` for directories
and `--file` for individual files. The rows overlap.

| Selection | Records passed | Details |
| --- | ---: | --- |
| `storage/` | 371/371 | All 52 files |
| `dml/` | 1,952/1,952 | All 45 files |
| `query/` | 3,911/4,093 | 144 of 160 files, with most remaining failures in host extensions |
| `params/` | 444/444 | All 14 files |
| `cte/` | 336/336 | All 15 files |
| `setops/` | 318/318 | All 9 files |
| `resource/gist_edit_jed` | 21/21 | Cost and memory limits, rollback and root collapse |
| `query/host_inet_gist_edit` | 8/8 | IPv4 and IPv6 bounds |
| `dml/cost_plan_mutation` | 30/30 | Includes removal through overlapping covers |
| `params/explain_dml_params` | 18/18 | Includes WITH and assignment context |
| `types/character_input` | 35/35 | Length and error precedence |
| `query/statistics_time` | 5/5 | Time statistics |
| `query/gist_expression_jed` | 47/57 | Missing host operator class support for `band64` |
| `ddl/view_overloads_jed` | 9/52 | SQL-defined aggregates, functions and operators remain incomplete |

`mise run haskell-native:codegen --check` passed. The earlier `--all` run at
`690fcb62e` passed 920 of 1,031 applicable files (11 inapplicable), or 28,527
of 30,464 records. That run predates the last fixes and 13 new suites. There
are also outstanding host extension, query plan, cost and memory differences.
No full v91 parity or new benchmark result is claimed.

### Host types and layout classes, 2026-12-09 (third pass)

Built from host-types.md, layout-classes.md and extensibility.md, one slice per commit, with no
regressions. Added:

- **The host registry.** A `KHost` type kind, registered functions, casts, operators, GiST
  opclasses and aggregates. The `inet` and `layouts` test extensions (`# load-extension:`).
- **Values.** Lane values per layout class, with the class checks at input, at a kernel's result
  and at a cast's result (22003 / 22000).
- **Storage.** Fixed-width host classes take their built-in twin's storage paths: elided key
  columns, slot widths, offset regions, bool bitmaps, packed arrays and index key widths. A
  custom key (`icase`) is the key image, comparison, `IS DISTINCT FROM` and GIN terms. A
  non-comparable type (`opaque`) answers wherever json does.
- **Casts.** I/O casts, registered casts (also between two built-in types, element-wise over
  arrays, with the target typmod step), and stores through assignment casts.
- **Resolution.**
  - Unification by select_common_type over implicit casts. CASE and COALESCE show the unifying
    call in EXPLAIN.
  - Comparisons and `op ANY` reconciled along the one registered implicit direction.
  - A host argument fills a built-in function's slot through its implicit cast (FINDINGS 65).
  - Host function and operator matching on the shared arg-coercion rows.
- **GiST.** Host opclasses (`inet_ops`), and the scalar `=` opclass over fixed-width classes.
- **Aggregates.** PostgreSQL's strict-transition folding, `FILTER`, `DISTINCT`, in-aggregate
  `ORDER BY` and window use.
- **Type modifiers.** `typmod_in`/`typmod_out`/`typmod_apply` at every use (columns, composite
  fields, array elements, domain bases), applied at stores (explicit false, also defaults, generated
  and virtual columns) and casts (explicit true, skipped at the operand's own typmod), one
  `operator_eval` a call. Set operations keep a typmod their inputs agree on.
- **Class rules.** A use with a typmod stores, keys and indexes in its rule's class while the value
  keeps the registered class's form and charges. Index probes and foreign-key lookups by a value the
  use's class cannot hold match nothing on equality and move a range bound.
- **Statistics and plans.** Histogram interpolation by layout class. The partial-index prover
  reads class-ordered host constants.
- **Built-in fixes found on the way.**
  - Nested text `lower`/`upper` resolved their argument twice per level, so time grew
    exponentially with depth.
  - A `UNIQUE` over json was accepted.
  - `uuid`/`bytea` → number answered 42804, not 0A000 (FINDINGS 66).

- **A built-in fix outside host types.** An integer literal in `COALESCE` is a no-context `i64`
  (grammar.md §51, types.md §6), so a virtual column over one carries its coercion node
  (`expr/generated_column_virtual_cost.test`, FINDINGS 55 resolved).
- **The touched set after folding.** An `OR` whose left operand folds to TRUE, and an `IN` list's
  elements after a prefix that folds to TRUE, no longer count their columns as touched
  (planner.md §3.7; `query/in_list_flat_explain.test`).

**Not yet done:** one LATERAL key-set cost (FINDINGS 60, left for the spec decision),
`subquery/fold_bodies.test`, failing before this pass.

New findings: 62–66.

Result at branch tip: 903 of 904 applicable corpus files pass in memory mode (913 files, 9 inapplicable; 27,336 of 27,337 records), up from 884 at the second pass.

### Refresh toward `6788ec9b6`, 2026-12-08 (second pass)

The branch was rebased onto `6788ec9b6` and continued from the spec, in the order of how many
failing files each item unlocked. No file that passed at the first pass regressed. Added:

- **Arrays.** Flat `ARRAY[…]` elements unify by COALESCE's rule: `f32` elements widen through a
  charged cast, and stacked arrays charge their growth. An untyped `ARRAY[…]` right operand of a
  container operator re-resolves with the other side's array type.
- **ON CONFLICT.** Expression elements in the target. Every inferable unique index is an arbiter
  (PK first, then by name), and the first conflicting arbiter decides. `WHERE index_predicate`
  works through views.
- **Recursive CTEs.**
  - Set-operation recursive terms, and self-references inside derived tables and nested `WITH`.
  - PostgreSQL's context walk for recursive well-formedness.
  - The SEARCH/CYCLE top-level-reference rule.
  - Recursive `UNION` dedup releases each duplicate as soon as it is met.
- **Parameters.** Parameter typing follows the spec's SELECT clause order (FINDINGS 57, resolved).
- **Folding and proofs.**
  - Safe-conjunct value proofs: integer `/` and `%` by a plan-time literal, and compiled regex
    patterns.
  - Costed hash candidates take the full gate.
  - Inlined CTE bodies drop their type-probe setups.
  - An IN list folds as its left-deep OR chain, and EXPLAIN VERBOSE spells it that way.
- **GIN.**
  - Container-element queries: anonymous record keys, and `jsonb[]` queries over `array_ops`.
  - Combined multi-column gathers, and multi-arm `BitmapOr` across indexes.
  - Operands that read outer columns (correlated subqueries) or sibling expressions
    (index-nested-loop).
- **GiST.**
  - Partial and multi-column indexes serving reads, with the 32-column limit. Exclusion backing
    indexes serve reads too.
  - Scalar `=` over `f32`, `f64` and `interval`.
- **Index keys.** A range, array, composite, enum or `bpchar` key element after the equality prefix
  (self-delimiting key bodies).
- **Casts.** A text → text cast with no varchar length is the identity, in a ROW field too
  (FINDINGS 61).

**Not yet done** (each a failing corpus file):
- Host types and layout classes: `inet`/`cidr`, the `types/host_*` and `query/host_inet_*` files,
  and `query/layout_class_widening.test`.
- The layout-class memory pins: `resource/query_memory_*` and `resource/storage_memory_catalog_*`.
- One LATERAL key-set cost (FINDINGS 60, `subquery/fold_bodies.test`).
- One outer-join virtual-column cost (`expr/generated_column_virtual_cost.test`).

New findings: 59–61.

Result at branch tip: 884 of 904 applicable corpus files pass in memory mode (913 files, 9 inapplicable; 26,248 of 27,337 records), up from 855 at the first pass.

### Refresh toward `c7d5df45b`, 2026-12-08 (partial)

Explicitly requested, breadth-first and best-effort. Master had moved from `637bd3e7a` (format v56)
to `c7d5df45b` (format v75): nineteen format versions and the layout-classes work. The branch
`claude/haskell-native-sync-086836` starts at `c7d5df45b`; the Haskell core was brought forward from
the spec docs and corpus, not by porting another core. No file that passed at `637bd3e7a` regressed.
Added or brought up to date:

- **Formats.** Images up to v75 open: the type directory, bool bits, 16-byte decimal slots, time
  columns (type code 24); a forged fixed slot faults on touch.
- **Types.** Enums (`CREATE TYPE AS ENUM`, `ADD VALUE` sort keys, casts, `enum_first`/`enum_last`/
  `enum_range`, text parameters bound through `enum_in`); domains (`CREATE`/`ALTER`/`DROP DOMAIN`,
  check plans at assignment sites and casts, defaults, type-expression dependencies); array element
  typmods (on assignment, CTAS, `jed_columns`); `bpchar`/`char(n)` (pad/cut casts, compare, keys and
  collation with trailing spaces stripped, text interplay, padded `LIKE`); signed decimal scales
  with PostgreSQL's typmod messages; `time` (parse/render, `time(p)`, arithmetic, casts,
  `extract`/`date_part`, `make_time`, `LOCALTIME`/`LOCALTIMESTAMP`/`CURRENT_TIMESTAMP(p)`, `timetz`
  `0A000`); built-in arrays unify by element type (`42846`); jsonpath columns through CTAS,
  materialized views and parameters.
- **Schema objects.** VIRTUAL generated columns (`SET EXPRESSION`, `ALTER TYPE`, whole-row and
  `excluded.*` references, the NULL-extension guard, the domain/enum/user-type checks); materialized
  views (`CREATE`/`REFRESH [CONCURRENTLY]`/`DROP`/`ALTER … RENAME`, the unpopulated gate, write
  refusals, `jed_matviews`, EXPLAIN, privileges); `EXCLUDE` on temporary tables; `DROP INDEX temp.`/
  `main.` domains; identity sequences refused first by `DROP SEQUENCE`; `ALTER COLUMN TYPE` wrapping
  an unconverted default in a cast.
- **Planner and cost.** Plan-time folding of non-trapping calls, `LIKE`, datetime subtrees and
  `CASE`/`COALESCE` arms (planner.md §3.7) and conjunct order on the folded tree (§3.0); PK point
  descents charging `index_fetch` and the `LIMIT` order statistic; backward secondary-index walks;
  `DISTINCT ON` streaming and pushdown; the partial-index prover's negation, refutation, boolean,
  integer/decimal and bound-parameter rules (indexes.md §9.1); quantified comparisons weighing their
  known elements; the IN-list expansion gate in place of the 1000-element cap (cost.md §7f);
  `NOT IN (SELECT)` estimates; recursive CTE lists in dependency order; GIN element terms for
  `bpchar`, enum, keyable composite and `jsonb` array elements (gin.md §4.6) and GIN `<@`/`= '{}'`
  through the empty item.
- **Resolution.** Polymorphic NULL and parameter arguments for array and range functions
  (functions.md §9.1), parameters an earlier occurrence typed, bare string literals at common-type
  sites, the transaction-stable clock, set-operation and recursive literal adoption.

**Not yet done** (each a failing corpus file): ON CONFLICT expression elements and several
arbiters (`dml/insert_on_conflict_inference.test`); set-operation recursive terms and recursive
references in derived tables (`cte/recursive_setop.test`); the GIN and GiST follow-ons (bitmap OR,
multi-column and correlated GIN, the term statistics and record-operand gathers of container
elements, partial and multi-column GiST,
GiST over float/interval scalars); host types and layout classes (`inet`/`cidr`, the `types/host_*`
files, `query/layout_class_widening.test`); the clause resolution order for parameters (FINDINGS 57);
derived-body folding and safe-conjunct proofs (`subquery/fold_bodies*`, `joins/safe_conjunct_proofs*`);
several memory-accounting pins (`resource/query_memory_*`, `resource/storage_memory_catalog_*`,
`aggregates/blocking_spill.test`). New findings 55–58.

Result at branch tip: 855 of 904 applicable corpus files pass in memory mode (913 files, 9 inapplicable; 25,994 of 27,291 records). At the `637bd3e7a` sync point the count was 779 of 779; the corpus has grown by 134 files since.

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
