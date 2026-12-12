# C# experiment — verification history

## Partial refresh on 2026-12-12

The current target is `75c6c26feb7ad87d8a5d0203b30035b9d6f80ca8` (format **v91**).
Source SHA-256 for the default Release JIT build on Linux x86-64 with .NET SDK 11.0.100
is `3edf3080dff87147afa128d286c2f6afffa5e313507463f94482fe8aeee15c55`.
`csharp-native:inventory` counted 1,055 SQL files, 35 process scenarios and 33 saved
simulation regressions. `csharp-native:codegen --check` verified all 15 catalogs.

| Focused SQL run | Selected files | Passing files | Records in passing files | Failed files | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 132 | 106 | 3,781 | 26 | 0 |
| Reopened plain file | 39 | 37 | 1,164 | 0 | 2 |
| Reopened encrypted file | 39 | 37 | 1,164 | 0 | 2 |

The memory run included all 22 files changed since `f4763153c`. Fourteen passed
(489 records). The eight failures were `ddl/domain_output`, `introspection/domain_output`,
`json/domain_record`, `query/distinct_on_explain`, `query/distinct_on_streaming`,
`subquery/array`, `types/domain_record_jed` and `types/host_aggregate_overloads_jed`.
The other 18 failures involve SQL definitions, host aggregates, host windows and
GiST nearest-neighbor queries. The last full memory run is recorded under `690fcb62e`.

The `csharp-native:conformance --match` patterns below select the memory run and
the reopened runs respectively.

```text
{*domain*,*aggregate*,*host_context*,*host_gist*,*json_table*,*array*,*character_input*,*jsonpath*,*record*,*composite*,*gin_container*,*window*,*array_bounds*,*enum*,*star_argument*,*domain_cast*,*scalar_from*,ordered_set,domain_cast,domain_output,decimal_cost,star_argument,jed_types,domain_record,json_table_columns,jsonpath_column,distinct_on_explain,distinct_on_streaming,gin_container_elements_explain,scalar_from,array,array_bounds,composite,domain_record_jed,enum,host_aggregate_jed,host_aggregate_overloads_jed,record_comparison}.test
{jsonpath_column,scalar_from,array_bounds,record_comparison,enum,jed_types,json_table_columns,domain_cast,star_argument,host_aggregate_jed,character_input,statistics_time,explain_dml_params,*host_gist_predicate*,*host_component_order*,*host_gist_join*,*gist_edit*,*gist_exclu*,gist_expression*,*inet_exclu*,*named_gist*,*class_lanes*,*host_context*,host_operator_facts*,host_inet_gist*,*gin_container_elements*,*row_valued*,*implicit_cast_index*}.test
```

`csharp-native:encoding --prepare-only` refreshed eight fixture inputs and
`csharp-native:test --no-build` passed. It includes malformed, non-UTF-8 and over-depth
stored jsonpath checks, byte preservation, 146 exact plaintext catalog round trips and
164 plaintext recovery cases. `csharp-native:process --no-build` passed 34 of 35 C#
actor scenarios. Step 2 of `persisted_bindings.process.toml` failed on `CREATE FUNCTION`
with `42601`. Full SQL runs, encrypted transcript comparison, simulation
sweeps, NativeAOT, Runtime Async variants and benchmarks were not rerun at this pin.

## Interim verification on 2026-12-12

The previous target was `f4763153c999cbf232d3f099ed47c95278fa9274` (format **v91**).
The default Release JIT on Linux x86-64, SDK 11.0.100, built source SHA-256
`7add9f5de49b8e2f89163221c862066b19d69e3ba41be6c11bf259269f97b7cc`.
`csharp-native:codegen --check` verified all 15 catalogs. `csharp-native:inventory`
counted 1,046 SQL files, 35 process scenarios and 33 saved simulation regressions.

| Focused SQL run | Selected files | Passing files | Records in passing files | Failed files | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 71 | 68 | 2,257 | 3 | 0 |
| Reopened plain file | 28 | 26 | 766 | 0 | 2 |
| Reopened encrypted file | 28 | 26 | 766 | 0 | 2 |

The memory selection used `csharp-native:conformance --match` with this pattern.

```text
{view_overloads_jed,explain_dml_params,statistics_time,character_input,*bpchar*,*varchar*,*composite*,*alter*,*default*,*typmod*,*explain*param*}.test
```

The four new files are included. `types/character_input`, `params/explain_dml_params`
and `query/statistics_time` passed. `ddl/view_overloads_jed` still fails on
`CREATE AGGREGATE`. The other two failures are `types/host_text_typmod_jed` and
`types/host_typmod_input_jed`. Reopened runs added the three passing new files to
the previous revision's reopened selection below. The full SQL run below predates
this repin and the character length changes.

`csharp-native:encoding --prepare-only` refreshed eight pinned test inputs.
`csharp-native:test --no-build` then passed, including 146 exact catalog round trips
and 164 plaintext recovery fixtures. `csharp-native:process --no-build` passed 34 of
35 C# actor scenarios. `persisted_bindings.process.toml` again failed on the initial
`CREATE FUNCTION` with `42601`.

## Earlier v91 verification on 2026-12-12

Target `690fcb62e06ab32b0347fc5676ea62e0fdcd48f7` uses **format v91**.
All checks used Linux x86-64 and the default Release JIT build with .NET SDK 11.0.100.
The SQL and host runs used source SHA-256
`43b00267262d34b586ba41676fd4dc08db818ac2b2e5be6c2ee28eb11f213fa3`.
Updating the process runner's scenario count changed the source digest to
`75436a05232eb86cad7298db1d5837392905e04903c50836e5c93a58434f1c3d`.
The rebuilt engine and actor DLLs matched the captured SQL build byte for byte.

| SQL run | Selected files | Passing files | Records in passing files | Failed files | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory, all | 1,042 | 989 | 28,956 | 50 | 3 |
| Reopened plain file, focused | 25 | 23 | 708 | 0 | 2 |
| Reopened encrypted file, focused | 25 | 23 | 708 | 0 | 2 |

The 50 failures comprised 21 DDL files, one expression file, five query files,
four resource files and 19 type files. They cover SQL definitions and bindings,
host registrations and modifiers, GiST nearest-neighbor planning, host GIN, planner
estimates and aggregate, ordered-set, set-returning and window functions.
Of the 922 v75 paths, 919 passed, two declared a memory mode exclusion and
`types/host_builtin_cast_jed.test` had been removed from the shared corpus.

The reopened runs used the same `csharp-native:conformance --match` pattern in both modes.

```text
{*host_gist_predicate*,*host_component_order*,*host_gist_join*,*gist_edit*,*gist_exclu*,gist_expression*,*inet_exclu*,*named_gist*,*class_lanes*,*host_context*,host_operator_facts*,host_inet_gist*,*gin_container_elements*,*row_valued*,*implicit_cast_index*}.test
```

- `csharp-native:codegen --check` verified 15 catalogs. `csharp-native:inventory` counted
  1,042 SQL files, 35 process scenarios and 33 saved simulation regressions.
- `csharp-native:test` passed. It covered recovery for 164 plaintext fixtures, exact catalog
  entry round trips for 146 fixtures, the four GiST index goldens, encrypted recovery,
  rekey and rename-failure recovery, host component scopes and the remaining host checks.
- `csharp-native:process` passed 34 of 35 scenarios with C# actors. In
  `persisted_bindings.process.toml`, step 2 requires `CREATE FUNCTION` and fails with `42601`.
- Full reopened-file runs, independent transcript comparison, other process pairings,
  simulation sweeps, NativeAOT, Runtime Async variants and benchmarks were not rerun.

## Sync to master — 2026-12-08

Semantic baseline: `6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f`, format **v75**. Source SHA-256
(`csharp-native:build` digest): `4a534d10184e59aa097bd9b9ab6e8e29255c56729b0957a072b4333c1b9c6783`.
Default Release JIT only; every corpus gate below ran `conformance --all` against a captured copy
of that build. Linux x86-64, .NET SDK 11.0.100.

| Storage mode | Selected files | Passing files | Records | Failures | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 922 | 920 | 27,455 | 0 | 2 |
| Reopened plain file | 922 | 812 | 24,895 | 0 | 110 |
| Reopened encrypted file | 922 | 811 | 24,860 | 0 | 111 |

- `conformance-peer`: independent pinned Go matches all **811 encrypted files and 3,575
  cost/EXPLAIN events**, 0 mismatches.
- `csharp-native:test`: every check group passes. The groups include every shared v75 fixture
  (decode and re-encode, the host-type goldens resolved against the inet and layouts extensions).
  They also include the new change-notification checks, which mirror
  `impl/rust/tests/change_notifications.rs`, and the new `host-unavailable` checks for
  host-types.md §9. Those mirror Rust's reopen-verdict, version, layout and attached-file tests and
  Go's typmod case, and add a custom-key `ANALYZE` facts case. The facts case fails if the unkeyed
  read is disabled. The integrity-check skips that the Rust tests assert are not mirrored, because C#
  has no integrity-check API. The encoding fixture JSON was regenerated
  (`csharp-native:encoding --prepare-only`) after the repin.
- `codegen --check`: every catalog matches.
- `csharp-native:process`: all **34** scenarios pass with C# actors, including
  `change_notifications.process.toml` and `backup.process.toml`'s re-pinned image counts.
- `simulation-sweep --regress`: all **26** saved traces match pinned Go exactly.
- `simulation-sweep --profile all --seeds 1`: all **22** generated traces pass (19 exact against
  pinned Go, 3 intrinsic). This sweep found three bugs that the corpus did not, all fixed: the image
  checker opened files without the inet and layouts extensions; a store through a host cast skipped
  the cast's charge for a NULL `UPDATE SET` or `INSERT VALUES` value, though Go's STRICT call node
  charges it (an `INSERT … SELECT` store still skips NULLs); and ANALYZE scanned virtual columns.
- **An unexplained abort.** One memory-mode run of an earlier source in this sync was killed by SIGABRT after
  175 files, with no runtime message and nothing on stderr. Two reruns, one with .NET crash reports
  and minidumps enabled, completed with the same counts and left no dump; the final source's memory run also completed. The cause is not known.
  It is recorded here rather than counted as a flake fixed.

NativeAOT and Runtime Async variants, Rust/Node process pairings, and the benchmarks were not rerun
for this sync.

## Sync to master — 2026-12-01

Semantic baseline: `637bd3e7a701fcc4f571cc24b39ac6198af14d36` (master with the
`index_fetch` cost unit, histogram interpolation, the BETWEEN conjunct-order files and
the every-clause subquery fold), format **v56**. Source SHA-256 (`csharp-native:build`
digest): `da3445a581cabeebb3e66ef930dae8fd0a32a4607e46eea5d0d1eefa3d4a34bf`. Default
Release JIT only; the corpus gates below ran `conformance --all` against one captured
copy of that build. Linux x86-64, .NET SDK 11.0.100.

| Storage mode | Selected files | Passing files | Records | Failures | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 782 | 780 | 22,589 | 0 | 2 |
| Reopened plain file | 782 | 693 | 20,400 | 0 | 89 |
| Reopened encrypted file | 782 | 692 | 20,365 | 0 | 90 |

Independent pinned Go matches all **692 encrypted files and 2,892 cost/EXPLAIN
events**. At this source `csharp-native:test` passes all 66 check groups and
`codegen --check` verifies all 14 catalogs. The last two ports (histogram
interpolation, the every-clause subquery fold) are planner/estimator/executor-cost
changes only; the simulation and process gates below were last run at the
`cc38ecbc0` tree (source `43a9ce92…`, same storage code) and not rerun. At
`26998b644` the three modes passed 779 / 692 / 691 of 781 files.

Earlier steps of this sync, for the record: before it the 2026-11-13 core passed 686
(memory; 91 failed, 20,269 records) and 621 (file; 69 failed, 18,211 records) of the
779 files of `6b2ffb613`; the synced core then passed 777 / 690 / 689. Moving to
`cc38ecbc0` failed 77 memory files until `index_fetch` was implemented, after which
the same three modes passed 777 / 690 / 689 files (22,500 / 20,311 / 20,276 records;
Go matched 689 files and 2,831 events). The BETWEEN files ran as supplements on top
of it (`e78b0983f`) before they reached master.

- **Host suite** (at `cc38ecbc0` and again at the final source): all 66 check groups, including every
  shared v56 plaintext/encrypted fixture (catalog entries re-encode byte for byte,
  catalog leaves and kind-6 leaves re-encode, 28 complete from-scratch images, the
  `multiway_split.jed` leaves rebuilt from its v54 recipe, backups, rekey and
  compaction goldens). At the `6b2ffb613` source the other 14 check cases (native
  API, query optimization, packed overwrite, incremental reclaim, v53 storage,
  encoding, maintenance, rekey, spill operators, crypto, environment host, host
  functions, simulation host, page service) passed. `codegen --check` verifies all
  14 catalogs.
- **Fault simulation:** all 20 saved regressions and all 66 generated traces
  (22 profiles, seeds 1–3: 57 exact peer comparisons and 9 intrinsic checks) pass
  against pinned Go. `stabilization-1` needed the rule Go's `demoteCleanLeaves`
  follows (found by the Java sync): after a commit, a single-leaf root that still
  references an existing overflow chain is taken as written, so a later rewrite keeps
  every chain; a root of resident values stays resident and rewrites its chains.
  Keeping chains unconditionally had broken `growth-3`, `large-values-1`,
  `reuse-under-pins-1..3` and `service-attachments-3`; all pass with this rule.
- **Process corpus:** all 32 scenarios pass in every pairing of C# with pinned Go (128 cases) and with pinned Rust (128 cases, its C#/C# pairings repeated), both peers built offline from the pinned revision.
- **Not rerun:** NativeAOT and runtime-async variants (their AOT restore needs
  packages this sync did not download), Node process pairings (no installed
  `node_modules` in this checkout), the threaded stress task, and every benchmark.
  BENCHMARKS.md describes older sources only.

## Refreshed experiment acceptance — 2026-11-13

Semantic baseline: `6b2355d98a7fd3738c60474779d1d63548f350dc`, format **v53**.
Final capture23 source SHA-256:
`6f0da47cc73888be3557572ea523a52e80d8c64a131fad80e4a95943c7073bf3`.
The [451-input manifest](verification/refresh-source.json) covers handwritten and
generated C#, projects, dependency locks, all opt-in task scripts, baseline facts
and configured supplements. Documentation and evidence files are outside that
source digest. This remains an opt-in Linux x86-64/.NET 11 experiment.

All four Release configurations—default/runtime-async JIT and default/runtime-async
NativeAOT—pass their complete host suites and the following complete inventories.
AOT uses SDK-default instructions and `OptimizationPreference=Speed`.
Actor, dependency and log hashes, build settings and threaded results are in
[refresh-engine.json](verification/refresh-engine.json).
Rebasing the local change onto the named supported-core revision leaves all 451
source inputs unchanged; repository verification and C# codegen checks pass again.

| Storage mode | Selected files | Passing files | Records | Failures | Declared mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 766 | 764 | 22,020 | 0 | 2 |
| Reopened plain file | 766 | 679 | 19,857 | 0 | 87 |
| Reopened encrypted file | 766 | 678 | 19,822 | 0 | 88 |

**All 766 distinct files pass across their applicable storage modes**; none is
excluded everywhere. The inventory contains 764 pinned files and two additional
shared regressions: nine aggregate-expression records and 12 numeric-coercion
records. The scalar supplement is already pinned and counted once. Across four
configurations these are **12 complete inventories and 246,796 passing records**.
All four encrypted cost/EXPLAIN transcripts are byte-identical, SHA-256
`75a88653d7fc5f5acc32df26fa7cfdbfc0c5e602ba284ec1d9c6664ffb1dd5cc`.
Independent pinned Go matches all **678 encrypted files and 2,778 events**.

The other final gates pass:

- **496/496 process cases:** 31 canonical scenarios across 16 C#/Go/Rust/Node
  pairings, including exact image/backup interchange and encrypted hosts. See
  [process evidence](verification/refresh-process.json).
- **16,000 threaded snapshot checks:** memory/plain/encrypted C# and independent
  Go agree on final checksum `f3e75496a3111181`.
- **85/85 complete fault traces:** 19 saved regressions and all 22 generated
  profiles at seeds 1–3, without shortened trace overrides; **76 exact peer
  comparisons and nine intrinsic checks**. See
  [simulation evidence](verification/refresh-simulations.json).
- **All four full host executables:** 66 passing check groups each, including
  byte/crypto fixtures, generation/remap/reclamation safety, immutable packed
  updates, numeric-page folding, point/range bounds and result ownership,
  prepared-plan invalidation, deferred continuations and callback counts,
  spill/resource schedules, meter rewind, cancellation and recovery.
- **Shared regressions and PostgreSQL oracle:** both new files pass C#, Rust,
  Go and TypeScript and regenerate byte-identically. The aggregate regression
  records expected resource-limit and filter/error-order differences. Two explicit
  oracle overrides pin canonical NULL overload widths where PostgreSQL reports
  ambiguity. The numeric regression catches the former f32 literal-rounding
  bug in `width_bucket` and pins planning-time errors, types, NULLs and costs.
- **All 14 generated data catalogs** and repository **`mise run verify`** pass.

[Repeated benchmarks](BENCHMARKS.md) use these same immutable actors after all
correctness jobs stop, with every process pinned to CPU0. Historical captures
remain separate evidence, including [capture20](verification/capture20-engine.json);
they do not certify the refreshed source. No additional platform, production
packaging or automatic future-maintenance commitment is implied.

## Frozen experiment verification — 2026-11-13

Frozen implementation: commit
`2849dd23f3e28b0e91674e27f99be2da58681805`. Rebased onto master `8efcd3aa0` on 2026-11-13;
the 424-input frozen source digest is unchanged. The semantic baseline remains
pinned, including its pre-incremental-reclamation storage behavior. Post-rebase
`mise run verify`, `mise run csharp-native:codegen --check` and the full JIT host
check (`mise run csharp-native:test`) pass; log hashes are in `freeze.json`.

The independent C# core is complete and frozen against semantic baseline
`b1a6affca7725e0b07a4f734eddb1c569ef76bcf` on Linux x86-64 with .NET SDK
11.0.100. It remains an opt-in experiment, outside normal CI and future feature
maintenance. Other platforms and production packaging are not verified here.

Engine capture34 is
`7124c0e6a67e3fb3955ef6df359faaa94d8d375702b887b72cc439a851a51594`.
All four Release configurations—default/runtime-async JIT and default/runtime-async
NativeAOT—pass their complete host executables and the following SQL inventories.
NativeAOT uses the SDK's default instruction set.

| Storage mode | Selected files | Passing files | Records | Failures | Canonical mode exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 763 | 761 | 21,954 | 0 | 2 |
| Reopened plain file | 763 | 677 | 19,800 | 0 | 86 |
| Reopened encrypted file | 763 | 676 | 19,765 | 0 | 87 |

Across the three storage modes, **all 763 distinct baseline files pass**; no file
is excluded everywhere. Across four configurations, that is **12 complete
inventories and 246,076 passing records**. All four encrypted cost/EXPLAIN
transcripts are byte-identical, and the independently executed frozen Go peer
matches all 676 complete encrypted files and 2,761 events. Transcript SHA-256:
`c692430ab8bcfd11335a4af171ff35dc4cdb26e125a0b8c068fdb4116ed65f1f`.

The remaining correctness gates pass:

- **496/496 process cases:** all 31 canonical scenarios across the 16
  C#/Go/Rust/Node pairings, including plaintext/encrypted image and backup interchange.
- **16,000 threaded snapshot checks:** C# memory/plain/encrypted hosts and frozen
  Go finish with the identical checksum `f3e75496a3111181`.
- **85/85 complete fault traces:** all 19 saved regressions and all 22 generated
  profiles at seeds 1, 2 and 3. There are 76 exact Go/C# transcript matches and
  nine passing per-core intrinsic-oracle cases under `simulation-testing.md` §6.3.
- **All four full host executables:** shared bytes/crypto vectors, storage and
  recovery, maintenance, environments/extensions, native bindings/results,
  resource/spill invariants, batch replay, suspended-I/O cancellation and retained
  cursor lifetimes. Each also passes the 45-record scalar supplement.
- **14 generated C# data catalogs** and the repository's **`mise run verify`** checks.

The final simulator is capture35,
`456e9a13909cefb2bb9577be7fcdcee788537ae796db3fc7eddac360713fcf31`.
It fixes two harness-only cached-digest updates after an already-validated service
recovery or backup adoption. Of 424 recorded source inputs, only those two harness
files changed from capture34; the engine DLL is byte-identical, SHA-256
`8d61294762ee65ca6023a5d830096fdf698e517ef6eea75fea3bd54dbcdd22a1`.
Capture35 also passes the full JIT host executable. The SQL and process evidence
therefore uses the same final engine, while the fault sweep uses the corrected
simulator. No SQL assertion, fault-history invariant or mode policy was weakened.

The final lifecycle regression was demonstrated failing before its fix. It checks
partial admission of retained writer pins, a subsequent remote disconnect,
failure of a buffered cursor with `08006`, and release of all pins and registry
references through both rollback and session disposal. Capture34 includes the fix.

Machine-readable evidence preserves source, executable, transcript and log hashes:
[`engine34.json`](verification/engine34.json),
[`source34.json`](verification/source34.json),
[`source35.json`](verification/source35.json), and
[`simulation35.json`](verification/simulation35.json).

All **12 sequential performance runs** (four compilation variants, three repeats
each) pass their nine paired answer/checksum comparisons against frozen Go. The
quiet measurements use the same four immutable capture34 actors described above.
Timing, startup, allocation and GC observations, methodology and limits are in
[`BENCHMARKS.md`](BENCHMARKS.md), with raw JSON in `measurements/`. These are
diagnostic workloads, not the canonical benchmark suite or a general speed claim.

The frozen checkout's source SHA-256 is
`8c87434015f456113b66c39a26f14447728faf21f2cd68ad53d1751cc3059353`.
The only input changed after capture35 verification is `baseline.json`'s lifecycle
status, from `in-progress` to `frozen`. The exact 424-input comparison in
[`freeze.json`](verification/freeze.json) proves the engine, harness, project
configuration, dependencies, generated data, task tooling and supplemental corpus
are unchanged. Documentation and measurement records are outside this source digest.

Earlier sections below are historical evidence, including failures corrected
before these final checks.

## Capture32 engine verification — 2026-11-13

Semantic baseline: `b1a6affca7725e0b07a4f734eddb1c569ef76bcf`.
Engine capture32 source SHA-256:
`693be66ec1bd2b1480e444a3474413ce39ae3a4b35cde393443e7f7a30d9a54e`.
Toolchain: .NET SDK 11.0.100, Release, Linux x86-64. Both NativeAOT builds use
the SDK's default instruction set. Experimental runtime-native async is tested
as an additional compiler variant; the public API is async in every variant.

All four variants—default/runtime-async JIT and default/runtime-async
NativeAOT—pass the full host executable and these complete SQL inventories:

| Storage mode | Selected files | Passing files | Records | Failures | Declared exclusions |
|---|---:|---:|---:|---:|---:|
| Memory | 763 | 761 | 21,954 | 0 | 2 |
| Reopened plain file | 763 | 677 | 19,800 | 0 | 86 |
| Reopened encrypted file | 763 | 676 | 19,765 | 0 | 87 |

That is **12 complete inventories and 246,076 passing records**. Exclusions are
the canonical storage-mode rules, not waived implementation failures. All four
encrypted cost/EXPLAIN transcripts are byte-identical (2,761 events, SHA-256
`c692430ab8bcfd11335a4af171ff35dc4cdb26e125a0b8c068fdb4116ed65f1f`), and
an independently executed frozen Go peer matches all 676 complete files.

The complete process matrix passes **496/496 cases**: 31 canonical scenarios
across all 16 C#/Go/Rust/Node pairings, including plaintext/encrypted files and
backup interchange. The threaded stress profile passes on C# memory/plain/
encrypted hosts and frozen Go: **16,000 snapshot checks**, identical final
checksum `f3e75496a3111181`.

The host executable covers the byte fixtures, crypto vectors and narrow approved
backend, storage/recovery/maintenance, resource and spill invariants, environments
and extensions, native parameters/results, streaming batch replay, suspended-I/O
cancellation, and retained cursors across commit, rollback and connection loss.
The supplemental scalar corpus passes all 45 records in each host run.

Raw logs: `/tmp/jed-csharp-host-capture32.log`,
`/tmp/jed-csharp-runtime-host32.log`, `/tmp/jed-csharp-aot32.log`,
`/tmp/jed-csharp-aot-runtime32.log`; SQL logs use
`/tmp/jed-csharp-final32-{memory,disk,encrypted}.log` and
`/tmp/jed-csharp-full-{runtime,aot,aot-runtime}-{memory,disk,encrypted}32.log`.
Peer/process/stress logs use `/tmp/jed-csharp-final32-{encrypted-peer,process,stress}.log`.

Machine-readable counts and artifact/log hashes are in
[`verification/engine32.json`](verification/engine32.json). Final review subsequently
identified an exceptional writer-pin admission cleanup path; capture32 is preserved
as evidence, not final acceptance. Simulation verification and diagnostic measurements
are recorded separately when complete. Earlier sections preserve development evidence.

## Historical capture20 SQL inventory

Integrated capture `f718b8c3aa739f79cb82e2cf9ffe5641688ef91d7b4fb1a5106ba1c243f41074`
passes the full JIT host executable and all three SQL modes with the counts below,
including the independent encrypted 676-file/2,761-event comparison. It adds
streaming host batches, corrected rowwise secondary-index mutation order, and
complete corruption/replay/restore simulation adapters. Logs:
`/tmp/jed-csharp-host20-decimal.log`, `/tmp/jed-csharp-full-{memory,disk,encrypted}20.log`,
`/tmp/jed-csharp-encrypted-peer20.log`.

Both default and runtime-async NativeAOT publications pass the full host executable
at this source (`/tmp/jed-csharp-aot20.log`, `/tmp/jed-csharp-aot-runtime20.log`).
Runtime-async JIT passes full host and applicable memory SQL at
`8210529196d0a2808d744a9ad6eff98e7c9d29a5505dc231be60f4bdae0a6a25`;
only the sweep tool's explicit assembly selection changed between these captures.
All 387 engine/harness/project inputs compare byte-identically (combined SHA-256
`220e7c8d85a3d9bb015a93bd90f75a999ff7b4fad21ecbc67eaec96ceb117b8b`).
Logs: `/tmp/jed-csharp-host-runtime20.log`, `/tmp/jed-csharp-full-runtime-memory20.log`.
All four compilation modes (default/runtime-async, JIT/NativeAOT) now pass all
three complete SQL inventories with the same counts below: **12 inventories**,
**246,076 records in passing files**, zero failed files. All four encrypted
transcripts are byte-identical to the independently peer-verified default JIT
transcript (2,761 events each). Logs use `/tmp/jed-csharp-full-` followed by
`memory20`, `disk20`, `encrypted20`, or the corresponding `runtime-`, `aot-`,
and `aot-runtime-` prefix. This is compilation-mode parity at the identified
project inputs; subsequent review fixes require their own verification.

All **19/19 saved simulation regressions** pass complete exact Go/C# transcripts
at capture20. The sweep captures the actor and guards its tool-policy hashes;
evidence is `/tmp/jed-csharp-saved20.log`. Generated-profile acceptance remains
in progress: intrinsic fault checks and exact peer comparisons are reported
separately according to the canonical `simulation-testing.md` §6.3 policy.
Passing intrinsic checks does not imply byte-identical peer transcripts.

The preceding broad capture is retained here for comparison:

Source `5adaba0dec0ad2e1f5d96d7c1be57f8896e1e993c4c4f1a2140c8f1c28797562`
compiled with zero warnings/errors. All 763 frozen files were selected in each mode:

| Mode | Complete passing files | Records in passing files | Failed files | Declared exclusions |
|---|---:|---:|---:|---:|
| Memory | 761 | 21,954 | 0 | 2 |
| Plain file | 677 | 19,800 | 0 | 86 |
| Encrypted file, rows/types/errors | 676 | 19,765 | 0 | 87 |

Independent encrypted cost/EXPLAIN comparison matches **676/676** complete files
(2,761 events). This closes the per-invocation LATERAL EXPLAIN observation and
comma-item USING cost differences. Logs are `/tmp/jed-csharp-full-{memory,disk,encrypted}18.log`
and `/tmp/jed-csharp-encrypted-peer18.log`. Exclusions follow the shared corpus's
declared storage-mode rules; they are not waived implementation failures.

The same capture passes the complete JIT and clean default-instruction NativeAOT
host executable, including immutable environment inheritance, registered host
functions and dependency pins, buffered batch replay, native parameter/result
conversions and async mapping lifetime tests. Logs: `/tmp/jed-csharp-host18.log`
and `/tmp/jed-csharp-aot18.log`. The AOT executable uses an immutable source capture;
its source identity is recorded with the artifact.
That NativeAOT artifact also passes the complete memory and reopened-file SQL
inventories with the same file/record/exclusion counts above. Logs:
`/tmp/jed-csharp-full-aot-memory18.log`, `/tmp/jed-csharp-full-aot-disk18.log`.

The prior `0c1b6f6cbca95423dd9c5cc73eeb2d7761d45113bd425b734e4ea5135a20e5c5`
capture passes all 326 records across complete composite-default/assignment,
column/temporal/view introspection, MERGE-source and fixture-backed collation/stored-definition
files (`/tmp/jed-csharp-disk-persistence15.log`). Composite literal defaults now
persist as expression text, bare NULL defaults carry no default flag, and CTAS
retains interval qualifiers. Fixture directives use the actual prebuilt image,
retaining its handle as the pinned peer does; they are not silently replaced with
fresh files or claimed to reopen before each record. Encrypted transcripts omit
expected-error statement costs exactly as the independent runner does.

This SQL inventory does not prove host API completeness. Final edge-case review,
the generated simulation matrix, complete runtime-async/final artifact checks,
and diagnostic measurements remain acceptance work. Earlier dated
sections below are historical evidence.

Date: 2026-11-12 (America/Chicago). **First scalar milestone only; the engine is
incomplete and not frozen.** No performance claim or package publication.

## Identity

- Semantic baseline and supported peer source: `b1a6affca7725e0b07a4f734eddb1c569ef76bcf`.
- C# implementation: tested as working-tree additions, subsequently committed
  locally as `aeb741bd` on `codex/csharp-native-experiment`.
- Source SHA-256: `35137d5de128ab1d4ae8a4813da3a0b7dda504320bb8a5c93ac087cb511e647d`.
  The task launcher computes this from sorted source paths and bytes, including
  engine/harness C#, project configuration, generated data, task tooling and the
  supplemental corpus. Documentation and ignored build outputs are excluded.
- Supplemental corpus SHA-256:
  `899b1c3b4ed47895148763fed4d31cd690076aef48ead06796f22166cd8b745c`.
- Toolchain: Microsoft .NET SDK 11.0.100, net11.0; Linux x86-64,
  Ubuntu 26.04.1, kernel `7.0.0-38-generic`.

## Passing checks

| Command | Result and scope |
|---|---|
| `mise run csharp-native:test -c Debug` | Zero build warnings/errors; host/invariant tests, negative adapter tests and all 45 supplement records pass |
| `mise run csharp-native:test` | Same checks pass in Release with default async compilation |
| `mise run csharp-native:test --runtime-async` | Same checks pass with `Features=runtime-async=on`, from a fresh compilation |
| `mise run csharp-native:aot --runtime-async` | Clean Linux NativeAOT publish; the native executable passes the same checks |
| `mise run csharp-native:codegen --check` | Four generated data catalogs match the pinned spec |
| `JED_CONFORMANCE_FILTER=query/scalar_foundations.test mise run conformance:rust` | Entire supplement passes in memory and disk modes |
| `JED_CONFORMANCE_FILTER=query/scalar_foundations.test mise run conformance:go` | Entire supplement passes in memory and disk modes |
| `JED_CONFORMANCE_FILTER=query/scalar_foundations.test mise run conformance:ts` | Entire supplement passes in memory and disk modes |
| `mise run corpus:check spec/conformance/suites/query/scalar_foundations.test` | Byte-identical regeneration against the checkout's PG 18 oracle, with four existing planning-time divergences explicitly ledgered |
| `mise run verify` | All normal shared spec/catalog/fixture checks pass; no .NET dependency added to this task |
| `git diff --check` | No whitespace errors |

The host tests cover inline async completion, owned returned values, drain-time
errors and partial costs, per-statement and lifetime limits, canceled Task and
ValueTask state with SQLSTATE `57014`, invalid host Unicode, nonnullable reads,
deep input rejection, the 256-depth boundary, UTF-8 identifier length, disposal
without evaluation and locale-independent names/rendering. They do not establish
future asynchronous I/O, prepared handles, parallel reads or thread safety of an
unimplemented database.

Negative adapter checks reject unsupported directives and conditionals, incorrect
types/costs/error codes/row multiplicity, dangling directives and errors during
cursor drain. Selected SQL files run in full; the harness never replaces a cursor
drain with an engine-owned collector.

## Full-baseline attempt — expected failure, not acceptance

`mise run csharp-native:conformance --all` attempted all **763** pinned SQL files:
**1 passed, 762 failed**, with no capability-based skips. The passing file was
`cast/boolean_prefixes.test` (5 records). The ignored raw report is
`results/baseline-attempt.log`. Failures include missing table/relational/type
support and unimplemented harness formats/directives; the conservative adapter
also rejects prose comments shaped like unknown directives. These failures are
part of the initial inventory, not regressions waived to claim parity.

The 45-record supplement is separate from that baseline; it does not move the
pinned semantic revision. Most SQL, storage and acceptance work remains missing.
No file images, encryption, process pairs, simulation traces, resource memory
limits or benchmarks have been accepted for C#.

## Corrections and limits

The initial ConfigureAwait call was ambiguous because Rows implements both
IAsyncEnumerable and IAsyncDisposable; the harness now selects enumeration
explicitly. Review corrected WHERE/OFFSET order, nesting accounting, async
cancellation state and admission-failure ownership before the final tests.
The AOT task initially tried cleaning a RID-specific build after a normal restore;
it now restores the matching SDK packs before cleaning and publishing. Reported
AOT success belongs to that corrected task.

The four oracle overrides preserve supported jed semantics around skipped
projections and NULL filters versus PostgreSQL's planning-time constant folding.
They are not new C# divergences. The full default CI suite was not run: no
supported engine implementation changed, and scoped three-core conformance plus
normal spec verification passed. Windows, macOS, ARM and browser/mobile hosts
remain unverified. Crypto provider selection and dependency approval remain open.

## Subsequent implementation checkpoints — 2026-11-12/13

The initial milestone above remains historical evidence. Dependency approval is
now granted and implemented, while full acceptance remains incomplete.

Release JIT integrated checks passed at source prefix `ad64b602` after adding:

- Exact decimal tests with 4,000 independent test-only bignum oracle trials.
- Six complete scalar encoding files (202 vectors), three complete temporal
  fixture files (319 parse/error/render vectors), and 4,000 calendar invariants.
- Nineteen packed leaf goldens, eleven interior goldens, multi-way split bytes,
  600 permuted deletions and exact tree page deltas.
- All 107 shared catalog goldens decoded/re-encoded byte-for-byte, all entry kinds.
- Recovery of 110 plaintext fixtures; failed COW stages and poisoned-handle checks.
- Database host tests for commit visibility, pending reads, rollback, retained
  cursors, uniqueness and synthetic row keys.
- Crypto provider vectors and six encrypted golden files: 309 body pages and
  their meta/key-block codecs decrypt/reseal byte-for-byte.

The provider was also exercised in earlier clean NativeAOT builds with Runtime
Async, both portable and native-instruction targets, covering scalar and AVX2
BLAKE2b paths. These earlier builds do **not** establish AOT acceptance of the
subsequently expanded SQL/database engine; a fresh full-engine gate remains due.

A complete SQL diagnostic at source
`cc0d2150e7f423cd696b795e179b02ba1eff7116522fead906ac657d447e4d5d`
passed 69/763 files (1,331 records), with 694 files failing and no capability skips.
Raw working log: `/tmp/jed-csharp-tables.log` (ephemeral). All shared SQL records
still drain the public cursor externally. No full SQL, file-host, cross-core
interchange, process, simulation, resource-accounting or benchmark acceptance is
claimed by these intermediate checks.

## Integrated native-engine checkpoint — 2026-11-13

At source SHA-256
`85011fc9fa2e593f2f9ee6e3f22c19da50fd601ed739b6d533c0a40d5a489e29`,
the expanded native engine passes:

| Command | Result |
|---|---|
| `mise run csharp-native:test` | Release JIT full host/fixture/supplement checks pass; AVX2 enabled |
| `mise run csharp-native:crypto --portable` | Provider vectors pass with AVX2 disabled |
| `mise run csharp-native:aot` | Clean SDK-default instruction-set NativeAOT build and full host checks pass; AVX2 disabled |
| `mise run csharp-native:aot --runtime-async --native-instructions` | Clean Runtime Async NativeAOT build and full host checks pass; host-specific instructions, AVX2 enabled |
| `mise run csharp-native:codegen --check` | Eight generated data catalogs match the pinned spec |
| `mise run verify` | Normal repository spec checks pass |

Both NativeAOT builds completed without warnings or errors. These results cover
implemented host and fixture paths, including exact numerics, temporal/timezone
values, recursive codecs, JSON binary goldens, prepared AST reuse, real file I/O,
encrypted storage, compressed/overflow values and process coordination. They do
not establish complete SQL, resource, simulation, maintenance or platform acceptance.

The expanded Go↔C# owner/client interoperability run passed separately at source
`e3140dd7f61f56a203f32e8125ea7fded2c8068e8862420a9d2a16cfd9950c6a`.
It covers both owner directions, plaintext and encrypted files, role handoff,
owner death, lost-acknowledgment recovery, snapshot pins, and compressed and
incompressible large SQL values. Its source identity differs from this checkpoint;
these are scoped interoperability checks, not the entire shared process corpus.

The first full-SQL run at that same `85011fc9` source aborted with a stack
overflow in sequence-write classification while expanding views through CTE
shadowing. It is an incomplete diagnostic, not a 763-file result. The host/AOT
checks above did not cover that SQL case; a corrected source needs fresh checks.

The corrected sequence-write discovery carries lexical CTE scope, uses a fresh
scope when entering a view, guards active view cycles and bounds expansion.
At corrected source SHA-256
`8d5b2a68950da35d5b73653205a281f9afb30c0b1e17bd6574e1d9db6a047d8c`,
`mise run csharp-native:conformance --all` completed **763 files**: **293 passed**,
**7,148 records in passing files**, **470 failed**. The command exits nonzero for
those failures. No unsupported capability is silently skipped. Ephemeral raw log:
`/tmp/jed-csharp-checkpoint-full2.log`.

After that complete SQL diagnostic, all four integrated host/crypto/build commands
listed above were rerun successfully at corrected digest `8d5b2a68…`: Release
JIT, portable provider vectors, SDK-default NativeAOT, and Runtime Async NativeAOT
with host-native instructions. Both clean NativeAOT publishes again completed
without warnings or errors. This verifies the corrected checkpoint's implemented
host paths while leaving the 470 SQL failures and remaining acceptance gates open.

## Subsequent development checks — 2026-11-13

These checks ran during parallel implementation and are scoped diagnostics, not
a new frozen full-core acceptance result.

- Credential rewrapping: full host checks passed at
  `94210e5d854c47b689ba6b84bd68192e95286c2be4823339916387875b5090ea`,
  including before/after faults at five write stages, divergent-copy recovery,
  retained readers, and unchanged data/meta bytes. Go↔C# service checks passed at
  `082bee42081c1b5388096a0cd5e64ca9f84ad982eff631cc247a9db3c4218ebe`,
  including a pinned Go reader across rewrapping and fresh-client credentials.
- Plaintext image serialization/deserialization: full host checks passed at
  `010a23db88479c36b9a90300d06fd60cf67c0607580355de6b460f6fa94131a0`,
  including 22 complete shared image byte comparisons, committed-only export,
  input ownership, and independent imported storage.
- Aggregates: 48/52 complete files and 798 records in passing files at
  `87ad7f95556e0b1e72f8c3dda7c484e37cb510919a0c88e9fc6914b6ac74d6e9`.
  Ordered/hypothetical sets, interval/array percentiles, statistical aggregates,
  grouping sets, and primary-key functional dependencies pass their full files.
  Remaining files require join planning/costs or collation; a subsequent named
  window correction advances the star-grouping file to its join cost check.
- JSON: 41/51 complete files and 1,192 records in passing files at
  `7ff59771602f1cba99b34c74531373331d38bb7891a1f65fc9778e484a87aef5`.
  SQL/JSON constructors and query functions, record/populate functions, typed
  JSON_TABLE columns, and most JSONPath methods have full-file coverage. The
  remaining failures include relational planning, whole-row references, regex,
  dependency checks, and cost behavior.

These source identities differ. None supersedes the checkpoint's complete
763-file SQL attempt or proves NativeAOT parity for subsequent additions.

### Integrated development SQL and retained-shape checks

Full SQL diagnostic at
`e567343811c95f4508035ce94c9763fcd51782292881b0afb6952e8035f7f06b`:
`mise run csharp-native:conformance --all` completed all **763 files**, with
**439 passing**, **11,467 records in passing files**, and **324 failing**.
The command exits nonzero. No capability skips were introduced. Ephemeral log:
`/tmp/jed-csharp-full-development.log`. In particular, the JSON point-set cost
file regressed after correcting literal-IN evaluation; adjacent fixed-width
point probes must merge, and that later source correction needs fresh evidence.

Full host tests passed at
`e1c37ef2843017732e9c902ba0e38977cc93c2e250864b504551a6c0e738c088`,
including maintenance, collation/regex/open-key fixtures, multi-domain commit
preflight/staged-failure/retry invariants, and retained B-tree shape checks.
The shape tests evict the pager completely and verify that height, node count,
and bounded node estimates cause zero device reads, both for dirty paths and
after commit/reopen. These host checks precede later SQL/planner changes and
are not a NativeAOT or full-core acceptance claim.

### Corpus render-tag adapter

The C# runner follows the shared runners' flat-cell comparison contract: query
render tags determine comparison grouping and float tolerance, while `# names:`
and `# types:` assert result metadata. It does not add an assertion that tag
count equals the engine's result-column count. Existing homogeneous records in
`expr/string_functions.test` use one tag for several columns. Rust, Go, and the
Ruby experimental runner compare those records without a width assertion; the
C# adapter now does likewise. Expected cell count, exact non-float cell values,
explicit names/types, SQLSTATE, and cost assertions remain enforced. No frozen
corpus file was changed for this adjustment.

### Integrated SQL diagnostic after host and resource integration — 2026-11-13

The complete frozen 763-file run at source SHA-256
`bb40e2c4201433bc4539d8132762547bb15a42428baad77a527b605d6bf8682e`
passes **524 files**, containing **14,227 records in passing files**; **239 files
fail**. All seven shared concurrency files pass through real session admission
and snapshot/watermark APIs. The unmodified `expr/string_functions.test` passes
161 records after aligning the adapter's render-header behavior with the shared
runners; the frozen corpus was not changed. No capability skips were added.

The raw development log is `/tmp/jed-csharp-full-next.log`; the condensed failure
list is `/tmp/jed-csharp-full-next-failures.txt`. Remaining failures concentrate
in access/join planning, GIN/GiST/exclusion, DDL/DML, resource accounting and
spill, and EXPLAIN. This is a development breadth measurement, not final JIT/AOT,
process/simulation, performance, or full-core acceptance. Subsequent source edits
require their own verification.

### Deterministic ANALYZE and GIN posting bytes (development)

At source digest `a0e6caa0824e4b8cc6689292a10fa66a5526a03edd38b21709bcfe426f389d3f`,
`mise run csharp-native:encoding` passed collection of eight complete column facts from
`statistics_table`, `statistics_decimal_table`, and `statistics_terms_table`, comparing all
summary fields and exact typed MCV/histogram/term bytes with the pinned shared images.
The same run passed every `gin_jsonb_terms.toml` case (24), all five posting-run codec cases,
three greedy-packing cases and five maintenance histories from `gin_posting_runs.toml`.
The fixtures are consumed directly through the test-only TOML-to-JSON adapter.

The handwritten collector uses storage-key hash-priority sampling, bounded KMV, exact integer
NDV scaling, MCV/histogram selection and lossy GIN term counters. `ANALYZE` publishes all selected
columns atomically, ordinary changed DML marks facts stale, and schema changes retain or discard
facts by the shared ordinal/type contract. The development sweep at `bb40e2c4` passed the complete
`analyze_oracle` (5 records), `statistics_kmv_boundary` (14), transaction statistics (21), scoped
introspection statistics (18), and fixed-width decimal (54) files. Estimator/EXPLAIN and GIN query
acceptance remain separate checks.

The initial native GIN storage slice passed the complete `ddl/create_gin_index.test` (15 records)
at `a0e6caa0`: kind-1 index creation and maintenance use canonical bounded posting runs over the
ordinary COW B-tree. Query gathers, planner selection and complete GIN conformance are still in
progress; these results do not claim full GIN parity.

At `c83395b57b9f96485839dc22ece57038ad0582ced8e3e032e744003414220ea8`, the complete
encoding task also rebuilt all eight shared GIN database images by dropping and recreating their
indexes through SQL. Every image byte matched after normalizing only the expected transaction
number and its meta checksum for those extra DDL commits. This covers array, multi-column, JSONB,
float, interval, UUID, text, and decimal/bytea index images. The complete `query/gin_scan.test`
passed 13 records at `633b3e50`; mutation, sibling-join and broader GIN query checks remain underway.

The complete filename-selected GIN diagnostic (`mise run csharp-native:conformance --match
'*gin*.test'`) at `75819bb8a25e3d3a36105c5b28e57a7f40d66dda7823420a2591bce07d6a6d96`
passed 20 of 30 files, containing 424 records in passing files. All GIN DDL, SELECT/mutation,
element-type, disjunction, skip-scan, multi-column, JSONB/JSONpath, and JSONB sibling-join files
passed. Nine files stopped at EXPLAIN and the array sibling-join file stopped at its array-equality
join cost assertion (expected 166, observed 51). The log is `/tmp/jed-csharp-gin-all3.log`.
These explicit failures remain acceptance gates; the diagnostic does not claim full GIN parity.

Further development checks (2026-11-13, each result scoped to its own source digest):

- `c83395b57b9f96485839dc22ece57038ad0582ced8e3e032e744003414220ea8`: complete encoding
  checks passed, including four GiST golden structures (27 table rows), eight rebuilt GIN images,
  recursive storage codecs, memory sizes, regex, collation and timezone fixtures.
- `91f4678cbd29bdee8d103d3ca278882ee840c9d1071aebc5f8c2ff2c25f17d81`: encrypted rekey golden
  matched byte-for-byte, including reverse insertion order and forced scratch spill; plaintext,
  encrypted and changed-key round trips and pre-replacement failure behavior passed.
- `4c527944417498bac30fc966cc65dda58749b498a0834f4609ea2fb185a3e938`: eight exclusion/storage-limit
  corpus files passed (227 records). `99660591a71c649c3b73af8c9474b783042cff7ce4e5b146c322bd5476961c48`
  passed REINDEX, REINDEX divergences, savepoints, exclusion REINDEX and no-escape checks (217 records).
- `c3b2d0bbeb35f676b322bcde7e0310e760b18875388d45f9b675afddbf636028`: complete eager query-memory
  file passed (24 records), including the exact three-relation full-width buffering boundary;
  scalar GiST scan passed (19). The other three selected files failed explicitly.
- `a96698b66273a56926c68e2930f623c0e4c9f5a1796e80d9ce3dad3735182afa`: four complete diagnostic
  files still failed. Earlier failures in derived VALUES ownership, window aggregate state and
  grouped qualified ORDER BY had advanced to CTE retention and later join/query cases. This is
  partial diagnostic progress, not a passing-file or full-memory claim.

New common access-path inventory and join costing, memory ownership, EXPLAIN, filesystem fault
simulation and periodic reclamation remain under active integration. These development checks do
not supersede the last frozen JIT/NativeAOT checkpoint or establish complete process/simulation
acceptance. A single fresh-source full verification is still required.

Integrated development checkpoint (2026-11-13):

- Full host checks passed at `d37f6ce41af47ac84e30473cbb0f509b5291c256113b786f49c2aa17a96a3307`
  (`/tmp/jed-csharp-allocator-host2.log`). This includes native/remote file maintenance,
  periodic reclamation and trailing shrink, real domain storage-limit preflight, resident large
  values, simulation filesystem/scratch adapters, and plaintext/encrypted spill primitives.
- At `0f9728cac64fc7ce0e1b371a423b14b9062f9a3e3f2ae56ebb932168eb62a2fe`, SELECT INTO (40 records),
  its jed-specific cases (34), whole-row behavior (51), and main query-memory accounting (51)
  passed complete files. Three other selected files still failed: CTAS ANALYZE actual counters,
  GiST join EXPLAIN estimates, and a GIN join cost (32 expected, 37 observed).
  See `/tmp/jed-csharp-ddl-checkpoint.log`. The full SQL diagnostic uses this same digest.
- Complete query-memory operator-state coverage passed 42 records at
  `1ae1aa59a253a4526ad9c906afd6df21753f0dc8626c0338508621cfe3e2f16a`.
- External sorter and repeatable row-spool host checks passed at
  `24d8306e210c7c98477ede84eb999e80cd6794ca07345d00e24609d63bb533eb`: stable bounded run merging,
  plaintext/encrypted scratch, query-account-driven spilling, early disposal and exact ownership.
  SQL operator integration remains separate work; these checks alone do not establish SQL spill parity.

Cumulative process evidence is now 30 of 31 scenarios across scoped runs; relaxed durability
batching remains. This is not a single passing process suite. Canonical simulation trace execution,
complete SQL conformance, SQL spill, full physical planning and final clean JIT/NativeAOT verification
remain acceptance gates. No full-core or promotion claim is made.

The next full development SQL diagnostic at
`0f9728cac64fc7ce0e1b371a423b14b9062f9a3e3f2ae56ebb932168eb62a2fe`
(`mise run csharp-native:conformance --all`, 2026-11-13) passed **595 of 763 complete files**,
containing **15,999 records in passing files**; **168 files failed explicitly**. This supersedes
only the earlier development SQL sweep, not the frozen NativeAOT checkpoint. The complete log is
`/tmp/jed-csharp-full-checkpoint3.log`; its condensed failures are
`/tmp/jed-csharp-full-checkpoint3-failures.txt`. EXPLAIN now retains physical plan identities,
reports generic/custom parameter estimates, and observes execution cost. Statistics refine
NULL/value/histogram/GIN estimates from resident catalog facts. Remaining EXPLAIN attribution,
join/statistics selection, access-path breadth, and spill integration still require verification;
this result does not establish full parity.

Further scoped development evidence (2026-11-13):

- `b39388a2c3a4aa570e115bf91b1620b6fb0af2fb80e86a58bb045451ca094efa` passes complete
  `query_memory` (51), `query_memory_state` (42), and `query_memory_transient` (18) files,
  including exact collation-key and window operand-cache boundaries. It also passes spill
  operator and real SQL sort host checks: plaintext/encrypted scratch, stable ties, expression
  keys, a one-byte query account, cost invariance and early cursor disposal.
  Logs: `/tmp/jed-csharp-memory-transient4.log`, `/tmp/jed-csharp-spill-final-heads.log`.
- `1a17fc080fc55b7b8a12148ddaf3eebb853bbe70517e2b10bac4a87b1d744941` passes four full
  ORDER BY corpus files on native file-backed handles (128 records). This runner retains one
  file handle across records; it does not yet claim the supported cores' reopen-per-record mode.
- `b88235b1d1bc30cc824f08b8b0c6620fe598c7749da76c7ed5271e14bed66f32` passes six complete
  MERGE files (200 records). Later focused work passes nine of ten MERGE files (267 records);
  complete MERGE acceptance still requires its EXPLAIN file and fresh integrated verification.
- `bae3f1615ad1be86b3d9b0e3913fa37b5fbfa1ff45d98b0d73a13304202ff43d` passes secondary-index
  ORDER BY scans (8 records), PK-order scans (15), blocking top-k (12) and scalar GiST scans (19).
  Four other selected files still fail. Secondary interval selection and complete join planning
  remain active work; the log is `/tmp/jed-csharp-single-pipeline.log`.

File-backed SQL sorts now use the real external sorter under `work_mem`, including account-driven
spilling. Hash join, grouped aggregates and DISTINCT still need their bounded spill integration.
The conformance adapter routes backend-specific files to their applicable host without dropping
SQL records. Passing isolated sorter checks does not establish complete blocking-operator parity.

### Later integrated checkpoint — 2026-11-13

- Full frozen SQL diagnostic: **630/763 files**, **16,944 records in passing files**,
  **133 failed files**, source
  `bed160a7b699f6cc62d23a7d1939249f1a4baa1b0db887428cb50c1a2acc3774`.
  Log: `/tmp/jed-csharp-full-checkpoint4.log`.
- Full host task: **PASS**, source
  `c696f1094f649a3a566b882aa6b85203a46445f02ba40c80c57625a814cbd5f9`.
  Log: `/tmp/jed-csharp-host-checkpoint4.log`. Unix-socket tests required sandbox escalation.
  This is JIT host evidence; current-source NativeAOT and complete SQL parity remain pending.
- Five plaintext simulation traces match pinned peer transcripts across scoped runs;
  encrypted traces still have cost and crash-boundary discrepancies. No complete simulator
  acceptance is claimed. Keyed spill state and relaxed batching primitives compile but still
  require dedicated tests and complete integration.

### Canonical backend checkpoint — 2026-11-13

- Source: `db0ab23f0e9fced13fca929bd46b5319bf30d595699b10e1108d3d40833ed9a1`.
- `mise run csharp-native:conformance --all`: **679 passing files**, 18,856 records
  in passing files, **82 failing files**, two declared mode exclusions, 763 selected.
  Log: `/tmp/jed-csharp-full-checkpoint5.log`. This is the canonical memory mode;
  older counts that auto-routed backend-specific files are not directly comparable.
- `mise run csharp-native:test --no-build`: **PASS**, same captured assembly.
  Log: `/tmp/jed-csharp-growth-host.log`. Includes geometric file growth, Linux
  durable data barriers, relaxed batching and simulator inode/fault-host invariants.
- SQL spill checks pass for plaintext/encrypted files with work_mem=128 and
  max_query_memory_bytes=1, comparing rows/order/cost with resident execution:
  external sort, INNER/LEFT/RIGHT/FULL joins, ordinary and ordered aggregate
  collections, grouping sets and DISTINCT. These are host checks, not a substitute
  for shared exact memory thresholds; derived-table buffer accounting remains open.
  Follow-up narrowed dispatch after the shared corpus demonstrated that ordinary
  two-input nested-loop joins retain their resident memory-admission schedule;
  standalone RIGHT/FULL spill comparisons are mechanism evidence only.
- Earlier canonical disk diagnostic: 543 passing files, 15,246 records, 134 failures,
  86 exclusions. Earlier encrypted diagnostic: 610 row/type/error successes, of
  which 542 also match the pinned Go cost/EXPLAIN transcript (1,568 events);
  68 transcript mismatches, 66 prior SQL failures, 87 exclusions. Both use source
  `ae6fe58fb541f58e21c35dc3e5e11df87b6db4cb61b4811742388d3f3fc1d8bf`.
  Logs: `/tmp/jed-csharp-full-disk-first.log`,
  `/tmp/jed-csharp-encrypted-peer-first.log`.

No full parity or current-source NativeAOT result is claimed. Implementation and
verification continue against the frozen semantic baseline.

### Planner and recursive-query checkpoint — 2026-11-13

- Source `b012d973d295869a3b8cfa9fd28dd71d2e55e1f1da3e3eb097d91d6af8e31bb4`:
  canonical memory SQL **710/763 files passing**, **20,266 records in passing
  files**, 51 failed files and two declared mode exclusions. Full JIT host task
  **PASS** at the same capture. Logs: `/tmp/jed-csharp-full-checkpoint6.log` and
  `/tmp/jed-csharp-host-checkpoint6.log`.
- Newly complete focused files include SEARCH/CYCLE (43 records), CREATE TABLE AS
  (117), views (174), composite-PK interval-set EXPLAIN (15), secondary-index
  interval-set EXPLAIN (27), hash-join EXPLAIN (12), and index nested loops (21).
- Earlier capture `dced2ab0` passes all four selected memory-account files (135
  records), file-backed query memory and spill thresholds (64), and complete host
  and SQL spill checks. A later N-way planner change exposes a remaining eager
  memory-admission discrepancy; this earlier result does not establish that the
  latest source passes every memory file.
- Forced disk spilling passes all 52 aggregate files (894 records) at source
  `fa9e76dae9dc8ec6b8ad6d59c6eebcc567da8ee2a5f9b412330b5772a31383bc`.
  Exact group and DISTINCT spill thresholds pass at that capture.
- The encrypted recovery regression now matches physical images, recovered
  generations, live/free counts and digests through its complete trace. Subsequent
  captures continue to investigate SQL cost differences separately. Two complete
  attachment/relaxed-close traces match pinned peer transcripts at `64a2f99b`.

This remains an implementation checkpoint. Full SQL, all backend/resource gates,
complete simulator coverage and fresh NativeAOT acceptance are still pending.

- Checkpoint host recapture:
  `3b092099519185655eac42c9e9527bcc05cdc50e9f9b77854d9bbc2338afdfa9`,
  `mise run csharp-native:test`: **PASS**. Log:
  `/tmp/jed-csharp-root-checkpoint7c.log`. Includes the injected owner/client
  transport test with real page-service handlers, disconnection, reconnect,
  owner death and promotion, plus expression top-k and zero-capacity accounting.
  The first simulated-transport test exposed a handshake deadlock in the test
  network's write acknowledgement; the passing capture acknowledges consumed
  bytes and separately waits for protocol quiescence.

### Planner and service follow-up — 2026-11-13

- Canonical memory source
  `c250b53b8116d2d0ddf45c6619d83f85c6dd3ef77c3b99a79c4d252ee5408a46`:
  **737/763 files PASS**, 21,381 records in passing files, 24 failed files,
  two declared exclusions. Log: `/tmp/jed-csharp-full-checkpoint11.log`.
- Complete encrypted recovery regression: **403 steps exact peer PASS**,
  including SQL costs and physical images, at the earlier host capture
  `3b092099519185655eac42c9e9527bcc05cdc50e9f9b77854d9bbc2338afdfa9`.
  Log: `/tmp/jed-csharp-sim-encrypted-complete-final.log`.
- Complete owner/client service trace: **304 steps exact peer PASS**, at
  `8ab08af3506006c732f6a9482270c307b3d073051aab1eeb903b297c8396e5ff`.
  Log: `/tmp/jed-csharp-sim-service-owner-final.log`. The adapter executes real
  owner/client protocol handlers, owner loss, reconnection and promotion.
- Separate complete service regressions pass across the recorded captures:
  reconnect with a held key (`d8717067`), failed promotion after rekey
  (`7ff6bccab`), and backup with the current credential (`ed50f101`).
- Both ordered-join planner files pass on disk at `ed50f101`, together with
  the main and spill query-memory files: 190 records, no failures. Later focused
  `8ab08af3` verification passes the complete GiST index-join file (10 records)
  and membership-subquery EXPLAIN file (13 records).

The new failed-promotion host invariant initially used an invalid 512-byte
encrypted page size and stopped the host task during setup. It is corrected to
1024 bytes; this capture is not recorded as a passing complete host run. Fresh
full host, backend, NativeAOT and performance gates remain outstanding.

### Independent process and threaded-host coverage — 2026-11-13

The complete pinned process corpus passes **496/496 cases**: 31 scenarios across
all 16 ordered C#/Go/Rust/Node actor pairings, including encrypted service,
recovery, maintenance, backup and final-image byte comparison. Peer actors were
built offline from semantic baseline `b1a6affca7725e0b07a4f734eddb1c569ef76bcf`.
The C# actor SHA-256 was
`7c0474be1fd5acf26fc93ece5635b0312c3a24becb1914a45f034e87438fe4e8`;
engine SHA-256 was
`a68bda470eb3fd161a36747f4c030dee55d7701177889013a9bfadd732e1aa90`.
Log: `/tmp/jed-csharp-process-mixed-all.log`.

The pinned threaded stress profile passes on C# memory, plaintext file and
encrypted file hosts, plus the independent Go actor: four writers perform 250
transfers each, eight readers check 500 snapshots each, **16,000 checks total**.
Every run produces final checksum `f3e75496a3111181`. C# source:
`2f316bcd36ee9fab5812cc96462a858ac3c7c61cfcefc51f5c0db7b385cdd875`.
Log: `/tmp/jed-csharp-stress-first.log`; machine-readable report:
`/tmp/jed-csharp-stress-20261113-1214782-5jt4ql/report.json`.
These are correctness checks, not controlled performance measurements.

Complete host checks pass at source
`424569b2382bcc51136932708f3d909eaf51910c6a64fe5eeff151066c9f402f`,
including failed encrypted promotion releasing its exclusive claim, repeated
lost-writer operations preserving `08006`, and deterministic host-clock shutdown.
Log: `/tmp/jed-csharp-service-role-host.log`.
The complete service-backups simulation also passes exact independent comparison
at this source: **303 steps**, `/tmp/jed-csharp-sim-service-backups-role.log`.
A subsequent immutable-assembly sweep passes **18/19 complete saved traces**;
only the full service-attachments trace differs, in the placement of one
maintenance event after acknowledged commit. A driver correction is pending
verification; the saved sweep is not yet an acceptance pass.

### Stable simulation policy, capture20 (2026-11-13)

Source `f718b8c3aa739f79cb82e2cf9ffe5641688ef91d7b4fb1a5106ba1c243f41074`:
all **19/19 saved baseline simulations pass exact independent Go transcript comparison**.
The complete generated seed-one sweep passes **19/22** profiles: **16/19 exact**
and **3/3 intrinsic**. Corruption, resource and spill traces use the canonical
per-core fault policy; both cores execute their full recovery/structural oracles.
This is partial generated acceptance, not a full pass. The three failures are
`encryption-attachments`, `encryption-replay`, and `encryption-service`; their
adapter/nonce-order fixes are tracked for a later capture.

Commands used explicit immutable `--assembly` copies with `--no-build`:
`mise run csharp-native:simulation-sweep --regress` and
`mise run csharp-native:simulation-sweep --profile all --seeds 1`.
Logs: `/tmp/jed-csharp-saved20.log`, `/tmp/jed-csharp-generated20.log`.
Evidence directories: `/tmp/jed-csharp-simulation-sweep-20261113-63-d1a06u`
and `/tmp/jed-csharp-simulation-sweep-20261113-64-gvl4ho`.
Each manifest records all artifact, trace, generator and comparator/tool policy
SHA-256 hashes; policy hashes are checked before and after every trace and at
completion. Engine DLL SHA-256:
`8cf12044b552614a5d59e61cbecd787348b84305f7c4595279312d786076a417`;
actor DLL SHA-256:
`1d0228f39dff9c705717b7878d588387a7fa61907da9a3f82072d6edc4799604`.
These stable runs supersede capture18 sweeps as evidence; capture18's mid-run
policy change means that earlier aggregate remains diagnostic only.

### Final bounded simulation acceptance, capture35 (2026-11-13)

**85/85 complete simulations pass**: all 19 saved baseline regressions plus all
22 canonical generated profiles at seeds 1, 2 and 3. The four independent sweeps
use the same immutable default JIT actor and unchanged comparison policy, with
no trace-length overrides. Results are **76/76 exact independent Go transcript
comparisons** and **9/9 intrinsic per-core fault checks**. The latter are the
canonical corruption, resource and spill profiles; they run both cores' complete
recovery and structural oracles, while excluding cross-core transcript equality
under `simulation-testing.md` §6.3. This is bounded seed coverage, not exhaustive
fuzzing or a security certification.

Harness source:
`456e9a13909cefb2bb9577be7fcdcee788537ae796db3fc7eddac360713fcf31`.
Engine DLL SHA-256:
`8d61294762ee65ca6023a5d830096fdf698e517ef6eea75fea3bd54dbcdd22a1`;
actor DLL SHA-256:
`2227b4855b6cc3f235d90a4dfa8da065056c1b5ca25987c4f6928e034b4fddbf`.
The engine is byte-identical to capture34. Capture35 changes only the simulator's
service-open and owner-lost backup adoption: after validating the recovered
version and digest against recorded history, both cached fields now advance
together. This matches the pinned simulator's `observeDB` and backup contract.
It preserves the unchanged-commit, acknowledged-content and recovery assertions;
it does not relax an engine invariant. Capture34's 84/85 diagnostic result exposed
that cache omission; capture35 reruns the entire matrix after correcting it.

The committed [simulation35.json](verification/simulation35.json) retains all four
original sweep manifests and results, every trace/input/artifact/tool-policy hash,
all per-trace and sweep log hashes, and the two focused exact-pass logs. The
[source35.json](verification/source35.json) record establishes the two-file
harness-only difference and unchanged engine provenance. The sweeps verify their
tooling hashes before and after every trace and at completion.

Commands share `mise run csharp-native:simulation-sweep --no-build --assembly
/tmp/jed-csharp-storage-capture35/Jed.Check.dll`; the four selections are
`--regress`, `--profile all --seeds 1`, `--profile all --seeds 2`, and
`--profile all --seeds 3`. All four exit zero. Logs are
`/tmp/jed-csharp-simulation35-{saved,seed1,seed2,seed3}.log`.
The manifest/result directories under `/tmp/jed-csharp-simulation-sweep-20261113-63-`
are respectively `5ctrra`, `87zvv2`, `k78bkc`, and `3vb6ld`.
