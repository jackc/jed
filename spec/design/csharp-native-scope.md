# C# experiment scope and acceptance

## Partial refresh on 2026-12-12

The target is `75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8` (format v91, 1,055 SQL files).
The [verification record](../../impl/csharp-native/VERIFICATION.md) tracks measured coverage.

- [Format](../fileformat/format.md) support includes catalog groups 11–14, expression keys,
  host component identities, stored dependency roles, extended class codes and decimal typmods.
  A definition can survive catalog rewriting even when execution cannot bind it.
- [GiST](gist.md) reads committed pages on demand. Updates preserve slot order on ties,
  meter visits and scratch, and reuse unchanged pages. Bulk construction still stages the
  tree. Host predicate probes and index nested loops include exact rechecks. Host distance
  ordering still needs the nearest-neighbor scan, planner and cost model.
- [Host types](host-types.md) now include engine codecs, integer and named GiST classes,
  stored range checks, prefix operators, component scopes and call context. The `tiers`
  extension exercises component order. The `layouts` extension covers a subset of the new
  registrations. SQL definition DDL and binding, kernel registration, generic signatures,
  graded host casts, host GIN, ordered-set, window and set-returning functions remain open.
- Expression work covers numeric literal widths, implicit float conversions, interval scaling,
  operator lexing, immutable call folding, and regular expression error timing.
  [ALTER](alter.md) and [composite input](composite.md) apply assignment length checks to
  character values and array elements. Scalar functions in FROM yield one row, including
  for NULL results. Array bounds are parsed as annotations. Record comparisons check
  corresponding field types before GIN planning. Stored [jsonpath](jsonpath.md) bodies
  preserve the original text after a structural syntax and nesting check.
- The latest SQL gaps include domain output declarations, domain record fields, ordered
  DISTINCT ON limit planning and ARRAY subqueries. The full conformance gate remains open.

The following sections record previous revisions.

## Sync to master (2026-12-08)

Target: `6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f`, **format v75**. The pinned corpus is
922 SQL files, 34 process scenarios and 26 saved simulation regressions. The previous target
`637bd3e7a` (v56) is the base of this sync; an intermediate pin, `c7d5df45b`, was superseded
the same day.

| Area | Implemented | Evidence boundary |
|---|---|---|
| Storage format | v57–v75: enum, domain, array-typmod, `bpchar`, wide-decimal, virtual-generated, materialized-view, GIN, GiST, `time` and host-type catalog entries; v72 one-bit `bool` regions (kind 7); kind 4 for temporal and integer-class host arrays; the varbytes-class dictionary; v74's per-file type directory (group 10, code-26 references); v75 storable `jsonpath` | Every shared v75 fixture decodes and re-encodes; corpus in memory, reopened-file and encrypted modes; encrypted cost/EXPLAIN transcript against pinned Go |
| SQL | Enums, domains, array typmods, `bpchar`, signed-scale and wide decimals, virtual generated columns, materialized views, `time`, GIN/GiST follow-ons, layout classes and host types (inet/cidr and the layouts test extension, typmods, class rules, custom keys, host functions, operators, aggregates, casts), host/built-in array unification, flat `ARRAY[…]` elements unified by `COALESCE`'s rule, unknown polymorphic arguments, common-type literals | Same |
| Planner and cost | First-use subqueries, transaction-stable `now()`, body folds, PK `index_fetch` descents (a range term is half-open, so `BETWEEN x AND x` is a range), the LIMIT order statistic, the partial-index prover, the backward index walk, DISTINCT ON, the IN-list expansion bound, the wider safe-conjunct gate, owner-relation join-filter statistics | Same |
| Unavailable host types | A file whose type directory names a host type the handle has not registered, or registered differently, opens (host-types.md §9). Each such entry binds a placeholder that keeps the recorded identity and is written back unchanged. A reference to its column, or a `*` that expands one, is `XX002` naming the reason. So is any write, `CREATE INDEX`, `REINDEX` or `ALTER TABLE` of its table, except an ALTER that only drops such columns. A GiST tree over it is rebuilt from its leaves with empty interior bounds. A later handle with the type registered rebuilds the tree, treating an empty bound as covering. Custom-key `ANALYZE` facts are read without their keys | Per-core `host-unavailable` checks mirroring Rust's `inet_reopen_verdict`, `host_type_version_mismatch`, `host_type_layout_mismatch`, `host_type_on_attached_file` and Go's typmod case, plus a custom-key facts case |
| Large values | Chains kept by `ON CONFLICT DO UPDATE`, by an `ALTER TABLE` rewrite, and by a committed root leaf re-read as written (large-values.md §15.2) | `backup.process.toml` image counts; host suite |
| Host API | Change notifications: `data_version`, the commit hook and `CommitEvent` (change-notifications.md), page-service protocol v2 (`commit_end` table sets, `watch_commits`, `commit_notice`, check C, the 256-notice fold), a `hello` answered only after a client commit's finish (README §3.1) | Per-core `change-notifications` checks mirroring Rust's; process corpus (`change_notifications.process.toml`); every saved simulation regression |
| Simulator | `revoke [commit]`, `verify_live` (accepted; C# has no live-page walk), the commit-event oracle, the stale-key host reopen, inet/layouts in every opening, the reconnect-past-maintenance commit oracle, notices written by the publishing thread in connection-id order | Saved regressions exact against pinned Go |

Not ported, with the reason each is still open:

- **The integrity check's `missing_host_type` skip.** The C# core has no integrity-check API, so
  §9's integrity clause has nothing to attach to.
- **`verify_live`.** The C# core has no reachability walk inside a commit, so the header is
  accepted and ignored. `service-revoked-commit-read.sim` still matches Go exactly.

## Sync to master (2026-12-01)

Target: `637bd3e7a701fcc4f571cc24b39ac6198af14d36`, format v56 (with the
`index_fetch` cost unit, histogram interpolation and the every-clause subquery fold). The pinned
corpus is 779 SQL files (the three former supplements are part of it), 32 process
scenarios and 20 saved simulation regressions.

| Area | Implemented | Evidence boundary |
|---|---|---|
| Storage format | v56 catalog tree (keyed entries, table state, commit diff, must-write put, migration move, second-step catalog deferral, from-scratch rebuild); v54 kind-6 regions; v55 generated-column flag | Every shared fixture decodes and re-encodes; 28 complete from-scratch images, backups, rekey and compaction byte-exact; saved fault traces exact against pinned Go |
| SQL | Constant folding, typed literals with a modifier, numeric `generate_series`, GROUP BY expressions, lane expression keys/HAVING, generated columns, operand-decided float ranges | Every applicable corpus file in memory and reopened-file modes |
| Hosts | Held key block for owner reads/backups, stale temp removal, nine permission bits, internal seeded key hook, revoked-write handling, resolved-commit refresh | Host suite; process corpus with C# and pinned Go actors |

NativeAOT/runtime-async variants, Rust/Node process pairings and measurements were
not rerun for this sync; see [VERIFICATION.md](../../impl/csharp-native/VERIFICATION.md).

## Authorized refresh (2026-11-13, historical)

Target: `6b2355d98a7fd3738c60474779d1d63548f350dc`, format v53. The
implementation refresh, internal optimizations and final correctness acceptance
are complete. The inventory is 764 pinned SQL files
plus two distinct supplemental files. The scalar foundation supplement already
exists in the new baseline and is counted once.

| Area | Implemented refresh | Evidence boundary |
|---|---|---|
| Storage and reclamation | Generation stamps, retained interior/catalog chains, bounded remaps, incremental retired-page lists, reader/batch reuse gates and canonical leaf evening | Byte fixtures, retained-reader and reuse invariants are in the host suite; final cross-core gates are recorded separately |
| Writes | Immutable packed fixed-cell updates, exact payload sizing and lazy per-row UPDATE encoding reuse | Plain/encrypted canonical re-encoding and old-snapshot ownership tests |
| Query execution | Prepared-plan reuse, resident expression kernels, fixed-width page traversal, finite numeric folds and owned spool append | Existing SQL contracts remain authoritative; specialized paths retain ordinary fallbacks |
| Aggregate semantics | Shared lane admission, rejected-attempt meter rewind, canonical filter/fold errors, final output acceptance and bounded state | New shared expression regression passes C#, Rust, Go and TypeScript; PostgreSQL check records the deliberate resource/error-order differences |
| Numeric resolution | Shared coercion-table admission for dedicated div/gcd/lcm/width_bucket resolvers, with literal precision and planning-time errors preserved | New 12-record regression passes all cores and PostgreSQL regeneration; canonical NULL overload widths have explicit oracle overrides |
| Acceptance | Four JIT/NativeAOT variants, three storage inventories, host/process/stress/fault checks | All 12 inventories, four host suites, 496 process cases, 16,000 threaded checks and 85 traces pass; artifact-specific counts are in [VERIFICATION.md](../../impl/csharp-native/VERIFICATION.md); intermediate captures do not certify later changes |

No new platform, dependency, public packaging or supported-core status is implied.
[PROGRESS.md](../../impl/csharp-native/PROGRESS.md) distinguishes intermediate
evidence from the final acceptance record.

## Historical frozen scope

Baseline: `b1a6affca7725e0b07a4f734eddb1c569ef76bcf`. Full supported
Rust/Go/TypeScript behavior at that revision is the target. This table records the completed
experimental scope; it is not a supported-core or production promise. The baseline manifest and spec tree
remain the detailed inventory; `csharp-native:inventory` reports their sizes.

| Area | Canonical contracts | Status |
|---|---|---|
| SQL syntax and static resolution | grammar/, types/, functions/, errors/; design/grammar.md, types.md | Handwritten parser/resolver, prepared syntax and inferred parameters implemented; complete baseline inventory runs in all three storage modes |
| Scalar expressions and built-ins | functions/catalog.toml; design/functions.md and individual type/function designs | Full scalar corpus, regex, pinned collation, text/encoding and approved cryptographic functions exercised; verified in all four compilation variants |
| Exact numerics and temporal types | design/decimal.md, float.md, date.md, timestamp.md, interval.md, timezones.md | Handwritten exact decimal and temporal/timezone implementation with complete relevant corpus and byte-vector checks |
| Recursive types and extensions | design/extensibility.md, array.md, ranges.md | Arrays, composites, ranges and recursive codecs implemented; immutable environment/host scalar registration and native API ergonomics pass host checks; held/streaming batch replay tests pass, with optimization reach described below |
| JSON and JSON path | design/json*.md | Native values, codecs, path evaluation, SQL/JSON and aggregates implemented and exercised by complete baseline files |
| Relational planning/execution | design/planner.md, estimator.md, joins.md, aggregates.md, window.md | Async access paths, join enumeration, lateral/recursive queries, sets, grouping and windows implemented; full applicable SQL and encrypted peer cost/plan checks pass at the recorded capture |
| DDL/DML, constraints, indexes, views | grammar/; design/ indexes, constraints, dependencies, views | Native DDL/DML, MERGE, constraints, FK/exclusion/index dependencies, sequences and writable views implemented; persistence fixes verified with reopened files |
| Transactions and session semantics | design/transactions.md, session.md, concurrency-testing.md | Shared concurrency schedules, savepoints, capabilities and session corpus exercised; real threaded memory/plain/encrypted stress matches pinned peer |
| Page storage, encoding, durable commits | fileformat/, encoding/; design/storage.md, validated-cow.md | Native v52 trees/catalog/COW and compressed values; golden/host checks and all 496 mixed-core process cases pass at recorded captures |
| Encryption and maintenance | design/encryption.md, fileformat/encrypted.md | Credentials, recovery, rekey, compact/export/backup and sealed scratch implemented; vectors, host checks and all-peer byte interchange exercised |
| Resource accounting, spilling | cost/; design/cost.md, memory.md, spill.md | Cost/scalar/Q1-Q4 accounts, live-page limits and bounded spill implemented; complete resource corpus and tiny-budget plaintext/encrypted operator tests pass at recorded captures |
| Host tooling and failure simulation | csharp-native-host-matrix.md | Complete SQL adapters and host/fixture runner pass all four compilation variants at capture34; mixed-core process matrix and stress pass; all 85 final fault traces and four-variant diagnostic measurements complete |

Each slice must run complete selected shared files, including all their assertions.
Selected-file results must list the files; unselected baseline files remain
unverified. The eventual full gate attempts every applicable baseline file and
reports failures rather than filtering by an optimistic capability list.

The original experiment was completed and frozen on Linux x86-64. Engine34 passes all
applicable baseline SQL files in all three storage modes and four compilation
variants, plus each full host executable. All 763 distinct SQL files pass in at
least one storage mode. The stable final saved/generated fault sweep passes all
85 traces (76 exact comparisons, nine intrinsic checks). Diagnostic measurements
are complete, with substantial current overhead and explicit tmpfs limits.
See [verification](../../impl/csharp-native/VERIFICATION.md) and
[measurements](../../impl/csharp-native/BENCHMARKS.md) for exact identities,
canonical exclusions and evidence. Passing SQL alone does not establish the
embedding API; that surface has separate host tests and audits.

Backup follows the baseline's explicit API boundary in `page-service.md` §9:
both backup forms are implemented and verified through an internal tooling entry
point, while a public backup API remains unnamed in the shared contract. Public
NuGet, ADO.NET/EF integration and additional platform hosts are separate work.

Host batching follows the speculative-kernel/scalar-replay contract in
`extensibility.md` §4.2.1. Current multi-row sites are eager row buffers, resident
sort/DISTINCT projection, single-interval primary/full scans, spilled sort output
and grouped output spools. Held chunks are capped at 1,024 rows; pulled windows
at 64, further bounded by cost headroom and LIMIT. Disjoint-interval and
secondary-index streams retain batch-of-one calls, as do spilled sort merges
with an active query-memory account. Scalar-only eligibility exclusions still
apply. These reach limits affect callback chunking, not SQL values, errors or
cost; host-observable chunk and call counts are not cross-core contracts.
The JIT full-host capture
`f718b8c3aa739f79cb82e2cf9ffe5641688ef91d7b4fb1a5106ba1c243f41074`
passes batch/scalar equivalence checks for resident/file sort, grouping spools,
scan/filter projection, strict NULL, prefix failures, deferred values/source
errors, early close, cancellation, LIMIT and cost/query-memory ceilings.
Capture34 repeats these host checks under default/runtime-async JIT and NativeAOT;
the verification record retains each artifact identity. Later engine changes are
not implicitly covered by those runs.

The original foundation supplement is `spec/conformance/suites/query/scalar_foundations.test`,
added after that frozen revision and checked against supported cores and PostgreSQL.
It isolates scalar behavior without implying that the broad capabilities in its
requires header are fully implemented in C#.
