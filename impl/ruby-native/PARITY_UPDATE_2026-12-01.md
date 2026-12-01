# Parity update (2026-12-01)

The maintainer requested this refresh against supported-core source revision
`637bd3e7a` (format v56). The work started at `6b2ffb613` and was rebased onto
`cc38ecbc0` (the `index_fetch` cost unit), then onto `e78b0983f` (the `BETWEEN`
conjunct-order corpus files), and finally onto `26998b644`: master's
`17fbe87a2`, `cf4f1018a` and `5529f4deb` (histogram interpolation) with those
`BETWEEN` files on top, and last onto `637bd3e7a` (uncorrelated subqueries folded in
every clause). The previous semantic baseline was `3e5962f9a` (format
v53, recorded by the [November 13 report](PARITY_UPDATE_2026-11-13.md)); that report
and the historical performance measurements remain unchanged. Ruby remains an
opt-in experiment, outside the Rust/Go/TypeScript differential set and automatic
future feature maintenance.

## Changes

Storage (formats v54, v55 and v56):

- v54: leaf column region kind 6, base plus offsets with up to 16 exceptions,
  encoded by the least-size layout rule and decoded with its validation rules.
- v55: the column `flags` bit 7 `is_generated` for scalar, composite, array and
  range columns, with the `XX001` combinations.
- v56: the catalog is a copy-on-write B+tree of keyed entries (database entry,
  table definition and table state entries, statistics, views). A commit deletes
  and puts only the entries whose bodies changed; a relaxed or page-client commit
  with no tree page to write puts the database entry. Catalog interiors take the
  deferral steps 5–7 (the node at the migration page, retention, the fallback), and
  the migration page is computed from the committed free list. From-scratch images
  (create, compaction, backups, rekey, serialization) build the tree from its
  entries; load enforces the key, state-entry and page-flag rules; the integrity
  check reads catalog nodes from the device; foreign commits list orphaned catalog
  pages.
- The encryption review fixes of `14c0fd375`: the owner serves and backs up its
  held key block, refuses a client commit naming the other file variant (`08P01`),
  creates rewrite temp files exclusively with the database's permission bits, and
  a writable open removes a stale `<path>.jedtmp`.

SQL:

- Plan-time constant folding (planner.md §3.7) for filters, HAVING, select lists
  and EXPLAIN, with the AND/OR operand drops. An independent subquery's value is
  never a plan-time constant, and a dropped operand returns its hoisted subquery's
  charge. A bare parameter cast to `text`, `bytea`, `uuid`, `json`, `jsonb` or a
  datetime type takes that type with no run-time cast node (api.md §5).
- Stored generated columns (generated-columns.md): the surface, admission,
  writes through INSERT, UPDATE, ON CONFLICT, MERGE, views and FK actions,
  the ALTER TABLE forms, `jed_columns.generation_expression`, the EXECUTE
  preflight and persistence.
- `type(p[, s]) '…'` typed literals; `generate_series(numeric, …)` with its
  costs and EXPLAIN cardinality; a GROUP BY term parsed as one expression.
- The in-memory aggregate group-table account takes one integer grouping
  expression on the safe-to-discard allowlist (memory.md §5.4, cost.md §6.1).
- The bounded-spill emission of a grouped result read through a cursor accrues
  each produced row before guarding its output expressions, as the eager row path
  does. This fixes a disk-only `max_cost` boundary in
  `aggregates/lane_key_having.test` that failed at the baseline too.
- `index_fetch` (cost.md §3, weight 32, generated from `spec/cost/schedule.toml`):
  charged with the `page_read` of every table row point-fetched after a secondary
  B-tree, GIN or GiST hit (eager and interval gathers, the ordered index walk, keyed
  FK child gathers) and counted by the estimator for every index-fetching
  candidate, including the GIN statistics estimate. A boolean `FALSE` GIN query
  element is no longer dropped; `'{f}'` containment had fallen back to a full scan.
- A grouped statement's own result now takes the cursor's projection schedule under
  every host API: its rows are sorted, then each produced row accrues before its
  output expressions are evaluated at guarded points. Under the materializing
  `execute` API this path used to project before the sort, so an `ORDER BY` alias of
  a correlated subquery ran the subquery once instead of twice
  (`subquery/correlated_grouped.test:85`, cost 64 instead of 118) and a ceiling equal
  to the cost completed (`aggregates/lane_key_having.test:197`). Both failed at the
  baseline too, under `execute` only. Nested and data-modifying statements keep their
  former schedule.
- An aggregate `BETWEEN` subject (`HAVING count(*) BETWEEN 2 AND 20`, or in a grouped
  select list) is two aggregate calls, each accumulated and charged as the written-out
  `count(*) >= 2 AND count(*) <= 20` is (grammar.md §21, `e78b0983f`). The parser
  writes such a `BETWEEN` out with a copy of its subject, so both calls are collected
  for every group; it had been one call, 600 units low over 600 rows. Both the
  interpreted and the compiled-aggregate paths are covered (`expr/between_conjunct_order`
  and its EXPLAIN file pass with compilation `auto` and `immediate`).
- Histogram interpolation (`5529f4deb`, statistics.md §6.2): a range probe inside a
  histogram bucket sits at `floor(S × (v − lo) / (hi − lo))` of that bucket, `S` =
  1,000,000 from `spec/cost/estimator.toml` (now generated into `EstimatorData`), for
  `i16`/`i32`/`i64`, `date`, `timestamp`, `timestamptz` and `decimal`. Integers, dates and
  timestamps use their stored integers (±infinity are the extreme sentinels) with
  Ruby's exact Integer arithmetic; `decimal` uses an exact rational floor. Every other
  type keeps the step CDF; a paired range is `cdf(upper) − cdf(lower complement)`.
- Uncorrelated subqueries fold once in every clause (`637bd3e7a`, cost.md
  "Subqueries"). Ruby already hoisted each subquery once; two rules were missing. A
  select-list, `HAVING` or `ORDER BY` subtree that structurally matches a subquery-bearing
  `GROUP BY` key, or an `ORDER BY` key matching a `DISTINCT ON` key, is now that key's own
  node, so its subquery runs once (`key_subqueries.rb`). A window aggregate with `FILTER`
  over the default frame (a running aggregate, or the whole partition with no `ORDER BY`)
  is one pass: a row whose frame equals the previous row's reuses its result, so each frame
  row is visited and filtered once, as for an unfiltered aggregate; an explicit frame with
  `FILTER` still re-folds each row's frame.
- A plan-time fold uses a private meter: it reaches neither a cursor session's
  lifetime account nor a host batch's capture. Host tests that relied on a constant
  `OR FALSE` or an unbound `1 + 2` now use an operand folding cannot remove.

The runtime-compilation emitter is unchanged. Folded literals of types it does not
embed (decimal, float, bytea, uuid, arrays) keep the interpreted path, so its
supported forms and costs are unchanged.

## Verification

The inventory is 779 SQL files (781 on `e78b0983f`), 123 database fixtures, 78 opt-in host-test files and
32 process scenarios. Verification uses interpreter Ruby 4.0.7 on Linux; the corpus
runs were split by suite across parallel workers, each with a 600 s per-file timeout,
and every mode ran once under each host API with identical counts.

| Audit | Before (unchanged core, `6b2ffb613` corpus, `query` API) | After (`cc38ecbc0` corpus; `execute` and `query` APIs each) |
|---|---:|---:|
| Memory SQL/concurrency corpus | 21,786 / 22,171 (25 files failed whole) | 22,564 / 22,564 |
| Plaintext disk corpus | 19,653 / 20,037 | 20,311 / 20,311 |
| Encrypted disk corpus | 19,844 / 20,002 | 20,276 / 20,276 |
| Host/storage test files | — | 78 / 78 |
| Ruby/Go/Rust process pairings (160 with Ruby) | — | 288 / 288 |

Against the `cc38ecbc0` corpus before `index_fetch` was implemented, the memory corpus
passed 22,079 / 22,564; the 485 failures were the re-pinned costs and the
index-path choices the new unit changes.

On `e78b0983f` (781 files, the two `BETWEEN` files added), the full memory corpus under
the `execute` API passes 22,601 / 22,601 (2 shared skips, no timeouts), and the two new
files pass 37 / 37 records in memory and disk mode under both APIs, with runtime
compilation `auto` and `immediate`. The disk and encrypted runs above were not
repeated on this revision; the `BETWEEN` change is confined to the parser's tree for
an aggregate subject.

On `26998b644` (781 files), the full memory corpus passes 22,626 / 22,626 under the
`execute` API and 22,626 / 22,626 under `query` (2 shared skips each, no timeouts, no
failures), with `JED_NATIVE_FILE_TIMEOUT=600` and `JED_NATIVE_MEMORY_BYTES=2147483648`:
the grown `statistics_estimates_p9.test` (a 100,000-row orders table) peaks at about
700 MB of worker RSS and exceeded the runner's 512 MiB per-worker cap of the time. The
runner's default cap (`JED_NATIVE_MEMORY_BYTES`) is now 1 GiB, so that file passes
without an override: 66 / 66 records under `execute` (peak RSS 680 MB) and 66 / 66 under `query` (635 MB). All 78
host-test files pass. Disk, encrypted and process runs were not repeated on this
revision; the change is confined to the estimator's histogram position.

On `637bd3e7a` (782 files), with the default worker cap and `JED_NATIVE_FILE_TIMEOUT=600`,
the full memory corpus passes 22,653 / 22,653 under `execute` and 22,653 / 22,653 under `query` (2 shared
skips each, no timeouts, no failures), including `subquery/fold_clauses.test` and the
re-pinned `aggregates/group_by_expr.test`. All 78 host-test files pass.

Before the refresh, every failing record and file was a new or changed corpus
entry or a v56 fixture the v53 reader rejected; the one exception is the disk-only
`lane_key_having.test:197` boundary above. All runs report zero unsupported files,
timeouts and memory-limit terminations; the skipped files are the shared
memory/plaintext/encrypted exclusions.

Byte compatibility: all readable shared fixtures decode, the malformed ones
(including `malformed_generated_flags.jed`) are rejected, all table goldens
re-encode byte-exact (including `generated_table.jed`, `multiway_split.jed` at page
size 512 and the 96-table `encrypted_catalog.jed`), and the 50 integrity fixture
runs match their JSON. `mise run ruby-native:go-byte-parity` (new, opt-in) runs
three SQL histories of 259, 412 and 920 statements through the Go and Ruby process
actors and finds the files page-for-page identical, covering multi-level catalogs,
drops, migration of the top page, table and catalog deferral and reclamation.
`synchronous = off` is left out because its flush batching depends on wall-clock
time. The process corpus ran on the final source, with the Go and Rust actors rebuilt
at `cc38ecbc0` offline from cached dependencies.

No dependency was added, the PostgreSQL oracle was not rerun, and no benchmark or
performance claim is made; benchmark evidence remains historical.

Reproduction. The runner's default per-file timeout (`JED_NATIVE_FILE_TIMEOUT`, 10 s)
times out about seven heavy files on this machine (`index_key_set`, `inl_key_set`,
`inl_key_set_explain`, `statistics_estimates_p9`, `statistics_gin_terms`,
`leaf_multiway_split`, `decimal_fixed_width`), so every run below sets 600 s. Each
mode runs under both host APIs (`JED_NATIVE_QUERY_API=execute`, the default, and
`query`), whose cost and errors must agree:

```sh
for api in execute query; do
  JED_NATIVE_QUERY_API=$api JED_NATIVE_FILE_TIMEOUT=600 mise run ruby-native:conformance
  JED_NATIVE_QUERY_API=$api JED_NATIVE_STORAGE=disk JED_NATIVE_LOCKING=exclusive \
    JED_NATIVE_FILE_TIMEOUT=600 mise run ruby-native:conformance
  JED_NATIVE_QUERY_API=$api JED_NATIVE_STORAGE=disk JED_NATIVE_LOCKING=exclusive \
    JED_NATIVE_ENCRYPTED=1 JED_NATIVE_FILE_TIMEOUT=600 mise run ruby-native:conformance
done
JED_NATIVE_TIMEOUT=600 mise run ruby-native:test
mise run ruby-native:process:build
mise run ruby-native:process:rust-build
JED_PROCESS_CORES=ruby-native,go,rust mise run ruby-native:process
mise run ruby-native:go-byte-parity
```

## Remaining experimental limitations

The [previous omissions](PARITY_UPDATE_2026-11-13.md#remaining-experimental-limitations)
remain. In addition:

- The engine commits only when its exported state changed, so a statement that
  changes nothing visible (`setval` to the current value) does not commit in Ruby
  while the supported cores do. Transaction ids and file bytes then differ; nothing
  visible through SQL does.
- The file domain has no memory.md §8.3/§8.7 repair exemption or forced
  compaction; it only refuses live-page growth.
- The integrity check does not re-encode the catalog (`catalog_mismatch`).
- `JedNative::SeededRandom` stays public because the host tests use it; the spec
  makes the seeded source repository tooling, not an embedding API.
- Ruby has no columnar aggregate lane: the expression-key/HAVING widening of
  `81fbb4a02` is reproduced only in the memory accounting that the corpus observes.
- Constant folding is applied at the resolution sites the corpus exercises
  (filters, HAVING, select lists, EXPLAIN); expression-index keys are not folded.

Production delivery, promotion, and performance comparisons are separate decisions.
