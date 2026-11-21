# spec/design/ — subsystem design docs (the "why")

Prose rationale for each subsystem. A design doc plus the relevant conformance corpus is
what an agent needs to work a subsystem without holding the whole engine in context
(CLAUDE.md §10).

Each doc explains *why* a decision was made and points at the **data** that encodes it
(the TOML tables, the fixtures). The data is authoritative; these docs are the reasoning.

## Contents

- [types.md](types.md) — the type system: scalar set, comparison/coercion/promotion,
  three-valued NULL logic, integer overflow, and order-preserving key encoding.
- [grammar.md](grammar.md) — the SQL grammar: W3C-style EBNF notation, keywords as
  non-reserved identifiers, the deliberate narrowings, and how the grammar grows.
- [functions.md](functions.md) — the function/operator catalog: the family-based operand
  contract, the truth-value result types, NULL propagation vs detection, and how it grows.
- [arg-coercion.md](arg-coercion.md) — implicit argument coercion for scalar functions: the
  compare.toml cost table, the cheapest-conversion pass over built-in and host overloads, why an
  integer takes the `decimal` overload, and the capture check.
- [codegen.md](codegen.md) — the codegen "middle path": what is generated (data-shaped
  descriptor tables) vs hand-written (parser/executor/evaluator), the drift gate, and the
  per-core cross-check.
- [conformance.md](conformance.md) — the conformance corpus: sqllogictest-style format,
  structured-error matching, the tier + capability-flag system, and determinism rules.
- [dependencies.md](dependencies.md) — the ledger of approved third-party dependencies: exact
  pins, approval dates, the CLAUDE.md §14 clause each rests on, and their scope.
- [spec-tiers.md](spec-tiers.md) — how to read every other doc: **decisions** (what jed means;
  change with a reason) vs **compatibility pins** (fixed only so cores agree; change freely in all
  cores at once) vs **unspecified** (no observable depends on it), the default tier by subject, the
  paragraph labels, persisted pins, and what hosts may rely on across versions.
- [determinism.md](determinism.md) — the determinism contract decomposed into four
  guarantees, the taxonomy of sanctioned relaxations (underspecified order, boundary inputs,
  approximate/float, identity, plan/parallelism), the clock/entropy seams, the
  no-contamination invariant, and the exception ledger (CLAUDE.md §2/§8/§10/§13).
- [encoding.md](encoding.md) — order-preserving key encoding: the `int-be-signflip` rule,
  the nullable presence tag (NULLs-last, the PostgreSQL model), composition, and descending
  order.
- [collation.md](collation.md) — linguistic collation (design only): a jed-owned UCA executor
  + compiler with **no tables vendored in the binary** — collations are a first-class **portable
  artifact** (extract from the host / compile / save / open / import-export), **baked into the
  database file** by default (so a collated index can never drift/corrupt across machines/versions)
  with a name+hash **reference mode** opt-out, and an optional **provenance description**; the
  per-database default collation, sort-key key encoding, deterministic-vs-nondeterministic
  collations, and the slice plan.
- [compatibility.md](compatibility.md) — compatibility & versioning (**UNRATIFIED PROPOSAL**, not a
  spec — forward-looking):
  the legible graded-open verdict (full / reduced-read-only / refused-with-a-reason), the in-file
  requirements manifest, read-vs-write dependency tagging, the heap-scan read-degradation, and the
  unification of collation skew + function drift; the model views / functional indexes / generated
  columns / host functions register into (CLAUDE.md §13).
- [generated-columns.md](generated-columns.md) — stored generated columns (`GENERATED ALWAYS AS
  (expr) STORED`): admission of the expression, the INSERT row-build order, the UPDATE recompute
  rule, the ALTER TABLE forms, `jed_columns.generation_expression`, and the v55 column flag bit.
- [unparsable-definitions.md](unparsable-definitions.md) — stored SQL (a view, `CHECK`, expression
  `DEFAULT`, expression or partial index) that this binary's parser rejects, as when a newer jed wrote
  it: the load keeps the object unparsed and byte-for-byte, only statements that need it fail with
  `XX003`, reads skip such an index, and every drop works.
- [formatting.md](formatting.md) — PostgreSQL's data-type formatting functions (`to_char` over
  datetimes, intervals, and numbers; `to_timestamp`, `to_date`, `to_number`): `formatting.c`
  transcribed byte for byte over UTF-8, the template vocabulary as shared codegen'd data, C-locale
  behavior with no locale, C `printf` reproduced from a float's exact value, and the ledgered
  divergences.
- [timezones.md](timezones.md) — time zones for `timestamptz` (design decided, not yet built):
  the **host-loaded `JTZ` bundle** (manifest + per-zone **RFC 8536 TZif** sections + alias links,
  byte format in [../tz/README.md](../tz/README.md)), the privileged `LoadTimeZoneData` environment-builder seam, the
  per-core TZif reader, and the single `AT TIME ZONE` consumer — copying collation's host-load model.
  `timestamptz` is UTC, so plain column indexes need no timezone data. Derived expressions
  use the persisted pins and rebuild contract in [index-dependencies.md](index-dependencies.md).
- [storage.md](storage.md) — the storage seam: block interface, page model, and the
  root-pointer-swap commit model (CLAUDE.md §3/§9).
- [hosts.md](hosts.md) — the formal storage-host (`BlockStore`) interface: the five-method
  byte device every host implements, the host catalog (in-memory / file / OPFS), and where
  the encryption codec and replication tee sit relative to the seam (CLAUDE.md §9).
- [locking.md](locking.md) — file locking and multi-process ownership: the stable `protocol-v2`
  bundle (`presence` + `arrival` locks), one owner holding `presence EX` that alone touches the file,
  the `auto`/`exclusive`/`none` modes, and owner-only reclamation/compaction (CLAUDE.md §9).
- [page-service.md](page-service.md) — the page service (**ratified; being built in phases**): one owner process touches the file and
  serves pages and whole-commit deltas to client processes, each running its own engine, over a local
  socket or SSH, with ownership handoff — it replaced the earlier shared mode as a clean break and
  carries remote access, backup, and replication (CLAUDE.md §9).
  The wire contract (message catalog, framing, byte fixtures) is [../pageservice/](../pageservice/README.md).
- [replication.md](replication.md) — replication by block-shipping the per-commit page-delta
  (no WAL — copy-on-write already gives atomicity + concurrency): the change record, the
  replica apply recipe, keyless replicas, PITR at commit granularity, and the write-amplification
  trade (CLAUDE.md §9).
- [encryption.md](encryption.md) — encryption at rest (a deferred door): a page codec above
  the seam, envelope encryption and separate credential/data-key rotation, open crash/fork-safe
  nonce rules, authenticated metadata, page-sized AEAD measurements and the §14 dependency gate.
- [api.md](api.md) — the host/embedding API: open/create/commit/close a database file,
  prepare/execute/query, the `Rows` cursor, `$N` bind parameters, and the structured-error
  surface — the same shape across cores (CLAUDE.md §1/§2).
- [integrity-check.md](integrity-check.md) — the integrity-check host API (**landed: reference, fixtures, all three cores, every index kind, constraints, `jed check`**):
  SQLite-style `quick`/`full` checks of a live database's pages, trees, space accounting, index ↔
  table agreement, and constraints, returning findings that are a cross-core contract; `jed check`.
- [ts-runtime.md](ts-runtime.md) — proposed async-only public JS API for browser and Node:
  off-thread execution, one TS core with platform adapters, bounded transport, cancellation,
  transaction scheduling and page/crypto suspension; not implemented or ratified.
- [planner.md](planner.md) — the deterministic logical/rewrite/physical planner stages,
  current rule inventory, access-path policies, and optimizer extension points.
- [estimator.md](estimator.md) — the implemented Path-B plan-time cardinality/cost contract:
  exact arithmetic, canonical inputs and defaults, complete candidate ordering, bounded join
  search, and statistics-aware estimates.
- [statistics.md](statistics.md) — deterministic transactional `ANALYZE`, bounded NDV/MCV/histogram
  collection, retained staleness, v29 persistence, estimator use, and `jed_statistics`.
- [explain.md](explain.md) — deterministic, corpus-assertable rendering of the selected physical
  plan, its `est_rows`/`est_cost`, and actual ANALYZE cost.
- [cost.md](cost.md) — the deterministic cost-accounting seam: the unit schedule as data,
  the cross-core accrual rules, the counter representation, and the landed ceiling/abort
  (CLAUDE.md §13).
- [cores.md](cores.md) — what counts as a core vs. a wrapper, when to add the next core,
  and which languages add new divergence (the selection rule behind CLAUDE.md §2).
- [extensibility.md](extensibility.md) — host extensibility (Phase 9): the PostgreSQL-style
  catalog type system, host-defined functions, composite types, and core scalar types — and
  why the system/extension line moves to *who owns cross-core determinism* rather than
  vanishing (CLAUDE.md §2/§8/§10/§13).
- [decimal.md](decimal.md) — the exact `decimal`/`numeric` type: representation, PG result-scale
  rules, half-away-from-zero rounding, e-notation literals, and the `decimal_work` cost unit.
- [float.md](float.md) — the binary floats `f32`/`f64`: the PG total order, the trapping
  arithmetic kernel, the order-independent canonical-fold SUM/AVG, and the `R` render tag.
- [timestamp.md](timestamp.md) — `timestamp`/`timestamptz`: the i64-microsecond instant model,
  literal parsing, infinity sentinels, and the (no-time-zone-db) scope.
- [interval.md](interval.md) — the `interval` span (months/days/micros): the input subset, PG
  render, the canonical 128-bit comparison, and interval/timestamp arithmetic.
- [composite.md](composite.md) — composite (row) types (`CREATE TYPE … AS (…)`): the first
  user-defined type, the open `Type { Scalar | Composite }`, the recursive value codec + null
  bitmap, element-wise 3VL comparison, the all-fields `IS NULL` rule, and `record_in`/`record_out`.
- [array.md](array.md) — array types (`T[]`): the second container axis, the **structural**
  `Array(Box<Type>)`, shape-as-a-value-property (PG-faithful), the compact null-bitmap value codec
  (no per-element prefix), btree-NULL element comparison (not composite 3VL), and `array_in`/`array_out`.
- [constraints.md](constraints.md) — column/table constraints: `NOT NULL`, `DEFAULT` (constant +
  expression), `CHECK`, and `UNIQUE` (a UNIQUE constraint *is* its backing unique index).
- [indexes.md](indexes.md) — secondary indexes: the catalog reshape (pk ordinal list + per-table
  index lists), index B-trees, the unique flag, and equality-prefix/trailing-range planner bounds.
- [aggregates.md](aggregates.md) — `COUNT`/`SUM`/`MIN`/`MAX`/`AVG`, `GROUP BY`, and `HAVING`: PG
  widening, the grouping-error rule, NULL handling, and determinism.
- [window.md](window.md) — window functions (`OVER`): the post-aggregation window stage, partition/
  order/peer determinism, ranking/offset/aggregate-window/frame functions, `42P20`, and the
  six-slice ladder (S0 `row_number` → ranking → offset → aggregate-windows → frames → named windows).
- [pager.md](pager.md) — the per-core buffer pool / demand paging (P6.4): a bounded page cache
  with eviction above the block seam, the `cache_bytes` budget, and logical-cost invisibility.
- [catalog-tree.md](catalog-tree.md) — proposal: store the catalog as a copy-on-write tree keyed by
  entry instead of one chain rewritten whole, with the measurements and the Go prototype
  (§9); now format v56, landed in all three cores, the Ruby reference and the goldens.
- [spill.md](spill.md) — streaming + spill-to-disk operators: the `ORDER BY` external merge sort
  bounded by `work_mem`; grace-hash spill for the landed in-memory hash join, spilling hash
  aggregate, and spilling DISTINCT are follow-ons.
- [streaming.md](streaming.md) — the true streaming result cursor (design): making `Rows` a pull
  source — non-blocking pipeline streams lazily, blocking operators buffer-then-stream — with
  PG-faithful snapshot pinning, the cost-invariant-under-full-drain contract, and the VDBE-forward
  pull scan cursor (the lazy page/large-value decode it builds on already landed).
- [large-values.md](large-values.md) — out-of-line overflow chains + transparent LZ4 compression
  for over-`RECORD_MAX` values, and the `value_compress`/`value_decompress` cost units.
- [transactions.md](transactions.md) — the single-writer / immutable-snapshot model and the SQL
  surface (`BEGIN`/`COMMIT`/`ROLLBACK`, `READ ONLY`/`READ WRITE`, failed-block poisoning).
- [entropy.md](entropy.md) — the host-injected random + clock seam behind `uuidv4`/`uuidv7` and
  `now()`/`current_timestamp`/`clock_timestamp()`, kept deterministic-given-the-seam.
- [environment.md](environment.md) — one explicit `Environment` holding every outside input except
  storage (Unicode/time-zone data, host functions, entropy, clock), immutable once built, replacing
  process-global loaded data and per-handle setters (landed).
- [cli.md](cli.md) — the `jed` CLI host program: the TUI + script runner, output formats, CSV
  import, `--dump`, and `--readonly` (a host of the engine, not a core).
- [benchmarks.md](benchmarks.md) — the wall-clock benchmark harness comparing the three cores
  against PostgreSQL and SQLite (deliberately outside `mise run ci`, answers still cross-checked).
- [mutation-testing.md](mutation-testing.md) — mutation-testing the Go core (`mise run mutation`,
  `impl/go/cmd/mutate`): inject deliberate bugs and check the conformance corpus catches each;
  a surviving mutant is untested logic, located to a line (an analysis tool, outside `mise run ci`).
- [simulation-testing.md](simulation-testing.md) — deterministic simulation testing (**S1–S6
  landed** in all three cores): seeded multi-session histories over a fault-injecting simulated disk, checked by a
  generation-history oracle, a durability floor, structural invariants, and cross-core agreement on
  byte-identical crash images; targets the storage/commit/recovery state machine.
