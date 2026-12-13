# Ruby experiment refresh, December 12, 2026

This refresh targets `d2ba131fb81233097f52e990f197be703a02fb75`
(format v91, 1,061 corpus files). The [December 8 report](PARITY_UPDATE_2026-12-08.md)
describes the earlier v75 baseline. The experiment remains opt-in. The historical
performance measurements and dependency list are unchanged.

## Follow-up at d2ba131fb

- Added host type layouts, codecs, scalar signatures and call notation, including
  polymorphic, prepared, variadic and defaulted arguments.
- Implemented set-returning functions, window accessors, and strict, non-strict,
  polymorphic, ordered-set and moving aggregate transitions. The existing query
  memory and cost accounts track retained inputs and partition caches.
- Added cast DDL and bound SQL definitions to the session registry. Stored
  expressions resolve against the recorded signatures in their original roles.
  Reopening a file checks each concrete host type in these signatures.
- The 40 focused function, operator, cast, aggregate and binding suites passed
  1,374 records in memory. The first plain reopen run passed 1,261 of 1,262
  records in the 39 disk-eligible suites. One built-in generated expression
  acquired a new overload after a column type change. After preserving empty
  dependency lists on import, the four affected binding suites passed all
  141 records on disk. The five host API suites passed, including changed
  argument and result identities, fallback, REINDEX and a second reopen.
- Added host GiST and GIN operator classes, partial exclusion predicates and
  incremental GiST edits with savepoint, cost and memory accounting. Updated
  domain propagation, array folding, mixed-width comparisons and planner facts.
  The 20 focused expression and planner suites passed 706 records each in
  memory and on disk. Eight GiST editing suites passed 125 records in memory
  and 88 on disk. Those suites plus two host GIN suites passed 121 records
  with encrypted storage. All 81 host test files passed.

The subsequent pass added lazy GiST child references, path retirement, and
best-first nearest-neighbor scans with a lower-bound queue. The 24 encrypted
edit suites passed 480 records and the encrypted distance suites passed 45.
Ordered-set transitions now consume the external sorter in spill mode.
The 22 expression and folding suites passed 606 records in memory and 590
after file reopen.

The planner now compares fixed join alternatives, caps key matches ahead of
outer row preservation, and keeps logical cardinalities for residual filters.
The updated lateral, join and index scope selection passed all 286 records in
11 files in memory. Session refresh preserves temporary tables that hide a
permanent table with the same name.

Cursor column resolution now uses the scalar overload rules for unambiguous
single-scope expressions. Prepared statements invalidate saved bindings on
routine, domain and enum changes. A suspended cursor keeps the definition it
opened with. Scalar cursors execute under the session's host registry. Deep
host expressions use the existing stack guard. When spilling, aggregate
rewriting visits shared operands once and fixed joins retain the planner's
access choices and actual costs. REINDEX discards imported tree metadata
when replacing stored host dependencies.

### Complete SQL and host verification

Ruby 4.0.7 ran in interpreter mode on Linux x86-64 with automatic expression
compilation. Each run selected all 1,061 files. The only exclusions were the
shared storage-mode directives and the memory-only concurrency schedules.
Every eligible record passed with zero unsupported files, timeouts or worker
memory failures.

| Mode | Eligible files | Excluded | `execute` records | `query` records |
|---|---:|---:|---:|---:|
| Memory | 1,058 | 3 | 31,122 | 31,122 |
| Plain reopen | 923 | 138 | 28,292 | 28,292 |
| Encrypted reopen | 922 | 139 | 28,257 | 28,257 |

The Ruby memory counts include schedule controls and assertions. In each
encrypted run the ordered cost and EXPLAIN events within every file matched
the Go transcript at the same semantic revision (3,867 events in 496 files).
The comparison used the TSV emitted by the pinned Go actor of
`csharp-native:conformance-peer`.

The complete `query` runs used Ruby source digest prefix `90f88e687d59`.
The `execute` runs used `fb2957ceeacc` in memory and `d01aa290c952` on
disk. Every shard verified that its source digest remained unchanged.
After the final custom-key and prepared-plan changes, the 115 files loading
the layouts extension or time-zone data or declaring functions, operators,
aggregates or casts were rerun on `6016bf989c77`. Both APIs passed 4,319
records in memory and 4,220 in each reopen mode. This verification used
the interpreter only. Earlier YJIT and ZJIT measurements retain their
original scope.

Use `mise run ruby-native:conformance` with `JED_NATIVE_QUERY_API=execute`
or `query`, `JED_NATIVE_STORAGE=memory` or `disk`, and
`JED_NATIVE_ENCRYPTED=1` for the encrypted disk pass. The runs used
`JED_NATIVE_FILE_TIMEOUT=1200` with the default 1 GiB worker cap.
`JED_NATIVE_SHARD=i/n` used each zero-based index with four shards for
memory and all query runs, five for the execute reopen runs. Set
`JED_CONFORMANCE_TRANSCRIPT` to a distinct output path per encrypted shard.

`mise run ruby-native:test` passed all 81 host files at the default worker
limits, including a prepared statement held across function replacement
in both memory and file databases. The Linux test launcher now defaults
to two glibc malloc arenas to limit address-space reservations made by
short-lived service threads. Explicit allocator settings take precedence.

### Process and byte comparisons

The command `JED_PROCESS_CORES=ruby-native,go,rust mise run ruby-native:process`
passed all 315 cases across 35 scenarios and nine pairings. The
`mise run ruby-native:go-byte-parity` histories produced byte-identical
Ruby and Go files. They cover 27 pages for `many_tables`, 74 for
`deep_table`, 13 for `root_leaf_chains` and 91 for `catalog_deep`.
Regeneration with `mise run ruby-native:codegen` left the catalog and
schedule unchanged.

### File format and integrity at d2ba131fb

Ruby 4.0.7 on Linux x86-64 checked all 171 format v91 images through
the host API. All 139 clean images passed QUICK, FULL and constraint
checks, including `timezone_index_table.jed`. The 19 malformed files
with catalog or root damage failed at open with `XX001`. Both levels
reported damage for the other 12 malformed files. The collation-skew
fixture was checked separately for the expected `missing_loaded_data`
skip. All 76 reports across 37 integrity fixtures matched exactly.

The storage checks compared 112 from-scratch encodes and 113 physical
rewrites byte for byte. The extra rewrite covers the multiway split,
whose original edit sequence is verified separately. A separate rekey
test reproduced the encrypted rekey fixture. With the layouts extension
loaded, the checker validates the host time range and derives custom keys
from decoded values. The time-zone checks cover exact static and dynamic
dependencies, alias skew, skipped indexes, refused writes and REINDEX
including rollback.

The opt-in host selection used `mise run ruby-native:test` with
`JED_NATIVE_TEST_FILES` set to the storage, storage refresh, storage
rewrite, time-zone, integrity, encryption, host type and GiST storage
test files. Seven passed with default limits. The encryption worker
hit its 512 MiB memory limit, then all nine encryption checks passed
in isolation with `JED_NATIVE_MEMORY_BYTES=1073741824` and
`JED_NATIVE_ADDRESS_SPACE_BYTES=2147483648`.

On source `fb2957ceeacc`, `mise run ruby-native:conformance storage/malformed`
passed all 40 records in 30 files. The `ddl/index_dependencies.test`
selection passed 51 records in each of memory, plain and encrypted
file modes with exclusive locking.

## Earlier changes at 75c6c26fe

- Regenerated the function catalog and coercions from the shared specification.
  Updated operator tokenization, overload resolution, folding, assignment to
  length-limited character types and parameter inference for EXPLAIN.
- Added a subset of SQL-defined scalar functions bound to internal kernels,
  including defaults, domain checks, catalog inspection and the host kernel
  permission. Operator definitions carry planner facts. Kernel aggregates use
  the existing reducers in grouped and window queries. Running `array_agg`
  advances across a frame and snapshots each distinct prefix.
- Updated the type directory and catalog reader and writer for v91. Catalog
  groups 11–14 preserve signatures and bodies for functions, operators,
  aggregates and casts. Some entries can only be read and rewritten. The
  engine checks stored function roles and operator class identities, including
  after reopen, and preserves generated-column dependencies.
- Updated host layouts and integer bounds, expression GiST keys, page editing
  and memory accounting, integrity checks, physical rewrites and encrypted rekey.
- Added scalar calls in FROM, star-argument lookup, record field checks,
  array size annotations, stacking array subqueries and propagation of their
  element modifiers. Stored JSON paths undergo a syntax and nesting check
  after UTF-8 validation. Invalid paths report XX001. Valid bytes are preserved.

## Verification at 75c6c26fe

The Ruby 4.0.7 interpreter ran the execute API on Linux x86-64, with source
digest prefix `26f5147b7603`. The selection used each of the 22 added or
modified files under `spec/conformance/suites` from `f4763153c` to `75c6c26fe`
as a filter for the command below.

The memory run passed 11 of 22 files, with 558 of 649 records passing overall.
The reopened run passed 10 of 22, or 557 of 649 records. It exposed one extra
failure in `mode(*)` when planning a spill. Preserving the original call's
identity fixed it. At source digest prefix `5440f85f0515`, all 116 records in
`expr/star_argument` and `aggregates/ordered_set` passed in memory, reopened
plain files and reopened encrypted files. The other 20 files were outside
that rerun.

All records passed in `expr/star_argument`, `json/jsonpath_column`,
`query/scalar_from`, `subquery/array`, `types/record_comparison` and
`types/array_bounds`. Remaining failures cover domain constraints and
collation, introspection, JSON records, ordered DISTINCT ON estimates, enums
and host aggregate overloads.

The 22 window files, `ddl/create_aggregate_kernel_jed` and
`ddl/view_overloads_jed` passed all 432 records in memory and on disk.
The final `mise run ruby-native:test` selection passed all nine files
covering the API, compiled aggregates, host functions, host types, lexer,
storage, integrity, rewrites and window prefixes. The storage checks include
malformed and over-depth stored JSON paths, invalid UTF-8 and preservation of
the original text. The complete host and encrypted checks below predate
this final selection.

## Earlier verification at f4763153c

`mise run ruby-native:codegen` reproduced the checked-in catalogs. The following selections ran
on the Ruby 4.0.7 interpreter on Linux x86-64, with the execute API and
source digest prefix `80f988616819`. All three modes ran the same files with
no skips, timeouts or worker memory failures.

| Selection | Files | Memory | Reopened file | Reopened encrypted file |
| --- | ---: | ---: | ---: | ---: |
| Window suite | 22 | 308/308 | 308/308 | 308/308 |
| SQL definitions, bindings, character input, parameters and statistics | 10 | 431/431 | 431/431 | 431/431 |
| Total | 32 | 739/739 | 739/739 | 739/739 |

Reproduce with `mise run ruby-native:conformance <filter>` for each filter below
and `JED_NATIVE_FILE_TIMEOUT=75`. Use `JED_NATIVE_STORAGE=memory` or
`JED_NATIVE_STORAGE=disk`. Set `JED_NATIVE_ENCRYPTED=1` alongside disk mode
for encrypted files.

```text
window/
ddl/create_function_jed
ddl/create_operator_jed
ddl/create_operator_facts_jed
ddl/binding_definition_jed
ddl/create_aggregate_kernel_jed
ddl/view_overloads_jed
query/host_operator_facts_jed
types/character_input
params/explain_dml_params
query/statistics_time
```

`mise run ruby-native:test` passed all 81 host test files after fixing a lookup
that lost the host operator class name on reopen. The storage tests read
141 shared images and check 91 byte-exact encodes.
The rewrite tests compare 96 fixtures. Integrity checks covered 76 fixture
runs and 138 clean images. That build excluded `timezone_index_table.jed`
from the clean checks. The current results above include it. All nine encryption checks passed on rerun
after a worker allocation failure during an earlier run.

## Gaps recorded before the follow-up

The earlier four-shard memory run at `690fcb62e` covered 1,042 files. It
recorded 28,765 passing records out of 30,568, with 1,807 failure events
including file-level errors, three skipped files and three timeouts. It
predates the final operator, aggregate, binding and storage changes. It used
`JED_NATIVE_SHARD=0/4` through `3/4` and `JED_NATIVE_FILE_TIMEOUT=90`.

The wider `types/create_function_kernels_jed` suite failed in both
memory and disk runs (40/82 and 41/82 records passed). Generic, variadic,
set-returning and window kernels, transition aggregates, SQL-defined casts
and some host extensions were then incomplete. GiST edit costs, GIN and GiST
access paths, and resource accounting also differed on parts of the corpus.
There was no complete rerun across all files, both host APIs or JIT modes.
