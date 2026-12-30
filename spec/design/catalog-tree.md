# Catalog as a copy-on-write tree (format v56)

**Status: format v56, landed in all three cores, the Ruby reference and the goldens (2026-11-28).**
Its design decisions were taken 2026-11-21 (§7) and the specification's layout choices reviewed
2026-11-28 (§12).
[format.md](../fileformat/format.md) holds the byte specification (§11), and the Ruby reference and
the goldens are at v56 (§11.5). v56 is the only format of the Go core (§11.7), the Rust core (§13)
and the TypeScript core (§14): each agrees with the goldens byte for byte, they agree with each
other, and the Ruby reference reads what they write. Running the cores against each other found
three rules a page client needs (§13.1, §13.2, §14.1). §2 is measured on the Go core at format v55. §9 is the
prototype this began as (a switch, `JED_CATALOG_TREE=1`, since removed) and what it measured: it confirms §5's byte prediction to within one interior page and removes
the encoding cost. §7 records the four decisions and why; §3 is written to them. The prototype's
first gaps are closed (§9.5), which put three more rules in §3.4; §10 is their review.

## 1. The problem

The catalog is one chain of `page_type 1` pages holding every catalog object, emitted in a fixed
order and rewritten whole whenever any byte of it changes (format.md *Catalog*, *Deferral*). Three
kinds of fact share it, and they change at very different rates:

| fact | changes when |
|---|---|
| definitions: tables, columns, constraints, index definitions, types, views, collations | DDL |
| statistics: per column a summary, up to 100 MCV items, up to 101 histogram bounds | `ANALYZE`, and the first DML after it (the `stale` bit) |
| state: `root_data_page`, `row_count`, `index_root_page`, a sequence's `last_value` / `is_called` | ordinary DML |

So a commit that changes one table's state rewrites every definition and every statistic in the
database. Four ordinary commits change state:

1. an `INSERT` or `DELETE`: `row_count` moves;
2. any write to a tree whose root is a leaf, which is every table that fits one page: the root moves;
3. a root split or collapse, and any commit that writes a root interior fresh (a fold, a separator
   change, the migration page);
4. `nextval`: the counter is in the sequence entry.

Only an `UPDATE` that reaches its leaf under a retained root interior leaves the catalog's bytes
alone. That commit still **encodes** the whole catalog, because the keep rule compares the new
chain's bytes with the committed chain's (`incrementalImageDeferred`, `impl/go/format.go`).

## 2. Measurements

`TestCatalogCostExperiment` (`impl/go/zz_catalog_cost_test.go`; `JED_FORMAT_EXP=1`). A file
database at 8 KiB pages, `skip_fsync`, 200 single-row commits per lane, one run, Apple M3 Max. The
written table is `big` (100,000 rows, interior root) or `small` (200 rows, one leaf). The schema
then gains 40 other tables of 8 columns and 2,000 rows each, and they are analyzed. Pages are
counted by type at the block store.

| schema | lane | µs / commit | KiB written | catalog pages |
|---|---|---:|---:|---:|
| 3 objects (1-page catalog) | `UPDATE big` | 320 | 29 | 0.34 |
| | `UPDATE small` | 40 | 32 | 1 |
| | `INSERT INTO big` | 129 | 32 | 1 |
| | `nextval` | 23 | 24 | 1 |
| + 40 tables, not analyzed (1 page) | `UPDATE big` | 129 | 24 | 0 |
| | `UPDATE small` | 84 | 32 | 1 |
| | `INSERT INTO big` | 189 | 32 | 1 |
| | `nextval` | 63 | 24 | 1 |
| + 40 tables, analyzed (137 pages) | `UPDATE big` | 3,447 | 24 | 0 |
| | `UPDATE small` | 3,777 | 1,120 | 137 |
| | `INSERT INTO big` | 3,865 | 1,120 | 137 |
| | `nextval` | 4,124 | 1,112 | 137 |

Two costs, both linear in the catalog's size:

- **Bytes.** With 1.07 MiB of statistics in the catalog, three of the four lanes write 1.1 MiB per
  single-row commit, 35 to 46 times what they wrote before `ANALYZE`.
- **Time, even when nothing is written.** `UPDATE big` keeps the chain and writes the same 24 KiB
  as before, yet takes 3.4 ms against 0.13 ms: the commit encodes 137 pages to learn they did not
  change.

The first lane runs right after the bulk load; its 0.34 catalog pages and 320 µs were not
investigated.

Every lane also writes one free-list page per commit, holding the previous commit's orphans
([incremental-reclaim.md](incremental-reclaim.md) §3.8). That is a separate cost and outside this
proposal.

## 3. Proposal

**Store the catalog as a copy-on-write B+tree of entries, and split each table's mutable state from
its definition.** A commit then writes the catalog leaves whose entries changed and nothing else.

### 3.1 The tree

The catalog becomes a built-in table tree with a fixed, unstored shape: the record key is the
entry's key of §3.2, used as it is (it is already self-delimiting and ordered, so it is not wrapped
in a `bytea` key encoding), and the record has one value column, `body bytea NOT NULL`. It is stored
exactly as a user table of that shape (§7 decision 2): the leaf, interior and overflow page
formats, the split and merge contract, the compression and externalization planner, per-page
checksums, and in an encrypted file the bound pointers, all as they are today. It has no trained
symbol table and no collation. The meta's `root_page` names the tree's root node (`page_type` 2
or 3) instead of a chain head. `page_type 1` and the v48 `continued` flag retire: an entry too
large for a leaf record is an ordinary external value on an overflow chain
([large-values.md](large-values.md)).

Nothing above the storage layer changes. The catalog is still loaded whole at open into the same
in-memory maps, and it is not visible to SQL. This is a change of container, not a system-catalog
feature.

### 3.2 Entries and keys

A key is `group u8 ‖ name ‖ suffix`, compared as bytes. The body of each entry is today's entry
minus the fields its key now carries.

| group | key after the group byte | body |
|---|---|---|
| 0 database | nothing | empty |
| 1 composite type | name | as today |
| 2 sequence | name | as today, `last_value` and `is_called` included |
| 3 collation reference | name | as today |
| 4 table definition | table name | today's table entry without `root_data_page`, `row_count` and each `index_root_page` |
| 5 table state | table name | `root_data_page`, `row_count`, then one `index_root_page` per index in the definition's index order (each pointer with its tag in an encrypted file) |
| 6 statistics | table name, `column_ordinal`, `stats_kind`, `item_ordinal` | as today |
| 7 view | name | as today |
| 8 enum type | name | the enum's labels and sort keys (format v57, [enum.md](enum.md) §4) |
| 9 domain | name | the domain's base, constraints, default and collation (format v58, [domain.md](domain.md) §7) |
| 10 type directory | type name | one scalar type's identity and class-rule pairs, which every type reference names by index (format v74, [format.md](../fileformat/format.md) *Type directory entry*) |

**The database entry** (§7 decision 4) is always present, from the image `create` writes onward. Its
key is the single byte `00` and its body is empty; a missing database entry, a second key in group
0, or a non-empty body is `XX001`. It describes no object. It is there so that the catalog tree
always has an entry: the tree is never empty, its root is always a page, the meta's `root_page`
keeps its bound (`first_body ≤ root_page < page_count`), and no leaf is ever empty, the catalog's
root included. A later format version may give it a body.

**Definition and state pair exactly** (§7 decision 1). Every group-4 entry has one group-5 entry
with the same name and the reverse, and the state entry holds exactly as many index roots as the
definition has indexes. Anything else is `XX001` at open.

The group byte comes first so that all state entries are adjacent. A state entry is 12 bytes, 4 more
per index, plus its name, so one 8 KiB leaf holds the state of a few hundred tables, and a commit that touches
several tables usually dirties one catalog leaf. A sequence stays one entry: it is small, and its
definition almost never changes.

The statistics `stale` bit stays in the summary entry. It flips once per `ANALYZE` per column, on
the first DML that follows, and rewrites only the leaves holding that table's summaries.

### 3.3 The commit rule

After the table and index trees are allocated (their roots are then known), the commit:

1. computes the entries of the new snapshot that may differ from the committed snapshot's;
2. deletes each committed key the new snapshot lacks, and puts each entry whose **body bytes
   differ** from the committed entry's, in ascending key order;
3. serializes the catalog tree's dirty nodes like any other tree's, after every table and index
   tree, and writes the new root to the meta.

Step 2 is the normative rule: which entries are written is a pure function of the two snapshots, so
every core produces the same tree. Step 1 is machinery. A core may track dirty objects, compare
in-memory identity, or encode everything, provided it never puts an entry whose bytes are
unchanged, with the one exception below. Dirty tracking is what removes the encoding cost of §2; the working snapshot already
knows which tables a statement wrote and whether DDL or `ANALYZE` ran.

**The relaxed-batch put** (§7 decision 3). Under `synchronous = off` a batch is open while its
pending set is non-empty, so a relaxed commit must write at least one page
([deferred-interior.md](deferred-interior.md) §9.4). A relaxed commit in which no tree has a dirty
node after step 2, the catalog tree included, puts the database entry with its unchanged body. That
is an ordinary put: it copies the path to the tree's leftmost leaf and nothing else, so it deletes
nothing, moves no entry between leaves, and the leaf is written with the bytes it had. It replaces
"a commit with no dirty tree node rewrites the catalog" (format.md *Deferral*).

A page client's commit takes the same put, whatever its owner's `synchronous` setting (§13.1): its
commit delta must list at least one page.

The catalog-keep rule and the per-process `cat` state (format.md *Deferral*) are deleted. A process
that loads a generation no longer rewrites the catalog on its next commit, because the committed
entries are whatever the tree holds.

### 3.4 What else moves

- **Deferral.** The remap list's scope gains the catalog tree's interiors, so a state change writes
  one catalog leaf and no interior. "A tree root that moves rewrites the catalog chain" becomes "a
  tree root that moves puts its table's state entry". The catalog tree is **planned in a second
  step**, because its edits hold roots that allocation assigns: the other trees are planned before
  allocation exactly as today ([deferred-interior.md](deferred-interior.md) §9.4), with the
  committed list's catalog entries left in place and counted; after they are allocated and step 2
  of §3.3 has run, the catalog tree's dirty interiors take the same retention rule, and the entries
  of each catalog parent the commit retires are dropped. If the catalog's new entries would take
  the list past `cap`, the catalog tree retains nothing in that commit (its dirty interiors are
  written fresh, their entries dropped) and the other trees keep their plan. The catalog's new
  entries never fold a commit. Its entries from earlier commits share the list and are counted in
  the first step's fold test like any tree's; a fold decided there covers the catalog tree's stale
  interiors as it covers any tree's, and clears them.
- **Trailing truncation.** The catalog tree is the last tree every commit allocates, so its pages
  land near the top of the file, and a commit that changes no entry leaves them there. Today a kept
  catalog chain is rewritten when its root is the migration page `M`
  ([deferred-interior.md](deferred-interior.md) §9.6); the tree's form of that rule is: when `M` is
  a node of the catalog tree that the commit would not otherwise write, and the next page the
  allocator would hand out (after the other trees are allocated) is below `M`, the commit writes
  that node fresh; an interior written this way is not retained. The second condition matters
  because `M` is defined against the committed free list, and a commit may be barred from reusing
  it (a reader pins an older version, or a relaxed batch allows only its floor's free pages): the
  node would land at the top again. The rule costs one page per commit and only while a catalog
  node is what blocks the file. It does not move an overflow page of a catalog body, as nothing
  moves an overflow page of a table.
- **The storage limit's repair exemption** ([memory.md](memory.md) §8.3, §8.7) admits a commit over
  the limit when it stages no record version and "does not grow the catalog", measured today in
  catalog pages written. For the tree it is: the commit's catalog edits add no entry and lengthen no
  body. That is a function of the two catalogs, as §3.3's rule is, and it holds for the commit, not
  for one plan of it: a commit planned twice (§8.3's multi-root precheck; once, its forced compaction) is judged by its edits
  against the committed catalog. It is stricter than the page count it replaces, which admits a
  definition that grows inside the catalog's last page.
- **Reclamation and `live_pages`.** The catalog tree is one more tree in the orphan walk and the
  live-page delta. The writer no longer carries the previous chain's page ids
  ([incremental-reclaim.md](incremental-reclaim.md) §3.1 item 2).
- **Open.** The loader walks the tree instead of a chain and reads the same bytes. Entry order
  within a group is still ascending name order, so the load passes keep their shape. The load does
  not leave the catalog's leaves in the buffer pool: it is their only reader until an entry on one
  changes. The catalog has exactly one value column. Its scan can read that column
  directly through the normal verified leaf reader, including resolution of compressed
  and external bodies. For a run of statistics entries it can reuse the validated
  table name only when the entire encoded prefix matches and exactly the five suffix
  bytes remain. Validate each suffix, body and group independently.
- **Empty database.** Three pages, as today: the two meta pages and one catalog leaf holding the
  database entry, where today there is one empty catalog page.
- **Page service.** The delta check that requires the catalog root in every manifest
  ([../pageservice/README.md](../pageservice/README.md) §3.5) is dropped, as the manifest rule
  already was for owners in v53.
- **Integrity check, backup, the Ruby reference, every golden.** All walk or write the chain today.

## 4. Alternatives considered

- **Split the chain in three (definitions, statistics, state), each kept when unchanged.** The
  smallest change, and it removes the 137-page rewrite. State is still one chain rewritten whole,
  so the cost stays linear in the number of tables, and state records must pair with definitions by
  position or carry names. It also leaves three keep rules and three sets of carried page ids where
  the tree has none.
- **Record state changes in the meta page and fold them into the catalog occasionally**, as the
  remap list does for interior pointers. It would take the catalog out of most commits entirely,
  but the meta's manifest area is already shared between the manifest and the remap list, and its
  inline capacity is the relaxed batch cap. Worth revisiting if a catalog leaf per commit proves to
  matter; it composes with the tree.
- **SQL-visible system tables**, as PostgreSQL has. A different and much larger feature: typed
  catalog rows, planner bootstrap, and a catalog that DML can reach. Not proposed.

Prior art for the proposed shape: LMDB keeps each named database's root and entry counts as a small
record in its main tree, and SQLite's schema, statistics and sequence tables are ordinary B-trees.

## 5. Expected effect

Predictions for §2's analyzed schema, to be checked by a prototype against the same test:

| lane | catalog pages today | predicted |
|---|---:|---:|
| `UPDATE big` | 0 (but 137 encoded) | 0, nothing encoded |
| `UPDATE small` | 137 | 1 |
| `INSERT INTO big` | 137 | 1 |
| `nextval` | 137 | 1 |

§9.2 has the measured figures. The prototype first wrote 2 catalog pages in the three rewriting
lanes, because it did not defer the catalog tree's root interior; with that closed it writes 1.

A small schema is unchanged: one catalog page per state-changing commit, as now. Commit time
should return to the not-analyzed figures. `ANALYZE` of one table writes that table's statistics
leaves instead of the whole catalog; DDL writes the leaves its entries fall in.

## 6. Costs and risks

- **A format break** touching every fixture, all three cores, the Ruby reference, the integrity
  checker, backup and the page-service delta check.
- **Bootstrap.** The tree code must run before any catalog is loaded, on a hard-coded schema with
  no collation, no statistics and no trained symbol table.
- **Compression.** A body past the record target is compressed and externalized by the ordinary
  planner, so large definitions are stored LZ4-compressed. That is deterministic and already
  byte-pinned, but it is new for catalog bytes.
- **Tree shape is history-dependent.** Two files with equal catalogs may differ in catalog page
  layout after different DDL histories, as tables already do. A from-scratch image, which is what
  compaction writes, rebuilds the tree from its entries (§11.1 item 5, §12.5): that removes the
  history, but leaves the leaves about three quarters full, not packed.
- **Open still reads the whole catalog.** Loading statistics lazily becomes possible with keyed
  entries; it is not part of this proposal.

## 7. Decisions (2026-11-21)

Four questions were open when the prototype was written. They are decided as follows; §3 is written
to these decisions.

1. **Table state is split from the table definition.** A table has a group-4 definition entry and a
   group-5 state entry (§3.2). Without the split a hot `INSERT` rewrites the table's whole
   definition, and its overflow chain when the definition is large; with it the prototype's
   state-changing lanes write one catalog leaf (§9.2). The cost is a pairing rule checked at open.
   A sequence is not split: its entry is small and `nextval` already measures the same as an
   `UPDATE` (§9.2). The statistics `stale` bit stays in the summary entry.
2. **The container is a table tree with one value column, not a key-only index tree.** A key-only
   tree needs every entry to fit a node, and an entry that fits a leaf can still fail when it is
   copied up as a separator (format.md *Record*). Catalog entries already exceed a page: that is why
   v48 added the `continued` flag. An index tree would bring back the `0A000` that v48 removed or
   need a continuation scheme of its own; the table tree gives large bodies the ordinary overflow
   chain. Two costs are accepted. Large bodies are LZ4-compressed by the ordinary planner, which is
   already byte-pinned. And because the body column can hold overflow pointers, the orphan walk
   reads each replaced catalog leaf, as it does for any table with a `text` column (the 9 to 24 µs
   on `nextval` in §9.2).
3. **The relaxed-batch rule stays, as a put of the database entry** (§3.3). The rule is still needed:
   a commit can reach a domain it changed nothing in, and such a commit has no dirty page; the
   simulator reached it twice (§9.3). Making a no-change commit write nothing
   would remove the rule, but that changes the batch protocol of
   [validated-cow.md](validated-cow.md) §4 and the page service, and is not part of this proposal.
   Writing the root fresh was the alternative; it needs a way to write a clean node, which the Go
   core's tree does not have, and an exception to the retention rule for an interior root. A put
   needs neither. The prototype
   first deleted and re-put the tree's first entry, which can merge and re-split leaves; the rule is
   a put alone for that reason.
4. **The catalog is never empty: it always holds the database entry** (§3.2). `root_page = 0` was
   rejected: it weakens the meta's root bound, and it is the one case decision 3 cannot serve, since
   a relaxed commit of a domain with an empty catalog has no page to write (the simulator's
   `service-attachments-5`). An empty leaf as the root, this document's earlier recommendation, was
   rejected on reading format.md *Fan-out*: "no committed leaf is empty" is an invariant of the
   split and merge contract, and an exception for one root would touch the insert, delete,
   root-collapse, serialize and load paths of every core. The database entry needs no tree change.
   With it the prototype passes that trace and five tests that failed before (§9.3).

## 8. Sequencing

Each step is testable on its own:

1. A Go prototype behind an environment switch, reading and writing the tree, measured with §2's
   test and run through the simulator sweep. Ratify or drop on its numbers.
2. The byte specification in format.md and encrypted.md, the version bump, the Ruby reference and
   the regenerated fixtures. With it: §3.4's rules in [deferred-interior.md](deferred-interior.md)
   and [memory.md](memory.md), and a corpus entry for the stricter repair exemption (§10.3).
   **Done 2026-11-28: format.md (§11), encrypted.md (§11.4), the design docs that described the
   chain (§11.3), and the Ruby reference and the goldens (§11.5).** The corpus entry for the
   stricter repair exemption landed 2026-12 (§10.3).
3. Rust and TypeScript, the integrity checker, backup, and the page-service delta check, with the
   mixed-core process corpus. **Done: Go (§11.7), Rust (§13) and TypeScript (§14). v56 is the
   only format of each, and the mixed-core corpora pass for every pairing.**
4. Grow the simulator's generator with DDL and `ANALYZE` histories that split and merge catalog
   leaves ([simulation-testing.md](simulation-testing.md)).
   **Done 2026-12:** the `catalog_split` weight (`ddl-churn`, `service`, `service-relaxed`) creates
   and drops views whose long literal definitions split and merge the catalog's leaves; the `noop`
   weight commits a transaction that changes no page (§13.1), and the `revoke` step revokes a page
   client's write transaction at its owner (§14.1). Both run through page clients in the service
   profiles.

## 9. The Go prototype (2026-11-21)

*This section is the record of the prototype. Its switch and the chain code beside it were removed
on 2026-11-28, when v56 became the Go core's only format (§11.7); read "on with the switch" below as
history.*

`impl/go/catalog_tree.go`, on with `JED_CATALOG_TREE=1`. It shares `format_version` with the chain
layout, so a file written with the switch on opens only with it on. With the switch off the core is
unchanged, apart from §9.4. It was written in three steps, and §9.3 gives each run: the first
prototype; the same brought to decisions 3 and 4 of §7 (the database entry, and its put on a relaxed
commit that would write nothing); and then with the first prototype's gaps closed (§9.5).

### 9.1 What it does

- The tree is one more store of the snapshot, under a key no table can take, with one `bytea` value
  column. The snapshot's clone, publish, residency flip, reachability walk, orphan walk and page
  unassignment already iterate the stores, so they cover it with no change.
- The database entry is as §3.2 has it.
- Every other body is the chain layout's entry, kind byte included. A table definition carries zero
  roots and a zero row count; the state entry holds the real ones, after a count of the index
  roots. This is not §3.2's byte layout (which drops the fields and the count); it measures the same
  thing and keeps the existing decoders.
- The commit follows §3.3. Change detection is by identity: catalog objects are never mutated in
  place, so the commit compares the snapshot's object pointers with the ones the tree was last brought
  to, encodes only the objects that differ, and diffs those against the tree. A table's state is
  compared as its facts (root, row count, index roots) and encoded only when one moved.
  `JED_CATALOG_TREE_VERIFY=1` re-checks every commit against a full encoding and panics on a missed
  entry.
- The catalog tree's interiors are deferred, the catalog node at the migration page is moved, the
  repair exemption takes its tree form, and the load drops the catalog's leaves from the pool, all
  as §3.4 has them.
- Open reads the tree, hands its entries to the existing entry loop as one run, and takes each
  table's roots and row count from its state entry.
- The from-scratch image, the integrity check (a damaged catalog tree page is reported as
  `catalog_page_corrupt`), backup's walk, the page-service delta check and the simulator's page
  classifier handle the tree.

### 9.2 Measurements

§2's test, same machine, one run per layout, chain and tree back to back, with the first prototype:

| schema | lane | chain µs | tree µs | chain KiB | tree KiB |
|---|---|---:|---:|---:|---:|
| 3 objects | `UPDATE big` | 332 | 371 | 29 | 26.5 |
| | `UPDATE small` | 44 | 50 | 32 | 32 |
| | `INSERT INTO big` | 136 | 129 | 32 | 32 |
| | `nextval` | 25 | 34 | 24 | 24 |
| + 40 tables, not analyzed | `UPDATE big` | 164 | 124 | 24 | 24 |
| | `UPDATE small` | 97 | 104 | 32 | 32 |
| | `INSERT INTO big` | 219 | 208 | 32 | 32 |
| | `nextval` | 68 | 92 | 24 | 24 |
| + 40 tables, analyzed | `UPDATE big` | 3,740 | 133 | 24 | 24 |
| | `UPDATE small` | 4,554 | 153 | 1,120 | 40 |
| | `INSERT INTO big` | 4,532 | 186 | 1,120 | 40 |
| | `nextval` | 4,501 | 138 | 1,112 | 32 |

- With statistics in the catalog, a single-row commit is 24 to 33 times faster and the three
  rewriting lanes write 28 to 35 times fewer bytes.
- Those lanes wrote two catalog pages: the leaf and the tree's root interior.
- A small schema is at parity in bytes and within the run-to-run noise in time, except `nextval`,
  which is 9 to 24 µs slower. The orphan walk reads the replaced catalog leaf, because its column
  can hold overflow pointers.
- The analyzed catalog is 186 tree nodes against 137 chain pages: the leaves are about three
  quarters full where the chain is packed.

The analyzed schema again with the gaps closed (tree only, one run, the chain not re-run):

| lane | µs / commit | KiB written | catalog tree pages |
|---|---:|---:|---:|
| `UPDATE big` | 116 | 24 | 0 |
| `UPDATE small` | 132 | 32 | 1 |
| `INSERT INTO big` | 170 | 32 | 1 |
| `nextval` | 115 | 24 | 1 |

Each rewriting lane writes one catalog leaf, as §5 predicted, and the bytes of an analyzed schema
equal those of the same schema before `ANALYZE`. The other two schemas wrote the same bytes as in
the table above, except the first lane (`UPDATE big` on 3 objects), 29 KiB against 26.5. Times moved by less than the difference between two runs of the same code, so the
state comparison's effect was not measured on its own; it would show only with far more than 40
tables.

### 9.3 What was run

All with the Go core. "Verify" is `JED_CATALOG_TREE_VERIFY=1`.

| run | first prototype | with decisions 3, 4 | gaps closed |
|---|---:|---:|---:|
| Go suite, switch off: failures | 1 | 1 | 1 |
| Go suite, switch and verify on: failures | 32 | 27 | 22 |
| simulator, `sim:sweep 1..20 all go`, 440 traces, switch and verify on: failures | 40 | 40 | 0 |

- **Switch off**, the one failure is `TestPageServiceEndpointPath`, which also fails on the
  unmodified tree on this machine (a socket path length).
- **Switch and verify on**, the suite runs to the end with no missed-entry panic. The 22 that remain
  are that socket-path test and 21 that read or compare fixtures in the chain layout (the goldens,
  the integrity fixtures, the Ruby-written histories); they pass again only with regenerated
  fixtures (§8 step 2). The ten that cleared: five built or expected an empty database's catalog
  page (the database entry); one was the trailing-truncation gap; two expected no leaf in the pool
  after open; one expected the finding kind `catalog_page_corrupt`; one
  (`TestStorageLimitOptionsAndGauge`) relied on the repair exemption counting catalog pages.
- **The simulator** passes every trace with the switch off. With it on, the first prototype failed
  39 traces in the harness's page classifier, which followed the catalog as a chain, and one
  (`service-attachments-5`) at the durability oracle: a relaxed commit of a domain with an empty
  catalog wrote no page. The database entry fixed that one, and the classifier now reads the tree.
  An earlier run failed `relaxed-16` the same way with a non-empty catalog, which the rule of
  decision 3 fixed.
- **`TestCatalogTreeDefersAndMigrates`** (`impl/go/zz_catalog_tree_test.go`, switch on only) covers
  what the simulator's small catalogs may not: a catalog of several levels with a body on an overflow
  chain, state changes that leave the catalog's root and interiors in place, a file that shortens
  after a drop, and a clean integrity check and reopen.
- **The race detector** ran over that test and the truncation, storage-limit, page-service and
  relaxed-durability tests, switch and verify on, with no report.
- **The conformance corpus** (`cmd/conformance`, 2026-11-28, after §10's fixes), switch and verify
  on: memory mode 749 of 775 files pass, disk mode 683 of 688. Every failure but one opens a fixture
  file in the chain layout (25 in memory mode, 4 in disk mode). The other,
  `expr/float_underflow.test`, also fails with the switch off on this machine, where it is the only
  failure. Both storage-limit files pass.
- **Not run:** Rust, TypeScript, the Ruby image checker, the mixed-core page-service process
  corpus, the race detector over the whole suite, `mise run ci`.

### 9.4 A cost outside the catalog's encoding

`snapshot.clone` copied every MCV and histogram value of every analyzed column, for each writing
statement. The prototype needs statistics shared between snapshots to compare them by identity, so
`clone` now shares each fact and `markStatisticsStale` replaces a fact instead of setting its flag.
This change is not behind the switch. It changes no result and no stored byte, and the Rust and
TypeScript cores were not checked for the same copy.

### 9.5 Gaps

The first prototype had four, now closed:

- ~~**The catalog tree's interiors are never deferred.**~~ Closed by planning the catalog tree in a
  second step (§3.4 *Deferral*), not by the earlier idea of planning the catalog's changed keys
  before allocation and filling the bodies in after (§10.1 compares them).
- ~~**The migration rule does not move a catalog tree page.**~~ Closed (§3.4 *Trailing
  truncation*).
- ~~**The page-service delta check** requires the catalog root in every manifest, and the
  simulator's `replay` classifier expects a chain.~~ Closed; the classifier calls the tree's root
  `catalog` and its other nodes `child`, and has no `catalog_next` page.
- ~~**State is encoded for every table on every commit.**~~ Closed: facts are compared, and the
  sync's maps are shared with the previous sync's while nothing in them changed. The commit still
  visits every table to compare, as the Go commit already does to serialize.

What is left is the format work of §8, not prototype work:

- **The bodies are not §3.2's layout** (§9.1). Writing that layout is the byte specification of §8
  step 2.
- **The chain-layout fixtures**: 21 Go tests wait on regenerated goldens and the Ruby reference.
- **Three rules this prototype had to choose** are in §3.4: the catalog tree's second planning
  step and its retain-nothing fallback, the catalog node at `M` being written though the commit did
  not touch it, and the tree form of the repair exemption. §10 reviews them.
- **Rust and TypeScript**, and everything listed as not run in §9.3.

## 10. Review of §3.4's three rules (2026-11-28)

The three rules came out of closing the prototype's gaps and were written by the same hand as the
code. This is a second pass over each: what it was checked against, what was wrong, and what is
still a choice. The review found two defects, both fixed, and one statement in this document that
was wrong. Its two choices, in §10.1 and §10.3, are decided.

### 10.1 The catalog tree's second planning step

**Keep.** Checked: the retention rule and the drop rule are the ones every tree uses, run over one
more tree; the fallback cannot leave the list over `cap`, because the list was within `cap` after
the first step and the fallback only removes entries; a fold in the first step reaches the catalog's
stale interiors; and open needs nothing from the catalog to resolve the catalog's own interiors,
since the list is in the meta. `TestPlanCatalogRetainsOrFallsBack` covers the fallback, which no
other run reached, and `TestCatalogTreeDefersAndMigrates` a catalog of several levels.

- **A wrong reason, corrected.** §9.5 said planning the catalog before allocation was dropped
  because the fold test would depend on the catalog's entries while the catalog's changed keys
  depend on the fold test. That dependency is harmless: under a fold nothing is retained, so the
  catalog's entries stop mattering. Planning in one step is workable. The real differences are
  that it must put state bodies before the roots they hold are known and fill them in afterwards,
  and that a commit touching many catalog leaves could then fold every tree in the database. The
  second step keeps a catalog overflow inside the catalog. That is why it is preferred.
- **A statement tightened.** "The commit does not fold for the catalog's sake" was true only of
  the catalog's new entries. Its earlier entries sit in the same list and count in the first
  step's test. The list holds 270 entries at 8 KiB pages and 103 in an encrypted file; §2's catalog
  has about 184 leaves, so in the worst case, every leaf moved once since the last fold, the
  catalog fills most of a plaintext list and all of an encrypted one. The next fold clears them,
  so the cost is one early fold per pass over the catalog's leaves, not a standing one. Ordinary
  commits touch the one or two leaves that hold table state.
- **Decided (2026-11-28): the catalog's interiors are deferred.** The alternative was one line,
  "the catalog tree's interiors are never retained", and no second step. It costs one more page on
  each state-changing commit of a catalog with more than one leaf: 40 KiB against 32, and 32 against
  24, in §9.2. A catalog of one leaf, which is most small schemas, sees no difference either way.
  Deferral is kept for the reason tables have it, at the price of the second planning step in
  every core.

### 10.2 The catalog node at the migration page

**Keep, with a condition added.** The rule first looked like a new kind of exception. It is not:
the chain already rewrites a kept catalog when its root is `M`, and this is the same rule for a
tree. §3.4 now says so.

- **Defect, fixed.** `M` is chosen against the committed free list, but a commit cannot always
  reuse it. With reuse held back the moved node is allocated at the high-water, becomes the top page
  again, and would be moved by every commit. The rule now also requires that the allocator's next
  page be below `M`. Two attempts to reproduce the repeated move in a test did not reach it (in
  both the catalog was never the top page), so the condition is defensive: it is
  what `M`'s own definition, "some lower page is free to land on", means for the pages this commit
  may use. `TestCatalogMigrateTargetNeedsALowerPage` tests the condition directly.
- **A cost.** Finding whether `M` is a catalog node walks the catalog tree's interiors, on every
  commit for which `M` is not 0, and that is most commits of a file with any free page. It is one
  comparison per catalog leaf and is inside §9.2's times. A core may keep the catalog's page set
  instead; the rule does not say how to find the node.
- **A limit.** An overflow page of a catalog body at the top of the file is not moved. Neither is
  an overflow page of a table.
- The deferral rule it extends has the same exposure for an interior the commit dirties: it refuses
  to retain the node at `M` whether or not a lower page can be reused. That is outside this
  proposal.

### 10.3 The repair exemption

**Keep.** [memory.md](memory.md) §8.3 gives the catalog clause's purpose: it "keeps empty-object DDL
(`CREATE TABLE` with no rows) from growing the database through the exemption". "Adds no entry and
lengthens no body" is that purpose stated on entries. Deletes, drops, a row count, a moved root and
the statistics `stale` bit all leave every body the same length or remove it.

- **Defect, fixed.** The prototype took "the catalog grew" from the plan's own sync. A commit that
  does not fit is planned a second time after a forced compaction, and the second plan finds the
  catalog tree already edited, so it saw no growth and the exemption admitted the commit.
  `TestCatalogTreeGrowthSurvivesReplan` shows it: a view whose definition needs more pages than the
  compaction frees took an in-memory database from 278,528 bytes, its limit, to 450,560. The fact
  is now kept for the commit (§3.4).
- **Decided (2026-11-28): the stricter rule is accepted.** The page count is coarse: a
  `CREATE TABLE` or an added column whose entry fits in the slack of the catalog's last page
  rewrites no more pages than the commit before, and is admitted over the limit today. The tree's
  rule refuses it. That is closer to the stated purpose, and both storage-limit corpus files pass
  unchanged. It is a change in which statements fail `54P06` at the limit, so the format change
  rewrites the catalog clause of [memory.md](memory.md) §8.3 and §8.7 and adds a corpus entry that
  pins it (§8 step 2).
- **Not exact about pages.** An edit that adds nothing and lengthens nothing cannot split a node.
  A large body replaced by one of equal length that compresses worse can still take more overflow
  pages. The rule is about entries, and that case is left to the limit's ordinary overshoot.
- **Pinned (2026-12).** `resource/storage_memory_catalog_exemption.test` takes an in-memory database
  to a six-page limit with a two-leaf catalog whose last commit wrote three catalog pages, then
  refuses `54P06` for a new view (adds an entry), a longer `CREATE OR REPLACE VIEW` (lengthens a
  body), and a transaction that drops one view and creates another (the clause is per entry, not
  net), each writing at most two or three catalog pages, which the old count admitted. A drop plus a
  shorter definition in one commit is admitted over the limit. With the catalog clause removed, the
  refusals in it and in the two other catalog storage files commit instead.

## 11. The byte specification (2026-11-28)

[format.md](../fileformat/format.md) now specifies the catalog tree as `format_version` 56: the
version entry, the meta's `root_page`, *Catalog* (the tree, keys, the database entry, the commit
rule, the from-scratch image, load), a body layout for every entry, the new *Table state entry*,
and the catalog steps 5–7 of *Deferral*. Where format.md and this document differ on a byte,
format.md is the contract.

### 11.1 Choices made in writing it

§3 left these open or loose. Each is now fixed in format.md and needs the same look as §7 and §10:

1. **A body drops the entry's name as well as its kind.** §3.2 said "minus the fields its key now
   carries"; that is taken literally. A reader recovers the name by undoing the key's escape. The
   alternative, keeping the name in the body, would need a rule for a key and body that disagree.
2. **The name in a key is the `text-terminated-escape` encoding** (encoding.md §2.4), in every group,
   though only statistics have anything after it. One rule, and the order is the name's byte order.
3. **A statistics key always has the five-byte suffix**, with `item_ordinal = 0` for a summary. The
   suffix could have ended at `stats_kind` for a summary; a fixed shape is simpler to validate.
4. **A table state body has no index count.** The count is the definition's, and a body of any
   other length is `XX001`. (The prototype writes a count.)
5. **A from-scratch image rebuilds the catalog tree** by putting every entry in ascending key order
   into an empty tree. Its catalog pages are then a function of the catalog alone. Without this a
   golden's catalog pages would depend on the order and grouping of the DDL that built the database,
   and the Ruby reference would have to replay it. Table trees are not rebuilt this way; the catalog
   is the exception because its history is DDL, not rows a fixture lists.
6. **The relaxed-batch put is conditioned on tree pages**: no dirty B-tree node, the catalog's
   included, and no GiST page. §3.3 said "no tree has a dirty node".
7. **`page_type 1` and the `continued` flag are retired, not reused**: either is `XX001`.

### 11.2 Where the prototype differed from v56

It no longer differs (§11.6, §11.7). When the specification was written the prototype kept whole
v55 entries as bodies, wrote an index count in the table state body, carried the snapshot's catalog
tree into a from-scratch image, made none of v56's key and flag checks, and sat behind a switch
beside the chain code. All of that is gone. What is left of its shape: the loader gives each body
back the fields its key carries and feeds the result to the entry loop the chain used, and its
change detection and deferral pass are as §9 describes.

### 11.3 The design docs that described the chain (updated 2026-11-28)

A search found the chain described in about twenty documents, not the five first listed here. They
are updated in one of two ways. A statement of current behavior now gives both, "through v55 … from
v56 …", because the cores still implement v55. A dated record (a version's status note, a
prototype's log, a list of slices) is left as it was written.

- **Rules restated.** [deferred-interior.md](deferred-interior.md) gains §10, saying what v56 changes
  in its §9: the scope, the second planning pass, the end of catalog keep, the relaxed-batch rule and
  the migration page; its §§1–9 stay the record of v53. [memory.md](memory.md) §8.3 and §8.7 carry
  the repair exemption's new catalog clause (§10.3), and its live-page delta loses the `catalog`
  term. [incremental-reclaim.md](incremental-reclaim.md) no longer carries or subtracts a chain.
  [../pageservice/README.md](../pageservice/README.md) drops the requirement that a delta list the
  catalog root, narrows a body page type to 2–7, and gives the page-identical backup set as the
  catalog tree and the overflow pages its leaves reference.
- **Descriptions.** [storage.md](storage.md) gains a status entry for the catalog tree and v56
  clauses on reclamation, the live count and the decoders' walks.
  [page-service.md](page-service.md) and [transactions.md](transactions.md): the maintenance commit
  writes the free list and no catalog page; the backup walk. [integrity-check.md](integrity-check.md):
  what the catalog check compares. [simulation-testing.md](simulation-testing.md): the replay kinds
  (`catalog` is the tree's root, `catalog_next` has no page, `root` is named by a table's state
  entry). Also [api.md](api.md), [replication.md](replication.md),
  [manifest-crc32.md](manifest-crc32.md), [ts-runtime.md](ts-runtime.md) and
  [temp-tables.md](temp-tables.md).
- **Entry layouts.** [views.md](views.md), [statistics.md](statistics.md),
  [sequences.md](sequences.md), [composite.md](composite.md), [collation.md](collation.md) and
  [extensibility.md](extensibility.md) describe their catalog entries by `entry_kind`; each now
  names its group in the catalog tree.
- **Left as written:** storage.md's and transactions.md's notes on format v2 and v7, the prototype
  and measurement sections of deferred-interior.md and incremental-reclaim.md, and views.md's list
  of slices. The frozen experiment cores' documents were not touched (CLAUDE.md §2).
- format.md's own *Fixtures* table was updated with the goldens (§11.5).

One thing was tested while writing these: a page-identical backup of a file whose catalog tree has
several levels and an entry on an overflow chain. The copy opens, passes the integrity check and
reads the long view (`TestCatalogTreeDefersAndMigrates`).

### 11.4 encrypted.md (2026-11-28)

[encrypted.md](../fileformat/encrypted.md) is brought to v56. An encrypted file needed little: the
associated data of a page seal is its index and the suite, not the kind of pointer that names it, so
a catalog tree's nodes seal as any tree's. What changed:

- **Bound pointers.** The tags that followed a table entry's `root_data_page` and `index_root_page`
  follow the table state entry's pointers: a state body is 28 bytes and 20 more per index. No other
  catalog body holds a pointer. The meta's `root_tag` is the tag of the catalog tree's root node and
  is never zero.
- **Chain pages.** The catalog is no longer one: its capacity rule (`C − 16` bytes of entries a
  page) and the rule for an entry spanning pages are gone.
- **Seal order**, which is also the order nonces are drawn, so it fixes bytes: the catalog tree is
  sealed after every table and index tree, in post-order like them, a leaf's fresh overflow chains
  before the leaf. The order is forced: a state entry carries the tags of its table's roots, so the
  roots are sealed first.
- **Rekey** needs no catalog rule (§12.5).

[encryption.md](encryption.md) had three sentences naming the catalog chain (the seal order, the
list of sealed page kinds, pointer binding); they are updated with it. The simulator's `catalog`
and `catalog_next` replay kinds are harness terms, not bytes: the prototype's classifier already
calls the tree's root `catalog` and has no `catalog_next` page (§9.5).

### 11.5 The Ruby reference and the goldens (2026-11-28)

[verify.rb](../fileformat/verify.rb) and its image checker
([integrity.rb](../fileformat/integrity.rb)) write and read v56, and every fixture is regenerated:
123 file-format goldens and 24 integrity fixtures.

**What changed in the reference.** The catalog is built with the reference's existing table-tree
code over a one-column pseudo-table, so it takes the split contract, the record planner and the
overflow chains that the cores already agree with it on. New code is the key encoding, the body
forms (each v55 entry without the fields its key carries), the table state entry, and a decoder
that walks the tree, validates each key, pairs every definition with its state, and requires each
body to be consumed whole. The reference also now rejects a set `page_flags` bit on any page
(§12.7). The commit-history fixtures needed almost nothing: they are composed from from-scratch
images, and a commit whose table root is retained now writes no catalog page where it used to keep
the chain.

**What the goldens now pin.** At 256-byte pages seventeen goldens have a catalog of more than one
page. Seven are trees under an interior root (`statistics_terms_table.jed` has 112 entries on 13
pages) and ten are a root leaf with a body on an overflow chain (`view_options_table.jed` has three
overflow pages). `encrypted_catalog.jed` is redefined to keep an encrypted two-level catalog: 96 tables whose
third column is named after the table, where it was 30 identical tables. The reason is worth
knowing: a leaf stores equal values once (the dictionary region), so thirty identical definitions
and thirty identical states took one page.

**What they do not pin.** Every history fixture has a one-leaf catalog. No golden has a commit that
retains a catalog interior, takes the catalog's fallback, moves a catalog node at the migration
page, or makes the relaxed-batch put. Those are a function of commit history, which format.md leaves
to the cores' own tests.

**What it leaves broken, by design of the order chosen.** The reference is the only implementation
of v56, so the goldens are pinned by it alone: its check is byte-exact regeneration and its own
independent decode, not agreement with a core. Until the cores implement v56:

- every core's golden and fixture tests fail. In Go, 23 tests fail with the switch off and 23 with
  it on (22 that read fixtures, and the socket-path test), where 1 and 22 failed before. Rust and
  TypeScript were not run; they read the same files;
- the conformance corpus files that open a fixture fail in every core;
- the cores' tests that build `encrypted_catalog.jed` build the old 30 tables;
- the Ruby image check of a core-written file (`verify.rb --check-image`, which the simulator
  runs) rejects v55 images;
- the frozen experiment cores' fixture tests and Swift's fixture hashes are stale. They were not
  touched (CLAUDE.md §2).

§11.6 gives the goldens their second voice.

### 11.6 The Go prototype at v56: the goldens cross-checked (2026-11-28)

The Go prototype was brought to v56's bytes: bodies without the fields their keys carry, table
definitions without roots, a state body without a count, `format_version` 56, the key checks of
format.md *Catalog* (a group above 7, a malformed `name_key`, a suffix of the wrong length, a
summary's `item_ordinal`), each body consumed whole, and `page_flags` rejected on every page. All
of it is behind `JED_CATALOG_TREE=1`.

With the switch on, the Go core and the Ruby reference now agree:

| check | result |
|---|---|
| Go suite (it writes every golden and compares bytes, reads every golden, the encrypted goldens, the Ruby-written commit histories, the integrity fixtures) | 1 failure: the socket-path test that fails on this machine without the change |
| conformance corpus, memory mode | 774 of 775 files; the one failure, `expr/float_underflow.test`, also fails with the switch off |
| conformance corpus, disk mode | 687 of 688, the same file |
| simulator, `sim.rb sweep --seeds 1..20 --profile all --cores go --check-images` | 440 traces pass every oracle, and the Ruby reference decoded all 17,390 crash and backup images the Go core wrote |

- **No disagreement was found.** The first run after the change failed three tests, none a byte
  difference between the two implementations: `TestEncryptedGoldenCatalog` built the fixture's old
  30 tables, `TestStatisticsSemanticCorruptionRejected` patched a v55 byte pattern, and the
  socket-path test. The first two are updated for v56.
- **What the last row adds.** The goldens pin from-scratch images and one-leaf catalog histories
  (§11.5). The simulator's images are incremental commits of the Go core: catalog interiors kept in
  place, the relaxed-batch put, the migration rule, encrypted files, page clients. The Ruby
  reference reads each one through the remap list, decodes every catalog entry and checks the live
  page count against the pages it reached.
- **With the switch off** the Go core is still v55 and 23 tests fail, the 22 that read fixtures and
  the socket-path test. The frozen experiment cores were not touched.
- **Not run:** Rust and TypeScript, the mixed-core page-service process corpus, the race detector
  over the whole suite, `mise run ci`.


### 11.7 v56 is the Go core's only format (2026-11-28)

The switch is removed and the chain code with it. The Go core writes and reads the catalog tree,
`format_version` 56, and nothing else.

**What went.** `JED_CATALOG_TREE` and every branch it guarded; the chain's encoder, layout and
sealing; the chain-reading half of the loader; the chain integrity check and its page type; the
chain walks of backup and of the reachability rebuild; catalog keep and the committed chain the
writer remembered; the catalog term of the live-page delta and the catalog page ids incremental
reclamation carried; the page-count form of the repair exemption; and the delta check's
root-listed rule. A table definition is encoded without roots and nothing else, and the row-count
checks moved to the state entry's decoder. `JED_CATALOG_TREE_VERIFY=1` stays as a self-check for
tests.

**One real defect found by the removal.** `create` writes the first image and keeps running on the
in-memory database. With the chain, the image's one catalog page was accounted for by a count the
writer carried (the chain was rewritten whole, so its pages were orphaned whole). With the tree
there is no such count, and the first commit after `create` built a new catalog tree beside the
image's leaf without orphaning it: the live count ran one page high and the page leaked. It showed
at once (the commit's live-count self-check panicked, and a page-identical backup failed its own
count). The prototype had been hiding it behind the chain's bookkeeping. `create` now adopts the
catalog tree its image wrote, so the first commit edits that tree and the orphan walk finds the
leaf it replaces, as §3.3 says a commit should.

**Verification**, Go core, no switch:

| check | result |
|---|---|
| Go suite, and again with `JED_CATALOG_TREE_VERIFY=1` | 1 failure: the socket-path test that fails on this machine without the change |
| conformance corpus | memory 774 of 775 files, disk 687 of 688; the failure is `expr/float_underflow.test`, which fails on this machine without the change |
| simulator, `sim.rb sweep --seeds 1..20 --profile all --cores go --check-images` | 440 traces pass; the Ruby reference decoded all 17,390 crash and backup images |
| race detector | the catalog, truncation, storage-limit, page-service, backup, compaction, rekey, encrypted-golden and remap tests, with no report |
| `mise run verify` | all spec checks pass |

The analyzed schema of §9.2 is 140 catalog tree nodes with v56's bodies, where the prototype's
whole-entry bodies made 186; a single-row commit there is 116 to 184 µs and 24 to 32 KiB.

**Not done.** Rust and TypeScript (§8 step 3): until they land, the differential set is split, the
mixed-core page-service process corpus cannot pass, and `mise run ci` is red. The frozen
experiment cores were not touched. The corpus entry for the stricter repair exemption (§10.3) is
still to write. (Rust landed the same day, §13. The page-service corpora were not run in this
step, and §13.1 and §13.2 are what they found once there were two cores to pair.)

## 12. Review of §11.1's seven choices (2026-11-28)

A second pass over each choice made in writing the byte specification. All seven stand. The review
changed one piece of prototype code, corrected one claim in this document, and found that one
choice reaches further than §11.1 said.

### 12.1 A body drops the entry's name

**Keep.** The key's name encoding is lossless, so nothing is lost, and there is no rule to write for
a key and a body that disagree. The names that stay in bodies are references to other objects (a
view's dependencies, a foreign key's parent, a sequence's owner), which no key carries. The cost is
that a body is not self-describing: a decoder is handed the name, and a tool that prints a body
needs its key.

### 12.2 The name in a key is `text-terminated-escape`

**Keep.** Checked against [encoding.md](encoding.md) §2.4: `00` written `00 FF`, terminator `00 01`,
a string before every string that extends it. That is the property the statistics group needs (a
table's entries must not interleave with those of a table whose name extends it), and it is already
pinned by `spec/encoding/text.toml` and exercised by every `text` primary key. Raw name bytes would
save two bytes a key in the six groups with no suffix, at the price of a second rule.

### 12.3 A statistics key always has the five-byte suffix

**Keep.** With `stats_kind` before `item_ordinal` the key order is v55's emission order, so the
loader's pass over a column's entries is unchanged. The suffix uses `column_ordinal`, as the v55
entry did: a change that renumbers a table's columns re-keys the statistics after it, which is a
delete and a put of each, in the same commit that puts the definition.

### 12.4 A table state body has no index count

**Keep.** Every table definition sorts before every table state, so the count is known when a state
entry is read, and a definition and its state change in one commit. A wrong length is `XX001`
(format.md gives the encrypted length too). The cost is the same as §12.1's: a state body cannot be
checked without its definition.

### 12.5 A from-scratch image rebuilds the catalog tree

**Keep. This is the choice with consequences, so it was built and tested.**

- **The prototype now does it.** Its from-scratch image starts from an empty catalog tree and puts
  every entry in key order, instead of carrying the snapshot's tree over. The Go suite, the
  simulator (440 traces) and the conformance corpus are unchanged by it, switch and verify on.
- **The property holds, and did not before.** `TestCatalogTreeImageIgnoresDDLHistory` builds the
  same 30 analyzed tables twice, once in name order and once in reverse with thirty scratch tables
  created and dropped on the way, and compares the two images byte for byte. They are identical.
  With the tree carried over they differed in size, 1,138,688 bytes against 1,179,648.
- **A claim corrected.** §6 said compaction rewrites the tree packed, and §11.1 said this choice
  makes that true. It does not. Putting entries in key order leaves the leaves about three quarters
  full: on a schema of 40 analyzed tables the rebuilt tree is 109 nodes, the same as the live tree
  after DDL in name order, and 10% smaller than the live tree after DDL in reverse order (121). The
  rebuild removes the history; it does not pack. §6 now says so.
- **Who must follow it.** Every writer of a from-scratch image: `create`, host compaction, `rekey`,
  serialization, the Ruby reference and the goldens. A core that keeps running after it writes one
  (compaction) continues from the rebuilt tree. In the Go core that already holds, because
  the image is written from the snapshot without changing it and the handle then loads what it
  wrote.
- **Not chosen:** rebuilding table trees the same way. A fixture lists a table's rows in insertion
  order, so its tree is already reproducible; the catalog's history is DDL, which no fixture lists.
- **Precedent, found later.** A rekey builds each table and ordered index tree of its result by
  "inserting its records in ascending key order into an empty tree"
  ([encrypted.md](../fileformat/encrypted.md) §12). The catalog tree of a from-scratch image is
  built by the same rule, so a rekey needs no catalog rule of its own.

### 12.6 The relaxed-batch put is conditioned on tree pages

**Keep.** The batch protocol needs the commit to write a page; a dirty B-tree node or a GiST page
is one. The GiST clause is close to moot: a commit that rewrites an R-tree moves its root, which
changes the table's state entry and dirties a catalog leaf anyway. It is stated so the condition is
exact. The put comes before the catalog steps of *Deferral*, so a commit can take both it and the
migration rule and write two catalog pages; that is deterministic and rare.

### 12.7 `page_type 1` and the `continued` flag are retired

**Keep, and note that it reaches further than §11.1 said.** format.md v56 makes a set `page_flags`
bit `XX001` on every page type. Through v55 the Go core checks that byte on catalog pages only
(`impl/go/format.go`, the chain loader, and the integrity check); on a leaf, interior, overflow or
free-list page it is written zero and not read. So v56 adds a check on every page read. It matches
how the format treats its other reserved bits, and it costs one comparison, but it is a new rule,
each core and the Ruby reference must implement it, and format.md now says it is new. The Ruby
reference and the Go prototype make the check since §11.5 and §11.6.

## 13. The Rust core (2026-11-28)

v56 is the Rust core's only format. `impl/rust/src/catalog_tree.rs` mirrors the Go core's
`catalog_tree.go`; the chain's encoder, layout, loader, integrity check, catalog keep and
bookkeeping are removed as in §11.7.

**Where Rust differs from Go inside.** None of it reaches the file.

- *Finding the changed entries.* Go's catalog objects are pointers and its sync compares them by
  identity. Rust's snapshot holds each catalog map behind a shared pointer and the objects by value,
  so the sync skips a map the snapshot has not replaced, and compares the objects of a replaced map
  by value (a view, which has no equality, is encoded and compared with the tree). A column's
  statistics became a shared, never-mutated fact so that a changed column is found by identity,
  and marking a table's statistics stale now replaces only the facts that were fresh. Which entries
  are put is the same function of the two catalogs (format.md *Catalog*, *Commit*).
- *The budget precheck.* A commit's plan edits the snapshot's catalog tree. The precheck of a
  multi-root commit plans on a copy of the snapshot, releases the page ids, and discards the copy;
  the commit then plans the same edits again.
- *The integrity check* decodes each catalog node from the bytes it has just read and leaves it out
  of the pool (§13.3).

### 13.1 A page client's commit writes a page

Through v55 every commit rewrote the catalog chain, so a page client's delta always listed a page,
and the owner's check rejects a delta whose manifest lists none
([../pageservice/README.md](../pageservice/README.md) §3.5 check A). With the tree, a commit that
changes no byte of any page writes nothing: `setval` to the value a sequence already has,
`ALTER TABLE … ADD COLUMN IF NOT EXISTS` of a column that exists, `ANALYZE` that finds the same
facts. Run through a client, seven corpus files failed with `08P01` on such statements, in both
cores.

**Rule.** A page client's commit, like a relaxed one, puts the database entry unchanged when it has
no tree page to write (format.md *Catalog*, *Commit* step 2). The alternative was to let a delta
list no page. It was not taken: a relaxed owner applying such a delta would have a commit with an
empty pending set, which is the case the relaxed-batch put exists to prevent, so the client would
need the put anyway whenever its owner is relaxed.

### 13.2 A page client keeps no free page the file does not list

A commit whose free list comes to one page writes no chain and keeps the page in memory
([incremental-reclaim.md](incremental-reclaim.md) §3.5). A page client that did so then reused the
page in its next commit, and its owner, which reads the free list from the file, rejected the page
as not granted (`attachment_service.process.toml`, all four Go and Rust pairings). The rule is
older than v56, and nothing in it mentions the catalog; v56 changed which pages a commit takes, and
the scenario now leaves a client with a one-page list where v55 never did.

**Rule.** After its commit a client's free list is the one the file holds
([../pageservice/README.md](../pageservice/README.md) §6.4). The dropped page is unlisted until the
owner's next rebuild, like the orphans of a client's commit.

`storage_limit.process.toml` pins the page count of a file an owner and a client wrote in turn. It
was 36 and is 32. Through v55 the owner could not orphan the catalog chain page of a commit it had
not planned and leaked it until a rebuild; the catalog tree's replaced nodes are found by the
owner's orphan walk, so those pages are listed.

### 13.3 The catalog's pages are read on every integrity check

The check serves a leaf already in the buffer pool from the pool
([integrity-check.md](integrity-check.md) §5.1). The chain's pages were never in it, so the check
always read them, and a catalog page damaged under an open handle was found (the live-only kinds'
test). A catalog tree leaf can be in the pool. The Rust check therefore reads every catalog node
from the device and decodes it from those bytes; the Go check reads every page it visits already.
integrity-check.md §5.1 states the exception.

### 13.4 Verification

Both cores, after the two rules of §13.1 and §13.2 went into both:

| check | result |
|---|---|
| Rust suite, and again with `JED_CATALOG_TREE_VERIFY=1` | 1,181 pass, none fail |
| Rust golden, encrypted-golden and integrity-fixture tests | every v56 fixture written and read byte for byte |
| Rust conformance corpus | memory 775 of 775 files, disk 688 of 688 |
| Go suite | 1 failure: the socket-path test that fails on this machine without the change |
| simulator, `sim.rb sweep --seeds 1..20 --profile all --cores go,rust --check-images` | 440 traces pass and agree across the two cores; the Ruby reference decoded all 17,390 crash and backup images |
| corpus through a page client: Rust client of a Go owner, Go client of a Rust owner | 688 of 688; 687 of 688, the failure `expr/float_underflow.test`, which fails on this machine without the change |
| real-process corpus, `JED_PROCESS_CORES=rust,go` | all 124 scenario pairings pass |
| the scenario of `catalog_tree_defers_and_migrates` (60 analyzed tables, an overflow body, 900 commits, a drop and a truncation) run on both cores | the two 3.2 MB files are byte-identical, and so are their page-identical backups |
| `cargo fmt --check`, `mise run lint:rust` | clean |

The five tests of `impl/go/catalog_tree_test.go` are ported (`catalog_tree_tests.rs`, and the two
unit tests in `catalog_tree.rs`).

**Not done.** TypeScript (§8 step 3; it landed the same day, §14): until it lands the differential
set is split, the pairings with Node cannot pass, and `mise run ci` is red. The frozen experiment
cores were not touched. The corpus entry for the stricter repair exemption (§10.3) is still to
write. The simulator's generator
does not yet issue a commit that changes no page through a page client (§8 step 4), which is how
§13.1 escaped it; the corpus run through a client covers the case. The Rust core checks that a
client's delta lists the free-list head and the Go core does not (README §3.5 requires it); that
difference is older than v56 and was left alone.

## 14. The TypeScript core (2026-11-28)

v56 is the TypeScript core's only format. `impl/ts/src/catalog_tree.ts` mirrors the Go core's
`catalog_tree.go`, including how it finds the changed entries (catalog objects are compared by
identity; a statistics fact is shared across clones and replaced, never mutated). The chain's
encoder, layout, loader, integrity check, catalog keep and bookkeeping are removed as in §11.7.

**Where TypeScript differs inside.** None of it reaches the file.

- *The edit runs inside a serialization pass that may repeat.* TypeScript serializes a commit in a
  synchronous pass, and over an asynchronous storage stack it undoes and repeats the pass for an
  overflow chain or a page seal it must await ([ts-runtime.md](ts-runtime.md) §11.1). The catalog
  edit is the one part of the pass that reads storage, so it is a continuation inside it. A repeated
  pass finds the tree already edited and puts nothing; the migration step and the must-write put
  find their work done too. Two things follow. The fact that an edit grew the catalog is recorded
  when the edit is made, since a pass that stops later would lose it. And the catalog's retention
  is planned on each pass's own copy of the deferral plan.
- *The integrity check* takes each GiST index's root from the snapshot, which records it at load
  and at every commit, where Go and Rust take it from the stored state entry. A fresh open gives the
  same root either way, so the shared fixtures' reports agree.

### 14.1 A revocation told by a page read ends the write transaction

With Node as the owner and Go or Rust as its client, `service_idle_timeout.process.toml` failed:
the client's commit of a revoked write transaction broke the connection instead of failing
`25P03`. A commit now reads the catalog pages it edits. The owner answers a `read_pages` that names
a revoked write pin with `25P03`, and that answer clears the revocation
([../pageservice/README.md](../pageservice/README.md) §3.5). The client then sent `abort` for a
transaction the owner no longer held, which is a protocol violation. All three clients did this,
and could have at v55 with any page read inside a revoked write transaction; v56 made the commit
itself such a read. Whether the read happens depends on what the owner told the client to drop from
its cache, which is why only one owner showed it.

**Rule.** A client told of the revocation by a `read_pages` naming its write pin treats the write
transaction as ended. It sends no `abort` and no commit frame for it, and its commit fails `25P03`
(README §3.5).

### 14.2 Verification

All three cores, after §14.1 went into each client:

| check | result |
|---|---|
| TypeScript suite | 1,332 pass, none fail |
| TypeScript golden, encrypted-golden (synchronous and asynchronous image paths) and integrity-fixture tests | every v56 fixture written and read byte for byte |
| TypeScript conformance corpus, and the disk pass again with the sync self-check | memory 775 of 775 files, disk 688 of 688 |
| Go suite; Rust suite | Go: the socket-path test that fails on this machine without the change; Rust: 1,181 pass |
| simulator, `sim.rb sweep --seeds 1..20 --profile all --cores go,rust,ts --check-images` | 440 traces pass and agree across the three cores; the Ruby reference decoded all 17,390 crash and backup images |
| corpus through a page client: Rust client of Go, Go client of Node, TypeScript client of Rust | 688 of 688; 687 of 688 (`expr/float_underflow.test`, which fails on the Go core on this machine without the change); 688 of 688 |
| real-process corpus, every Rust, Go and Node pairing | all 279 scenario pairings pass |
| `tsc`, the browser type checks, `biome lint`, the format gate for TypeScript and Rust, `mise run verify` | clean |

The five tests of `impl/go/catalog_tree_test.go` are ported (`tests/catalog_tree.test.ts`). The
storage-limit one builds its long view from eight literals, not four hundred: the TypeScript
planner's selectivity estimate is exponential in the length of an `IN` list (22 items take half a
second, 27 take sixteen), which is unrelated to the catalog and is not fixed here.

**Not done.** `mise run ci` was not run as a whole, nor the browser end-to-end suites
(`e2e:ts`, `e2e:web`). The frozen experiment cores were not touched and still read v55. The corpus
entry for the stricter repair exemption (§10.3) is still to write, and the simulator's generator
does not yet issue the commits that found §13.1 and §14.1 (§8 step 4). The format gate also flags
`impl/go/streaming_test.go`, which this work did not touch.

