# Conformance suite — design

> The reasoning behind the conformance corpus and its harness contract. The **corpus
> is the contract** between implementations (CLAUDE.md §7, §10): a feature is "make
> these entries pass." This doc defines (1) the file format, (2) the structured-error
> matching extension, (3) the three-axis taxonomy (suites / capabilities / profiles),
> (4) the determinism rules, and (5) the corpus-bootstrapping policy. The capability and
> profile *data* lives in [../conformance/manifest.toml](../conformance/manifest.toml),
> validated by `mise run verify`; this doc is the *why*.

The corpus is the spine of the project (CLAUDE.md §7). Because there is no reference
implementation (CLAUDE.md §2), the only thing that says two cores agree is that they
produce identical results on the same shared, declarative tests. Everything here is in
service of that: one format, deterministic expected output, machine-legible failures.

`mise run conformance:spill [bytes] [filter]` runs the same sequential corpus on file-backed
handles in all three cores with a forced `work_mem` threshold (default 256 bytes).
It is part of `mise run test` and `mise run ci`. Each record retains the ordinary disk-mode
reopen and receives the threshold again, so small SQL fixtures exercise scratch while
checking their existing rows, types, errors, and exact costs. The harness-only
`JED_CONFORMANCE_WORK_MEM` override also accepts zero for an unlimited comparison;
`JED_CONFORMANCE_FILTER` restricts file paths and rejects an empty selection. These
environment variables belong to the tooling, never to the built-in SQL engine.
The forced run complements internal spill/cleanup/retained-state assertions; a corpus
pass alone cannot prove that an implementation actually spilled.

The same task then walks the **temp-table files** (those that `CREATE TEMP`/`CREATE TEMPORARY`) in
memory mode with `JED_CONFORMANCE_TEMP_BUFFERS=1`: each memory database is given the OS temp
directory as its spill target and every session a 1-byte `temp_buffers`, so each temp domain spills
to a scratch file at its first commit and runs on a one-leaf page cache
([temp-tables.md](temp-tables.md) §6). Only those files run, because a spill target would also let
blocking operators spill where the corpus pins that an in-memory database cannot. Each harness
prints how many temp domains spilled and fails when none did, so the pass cannot be vacuous.

`mise run conformance:query_memory [bytes] [filter]` walks the corpus on all three cores in
both storage modes, and once more on disk with `work_mem` forced to 256 bytes, with the
query-memory account ([memory.md](memory.md)) active: every record without its own
`# max_query_memory_bytes:` directive runs under the harness-only
`JED_CONFORMANCE_QUERY_MEMORY` budget (default 2⁴⁰ bytes). Rows, types, errors, and costs
must be unchanged, and each runner fails a record during which the engine released more
query memory than it had reserved — an accounting-site bug no single threshold record
would reveal. Each runner also writes every record's **peak** balance to
`JED_CONFORMANCE_QUERY_MEMORY_PEAKS` as `file<TAB>record-ordinal<TAB>peak`, and the task
fails unless the three cores agree on every record in every pass. In memory mode the peak is
the record's minimal passing budget; on disk it is an upper bound, since spill-capable
structures also spill when a smaller budget rejects them (memory.md §6.6). It is part of
`mise run test` and `mise run ci`.

The Rust runner's `JED_CONFORMANCE_QUERY_MEMORY_PROBE` mode re-baselines pinned thresholds:
records expected to succeed run under the accounting budget instead of their own (so their
peak is recorded), while records expected to fail keep their pins and the file's state
evolves exactly as in a normal walk.

Two sibling formats cover concurrency that a one-handle SQL transcript cannot express:
`# format: concurrency` files model named in-process sessions, while
`process/*.process.toml` drives real Rust/Go/Node processes over one file. The latter is the
Layer 4 multi-process contract from [concurrency-testing.md](concurrency-testing.md) §10 and
[locking.md](locking.md) §9, an in-CI capability gate (`file.page_service`) rather than tests
mirrored separately in each core.

## 1. Format: sqllogictest-style

Plain-text, declarative, one **record** per directive, records separated by blank lines.
Invented by SQLite to run identical tests across independent engines — exactly our
problem (CLAUDE.md §7). We use the standard record types:

- `statement ok` + SQL — the statement must execute without error.
- `statement error <sqlstate>` + SQL — the statement must fail; see §2.
- `query <coltypes> <sortmode> [label]` + SQL + `----` + expected values — the query
  must succeed and produce exactly the listed values.

Conventions, fixed here so every implementation renders identically:

- **coltypes** — one letter per result column: `I` integer, `B` boolean, `T` text, `D`
  decimal, `R` real. The corpus uses `I`, `B`, `T`, `D`, and now **`R`** (`f64` — the
  first binary float, CLAUDE.md §4). Unlike the others, an `R` column is compared **by value at
  a tolerance, not by string**: both sides are parsed to f64 and considered equal iff bit-equal
  or within a small ULP/relative tolerance, with `NaN == NaN`, `±Inf` exact, and `-0 == +0`
  ([float.md](float.md) §9, [determinism.md](determinism.md) §6). This single rule absorbs the
  exempted transcendental last-ULP divergence and float `SUM`/`AVG` fold order, and lets an
  expected value be written in any layout (`f64` is the first type exempted from cross-core
  byte-identity for *computed values*; its *storage*, *ordering*, *kernel*, *exact-sum
  aggregates*, *text*, and *cost* stay exact).
  The letter is a **rendering** tag (how a value
  is printed), *not* a type assertion — asserting the precise resolved type (`i16` vs
  `i32`) is the separate **`# types:`** directive (below; the decimal `numeric(p,s)` typmod
  granularity stays deferred, §7). Types that render as a printable-ASCII string reuse the `T`
  tag accordingly: `bytea` (the `\x…` lowercase-hex form) and `uuid` (the canonical
  `8-4-4-4-12` lowercase form) are `T`-tag values.
- **values** — printed one per line, **row-major** (row 1's columns, then row 2's, …). A
  single integer renders as its shortest decimal form (no leading zeros, leading `-` for
  negatives). A **boolean renders as the literal `true` or `false`** (lowercase; never
  `t`/`f`, `0`/`1`, or host casing — a CLAUDE.md §8 determinism decision). **NULL renders as
  the literal `NULL`** (for every column type, boolean included — a NULL boolean is unknown,
  printed `NULL`, not `false`). A value renders through the **session render** of the session that
  ran the record ([timezones.md](timezones.md) §9.5), so a `timestamptz` — at any depth — prints
  in that record's `# timezone:` zone, as PostgreSQL prints it under `SET TIME ZONE`; a render
  failure fails the record with its code.
- **Session cost** — on each successful full drain, check that the session
  total equals its previous value plus the cursor cost, saturating at
  the signed 64-bit maximum. This holds even without a cost directive.
  Exclude EXPLAIN because [ANALYZE](explain.md) charges the executed
  statement separately from the cost of displaying the plan.
- **empty result** — the `----` separator followed by no value lines (the record ends at
  the next blank line).
- **sortmode** — `nosort` (compare in returned order), `rowsort` (compare as multisets — sort
  both sides first), or `valuesort`. **Row order is part of the contract only under `ORDER
  BY`** (CLAUDE.md §8/§10), so: a query **with** an order-determining `ORDER BY` uses `nosort`
  (the SQL fixes the order); a multi-row query **without** one uses **`rowsort`** (exact rows,
  order not asserted). Never pin row order with `nosort` on a query that lacks `ORDER BY` —
  that would test storage/iteration order the engine does not promise.
- **hashing** — large result sets may be replaced by `<N> values hashing to <md5>` with a
  `hash-threshold <N>` control record. Unused in tiers 1–3 (result sets are tiny); listed
  here so the format is complete.
- **conditionals** — `skipif <capability>` / `onlyif <capability>` immediately before a
  record gate it on a capability (§3).
- **`# requires:` header** — each file declares the capabilities it needs on one comment
  line: `# requires: ddl.create_table, dml.insert, types.i16`. This is the file-level
  gate (§3). It is a **comment**, so the stock runner ignores it (§1.1); our harness reads
  it. Exactly one per file; the checker enforces this.
- **`# names:` directive** — an optional `# names: id, total, ?column?` comment that binds
  to the **next `query` record** and asserts that query's output column names, in order, as
  rendered strings. It mirrors the `# cost: N` directive (CLAUDE.md §13): both are comments
  the stock runner ignores (§1.1), each is consumed independently by the next record, and a
  `query` may carry either, both, or neither. Output names are a determinism surface — the
  rule that fixes them (bare column → canonical name, `expr AS alias` → alias, `*` → column
  names, any other expression → `?column?`) lives in [grammar.md](grammar.md) §8. The
  directive must precede a `query`, never a `statement` (a statement has no result columns).
- **`# types:` directive** — an optional `# types: i16, i32, decimal` comment that binds
  to the **next `query` record** and asserts each output column's **precise resolved type**, in
  order, as its canonical name. This is deliberately the assertion the **coltypes** *rendering*
  tag is **not**: the tag says how a value *prints*, so the three integer widths `i16`/`i32`/
  `i64` all carry the `I` tag and are indistinguishable by value alone — `# types:` pins the
  width, so a cross-core divergence in the integer **promotion tower**, a `CAST` target, or a
  comparison's result type fails here even when the printed rows agree (the §8 promotion-matrix
  hotspot, made assertable). Like `# names:`/`# cost:` it is a comment the stock runner ignores
  (§1.1), consumed independently by the next record, and must precede a `query`, never a
  `statement`. The names are the canonical scalar-type ids (`i16`/`i32`/`i64`/`text`/
  `boolean`/`decimal`/`bytea`/`uuid`/`timestamp`/`timestamptz`, `unknown` for an untyped NULL
  column), from the type system ([types.md](types.md) §1, [compare.toml](../types/compare.toml)).
  The asserted type is the resolved **scalar** type — for `decimal` the unconstrained `decimal`,
  **not** the `numeric(p,s)` typmod (the resolved expression type does not carry the display
  typmod; §7 records that finer granularity as deferred). Coverage: `suites/types/result_types.test`.
- **`# fixture:` header** — an optional `# fixture: <spec-relative-path>` comment that makes the
  whole file run against a **pre-built on-disk database image** instead of the default fresh
  in-memory database. Each core loads the image (relative to `spec/`) once into
  a writable memory database via `Database::from_image`, `jed.Deserialize`
  or `Database.fromImage`. These records use the same resident operator state
  in every walk, so fixture loaders cannot change query-memory reservations.
  This exists for state that **SQL cannot construct**: the
  engine always pins the loaded collation version and always builds a correct index, so a
  version-**skewed** collation pin paired with a wrong-for-loaded index can only come from a
  hand-authored fixture (the byte-pinned goldens in [../fileformat/fixtures/](../fileformat/fixtures/),
  authored declaratively in [verify.rb](../fileformat/verify.rb)). The directive appears in the
  header (before any record); when present the harness loads jed's production `JUCD` bundle into the
  file's environment first, so a referenced collation resolves on open (a skewed pin resolves to a *different* loaded version —
  the point). Gated by the **`harness.fixture_open`** capability (§3), so a core whose harness has
  not yet implemented it skips the file cleanly rather than mis-parsing the directive as a comment
  and running against an empty DB. It is a stock-runner-ignored comment (§1.1) — but unlike the
  stock runner, which would just see an empty database, our harness substitutes the image. Coverage:
  the collation version-skew read-safety regression `suites/collation/skew.test` /
  `skew_full.test` ([collation.md](collation.md) §12/§14).

  The form `# fixture: <path> error <SQLSTATE>` instead asserts that **opening** the image fails
  with that SQLSTATE; any other outcome (a successful open, another code, a crash) fails the file,
  and the file runs no records. It pins corruption that is detected at open (the catalog and the
  interior spine are read there), the open-time half of the malformed-page regressions
  ([storage.md](storage.md) §6, `suites/storage/malformed_*.test`). Gated by
  **`harness.fixture_open_error`**.

  - **Why [verify.rb](../fileformat/verify.rb) is kept, not retired in favor of a core authoring
    the goldens.** This forging is the file-format reference's *distinctive, irreplaceable* value,
    and it is the reason `verify.rb` is **not** merely a redundant fourth byte-encoder. The two
    roles are separable: (a) re-encode/decode the byte-pinned goldens as an independent voice
    cross-checking the three cores — diminishing returns now that Rust + Go + TS already agree by
    construction (CLAUDE.md §8); and (b) **forge on-disk images the engine refuses to produce by
    invariant** — e.g. `collation_skew_corrupt.jed`, whose `unicode` pin is a bogus `9999.0.0` and
    whose index is deliberately keyed in the *wrong* collation. Role (b) cannot move into any core:
    "the engine always pins the loaded collation version and always builds a correct index" is a
    standing safety invariant, so making a core author that fixture would require **invariant-
    violating, test-only seams in the engine** (decouple an index's key collation from its column;
    let a recorded version diverge from the loaded bundle) — pollution of the core to serve a test.
    Verdict (evaluated 2026-06-27): full removal is **off the table** while the negative-path
    fixtures exist. A *partial* retirement (Rust authors the ~53 engine-producible fixtures; a
    small forge produces only the un-constructable ones) is possible but trades away the role-(a)
    cross-core assurance and still leaves a format-aware forge to maintain, so it is worth doing
    **only if** the per-format-bump update cost of the full reference becomes the binding pain.

- **`# load-collation:` / `# load-timezone:` — declared per file.** A database's loaded data is fixed
  by its immutable environment ([environment.md](environment.md)), so these directives cannot load
  mid-file. The harness scans each file for them (and for `# fixture:`) **before** creating the
  database and builds that file's environment with every bundle they name; at their own position a
  directive only asserts that the name is available. Each file therefore starts from exactly the
  data it declares — nothing loaded by an earlier file leaks into a later one.

- **`# load-extension: <name>` — declared per file.** Registers an example host extension
  ([host-types.md §11](host-types.md)) on the file's environment, found by the same pre-scan as
  `# load-collation:`; at its own position it does nothing. The names are `inet` (each core's
  inet/cidr extension), `layouts` (§11.1) and `tiers` (§11.2, two components for D1's order). A
  file that loads one requires `host.types`, so a core without host types skips it cleanly.
  Coverage: `suites/types/host_inet*.test`, `suites/query/host_inet_gist*.test`, the
  `suites/types/host_*_jed.test` files.

- **`# upgrade-collations:` action** — a file-level `# upgrade-collations:` comment that runs the
  **COLLATION UPGRADE migration** (`db.upgrade_collations()`) on the running database mid-file — the
  privileged host op that clears a version-skew by rebuilding the skewed collated keys against the
  loaded version and re-pinning the stamp ([collation.md §12](collation.md)). It is an *action* (it
  runs when read, binds to no record), not a pending assertion. Paired with
  `# fixture:` it lets a shared corpus test drive the full **skew → migrate → writable** arc on a
  pre-built skewed image: assert a write is `XX002` (still skewed), `# upgrade-collations:`, then
  assert the same write succeeds and a query is served correctly (and cheaply — pushdown) by the
  rebuilt index. Gated by the **`harness.upgrade_collations`** capability (§3) so an unimplementing
  core skips the file cleanly. Coverage: `suites/collation/collation_upgrade.test`.

### 1.1 Why stay format-compatible

CLAUDE.md §12 keeps `sqllogictest-rs` checked out as a reference runner for `impl/rust`'s
harness. We therefore keep `.test` files parseable by the stock runner: our **extensions
are additive** — either a comment the stock runner skips (the `# requires:` header), data
outside the `.test` files (the manifest), or syntax chosen to *also* parse as standard
sqllogictest (the error code, §2). Do not invent `.test` syntax that the stock runner
would reject.

### 1.2 Parameters

The corpus is predominantly **literal SQL** (`WHERE id = 1`). A record may instead bind
parameters through the host API ([api.md](api.md) §5, grammar.md §5) with the **`# params:`
directive**, so parameter typing, binding, and the plans that bound values select
([estimator.md](estimator.md) §6.1) are pinned once for every core rather than in mirrored
per-core tests.

- **Form.** `# params: <value>, <value>, …` binds to the **next record** (a `statement` or a
  `query`) and is reset after it, like `# seed:`. The values are `$1`, `$2`, … in order; an empty
  list (`# params:`) binds zero values. Without the directive a record binds zero values, so a
  record with a `$N` and no directive fails `42601` (the count mismatch) as it always has.
- **Values** are written in a small, host-neutral spelling, each mapping to one host value (the
  `Value` every core's `query(sql, params)` takes):

  | spelling | host value |
  |---|---|
  | `NULL` | the null value |
  | `true` / `false` | a boolean |
  | `-?[0-9]+` | an integer (i64; a token outside i64 is a harness error) |
  | `-?[0-9]+\.[0-9]+` | a decimal, its scale as written (`1.50` has scale 2) |
  | `'…'` (a doubled `''` is one quote) | a text value |
  | `ARRAY[v, …]` | a one-dimensional array of the listed values (`ARRAY[]` is empty) |
  | `ROW(v, …)` | a composite value of the listed fields |

  `ARRAY` and `ROW` nest, and commas inside a quoted value or a nested list do not separate values.
  A range has no host-value spelling; bind its text form (`'[1,5)'`). A host value carries no SQL type: binding
  coerces it to the parameter's inferred type (an integer into a decimal parameter, a text into a
  `uuid`/`timestamp`/`bytea` parameter by that type's input form, and so on — api.md §5), with the
  binding errors api.md §5 lists (`22003`, `42804`, `22P02`, `23502`, `42601`).
- **Execution.** The harness runs the record through the session's one-shot
  `query(sql, params)` seam, the same seam every other record uses with an empty parameter list,
  and drains it as usual; every other directive (`# cost:`, `# names:`, `# types:`, `# max_cost:`,
  …) applies unchanged. `EXPLAIN` given values shows the custom plan with each `$N` still rendered
  symbolically ([explain.md](explain.md)), so a bound `EXPLAIN` record pins the plan the values
  select.
- **Gate.** A file using `# params:` requires the **`harness.params`** capability (§3), so a core
  whose harness has not wired the directive skips the file instead of running every record with
  zero values. `mise run verify` checks each directive parses and that its file declares the
  capability.
- **Oracle.** The importer replays a bound record as `PREPARE __jed_params AS <sql>;` followed by
  `EXECUTE __jed_params(<values>)` — every value spelling above is also a PostgreSQL literal that
  `EXECUTE` accepts as an argument. PostgreSQL infers parameter types and coerces `EXECUTE`
  arguments by its own rules, which differ from jed's at the edges (`SELECT $1` is `text` in
  PostgreSQL and `42P18` in jed; `$1 = $2` defaults to `i64` in jed; PostgreSQL's `EXECUTE`
  assignment-coerces an integer into a `text` parameter where jed's binder raises `42804`). Those
  records carry an override like any other divergence (§5).

## 2. Structured-error matching

Errors are structured data, not free text (CLAUDE.md §5, §10), so matching is on the
**code**, never the prose:

- `statement error <sqlstate>` — the statement must raise an error whose SQLSTATE equals
  `<sqlstate>` (a code from [../errors/registry.toml](../errors/registry.toml), e.g.
  `22003` for integer overflow).
- The message *text* is informational and may change; it is never matched.
- **Compatibility:** every implementation renders an error with its SQLSTATE present in
  the message string, so `statement error 22003` also matches as a plain regex under the
  stock `sqllogictest-rs` runner. The structured match (our harness) and the regex match
  (stock runner) agree by construction.

## 3. The three-axis taxonomy: suites, capabilities, profiles

The honesty mechanism must tolerate implementations advancing at different speeds — Go
may run ahead while TS catches up — without the whole suite reading as broken
(CLAUDE.md §7). The earlier "numbered tiers" conflated three different things — how tests
are *organized*, what an impl *can do*, and what milestone it *targets* — so they are now
separated into three independent axes:

1. **Suites** — the [`suites/`](../conformance/suites/) directory tree. Purely
   *organizational*: tests are grouped by feature area (`query/`, `null/`, `types/`,
   `cast/`, `compare/`). A suite says nothing about gating; it just answers "what area is
   this test about." New areas are new subdirectories.

2. **Capabilities** — fine-grained features named with a dotted id (`types.i64`,
   `cast.explicit`, `null.three_valued`). This is the **gating** axis:
   - Each implementation **declares the set of capabilities it supports.**
   - Each `.test` file **declares the capabilities it requires** via its `# requires:`
     header (§1). Per-record `skipif`/`onlyif <capability>` gate individual records.
   - A test runs for an implementation **iff** the impl supports every capability the
     test requires. That is the whole gate — no test runs against an engine that hasn't
     declared it can handle it, so an incomplete engine reads as "fewer tests run," never
     as "suite broken."

3. **Profiles** — named, cumulative **bundles of capabilities** = conformance *levels* an
   implementation targets. `includes` inherits another profile's capabilities, so they
   stack. An implementation **meets** a profile iff its declared capability set is a
   superset of the profile's (transitive) capabilities. Profiles are how we ask "is this
   engine at `core` yet?" without enumerating capabilities by hand.

Capabilities and profiles are **data**, in
[../conformance/manifest.toml](../conformance/manifest.toml) (data over code, CLAUDE.md §5);
suites are the filesystem. All three are **test-time only** — the harness reads them; no
shipped engine does. `mise run verify` runs [../conformance/verify.rb](../conformance/verify.rb),
which checks the taxonomy is internally coherent: every required/profiled capability is
defined, profile `includes` form no cycles, every `.test` has exactly one `# requires:`
line, and no capability is defined but unused.

The foundational profiles (the manifest now defines **18** in total — see below):

| Profile | Adds | Maps to |
|---|---|---|
| `core` | CREATE TABLE (+PK) / INSERT / SELECT / `WHERE pk =` / `ORDER BY` / `IS [NOT] NULL` / 3-valued NULL / insert overflow trap, integers only. | The CLAUDE.md §11 step-5 "it's alive" milestone. |
| `casts` | `core` + explicit `CAST` narrowing (fits, and traps `22003` when it doesn't). | [../types/casts.toml](../types/casts.toml). |
| `comparison` | `core` + cross-type integer comparison via the promotion tower (`<`, `>`, `=`). | [../types/compare.toml](../types/compare.toml). |
| `expression` | `comparison` + the general expression substrate: integer arithmetic (`+ - * / %`, unary `-`, precedence, parens; traps `22003`/`22012`), the expression-only `boolean` type (`TRUE`/`FALSE`, comparisons-as-values), `AND`/`OR`/`NOT` Kleene connectives, and `IS [NOT] DISTINCT FROM` (NULL-safe equality). | [../functions/catalog.toml](../functions/catalog.toml), [../design/types.md](../design/types.md) §9. |

These build up cumulatively to the later profiles — `mutation`, `decimal`, `functions`,
`joins`/`outer_joins`, `constraints`, `aggregates`/`grouping`/`having`, `predicates`,
`timestamps`, `set_operations`, `transactions`, and `subqueries` (18 total). The
[manifest.toml](../conformance/manifest.toml) is the authoritative, complete list.

### 3.4 Storage modes: memory and disk

Orthogonal to the taxonomy above, each core runs the **whole corpus twice**, in two **storage
modes**, and every record's rows / error / cost must be **identical** in both. This exists because a
query's result can depend on *where its input rows live* — resident in the writer's staging area vs.
**faulted from disk** as compact leaf bytes through the demand-paged buffer pool. The on-disk
read path decodes only a query's **touched column set** on demand ([lazy-record.md](lazy-record.md),
[large-values.md](large-values.md) §14); a column the planner fails to mark touched is left
*unfetched* and folds as `NULL`. The in-memory pass cannot see that class of bug — staging rows are
always fully materialized — so a single-mode corpus silently passed a windowed aggregate that
returned `NULL` for every row when read from a committed file (only the wall-clock benchmark, which
opens a real file, caught it). Running both modes turns that whole class into a corpus failure.

> Since the B+tree reshape (bplus-reshape.md B3/B4) the memory-vs-disk divergence class this
> corpus was built to catch is largely gone **by construction** — an in-memory database reads
> through the same pager + Packed leaf path as a file. The two-mode run is **retained** as the
> guard for what still differs: the reopen (a cold skeleton load + faulting), eviction under a
> bounded pool, and the resolve-and-rewrite path over a durable file.

- **`memory`** (default) — a fresh in-memory `Database`; the historical behaviour.
- **`disk`** (harness arg `disk`) — a file-backed `Database` **reopened before every record**, so
  each committed read demand-pages (faults) its leaves from disk. Writes reopen too, exercising the
  resolve-and-rewrite path over a faulted leaf. The reopen re-mints the session, so only committed
  data (on the file) and the per-record directives (re-applied each record) carry across.

A file whose semantics **cannot survive a per-record reopen** opts out of the disk pass with a
file-level **`# skip: disk[ — reason]`** directive (honored only in disk mode; the memory pass
ignores it). This is sound: none of these exercise the on-disk faulted read path. They are:
session-local **temp tables**, an explicit **transaction** spanning records, a sticky
**`# lifetime_max_cost:`** budget, and a pre-built **`# fixture:`** image. Concurrency-format files
(§1) are likewise memory-only (the schedule driver is not a single reopenable handle).
Conversely, a file whose contract holds **only on a file-backed database** — budget-aware spilling,
which an in-memory database never does ([memory.md](memory.md) §6.6) — opts out of the memory pass
with **`# skip: memory[ — reason]`**. `mise run conformance` runs both modes on all three cores; `mise run
ci` gates on both.

A third mode, **`service`** (harness arg `service`, owner core in `JED_SERVICE_OWNER`), is the disk
mode with the owner moved to another core's process: the harness opens the file with the default
`locking = auto` while the owner holds it, so every record, writes included, runs on a
**page client** of that owner, so every query reads pages through the service and every write commits
a `CommitDelta` the owner validates and publishes ([../pageservice/README.md](../pageservice/README.md)
§7). Page reads are logical cost units, so rows, errors, plans, and costs must be unchanged across the
page service and across cores. `mise run conformance:service` (and `conformance:all`, so `mise run ci`) runs Rust→Go,
Go→TS, and TS→Rust as client→owner. It skips what the disk mode skips.

A fourth mode, **`async-codec`** (TS harness arg `async-codec`), is a TS-only guard for the
asynchronous storage runtime ([ts-runtime.md](ts-runtime.md) §11.5). It is the disk mode with each
reopen run through the async loader under an identity page codec that has **only asynchronous**
forms, and every record driven by `runAsync`. The codec changes no byte, but a synchronous encode or
decode fails explicitly, so a query, DDL, statistics, or commit path that still reads a page
synchronously becomes a corpus failure. Rows, errors, and costs must be unchanged. The harness
reports how many pages crossed the codec and fails when none did. `mise run conformance:ts:async-codec`
(and `conformance:all`, so `mise run ci`) runs it. It skips what the disk mode skips and nothing
more; ts-runtime.md §11.1 lists the paths that remain synchronous and why the mode never reaches them.

A fifth mode, **`encrypted`** (env `JED_CONFORMANCE_ENCRYPTED=1` with the disk mode), runs the
disk mode with every database file encrypted under a fixed host key ([encryption.md](encryption.md)
§7). Rows and errors must be as written. Cost-bearing output is not: an encrypted page holds 40 bytes
less and its pointers are wider, so page counts, fan-out and therefore costs and estimates move. Each
core instead writes every `# cost:` record's cost and every EXPLAIN's rows to a transcript
(`JED_CONFORMANCE_TRANSCRIPT`; one `file⇥kind⇥sql⇥actual` line each), and the three transcripts must be
byte-identical. A file whose rows or errors legitimately differ in the encrypted variant — a limit's
trip point that follows the live page count, a record near the cap — carries **`# skip: encrypted —
reason`**; those directives are the mode's ledger. `mise run conformance:encrypted` (and
`conformance:all`, so `mise run ci`) runs it. It skips what the disk mode skips.

## 4. Determinism rules

The agent loop and cross-impl sync both depend on bit-reproducibility (CLAUDE.md §10).
Every corpus entry MUST obey:

- **Ordered output.** A multi-row query either carries an order-determining `ORDER BY` (and
  uses `nosort`) **or** uses `rowsort` (exact multiset, order unasserted). No `nosort` entry
  may depend on storage or iteration order — row order is contractual only under `ORDER BY`
  (CLAUDE.md §8).
- **One canonical name, one code.** Types print under their canonical id; each error
  condition has exactly one SQLSTATE.
- **No *unledgered* nondeterminism.** Determinism is **default-deny** ([determinism.md](determinism.md)
  §1): no wall-clock, no random, no hashmap-order leakage — *unless* the behavior is an entry in
  the determinism-exception ledger ([../conformance/determinism_exceptions.toml](../conformance/determinism_exceptions.toml))
  with a stated blast radius and test mechanism. The ledger defines the full set
  of exceptions. Everything outside those narrow scopes stays deterministic
  and cross-core byte-identical.
- **Plan identity is exact, not ledgered.** A fixed resolved query and visible estimator inputs
  must produce the same physical plan, `est_rows`/`est_cost`, and actual `# cost:` in every core.
  [estimator.md](estimator.md) specifies exact arithmetic, candidate ties, and bounded search;
  estimator vectors and EXPLAIN rows become the direct differential surface as their slices land.
  A plan mismatch is a bug and has no class-P exception.
- **Physical implementation diagnostics** are class **I**. For
  [native paths](api.md#native-execution-paths), exercise the snapshot
  lifecycle and compare counters with and without plan capture within
  a core. Check logical plans, costs and SQL answers exactly across cores.
- **Floats** are the class-**A** ledgered exception. `f64` ([float.md](float.md)) is exempt from
  cross-core byte-identity for *computed/rendered values only* — compared via the `R` tag's
  tolerant rule (§1). Its *storage* bytes, *total order*, *arithmetic kernel*, *exact-sum
  `SUM`/`AVG`*, and *cost/names/types* remain exact and cross-core (so a float query still carries
  `# cost:`). `decimal` stays the exact path (`1.50` prints `1.50`, a `D`-tag value); a value is
  an `R`-tag value only when it is genuinely `f64`.
- **The UUID generators** are the class-**B** ledgered exception, but they stay **exact** in the
  corpus: `uuidv4()` / `uuidv7()` run on a host-injected **random + clock seam** (two functions —
  [entropy.md](entropy.md)), so a record pins both with the **`# seed: N`** and **`# clock: N`**
  directives (comments the stock runner ignores, §1.1, bound to the next record and reset after —
  like `# cost:`): the harness injects the engine's provided deterministic source seeded with `N`
  (and a fixed clock) and asserts the output byte-for-byte across all cores (the spec'd splitmix64
  source makes the injected path identical). A generator record WITHOUT a `# seed:` (and, for
  `uuidv7`, a `# clock:`) is non-conformant. `# cost:` is exact and source-independent. Production's
  default draws from the OS CSPRNG per value + the wall clock; only those raw reads are
  non-deterministic (the ledger entries).
- **The current-time functions** (`now()` / `current_timestamp` / `clock_timestamp()`,
  [entropy.md](entropy.md) §1) are the other class-**B** ledgered exception, also kept **exact** in
  the corpus by injecting the clock seam. A record pins the clock with **`# clock: N`** (a fixed
  instant) — enough for `now()` / `current_timestamp` (STABLE, one read) and for `clock_timestamp()`
  under a frozen clock — or with **`# clock_advance: start,step`** (an advancing clock that returns
  `start, start+step, …`, one increment per read in expression-evaluation order). The advancing form
  is what makes the VOLATILE `clock_timestamp()`'s per-call reads deterministic *and* distinguishable
  from the transaction-stable `now()` (under it, two `now()` are equal while two `clock_timestamp()`
  differ). A directive inside an explicit block installs that record's clock source, but the
  now()-family readers keep the transaction clock the block's first clock read resolved
  (`suites/expr/transaction_clock.test`). Both directives are stock-runner-ignored comments, bound to the next record and reset
  after — like `# clock:`/`# cost:`. NOT oracle-imported (PG's wall clock differs); `# cost:` is exact
  and clock-independent. Production reads the wall clock.
- **Canonical boolean spelling.** A boolean prints as exactly `true`/`false` (NULL as
  `NULL`); no core may emit `t`/`f`, `0`/`1`, or host-cased variants.

## 5. Bootstrapping policy

- The corpus is **predominantly hand-authored.** Integer semantics are small and fully
  known, so the expected output is written directly and reviewed as the contract.
- **Oracle-import** against the live PostgreSQL cluster is **available** (`scripts/oracle_import.rb`;
  `mise run corpus:import <file>` fills a `.test`'s expected rows/error codes from PG, `mise run
  corpus:check file` re-derives and diffs without writing). It talks **only to the running
  oracle cluster**, never the source checkout, so it does **not** trip the §12
  reference-provisioning gate, and it is **psql-only** (no `pg` gem — no §14 dependency). It is
  an authoring aid + a standing drift check, **not** a query generator (that is the metamorphic
  generator, §8). It cannot derive `# cost:` (PG has no notion of jed's cost units), so cost
  assertions stay hand-authored. Each record replays the file's prior **state-changing**
  records as its prefix: every `statement ok`, plus every **row-returning DML** `query`
  record (`INSERT`/`UPDATE`/`DELETE ... RETURNING` — grammar.md §32; a `SELECT` query
  record is side-effect-free and is not replayed). So a record that *fails* on PG while jed
  runs it (a documented divergence) must sit **LAST** in its file, or it poisons the replay
  prefix of everything after it.
- **The oracle's configuration is DECLARED, not inherited** —
  [oracle_profile.toml](../conformance/oracle_profile.toml). "PostgreSQL" is not one behavior: a
  cluster's **locale provider**, its **tzdata** set, and a dozen **session GUCs** change what the
  server answers, in *values* and not merely formatting. An `IntervalStyle = iso_8601` server
  rewrites every interval expectation; a cluster `initdb`'d under a non-US locale gets
  `DateStyle = ISO, DMY` and reinterprets ambiguous date *literals on input*. Left implicit, the
  corpus is calibrated to whatever the nearest server happened to default to. The profile splits
  that into two halves, as data (CLAUDE.md §5):
  - **`[cluster]` — asserted.** PG major, locale provider + locale, encoding, database. The
    oracle runs on a dedicated database using PG 17+'s **`builtin` `C.UTF-8`** provider, and that
    is load-bearing: libc and ICU collations are supplied by the *host*, so glibc, macOS libc, and
    ICU order the same strings differently and any of them can reorder across a library upgrade —
    an oracle on one of them is calibrated to one machine's PostgreSQL rather than to PostgreSQL.
    The builtin provider consults no external library, and its code-point ordering **is** jed's
    single defined `C` collation (types.md §11), so PG and jed agree on text ordering *by
    construction* instead of by hand-written override. `mise run oracle:setup` provisions it
    (a database's locale is fixed at CREATE time, so matching jed means creating one) inside
    **this checkout's own PostgreSQL cluster** (`.dev/postgres`, started by `mise run dev` —
    CLAUDE.md §12), so the oracle is per-checkout state rather than shared infrastructure.
    `PgOracle.assert_profile!` checks them **once per process** on first connect and **aborts** on
    a mismatch, so every `corpus:*` / `rqg:*` task inherits the guard for free. `mise run
    oracle:status` prints declared-vs-live; `mise run oracle:check` is the bare assertion.
    `[cluster.tzdata]` is *reported*, not enforced — tzdata content legitimately varies per PG
    build, so a flip **warns** and names the override that depends on it.
  - **`[session]` — applied.** `DateStyle`, `IntervalStyle`, `extra_float_digits`, `bytea_output`,
    `standard_conforming_strings`, `client_encoding`, `search_path`, `transform_null_equals`,
    `array_nulls`, `backslash_quote`, `timezone_abbreviations`, and the `lc_*` trio are emitted as
    `SET LOCAL` in **every** probe's preamble, inside the probe's rolled-back transaction, so a
    probe never inherits a server default. `TimeZone` is deliberately absent — it is per-record
    (`# timezone:`) and set from the record itself.

  **A test's own transaction control stays inside the probe.** Each probe runs in one
  `BEGIN…ROLLBACK`, and a `.test`'s own `BEGIN` / `COMMIT` / `ROLLBACK` is mapped onto a savepoint
  inside it (`BEGIN` → `SAVEPOINT`, `COMMIT` → `RELEASE`, `ROLLBACK` → `ROLLBACK TO` + `RELEASE`;
  its own savepoints nest inside), so a file can neither commit objects that a later probe or file
  replays onto nor undo its prefix mid-probe. `BEGIN READ ONLY` sets `transaction_read_only` in the
  savepoint and its `COMMIT` rolls back to it, so read-only never outlives the transaction. Outside
  a test transaction, `SAVEPOINT` / `RELEASE` / `ROLLBACK TO` raise PostgreSQL's 25P01. A
  `statement error` record inside the test's transaction replays as a raise of its declared
  SQLSTATE, so the block fails as it did in jed (no data change, later statements 25P02, `COMMIT`
  rolls back); a failing `COMMIT` ends the transaction rolled back, and a rejected nested `BEGIN`
  changes nothing. Keeping the wrapper also keeps statements PostgreSQL refuses in a transaction
  block (`REINDEX DATABASE`, `VACUUM`) from running against the cluster. What a savepoint cannot
  reproduce is a real commit's own effects — `ON COMMIT DELETE ROWS` / `ON COMMIT DROP` temp
  tables keep their rows inside a probe — so those files carry overrides or divergence warnings.
  `mise run oracle:reset` remains for state an older importer or a hand-run psql left behind.

  `spec/conformance/verify.rb` checks the table is structurally complete (every asserted key
  present and well-typed, every pin a non-empty string) so a typo cannot make an assertion
  vacuous; that check is static and needs no server, so it runs inside toolchain-light `mise run
  verify`. **Changing a value in the profile changes what the oracle answers** — treat it as a
  spec edit and re-run `corpus:check` over the oracle-checkable corpus.
- **Intentional divergences are a machine-checked ledger.** PostgreSQL is the *default*, not a
  compatibility target (CLAUDE.md §1): where jed deliberately differs — the strict type system,
  a documented narrowing — the divergence is recorded in
  [oracle_overrides.toml](../conformance/oracle_overrides.toml) with a reason. `corpus:check`
  stays silent on a divergence that has an entry and **warns ("add an override") on one that
  does not**, so the ledger cannot fall out of date. When you add a `.test` on the
  PG-comparable surface, run `corpus:check` on it and register any divergence in the sidecar.
- **Coltype + type coverage.** The importer derives each result column's render tag from PG's
  `\gdesc` and covers every shipped scalar — integers (`I`), `boolean` (`B`), `numeric` (`D`),
  and `text` / `bytea` / `uuid` / **`timestamp` / `timestamptz`** (`T`). The session zone is pinned
  to **UTC** for each replay so `timestamptz` renders `+00`, matching jed's instant model
  (timestamp.md); zoneless `timestamp` is zone-independent. A query PG cannot even *describe* — a
  **jed extension PostgreSQL has no overload for**, e.g. `MIN`/`MAX` over `uuid` or `boolean` (jed
  defines those orderings; PG ships no such aggregate) — is left at its committed rows with a
  warning, and is recorded in the ledger like any other divergence rather than crashing the import.
- **Never auto-provision references or run heavy oracles** (CLAUDE.md §12). The *source*
  checkouts and any bulk import remain explicit, user-initiated steps; the live-`db` oracle
  above needs only this checkout's own cluster (`mise run dev`), not a provisioning step.

## 6. Running the corpus

Each implementation ships a **thin harness** that: reads the manifest, determines the
capabilities the implementation declares, runs every `.test` file whose `# requires:`
capabilities are all satisfied (skipping the rest), executes each record, and compares
output under the rules above. Reporting a profile = checking that every test gated by that
profile's capabilities passes. All three cores (Rust, Go, TS) ship this harness today.

One run of a core's harness over the corpus in one configuration (storage mode plus harness
settings) is a **walk**. `mise run test` and `mise run ci` do not invoke `conformance`,
`conformance:spill`, `conformance:query_memory`, `conformance:service`, `conformance:encrypted`,
`conformance:ts:async-codec`, and `conformance:rust:checked` one after another;
they run `mise run conformance:all [--checked] [filter]`, which builds each runner once and runs all
of those walks concurrently (they are independent single-threaded processes), buffering each walk's
output and reporting in a fixed order. It then applies the query-memory peak and encrypted-transcript
comparisons above. `ci`
passes `--checked`; `JED_CONFORMANCE_JOBS` caps concurrency (1 runs the walks serially), as does the per-host `JED_JOBS`
([DEVELOPMENT.md §4](../../DEVELOPMENT.md)). The
individual tasks remain for running one family alone.

`test` and `ci` themselves run their steps concurrently the same way (`scripts/gate.rb`). No step
writes into `suites/` while others read it: tools that generate `.test` files
(`corpus:norec_sweep`, `scripts/reduce.rb` and its `corpus:reduce_selftest`) write them under a
scratch corpus root and point every runner at it with the harness-only `JED_CONFORMANCE_SUITES`
(the directory the runner walks in place of `spec/conformance/suites`; unset means the real tree).

## 7. Open / deferred

- **Result-type assertions** — ✅ **resolved**: the `# types:` directive (§1) asserts each result
  column's precise resolved type (`i16` vs `i32`, the family) beyond the `I`/`T`/`D` rendering
  tag, exposed through each core's `Outcome::Query` column-types accessor. It pins the integer
  promotion tower / `CAST` target / comparison result type — the cross-core divergence the value
  tag alone cannot catch. Coverage in `suites/types/result_types.test`. **Still deferred:** the
  finer `decimal` typmod granularity (`numeric(p,s)` vs bare `decimal`) — the resolved expression
  type carries the value's display *scale* but not a column *typmod*, so a decimal result asserts
  as the unconstrained `decimal`; a directive that distinguishes `numeric(10,2)` would need the
  typmod threaded through expression type resolution.
- **Integer-literal typing** — ✅ **resolved**: a bare integer literal is an *untyped
  constant* that adapts to its context and traps `22003` when its value does not fit (so
  `WHERE small = 100000`, with `small i16`, is a type error, not a silent non-match). See
  [../design/types.md](../design/types.md) §6; coverage in `suites/types/literals.test`.
- **Boolean results / connectives** — ✅ **resolved**: the `boolean` type (now storable —
  types.md §9), comparisons-as-values, and `AND`/`OR`/`NOT` Kleene connectives landed with the
  general expression substrate. Rendered under the `B` tag (§1); the `expression` profile (§3)
  gates them; coverage in `suites/expr/`. Boolean as a *storable column type* remains
  deferred (types.md §10).
- **Render-tag breadth** — `I`, `B`, `T` (text), `D` (decimal), and now `R` (`f64` — binary
  float, compared at tolerance §1) are all in use (CLAUDE.md §8).

## 8. Metamorphic generator (SQLancer-style) — and the obligation to grow it

[scripts/norec_gen.rb](../../scripts/norec_gen.rb) generates self-checking metamorphic tests.
Expected rows are known **by construction** from the generated data, so no oracle (PG or otherwise)
is consulted. Each seed emits one file per scenario; `mise run corpus:norec_sweep` runs a fixed,
reproducible sweep (seeds 1..N × scenarios) on **all three cores**, so each test is checked
**metamorphically** (the equivalent forms agree) *and* **differentially** (the cores agree). It is
in the `mise run ci` gate. Two families of relation are generated:

- **NoREC** (Non-optimizing Reference Engine Construction): a query that triggers an optimization
  and a *semantically-equivalent* form that does **not** must return identical rows. The canonical
  case: jed's planner pushes a predicate to a B-tree seek/range only when the primary key appears as
  a **bare column** (`detect_pk_bound`), so `id = K` is pushed down while `id + 0 = K` (a `BinaryOp`)
  full-scans — two different code paths that must agree. One **scenario per optimization** (the
  covered list below).
- **TLP** (Ternary-Logic Partitioning): for **any** predicate `p`, three-valued logic places every
  row in exactly one of `WHERE p` (TRUE), `WHERE NOT p` (FALSE), or `WHERE (p) IS NULL` (UNKNOWN), so
  the three partitions `UNION ALL` must reconstruct the unpartitioned table (and `COUNT` over the
  whole equals the partition counts summed). Unlike NoREC this is **not** an optimized-vs-unoptimized
  pair — it is an independent oracle for the 3-valued NULL logic itself (comparison-with-NULL, the
  Kleene `AND`/`OR`/`NOT` connectives, `IS NULL` — the §8 divergence hotspot), well-suited to jed's
  NULL surface. The generator computes the partition by construction with the same Kleene rules jed
  must implement; a bug shows up as a partition that fails to reconstruct the whole. The `tlp`
  scenario covers comparison / equality / Kleene-`AND` / Kleene-`OR` / arithmetic-NULL predicates and
  the **aggregate-TLP** forms: the whole-table aggregate reconstructed from the same aggregate over the
  three partitions — `COUNT` (parts add directly), `SUM` (`COALESCE(part, 0)` supplies the additive
  identity an empty partition lacks, [grammar.md](grammar.md) §51), and `MIN`/`MAX` (`LEAST`/`GREATEST`
  combine the parts, dropping an empty partition's NULL, [grammar.md](grammar.md) §52), and `AVG` (not
decomposable from partition averages: it reconstructs as the summed partition sums `::decimal` over the
summed partition counts `::decimal` — the same division `AVG` finalizes with, [aggregates.md](aggregates.md)
§3 — with a `CASE` mapping a zero count to `AVG`'s empty-group NULL) — both **ungrouped**
  (via scalar-subquery combination) and **grouped** (`GROUP BY`-level: each partition aggregated per group,
  `UNION ALL`'d in a derived table, then re-aggregated per group — the super-aggregate identity, with the
  `SUM`/`COUNT` re-aggregation cast back to `i64` to match the direct type). `AVG`'s by-construction
  expected is the exact-`decimal` quotient: the generator reproduces `select_div_scale` for an
  integer/integer division and rounds half away from zero ([decimal.md](decimal.md) §3-4), so the
  display scale is asserted as well as the value.

**Why this catches what the differential cores cannot.** Running every `.test` on Rust/Go/TS
catches the cores *disagreeing*; it is blind to a bug **all three share**. A metamorphic
relation is an independent oracle — it can fail even when all cores agree.

**The growth obligation (this is load-bearing — do not let it ossify).** The sweep covers only
the query shapes the generator **emits**. It does **not** discover new optimizations on its own,
and **adding seeds does not add feature coverage** — a seed only varies the data; coverage grows
only when a new metamorphic *relation* is added to the generator. So: **when you land a query
optimization or a new evaluable query shape, add a NoREC relation for it** (an optimized form +
a rewrite the planner cannot optimize), in the same change. A passing sweep that silently tests
only yesterday's optimizations is false confidence (CLAUDE.md §10 "no silent caps").

For a row execution reference in direct aggregate scenarios, use
`FILTER (WHERE ROW(1) IS NOT NULL)` on one aggregate. The condition is
always true and the row constructor is outside the direct fold's
[allowlist](cost.md#61-the-columnar-lanes-under-a-ceiling). A plain
`FILTER (WHERE TRUE)` is eligible for direct execution.

- **Resolved projections.** `execution_specialization` checks a wide
  projection over nullable columns. Repeating a `COALESCE` with distinct
  integer offsets must match adding the same offsets inside `CASE`
  branches. Check every position against values computed by the generator.
- **Integer grouping.** `leaf_expr_group` pairs a remainder and a quotient
  from the same or different columns, and sums the original nullable
  dividend. Compare direct grouping with an always-true aggregate filter
  and independently computed results across memory, disk and forced spill.
  Conditional keys include a guarded divisor, NULL and UNKNOWN fallthrough,
  and results from a separate column. Check sums of the original inputs and
  interrupt a grouped scan under a small cost limit. A matching sign test
  on SUM in HAVING must agree with summing the same values plus zero,
  including a mixed NULL bucket that can either pass or fail the test.
- **Streaming and grouped aggregates.** `unnest_fold` compares lateral integer arrays across a batch boundary with expression inputs, direct cardinality with a neutral arithmetic expression, and containment in WHERE with a CASE count. `window_share` checks a distinct window in either PK direction against an explicit sort on the equivalent computed key. `late_join` compares pre-join exact totals to a computed-key join and checks PK-dependent grouping and substring predicates against equivalent expressions. Both run in memory and on disk.
- **Covered today** (one scenario each): **pushdown** — point-lookup (`pk = K`) and range
  (`pk BETWEEN a AND b`) on an integer primary key; **limit** — `LIMIT` short-circuit, where the
  windows of an `ORDER BY`-on-pk query (`LIMIT a`, `OFFSET a`, boundaries) must reconstruct the
  ordered whole; **join** — JOIN base-table pk pushdown, a constant `pk = K` bounding one
  relation's scan (INNER, plus a preserved-side LEFT predicate whose NULL-extension must survive
  the pushdown), defeated by `pk + 0 = K`; **correlated** — a correlated subquery whose inner pk
  equals an outer column (`inr.id = o.k`) bounds the inner re-scan to a per-outer-row seek
  (through EXISTS / scalar / IN, including a NULL outer key), defeated by `inr.id + 0 = o.k`.
  Compare repeated secondary counts and independent anti-probes with both sides
  shifted by one, including keys with no children.
  **body_fold** — inside a nested `WITH`, an independent scalar subquery alongside a reference to
  a changing local CTE must agree with the independent result supplied as a literal and the
  changing value read directly. **any_array** — mixed-width float `IN` and `= ANY` subqueries
  probe a primary key in each direction, compared with full scans using `key + 0`;
  **join_inl_topn** — an outer-PK-ordered join LIMIT combines with a PK/secondary-index sibling
  bound, defeated by wrapping both the inner key and outer order key in `+ 0`; both spellings must
  produce the same total-order window;
  **where_pushdown** — single-relation WHERE conjuncts over INNER/LEFT/RIGHT/FULL and three-relation
  joins run inside their preserved base relation's scan ([planner.md §3.2](planner.md)), defeated by
  writing each column as `col + 0` (arithmetic never moves), over NULL-bearing data where a conjunct
  wrongly pushed to a NULL-extended side changes the answer; **on_pushdown** — single-relation ON
  conjuncts over INNER/LEFT/RIGHT/FULL, a NULL-extended derived side, and a three-relation chain whose
  later INNER ON reads a relation an earlier LEFT JOIN NULL-extends ([planner.md §3.3](planner.md)),
  defeated by `col + 0`; **derived_pushdown** — conjuncts moved into derived bodies (with their own
  WHERE, DISTINCT, a join; never through LIMIT) or onto a CTE reference / SRF in a join, and a
  NULL-extended derived table that must keep its conjunct ([planner.md §3.2](planner.md)), defeated by
  `col + 0`; **grouped_setop_pushdown** — conjuncts moved below a grouped body's grouping (with
  HAVING, joined to another table) and into every arm of each of the six set operators and a grouped
  arm, over NULL-bearing keys, plus a ROLLUP body that must keep its conjunct
  ([planner.md §3.2](planner.md)), defeated by `col + 0`; **cte_window_pushdown** — conjuncts moved
  below a window over every window's PARTITION BY column (row numbers, running and whole-partition
  aggregates, a grouped window body) and into the bodies of CTEs inlined at their one reference
  (joined, chained through another such CTE, grouped, windowed, the NULL-extended side of a LEFT
  JOIN), plus a non-partition column and a two-reference CTE that must keep their conjuncts outside
  ([planner.md §3.2/§3.4](planner.md)), defeated by `col + 0`; **view** — a query over a view and the same
  query over its inlined derived table `(<definition>) AS v(<columns>)` ([views.md §4](views.md)):
  pushed-down predicates, a join view joined to a table, an aggregate view, and a view over a view
  under a column alias list must return the same rows; **view_write** — UPDATE, DELETE, and INSERT
  through an updatable view and through a view over it, beside the same writes on an identically
  seeded table with the views' conditions and read-only columns inlined ([views.md §15](views.md)):
  the same `RETURNING` rows and the same final contents; **virtual_column** — references to virtual
  generated columns against their written-out expressions ([generated-columns.md §5](generated-columns.md)):
  an expression-index match on the expansion vs `(expr) + 0`, a filter over a non-null-propagating
  expansion, a LEFT JOIN's NULL-extended side (vs an explicit NULL-extension `CASE`), and `GROUP BY` of
  the column vs of its expression; **varwidth_span** — the columnar lanes'
  stored-byte atoms ([packed-leaf.md §11 Track A4](packed-leaf.md)): text/bytea `=`/`<>`, `IS [NOT]
  NULL`, array `@>`/`<@`/`&&` against a constant, and `COUNT(col)`, against wrapped spellings the span
  compiler leaves to the evaluator (`s || ''`, `COALESCE(tags, NULL)`, `NOT (…)`, `count(s || '')`),
  over NULLs, empty and multibyte values, NULL elements, and compressed / out-of-line values;
  **text_range** compares two bounds or nested prefix tests on the stored column with
  the same predicates over concatenation with empty text. Both must produce the same
  count and exact bigint sum over inline, compressed and out-of-line inputs in
  memory and on disk under a cost ceiling.
  **integer_beyond** compares an `i16` or `i32` key with values around and beyond its type's
  range ([indexes.md §5.1](indexes.md)), as a literal or a join's other side, against the same test
  over an `i64` sum that no index serves.
  **leaf_byte_group** checks grouping on nullable fixed and variable byte
  bodies, singly and in tuples, against an aggregate with a true FILTER
  and independently grouped results. Include arbitrary bytes, keys across
  leaf boundaries, and hand-over under small work memory.
  **leaf_cast_group** checks text keys on nullable integers after inline
  and materialized projections against an aggregate with a true FILTER
  and independently rendered groups. Exercise lexical order, signed
  division, case conversion, reader predicates and forced spill.
  **long_text_group** checks direct grouping on long text against the
  same text concatenated with an empty string and independent groups
  by exact content. Include shared prefixes and suffixes, empty and NULL
  values, mixed storage forms, repeated keys after filtering and spill.
  Compare literal LIKE patterns to escaped equivalents on the same
  grouping key and check prefix, suffix and exact matches independently.
  Compare direct and computed DISTINCT keys to an independently sorted
  slice of the surviving strings and check both SELECT DISTINCT and
  COUNT(DISTINCT) cardinalities with their different NULL rules.
  Exercise repeated reads of the same slot in a predicate, direct extrema
  and computed operands. Check full extrema and both character and byte
  lengths independently, including with an identity expression on the key.
  Check a repeated period with all four UTF-8 widths under a parameterized
  bit-length bound after ANALYZE, including a partial byte at the cut.
  Compare direct character counts with reconstructed values for two
  separate runs, U+FEFF at a period boundary and a match starting
  inside a multibyte character. Verify the totals against the source.
  Read back a full low-alphabet value both directly and through
  concatenation. Its many short matches exercise changes of distance
  and length across consecutive compressed tokens.
  Compare direct byte counts and nullness with computed strings and
  the original generated values. Cross-check a byte-length filter against
  conditional aggregation and a sum of bit lengths on the survivors.
  For a bound range with a reversed byte comparison and a bit comparison,
  compare the count with conditional aggregation on computed strings.
  Include byte-aligned and unaligned bit thresholds and empty intervals.
  Count characters after filtering, comparing direct aggregate operands
  against concatenation and the source strings. Include long ASCII runs,
  multibyte literals near the end of compressed text and empty results.
  **leaf_relation** compares independent selections of repeated columns
  in a materialized result against inline evaluation. Test an empty
  reader, a selection across a block boundary and a full scan on results
  ending just before, at and just after a full block. Alternate this with
  simultaneous producers of different widths and NULL patterns.
  **leaf_pipeline_group** checks nested arithmetic on nullable keys
  after a bounded primary-key window. Compare a direct CTE reader, a
  derived projection over that reader and a conditional filter against
  the same independently grouped values, including under forced spill.
  Compare an ordered row fold with exact SUM and AVG over renamed
  integer slots, both inline and above a materialization boundary.
  Exercise compressed runs crossing zero, a 32-bit carry and both
  limits of binary64's exact integer range, including nullable rows.
  Include values beyond binary64's exact integer range, totals beyond
  signed 64 bits, a NULL key and an all-NULL group. Check duplicated
  aliases and a computed operand across two windows where keys with
  identical low bits first appear late in the scan.
  **leaf_float_operand** checks a real and double precision group with
  independent NULL masks against an ordinary aggregate FILTER, including
  a permuted reader and a neighboring integer total. Compare inline and
  materialized mixed-width arithmetic with the same generated groups.
  Check all five reductions on both widths together, reversing the order
  of SUM and AVG between operands to exercise state sharing. Also compare
  whole-table reductions of a repeated real product and compare
  explicit widening on either side to implicit promotion.
  **host_fold** compares ordinary, FILTER and typed callback inputs to
  bounded reductions. Include signed remainders, independently nullable
  operands and selected rows spanning multiple checkpoints. Compare
  interleaved, repeated argument tuples with distinct NULL positions
  against independent arithmetic and aggregate FILTER evaluation.
  Permute projected columns across inline and materialized producers.
  Move duplicate aliases and a selection across materialization. Group
  by nullable text-like and binary host bodies, comparing presence counts
  and a callback sum with an independent row fold on the original table.
  Compare a computed grouping key and filtered callback over a table
  and two secondary index layouts against a row fold. Vary NULLs,
  fetch order, range boundaries and the residual selection. Repeat
  with the conjunction inside a materialized producer that reverses
  the column order.
  Feed duplicate matches through a left join with a residual ON test
  into a grouped callback and independently filtered count. Compare
  a materialized permutation and a row fold using CASE. Repeat before
  and after indexing the inner key. Check EXISTS and NOT EXISTS over
  the same keys against the two complementary sets of probes.
  Extend each accepted prefix with a lookup through the nullable
  middle relation and a separate lookup from the preserved driver.
  Compare the composed callback against CASE arithmetic over the
  independently enumerated tuples, including duplicate keys and
  missing intermediate positions.
  Group joined payloads by built-in and registered variable-width
  bodies from both inputs. Compare direct, permuted materialized
  and guarded arithmetic forms, including empty bodies, NULLs and
  high bytes. Check unmatched probes and repeated aliases separately.
  Use two registered bytewise columns as a single join key. Enumerate
  equal non-NULL component pairs independently, exclude the same ID
  and preserve an unmatched left row. Compare direct grouped execution
  and a materialized permutation against the guarded row fold.
  Combine binary, text and decimal keys in one tuple, compare exact
  sums with integer cents and move a repeated alias through the reader.
  Compare exact, real and narrow host operands in the same reduction
  against a guarded reference, including two nullable grouping keys.
  Cross a reverse scan with OFFSET and LIMIT, renamed inputs and a
  second selection. Use the same callback under disjoint filters in
  grouped and whole folds. Compare inline and materialized inputs
  with ordinary arithmetic on a forced row fold.
  Start scans on both sides of bitmap byte, word and window boundaries.
  Compare mixed-width division in SQL and a strict floating-point callback,
  both on its own and inside arithmetic. Interleave two repeated divisions
  with independently nullable divisors and compare counts and sums with
  the row-wise callback and SQL arithmetic. Repeat with ordinary and
  widely spaced group keys, a NULL key and a group with no non-NULL
  results. Compare fixed-width byte keys and decimal keys with differing
  scales against the same integer partition. Check filtered statistics
  and grouped sums and averages against an independent power-of-two fixture.
  Use the same division under different aggregate selections and compare
  it with guarded SQL on the row path. Include rejected zero divisors,
  NULL keys, an unfiltered count and groups with no selected operands.
  Repeat the grouped reductions on an order-preserving relabeling of
  the keys that puts all distinguishing bits above the low 32 bits.
  **grouped_fold** — the bounded-spill aggregate folding its resident group state map in place
  ([memory.md §6.6.2](memory.md)): multi-key `GROUP BY` queries with count/sum/min/max, a growing
  decimal sum, `DISTINCT`, `FILTER`, `HAVING`, and a `WHERE`, against correlated scalar subqueries over
  the `SELECT DISTINCT` keys, which hold no group state. Since the path runs only on a file-backed
  database, the sweep also runs this scenario's files in the disk mode, once at the default `work_mem`
  (folded in place throughout) and once at 256 bytes (the map spills mid-fold), and every form must
  return the by-construction rows in all three runs. A fixed decimal pair also checks
  sums of products, sums and differences against the row execution reference.
  **contradiction** — a plan-time-proven
  empty bare-column literal AND-chain reads nothing ([planner.md §3.1](planner.md)) and must agree with
  the unproven `col + 0` spelling (empty rows, a zero ungrouped COUNT), plus satisfiable near-miss
  ranges; **dml_contradiction** — UPDATE/DELETE whose WHERE is a proven contradiction read nothing,
  applied beside the unproven `col + 0` spelling to an identically seeded table: neither changes a
  row, and satisfiable near-miss mutations reach the same end state;
  **cost_plan_dml** — UPDATE/DELETE whose WHERE admits competing PK, B-tree, GIN, GiST, and
  interval-set bounds take the estimated-cheapest one ([estimator.md §9.3](estimator.md)), including
  an indexed-column update and a PK rekey; an identically seeded table whose predicates use `col + 0`
  or reversed opclass operators full-scans, and both must reach the same end state;
  **gin_inl** — a GIN `@>` query from an earlier sibling is compared with the equivalent reversed
  `<@` spelling that defeats the sibling bound, including NULL/empty query arrays;
  **gin_skip** — compare posting intersections with a full scan, including
  dense lists crossing leaf boundaries and a third probe. Then take descending
  key windows through containment, overlap and membership. Adding `AND cardinality(tags) > 0`
  forces a table recheck without changing any of these nonempty matches.
  **gin_runs** — after deletes, updates and reinserts on variable-width text keys,
  compare GIN lookups against full scans over `COALESCE(tags, tags)` in memory and
  on disk. Project a payload and array cardinality in ascending and descending
  key windows to check that rechecks discard false positives before OFFSET and LIMIT.
  Append to a narrow bigint table through multiple posting batches, then
  remove the packed array's sole high outlier and a scattered set of rows.
  Check the survivors, including NULL and empty arrays. Retag the rows
  with a shared term and delete most of them. In the same statement,
  rewrite a survivor and reuse the outlier's key with a new minimum.
  This mixes original, inserted and replaced slots while a packed leaf
  shrinks ([leaf-write-cost.md §10](leaf-write-cost.md)). Vary the number of short
  posting lists so the same deletion can remove some runs and shorten
  others on one leaf. Compare covering lookups of neighboring terms with
  full scans and the generated row model. The companion
  `query/gin_batch_delete.test` checks appends and out-of-order
  inserts on two indexes over variable-width keys, plus
  rollback. `query/gin_batch_update.test` also runs on disk. It covers a
  single row spanning a batch boundary, an addition-only UPDATE and
  primary-key changes. `query/gin_leaf_edits.test` interleaves removals,
  rewrites and untouched runs on the same leaf, repopulates the holes and
  checks batches interrupted by oversized text keys.
  **gin_run_edits** — pack signed bigint keys into exact 64-byte runs.
  Grow a partial run by one key and remove it, checking the list after
  each commit. Append across zero and a four-byte carry. Retag endpoints and
  interior keys using arrays with duplicates and NULL elements. Empty
  the old posting list and check the surviving shared term. Split and
  restore the maximum unsigned gap between the two bigint extrema. Covering
  probes and wrapped full scans must return the generated key lists
  in memory and on disk ([gin.md §§5.1–5.2](gin.md)).
  **leaf_key_patch** — compare fixed and variable primary-key scans
  with freshly generated rows after scattered deletes, changes to the
  first and last keys, and interleaved inserts. Check the full ordered
  key list after each commit, both in memory and on disk.
  **packed_array_delete** — compare surviving arrays after scattered
  deletes with a freshly built table of the same rows. Vary alignment,
  drop the extrema, cross the signed boundary, and preserve empty and
  NULL arrays. Check the results after each commit.
  **gin_mutation_scan** — run sequential UPDATE and DELETE on twins in
  memory and on disk. A GIN-indexed table uses bare integer columns and
  an unindexed twin wraps the same inputs in `COALESCE`. Exercise signed
  remainders, nullable inputs, a predicate with no matches and removal of
  a dense range followed by scattered edits. Compare all surviving rows
  with the generated model, including payloads outside the predicate.
  Probe shared and singleton terms on both tables to detect stale or
  missing postings after gaps and rebalances ([gin.md §5.2](gin.md)).
  **packed_array_edits** — compare patched integer arrays with a fresh
  insert and a generated model. Lowering the base can force a wider
  stream even when earlier surviving offsets fit the old width. Include
  empty and NULL replacements and a late maximum on the same leaf.
  **gin_packed_update** — replace scattered arrays selected by a GIN
  term, retaining a shared term and adding a duplicate. Assign each
  changed array to itself. Then shorten the arrays and delete a neighboring
  original row in the same statement. Finally widen one array. Compare
  covering postings with wrapped full scans and check the stored rows
  against the generated model in memory and after reopening on disk
  ([leaf-write-cost.md §10](leaf-write-cost.md)).
  **gin_stats** — compare a bound array with the same predicate over a wrapped
  column before and after ANALYZE. A common tag makes the full posting gather
  expensive for a short prefix and worthwhile for a deep offset. Check both
  windows across common, rare and empty array bindings in the same statement.
  **gin_or** — a GIN disjunction (`tags IN (Q1, Q2)`, an `OR` of `@>`/`&&`/`= ANY` arms) is compared
  with the same predicate with one arm spelled `NOT (tags <> Q)` / `Q <@ tags`, which no GIN
  strategy matches, so the `OR` full scans (gin.md §6.3);
  **gin_multi** — a multi-column GIN over `(a, b)` serves `b @> Q`, `k = ANY(b)`, and `a && Q` through
  each column's tagged terms (gin.md §4.4), compared with `Q <@ b` / `COALESCE(a, a) && Q` full scans;
  **gin_jsonpath** — GIN `jsonb_ops` `@?` / `@@` (lax/strict `==`, `&&`/`||`, filter paths) gather
  through the extracted term tree (gin.md §2.2), compared with the same predicates over
  `doc::text::jsonb`, against by-construction rows;
  **host_key** — compare seeks on `inet` keys and on the nested expression
  `abs(masklen(a))` with full scans using `+ 0`. Check equality and range results
  against the generated IPv4 and IPv6 data before and after updates and deletes.
  **host_array_ops** — compare GIN probes on `wordset ?| text[]` (both operand
  orders) and GiST probes on `band64 ~= i64[]` with named function scans and
  generated membership sets. Include empty arrays, repeated and NULL elements,
  widened integer elements and two words with the same GIN term prefix.
  **gist_nearest** — host distance ordering with ties, filters and OFFSET over arbitrary
  keys is compared with the same function under a blocking sort, including omitted keys
  and exact NULL distances at the end of a window. Both are checked against a direct model.
  **gist_inl** — GiST range `@>` and scalar `=` sibling bounds are compared with equivalent `<@`
  and paired-inequality full-scan spellings, including NULL/empty range queries;
  **topk** — a blocking ORDER BY LIMIT/OFFSET heap is compared with a DISTINCT-gated full sort over
  PK-unique rows, covering mixed direction, NULL placement, ties, expression keys, and LIMIT 0.
  A fixed decimal leading key is also paired with the equivalent expression `d + 0` to compare
  direct slot filtering with ordinary row comparisons. This scenario also runs on disk to
  exercise packed leaves (packed-leaf.md §11).
  **distinct_on_order** compares streaming deduplication with a forced sort. An analyzed
  table with duplicate keys exercises order-only index walks in both directions under a
  limit and offset, checking which primary key survives each tie in memory and on disk.
  **hash_join** — same-type bare-column equality selects deterministic hash build/probe while
  wrapping the left key twice with `+ 0` retains nested loop; INNER/LEFT, duplicates, NULLs, and multiple
  equality keys must return the same total-ordered rows. For a derived driver with repeated
  keys and misses, INNER and LEFT joins into a multi-leaf PK must match counts and maxima
  computed directly over the driver with CASE. Expression and partial indexes on the
  nullable input must also preserve the driver's exact miss count. Above the DP
  boundary, a nine-way join with a selective driver must agree with a reordered
  spelling and an equivalent point lookup under an execution ceiling.
  **index** — a secondary-index equality (`v = K` on an indexed column) fetches via the index
  tree + per-row point lookups ([indexes.md §5](indexes.md)), defeated by `v + 0 = K`, checked
  across UPDATE/DELETE maintenance and a NULL indexed value (3VL through the index); **or_in** — an
  OR / IN-list of key equalities (`pk IN (a,b,c)`, `pk = a OR pk = b`, and the secondary-index form)
  lowers to a **union of point probes** ([cost.md §3](cost.md) "OR / IN-list"), defeated by
  `pk + 0 IN (…)`, checked with a NULL list element / an absent key / across a PK-IN-list
  UPDATE/DELETE (the point-set DML path); **cost_plan** — P6a's competing ordered-B-tree choice,
  where a higher-named equality index beats a lower-named inequality index by estimate and wrapping
  both operands in `+ 0` supplies the equivalent full-scan reference; **parameter_ranges** varies
  bound keys and range endpoints on a skewed table with competing indexes.
  Each ordered top-N, including NULL and contradictory endpoints, must
  match the literal full-scan form with arithmetic on its keys.
  **candidate_selectivity** adds an order-only index that sorts before
  two bounded secondary indexes. Compare ordered LIMIT/OFFSET results
  against a full scan across common, rare, absent and NULL bindings.
  **indexed_scalar_aggregate** compares COUNT, SUM, MIN and MAX over a
  nullable table column and a covered primary key against arithmetic
  full scans. Exercise equality, paired bounds, a residual predicate,
  all-NULL inputs and empty matches. Fold a constant leading slot, a key
  spanning the compressed leaf prefix and suffix, a nullable descending
  integer with values beyond ±2⁵³, and both parts of the composite
  primary key that follows it. A cost ceiling below the full scan's
  row count checks that the selective forms use the index. Add a
  later-named covering index over the same equality prefix and repeat
  the comparison under a ceiling between decoding and fetching eight
  hits. The competing indexes must give the same reductions as the scan.
  **interval_set** and
  **bounded_limit** — canonical disjoint
  key intervals and their bounded LIMIT windows match `+ 0` full-scan spellings across PK, ordered
  secondary-index, and GIN cases; **window** —
  the window frame **sliding-window optimization** ([window.md §5.2](window.md)): an explicit
  expanding `ROWS UNBOUNDED PRECEDING..CURRENT ROW` aggregate (the sliding path) must equal the
  DEFAULT-frame aggregate (the separate running-pass path) — distinct ids ⇒ no peers ⇒ the two
  frames coincide — and the moving `COUNT(*)`/`SUM` forms (the un-fold / partial-rebuild paths)
  match the by-construction rows; **tlp** —
  ternary-logic partitioning (above), an independent oracle for 3-valued NULL logic rather than an
  optimization pair, including the aggregate-TLP forms (`COUNT`/`SUM`/`MIN`/`MAX` reconstructed from
  the three partitions, ungrouped and per-`GROUP BY`-group). Three further relations are **algebraic-equivalence oracles** — like `tlp`, they
  assert that equivalent *spellings* agree rather than an optimized-vs-unoptimized pair: **predicate**
  — one predicate written many logically-equivalent ways (AND/OR commutativity, Kleene De Morgan,
  double negation, `IN`↔OR-chain, `BETWEEN`↔`>= AND <=`) must return identical rows under 3VL,
  exercising distinct parse/eval paths (desugaring, connective precedence) for the §8 boolean-connective
  hotspot; **setop_logic** — the connective ↔ set-operation identities over a unique key (`WHERE p OR
  q` ≡ `(WHERE p) UNION (WHERE q)`, `WHERE p AND q` ≡ `(WHERE p) INTERSECT (WHERE q)`), plus UNION /
  INTERSECT / DISTINCT idempotence and a NULL-group DISTINCT collapse, driving the set-op dedup path
  against the same logic; **join_comm** — INNER-JOIN commutativity (`a JOIN b` ≡ `b JOIN a`) and the
  CROSS-JOIN-plus-filter equivalence (`a JOIN b ON a.k=b.k` ≡ `a CROSS JOIN b WHERE a.k=b.k`), the
  same projected pairs through different execution shapes; **paren_lateral** — a parenthesized join
  whose `LATERAL` item or table function reaches the relation to its left (grammar.md §15) equals the
  flat left-deep chain with the lateral item after both relations and the lateral-free join with the
  lateral filter folded into its `ON`, for INNER, LEFT (NULL-extended), and aliased groups. Finally **pqs** — pivoted query synthesis over
  a generated expression subset with exact expected rows (§8.1).
- **NOT yet covered (needs a new relation):** any future optimization without a scenario in
  `scripts/norec_gen.rb`. Each is a future relation the sweep does **not** yet exercise — add a
  scenario when it lands.

**Reducing a discovered failure.** Generation is seeded, so a failure reproduces deterministically
(CLAUDE.md §10), but a failing file is large and noisy. [scripts/reduce.rb](../../scripts/reduce.rb)
(`mise run corpus:reduce <file> [core]`) shrinks it automatically: **delta-debugging (ddmin) over the
file's records** — the blank-line-separated `statement`/`query` blocks; the `# requires:` header is
fixed — accepting a smaller record set iff the chosen core's harness still reports the
**byte-identical failure signature** (the `FAIL …` message + SQL + expected/actual). That strict
oracle is what makes record removal safe despite hard-coded expected rows: dropping the CREATE makes
the failing query *error* (different message → rejected), dropping the INSERT changes its `actual:`
(different signature → rejected), so prerequisites and any state-changing record the failure depends
on are retained automatically while unrelated records are stripped. The result is the minimal
{CREATE, INSERT, …, failing query}, ready to commit as a regression `.test` (the fuzzer discovers;
the reducer distills; the committed `.test` is the durable artifact). It reduces at record
granularity only — shrinking the data or the failing SQL would change the expected/actual and thus
the signature, so finer trimming is left to the author. A fixed synthetic case guards the reducer in
`mise run ci` (`mise run corpus:reduce_selftest`).

### 8.1 Pivoted query synthesis (PQS)

A third family, **PQS** (pivoted query synthesis, Rigger & Su, OSDI 2020), is the `pqs` scenario.
It rests on an **in-harness expression generator and evaluator**,
[scripts/pqs.rb](../../scripts/pqs.rb). PQS picks a row (the *pivot*) and builds a random
expression tree. The harness evaluates the predicate on the pivot, then *rectifies* it so it is TRUE
there: `p` if it was TRUE, `NOT (p)` if FALSE, `(p) IS NULL` if NULL. The engine must then return
the pivot. Because the evaluator is total over the subset below, jed's scenario checks more than
that. It evaluates each predicate on **every** row, so a query's expected rows are known exactly
(the pivot among them), not just "contains the pivot". It also checks projected expressions value
by value.

Each seed builds:

- a nine-row table `t` with columns `a i32`, `b i64`, `c text`, `d boolean` and `e time` (each NULL
  about a fifth of the time), plus secondary indexes on `a`, `c` and `e`, so a rectified predicate can reach an
  index path as well as the full scan;
- 14 rectified predicates over successive pivots: `SELECT id FROM t WHERE <rectified> ORDER BY id`;
- 6 projections: `SELECT id, <expr> FROM t ORDER BY id`.

The subset is the contract, and pqs.rb's header restates it — keep the two in step:

| | covered |
|---|---|
| types | `i32`, `i64`, `text` (byte order), `boolean`, `time`, typed NULLs (`NULL::i32`, `NULL::text`, `NULL::boolean`, `NULL::time`) |
| integer | literals −20..20, unary `-`, `+ - * / %`, `abs`, `coalesce`, `nullif`, `greatest`, `least`, `CASE WHEN … THEN … ELSE … END`, `length(text)` |
| text | literals from a fixed non-empty ASCII set, `\|\|`, `upper`, `lower`, `coalesce`, `CASE` |
| time | `TIME '…'` literals from a fixed set (`00:00:00` and `24:00:00` among them), `± interval 'N minutes'` (wrapping modulo a day), `coalesce` |
| boolean | literals, `= <> < <= > >=` on integers, text and times, `AND`/`OR`/`NOT`, `IS [NOT] NULL`, `IS [NOT] DISTINCT FROM` and `BETWEEN` (integers, times), `IN (list)` with NULL elements, `LIKE` with `%` and `_` |

Semantics are PostgreSQL's:

- NULL propagates through operators and functions; `AND`/`OR`/`NOT` are Kleene.
- `IN` is NULL when nothing matches and the probe or some element is NULL.
- Integer `/` truncates toward zero, and `%` takes the dividend's sign.
- Text compares byte-wise (the C collation, so `'B' < 'a'`).

An expression that could **raise** on any row is discarded and drawn again. That means a zero
divisor, or an intermediate outside the `i32` range (the narrowest type an operand can have). So no
expected result depends on evaluation order or short-circuiting, which SQL leaves open.

Growing the subset means extending the generator, the evaluator and this table together.
Candidates are `numeric`, `f64`, arrays and other functions from the catalog. A type joins only
once its semantics can be evaluated exactly in Ruby; for `f64` that means a tolerance-free value
set.

Further SQLancer oracles remain open as new optimizations land: broader NoREC/TLP relations, and
PQS over joins and aggregates.

### Scalar allocation directive

`# max_scalar_bytes: N` sets the finite scalar allowance for the next record only;
zero restores the 64 MiB default. Requires `resource.scalar_memory`. Memory errors
are jed-specific; successful scalar values remain PostgreSQL-comparable.

### Query-memory directive

`# max_query_memory_bytes: N` sets the live query-memory budget
([memory.md](memory.md) §2) for the next record only; absent or zero is unlimited.
Requires `resource.query_memory`. The logical size schedule is cross-core
identical, so a record may pin an exact `54P05` threshold (a passing record at
`N`, a failing one at `N - 1`).

### Temp-storage directive

`# max_temp_storage_bytes: N` sets the session-local temp-table storage ceiling
([temp-tables.md](temp-tables.md) §7) for the next record only, in bytes; absent or zero is
unlimited. An over-ceiling temp write is `54P03`. (It replaced `# temp_buffers:` when that setting
became the resident budget, which never changes a record's outcome.)

### Work-memory directive

`# work_mem: N` sets the work-memory budget ([spill.md](spill.md) §3) for the next
record only, in bytes; zero is unlimited (never spill). It overrides the forced-spill
`JED_CONFORMANCE_WORK_MEM` override, and absent restores the handle default. On a
file-backed database a query-memory threshold can depend on when operators spill, so
such a record pins `work_mem` to keep its threshold fixed across the forced-spill passes.

## 9. Coverage-guided fuzzing of SQL text

The metamorphic sweep (§8) checks the semantics of *well-formed* queries. Coverage-guided fuzzing
checks robustness on *arbitrary* text. The Go core's native fuzzer (`testing.F`) drives two targets
in [impl/go/sql_fuzz_test.go](../../impl/go/sql_fuzz_test.go):

- **`FuzzSQLParse`** — arbitrary text to the parser.
- **`FuzzSQLScript`** — a script of NUL-separated statements (at most 48) run on a fresh in-memory
  database through the parser, planner and executor. The database's integrity check, with
  constraints, runs afterwards.

The oracle is **intrinsic**, so no second engine is consulted:

1. the engine never panics or hangs;
2. every error is a structured engine error whose SQLSTATE is in the registry
   (`spec/errors/registry.toml`) and is not internal (class `XX`);
3. after the script, storage and every declared constraint check clean.

Each statement runs under a cost ceiling, a query-memory limit and a scalar-size limit
(CLAUDE.md §13). This keeps one input's work bounded; a guardrail trip is an ordinary error.

**Seeds.** A plain `go test` replays a few hand-written seeds plus every recorded crash under
`impl/go/testdata/fuzz/<target>/`, so `mise run ci` runs them. `mise run fuzz:sql [time] [parallel]`
(default 60 s per target, outside CI) also seeds from the **whole conformance corpus**:

- every `statement`/`query` record's SQL for the parser target;
- each file's statement sequence, cut to 48, for the script target.

That seed pass alone executes some 870 real scripts, so a regression in any corpus file's statements
under the fuzz limits shows up before mutation starts.

**A crash** is reduced by hand to a corpus `.test` entry that reproduces it, and fixed in **all
three cores**. The `testdata/fuzz` input may be kept as a Go-side regression. The corpus entry is
the durable, cross-core artifact.

**Rust and TypeScript fuzzers** (cargo-fuzz/libFuzzer, or a JS coverage-guided fuzzer) are new
third-party dependencies, so they wait on a CLAUDE.md §14 approval ([TODO.md](../../TODO.md)).
Until then, a Go-found crash is reproduced in the other cores through the corpus entry.
