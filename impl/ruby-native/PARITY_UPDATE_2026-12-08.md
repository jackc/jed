# Parity update (2026-12-08)

The maintainer requested this refresh against supported-core source revision
`6788ec9b6` (format v75). The previous semantic baseline was `637bd3e7a` (format v56,
recorded by the [December 1 report](PARITY_UPDATE_2026-12-01.md)); that report and the
historical performance measurements remain unchanged. Ruby remains an opt-in
experiment, outside the Rust/Go/TypeScript differential set and automatic future
feature maintenance. Every behavior-changing commit in
`git log 637bd3e7a..6788ec9b6 -- spec impl/rust impl/go impl/ts` (through `756a8a587`, flat `ARRAY[…]` elements unified by COALESCE's rule) was ported from the
spec docs, with the supported cores used only as pattern references. Only
`impl/ruby-native/` and this experiment's design doc changed.

## Changes

Storage (formats v57–v75):

- v74/v75: the per-file type directory (catalog group 10) and type references
  (code 26 ‖ u16 index ‖ i32 typmod) for every scalar column, composite field, array
  element and range element; the 19 preloaded entries with their class codes; signed
  and packed typmods; two-pass catalog encoding; the retired scalar codes 1–25 are
  rejected. v72 bool bit regions (leaf region kind 7). Date and timestamp bodies are
  Unix-epoch as format.md states (the Ruby reader had read `date_table` as 2054).
- v57 enums, v58 domains, v59 array element typmods, v60 `char(n)`/`bpchar`, v61 signed
  numeric scales and the 16-byte decimal slot, v62 virtual generated columns and v63
  materialized views (view flags and the matview pairing checks), v64 GIN category
  byte and empty item, v65 partial and multi-column GiST, v66 `time`, v67 host types
  (`inet`/`cidr`), storable `jsonpath`.
- Two copy-on-write fixes found by the byte-parity and process checks: a catalog
  delete that merges (or merges then splits) clears the interior's origin as format.md
  *Deferral* step 2 requires, rather than comparing separator bytes; and a single root
  leaf whose rows hold external value forms is re-read from its written page
  (large-values.md §15.2), so a later rewrite keeps their overflow chains. A new
  `root_leaf_chains` scenario in `tools/go_byte_parity.rb` covers the second.
- Disk mode erases domain columns to their base in the commit plan's table metadata
  (a domain column in a table with a primary key failed to read back after commit).
- Integrity check: domain re-checks (`domain_violation`, `domain_check_error`), typmod
  checks for the new types, `leaf_not_canonical`, `exclusion_violation`,
  `missing_host_type`, NOT NULL composite fields, host GiST bound containment.

Types and DDL:

- `CREATE TYPE … AS ENUM`, `ALTER TYPE … ADD VALUE`, enum sort keys, casts and the
  enum functions; `CREATE/ALTER/DROP DOMAIN` with check plans at every assignment
  site, erasure at declaration sites and the nesting cap; `char(n)`/`bpchar`; `time`
  with `LOCALTIME`/`LOCALTIMESTAMP` and typmod'd datetime literals; array element
  typmods; wide/signed decimals; storable `jsonpath` columns.
- Materialized views (CREATE/REFRESH/ALTER/DROP, the 55000 not-populated check,
  privileges, reopen) and virtual generated columns with the generated-column ALTER
  forms.
- Host types and layout classes (host-types.md, layout-classes.md, extensibility.md):
  the Environment host-type registry (varbytes, `bytes(n)`, int16/32/64 and bool
  classes; custom keys; not-comparable types; categories; typmods and class rules;
  registered casts; host operators including `<<=`/`>>=`; GiST operator classes),
  the `inet` and `layouts` example extensions and the corpus `# load-extension:`
  directive, host values through the host API and both query APIs, lane kernels and
  host aggregates (FILTER, DISTINCT, ORDER BY, OVER, ROLLUP, HAVING), unavailable
  types on reopen, `uuid`/`bytea` as preloaded types.
- ON CONFLICT expression elements, several arbiters and inference through a view;
  DO UPDATE through a view's visibility check; recursive-CTE set-operation and
  derived-table terms with PostgreSQL's recursion-context errors and RECURSIVE list
  order; DROP SEQUENCE of an identity sequence; ALTER COLUMN TYPE default text;
  PostgreSQL `array_in` / `range_parse` literal input.

Planner, cost and expressions:

- GIN v64 gathers (`<@`, `= '{}'`), multi-column AND and multi-arm BitmapOr,
  correlated and sibling-expression operands; multi-column and partial GiST reads;
  DISTINCT ON streaming and ON-key pushdown; backward secondary-index walks; the
  partial-index prover; PK point descents charge `index_fetch`; the IN-list expansion
  bound and statistics rule; safe-conjunct gate proofs (integer `/` and `%`, regexes)
  and the wider costed hash-join residual.
- Constant folding of non-trapping calls, LIKE, datetime constants, CASE/COALESCE
  arms and the remaining clauses (including immutable host calls); one statement
  clock per statement and transaction-stable `now()`; uncorrelated subqueries run
  once on first use; strict calls evaluate every argument; common-type literal
  adaptation, built-in array unification, polymorphic and ordered parameter typing.

Host API:

- Page-service protocol v2 with change notifications (`Database#data_version`,
  `set_commit_hook`, the process actor's commit-event commands); `cache_bytes: 0`
  selects the default budget; an in-memory database refuses an invalid page size.

## Results

On the final source, rebased onto `6788ec9b6` (922 corpus files, all live), with the default 1 GiB worker cap and
`JED_NATIVE_FILE_TIMEOUT=600`, every mode passes with no failures, timeouts,
unsupported files or memory-limit terminations:

| Mode | `execute` | `query` |
|---|---|---|
| memory | 27,517 / 27,517 | 27,517 / 27,517 |
| disk (`JED_NATIVE_STORAGE=disk JED_NATIVE_LOCKING=exclusive`) | 24,895 / 24,895 | 24,895 / 24,895 |
| disk, encrypted (`JED_NATIVE_ENCRYPTED=1`) | 24,860 / 24,860 | 24,860 / 24,860 |

Before the refresh (the December 1 source against this corpus) the memory/`execute`
run passed 23,553 records and failed 3,724 across 207 files, every one a new or
changed corpus entry or a fixture at a newer format.

The process corpus and Go byte parity below ran on `3f171c024` (before the rebase; the
rebase adds only the flat-ARRAY typing change). All 81 host-test files pass (`mise run ruby-native:test`), including the new
`host_types_test`, `change_notifications_test` and `user_type_keys_test`. The process
corpus passes all 306 pairings with the Ruby, Go and Rust actors
(`JED_PROCESS_CORES=ruby-native,go,rust`), and `mise run ruby-native:go-byte-parity`
finds four SQL histories (259, 412, 6 and 920 statements) page-for-page identical to
the Go actor. All readable shared fixtures decode, the malformed ones are rejected,
the table goldens re-encode byte-exactly (the host-extension goldens through SQL
replay), and the integrity fixtures match their JSON.

The corpus runs here were sharded (`JED_NATIVE_SHARD=i/n`, new in `bin/conformance.rb`);
the reproduction commands of the December 1 report apply unchanged, sharded or not.

## Omissions and notes

- Ruby treats an UPDATE that rewrites a row with its own value as an unchanged commit
  (no txid advance, no change event), where transactions.md §2.1 makes it a changed
  commit. This predates the refresh; the Ruby port of the Rust change-notification
  test leaves out that case.
- Notices for a page client's attachments are reported by observation at BEGIN
  (as spec §8 allows) rather than watched.
- A SIMILAR TO pattern given as a parameter is not proven safe by the safe-conjunct
  gate (no corpus record covers it).
- The Ruby `Error` carries only SQLSTATE and message, so the `spec/errors` Detail and
  position fixtures do not apply; the corpus records they affect pass.
- `storage_rewrite_test` and the codec-only re-encode in `storage_test` skip the
  goldens that need a predicate or expression evaluator or a registered extension
  (`gist_followon`, `host_inet`, `host_layouts`); replaying their SQL in the Ruby core
  writes byte-identical images.

Spec observations, reported and not changed:

- planner.md §3.0 / estimator.md §8.2 count "a folded IN list's values" in a
  conjunct's nodes; all three supported cores order conjuncts before an
  `IN (SELECT …)` runs, so such a conjunct always counts one node. The text could say
  so.
- The IN-list statistics rule applies only to IN syntax; an OR of equalities uses the
  capped-sum OR rule. The text could state the distinction.
- No corpus record covers a `jsonb`/`json` PRIMARY KEY 0A000 (json_storage.test's
  header mentions one), enum.md's `(m::text)` index 42P17 case, or the integrity
  findings `domain_violation` / `domain_check_error`.

No dependency was added, the PostgreSQL oracle was not rerun, and no benchmark or
performance claim is made; benchmark evidence remains historical.
