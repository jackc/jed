# Integrity check — design

> A host-API operation that checks one database's storage on a live handle and returns structured
> findings: SQLite's `PRAGMA integrity_check` / `quick_check`, and the job PostgreSQL's `amcheck`
> (`bt_index_check … heapallindexed`) does for its B-trees. **Status: slices I1 (the reference and
> fixtures), I2 (the cores) and I3 (every index kind), I4 (constraints) and I5 (`jed check`) landed,
> and I6 (exclusion, domain and composite-field constraints, the key block, in-memory attachment
> versions).** The invariants first existed as test-only
> checkers in each core's simulation runner and in `spec/fileformat/verify.rb --check-image`
> ([simulation-testing.md](simulation-testing.md) §8.3); this doc moves them into the engine, extends
> them where they stop short, and fixes the result as a cross-core contract.

## 1. Why, and what it is not

jed already detects corruption on every read: a page whose checksum (or, in an encrypted file, whose
AEAD tag) does not match is `XX001` ([storage.md](storage.md) §6). Detection on read has two gaps:

1. **Nothing reads everything.** A damaged leaf, overflow page, or index page is found only when a
   query happens to touch it, possibly months later. A host wants to ask "is this file sound?" after
   a crash, a copy, a restore, a disk warning, or before shipping a prebuilt database.
2. **A valid checksum is not a valid database.** A page can carry the right checksum and still be
   wrong: an engine bug, a host that wrote a well-formed page to the wrong place, or a restore that
   mixed generations. Rows stored under a key that is not their primary key, an index missing an
   entry, a free page that is also live, or a live page count that disagrees with the reachable
   pages all pass every checksum. Only a walk that checks the invariants between pages finds them.

**Not in scope:**

- **Repair.** The check reports; it never writes. Recovery from a damaged file is a backup restore, a
  dump, or `compact` (which rewrites from the trees it can read). A `REINDEX` already rebuilds an
  index whose entries disagree with its table.
- **SQL access.** Like `compact` and `attach`, the check is a host-API act (CLAUDE.md §13). It is
  unmetered by design (§5.4), so exposing it to SQL would put unbounded work on the untrusted-query
  surface. A metered SQL form is a possible follow-on, not part of this design.
- **The engine's in-memory bookkeeping.** The simulation's *live checker* (resident trees against the
  in-memory free list) tests the engine against itself, depends on what happens to be resident, and
  has no action a host could take. It stays a simulation oracle.
- **Opening a file that will not open.** The check runs on an open handle. A file whose meta pages or
  catalog do not load fails `open` with `XX001` as today; the CLI reports that as a finding (§7), and
  `verify.rb --check-image` remains the tool that dissects such a file.

## 2. The call

| core | spelling |
|---|---|
| Rust | `db.integrity_check(name: &str, opts: &IntegrityCheckOptions) -> Result<IntegrityReport>` |
| Go | `db.IntegrityCheck(ctx context.Context, name string, opts IntegrityCheckOptions) (IntegrityReport, error)` |
| TS | `db.integrityCheck(name, opts?)` (internal core); `await db.integrityCheck(name, opts?)` on the public async API ([ts-runtime.md](ts-runtime.md) §10) |

`name` is `main` or an attached database, matched exactly, as for `compact` ([api.md](api.md) §2.6).
Both backings are supported: a file, and an in-memory database or attachment (its
`MemoryBlockStore` has the same pages, so the same walk applies; corruption there means an engine bug,
which is worth finding). An in-memory store persists no live count, manifest, or free list, so the
check takes the catalog root, high-water, and free list from the handle's memory, and
`live_count_mismatch` and the manifest checks do not apply. Those must be the pinned version's, so
every commit to an in-memory database or attachment advances its version (an attachment's is its
own: one more than its last, as a file attachment's is): a commit that lands between the check's pin
and its capture is seen, and the check pins again. `temp` is session-local and not a target.

**Options** (each core's idiomatic struct; the defaults are the zero/omitted values where the
language allows):

| option | default | meaning |
|---|---|---|
| `level` | `full` | `quick` or `full` (§3) |
| `constraints` | `false` | also re-check declared constraints against stored rows (§3.4) |
| `max_findings` | `100` | stop after this many findings; `0` means no limit |

SQLite's limit is also 100. The defaults make the plain call `integrity_check("main", default)` the
thorough structural check without the logical constraint pass, which is the one that may need a host
function or loaded data the handle lacks.

**Result:**

```
IntegrityReport {
  findings:  [Finding]     // in the contract order of §4; empty means the check found nothing
  truncated: bool          // max_findings was reached; more findings may exist
  skipped:   [Skip]        // objects a requested check could not cover, and why (§3.5)
  pages:     u64           // distinct pages the walk reached, plus the free-list pages it read
  rows:      u64           // records visited in table leaves (decoded or not)
}

Finding {
  kind:     string         // a registered kind (§4), stable snake_case
  database: string         // the `name` checked
  object:   string?        // the table, index, sequence, or constraint the finding is about
  page:     u32?           // the page the finding is about, when there is one
  key:      bytes?         // the row's storage key, when the finding is about one row
  detail:   string         // human-readable; NOT part of the contract
}

Skip { object: string, reason: string /* a registered skip reason (§3.5) */ }
```

Rust and TS add an `ok()` / `ok` convenience: `findings` is empty and `truncated` is false.

**Errors, as opposed to findings.** A finding is something wrong with the database. The call itself
fails only for:

- `42704` — `name` is neither `main` nor a current attachment;
- `57014` — canceled (Go `ctx`, Rust token, TS `AbortSignal`; §5.3);
- an I/O error from the block store, as the same read would fail a query (a device read error is not
  a statement about the bytes, so it is not a finding);
- `08006` — a page client lost its owner mid-check (page-service.md); the host reconnects and retries;
- the handle's own poison state (a handle poisoned by a failed commit refuses every operation, api.md
  §3);
- `55006` — the check could not capture the pinned generation's meta, high-water, and free list
  because commits kept replacing them between its pin and its capture (a bounded retry; it should not
  occur in practice).

`XX001` raised while reading a page is **never** a call error: it becomes a finding and the walk
continues (§5.2).

## 3. What is checked

The checks are grouped by level. `quick` is SQLite's `quick_check` boundary: everything except
agreement between an index and its table. Each check names the invariant's source of truth.

### 3.1 Generation (both levels)

The check pins the database's committed snapshot exactly as a read session does (§5.1) and examines
the generation that snapshot reads:

- **Meta.** The selected meta slot decodes and its checksum is valid; the commit manifest of the
  generation decodes, and each page it lists carries its recorded identity
  ([validated-cow.md](validated-cow.md) §1) and, in a plaintext file, a header stamp inside the
  generation's txid window, taken as recovery takes it: `(floor, txid]` with the floor the other meta
  slot's txid when that slot parses and is older, else no window
  ([manifest-crc32.md](manifest-crc32.md) §2.1). A later commit only writes a newer txid to the other
  slot, so an older one there is still the generation's floor. On a live handle these already passed at open or commit;
  re-checking them finds a meta or manifest page damaged since.
- **Catalog.** Every catalog page verifies (checksum or tag) and decodes, and re-encoding the
  snapshot's catalog reproduces the stored chain byte for byte. The check then continues from the
  snapshot's catalog (the handle's loaded form), so a damaged catalog page is reported without hiding
  every table behind it. From format v56 ([catalog-tree.md](catalog-tree.md)) the catalog is a
  B+tree: every node of it verifies, every entry decodes, and the stored entries equal the encoding
  of the snapshot's catalog entry for entry (`catalog_mismatch` otherwise). A damaged node of it is
  `catalog_page_corrupt`, as a damaged chain page is, not `page_corrupt`.
- **Key block** (an encrypted file, checked by the process that owns it). The check reads pages 2–3
  from the device under the lock a credential change holds while it writes them, selects a copy as
  open does ([encryption.md](encryption.md) §5: the valid copy with the greater generation), and
  reports `key_block_mismatch` when the selected copy is not the copy the owner holds: a copy altered
  at rest under the running owner, which only the next open would otherwise meet
  ([encryption.md](encryption.md) §8). Its `page` is the selected copy's page, or 2 when no copy can
  be selected (no valid copy, or two valid copies of one generation that differ: the next open fails
  `XX001`). A credential change writes both pages and adopts its new copy before it releases that
  lock, so the check sees the pair before or after a change, never inside one; a change that failed
  partway has already left the handle to be reopened (encryption.md §5). A page client does not run
  this check: the owner answers its reads of pages 2–3 with the held copy. The finding comes after
  the generation's meta and manifest findings and before the catalog's.
- **Sequences.** Each sequence's current value lies within its bounds ([sequences.md](sequences.md)).

### 3.2 Trees and pages (both levels)

For each table (in the order of §4) and then each of its indexes, the walk marks every page it
reaches in one reachability bitmap (§5.4), catalog pages first. A materialized view's table half and
its indexes are a table's here and in §3.4 ([materialized-views.md](materialized-views.md) §5;
fixtures `matview_clean`, `matview_index_entry_dropped`). Before reading a page:

- it lies in the body range (`[2, page_count)`, `[4, page_count)` in an encrypted file), else
  `page_out_of_range`;
- no earlier pointer reached it, else `page_reached_twice`, reported by the object whose walk reached
  it second (two trees sharing a node, a chain inside a tree, two values sharing a chain:
  [large-values.md](large-values.md) §15).

Neither page is read. Then:

- every page verifies (checksum or tag) and decodes as a node of its tree's kind
  ([format.md](../fileformat/format.md)): `page_corrupt`, `page_type_wrong`;
- B+tree shape: every leaf lies at the depth of the tree's first leaf (`tree_depth_uneven`); within a
  node keys or separators ascend strictly (`keys_unordered`); every key lies within the bounds its
  parent's separators give it (`separator_violation`: child `i` holds `[sep[i−1], sep[i])`). These
  three together imply key order across the whole tree; the simulation leaves them to its digest
  (simulation-testing.md §8.3). The last two are reported at most once per page;
- every table and index leaf is the writer's encoding of its own keys and stored values: its key
  section and each stored region equal what the writer's rules give those keys and values
  ([format.md](../fileformat/format.md) *Leaf node*), the fixed key length being the page's own. This
  checks the content-dependent choices a reader does not re-derive — the key prefix is the longest
  one, stored exactly when it saves bytes, and each region has its smallest kind (kind 0 on a tie,
  kind 1 over kind 6 on a tie) and that kind's one layout — else one `leaf_not_canonical` for the
  page. Such a leaf still reads as the rows it holds, so the finding leaves its tree readable. The
  catalog tree is not checked this way: its entries are compared with the catalog's encoding
  (§3.1);
- table rows, in leaf order: each value decodes as its column's type (`value_undecodable`), and an
  out-of-line value's chain verifies, ends at its recorded length, and decompresses
  ([../fileformat/lz4.md](../fileformat/lz4.md)) and decodes (`overflow_chain_corrupt`). A row stops
  at its first such finding. A row that decodes, in a table with a primary key, is stored under its
  primary-key encoding ([encoding.md](encoding.md)), else `row_key_not_primary_key`. Since format
  v52 a leaf does not store a key-derivable primary-key column (format.md *Leaf node*): its value is
  read from the key, so the two cannot disagree, and this finding can arise only for a primary key
  with a member the leaf stores (`text`, `decimal`, a float, …); the `text_pk_rekeyed` fixture
  produces it (§6);
- after its tree, a table's persisted row count equals its leaf total (`row_count_mismatch`, format
  v28), unless the tree was unreadable (§5.2);
- a GIN tree's records are posting runs ([gin.md](gin.md) §4.5). The walk counts each run's
  postings from its trailer. Mask the codec bit from the body length.
  A nonempty body requires a run of at most 64 bytes. For front coding,
  at least a term byte and a maximum byte precede the body. Count one
  plus the number of complete shared-length, suffix-length and suffix
  triples, checking single-byte lengths, positive reconstructed length
  and suffix bounds. For gaps, require at least a term byte and an
  eight-byte maximum, then count one plus the number of gaps. Validate
  the nonempty gap body through its end, including minimality, overflow,
  positive differences and checked subtraction from the maximum.
  A malformed run is `page_corrupt` on its leaf. Agreement probes (§3.4)
  also know the term length and check the decoded key widths, codec
  selection, longest shared prefixes against each base and ascending order.
- a GiST R-tree's leaves share one depth (`tree_depth_uneven`). Each node must contain at
  least one entry, its entries must lie within its payload, and every bound must decode under the index's opclasses ([gist.md](gist.md) §4.1, §6),
  else `page_corrupt`. Each interior entry's
  bound contains every bound in the child it names, else one `gist_bounds_violation` naming the child
  page, reported when the child is visited, after its `tree_depth_uneven`. Containment is per
  component: a range component contains the child's (`@>`: anything contains `empty`, `empty` contains
  only `empty`); a scalar component's `[min, max]` key bytes contain the child's
  (`min ≤ child min`, `child max ≤ max`, bytewise).

### 3.3 Space accounting (both levels)

After every tree:

- the free list (meta offset 28): its chain pages are walked first, each in the body range, not
  revisited, and verifying as a free-list page (else `free_list_corrupt`, ending the chain), and not
  reachable (`free_page_live`); then each entry in list order is, by the first rule it breaks, in the
  body range (`free_page_out_of_range`), not listed before (`free_page_duplicate`), not reachable
  (`free_page_live`), and not one of the generation's manifest dependencies
  (`free_page_manifest_dependency`);
- the live page count at meta offset 56 equals the number of reached pages (`live_count_mismatch`,
  format v34), unless any tree was unreadable (§5.2).

Free pages themselves are not read: their contents are dead by definition. Most free-list damage
fails `open` (it reads and validates the list), so only `free_page_live` reaches a fresh handle.

### 3.4 Index agreement (`full`) and constraints (`constraints`)

**`full`** adds that every index holds exactly the entries its table derives:

- for each table row in storage-key order, every entry the index definition derives from it (column
  keys, expression keys, the partial predicate's filter, GIN terms, GiST keys;
  [indexes.md](indexes.md), [gin.md](gin.md), [gist.md](gist.md)), in entry order, is present in the
  index, found through the index's own lookup; else `index_entry_missing`, keyed by the row;
- the index holds no other entries: if its entry count differs from the number of derived entries
  found, one `index_entry_count_mismatch`.

Per kind, a row's derived entries, its "lookup", and an index's "entry count" are:

| kind | derived from a row | lookup | entry count |
|---|---|---|---|
| B-tree (column or expression keys) | one entry key ([indexes.md](indexes.md) §3) | point `get` of the key | records |
| GIN | one `(term, storage key)` posting per distinct term, in term order ([gin.md](gin.md) §4) | the first run at or after `term ‖ k`, decoded with the term's length; present if it holds `k` | postings, counted from run tails (§3.2) |
| GiST | one `(bound, storage key)` leaf entry; none when an indexed column is NULL ([gist.md](gist.md) §4.1, §7) | descend into every child whose bound contains the derived bound; present if a leaf holds the encoded bound with that storage key | leaf entries |

A partial index ([indexes.md](indexes.md) §9; the `EXCLUDE … WHERE` GiST index, [gist.md](gist.md)
§7.1) derives entries only for rows whose predicate is TRUE, evaluated as a filter as at write time,
and before GiST's NULL rule, as the write path does. A predicate or key expression that raises
reports `index_entry_error` for the row, which then derives nothing. Each row's derivation runs with
a fresh `max_scalar_bytes` allowance, as one write of that row would. A GIN run that the lookup cannot decode (`XX001`) leaves the posting not found, so it is
`index_entry_missing`.

Presence of every derived entry plus equal counts plus strictly ascending, storage-key-suffixed
entries is exact equality, without materializing either side (§5.4). An index walk counts its
entries as it checks its structure, so the count needs no second pass. This is PostgreSQL's
`heapallindexed` and SQLite's per-row index probe. It covers every index kind, not only the column
B-tree indexes the simulation checker covers today.

Resolve index expressions, domains and constraints against the same pinned catalog as the rows.
This includes definitions committed through this handle since open. A pending schema change
is invisible to the check.

**`constraints`** (independent of `level`) re-checks declared constraints against the stored rows,
which a valid file always satisfies. It runs as its own stage after every table's trees (§4), so a
foreign key knows whether the table it references was readable. Per table, in this order:

1. **The column pass** (object: the table). For each row in storage-key order, each column in
   ordinal order, at most one finding per column value, the first of these that applies:
   - `not_null_violation`: a `NOT NULL` column (primary-key columns included) holds NULL, or a
     non-NULL value holds NULL in a composite field declared `NOT NULL` — at any depth, descending
     as the write path's store coercion does: into each field of a non-NULL composite and each
     element of a non-NULL array ([composite.md](composite.md) §3). A NULL composite is not
     descended into;
   - `typmod_violation`, below;
   - `domain_violation`: the value fails the check plan of the column's domain use
     ([domain.md](domain.md) §3), applied as at write time: a NULL where a level of the domain chain
     is `NOT NULL`, or a domain `CHECK` that is FALSE, on the value or (through the plan) on an
     element or field of it;
   - `domain_check_error`: a domain `CHECK` raises.

   A column whose domain plan cannot be built in this environment records one skip whose object is
   `table.column` (`unparsable_definition` for a domain check the binary cannot parse,
   `missing_host_function`, `missing_loaded_data` for a collation the check needs), at the start of
   its table's column pass in column ordinal order; that column's domain checks are not evaluated,
   and its `NOT NULL` and typmod still are. Each value's domain checks have a write's
   `max_scalar_bytes` allowance.

   A non-NULL value of a column with a typmod is `typmod_violation`
   when the column's write-time typmod coercion would raise or change its stored bytes. The typmods
   are `varchar(n)` (more than `n` characters, trailing spaces past `n` included, since the coercion
   would cut them), `char(n)` (other than exactly `n` characters — the coercion pads or cuts to `n`,
   [bpchar.md](bpchar.md) §8), `decimal(p, s)` (a display scale other than `max(s, 0)`, a value that rounding to `s` would
   change — for a negative `s`, an integer that is not a multiple of `10^|s|` — or `|value × 10^s| ≥
   10^p`, [decimal.md](decimal.md) §2; a fixed-width slot, [decimal.md](decimal.md) §6a, always reads
   at that scale and rounding, so only the magnitude can fail),
   `timestamp(p)` / `timestamptz(p)` (microseconds not already rounded to `p` digits, half away from
   zero; infinities are unchanged), `time(p)` (microseconds since midnight not a multiple of
   `10^(6−p)` — [time.md](time.md) §4; fixture `typmod_time`), an `interval` field qualifier or precision, and a host
   type's typmod (its `typmod_apply` with `explicit` false raises, or returns other bytes,
   [host-types.md](host-types.md) §2.5; not checked while the type is unavailable, §9). The check
   descends into containers: each non-NULL element of an array column is checked against the
   array's element typmod ([array.md](array.md) §13), and each non-NULL field of a composite value
   against its field's typmod (an array field's elements, a nested composite's fields, likewise).
   One finding per column value, however many elements or fields are out of range. A **virtual
   generated column** is skipped: its slot is never read
   ([generated-columns.md §9](generated-columns.md)).
2. **Named constraints, in name byte order**, ties by kind in the order below (`CHECK`, uniqueness, `FOREIGN KEY`, `EXCLUDE`):
   - **`CHECK`** (object: the constraint). Each row in storage-key order is evaluated as at write time
     ([constraints.md](constraints.md) §4): FALSE is `check_violation`, an error `check_error`; TRUE
     and NULL pass. A virtual generated column the check reads is its expression over the row.
   - **Uniqueness** (object: the unique index, whether it backs a `UNIQUE` constraint or was created
     with `CREATE UNIQUE INDEX`; a partial one holds only its admitted rows). The index's entries are
     read in order; an entry whose key prefix (everything before its storage key) equals the
     previous entry's, with no NULL element (jed's NULLs are always distinct), is `unique_violation`
     keyed by its own storage key. The primary key needs no pass: storage keys ascending strictly
     with `row_key_not_primary_key` clean already make it unique.
   - **`FOREIGN KEY`** (object: the constraint). Each referencing row in storage-key order is exempt
     under its `MATCH` rule ([constraints.md](constraints.md) §6.3): `MATCH SIMPLE` when any key
     column is NULL, `MATCH FULL` when all are; a `MATCH FULL` row with some but not all NULL is a
     violation. Otherwise the key, converted to the referenced columns' types as at write time, must
     be found through the referenced key, chosen as the write path chooses it: a point lookup in the
     referenced table when the referenced columns are its primary-key columns (in any order), else a
     prefix lookup in the first unique index, in name order, whose key columns are exactly that set.
     Not found, or a key that cannot be converted, is `foreign_key_violation` keyed by the
     referencing row.
   - **`EXCLUDE`** (object: the constraint; [gist.md](gist.md) §7). Each row in storage-key order
     that participates — its partial predicate (§7.1) TRUE, no excluded element NULL, no `&&`
     element the empty range — is probed through the backing index exactly as the write path
     probes a new row: the GiST conjunction query, or a btree exclusion's key prefix (§7.2). The
     row is `exclusion_violation`, keyed by its own storage key, when the least storage key of a
     conflicting row other than itself is less than its own, so each conflicting pair is reported
     once, at its later row. A row whose predicate raises takes no part (under `full` it is the
     backing index's `index_entry_error`).

Skips, each decided before rows are read (§3.5), with one exception to §3.5's order: a table whose
tree was unreadable records `table_unreadable` for each of its constraint objects (the table itself
for the column pass) and nothing else. Otherwise:

- a `CHECK`, like an index, may skip as `unparsable_definition`, `missing_host_function`, or
  `missing_loaded_data` (a collation of a column it references);
- a uniqueness pass over an index with an expression key takes that index's definition skip
  (§3.5), since the key's type is needed to split its entries; column keys need no evaluation, so a
  column-keyed unique index never takes one (a partial index's predicate is not evaluated here). It
  then records `index_unreadable` when its index walk reported any finding;
- a foreign key records `missing_loaded_data` when a referenced column's collation is not loaded or
  is skewed (its probe would encode under the wrong collation), then `table_unreadable` when the
  referenced table's tree was unreadable, then `index_unreadable` when the referenced unique index's
  walk reported a finding;
- an exclusion constraint takes its backing index's definition skip (§3.5: its predicate and its
  key columns' collations), then records `index_unreadable` when the backing index's walk reported a
  finding.

A uniqueness pass that meets an entry it cannot split (possible only in an index whose walk was
clean but whose bytes are not an entry) compares nothing across it.

Expression evaluation (expression indexes, partial predicates, `CHECK`) runs in the handle's
environment ([environment.md](environment.md)): its loaded collations and time zones and its
registered host functions. An evaluation that fails where the write succeeded is a finding
(`index_entry_error`, `check_error`), because the stored entry or row was accepted under a value that
no longer evaluates.

### 3.5 Skips

A requested check that cannot run on an object is a `Skip`, not a finding and not an error, so the
rest of the check proceeds. An object takes at most one skip per check: the first reason, in the
order below, that applies. The first four are decided from the definition and the environment
before any row is read, so an empty table's index still records them. Registered reasons:

| reason | when |
|---|---|
| `unparsable_definition` | the object's stored text does not parse in this binary (`XX003`, [unparsable-definitions.md](unparsable-definitions.md)) |
| `missing_host_function` | the environment lacks a recorded function at its pinned signature, component and version. For table and domain checks this includes a change to a concrete type in the signature |
| `missing_host_type` | an index depends on a changed concrete argument or result type in a function signature ([extensibility.md §8.0](extensibility.md)), a GiST operator class the environment no longer provides at its recorded identity, or unavailable custom key code for a B-tree or GIN index ([host-types.md §2.3, §9](host-types.md)). A GiST index's stored interior bounds may be empty and count as covering |
| `missing_loaded_data` | a time zone the object pins, or a collation its entries depend on, is not loaded or is at another version than the catalog pins (`XX002`, [collation.md](collation.md)); for an index of any kind the collations are a bare key column's, an expression key's derived collation, and those of every column an expression key or the predicate references |
| `table_unreadable` | the table's tree left rows unread, so its indexes' agreement and its constraints are not checked (§5.2) |
| `index_unreadable` | the index's walk reported a finding, so its agreement, its uniqueness, and the foreign keys that reference through it are not checked (§5.2) |

## 4. Findings as shared data

Finding kinds and skip reasons are a registry, `spec/integrity/findings.toml`, authored once (CLAUDE.md
§5) and cross-checked by a unit test in each core, as the error registry is. Each entry gives the
kind, the check (§3.x) it belongs to, which of `object` / `page` / `key` it sets, whether it can arise
on a freshly opened handle (`fresh`), and a description. The kinds, by check:

| check | kinds |
|---|---|
| generation | `meta_invalid`, `manifest_page_mismatch`, `key_block_mismatch`, `catalog_page_corrupt`, `catalog_mismatch`, `sequence_out_of_range` |
| trees and pages | `page_out_of_range`, `page_reached_twice`, `page_corrupt`, `page_type_wrong`, `tree_depth_uneven`, `keys_unordered`, `separator_violation`, `leaf_not_canonical`, `row_key_not_primary_key`, `value_undecodable`, `overflow_chain_corrupt`, `row_count_mismatch`, `gist_bounds_violation` |
| space accounting | `live_count_mismatch`, `free_list_corrupt`, `free_page_out_of_range`, `free_page_duplicate`, `free_page_live`, `free_page_manifest_dependency` |
| index agreement | `index_entry_missing`, `index_entry_count_mismatch`, `index_entry_error` |
| constraints | `not_null_violation`, `typmod_violation`, `domain_violation`, `domain_check_error`, `check_violation`, `check_error`, `unique_violation`, `foreign_key_violation`, `exclusion_violation` |

A `fresh = false` kind needs damage that happened after the handle opened: on a fresh open the same
damage fails `open` with `XX001` (the meta, manifest, catalog, and free list are all read and
validated there) or makes recovery select the other meta slot. These are what a long-lived handle
adds over the CLI, and are unit-tested per core rather than by the shared fixtures.

**The contract.** For the same file bytes, credential, environment, and options, every core returns
the same `findings` (kind, database, object, page, key — everything but `detail`), in the same order,
with the same `truncated`, `skipped`, `pages`, and `rows`. `detail` is free text for humans. This is
what lets one damaged fixture test all cores at once (§6), and it is achievable because every core
walks the same bytes with the same rules in the same order:

1. generation (§3.1);
2. each table in name byte order: its tree (§3.2), then each of its indexes in index-name byte order
   (structure, then agreement under `full`);
3. under `constraints`, each table in name byte order: its column pass, then its named constraints
   in name byte order (§3.4);
4. space accounting (§3.3).

Within a tree, findings follow a depth-first walk in child order, so page and row findings come in
key order. On one page the order is `tree_depth_uneven`, `keys_unordered`, `separator_violation`,
then `leaf_not_canonical`, then its rows; on one row, its value finding, then `row_key_not_primary_key`. The column pass reports
per row in column ordinal order. A skip is recorded where its check would have run.

`max_findings` truncates this sequence, so a truncated report is a prefix of the full one. When the
next finding would exceed the limit the check stops, sets `truncated`, and reports `pages` and `rows`
as counted at that moment: a free-list chain page counts once it is read and verified.

## 5. Execution

### 5.1 Snapshot and concurrency

The check pins the database's committed snapshot as a read-only session does
([transactions.md](transactions.md) §8) and holds the pin until it returns. It never takes the
writer gate: commits proceed during a check and the check does not see them. While the pin is held,
reclamation of pages freed after the pinned version waits, so a long check on a busy database lets the
file grow, as a long reader does. Under the page service ([page-service.md](page-service.md)) the
owner and page clients may both check; a client reads its pages through the owner and checks the
generation it pinned.

Pages are read through the handle's pager, so a page already resident was verified when it was
faulted and is not re-read from the device. The catalog tree's nodes are the exception: every check
reads them from the device, as it read the catalog chain before format v56 (§3.1), so a catalog page
damaged under an open handle is found. A host that wants every byte read from storage checks a
freshly opened handle, which is what the CLI does (§7). The check's own faults are not admitted to the
cache beyond what the handle's ordinary cache policy does, so a check does not evict a working set
any more than a full scan would ([pager.md](pager.md)).

### 5.2 Containment

A page that is out of range, already reached, fails to verify or decode, or has the wrong type is
reported once, at the point the walk reaches it, and its subtree is not walked: its rows and
descendants are unknown, so the walk records neither them nor the findings they would cascade into.
A page at depth 256 or deeper (the root is depth 0) is reported `page_corrupt` after it is reached
and without being read: no valid tree over u32 page numbers comes near that depth, and the cores walk
with bounded stacks. Such a page, or a row that stopped at a value finding, makes its tree
**unreadable**. The pinned generation's `meta_invalid` names the meta slot it was read from; a tree
whose root is known only from a damaged catalog page is not walked and counts as unreadable. Order and
bounds findings (`keys_unordered`, `separator_violation`, `tree_depth_uneven`,
`leaf_not_canonical`, `row_key_not_primary_key`) do not: every row was still read.

An unreadable table skips its row count, and reports `table_unreadable` in `skipped` for each of its
indexes' agreement (and its constraint checks), since every comparison against a partly read table
would be noise. Its indexes are still checked structurally. An index whose walk reported any
finding, including an order or bounds finding that left it readable, reports `index_unreadable`
for its agreement: agreement probes the index through its own lookup, which a misordered index can
mislead into missing an entry it holds. Space accounting runs after damage too, but
`live_count_mismatch` is suppressed when any tree was unreadable: pages under an unwalked subtree are
live but unreached, and the damage was already reported. `free_page_live` is never suppressed, since a
reached page is live whatever else is unread.

### 5.3 Cancellation

The check polls its cancellation handle at every page it reads and every row it decodes. A canceled
check returns `57014` and no report: a partial report would look like a clean one for the part not
checked.

### 5.4 Cost and memory

The check is a host operation, like `compact`: it is not metered, charges no session's cost or memory
account, and has no ceiling. Its memory is bounded and does not depend on rows:

- one reachability bitmap of `page_count` bits (a 1 TB file of 4 KiB pages is 32 MiB);
- one root-to-leaf path per tree being walked, plus the pages an index lookup faults through the
  pager;
- the derived entries of one row at a time.

Index agreement probes the index once per derived entry instead of sorting either side, so its work
is `O(entries × log entries)` page lookups and no spill is needed. This is the non-foreclosure rule of
CLAUDE.md §9: nothing in the check requires a table to fit in memory.

## 6. Testing

The check is host API, so it is not in the SQL corpus. Its contract is tested with:

- **The reference.** `spec/fileformat/integrity.rb` is a fourth voice, run as `ruby
  spec/fileformat/verify.rb --integrity-check [--quick] [--constraints] [--max-findings N] FILE…`. It checks a file
  as a freshly opened handle sees it, so what `open` reads (meta, manifest, catalog, free-list chain)
  must load and anything else is a finding. It derives what it can without SQL: every check of
  §3.1–§3.3, the constraint pass of §3.4, and agreement for every index kind whose key expressions and predicate fall in the small
  expression subset it evaluates (column references; integer, text and boolean literals; `+ - *` with
  the integer overflow trap; `||`; comparisons; `AND`/`OR`/`NOT`; `IS [NOT] NULL`; `lower`/`upper`
  over ASCII text). An index outside that subset (a host function, a time zone, non-ASCII case
  mapping, text this binary cannot parse), and likewise a `CHECK` outside it, an `interval` typmod
  column pass, or a uniqueness or foreign-key pass over a key type whose bytes it cannot split or
  encode, is listed under
  `reference_unchecked`, outside the cross-core report. The skips that need jed's parser or the
  environment (`unparsable_definition`, `missing_host_function`, `missing_loaded_data`) are therefore
  per-core unit tests over the goldens that carry them, not fixtures.
- **Damaged fixtures.** `spec/fileformat/integrity/<name>.jed` with `<name>.json`, generated by
  `verify.rb --generate` and checked by `mise run verify`. Each starts from one from-scratch image (a
  40-row table and a column index, both several leaves deep) and applies one deterministic damage,
  recomputing checksums where the damage is semantic so the logical checks are what catch it: a
  flipped leaf byte (`page_corrupt`), two rows' keys swapped (`keys_unordered`, and under `full` the
  index entries they no longer match), a row re-keyed into a gap (clean under `quick`;
  `index_entry_missing` and `index_entry_count_mismatch` under `full`), a dropped index entry and
  an extra one (`full` only), a wrong row count, a wrong live count, a live page on the free list,
  and a table interior naming an index leaf (`page_corrupt`, `page_reached_twice`). A table `s`
  keyed by a `text` column (stored in the leaf, so not derivable from the key) has a clean fixture and
  one with a row re-keyed into the gap above its key (`row_key_not_primary_key`; under `full` also
  `index_entry_missing` and `index_entry_count_mismatch`, since its index entry names the old storage
  key). Two more leaves are re-encoded against the writer's choices, each reporting only
  `leaf_not_canonical`: `s`'s last leaf with its key prefix one byte short (`leaf_prefix_short`),
  and `t`'s one-row last leaf with its `v` column as base plus offsets where the plain region is
  smaller (`leaf_region_kind_wrong`). I3 adds
  fixtures over a second table, `u`, carrying an expression index `(v + 1)`, a partial index `(v) WHERE
  v < 50`, a GIN over an `i32[]` and a GiST over an `i32range`, each several pages deep, with damage
  to each kind: a posting dropped from a run and one added, a run whose recorded body overruns it
  (`page_corrupt`), a GiST leaf entry dropped, a GiST interior
  bound shrunk (`gist_bounds_violation`), a wrong expression-index entry, a row whose `v + 1`
  overflows (`index_entry_error`), and a partial-index entry for a row its predicate excludes. I4 adds
  fixtures, run with `constraints`, over a parent `p` (NOT NULL, `varchar`, `decimal` and `timestamp`
  typmods, two CHECKs, two UNIQUE constraints) and a child `c` with three foreign keys (to the primary
  key, to a unique text column, and `MATCH FULL` to a two-column unique key): one clean, one built
  from rows that break every constraint kind (a file the engine never writes, its indexes consistent
  with its rows), one whose parent leaf fails its checksum (`table_unreadable` for the parent's
  constraints and the foreign keys into it), and one whose unique index is misordered
  (`index_unreadable` for its uniqueness and the foreign key through it). I6 adds two more,
  run with `constraints`: `constraints_ext_clean` and `constraints_ext_broken`, over a table with a
  GiST exclusion (`room WITH =, span WITH &&`), a partial one, and a btree one; a composite column
  with a `NOT NULL` field, plain and in an array; and columns over a `NOT NULL` domain, a domain
  with a `CHECK`, a domain over that domain, an array of a domain and a composite with a domain
  field. The broken file holds overlapping and equal-keyed rows (participating and not), NULL
  `NOT NULL` fields at both depths, and values every domain rejects. The
  `.json` holds the expected report (§2 minus `detail`) for `quick` and `full`, and for one fixture a
  truncated run.
  Every core must reproduce each exactly when it opens the fixture as a file (an in-memory copy has
  no persisted live count or free list, §2). Each damage leaves a file that opens: none touches what
  `open` reads.
- **The registry.** `verify.rb` checks that `findings.toml` is well-formed and that every expected
  finding has a registered, `fresh` kind setting exactly the fields its entry names.
- **Clean goldens.** Every golden that opens checks with no findings at both levels, in the reference
  and every core. The exceptions are deliberately damaged: the `malformed_*` goldens (some open, since
  leaves are read lazily, and must then report a finding) and `collation_skew_corrupt.jed`, whose
  index is ordered for another collation version: the cores skip its agreement as
  `missing_loaded_data`, and the reference, which has no loaded collation data, reports the
  mismatch.
- **Simulation.** The runners' image checker becomes a call to the engine's check on the opened copy
  (asserting no findings, plus the expected-version check that stays in the runner); the `corrupt`
  step's oracle gains "the check reports a finding naming the flipped page, or the flip was harmless".
  The live checker stays as it is.
- **Per-core unit tests** for the host surface only: `42704`, cancellation, `max_findings`
  truncation, running beside an open writer, an in-memory attachment committed to between pin and
  capture, and `key_block_mismatch` (a copy planted at rest under an open owner, and none after a
  credential change).

## 7. CLI

`jed check` is a reserved first-token verb, like `migrate` and `pages` ([cli.md](cli.md) §3.1):

```
jed check [--quick] [--constraints] [--max-findings N] [--format text|json] [credential flags] DBFILE
```

It opens `DBFILE` read-only (the existing credential flags apply to an encrypted file), checks `main`,
prints one line per finding and skip and a summary (`json`: one JSON object, the report of §2), and
exits as the rest of the CLI does: `0` with no findings, `1` on a usage or open error, `2` with
findings (the CLI's code for "the operation ran and failed"). An open that fails with `XX001` prints a
single `open_failed` pseudo-finding carrying the error and exits `2`, since that is the answer to "is
this file sound?". Attachments are checked by opening them directly. The output format is
[cli.md](cli.md) §3.2.

## 8. Follow-ons

- a metered SQL form, if a use appears;
- checking all attached databases in one call (today the host loops);
- an offline mode that checks every recoverable generation, not only the one recovery selects
  (`verify.rb --check-image` covers that for diagnosis);

## 9. Slices

| slice | delivers |
|---|---|
| **I1** ✅ | `spec/integrity/findings.toml`; the reference `spec/fileformat/integrity.rb` (`verify.rb --integrity-check`); the damaged fixtures and expected reports; the clean-golden and registry checks in `mise run verify` |
| **I2** ✅ | Rust, Go, and TS (§3.1–§3.3, §5): the sim checkers' logic moved into the engine, extended with separator, depth, overflow-decoding, and catalog checks; the host API in all cores and the TS async API, with `full` agreement for the column B-tree indexes the reference covers; the simulation image checker rebuilt on it; every fixture's report reproduced and every clean golden clean in every core; the live-only kinds unit-tested |
| **I3** ✅ | `full` for every other index kind (expression, partial, GIN, GiST) and GiST bounds, in the cores and the reference, with fixtures |
| **I4** ✅ | `constraints` option, in the cores and the reference (`CHECK` within its expression subset), with fixtures |
| **I5** ✅ | `jed check` in the CLI and cli.md; `/web` docs |
| **I6** ✅ | `EXCLUDE`, domain and composite-field `NOT NULL` re-checks in the `constraints` pass, in the cores and the reference, with fixtures; the live key-block finding; distinct versions for an in-memory attachment's commits |

I2 is the largest, and I3–I5 each depend only on it, so they can run in parallel once it lands.
