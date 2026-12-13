# Swift experiment verification

## Authorized v91 refresh (2026-12-12)

The input revision is `d2ba131fb81233097f52e990f197be703a02fb75`. The
`swift-native:codegen --check` task verified the pinned Git sources and
fingerprint `c794c7ac642ba0eef9ea8e2de48e3f978925ed8ade8c4e9715c6dee0887d248b`.
The snapshot has 1,061 SQL suites including eight concurrency schedules,
171 database images, 35 process scenarios, 33 saved simulation regressions
and 22 simulation profiles.

### SQL results

The Linux x86-64 Swift 6.4.2 release build passed the following runs.
File counts exclude only the shared storage-mode directives. Every selected
file completed without blocked files, failed assertions or aborted scenarios.

| Mode | Files passed | Exclusions | Records | Result cells | Cost | Names | Types | Host actions |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Automatic | 1,061 | 0 | 31,061 | 56,513 | 2,968 | 1,214 | 522 | 20 |
| Memory | 1,058 | 3 | 31,010 | 56,437 | 2,968 | 1,214 | 522 | 20 |
| Disk | 923 | 138 | 28,292 | 55,015 | 2,939 | 1,214 | 514 | 2 |
| Encrypted disk | 922 | 139 | 28,257 | 55,012 | 2,939 | 1,214 | 514 | 2 |

In addition to disk exclusions, `resource/storage_file.test` skips encryption
because its page limit assumes a plaintext layout. The encrypted comparison
with Rust, Go and TypeScript passed all 113,028 records across the four cores.
All 3,867 cost and EXPLAIN outputs per core matched. The captured release
XCTest actor had SHA-256
`1f3d98d4919aa7d2fcba4a6792cd7a32b9a19e0248da59ac0cee6a021cd6589e`.

```
mise run swift-native:codegen --check
mise run swift-native:test -c release --all-sql --filter SQLCorpusBoundaryTests
mise run swift-native:test -c release --all-sql --sql-mode memory --no-build
mise run swift-native:test -c release --all-sql --sql-mode disk --no-build
mise run swift-native:encrypted -c release --no-build
```

### Additional checks

- The default debug `swift-native:test` run passed all 585 XCTest cases,
  covering the public host API, catalog and file behavior, key and value
  encodings, integrity checks and the SQL adapter.
  Public integrity checks ran over 171 images (152 opened, 19 required
  `XX001` at open) plus 76 pinned reports from the separate integrity fixtures.
  This run included 608 structured error cases (185 detail, 423 position
  and hint) and 343 SQL files (10,030 records). The complete release SQL
  results appear above.
- `swift-native:check-smoke --no-build` passed 76 integrity reports and
  11 CLI boundary probes with access to local page-service sockets.
- `swift-native:examples` passed the in-memory, durable reopen and
  cancellation examples. Cancellation returned `57014` and the session
  remained usable.
- With `JED_PROCESS_CORES=swift-native,rust,go,node`, `swift-native:process`
  passed all 560 ordered pairings (35 scenarios × 16 core pairs), including
  cross-process catalog changes. A separate `JED_PROCESS_FILTER=stream` run
  with `--pages-owner rust` passed plaintext and encrypted Swift clients.
- `swift-native:sim:sweep -c release --no-build --regress` passed all 33
  saved simulations across Swift, Rust, Go and TypeScript, including GiST
  page-service backups. All 99 transcript comparisons and 185 independent
  image checks passed. A release run with `--seeds 1` exercised all 22
  profiles at their canonical lengths, passing 57 transcript comparisons
  and 861 independent image checks. The additional debug run with
  `--seeds 1..2 --steps 120` passed 123 transcript comparisons and 569
  image checks across 44 traces. The shared runner's per-core exceptions
  apply to I/O fault and corruption traces.
- `swift-native:service -c release --no-build --jobs 6` passed the full
  matrix in both directions with all three peers (169,752 records). Each of
  six pairs completed 923 files and 28,292 records. Of those, 28,186 ran
  through an actual page client and 106 used canonical fixture-local access.
- `swift-native:stress -c release --cores swift --no-swift-build` passed 8,000
  snapshot checks across memory and disk. The threaded stress check ran
  only in Swift.
- `swift-native:spill --temp -c release --no-build` passed all 37 selected files
  (1,497 records) with a one-byte TEMP budget.
- `swift-native:query-memory -c release --no-build` passed 30,892 memory,
  28,292 disk and 28,292 forced-spill records per core across Swift, Go,
  Rust and TypeScript. Each mode ran separately with `--cores swift,go` and
  `--cores swift,rust,ts`. The Swift measurements were byte-identical
  between groups. All runs used the default 1 TiB active query budget.
  Forced spill set `work_mem` to 256 bytes. The comparison covers sequential
  records subject to the shared mode exclusions. Peak query memory and
  committed storage matched, with the shared `#fixture` exception comparing
  peaks alone because Go opens the fixture as a file.
- `swift-native:interop --no-build --jobs 6` passed all 3,843 required phases. The 516
  cases cover the 171 images with each peer plus generated cases for Rust,
  Go and TypeScript. The two writer orders produced identical committed bytes
  after each writable phase. Both mutation orders for the operator table and
  opaque GiST fixtures were also rechecked after refining their annotations.
- `swift-native:parser-audit` checked 30,943 SQL entries across the 1,061
  suites. It parsed 30,519 and returned 424 expected errors with no unexpected
  rejections. This parser-only count excludes non-SQL schedule steps.
- The encrypted, service, interchange, query-memory and stress adapters passed
  their respective `--check-adapter` checks.

Builds used isolated `JED_SWIFT_BUILD_PATH` directories and
`JED_SWIFT_SNAPSHOT=1` while the package was being edited. The test runner
captures standalone XCTest binaries and fixture hashes for explicit SQL runs
with `--no-build`. TypeScript checks used ignored local links to an existing
`@noble/hashes` installation and `jed_lock.node` binding from the main
checkout. No Apple builds or performance measurements were made.
The earlier results below retain their original source revisions and scopes.

## Earlier v91 checkpoint at 75c6c26fe (2026-12-12)

The target was `75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8`, with input fingerprint
`96d5fa0c4273a0a67407b8e2b5f1194a7014dc4f6f8fd2eea8a7ea6b171caf80`.
The pinned inventory now contains 1,055 SQL files, 171 database images,
33 saved simulation regressions, 22 profiles and 35 process scenarios.
On Linux x86-64 with Swift 6.4.2 the opt-in `swift-native:codegen --check` and
`swift-native:interop --check-adapter` checks passed.
All 1,055 copied SQL files and 171 database images match the canonical inputs
byte for byte. The copied `query/float_implicit_cast_index_explain.test` retains
the source's final blank line, which Git flags during whitespace checks.

The focused automatic run passed all 26 selected files in 1,473 records with
2,037 result cells, 50 cost checks, one name check and 14 type assertions.
The selection covered all 12 `json/jsonpath*.test` files plus
`cast/text_to_jsonpath`, `resource/json_depth_limit`, `json/json_table_columns`,
`query/constant_folding`, `query/fold_immutable_calls_jed`, `expr/text_concat`,
`expr/bytea_functions`, `expr/array_concat_search`, `types/bytea`, `types/array`,
`types/array_typmod`, `types/array_multidim`, `types/array_slice` and `types/array_bounds`.
The 27 passing XCTest cases included this corpus run, the parser, spec data
and value codec suites, and the private spill codec test. Stored jsonpath
checks include malformed, invalid UTF-8 and over-depth data, the exact nesting
limit and byte preservation. A separate disk run of `json/jsonpath_column`,
`types/array_bounds` and `cast/text_to_jsonpath` passed all 82 records.

A second focused automatic run passed all 22 `window/` files,
`aggregates/ordered_set` and `expr/star_argument`. Those 24 files covered
424 records, 1,991 result cells, 50 cost checks, 149 name checks and five
type assertions. The overload lookups in `expr/star_argument` now pass all
84 records. The layouts extension still lacks the binary scalar `ord_sum`
required by `types/host_aggregate_jed`.

The 22 SQL files added or changed from `f4763153c` through `75c6c26fe` also ran
in automatic mode. Eight files passed. There were **107 failures** in 649
records across the selection, zero blocked files and zero aborted files.
The failures by file are listed below. These runs overlap and do not establish
full corpus coverage. The larger API and integrity checks below remain tied to
their previous pins.

| Suite | Failures |
|---|---:|
| `collation/domain_cast` | 5 |
| `introspection/jed_types` | 3 |
| `json/domain_record` | 15 |
| `query/distinct_on_explain` | 2 |
| `query/distinct_on_streaming` | 4 |
| `query/gin_container_elements_explain` | 1 |
| `query/scalar_from` | 10 |
| `subquery/array` | 14 |
| `types/composite` | 1 |
| `types/domain_record_jed` | 4 |
| `types/enum` | 4 |
| `types/host_aggregate_jed` | 1 |
| `types/host_aggregate_overloads_jed` | 33 |
| `types/record_comparison` | 10 |

### Previous v91 pin f4763153c (2026-12-12)

The following checks used `f4763153c999cbf232d3f099ed47c95278fa9274`, with
1,046 SQL files and input fingerprint
`48209825499b0d62c7d7eb96da56ee5d3fcc3aaa98364b81ff6436207e0caf5a`.

Three of the four new SQL suites pass in automatic mode.
`params/explain_dml_params.test`, `query/statistics_time.test` and
`types/character_input.test` cover 58 records. The fourth,
`ddl/view_overloads_jed.test`, has 43 failures in 52 records. It depends on
SQL function, operator and aggregate creation and drop semantics that Swift
does not yet implement.

The broader automatic run includes the 43 base files listed below, the entire
14-file `params/` directory, the new character and time suites and nine
related regression files. Those are `ddl/alter_column_type_index_gate.test`, `ddl/alter_table_type_oracle.test`, `ddl/alter_table_type_primary_key.test`, `dml/text_storage_assign.test`, `introspection/alter_type_default_text.test`, `introspection/bpchar_columns.test`, `types/bpchar.test`, `types/bpchar_containers.test`, `types/varchar.test`.
All 68 selected files passed in 1,876 records with 3,242 cells, 138 cost checks,
89 type assertions, 12 host actions and zero blocked files. The other 978 files
were outside that run. All 70 selected API tests and the integrity, catalog,
backup and storage checks described below passed again at this pin. The disk and
memory SQL results below remain historical. Outstanding access method, routine
DDL, EXPLAIN and registry limitations described below remain open.

### Previous v91 pin (2026-12-12)

These results apply to `690fcb62e06ab32b0347fc5676ea62e0fdcd48f7`. Linux x86-64 debug
checks used Swift 6.4.2. The generated input fingerprint is
`3ad50c0ce71a18f84294e1b27a52911b8e7e5fee953d38250e98c9674233557b`.
The snapshot contains 1,042 SQL files, 171 database images, 33 saved simulation
regressions, 22 profiles, and 35 process scenarios. Historical v75 results below
apply only to the older revision.

| Opt-in check | Result |
|---|---|
| `swift-native:codegen --check` | Passed against the pinned Git blobs. |
| `swift-native:interop --check-adapter` | Passed the framing and coverage checks for 171 entries and 3,843 required phases. The cross-core execution matrix remains unverified. |
| `swift-native:test` in automatic SQL mode | All 68 selected files passed. They covered 2,257 records, 4,054 result cells, 175 cost assertions, 49 type assertions and 12 host actions, with zero files blocked. The other 974 files are outside this result. |
| Disk reopen | All 103 records passed in `resource/query_memory_gist_reopen.test`, `ddl/gist_expression.test`, `query/host_inet_exclude.test` and `types/host_gist_exclude_jed.test`. |
| Selected API tests | 70 passed with temporary local sockets available for the page service. The test suites covered backup, catalog, GiST, host types, lexer, metadata, parser, generated spec facts, storage domain, stored dependencies and value codecs. |
| Catalog, backup and storage | All 120 ordinary images (the fixture set excluding `cow_*` and `malformed_*`) rebuilt their catalog pages byte-for-byte, opened and committed independent roots, and passed backup body checks. |
| Saved regression traces | All 33 parsed. Execution and generated simulation sweeps remain unverified. |
| `IntegrityBoundaryTests` | Passed all 171 public golden images, including 19 expected open rejections, and all 76 runs of the 37-image finding contract. A separate SQL binding test opens `operator_table.jed`, evaluates stored operators, inserts a valid row and verifies overflow in a CHECK. |

The automatic run used `swift-native:test --sql-files` with the base 43 and 25 added
paths below, relative to `spec/conformance/suites/` with a `.test` suffix.
Memory mode passed all 1,084 records of the 43 base files.
Disk mode passed 1,070 base records across all 29
eligible files after 14 corpus-declared exclusions.

| Set | Directory | File stems |
|---|---|---|
| Base | `cast` | `missing_cast`, `time_casts` |
| Base | `ddl` | `generated_column`, `gist_expression` |
| Base | `expr` | `interval_arithmetic`, `interval_scale`, `interval_scale_boundaries`, `interval_scale_cascade`, `interval_scale_float`, `operator_lexing`, `regexp_constant_pattern_timing`, `star_argument`, `unknown_operator_operand` |
| Base | `query` | `float_implicit_cast_index`, `fold_immutable_calls_jed`, `host_inet_exclude` |
| Base | `storage` | `malformed_binding_duplicate`, `malformed_binding_empty`, `malformed_binding_order`, `malformed_binding_origin`, `malformed_binding_signature`, `malformed_binding_symbol`, `malformed_gist_expression_gin`, `malformed_gist_expression_kind`, `malformed_gist_expression_missing_class`, `malformed_gist_expression_type`, `malformed_gist_expression_unique`, `malformed_gist_expression_wrong_class`, `malformed_host_time_value_jed`, `unparsable_gist_expression` |
| Base | `types` | `float_implicit_cast`, `float_implicit_cast_overflow`, `float_mixed_width`, `host_class_lanes_jed`, `host_engine_kernels_jed`, `host_generic_operator_jed`, `host_gist_exclude_jed`, `host_inet`, `host_infix_predicates_jed`, `host_int_gist_opclass_jed`, `host_persisted_deps_jed`, `host_prefix_operator_jed`, `literals` |
| Added | `dml` | `generated_column` |
| Added | `expr` | `float_arithmetic` |
| Added | `storage` | `malformed_gist_empty`, `malformed_gist_shared_root` |
| Added | `types` | `domain`, `float_key`, `float_literal_adaptation`, `float_string_literal`, `host_aggregate_jed`, `host_attached_jed`, `host_bool_jed`, `host_class_rule`, `host_conventions_jed`, `host_env_aggregates_jed`, `host_fold_jed`, `host_inet_compare`, `host_inet_cost_jed`, `host_inet_jed`, `host_inet_keys_jed`, `host_json_args_jed`, `host_keys_jed`, `host_lane_jed`, `host_layouts_jed`, `host_typmod_jed`, `host_unify_jed` |

The lazy GiST changes cover opening, branch probes and unrelated writes. In
`storage/malformed_gist_overfull.test` two of ten records still fail. A DELETE
touches an unrelated damaged leaf while rebuilding the index and leaves the
original row present. The separate integrity scan correctly reports the damage.

Exploratory runs also exposed failures in `query/float_implicit_cast_index_explain.test`
(the estimated scan of a nonrepresentable probe), `types/host_infix_bindings_jed.test`
(SQL-defined operators) and `expr/star_argument_jed.test` (extension aggregates,
windows, set functions and SQL definitions). The broader registry, GiST page
editing, GIN host classes, plan selection and charges still need work.
The full SQL matrix, process and concurrency runs, stress tests, release builds,
Apple targets and benchmarks were not verified for v91.

## Authorized v75 refresh (2026-12-08)

The refresh targets supported-core revision `6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f` (master
through `756a8a587`): format **v75**, **922 SQL files**, **144 database fixtures**, **26 saved
simulations**, 22 generated profiles and 34 process scenarios (input fingerprint
`886a289cc036857c73d1b223c6955ca76f0a0d02b23dfb6b33f23c58b9de85b4`). Linux x86-64, Swift 6.4.2.
**Every gate below ran on release builds** (`--configuration release`; the test target is built
with `-enable-testing`), unlike the debug XCTest actors of earlier refreshes. The actor is the
working tree that became `8966b3159`. No benchmark was run and no performance is claimed; Apple
platforms remain unverified.

| Gate | Result |
|---|---|
| SQL corpus, auto mode (`swift-native:test --all-sql`) | **922/922 files**, **27,457 records**, 50,762 cells, 2,815 cost / 1,209 name / 221 type assertions, 8 host actions, **0 failures**, 0 blocked. |
| SQL corpus, memory mode | **920/920 selected files** (2 corpus-declared exclusions), **27,409 records**, **0 failures**. |
| SQL corpus, disk mode | **812/812 selected files** (110 corpus-declared exclusions), **24,895 records**, 49,367 cells, **0 failures**. |
| SQL corpus, disk mode with spill (`swift-native:spill`) | **812/812 selected files**, 24,895 records, **0 failures**; temp-spill variant passes. |
| Native/API suite (`swift-native:test`) | **578 tests**, 0 failures. |
| Parser audit | 922 files, 27,385 records: 27,013 parsed, 372 expected rejections, **0 unexpected rejections**. |
| Exact query memory (`swift-native:query-memory`, memory/disk/disk-spill × Swift/Go/Rust/TS) | **308,508 measurements, 0 failures**, full matrix (24,895 frozen record measurements per core and disk mode). |
| Page service (`swift-native:service`) | **149,370 records, 0 failures**, full matrix. |
| Encrypted SQL (`swift-native:encrypted`, four cores) | **99,440 records, 0 failures**, full matrix. |
| File interchange (`swift-native:interop`, Swift ↔ Rust/Go/TS) | **3,387/3,387 phases**, 0 failures. |
| Process conformance (`swift-native:process`) | 34 scenarios pass (Swift pairings). |
| Saved simulations (`swift-native:sim:regress`) | **26/26 traces** pass. |
| Concurrency, examples, integrity CLI smoke, stress | Pass: 3 schedule tests; examples; 76 frozen integrity reports + 11 boundary probes; 5 core/storage stress runs, 20,000 snapshot checks. |
| Codegen (`swift-native:codegen --check`) | Passes at `6788ec9b6`. |
| Generated sweep (`swift-native:sim:sweep`, 22 profiles × seeds 1–8, release) | 176 traces, 459 transcript comparisons, 6,716 independently checked images, **0 failures**, with verify.rb pinned at 76a4aa37e. The earlier 23 failures were a spec checker gap (spilled containers, host-column statistics, GIN term eligibility) that Go's identical images also hit; 76a4aa37e fixed the checker. |

Known residuals: upsert and table rewrite resolve a kept overflow chain eagerly where Go defers it
(no observable: page numbers, bytes and cost agree), and the encrypted process scenario names
backup forms (`pages`, `compact`) the spec does not define; the Swift actor follows the supported
actors.

## Authorized v56 refresh (2026-12-01)

The refresh targets supported-core revision `637bd3e7a701fcc4f571cc24b39ac6198af14d36` (master
through `5529f4deb`, the within-bucket histogram interpolation, the commit pinning BETWEEN's
conjunct order and aggregate subject, and the every-clause subquery fold): format **v56**,
**782 SQL files**, **123 database
fixtures**, **20 saved simulations**, 22 generated profiles and 32 process scenarios. The pinned
input fingerprint is `e4082876effe9a1dfbc6e52621c73befc2346bfabf0dc31f2e540615c40645d8`. Linux
x86-64, Swift 6.4.2, debug XCTest actors. Swift remains opt-in and experimental; Apple platforms
remain unverified. No benchmark was run and no new performance is claimed.

### Final gates at `637bd3e7a` (every-clause subquery fold)

| Gate | Result |
|---|---|
| SQL corpus (`--all-sql`, auto mode) | **782/782 files**, **22,593 records**, 40,736 cells, 2,383 cost / 1,205 name / 117 type assertions, **0 failures**, 0 blocked. |
| SQL corpus (`--all-sql --sql-mode disk`) | **693/693 selected files** (89 corpus-declared exclusions), **20,400 records**, 39,589 cells, **0 failures**. |
| Fold pins (`subquery/fold_clauses.test`, `aggregates/group_by_expr.test`) | Both pass in auto and disk modes (57 records, 26 cost assertions). Before the port, `fold_clauses` failed lines 40 and 155 (key matching through a written subquery copy: 42803 / 42P10) and lines 120 and 143 (ORDER BY-key subqueries ran per row: 21 vs 12, 26 vs 17). |
| Native/API suite (`swift-native:test`) | **560 tests**, 0 failures. |
| Spec/adapter checks | `swift-native:codegen --check` passes at `637bd3e7a`; benchmark adapter (169 workloads) and interchange adapter (123 entries, 2,943 phases) checks pass. |

The histogram interpolation (`26998b644`: 781/781 auto files, 22,566 records; 692/692 disk files,
20,373 records; 560 unit tests; all with 0 failures) and the subquery fold are planner, estimator
and fold changes, so no format or cross-core matrix was rerun for them.
The cross-core rows below certify the `e78b0983f` actor (`7be76381…`) and, where marked, the
`cc38ecbc0` actor.

### V56 acceptance run (`e78b0983f` actor unless marked)

| Gate | Result |
|---|---|
| SQL corpus before the engine change (snapshot regenerated at `6b2ffb613`, auto mode) | 688/779 files passing; 66 files with failures (394 of 22,111 executed records); 25 files adapter-blocked (v53 reader against v56 fixtures). |
| SQL corpus after (`--all-sql`, auto mode, `e78b0983f` actor) | **781/781 files**, **22,541 records**, 40,514 cells, 2,357 cost / 1,182 name / 117 type assertions, **0 failures**, 0 blocked. |
| SQL corpus after (`--all-sql --sql-mode disk`, `e78b0983f` actor) | **692/692 selected files** (89 corpus-declared `# skip: disk` / concurrency exclusions), **20,348 records**, 39,367 cells, **0 failures**. |
| BETWEEN files (`expr/between_conjunct_order{,_explain}.test`) | Both pass in auto and disk modes (37 records, 19 cost assertions each run). Before the aggregate-subject fix, the coordinator's 45 pinned probes failed 3 records (the HAVING `count(*) BETWEEN 2 AND 20` record, 600 units low); after it, all 45 pass. |
| Native/API suite (`swift-native:test`, `e78b0983f` actor) | **560 tests**, 0 failures — including the byte-exact golden, catalog-tree rebuild, from-scratch image stream, integrity-fixture and backup tests over all 123 fixtures. |
| Saved recovery simulations (`swift-native:sim:regress`, `cc38ecbc0` source) | **20/20 traces** pass (each replayed twice by the native simulator), 188 independently checked Swift images. |
| File interchange (`swift-native:interop`, Swift ↔ Rust/Go/TS, both writer orders, byte comparisons, `cc38ecbc0` actor) | Full matrix: **2,919/2,943 phases**; the 24 failing phases were all `generated_table`, where the harness's self-update assigned the generated column (`428C9`, correct per generated-columns.md §3.2). With the harness fixed to skip generated columns, those **24/24 phases** pass (`--filter generated_table`, same actors), so **2,943/2,943** phases have passed on this source. Peers built offline from cached deps; `impl/ts/node_modules` was a temporary symlink to the main checkout's. |
| Generated simulation sweep against pinned Go (`swift-native:sim:sweep --seeds 1..3 --cores go`, `cc38ecbc0` actor) | **66 traces** (22 profiles × seeds 1–3), Swift and Go 66/66 pass, **57 transcript comparisons** with **0 differences** (the transcripts carry each crash/backup image's hash, so the files are byte-identical), **2,642 independently checked Swift images**; the shared driver's 9 per-core-fault exemptions (corruption, resource, spill) remain. `stabilization-1`, the trace that pins re-reading a committed single-leaf root still referencing an overflow chain, is transcript-identical to Go. |
| Encrypted SQL (`swift-native:encrypted`, four cores, `e78b0983f` actor) | **81,252 records** (20,313 per core; 691 files each, 90 encrypted-mode/disk skips), **0 failures**; the four cost transcripts are byte-identical. A first run on the `cc38ecbc0` actor (81,104 records) also had 0 failures, after the Go peer was built with its `jedtooling` tag (the adapter had been calling `go run ./cmd/conformance` without it). The per-record peak ledgers this gate does not compare differ only for the four `# fixture:` files, Swift = Rust against Go = TS: Rust opens a fixture from an in-memory image (`Database::from_image`), Go from a temp-file copy, and TS matches Go. |
| Exact query memory (`swift-native:query-memory`, memory/disk/disk-spill × four cores, `e78b0983f` actor) | **252,468 measurements**, **3 differences**: all `aggregates/group_by_expr.test` record 24 (`SELECT count(*) FROM t GROUP BY (SELECT 1)`). Swift 160/224/224 bytes against Rust = Go = TS 896/1440/384. See "Open cross-core difference" below. |
| Spec/adapter checks (at `e78b0983f`) | `swift-native:codegen --check` passed; `swift-native:interop --check-adapter` passes with 123 applicability entries and 2,943 required phases. |

The interchange matrix, the sweep and the saved simulations ran on the `cc38ecbc0` actor. The only
later engine change, the aggregate BETWEEN occurrence, is in planning and writes no different
bytes.

### Resolved cross-core difference: a grouping-key initplan

`637bd3e7a` made the supported cores fold a GROUP BY key's uncorrelated subquery once, as Swift
did. `group_by_expr` record 24 is now pinned at cost 13, with query-memory peaks of 160/224, which
are Swift's. The record of the original finding follows.

`GROUP BY (SELECT 1)` (and `GROUP BY a + (SELECT 1)`): Swift folds the uncorrelated subquery once
before the scan, as cost.md §"Subqueries" requires ("executed exactly once, at plan setup, and
folded"). A folded constant is discard-safe (cost.md §6.1), so the key admits the columnar lane.
Go and Rust fold initplans in the WHERE, HAVING, aggregate operands, projections and SRF
arguments, but not in grouping-key expressions (`foldUncorrelatedInSelectAt` /
`fold_uncorrelated_in_select`); TS's peaks match theirs. The key's subquery is then still present at execution, which keeps
the row path (the query-memory difference above). A scratch probe on Go also shows it re-executed
per input row: 5 rows cost Go 22 / Swift 13, 10 rows cost Go 42 / Swift 23, so 2 units per row
against one fold. No corpus record pins that cost. Making only Swift's lane admission skip key
initplans was tried and reverted: the row path then held the folded result (64 bytes over Go), and
matching Go fully would mean per-row execution, which the spec forbids. The spec or the supported
cores need to decide this; Swift keeps the spec's behavior.

### Not rerun in this refresh

The page-service SQL, mixed-process and threaded-stress matrices, the Rust/TS generated-simulation
comparison, the integrity CLI matrix, the PostgreSQL oracle probes and the release-configuration
native run recorded for v53 below were not repeated. Their v53 results do not certify this
source. The process and simulation inventories (32 scenarios, 20 traces) and the adapters are
repinned so that they can be.

## Authorized v53 refresh (2026-11-13, complete)

Linux acceptance is complete against supported-core revision
`32feb48fd961598c2d7e60f0de284ba619a74ab0`: format **v53**, **764 SQL files**,
**121 database fixtures**, **19 saved simulations**, 22 generated profiles and
31 process scenarios. The pinned input fingerprint is
`6dd7e087c9378d21351e762ce1f3405c8a6381bc7d62a2a0804e9a69a0649d5b`.

The refresh implements sibling leaf redistribution, deferred interiors and catalog
retention, narrow CRC-32 manifests, txid page stamps, and incremental owner
reclamation with reader-generation and relaxed-batch protection. Page clients use
the same interior-deferral planner as the supported cores; reclamation remains
owner-only. Recovery, backup, integrity and service paths understand the new layout.
Shared corpus and byte fixtures are copied from the target Git blobs.

Swift remains opt-in and experimental. Verification covers Linux x86-64 with Swift
6.4.2; Apple platforms remain unverified and production delivery is undecided.
Historical benchmark measurements apply to their recorded actors. No new performance
measurements, dependencies, default CI inclusion or website integration are claimed.

### V53 acceptance

| Gate | Result |
|---|---|
| Release native/API and SQL corpus | **560 tests**, zero failures; **764/764 files**, 22,004 records, 39,866 cells, 2,288 cost / 1,165 name / 111 type assertions. |
| Exact query-memory and committed storage | Full four-core memory/disk/disk-spill matrix: **246,296 measurements**, zero failures or differences. |
| Encrypted SQL | Full four-core matrix: **79,240 record measurements**, zero failures or transcript differences. |
| File interchange | **2,907/2,907 phases**, all 121 fixtures and generated encryption/attachment cases, both writer orders with Rust/Go/TS; zero failures. |
| Integrity CLI | **50 exact reports + 11 boundary probes**, zero failures. |
| Saved recovery | **19 traces per core**, 57 transcript comparisons, **153 independently checked Swift images**; zero failures or exemptions. |
| Generated recovery | **176 traces per core** (22 profiles × seeds 1–8), 459 transcript comparisons, **7,049 independently checked Swift images**; zero failures. The shared driver's 23 per-core-fault exemptions remain explicit. |
| Mixed processes | **496 pairings**, zero failures, plus both plaintext/encrypted Swift-client/Rust-owner stream cases. Supported-peer preparation passed its 279 pairings. |
| Page-service SQL | All six client/owner directions, **119,070 records**, zero failures or transcript differences. |
| Threaded stress | Five core/storage runs, **20,000 snapshot checks**, zero failures; identical checksum `f3e75496a3111181`. |
| PostgreSQL oracle | `query/scalar_foundations.test` regenerates byte-identically from this checkout's PostgreSQL oracle. |
| Spec and adapters | `mise run verify`, frozen codegen check, 121-entry/2,907-phase interchange adapter, 157-workload benchmark adapter and 61 benchmark-report checks pass. |
| Independent review | Recovery bounds, remap folding, reader/reclamation accounting, foreign commits and client deferral reviewed; findings fixed and reverified. |

### V53 reproduction and provenance

Use the acceptance commands in the reproduction section below with distinct empty
output directories. Also run `swift-native:check-smoke --configuration release --no-build`,
`swift-native:codegen --check`, and the two Rust-serving stream cases with
`JED_PROCESS_CORES=swift-native JED_PROCESS_FILTER=_stream mise run swift-native:process --configuration release --no-build --pages-owner rust`.
The oracle requires `mise run dev`; its host/port come from this checkout's `.dev/`.
Existing peer binaries and locked benchmark dependencies were prepared through the
repository's process, simulation and stress tasks. No dependency declarations changed.

All final matrices use the same finalized engine source. Captured Swift actors:

- XCTest: `01cf5730333cc3df455af02d28178ce35385261ec8827ee9940ba8be7844c5a6`
- Simulator: `fcba595b1b89cbb7d76a4e7af8254a9ca5a27c781926e28862574f5dcb7c49ad`
- Process actor: `d2d635c2b894ad946a39a25c19d3f71bd54af8bdc45578517865e4fb17538dd8`
- Interchange: `96828ff953d7947ae58345805afc61003037f750a065963bd2610752f2f3c07e`

Each matrix's report records peer and other actor identities. Final evidence lives
under `/tmp/swift-v53-`: `test4.log`, `memory`, `encrypted`, `service`,
`interop-complete`, `regress-complete`, `sims-complete`, `integrity`,
`stress-complete`, `process-complete.log` and `rust-stream.log`.
Earlier failed runs are retained and described in [PROGRESS.md](PROGRESS.md),
not attributed to the final actors.

The ignored [local evidence archive](results/refresh-20261113/manifest.json) preserves
352 reports/logs/accounting files (41,016,845 bytes), excluding actor binaries and
database images. Its manifest SHA-256 is
`f5db7e19e9a64dbaeacefa37398038c9eb7d956e72eabc17b39f175fe64f1d15`.
Its source manifest covers 1,593 non-Markdown package/tool/fixture files and has
SHA-256 `578aa9795d446ea46ccfb1badc1f0a6d36207ba1f3021a6fd20652931dad4c5b`.
This archive is local evidence; it is not a published artifact.

## Authorized baseline refresh (2026-11-12)

Linux refresh acceptance is complete. That refresh targeted supported-core revision
`b1a6affca7725e0b07a4f734eddb1c569ef76bcf`: format **v52**, **763 SQL files**,
**116 database fixtures**, **19 saved simulations**, 22 generated simulation
profiles and 31 process scenarios. The implementation is verified against that
revision. It remains opt-in; Linux x86-64 with Swift 6.4.2 is the verified
platform, and Apple platforms remain unverified.

The refresh includes compact leaf regions, primary-key body elision, fixed-width
numeric slots and multiway tree splits; whole-row values, parameter inference
across writable CTEs and INSERT SELECT, bound LIMIT/OFFSET, timestamp aliases,
container string literals and cast output names; and current streaming,
columnar-attempt and bounded aggregate accounting. The canonical shared corpus
and byte fixtures are copied from the target Git blobs, not rewritten for Swift.
The generated input fingerprint is
`668d96ce2c6e1001d21e0cb8492a89ce65a4101d550ad547f12afb7de12adb2f`.

### Refresh verification

| Gate | Result |
|---|---|
| Release native/API and SQL corpus | **557 native tests**, zero failures; **763/763 files**, 21,959 records, 39,809 cells, 2,273 cost / 1,162 name / 105 type assertions. |
| Exact query-memory and committed storage | Full four-core matrix: **245,756 measurements**, zero differences across memory, disk and disk-spill. Repeated successfully with finalized SQL actor `eedccc09` before the storage-stage follow-up. |
| Encrypted SQL | Full four-core matrix repeated with SQL actor `eedccc09`: **79,060 record measurements**, zero failures or transcript differences. |
| File interchange | Full Swift/Rust/Go/TS matrix: **2,787/2,787 phases**, all 116 fixtures plus generated encryption/attachment cases, zero failures. |
| Integrity CLI | **50 exact reports + 11 boundary probes**, zero failures. |
| Saved recovery simulations | **19/19 traces per core**, 57 transcript comparisons, **153 independently checked Swift images**, zero failures. |
| Generated recovery simulations | **176/176 traces per core** (22 profiles × seeds 1–8), **459 transcript comparisons**, **7,049 independently checked Swift images**, zero failures after the write-stage correction. The shared driver retains its 23 per-core-fault exemptions. |
| Mixed processes | **496 pairings** (31 scenarios × 4 × 4), zero failures. Supported-core preparation also passes its 279 pairings. |
| Page-service SQL | All six client/owner directions, **118,800 records**, zero failures; captured SQL actor `eedccc09` before the storage-stage follow-up. |
| Threaded stress | **20,000 snapshot checks** across five core/storage runs, zero failures; Swift memory + durable disk, Rust/Go threads and TS seeded interleaving agree on checksum `f3e75496a3111181`. |
| PostgreSQL oracle | All eight new/changed SQL probes checked byte-identically: bound SELECT/INSERT/CTE parameters, whole rows, cast names, container literals, timestamp aliases and fixed decimals. |
| Spec and adapter checks | `mise run verify`, generated snapshot check, benchmark adapter check and all 61 benchmark-report checks pass. The benchmark contract now contains 157 workloads; no new timings are claimed. |

### Reproduction and evidence

Run the opt-in tasks from the repository root. The main acceptance commands are:

```sh
mise run swift-native:test --configuration release --all-sql
mise run swift-native:query-memory --configuration release --no-build --output EMPTY_DIRECTORY
mise run swift-native:encrypted --configuration release --no-build --output EMPTY_DIRECTORY
mise run swift-native:interop --configuration release --no-build --output EMPTY_DIRECTORY
mise run swift-native:sim:sweep --configuration release --no-build --regress --output EMPTY_DIRECTORY
mise run swift-native:sim:sweep --configuration release --no-build --seeds 1..8 --output EMPTY_DIRECTORY
mise run concurrency:process
JED_PROCESS_CORES=swift-native,rust,go,node mise run swift-native:process --configuration release --no-build
mise run swift-native:service --configuration release --no-swift-build --output EMPTY_DIRECTORY
mise run swift-native:stress --configuration release --no-swift-build --output EMPTY_DIRECTORY
```

Each `EMPTY_DIRECTORY` must be distinct. `--no-build` requires the corresponding
actors to exist; the first mixed-process attempt failed because Rust/Go actors
were absent, then passed after `concurrency:process` built them. Earlier SQL,
fixture and resource-accounting failures are recorded in [PROGRESS.md](PROGRESS.md).
The final rebuild also follows review fixes to replay eligibility and leaf
validation, and a generated-simulation fix retaining the data/manifest growth
boundary. One intermediate build detected edited input files and was discarded.

The final SQL/resource/encrypted/service comparisons captured XCTest actor
`eedccc091d30b37062129e5a8b92d8cb67ca30329950eac389ddba1c7617b4b0`.
This includes cached point-read admission, the replay allowlist and leaf validation.
The subsequent pager-stage correction changes when file growth can flush body
pages; its final native suite, storage interchange and recovery/process gates use
newly captured actors. The final simulator is
`3dcc1cfd2a597d7426798dedfe3acd4d63b88991601662c100e5c7a363b8c168`,
and the final process actor is
`d989026ba46031d9b22ee9093ccb92bfa2228ac5e135509806914bd8419c0eea`.
Stress captured `c6a97879f9dd71f60c9cb01e2aa1bdc7229694abe0a92a1d1c5ea17be7412553`
before the final pager-stage correction. Each report records its own actor hashes;
earlier results are not attributed to later binaries.

The initial matrices and failed generated sweep remain archived alongside the
successful follow-ups in [the local evidence archive](results/refresh-20261112/manifest.json):
62 reports/logs/accounting TSVs, 14,368,383 bytes. The manifest SHA-256 is
`b0b2b7bdaf86ce7550b46e0c497b7da8afc35afdcea116a794826fbb5a4fdc16`. No actor binaries or database
images are copied into that local ignored evidence archive. Its source manifest
covers 1,573 source/tool/fixture files and has SHA-256
`6ce2825a161d453d099021d94ea31e3b86aa5d2e8ac316d2d6e70fd033f887ce`.

Original evidence is retained under `/tmp/swift-refresh-*`: `memory-final`,
`encrypted-final`, `service-final`, `interop-complete`, `integrity`,
`regress-complete`, `sims-complete`, `stress-final`, and the `process-complete.log`,
`release-complete.log`, `oracle.log`, `verify-final.log`, `codegen-final.log`,
`bench-adapter.log` and `bench-report.log` files.
No main-core implementation, dependency declaration, default CI inclusion or
website reference was changed. Existing benchmark results below and in
[BENCHMARKS.md](BENCHMARKS.md) describe their original v50 actors; they do not
establish performance for the v52 refresh.

## Preserved November 5–10 verification

Status: **Linux acceptance and structural-performance revalidation are complete.**
Current implementation revision: `fb34b0e8cb3d82287fbd3401e3426f04b3b86c7a`.
The original snapshot and its evidence below remain preserved at
`3db8fc2d2653475abc5e9d43049254ccd1e92387`. Semantic target revision:
`0b76dd6e9c2675b552eb8af9e820065351ffa4b3`.
Platform exercised: Ubuntu Linux x86-64, Swift 6.4.2. Apple platforms are
unverified. The package and all runners are explicitly opt-in.

This report records completed gates and their limits. The [progress log](PROGRESS.md)
preserves intermediate failures, exact reproduction details and their resolutions.
The [scope](../../spec/design/swift-native-scope.md) and
[host/tool](../../spec/design/swift-native-host-matrix.md) matrices define
acceptance; passing the ordinary SQL corpus alone does not complete them.

The durable local [evidence manifest](results/verification-preoptimization-20261106/manifest.json)
retains 50 successful reports, logs and accounting TSVs (10.86 MiB) on ext4.
It records original paths, sizes and SHA-256 values, with no actor binaries or
simulation images. Its SHA-256 is
`f5aa79e7f6e4213f7cb088a5ffdb883a1e01b9be889224c5417638f35c4a2f00`.
The ignored archive supplements this committed report; the original `/tmp`
paths below remain useful provenance references.

## Fifth follow-up revalidation (2026-11-10)

The direct key read and cached access inventory recorded in
[swift-native-performance.md](../../spec/design/swift-native-performance.md#fifth-follow-up-direct-key-reads-and-cached-access-inventories-2026-11-10)
were checked with the same gates, on top of `ec1968ab`.

| Gate | Result |
|---|---|
| Release native/API and all frozen SQL | **555 tests**, zero failures; **749/749 files**, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions. |
| New unit tests (`PreparedPointReadTests`) | The cached key read gives the rows, cost, error text and lifetime cost of the unprepared statement, including under statement and lifetime cost ceilings, memory budgets and restricted privileges, for integer and UUID keys; other shapes never take it. |
| New unit tests (`ForkedHandleTests`) | After a real `fork`, under exclusive and automatic locking, the child's resident read succeeds and its write and writable BEGIN fail `55006`; the parent is unaffected. |
| Concurrent stress, Swift only | Two core/storage runs, 8,000 snapshot checks, zero failures; final checksum `f3e75496a3111181`. |
| File interchange, Go peer only | **897/897 phases**, zero failures (diagnostic subset matrix). |
| Saved fault-simulation regressions, Swift only (debug) | All **18** frozen traces pass. |
| Encrypted SQL corpus, Swift only (debug) | **19,403/19,403** frozen record measurements, zero failures (diagnostic subset matrix). |

Not re-run: exact cross-core resource accounting, the cross-core encrypted
matrix, Rust and TypeScript interchange, generated fault-simulation sweeps,
mixed processes and the page service.

## Fourth follow-up revalidation (2026-11-10)

The scan, grouping and lookup changes recorded in
[swift-native-performance.md](../../spec/design/swift-native-performance.md#fourth-follow-up-scans-grouping-and-lookup-setup-2026-11-10)
were checked with the same gates, on top of `13db292f`.

| Gate | Result |
|---|---|
| Release native/API and all frozen SQL | **548 tests**, zero failures; **749/749 files**, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions. |
| New unit tests (`WriterStructureTests`) | `ChildList` against a plain array; leaf-at-a-time folds give the rows of row-at-a-time folds. |
| Concurrent stress, Swift only | Two core/storage runs, 8,000 snapshot checks, zero failures; final checksum `f3e75496a3111181`. |
| File interchange, Go peer only | **897/897 phases**, zero failures (diagnostic subset matrix). |
| Saved fault-simulation regressions, Swift only (debug) | All **18** frozen traces pass. |
| Encrypted SQL corpus, Swift only (debug) | **19,403/19,403** frozen record measurements, zero failures (diagnostic subset matrix). |

Not re-run: exact cross-core resource accounting, the cross-core encrypted
matrix, Rust and TypeScript interchange, generated fault-simulation sweeps,
mixed processes and the page service.

## Third follow-up revalidation (2026-11-10)

The per-statement and bulk-write changes recorded in
[swift-native-performance.md](../../spec/design/swift-native-performance.md#third-follow-up-per-statement-and-bulk-write-costs-2026-11-10)
were checked with the same subset of gates. Committed as `13db292f`.

| Gate | Result |
|---|---|
| Release native/API and all frozen SQL | **546 tests**, zero failures; **749/749 files**, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions. |
| New unit tests (`WriterStructureTests`) | `PendingKeyMap` and `RecordList` against the plain collections; batched tree edits equal unbatched ones node for node, and leave earlier snapshots untouched. |
| Concurrent stress, Swift only | Two core/storage runs, 8,000 snapshot checks, zero failures; final checksum `f3e75496a3111181`. |
| File interchange, Go peer only | **897/897 phases**, zero failures (diagnostic subset matrix). |
| Saved fault-simulation regressions, Swift only (debug) | All **18** frozen traces pass. |
| Encrypted SQL corpus, Swift only (debug) | **19,403/19,403** frozen record measurements, zero failures (diagnostic subset matrix). |

Not re-run: exact cross-core resource accounting, the cross-core encrypted
matrix, Rust and TypeScript interchange, generated fault-simulation sweeps,
mixed processes and the page service.

## Second follow-up revalidation (2026-11-09)

The copy-cost changes recorded in
[swift-native-performance.md](../../spec/design/swift-native-performance.md#second-follow-up-copy-and-dispatch-costs-2026-11-09)
were checked with a subset of the gates below. Committed as `3bea4580`.

| Gate | Result |
|---|---|
| Release native/API and all frozen SQL | **543 tests**, zero failures; **749/749 files**, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions. |
| Concurrent stress, Swift only | Two core/storage runs, 8,000 snapshot checks, zero failures; final checksum `f3e75496a3111181`. |
| File interchange, Go peer only | **897/897 phases**, zero failures (diagnostic subset matrix). |

Not re-run: exact cross-core resource accounting, encrypted SQL, Rust and
TypeScript interchange, saved and generated fault simulations, mixed processes
and page-service SQL. The tables below describe `fb34b0e8`, not this source.

## Structural follow-up acceptance

The explicitly authorized follow-up changes value representation, scan and
aggregate execution, immutable dirty leaves, and prepared-query ownership.
It changes no shared fixture, logical accounting rule, file format or dependency.
The production source checkpoint is local-only `fb34b0e8cb3d82287fbd3401e3426f04b3b86c7a`.
Performance evidence and its subset limits are separate in [BENCHMARKS.md](BENCHMARKS.md).

Evidence root: `results/architecture-20261106/verification-final`. Its compact
`manifest.json` covers 2,093 report/log/accounting/source-identity files; SHA-256
`8b11c003440238e3a704f3e6c5060371e95b37807fe35e958424c70b92b05080`.
Captured executables, resource bundles and emitted images remain in the gate
directories but are outside this compact manifest. The source patch, added
files and 1,490 source/fixture/tool hashes record the precommit worktree used
for these builds. Committing it did not change production source.

| Gate | Result | Evidence relative to this root |
|---|---|---|
| Release native/API and all frozen SQL | **543 tests**, zero failures; **749/749 files**, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions and five host actions. Zero omitted files, blocked adapters, aborted host actions or auto-mode exclusions. | `native-all749.log` |
| Exact resource accounting | All four cores × memory/disk/disk-spill; **241,412 measurements**, zero discrepancies. The diagnostic ceiling remains 1 TiB, not a physical heap guarantee. | `v04/report.json` |
| Encrypted SQL | Four cores, 662 applicable files and 19,403 records each; **77,612 records**, zero discrepancies. Frozen and postbaseline exclusions remain explicit. | `encrypted/report.json` |
| File interchange | All 112 ordinary frozen images plus generated cases; **2,691/2,691 phases**, zero failures. | `interchange/report.json` |
| Saved fault simulations | All 18 traces in four cores, 54 transcript comparisons and 153 independent Swift image checks; zero failures/exemptions. | `simulation-saved/summary.json` |
| Generated fault simulations | 22 profiles × eight seeds; **176 traces per core**, 459 transcript comparisons, **7,049 independent Swift image checks**, zero failures. The original 23 per-core-fault exemptions remain explicit. | `simulation-generated/summary.json` |
| Mixed processes | **496/496** pairings plus both plaintext/encrypted Swift-client/Rust-owner streams pass. | `process-driver.log`, `rust-stream-driver.log` |
| Concurrent stress | Five core/storage runs, **20,000 snapshot invariants**, 5,000 writer transactions; identical final checksum `f3e75496a3111181`. Correctness only, not timing evidence. | `stress/report.json` |
| Page-service SQL | Complete six-direction matrix, **116,628 records**, zero failures with freshly built supported adapters. | `service-fresh-peers/report.json` |
| Repository spec/code generation | All checks pass; default tasks remain independent of Swift. | `repository-verify.log` |

Commands, all through `mise run`: `swift-native:test --configuration release
--all-sql --trace-sql`; `swift-native:query-memory`, `swift-native:encrypted`,
`swift-native:interop`, and both forms of `swift-native:sim:sweep` use
`--configuration release --no-build`, with `--regress` or `--seeds 1..8` for
simulations. Process checks use `JED_PROCESS_CORES=swift-native,rust,go,node`,
then `JED_PROCESS_CORES=swift-native JED_PROCESS_FILTER=_stream` with
`--pages-owner rust`. Stress uses `--configuration release --no-swift-build`;
the successful full service refresh uses those same flags. Each report retains
its output paths and actor identities; driver logs preserve invocation details.

The first service run with `--no-build` **failed** and is retained in `service/`.
Only Go-client/Swift-owner failed: a reused Go adapter lacked the already
committed `a71c0662` GiST-loader staging correction. Disassembly, old/fresh
binary hashes and the exact record-8/25-unrun-record diagnosis are retained in
`stale-go-audit.txt`. The rebuilt-Go probe in `service-fresh-go-probe/`, followed
by the complete rebuilt-peer matrix, passed against the **unchanged Swift owner**.
No fixture or Swift fix was used to make the retry pass.

The release XCTest actor is
`3bed91b6345d597308d2101c385fd615e6fbcb8b7cbc5832a8d4c758200c30bd`,
with unchanged resource identity
`0568c671be49ea6e8e3ff902f41b48a110b612ab428fd105a8bbd67cabb5ba10`.
The separate production build completes in 183.73 seconds. Its compiler
descriptions confirm `-O` and whole-module optimization without testability,
sanitizers or library evolution. Production actors:

| Actor | SHA-256 |
|---|---|
| Benchmark | `5bc33bffebd2064a393e0f8a8acecd5c3792d4ef8affeeccb64fb2f6575d4c6d` |
| Process/page owner | `6e75981e14c5a19c7958c021828d6dc2008297180f6b2a6cb288f27b87424dc2` |
| Simulation | `abc854fe6fb1b72fb424fab0a13bab7b5a1b5715c3dbef19f51a5625aa4a4bbf` |
| Interchange | `a8dc02326367c6191328b886ee93da48f42053865edfcf42744ad88dc9e9a445` |
| Stress | `c62de8ea6b2546139db13e1a46c3811f5bbe254273ca25d89cc92cefd061a093` |

These gates refresh the affected execution, resource, storage, ownership and
process paths. Earlier CLI PTY, debug-build, oracle and default-CI results below
retain their original actors and dates; they are not claimed as reruns of this
source. Apple platforms remain unverified.

## Original postoptimization acceptance

Optimized implementation: `3db8fc2d2653475abc5e9d43049254ccd1e92387`.
The complete release benchmark comparison and its limits are recorded separately
in [BENCHMARKS.md](BENCHMARKS.md). Source labels do not replace the actor identities
below, and earlier successful actors are not credited with testing later edits.

Durable compact archive: `/home/jack/dev/jed/impl/swift-native/results/verification-postoptimization-20261106`. It contains 56 evidence/metadata files plus `manifest.json`, totaling 9,588,305 bytes. Manifest SHA-256: `2be0039648767a32276d6a5675f1ca160994e9f6bcd3cc2ca32c9f60a60d4762`.

| Optimized gate | Verified result | Retained evidence within archive |
|---|---|---|
| Complete release native/API and frozen SQL | 515 tests, zero failures. All 749 frozen SQL files completed: 21,597 records, 39,148 result cells, 2,271 cost / 1,154 name / 100 type assertions, five host actions. Zero omitted files, SQL failures, adapter blocks, failed host-action aborts, or storage-mode exclusions in auto mode. | `native/release-all749.log` |
| V04 query-memory accounting | All 12 core/mode runs passed across Swift/Rust/Go/TS and memory/disk/disk-spill. 241,412 exact record measurements; zero discrepancies. The diagnostic account ceiling is 1,099,511,627,776 bytes; this measures the shared peak schedule and does not claim a physical heap bound. Exact mode membership and authored exclusions remain in report/logs. | `v04/report.json`, `v04/swift-actor.json`, `v04/full-release.log`, all 12 core/mode logs |
| Encrypted SQL, socket-enabled retry | All four cores passed 662 applicable files and 19,403 records each: 77,612 total record measurements, 2,755 expected output records per core, zero discrepancies. Frozen disk exclusions and four explicitly excluded postbaseline comparison files remain visible. | `encrypted/socket-retry/report.json`, `swift-actor.json`, `full.log`, four core logs |
| Full interchange | All 112 frozen ordinary images plus generated interchange cases across three supported peers; all 2,691 expected phases accepted, zero failures. Uses real independent Swift/Rust/Go/TS host actors. | `interchange/report.json`, `actors.json`, `expected-phases.json`, `inventory.json`, `full.log` |
| Saved simulation regressions | All 18 saved traces passed in each of four cores; 54 transcript comparisons, 153 independently checked Swift images, 612 emitted images overall, zero failures and no per-core fault-comparison exemptions. | `simulation-saved/summary.json`, `manifest.json`, `traces.list`, per-core result/stdout/stderr logs and full driver log |

The first encrypted attempt is deliberately preserved as a failure in `encrypted/initial-failure/`. Swift completed its 19,403 records, but supported-peer Unix-socket endpoint creation was denied by the sandbox. Its full report retains 76,731 reported failure entries, including derived missing-record/output failures. Do not describe that attempt as passed or suppress its report. The unchanged retry with required local socket permission is the successful encrypted evidence above.

### Actor and source provenance

| Capture | Recorded identity |
|---|---|
| V04 release XCTest executable | SHA-256 `8a6ab03b598c31d73c14a3468cdf9ca047d1329f809af22671f889cb8f44e56e` |
| V04 / both encrypted attempts' resource bundle identity | SHA-256 `0568c671be49ea6e8e3ff902f41b48a110b612ab428fd105a8bbd67cabb5ba10` |
| Encrypted initial/retry XCTest | Same executable digest as V04; original capture manifests retained separately |
| Swift interchange actor | SHA-256 `ec9513a36dadf6faa5e11072132cb1522c957488c0d79b43443a4281fde068d2` |
| Swift saved-simulation actor | SHA-256 `b700af5d38441fb611eb6f463dfe19b94b53ad89cef0e00a8e18c7d05a420e12` |

`actor-identities.json` also retains the supported interchange and simulation command/actor identities, and the saved simulation's supported-source hashes. The original V04/encrypted manifests retain every resource-file hash. The native test log itself does not embed an executable digest; the subsequent immutable XCTest captures identify the release test binary from that build. Do not invent a native-log hash attestation it did not record, or substitute a digest from a later build.

`source-identity.json` identifies the optimization and docs-only checkpoint, the archive's observed HEAD, and the frozen contract revision `0b76dd6e9c2675b552eb8af9e820065351ffa4b3`. Actor identity and observed source identity are distinct evidence. The archive copies small reports/logs with pre-copy/post-copy SHA equality; its manifest hashes every copied/generated evidence file. No engine, fixture expectation, or tracked documentation was changed to produce this archive.


### Interactive CLI verification

The current release CLI also passed correct, wrong and empty passphrase PTY
probes: actual ECHO disabled at the live prompt, no entered phrase echoed, full
terminal settings restored and child processes reaped in all three cases. The
correct phrase produced an integrity report with no findings (six pages, five
rows; unavailable host function `hosted_geo` explicitly skipped); wrong and empty
phrases produced the expected exit-1 errors. Database copies remained unchanged.
See [the PTY report](results/cli-pty-postoptimization-20261106/verified/report.json)
and [integrity acceptance](Tools/INTEGRITY_PLAN.md). CLI SHA-256:
`887b902725495e796643f4f19cf31406f3aeea8ce1fa1fc9c212c27c59d3588f`.
The initial Ruby `echo?` false positives are preserved; the corrected probe
observes the actual ECHO bit and required no CLI source change.

### Coverage of the optimization

The five production-file changes retain packed leaf positions, remove intermediate
byte copies and use the existing fixed-cell aggregate accumulators and accounting
schedule. Full native/SQL, three-mode accounting, encrypted comparison, interchange
and saved fault regressions revalidate those affected read/decoder/accounting paths.
The earlier mixed-process 496-case matrix plus two Rust-serving streams, generated
22-profile/176-trace simulation sweep, six-direction service SQL and concurrent
stress remain preoptimization evidence. No protocol or write-policy change is part
of the optimization; those earlier results are retained with their original actors.
Independent reviews covered the storage lifetime and resource boundaries; the
integrated gates above provide execution evidence beyond those reviews.

## Preoptimization acceptance and integration history

These dated gates retain their original actor identities. The later optimized
checks above supersede their affected-path refresh requirements.

| Gate | Command | Result and evidence |
|---|---|---|
| Ordinary frozen SQL and native suite | `mise run swift-native:test --all-sql --trace-sql` | Fifth run: 749/749 files, 21,597 records, 39,148 cells, 2,271 cost / 1,154 name / 100 type assertions; 484 native tests; zero failures or adapter omissions. `/tmp/jed-swift-native-all749-all-host-fifth.log`. At that checkpoint, later accounting changes required fresh integration; the subsequent release and exact-account gates below completed it. |
| Release ordinary/native | `mise run swift-native:test --configuration release --all-sql --trace-sql` | Final preoptimization run: **509 native tests and all 749 frozen files / 21,597 records / 39,148 cells / 2,271 cost / 1,154 name / 100 type assertions pass**, zero blocked/aborted files and five host actions. `/tmp/jed-swift-native-release-all749-eof-fourth.log`. Prior first/view-second/handoff-third logs preserve the resolved six handoff/client assertions and asynchronous EOF-observation test race. This is correctness evidence, not a performance measurement. |
| Handoff admission integration | `mise run swift-native:test --filter 'PageServiceAutomaticTests\|PageServiceClientTests\|PageServiceRoleTests\|PageServiceWireTests\|PostbaselineSQLTests\|SimServiceBoundaryTests'` | 21 debug native tests pass, including the new delayed-worker/canceled-request ordering regression and memory/disk view and GiST regressions. `/tmp/jed-swift-native-handoff-admission-debug-first.log`. |
| Final diagnostic/storage follow-up | `mise run swift-native:test --sql-files … --filter …` | 42 native tests and 78 SQL records pass: 407 shared diagnostic fixtures, 10 object cases, 20 runtime probes, four RETURNING ordering cases, GIN serialization atomicity and the unchanged depth boundary. `/tmp/jed-swift-native-diagnostics-final.log`. |
| View FROM-producer integration | `mise run swift-native:test --sql-files … --filter …` | 14 native tests, five frozen view/depth files with 301 records / 231 cells / 20 names; the new shared 41-record / 23-cell regression passes in both memory and disk modes. PostgreSQL regenerates it byte-identically and all three supported actors pass. `/tmp/jed-swift-native-view-producers-retry.log`, `/tmp/jed-view-srf-gap/peer-exact-report.json`. |
| Accounting/storage integration | `mise run swift-native:test --sql-files … --filter …` | 29 complete SQL files, 1,056 records, 1,592 cells and 71 native tests pass. Exact full selection and command are retained in `/tmp/jed-swift-native-accounting-integration-first.log`; this includes pending-index serialization, Q4 compaction and attached catalog checks. |
| Second accounting integration | `mise run swift-native:test --sql-files … --filter …` | 34 complete SQL files, 1,463 records, 4,074 cells and 32 native tests pass. `/tmp/jed-swift-native-accounting-integration-second.log`. Later collation/window and planner fixes were subsequently covered by the complete release and exact-account gates. |
| Third accounting integration | `mise run swift-native:test --sql-files … --filter …` | 42 complete SQL files, 1,781 records, 4,364 cells, 268 cost assertions and 54 native tests pass. `/tmp/jed-swift-native-accounting-integration-third-retry2.log`. Captured actor `2087236c…` was an intermediate checkpoint; the later corrected complete accounting matrix is listed below. |
| Public integrity | `mise run swift-native:test --filter …` | 21 integrated native tests, 24 damaged images through 50 exact report probes, 112 ordinary files; an additional plaintext/encrypted real-socket API test passes snapshot/pin/role-loss behavior. `/tmp/jed-swift-native-integrity-second.log`, `/tmp/jed-swift-native-integrity-sockets-retry.log`. CLI also passes all 50 frozen reports plus 11 boundary probes; `/tmp/jed-swift-integrity-cli-20261106-675919-qw5gej/report.json`. |
| Forced TEMP spill | `mise run swift-native:spill --no-build --temp` | Release refresh: 28 files, 1,255 records, 571 cells, 23 cost assertions; 26 native scratch files, zero failures. `/tmp/jed-swift-native-temp-spill-full-second.log` (with `--configuration release`). |
| Exact resource accounting | `mise run swift-native:query-memory --configuration release --no-build` | **241,412 measurements, zero failures, complete four-core/three-mode matrix**: 21,477 memory records per core and 19,438 disk plus 19,438 disk-spill records per core, exact peaks and committed storage. `/tmp/jed-swift-query-memory-20261106-1996511-bxwolu/report.json`, XCTest `944718bb…`, resource digest `0568c671…`. Prior 376 GiST-load differences are resolved by the shared correction; failed and interrupted attempts remain documented in PROGRESS and BASELINE_FINDINGS. |
| Public embedding examples | `mise run swift-native:examples` | In-memory prepared binding/transaction/typed cursor; durable committed row survives close/reopen; canceled pull reports 57014 and a later query succeeds. `/tmp/jed-swift-native-examples-first.log`. |
| Full encrypted comparison | `mise run swift-native:encrypted --no-build` | Refreshed all four cores: 77,612 records, all required file/record/cost/EXPLAIN outputs present and equal, zero failures. `/tmp/jed-swift-encrypted-corpus-20261106-939870-6kf73i/report.json`, actor `b7d500a9…`. Original adapter-failure and strict recheck evidence remain preserved. |
| Full six-direction service comparison | `mise run swift-native:service --no-build` | Refreshed Swift client with Rust/Go/TS owners and each peer client with Swift owner: 116,628 records, zero failures. `/tmp/jed-swift-native-service-full-second.log`, `/tmp/jed-swift-service-corpus-20261106-1040687-2wheah/report.json`. Captured XCTest `d292c9b4…` predates the handoff correction, covered subsequently by targeted tests and the completed mixed-process refresh listed below. |
| Full file interchange | `mise run swift-native:interop --no-build` | Refreshed all 112 frozen images, all three supported peers, both writer orders and generated plaintext/key/passphrase/attachment cases: 2,691/2,691 phases, zero failures. `/tmp/jed-swift-interchange-20261106-996175-9832xa/report.json`. This excludes the separately required 24 integrity image/report fixtures. |
| Layer 3 concurrent stress | `mise run swift-native:stress` | Five complete core/storage runs; 20,000 snapshot invariants and 5,000 writer transactions; exact final checksum `f3e75496a3111181` everywhere. Swift uses 12 real threads in memory and durable-file modes with reopen, Rust threads, Go race detector, TS seeded interleaving. `/tmp/jed-swift-stress-20261106-19-vqyx3y/report.json`. Correctness evidence, not a performance comparison. |
| Simulation profile sweep | `mise run swift-native:sim:sweep --seeds 1..8 --no-build --configuration release` | Current release refresh: 22 profiles, 176 traces per core, 459 transcript comparisons, 7,049 independently checked Swift images, zero failures; all 23 frozen per-core-fault exemptions remain explicit. `/tmp/jed-swift-sim-sweep-20261106-2104641-awof5y/summary.json`, actor `27977eaa…`. |
| Structured diagnostics | `mise run swift-native:test --filter …` | All 61 Detail, 346 Position/Hint and 10 object-field cases pass; corrected runtime suite passes 20 probes. `/tmp/jed-swift-native-diagnostics-complete-first.log`, `/tmp/jed-swift-native-runtime-diagnostics-retry.log`. The four-case RETURNING-order follow-up passed in the final diagnostic gate listed above. |
| Refreshed mixed process | `JED_PROCESS_CORES=swift-native,rust,go,node mise run swift-native:process --no-build --configuration release` | 31 scenarios × 16 ordered pairs = **496/496 pass** on the current release actor `8265ffa8…`; canonical peer hashes remain unchanged. `/tmp/jed-swift-native-process-mixed-release-final.log`. |
| Swift client / Rust remote pages | `JED_PROCESS_CORES=swift-native JED_PROCESS_FILTER=_stream mise run swift-native:process --no-build --configuration release --pages-owner rust` | Both frozen plaintext/encrypted stream scenarios pass, 2/2. Swift release actor `8265ffa8…`, captured Rust pages actor `e909fdfd…`. `/tmp/jed-swift-native-process-rust-stream.log`. This closes the separate serving-role requirement while retaining the broader Swift-server matrix. |
| Refreshed saved simulations | `mise run swift-native:sim:sweep --no-build --configuration release --regress` | All 18 saved traces in four cores, 54 transcript comparisons and 153 independently checked Swift images, zero failures or exemptions; actor `27977eaa…`. `/tmp/jed-swift-sim-sweep-20261106-2057112-ozakk7/summary.json`, `/tmp/jed-swift-native-sim-regress-release-final.log`. |
| Relevant PostgreSQL oracle | `mise run corpus:check spec/conformance/suites/expr/short_circuit.test` and `… subquery/correlated.test` | Both regenerate byte-identically against the checkout’s declared oracle profile. `/tmp/jed-swift-native-oracle-short-circuit.log`, `/tmp/jed-swift-native-oracle-correlated.log`. |
| Repository verification | `mise run verify` | All 17 spec/code-generation checks passed. `/tmp/jed-swift-default-verify-final.log`. |
| Default repository CI | `mise run ci` | Latest run passes all 18/18 steps after the shared GiST correction and canonical Rust artifact repair, including supported-core semantics, all unit/process/simulation/browser checks, generators and formatting/lint. `/tmp/jed-swift-native-default-ci-gist-canonical-retry.log`, 137.9 seconds. Earlier formatting/cached-manifest failures remain preserved. |

The fifth-run actor is SHA-256
`02d0b80e6a83938b44641601838dda4c0342a4521175bf4a23952f03e0cae999`.
The accounting-integration actor is
`f232355dcc75f65b6dbe3a6bbf67ac66e892f30d62fff993c5c186eec0c058f4`.
Both used frozen resource digest
`5834cf5c6274f1f8bd23b191fa18ac4e2a78e19654a6a9283277c0b7368eedb6`.
The acceptance runners capture immutable executables and resource bundles;
subsequent source edits cannot alter a running comparison.

## Coverage and limits

All required Linux behavior in the recorded scope and host/tool matrices is
implemented and verified. The original `3db8fc2` snapshot's complete 143-workload,
four-core, three-round release baseline and after run passed their logical
comparisons. The structural follow-up uses separate diagnostic performance
subsets; [BENCHMARKS.md](BENCHMARKS.md) records their membership, measurements
and limits without extending them into a new whole-suite or parity claim.
This is a finite experimental acceptance record, not exhaustive fault coverage,
cryptographic certification, or a whole-engine physical memory guarantee.

Apple platforms remain unbuilt and untested. The snapshot is opt-in and frozen;
normal CI, tests, benchmarks and website artifacts do not depend on Swift.
Promotion and native-versus-wrapped production delivery require separate decisions.
All experiment commits are local-only on `codex/swift-native-experiment`; no
master merge, push or package publication is part of this delivery.

No implementation omission is classified as an authorized exclusion. The
frozen corpus's declared storage-mode exclusions and documented fixture-host
exceptions remain explicit in each runner's report. New dependencies, website
integration, promotion, package publication and merging to master are outside
this experiment's delivery.
