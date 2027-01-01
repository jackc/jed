# Pure Ruby core experiment

The pure Ruby engine in `impl/ruby-native` is an explicitly requested experiment,
separate from the Rust binding in `impl/ruby`. It is not a fourth member of the
Rust/Go/TypeScript differential set. It must be selected explicitly for testing,
conformance, benchmarking, and CI; default tasks must not acquire a dependency on it.

The experiment investigates Ruby integration and execution performance, including
the interpreter and available Ruby JITs. The engine itself must remain pure Ruby:
no FFI, native engine extension, embedded interpreter for another core, or SQL subprocess.
Ruby's built-in arbitrary-precision integers are permitted for exact arithmetic.
The maintainer explicitly approved Ruby's OpenSSL binding for vetted cryptographic
digest primitives, stdlib Zlib for byte-identical CRC32 checksums, and a well-supported
native checksum gem if profiling justifies it (prefer the standard library). For
encryption at rest it also approved OpenSSL's AES-256, AES-256-GCM and HKDF, and the
`argon2-kdf` gem (a Fiddle binding to libargon2) for Argon2id passphrase credentials,
loaded only when a passphrase is used. These
utility exceptions do not authorize a native engine component; parser, planner,
remaining evaluation, and storage algorithms stay handwritten Ruby. Other new
third-party dependencies still require explicit confirmation.

Completion requires the current supported surface, shared corpus verification,
file-format and host-boundary verification, a recorded working baseline, followed
by a measured optimization pass and comparison with the supported cores. Missing
features and unavailable runtime configurations must be reported explicitly;
partial SQL coverage is not evidence of a complete port.

Once persisted, the experiment is frozen at its recorded source revision. Future
feature work does not update it, its frozen catalog data, or its benchmark results
unless the maintainer explicitly requests that work. Promotion to a supported core
requires a separate decision. An experiment need not pass a later expanded corpus;
its report must identify the revision it tested and retain failures and omissions.
The maintainer-requested [parity update](../../impl/ruby-native/PARITY_UPDATE.md)
brought the surface level with source revision `56f49192` (from `d980b536`),
including MERGE, DISTINCT ON, SIMILAR TO, per-row key metering, format v50, the
integrity check and encryption at rest; it lists the remaining omissions and does not
change the frozen status or refresh benchmark results.
The explicitly requested [November refresh](../../impl/ruby-native/PARITY_UPDATE_2026-11-12.md)
tracks `b1a6affc`: format v52, whole-row references, current correctness fixes and
database serialization. It preserves the same experimental status and historical
benchmark evidence.

The explicitly requested [November 13 refresh](../../impl/ruby-native/PARITY_UPDATE_2026-11-13.md)
tracks `32feb48fd`: format v53, deferred interiors, narrow manifests and page stamps,
incremental reclamation and sibling-leaf redistribution. It preserves experimental
status and the historical benchmark evidence.

The explicitly requested [December 1 refresh](../../impl/ruby-native/PARITY_UPDATE_2026-12-01.md)
tracks `637bd3e7a`: format v56 (the catalog tree, with v54 leaf exception regions and
v55 generated-column flags), stored generated columns, plan-time constant folding,
typed literals with a modifier, `generate_series(numeric, …)`, GROUP BY expression
terms, the `index_fetch` cost unit, within-bucket histogram interpolation, the
aggregate `BETWEEN` subject, uncorrelated subqueries folded once in every clause and the
encryption review fixes. Folded literals the runtime-compilation emitter
does not embed keep the interpreted path. It preserves experimental status and the
historical benchmark evidence.

The explicitly requested [December 8 refresh](../../impl/ruby-native/PARITY_UPDATE_2026-12-08.md)
tracks `6788ec9b6`: format v75 (the per-file type directory and type references, v72
bool bit regions, v57–v67 enums, domains, array typmods, `char(n)`, wide decimals,
virtual generated columns, materialized views, the GIN/GiST follow-ons, `time` and
host types), the layout-classes host-type framework with the `inet` and `layouts`
extensions, storable `jsonpath`, and the planner, expression, DDL/DML and host-API
follow-ons (page-service protocol v2 and change notifications). The full live corpus
passes in memory, disk and encrypted modes under both host APIs, with the runner's
default 1 GiB worker cap. It preserves experimental status and the historical
benchmark evidence.

The [December 12 refresh](../../impl/ruby-native/PARITY_UPDATE_2026-12-12.md)
targets `d2ba131fb` and format v91. It includes SQL definitions for scalar,
set-returning and window functions, operators, aggregates and casts. Binding of
stored expressions and host type identities follows [extensibility.md §8](extensibility.md).
The refresh also adds host operator classes for [GiST](gist.md) and [GIN](gin.md)
and incremental GiST edits with savepoint and memory accounting. GiST reads
children on demand and supports nearest-neighbor traversal. The planner compares
fixed join alternatives under [the shared cost rules](estimator.md#10-join-search-and-its-deterministic-bound).
[Time-zone dependencies](index-dependencies.md) are checked when an index is
used, and the [integrity checker](integrity-check.md) covers all 171 format
fixtures plus the 76 shared integrity reports.
Both Ruby host APIs passed every eligible file in memory, plain reopen and
encrypted reopen modes. The encrypted cost and EXPLAIN transcripts matched
Go. The report records the source revisions, focused reruns, all 81 host
test files and the three-core process matrix. The experiment remains frozen
and the previous measurements are historical.

The [December 31 refresh](../../impl/ruby-native/PARITY_UPDATE_2026-12-31.md)
targets `3387b062d` and format v95, on Ruby 4.1.0. It brings the cost schedule and the
meter, formats v92 to v95, tree edits while a statement runs, in-memory reclamation,
online backup, shared durable commits, the newer SQL and the error positions up to date.
One planner now chooses every plan and every statement runs its plan. Column programs
([ruby-runtime-compilation.md](ruby-runtime-compilation.md#column-programs)) run most of them.
The refresh also fixes serious defects, among them one that lost large text values when a file was
compacted. The report lists them, the differences that remain and what was checked.
The [optimization report](../../impl/ruby-native/OPTIMIZATION_REPORT_2026-12-31.md)
has the measurements, the rejected attempts and the work that is left. The
experiment stays frozen and opt-in.

The cleaned integration history retains the implementation, opt-in tooling and
readable reports. Generated evidence and run-specific drivers remain on the
[original experiment branch](../../bench/ruby-native/ARCHIVE.md); both Ruby result
directories are ignored in the cleaned checkout. The [final benchmark summary](../../impl/ruby-native/FINAL_BENCHMARKS.md)
records the last measured source. Rebasing this frozen experiment onto newer
master does not promote it or extend its coverage to later features.

The implementation and validation report are under `impl/ruby-native`. Results
must distinguish interpreter, YJIT, and ZJIT, record actual runtime availability,
warmup, dataset size, checksums, and command lines, and preserve baseline measurements
before optimizations. JIT settings belong to the benchmark launcher, never the library.

The separately requested runtime compilation experiment is described in
[`ruby-runtime-compilation.md`](ruby-runtime-compilation.md). It permits a bounded,
handwritten emitter for resolved expressions, eligible single-table row loops,
typed ORDER BY comparators, primitive aggregate input/reduction loops,
materialized WHERE and grouping-key loops, and programs over typed columns;
it does not permit evaluating SQL text as Ruby or introducing a native engine dependency.
The scalar emitter's C-text comparison extension preserves collation metadata
and string-work charges; in that emitter linguistic collation and general string functions keep
their ordinary execution. Column programs compile the common text functions. The [literal LIKE extension](../../impl/ruby-native/LIKE_FOLLOWUP.md)
admits bounded exact, prefix, suffix and contains predicates under static C labels;
the [broader literal extension](../../impl/ruby-native/LITERAL_LIKE_FOLLOWUP.md)
adds fixed-position `_` with optional final `%`, and interior `%` without `_`.
Other complex patterns retain the handwritten matcher with unchanged values,
errors and costs.
The [method-sharing follow-up](../../impl/ruby-native/METHOD_SHARING_FOLLOWUP.md)
shares identical generated methods through a bounded process cache while keeping
each kernel's constants and execution ownership independent.
The [join planning follow-up](../../impl/ruby-native/JOIN_PLAN_FOLLOWUP.md)
retains bounded resolved roots and column metadata for eligible two-table joins.
Access selection remains specific to each execution and binding; mutable
execution state belongs to the cursor/SELECT invocation.
The [multiway follow-up](../../impl/ruby-native/MULTIWAY_PLAN_FOLLOWUP.md) extends
that reuse to bounded three-through-eight-table INNER/CROSS joins, stores each
AST and ordered column scope once within the same key budget, and reuses structural
setup across alternatives within one plan search. The subsequent
[physical-plan follow-up](../../impl/ruby-native/PHYSICAL_PLAN_FOLLOWUP.md) retains
one bounded winner when selection reads no parameter values. Full value reads
prevent retention; every NULL binding and transaction-local snapshot selects
afresh. Contextual parameter checks replay before reuse. Rewritten inputs,
ordered table-descriptor identities and session/type context guard reuse;
descriptor publication conservatively invalidates unrelated-table changes too.
This experiment does not yet implement relation-specific revision signatures or
the supported cores' eight-entry memo of sensitive custom plans. Plan-owned
containers are immutable; execution bounds, rows, memory ownership and profiling
remain outside the retained plan.
The [query setup follow-up](../../impl/ruby-native/QUERY_WALK_FOLLOWUP.md)
keeps syntax walks fresh while avoiding scalar recursion and unnecessary CTE
scope copies. It adds bounded, immutable aliased base-table source metadata to
the existing join entries, under the same descriptor/context invalidation.
No successful opaque-definition or authorization check is retained.
The [expression traversal follow-up](../../impl/ruby-native/EXPRESSION_WALK_FOLLOWUP.md)
uses fresh accumulators and direct index-key field comparisons to reduce
temporary arrays while preserving node identity, equality rules and order.
It introduces no additional retained state.
The [outer-join follow-up](../../impl/ruby-native/OUTER_JOIN_FOLLOWUP.md) extends
bounded resolution and source-metadata reuse to eligible three-through-eight
input INNER/CROSS/LEFT chains. Every multiway LEFT execution selects its physical
plan afresh, including routed syntax that changes after an INNER
winner was retained. Outer-join boundaries and execution-local planning state
remain in the ordinary planner. The older table-column map also gains an
eight-entry cap and owned alias strings; it shares the existing source-metadata
unit/byte allowance rather than adding a separate retention budget.
The [work-estimation follow-up](../../impl/ruby-native/WORK_ESTIMATION_FOLLOWUP.md)
records a rejected scalar-estimation candidate: fewer dispatches and allocations
did not establish a useful JIT throughput gain. Its measured source and evidence
remain reproducible in Git; the original estimator remains the chosen baseline.
The [JOIN-predicate follow-up](../../impl/ruby-native/JOIN_PREDICATE_FOLLOWUP.md)
uses bounded scalar kernels at the existing ON and join-window evaluation
sites, with source-and-pool reuse and complete-predicate fallback.
The [JOIN-admission follow-up](../../impl/ruby-native/JOIN_ADMISSION_FOLLOWUP.md)
reduces emission and ON-program setup for cheap predicates over known small
inputs while retaining compilation for larger and unknown inputs.
The [scalar-function JOIN follow-up](../../impl/ruby-native/JOIN_FUNCTIONS_FOLLOWUP.md)
extends bounded resolution reuse to reviewed ordinary scalar built-ins, with
current environment/type guards and unchanged runtime evaluation.
It covers 26 integer/text functions listed in that report, while same-name
host registrations and call modifiers conservatively decline. Newly resolved
call-bearing roots receive a bounded plain-scalar validation before retention;
warm hits keep the existing lookup path. A rejected current root also prevents
physical-plan publication for that execution. Existing cache limits and
parameter-sensitive planning remain in force.
The [indexed-JOIN bounds follow-up](../../impl/ruby-native/JOIN_BOUNDS_FOLLOWUP.md)
reuses comparison descriptors within an execution of an ordinary primary or
secondary indexed JOIN. Private plan/access copies attempt bounded admission
at the second probe; retained physical plans hold no execution state.
Current bound evaluation, normalization, encoding, costs and errors stay in
the original scan loops. Known zero/singleton inputs skip setup, unusual
metadata keeps the ordinary path, and descriptors are bounded by 32 keys,
192 expression nodes and 4,096 units. This adds no SQL or host API behavior.
The [N-way candidate investigation](../../impl/ruby-native/NWAY_FRONTIER_FOLLOWUP.md)
records a rejected early-dominance optimization. It avoids some candidate
allocations while preserving complete frontiers, but does not establish a
consistent interpreter/YJIT/ZJIT throughput benefit. Its measured source and
evidence remain reproducible in Git; the preceding planner remains the baseline.
The [prepared JOIN key follow-up](../../impl/ruby-native/JOIN_KEY_FOLLOWUP.md)
shares complete immutable column descriptions across retained ordered scopes.
Hot structural lookups remain unchanged. Publication stages complete owned
keys and new descriptions before changing the entry; each scope reference
and each new description/pool entry is charged against the existing key
allowance. The 4,096-unit/64-KiB key limits, 128-root ceiling and 64-statement
limit remain unchanged. Contextual checks, mutation/context invalidation and
parameter-sensitive physical planning keep their existing rules.

The planner behind EXPLAIN is now one component, `QueryPlanner`, that follows
[planner.md](planner.md) and [estimator.md](estimator.md). It resolves a statement
once and returns its selected plan as immutable data: accesses, join steps, order,
aggregation, subqueries and mutation targets, each with its estimate. EXPLAIN
renders that plan. A host session can capture it, along with the
[physical paths](api.md#native-execution-paths) a read took, and prepare a SELECT
with a [plan request](plan-replay.md). Every read, write and EXPLAIN ANALYZE runs the
selected plan. A session keeps the plans of its last 64 statements, at most eight
for each, under the custom-plan rule of [estimator.md §6.1](estimator.md). What a
plan depends on is kept as answers, not as parameter values (`QueryPlanner#remembered`): whether two bounds
or the whole WHERE contradict each other, that a bound on the primary key is never dearer than reading the
whole table when those are the only paths, how many rows an access or a condition leaves, how long an array is,
and how many points and ranges a set of keys comes to. A statement run with other parameters asks these
questions again, which costs a fraction of planning. One plan therefore serves every key range of a statement,
every `IN` list or `= ANY` array with as many different keys, or every value of the same estimate where
statistics weigh. A statement's own LIMIT and OFFSET parameters are not planned for each page either:
where costs weigh them, the choice between the priced paths is made again for a new page, and the plan
serves it if that comes out the same (`plan_pages.rb`). A plan is
dropped when the tables it read change, or the definition of any table. A cursor whose kept plan
has run before starts it directly. Where that plan finds one row, by the whole primary key or a whole
unique index and joined only with others found so, the cursor needs no Fiber. A query without parameters is planned
when its cursor opens, which also names its columns; one that does not plan leaves its error to the first
pull, as before. The first run of a plan evaluates its
expressions, and later runs use the methods compiled for them. The older executors,
their estimators and the retained join planning described above are removed, so the
follow-up reports about them are history. Two host cursors resolve a statement on
their own: a point read by integer key, where no other access can win, and a SELECT
without FROM.

A write costs the paths it edits, not the size of its table. A statement stages its
edits in immutable B+trees through one `TreeWriter` for each tree. The writer owns the
leaves it has replaced, so a later record of the statement enters such a leaf in place.
A leaf read from its page is edited as one array of slots for each column
(`ColumnarRecords`), and is encoded from those arrays; `LeafMeasure` keeps the exact
size of a leaf up to date through its edits. The commit gives the page cache the decoded form
of each page it wrote, with those arrays and the measure, so the next write does not parse it. A resident table holds its
rows in runs of bounded length (`EntryList`), and a write replaces the runs it touches;
its commit assigns pages and catalog entries but encodes no page. The definition a
commit exports for a table, and what the codec derives from it, last until DDL changes the table. A
prepared UPDATE or DELETE keeps its resolved expressions for as long, when they read nothing
but the row and the parameters, and chooses its access path on each run. A VALUES list
compiles one literal of each kind.

An INSERT keeps what it resolves from its table's definition for as long as the definition
lasts: the target columns, checks, generated columns and unique keys, and, when a VALUES
list holds nothing but literals and parameters, its slots (`WriteParts`). Both caches are bounded.
After a statement only the tables that it wrote have their row runs and statistics
derived again, and a commit exports and compares only the tables whose version changed
and reads no tree of the others. The catalog edits follow from that comparison, and the
catalog tree stays resident between commits. The storage key that the unique probe computes for a new row is the key it is stored under.
A result row copies only the cells of columns whose values a caller could change.

What a handle keeps has bounds. A database keeps the current version of each table, and a reader an older one for
as long as it is open: a session holds the version it last read until it runs again or closes, so a session that is
done must be closed. An engine keeps the bindings, metadata and plans of its last 64 statements, and only as many
long ones (over 16 KiB of SQL) as come to 64 KiB of text, or one, since a syntax tree takes some twenty times its
text. Kept plans go when a table they read changes or is dropped. The page cache of a file holds `cache_bytes` of
pages, and beside it decoded leaves and their typed columns that come to `cache_bytes` as well; a decoded leaf
of numbers and short text takes about three times its page, with typed columns five times. A leaf that a commit wrote
also has its records there, which count twice their values.

In-memory domains list the pages each commit orphans and reuse them from the next
commit ([incremental-reclaim.md §10](incremental-reclaim.md)). Files report a
[durable floor](validated-cow.md): a session of `commit_durability: :local` commits as
a relaxed one, releases the writer gate, and waits for a barrier that the commits
beside it share, on Ruby threads as Rust and Go do on theirs. The Ruby owner flushes
its batch before it answers any page client's `begin_write`, so it never has a client
that plans against a pending set, and a waiter flush never waits for one (§4.2 rule 2).
The timeout of `wait_durable` therefore bounds the wait for the writers queue and for a
commit or barrier that has the file. The deterministic simulation has no Ruby actor;
the process corpus is what checks these across Ruby and Go.

The historical [`PIPELINE_FOLLOWUP.md`](../../impl/ruby-native/PIPELINE_FOLLOWUP.md)
records a multi-page LIMIT cost defect and 71 lazy-audit failures already present
at source revision `0912e9e2eff424eac777954c0e22040cc2075003`. The explicitly
requested [`CORRECTNESS_FOLLOWUP.md`](../../impl/ruby-native/CORRECTNESS_FOLLOWUP.md)
fixes the ordered scan page block, correlated output/lifetime accounting,
resolution/metadata, and stack-depth defects without changing shared contracts.
The later [cursor conformance correction](../../impl/ruby-native/CURSOR_CONFORMANCE_FIX.md)
corrects the earlier interpretation of the remaining memory failures: shared
conformance uses external cursor drains, not engine-owned result collectors.
The Ruby adapter now does the same for every query record, and mixed API routing
is rejected. Buffered WITH results and gathered column lanes preserve their
canonical ownership and admission checkpoints; `Rows#rows` retains its separate
engine-owned collector contract. Original failure evidence remains unchanged.
