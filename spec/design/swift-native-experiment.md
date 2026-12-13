# Native Swift core experiment

Approved 2026-11-05. The explicitly authorized 2026-12-12 refresh targets
`d2ba131fb81233097f52e990f197be703a02fb75` (format v91). Its snapshot contains
1,061 SQL files, 171 database fixtures, 33 saved simulation regressions, 22 generated
profiles and 35 process scenarios. [Verification](../../impl/swift-native/VERIFICATION.md)
distinguishes the target inventory from the results so far. Historical
[benchmarks](../../impl/swift-native/BENCHMARKS.md) retain their original actors.

Swift runs the complete pinned SQL corpus, including the eight concurrency
schedules. The v91 catalog stores SQL function, operator, aggregate and cast
definitions. Each statement binds them against the catalog of its actual read
or write snapshot. A stored expression records its callable's origin, declared
signature and ordered roles. Resolution verifies the underlying host type as
well as the component and semantic version before folding. A spelling-only
type reference can resolve against the opening host environment. See
[host types](host-types.md), [extensibility](extensibility.md) and the
[file format](../fileformat/format.md).

The host API binds scalar, set, aggregate and window kernels using generated
[signature facts](../functions/kernels.toml). This includes polymorphic and
variadic arguments, direct and moving aggregate inputs, session context and
metered output. Host layouts include float32, float64, interval, decimal and
jsonb. The catalog preserves generated-column, domain, CHECK, view and index
dependencies through schema changes and reloads. GIN supports host term
extraction and REINDEX. GiST uses path edits with copy-on-write pages, named
operator classes, expression keys, nearest-neighbor order and bound rechecks.
Rebuilding and rekeying preserve GiST shape.

The SQL changes cover array subqueries, row and record comparisons, domain
checks on JSON and function results, input typing and stored jsonpath validation.
The planner accounts for fixed-order joins, nullable-side predicate pushdown,
DISTINCT ON, lateral references and subquery folding. Mixed-width comparisons,
statistics and memory charges follow [estimator.md](estimator.md),
[cost.md](cost.md) and [memory.md](memory.md).

### Earlier refreshes

The 2026-12-08 refresh implements format v57–v75 (enum types, domains, array typmods,
`bpchar`, wide decimal slots, virtual generated columns, materialized views, the GIN and GiST
follow-ons, `time`, the host-type directory, the GIN category byte, Boolean bits and storable
`jsonpath`) and the layout-classes host-type framework: built-in scalars as preloaded host
types, `inet`/`cidr` with GiST `inet_ops`, the layouts example extension, `# load-extension:`,
layout-class widening, host/built-in array unification and flat `ARRAY[…]` elements unified by
COALESCE's rule. SQL additions include ON CONFLICT expression elements and several arbiters,
recursive-CTE set-operation terms, DISTINCT ON pushdown, the flat IN-list node, the backward
index walk, PK `index_fetch` pricing, initplans on first use, constant folding of every clause,
transaction-stable clocks and common-type literal adaptation. The host surface adds change
notifications and page-service protocol v2, and the simulator adds `revoke`, `verify_live`
and the commit-event oracle. Error fields follow error-fields.md. The large-value rules of
large-values.md §15.2 (upsert, table rewrite and root-leaf chain keeping) are ported; the
upsert and rewrite still read a kept chain eagerly where Go defers it (no observable: page
numbers, bytes and cost agree). The earlier 2026-12-01 refresh (`637bd3e7a`, v56, 782 SQL
files) is recorded in VERIFICATION.md. Swift remains opt-in and experimental.

The language-neutral specification and shared corpus define behavior. Existing cores
provide implementation patterns, never authority over the spec. Ruby's frozen surface
is not a scope limit.

## Lifecycle and delivery

`impl/swift-native` is an independent handwritten Swift engine and SwiftPM library.
It cannot call another engine, run SQL subprocesses, or transpile engine logic.
Tests, conformance, code generation and benchmarks require explicit `swift-native:*`
mise tasks. No normal task depends on Swift, and this experiment adds no website
documentation, generated website references or live panels. Local examples and reports
live with the package. This snapshot is frozen: future supported-core features do not
update it automatically. Further work requires explicit authorization; production
delivery and promotion require separate decisions.

Development and verification target Linux x86-64. Swift 6.4.2 is installed through
Swiftly in the current checkout environment. Keep host OS code isolated for eventual
Apple packaging, but macOS/iOS are **unverified** until their own builds and tests run.
The absence of Apple hardware is not a Linux completion blocker.

## Scope and acceptance

The [scope matrix](swift-native-scope.md) inventories actual specs, catalogs, grammar,
capabilities and fixtures. The [host/tool matrix](swift-native-host-matrix.md) inventories
embedding APIs, cursor and accounting boundaries, test adapters, process tests,
simulation and interchange. Together they are the completion checklist. Future TODO
features remain unsupported. Missing implementation is a failure, never a silent skip
or a changed expected answer. The current file contract is v91, including encryption
and relaxed durability. Earlier milestones retain their original scope.

Completion requires all applicable shared suites and byte fixtures, bidirectional
plain/encrypted interchange, host/resource/failure/recovery/cancellation tests,
Linux multi-process locking and page service, applicable deterministic simulation,
PostgreSQL oracle verification and healthy default tasks without Swift. Conformance
adapters drain real cursors externally and check drain-time errors and final costs;
they must not swap in engine-owned result collection or evade accounting checkpoints.
Independent review covers durability, crypto, accounting and adapters, followed by
integrated tests. Review alone does not establish conformance.

The original `3db8fc2d2653475abc5e9d43049254ccd1e92387` snapshot's completed release
baseline and optimization comparison each cover all 143 workloads, four cores and
three rounds, with matched checksums and row counts. Those results remain historical
evidence. The structural follow-up's completed measurements cover separate
22-workload peer, 8-workload Swift before/after and 3-workload Ruby diagnostic
subsets, each with three rounds per actor; they do not constitute a new full-suite result.
[BENCHMARKS.md](../../impl/swift-native/BENCHMARKS.md) retains source and actor identities,
dataset/durability settings, toolchain/hardware, warmup, exact commands, raw-result
locations and the comparison's limits. Its workload-specific findings are not a
universal parity claim or a production delivery decision. Postoptimization checks
and their actor mapping are recorded separately in VERIFICATION.md; earlier actors
are not silently credited with testing later edits.

## Implementation boundaries

Keep flat Swift source files grouped by responsibility in the `Jed` module. Shared
foundations precede dependent work: structured SQLSTATE errors, scalar/type descriptors,
lossless values, exact decimal arithmetic, byte readers/writers and resource accounts.
An indirect open type represents scalar, nominal composite, structural array/range
and query-only inline record types. Typmods and collation descriptors accompany types.
SQL NULL is separate from Boolean false. Text/name equality and ordering use UTF-8
bytes; Swift's canonical-equivalence `String` equality and grapheme `Character` APIs
must not determine SQL semantics. Character-counting kernels use Unicode scalars.

Exact arithmetic is handwritten; Foundation Decimal is not the SQL numeric type.
Canonical large mechanical catalogs may be generated by opt-in Ruby tooling from
shared spec data. Parser, resolver, planner, executor, recursive type behavior and
storage algorithms are never generated. Host clock/entropy, file devices, locks,
transport and spill remain explicit seams. In-memory and durable storage share the
pager and packed-page path; an eager whole-database substitute is not acceptable.

The [crypto audit](swift-native-crypto.md) records selected APIs, pins and native-code
boundaries. Approved libraries are Apple's swift-crypto (including CryptoExtras) and
pinned reference Argon2 with necessary cryptographic backends. Native code is confined
to those utilities and sanctioned OS host calls. No new primitives or unrelated
dependencies are permitted without approval.

### Swift host conversions

The additive ergonomic surface follows api.md §11 through Swift protocols,
without reflection or a second executor. `SQLValueConvertible` converts native
parameters to the existing exact `SQLValue`; `SQLValueDecodable` reads typed row
values. `Optional` is the nullable native target; a nonoptional NULL read is
`22004`, a family mismatch `42804`, and integer narrowing overflow `22003`.
Integer widths, Boolean, Float/Double bit patterns, UTF-8 String/SQLText, bytes,
exact SQLDecimal, UUID, interval and open SQL values have explicit conversions.
Native lists bind as one-dimensional arrays; `[UInt8]` is bytea. Raw SQLValue
retains every temporal and recursive representation without host reinterpretation.

`Row` owns a returned row and exposes exact-name/index access; missing columns
are `42703`. `Rows.nextRow()` remains streaming. Database and Session accept
native `arguments:` alongside the existing typed `parameters:` methods, including
prepared execution. `queryRow` reads one row and closes its cursor;
`queryRows`/`queryMap` collect through the engine's existing Q1-accounted collector.
Argument-conversion errors poison an open transaction; host row-decoding errors
do not masquerade as SQL execution failures. Database scoped view/update helpers
mint one session and use its existing transaction state machine. These APIs are
thread-affine where their underlying Session, Rows or PreparedStatement is.

## Progress and ownership

The durable [progress record](../../impl/swift-native/PROGRESS.md) preserves the
implementation history, commands/results, failed attempts and later corrections.
[VERIFICATION.md](../../impl/swift-native/VERIFICATION.md) and
[BENCHMARKS.md](../../impl/swift-native/BENCHMARKS.md) are the final acceptance and
measurement records for this freeze. Commits on `codex/swift-native-experiment`
remain local-only unless explicitly pushed. No master merge or package publication
is part of this task. Existing unrelated `tasks/memory` files are preserved.
