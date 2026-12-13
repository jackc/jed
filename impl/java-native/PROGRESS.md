# Java experiment progress

## 2026-12-12 — refresh to master `d2ba131fb` (format v91)

All 14 stable acceptance gates passed on one Java 25 build, including the
1,061-file SQL inventories in all three storage modes.
This refresh adds host signatures, kernel declarations, function, operator,
cast and aggregate DDL, stored dependency checks, ordered and moving
aggregates, host set and window callbacks, host GIN and GiST planning,
nearest-neighbor retrieval, DISTINCT ON streaming, recursive CTE and join
estimates. The new integrity API checks a pinned generation, table and
index pages, derived entries, free space and optional constraints. See
[verification](VERIFICATION.md) for measured coverage by source revision.

## 2026-12-12 — incremental refresh to master `75c6c26fe` (format v91)

Regenerated all 19 catalogs. The storage decoder validates JSONPath syntax
and depth and preserves the original bytes. Scalar calls in FROM, ARRAY
subqueries, array size annotations, record comparisons, enum fields in row
comparisons, domain cast collations and the additional `jed_types` kinds
now pass their focused files. Window calls check arity before requiring
OVER. WITHIN GROUP lookup includes the order keys in the argument list.
Eight of 22 changed SQL files still fail in
memory and on disk. See [verification](VERIFICATION.md) for the breakdown.

## 2026-12-12 — incremental refresh to master `f4763153c` (format v91)

Regenerated 19 catalogs. Character lengths now apply by assignment to
ALTER COLUMN TYPE without USING and composite text inputs, including arrays.
DROP FUNCTION resolves view bodies against the current scalar overloads.
The new time statistics and bound DML EXPLAIN files passed without engine
changes. The combined view overload suite still needs SQL-defined aggregates
and operators. See [verification](VERIFICATION.md) for exact coverage.

## 2026-12-12 — partial refresh to master `690fcb62e` (format v91)

Updated the semantic pin and regenerated all 19 data catalogs. Java reads
the added catalog groups, stored signatures, persisted expressions and host
type layouts. GiST now follows clean child references on demand and publishes
changes by path copying. New registrations cover prefix and infix operators,
host codecs, named GiST classes and GIN. SQL changes include integer and
float resolution, folding, interval scaling and expression validation.
Scalar `LANGUAGE internal` functions can bind engine kernels with concrete
signatures. The catalog, planner and evaluator retain the bound signature
for expression indexes, checks and stored generated columns.

The [charter](../../spec/design/java-native-experiment.md) lists outstanding
work, including other SQL routine kinds. See [verification](VERIFICATION.md)
for the current stable checks and the scope of earlier runs.

## 2026-12-08 — follow-up refresh to master `6788ec9b6`

The pin moved to `6788ec9b6d4e5ed97de2874c7a6ebe90b36acf2f` (format v75 unchanged), two commits past `c7d5df45b`. Only 756a8a587 changes
behavior: flat `ARRAY[…]` elements unify by COALESCE's rule (array.md §1), and an f32 element of an
f64 array pays the ordinary f32 → f64 cast, one operator_eval per evaluation (cost.md). The Java
constructor already unified by the common-type rule, so the only gap was cost:
`types/array_unify_cost_jed.test` failed on `ARRAY[f, g]` (250, expected 253) and `COALESCE(f, g)`
(10, expected 13). Both the constructor and COALESCE now wrap an f32 operand in the widening cast; a
folded constant stays free.

- Memory: 920 of 920 applicable files (27,415 records).
- Plain files: 812 of 812 (24,895 records).
- Encrypted: 811 of 811 (24,860 records).
- `java-native:codegen --check` passes.

The frozen stable acceptance passes all 14 gates at this pin (counts in VERIFICATION.md).

## 2026-12-08 — refresh to master `c7d5df45b` (format v75)

At the maintainer's request the frozen core was brought from `637bd3e7a` (format v56) to master
`c7d5df45b37f4fb14339ef8118e4d889cc2513f1`, format v75 (`baseline.json`). The span is 340
behavior commits: nineteen format versions and the layout-classes host-type framework.

**Before.** With only the pin moved and the catalogs regenerated, the memory inventory
failed 205 of 922 files (20,865 records in passing files). Every plain and encrypted file
failed, because the reader accepted only v56. `java-native:check` aborted at the page-service
protocol-v2 `commit_end`.

**What changed in the Java engine**, grouped by area:

- **File format v57–v75.**
  - The v74 per-file type directory (`TypeDirectory.java` and a generated `LayoutCatalog`):
    every scalar reference is a code-26 directory index ‖ typmod, and the host-function
    dependency lists are ordered by type name.
  - Leaf region kind 7 for `bool`-class columns (v72).
  - Temporal packed arrays (v68).
  - The 16-byte decimal slot and signed numeric scales (v61).
  - The GIN array_ops category byte and empty item (v64).
  - Partial and multi-column GiST bits (v65).
  - Enum (v57), domain (v58), array-element typmods (v59), char(n)/bpchar (v60), virtual
    generated columns (v62), materialized views (v63), `time` (v66).
  - Host types and their descriptors (v67–v71, v73).
  - Storable `jsonpath` (v75).
- **New types.**
  - Enums: CREATE TYPE … AS ENUM, ADD VALUE, the enum label host mapping, and the
    `encoding/enum.toml` vectors in the host suite.
  - Domains: CREATE/ALTER/DROP DOMAIN, checks, depth, and 2BP01 chains.
  - Array element typmods.
  - char(n)/bpchar: padding, stripped comparison, and the common-type rule.
  - Signed and wide numeric scales.
  - `time`, plus LOCALTIME/LOCALTIMESTAMP; `timetz` is 0A000.
  - DROP TYPE dependencies from stored expressions.
- **Generated columns and views.**
  - VIRTUAL generated columns and the generated-column ALTER forms.
  - Materialized views: CREATE/REFRESH [CONCURRENTLY]/ALTER/DROP, `jed_matviews`, and
    privileges.
- **Host types and layout classes.** All steps 0–9 of layout-classes.md:
  - The host type, cast, operator, lane-kernel, aggregate and GiST-opclass registry, with the
    42723 refusal for an operator a built-in already accepts.
  - The `inet`/`cidr` extension with GiST `inet_ops`, and the `layouts` test types, both
    registered by `# load-extension:` and in simulated openings.
  - Categories, unification and coercion, host typmods, custom keys and non-comparable types,
    and the `bool` class.
  - Casts through the registry, host-to-built-in assignment casts planned as cast-call nodes,
    and the widening rows.
  - Unavailable host types in an opened file.
- **Planner, executor and cost.**
  - Plan-time folding of the remaining clauses, CASE/COALESCE arm pruning, and folding of
    non-trapping built-ins, LIKE and date-time subtrees.
  - Uncorrelated subqueries run at most once, on first use, including inside derived, view,
    LATERAL and CTE bodies.
  - Strict calls evaluate every argument first.
  - The flat IN-list node and its expansion bound.
  - DISTINCT ON streaming and WHERE pushdown.
  - The backward secondary-index walk.
  - The partial-index prover (refutation, NOT, booleans, int/decimal, bound `$N`) and
    statistics-refined partial-index selectivity.
  - PK point descents charging `index_fetch`, and the LIMIT order statistic.
  - Safe-conjunct gate proofs and the costed hash residual.
  - `key = ANY(f32[]/f64[])` bounds.
  - INSERT … VALUES slot subqueries planned with bound values.
  - Join filters priced by column statistics.
- **SQL behavior and errors.**
  - Recursive CTE set-operation and FROM-subquery terms.
  - ON CONFLICT expression elements, several arbiters, view inference and 55000.
  - The remaining PostgreSQL error positions and 2BP01 edges.
  - Bare literals adapting at common-type sites; reserved words never head a typed literal.
  - Unknown function arguments typed per functions.md §9.1.
  - Array/range literal input and arrays unifying by element type.
  - MIN/MAX metering over variable-width values.
  - Transaction-stable `now()`.
- **GIN and GiST.**
  - GIN `<@` / `= '{}'` through the empty item, BitmapOr across indexes and columns, and the
    combined multi-column AND gather.
  - Correlated and sibling-expression GIN operands; volatile calls are never constant operands.
  - GIN over enum, composite, jsonb and bpchar element arrays.
  - GiST/EXCLUDE on temporary tables, partial and multi-column GiST reads, and the scalar `=`
    opclass over floats and interval.
- **Storage and host API.**
  - Page-service protocol v2: commit table sets, `watch_commits` and commit notices.
  - Change notifications (`Database.setCommitHook`, `dataVersion`).
  - Reconnecting clients admitted after a commit's finish.
  - A refused client commit leaves the handle usable; a revoked commit read fails 25P03.
  - Large-value chains kept on upsert, table rewrites and a resident root leaf.
  - Go's file-growth order in the durable committer.
  - The page-size check before choosing a backing; `cacheBytes(0)` means the default.
- **Tooling.**
  - `codegen --check` compares bytes, and the codegen also emits the layout and keyword
    catalogs.
  - The process matrix covers the two new scenarios (34 in all).
  - The simulator gained `revoke [commit]`, `verify_live` and commit-hook checks.

Pre-existing Java divergences that the new corpus exposed, also fixed:
- A composite comparison charged `varlen_compare`.
- `ROW(…) = ANY(composite[])` coerced its fields (22003).
- A column rename's alias list covered every column instead of positions 0…k.
- A view's DROP COLUMN rewrite added an alias list where none was needed.
- A simple `CASE x WHEN …` evaluated `x` only once, not once per tested WHEN.
- An index-order walk with no bound charged the full node count.
- When a PK point access cost more than a full scan, the executor still took the point
  access.

**After.** All three stable SQL inventories pass with no failures:
- Memory: 920 of 920 applicable files (27,369 records).
- Plain files: 812 of 812 (24,849 records).
- Encrypted: 811 of 811 (24,814 records; costs and EXPLAIN checked against the pinned Go peer).

The frozen stable acceptance passes all 14 gates on one source. Those gates include the host
suite with all 100 shared golden images, 544 mixed Java/Go/Rust/Node process cases, 26 of 26
saved and 66 of 66 generated simulation traces, and 16,000 threaded snapshot checks. Exact
counts are in [VERIFICATION.md](VERIFICATION.md#refresh-to-master-c7d5df45b-2026-12-08).
Benchmarks were not rerun; [BENCHMARKS.md](BENCHMARKS.md) stays historical.

**Not ported, or narrower than the supported cores:**
- The integrity check (I1–I6, `leaf_not_canonical`, page stamps) does not exist in the Java
  core. It has no corpus coverage, and this refresh did not add it.
- Java's `SqlException` carries no PostgreSQL error Detail field; the corpus pins none.
- The simulation generator itself is shared Ruby tooling and needed no Java change.

**Possible supported-core gap, not changed here:** for a domain in a `json_to_record(...) AS
x(a posint)` column-definition list, Java now raises 0A000, following its FROM-column-definition
rule. Go's record column-definition path raises 42704. The corpus pins neither.

## 2026-12-01 — refresh to master `637bd3e7a` (format v56)

**Clause-wide subquery fold (`637bd3e7a`).** The pin moved to
`637bd3e7a701fcc4f571cc24b39ac6198af14d36`, a child of `26998b644` that folds an uncorrelated
subquery once in every clause, GROUP BY keys included (cost.md "Subqueries", aggregates.md §15,
memory.md), with `subquery/fold_clauses.test` and a re-pinned `aggregates/group_by_expr.test`.
Java already folded each subquery syntax node once at plan setup; the new file found three
divergences, now fixed. (1) A select-list, HAVING or ORDER BY expression matching a GROUP BY key
reads the group value, but the columnar-lane eligibility check resolved it again and so folded a
second copy of its subquery; it now types key-matching subtrees by the key. (2) A DISTINCT ON key
matching an ORDER BY key was resolved separately, folding a second copy; it now reuses the sort
key. (3) `count(*) FILTER (WHERE …) OVER ()` rebuilt the whole-partition frame per row: with the
default frame (no frame clause) a filtered window aggregate now keeps its state across rows,
evaluating each row's FILTER once, while an explicit frame with a FILTER still rebuilds each row's
frame. Those rules were checked against the pinned Go peer on 26 probes (key-matching
expressions, DISTINCT ON/ORDER BY pairs, window FILTERs over default, ROWS, RANGE and GROUPS
frames, partitions and EXCLUDE). At the new pin: memory 780 of 780 applicable files of 782
(22,549 records), plain 693 of 693 (20,400), encrypted 692 of 692 (20,365); host suite and
codegen check pass. The window-FILTER sliding rule is not spelled out in the spec (spec gap).

**Histogram interpolation (`5529f4deb`), and the final pin.** Master moved on: `17fbe87a2`
(a performance-only group-state change, nothing to port), `cf4f1018a` (the `index_fetch`
commit rebased, the same tree as `cc38ecbc0`), and `5529f4deb`, which places a range probe
inside its histogram bucket at `floor(S × (v − lo) / (hi − lo))`, `S = 1,000,000`
(statistics.md §6.2, the new `statistics_interpolation_scale` estimator fact). The BETWEEN
commit was rebased onto it as `26998b644`; the branch was rebased there and the pin moved to
`26998b64481cdde3a6c04d81ea55ae3d790a9cf4`, which carries both BETWEEN files, so the
supplemental corpus is empty again; the catalogs were regenerated from it. Java now
interpolates for `i16`/`i32`/`i64`, `date`, `timestamp`, `timestamptz` and `decimal`, with an
exact `BigInteger` product and floor division (the `±infinity` sentinels are the extreme
integers and need no special case), and keeps the step CDF for every other type. At the new
pin the memory inventory passes 779 of 779 applicable files of 781 (22,522 records), and the
host suite and `codegen --check` pass. The SHAs `cc38ecbc0`, `e78b0983f` and `6b2ffb613` below
are historical; they are not on master.

At the maintainer's request the frozen core was brought up to the master
specification `6b2ffb6132bcea8111b869e8c88a0675bca59f6d`, format v56
(`baseline.json`). It was last refreshed at `3e5962f9a`, format v53. This is a
refresh of the existing experiment, not a promotion; the core stays opt-in.

Measured on the unchanged core against the new corpus first (stable, Java 25):
memory 686 of 777 applicable files passed (91 failed; 20,225 records), plain
files 621 of 690 (69 failed; 18,207 records) and encrypted files 620 of 689
(69 failed; 18,172 records). The failures were the three new format versions
(every v56 fixture and every file-mode open), stored generated columns, plan-time
constant folding's cost and EXPLAIN changes, and the other new SQL below.

What changed in the Java engine:

- **Format v54**: leaf column region kind 6, base plus offsets with up to 16
  exceptions, read and written with the shared layout choice.
- **Format v55**: stored generated columns — DDL, `INSERT`/`UPDATE`/upsert/
  `MERGE`/foreign-key actions, `jed_columns`, privileges, and the catalog's
  bit-7 column flag.
- **Format v56**: the catalog is a copy-on-write B+tree with a database entry and
  per-table state entries ([CatalogTree.java](src/main/java/org/jed/CatalogTree.java)).
  A commit diffs the encoded catalog against the committed entries and puts only
  changed bodies; the catalog tree is planned after the other trees with the
  must-write put, the migration-page move and the remap fallback. The repair
  exemption now asks whether the catalog's edits add an entry or lengthen a body.
  The chain codec and `page_type 1` are gone.
- Plan-time constant folding (planner.md §3.7), `type(p[,s]) '…'` typed
  literals, `generate_series` over numeric, the widened columnar aggregate lane,
  and regenerated shared catalogs (`java-native:codegen`).
- The encryption review's rules: an owner serves and backs up its held key-block
  copy, rewrite temp files are created exclusively with the database's
  permission bits, and a writable open removes a stale temp file. Page-service
  clients follow the new v56 rules (no catalog-root manifest requirement, no
  in-memory one-page free list, revocation learned by `read_pages`).
- A bare `DEFAULT NULL` on a composite, array or range column now records no
  default, matching the spec and the other cores (it had been persisted).
- Two byte-level divergences that the new generated traces exposed were fixed:
  after a commit a single-leaf root whose rows reference an existing overflow
  chain is re-read from the page just written (as Go's `demoteCleanLeaves`
  does), so a value the commit externalized keeps its chain on the next
  rewrite; and the simulated `disconnect nth=N` fault no longer counts
  `read_pages` frames (simulation-testing.md).

After the refresh every inventory passes: memory 777 of 777 applicable files,
plain files 690 of 690, encrypted files 689 of 689 with independent Go cost and
EXPLAIN assertions. All 86 plaintext from-scratch goldens are rewritten byte for
byte. Exact counts, the process matrix and the fault traces are in
[VERIFICATION.md](VERIFICATION.md#refresh-to-master-6b2ffb613-2026-12-01).
Benchmark evidence in [BENCHMARKS.md](BENCHMARKS.md) is historical (baseline
`3e5962f9a`); no benchmark was rerun.

**Follow-up to `cc38ecbc0` (same day).** Master then added the `index_fetch` cost unit
(cost.md §3 "`index_fetch`", weight 32): one per table row point-looked-up after a
B-tree, GIN or GiST hit, and in every index-fetching estimator candidate; 100+ corpus
files were re-pinned. The branch was rebased onto `cc38ecbc0`, the pin moved to
`cc38ecbc0a754477f5c62777b5366dd8964d1069`, the catalogs regenerated, and the unit
implemented at the runtime fetch points and in the estimator. An `= ANY(array)` whose
array is known only at execution now estimates as `default_array_elements` points
priced by column statistics, as the other cores do.

On the `cc38ecbc0` corpus, before the change (the refreshed core with only the pin
moved): memory 700 of 777 applicable files passed (77 failed; 20,123 records), plain
files 614 of 690 (76 failed; 18,002 records), encrypted files 613 of 689 (76 failed;
17,967 records). After: memory 776 of 777 (22,430 records), plain 689 of 690 (20,281
records), encrypted 688 of 689 (20,246 records, independent Go cost/EXPLAIN assertions);
the host suite and `codegen --check` pass. Every file that passed before still passes.

`query/order_by_index_key_order.test:235`
(`SELECT id, b FROM o WHERE a = 7 ORDER BY a NULLS FIRST, b DESC LIMIT 4`) at first
failed in all three modes: right rows, cost 150 against a pinned 438. Java took the
`o_ab` ordered walk on a cost tie with the eager `o_a_desc` bound plus top-k sort,
which the other cores keep because `o_a_desc` sorts first by name. With that tie rule
Java matches the Go peer for `LIMIT` 1, 2, 4, 12 and none (costs 39, 436, 438, 446, 446),
and every SQL inventory passes: memory 777 of 777 (22,460 records), plain files 690 of
690 (20,311), encrypted files 689 of 689 (20,276).

The stable acceptance task then passed all 14 gates on the `cc38ecbc0` source,
including 512 process pairings and 20 saved plus 66 generated fault traces
([VERIFICATION.md](VERIFICATION.md#refresh-to-master-6b2ffb613-2026-12-01)).

**Spec gap (not changed in spec/):** estimator.md says a streaming `OFFSET + LIMIT`
prefix caps an index-fetching candidate's fetches "exactly as its `storage_row_read` is",
but does not spell out the cap for a *bounded* index-ordered walk under a residual filter:
the other cores take the least input count, within the bound's estimated rows, whose
filter-selectivity estimate reaches `OFFSET + LIMIT` (so the cap applies only when that
estimate over the bound's rows reaches it), and they consider candidates in (kind, index
name) order with a later candidate required to be strictly cheaper. Java now computes
the cap exactly that way, for the bounded index-ordered walk, the LIMIT-pulled secondary
candidate and EXPLAIN (its earlier table-wide search capped by the bound agreed only
while the estimate is monotone), and applies the tie rule.

Probing the cap against the pinned Go peer found two more pre-existing divergences, both
now fixed. EXPLAIN of a LIMIT-pulled storage-order scan described the secondary index the
executor had rejected, not the capped scan it ran. And planner.md §3.0 sorts the
*resolved* AND chain, in which a positive `BETWEEN` is two comparisons (grammar.md §21's
desugar), while Java sorted the `BETWEEN` as one three-node conjunct, so
`a BETWEEN 5 AND 9 AND b = 3` ran `b = 3` first and cost less than in the other cores;
the LIMIT cap also folds the filter's selectivities in that §3.0 order. That `BETWEEN`
counts as two conjuncts in the sort is likewise only implicit in the spec. After the fixes
43 runtime-cost probes and 21 EXPLAIN probes (bounds whose filtered estimate does and does
not reach the target, `LIMIT`/`OFFSET` variants, `BETWEEN` in reordered chains) equal Go's
exactly, and the stable acceptance passes again (source `d1113bfd…`).

**BETWEEN follow-up (`e78b0983f`).** The branch was rebased onto
`claude/experimental-cores-sync-3979ef` (`e78b0983f`, one commit on master `cc38ecbc0`), which
states both `BETWEEN` rules in grammar.md §21 and planner.md §3.0 and adds
`expr/between_conjunct_order.test` and `expr/between_conjunct_order_explain.test`. They are
listed in `baseline.json`'s `supplemental_corpus` (each pinned to its revision), which
`conformance --all` now runs after the pinned suites. They confirmed the conjunct-order
fix and found one more divergence, now fixed: an aggregate `BETWEEN` subject
(`HAVING count(*) BETWEEN 2 AND 20`, or a grouped select list) was one aggregate call, where
the desugar makes it two, each accumulated and charged as in the written-out
`count(*) >= 2 AND count(*) <= 20` (600 cost units low over 600 rows). Both files pass in
memory, plain-file and encrypted modes (37 records; the encrypted run checks costs against
the pinned Go peer), and the memory inventory passes 779 of 779 applicable files of 781
(22,497 records).

## Completed frozen experiment

The independent Java core has passed full frozen correctness acceptance on
Linux x86-64. All 42 gates pass on source
`419675aa4fa4b2afeaa9a645d6ebc3e68e38579e77858bb1816e12dd2848c5fc`:
Java 25, ordinary JDK 28 EA24 and the explicit value-class variant each pass all
three SQL inventories, the host suite, 16,000 threaded snapshot checks, 496
mixed-core process cases, 85 shared fault traces and the review regressions.
Independent review verified gate completeness, actor/log hashes and exact
transcripts. The default repository CI passes all 18 steps. Detailed counts
and replayable receipts are in [VERIFICATION.md](VERIFICATION.md).

Profiling removed repeated leaf decoding, per-probe planning, throwaway leaf
layout buffers and resident aggregate serialization. The aggregate change has
passed a fresh complete acceptance run. Allocation diagnostics and their
limitations are recorded in [BENCHMARKS.md](BENCHMARKS.md). The final comparison
completed 24 workloads across five actors and three process repeats, plus all
72 separate Java memory probes, with exact results and costs matching. Shared-host
load and bounded warmup limit timing conclusions; performance parity is not
established. Earlier interrupted checks have been stopped and are excluded from
comparative timings. This completes the authorized frozen experiment.

Toolchains and the approved dependency are installed; no manual dependency
installation is needed. The experiment stays opt-in. Production delivery,
publication, other platforms and supported-core promotion remain separate.
The entries below preserve implementation history; their outstanding-work
statements describe those earlier checkpoints.

## 2026-11-14 — authorization and foundations

The maintainer approved the complete [experiment charter](../../spec/design/java-native-experiment.md),
including local installation of the pinned JDKs and scoped crypto dependency.
Baseline: `3e5962f9affc06c768df1688765162a65a893848`, format v53.

Initial work: reproducible opt-in tooling and inventory; SQL value/type/error and
exact-numeric foundations; byte devices and Linux host operations; parser and
execution foundations. Parallel implementation and independent review are approved.

Status: implementation in progress; this is not a completed core. The pinned
Temurin 25.0.5+8, OpenJDK 28 EA24 and Bouncy Castle 1.86 artifacts are installed
locally. A preview value-class compiler probe succeeded. No Valhalla engine
comparison or performance claim has been made.

Implemented slices now include recursive array/composite/range values, JSON,
exact numerics and timezone behavior; joins, lateral and recursive queries,
subqueries, grouped aggregates and windows; primary-key interval scans; stored
DEFAULT and CHECK expressions; basic ALTER TABLE and CTAS; bounded row spools,
sorting and secure scratch. Persistent storage includes validated COW, overflow
chains, encryption and credential changes. Page-service owner/client integration
is being verified. These descriptions record implementation progress, not full
coverage of each subsystem.

Targeted encrypted runs pass all CHECK cases and scalar/composite default cases.
Memory runs cover selected complete relational/window files, with exact costs.
Shared host checks now include 45 catalog fixtures and 28 recovery fixtures.

The sixth complete memory run attempted all 766 files: **489 passed, 275 failed,
and two were inapplicable under shared directives**, with 13,242 records in passing
files. This improves the original 31-file result but remains far from acceptance.
An intervening run was interrupted by repeated operand resolution; that bug is
fixed and all 17 deep-operand cases pass. See [VERIFICATION.md](VERIFICATION.md)
for exact source identities. Later targeted changes are not included in the total.

Later targeted work adds persisted views and sequence metadata, serial and identity
columns, transactional sequence/session state, and identity ALTER operations.
All 83 serial/identity/typed-sequence records pass in memory and encrypted files;
all 160 identity ALTER records pass in memory. Complete regex and many SQL/JSON,
JSONpath, window and aggregate files also pass in targeted runs. Mixed Go/Java
page-service lifecycle checks have passed; the full process acceptance is pending.
A fourth broad run was interrupted at excessive replanning of a deep view chain;
it does not replace the latest complete inventory above.

Major outstanding work includes remaining SQL/catalog objects (including index paths,
advanced writable views and foreign keys), exact resource/cost/planner coverage, complete JSONpath,
page-service lifecycle, cross-core/process/fault acceptance, and matched
performance measurements. Unsupported functionality must fail explicitly rather
than silently pass or disappear from inventories.

Ordered-index persistence now includes independent COW roots, exact live-page
accounting, bounded reverse cursors, and canonical index catalogs/leaf payloads.
The complete host suite passes with 50 catalog fixtures. Twenty-two focused
mixed Go/Java process cases pass, including encrypted index mutation and lifecycle
recovery/handoff. Exact artifact identities and the limits of these checks are in
[VERIFICATION.md](VERIFICATION.md). GIN/GiST and full process acceptance remain
outstanding; GIN posting-run storage is the next slice.

Ordered UNIQUE constraints now own canonical indexes, and ordinary index creation,
expression indexes, indexed type changes and basic/default UPSERT pass focused
encrypted runs. UPDATE stages primary-key replacements before final uniqueness
validation. Partial-index inference has a bounded implication prover. Foreign-key
metadata and mutation closure are in progress; the MATCH FULL suite passes in memory.
The latest broad inventory predates these UPSERT and foreign-key changes.

GIN now has canonical posting runs, array/JSON term extraction, sorted builds,
mutation maintenance, encrypted persistence, and candidate scans including
skip-scan costs, OR/IN and JSONpath term trees. Shared checks cover 59 catalogs and
13 posting-run histories; targeted query files pass in memory and encrypted
storage. Remaining GIN planner/resource coverage and GiST still require work.

Subsequent slices add GiST persistence and scans, exclusion constraints and
exclusion UPSERT, plus writable views with defaults, chains, old/new RETURNING,
check options and schema renames. Focused encrypted runs pass the basic view-write
100 records, view UPSERT 63, check-option 124, ALTER VIEW 52, view-default 76,
exclusion 23, B-tree exclusion 40, partial exclusion 43, and exclusion UPSERT
45 records. Foreign-key keyed/action suites pass 162 encrypted records. The
ALTER TYPE/primary-key suite passes all 57 encrypted records, including exact
default conversion and validating-scan costs. Remaining ALTER constraints and
schema interactions are still being checked. A sixth full memory inventory is
running against a newly captured immutable source snapshot.

- GiST storage checkpoint: canonical range/scalar/tuple bounding trees, exact
  page5/6 fixture reserialization, plaintext/encrypted commit/reopen and old-pin
  lifecycle are connected. Two complete standalone query suites pass encrypted
  (38 records); 22 mixed-process cases pass with GiST added alongside ordered
  and GIN indexes. Collation reference entries and column flags round-trip
  against three shared images. Exclusion parser/catalog and final-state probe
  helpers are implemented; SQL integration and remaining planner/resource
  acceptance continue. Exact immutable actor evidence is in VERIFICATION.md.

Storage ceilings now cover main memory/file databases through
`Database.maxStorageBytes()`, `setMaxStorageBytes(long)`, `storageBytes()` and
`FileOptions.Builder.maxStorageBytes(long)`. Nonpositive ceilings are unlimited;
file admission uses exact live pages and memory admission uses the packed-store
high-water, with forced reclamation and the specified repair exemption. Failed
explicit commits now end the transaction. The 35-record file corpus and focused
host checks pass; attachment/temp domain integration is the next storage slice.

The Java mutation engine now executes MERGE with a frozen matching snapshot,
ordered actions, second-affect detection, simultaneous key changes, unique and
exclusion checks, deferred foreign keys, and source/target/OLD/NEW RETURNING.
Writable-view translation includes MERGE predicates, defaults and check options.
The first disk verification passed 195 records across the basic/error/constraint/
joined-source/hash-value suites; encrypted view/alias/parameter verification
passed 42 more. The hash-value suite does not establish the hash execution path:
the first implementation uses the correlated target scan, and matching-form /
EXPLAIN work remains in progress. Privilege preflight and public session controls
now pass the three shared privilege suites (103 encrypted records); wider catalog
and view authorization checks remain in progress.

Writable WITH now retains referential checks until the statement's final pending
state while executing each substatement's referential actions in order. The two
writable-CTE foreign-key/exclusion suites and cross-type/keyed foreign-key suites
passed 195 encrypted records together. Query CTE reference planning is restricted
to read-query references, as required by the canonical pushdown rule.

Unchanged-key UPDATE replacements now preserve the physical leaf structure while
checking uniqueness against a separate logical end state. This fixes the exact
live-page storage limit after index construction. These are focused results;
full frozen-baseline inventories and acceptance remain outstanding.

Host attachment registries, independent domain pagers and N-root publication are
connected. The full memory storage-limit corpus passes 48 records. Temporary
storage can migrate to an unlinked scratch file before publication, with
independent authenticated encryption for encrypted handles and bounded page
caches. Host checks cover retained readers and atomic admission failure; focused
mixed Go/Java attachment writer ordering passes in both path orderings. The full
shared process/fault/concurrency inventories remain outstanding, alongside
compaction, backup, data-key rotation, stream transport and relaxed durability.

Storage follow-up now implements canonical streaming compaction, both backup
forms through an internal test seam, and data-key rotation/conversion through
`Database.rekey`. Rekey rebuilds ordered trees in target-layout scratch storage;
`FileOptions.protectedScratch(true)` admits encryption from a plaintext handle,
while plaintext scratch is rejected. Encrypted handles retain automatic protected
scratch. The frozen encrypted-service scenario passes all four Java/Go pairings,
including client key invalidation after rotation. Full rekey fixture acceptance
is still being verified.

Canonical byte checks now cover 16 complete fresh plaintext images, ten large
allocation-history commits and fourteen small-page COW commits against frozen Go.
The latter exposed two corrected differences: reopened files must seed reclamation
accounting, and retained parent remaps survive reuse of the original page number.
Client publication now prepares its resident interior skeleton before commit ACK,
so it needs no extra owner read pin; all four client-churn pairings pass. The latest
focused page-service run also passes the 24 existing Java/Go lifecycle and index
mutation cases. Complete process acceptance remains outstanding; the third full
matrix is running after these corrections. Stream transport and relaxed durability
are still unimplemented, and fault/concurrency inventories are not yet complete.

The fifth complete frozen process matrix now passes **all 124 Java/Go pairings**
(31 scenarios, four pairings each). Stream clients use a reconnecting host duplex
factory, and the serving helper strips credentials before forwarding to an owner.
Relaxed commits now retain their durable floor, cumulative body identities and
floor-free allocation grant; local and foreign writers share the batch, with cap,
deadline, close, credential-change and ownership-release flush handling. The
ordinary host suite passes cumulative-manifest crash fallback and failed-flush
reader revocation checks. These process passes do not substitute for the saved
simulation inventory, which remains outstanding.

Rekey acceptance now includes byte-for-byte equality with the frozen encrypted
rekey index fixture, bounded protected scratch, conversion in both directions,
and unchanged original bytes after admission failures. The seven shared
concurrency schedules pass all 72 SQL records both sequentially and with a real
thread per session in memory mode, including blocking writer acquisition. Host
read handles pin a snapshot and survive statement errors. Malformed foreign-key
type pairs and a persisted row-count mismatch now pass their shared rejection
cases. Wider storage modes and full fault simulation remain in progress.
