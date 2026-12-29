# spec/design/ — subsystem design docs

Each doc explains *why* a subsystem works as it does and points at the **data** that encodes it
(the TOML tables, the fixtures). The data is authoritative; these docs are the reasoning. A design
doc plus its conformance corpus is what you need to work on a subsystem without holding the whole
engine in context (CLAUDE.md §10). A doc's own status line says what is built; open work is in
[TODO.md](../../TODO.md).

## Reading the spec

- [spec-tiers.md](spec-tiers.md) — how to read every other doc: **decisions** (change with a
  reason) vs **compatibility pins** (fixed only so cores agree) vs **unspecified**.
- [determinism.md](determinism.md) — the cross-core determinism contract, its sanctioned
  relaxations, the clock/entropy seams, and the exception ledger.
- [conformance.md](conformance.md) — the conformance corpus: format, error matching, capabilities
  and profiles.
- [codegen.md](codegen.md) — what is generated from shared data and what is hand-written per core.
- [cores.md](cores.md) — cores vs wrappers, and when a language earns a native core.
- [dependencies.md](dependencies.md) — the ledger of approved third-party dependencies.
- [compatibility.md](compatibility.md) — **unratified proposal**: the graded open-time verdict and
  in-file requirements manifest for version skew.

## Types

- [types.md](types.md) — the type system: scalars, comparison, coercion, promotion, NULL logic,
  overflow.
- [encoding.md](encoding.md) — order-preserving key encoding.
- [decimal.md](decimal.md) — exact `decimal`/`numeric`, including the fixed-width stored form.
- [float.md](float.md) — `f32`/`f64`: total order, trapping arithmetic, order-independent sums.
- [date.md](date.md), [time.md](time.md), [timestamp.md](timestamp.md), [interval.md](interval.md) — the datetime types.
- [timezones.md](timezones.md) — host-loaded time-zone data (`JTZ` bundles) and its consumers.
- [collation.md](collation.md) — linguistic collation: the UCA executor, host-loaded `JUCD` bundles,
  version skew.
- [composite.md](composite.md) — composite (row) types.
- [bpchar.md](bpchar.md) — `char(n)` / `character(n)`, the blank-padded character type.
- [enum.md](enum.md) — enum types (`CREATE TYPE … AS ENUM`, `ALTER TYPE … ADD VALUE`).
- [domain.md](domain.md) — domains (`CREATE DOMAIN`, `ALTER DOMAIN`, `DROP DOMAIN`): a base type plus
  `NOT NULL` / `CHECK` constraints checked at every assignment.
- [array.md](array.md) — array types.
- [ranges.md](ranges.md) — range types.
- [json.md](json.md) — `json` / `jsonb`.
- [jsonpath.md](jsonpath.md) — the SQL/JSON path language.

## SQL surface

- [grammar.md](grammar.md) — the SQL grammar and its deliberate narrowings.
- [functions.md](functions.md) — the function/operator catalog and its contracts.
- [arg-coercion.md](arg-coercion.md) — implicit argument coercion and overload choice.
- [string-functions.md](string-functions.md), [array-functions.md](array-functions.md),
  [range-functions.md](range-functions.md) — per-family function surfaces.
- [json-sql-functions.md](json-sql-functions.md) — JSON functions, operators and SQL/JSON syntax.
- [json-table.md](json-table.md) — `JSON_TABLE` and the record-returning JSON functions.
- [regex.md](regex.md) — regular expressions and their cost bounds.
- [formatting.md](formatting.md) — `to_char`, `to_timestamp`, `to_date`, `to_number`.
- [aggregates.md](aggregates.md) — aggregates, `GROUP BY`, `HAVING`.
- [window.md](window.md) — window functions.
- [cte.md](cte.md), [recursive-cte.md](recursive-cte.md), [writable-cte.md](writable-cte.md) —
  `WITH` in its three forms.
- [merge.md](merge.md) — `MERGE`.
- [upsert.md](upsert.md) — `INSERT … ON CONFLICT`.
- [constraints.md](constraints.md) — `NOT NULL`, `DEFAULT`, `CHECK`, `UNIQUE`, foreign keys,
  `EXCLUDE`.
- [deferrable-constraints.md](deferrable-constraints.md) — **design only, awaiting decisions**:
  `DEFERRABLE` constraints and `SET CONSTRAINTS`.
- [generated-columns.md](generated-columns.md) — stored and virtual generated columns.
- [sequences.md](sequences.md) — sequences, `serial`, identity columns.
- [views.md](views.md) — views, including updatable and recursive views.
- [materialized-views.md](materialized-views.md) — materialized views: stored rows, `REFRESH`, indexes.
- [alter.md](alter.md) — `ALTER TABLE`.
- [create-table-as.md](create-table-as.md) — `CREATE TABLE … AS`.
- [temp-tables.md](temp-tables.md) — session-local temporary tables.
- [attached-databases.md](attached-databases.md) — attaching other databases to one handle.
- [introspection.md](introspection.md) — the `jed_*` catalog relations.
- [error-fields.md](error-fields.md) — structured error fields (detail, hint, position, …).
- [index-dependencies.md](index-dependencies.md) — persisted dependencies of expression keys and
  partial-index predicates.
- [unparsable-definitions.md](unparsable-definitions.md) — stored SQL this binary cannot parse.

## Indexes

- [indexes.md](indexes.md) — secondary B-tree indexes (expression, partial, unique).
- [gin.md](gin.md) — GIN inverted indexes.
- [gist.md](gist.md) — GiST and `EXCLUDE` constraints.

## Planning and execution

- [planner.md](planner.md) — the planner's passes, rule inventory and access-path policies.
- [plan-replay.md](plan-replay.md) — strict diagnostic plan requests and native capture.
- [plan-controls-investigation.md](plan-controls-investigation.md) — design alternatives for plan selection and statement reuse.
- [estimator.md](estimator.md) — the deterministic cardinality and cost estimator.
- [statistics.md](statistics.md) — `ANALYZE` and column statistics.
- [multicolumn-statistics-investigation.md](multicolumn-statistics-investigation.md) — filtered join keys, collection overhead and plan replay.
- [explain.md](explain.md) — `EXPLAIN` rendering.
- [cost.md](cost.md) — the deterministic cost meter: units, accrual rules, ceilings.
- [memory.md](memory.md) — memory admission: scalar, query-memory and committed-storage accounts.
- [spill.md](spill.md) — spill-to-disk for sorts, hash joins, aggregation and `DISTINCT`.
- [streaming.md](streaming.md) — the pull-based result cursor.

## Storage

- [storage.md](storage.md) — the storage seam and page model; bytes are in
  [../fileformat/](../fileformat/).
- [hosts.md](hosts.md) — the `BlockStore` interface and the host catalog (memory, file, OPFS).
- [transactions.md](transactions.md) — single writer, immutable snapshots, the transaction surface.
- [validated-cow.md](validated-cow.md) — the one-barrier validated copy-on-write commit.
- [pager.md](pager.md) — the buffer pool and demand paging.
- [bplus-reshape.md](bplus-reshape.md), [packed-leaf.md](packed-leaf.md),
  [lazy-record.md](lazy-record.md) — the B+tree and its resident leaf forms.
- [leaf-structural.md](leaf-structural.md) — the compact leaf (format v52) and held options.
- [leaf-write-cost.md](leaf-write-cost.md) — write costs on dense leaves.
- [large-values.md](large-values.md) — overflow chains and compression.
- [deferred-interior.md](deferred-interior.md), [manifest-crc32.md](manifest-crc32.md) — format v53.
- [catalog-tree.md](catalog-tree.md) — the catalog as a copy-on-write tree (format v56).
- [incremental-reclaim.md](incremental-reclaim.md) — incremental free-list reclamation.
- [integrity-check.md](integrity-check.md) — the integrity check and `jed check`.
- [locking.md](locking.md) — file locking and multi-process ownership.
- [page-service.md](page-service.md) — one owner process serving pages to clients, locally or over
  SSH; the wire contract is [../pageservice/](../pageservice/README.md).
- [encryption.md](encryption.md) — encryption at rest; bytes in
  [../fileformat/encrypted.md](../fileformat/encrypted.md).
- [replication.md](replication.md) — **not built**: block-shipping replication.
- [operational-durability.md](operational-durability.md) — **unratified proposal**: group commit
  with a durable acknowledgement, `pause_writes`, the public backup name, and replicas that
  acknowledge so a commit can wait for one.

Historical records: [durable-commit-experiments.md](durable-commit-experiments.md),
[free-list-kept-chain.md](free-list-kept-chain.md) (closed),
[leaf-encodings-experiment.md](leaf-encodings-experiment.md) (measurement only).

## Host API and embedding

- [api.md](api.md) — the host API across cores.
- [rust-api-proposal.md](rust-api-proposal.md) — **unratified proposal**: an idiomatic revision of the
  Rust host API.
- [change-notifications.md](change-notifications.md) — `data_version` and the post-commit hook.
- [session.md](session.md) — sessions, the configured host context.
- [environment.md](environment.md) — the immutable `Environment` of outside inputs.
- [entropy.md](entropy.md) — the host-injected randomness and clock seam.
- [extensibility.md](extensibility.md) — host functions, composite types and the host-extension
  framework.
- [host-types.md](host-types.md) — host types, casts, operators and GiST opclasses.
- [layout-classes.md](layout-classes.md) — **decided, not built**: one scalar type model for
  built-in and host types, keyed on layout classes, with room for SIMD column kernels.
  See also the [Go typed execution review and plan](go-typed-execution.md).
- [builtin-registration.md](builtin-registration.md) — **decided, being built**: jed's types, functions,
  operators and casts registered through the public API, so a built-in differs from a host
  registration only in being registered automatically; audit, gaps, decisions, delivery order.
- [ts-runtime.md](ts-runtime.md) — the async TypeScript runtime for browsers and Node.
- [ts-api.md](ts-api.md) — an idiomatic TypeScript application API.
- [cli.md](cli.md) — the `jed` CLI.
- [ruby.md](ruby.md) — the Ruby gem.

## Testing and performance

- [simulation-testing.md](simulation-testing.md) — deterministic simulation of storage, commit and
  recovery.
- [concurrency-testing.md](concurrency-testing.md) — the shared schedule and process corpora.
- [mutation-testing.md](mutation-testing.md) — mutation testing the Go core.
- [benchmarks.md](benchmarks.md) — the benchmark harness and recorded results.
- [query-compilation-investigation.md](query-compilation-investigation.md),
  [execution-specialization-experiments.md](execution-specialization-experiments.md) — research on
  query specialization, with per-core proposals:
  [go](go-execution-specialization.md), [rust](rust-expression-specialization.md),
  [ts](ts-expression-specialization.md).

## Frozen native experiments

Opt-in and not updated by new features (CLAUDE.md §2):
[Ruby](ruby-native-experiment.md) ([runtime compilation](ruby-runtime-compilation.md)),
[Swift](swift-native-experiment.md) ([scope](swift-native-scope.md),
[host matrix](swift-native-host-matrix.md), [crypto](swift-native-crypto.md),
[performance](swift-native-performance.md)),
[C#](csharp-native-experiment.md) ([scope](csharp-native-scope.md),
[host matrix](csharp-native-host-matrix.md), [crypto](csharp-native-crypto.md)),
[Java](java-native-experiment.md) ([scope](java-native-scope.md)),
[Haskell](haskell-native-experiment.md).
