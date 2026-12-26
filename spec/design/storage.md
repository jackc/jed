# Storage seam — design

> The reasoning behind the storage architecture: the block interface every host
> implements, the page model, how it carries the §3 commit model, and how it stays
> pluggable. This is a *design* doc — there is no storage data table yet; the byte-exact
> on-disk **format** (and its fixtures) is authored in [../fileformat/](../fileformat/)
> when the first slice needs to persist (CLAUDE.md §11 step 5). When a decision here
> changes, update [CLAUDE.md](../../CLAUDE.md) §3/§9 in the same edit.

The engine is embeddable and single-file (CLAUDE.md §1, §9). The **storage seam** is the
narrow interface between the language-independent core logic and the host's actual storage
(a file, OPFS, memory). Designing it early is what makes "single-file, embeddable,
everywhere" real rather than retrofitted (CLAUDE.md §9).

## 1. Design targets (CLAUDE.md §9)

- **Durable on-disk storage is the dominant mode; the dataset is RAM-sized.** Two facts at
  once (CLAUDE.md §9). Persistent disk databases are the overwhelming-majority case — *not*
  ephemeral in-memory ones — so **durability is core** (crash recovery, ordered writes, fsync
  at commit); a pure in-memory database is a real but minority mode. And the dataset is
  typically small enough to be **fully resident**, so the in-memory representation is still a
  **first-class concern** (a fully-resident working set, not a partial cache) and warm reads
  are served from memory. The core operates on in-memory structures; persistence is how those
  structures are made durable, and for the dominant use case it is **always present**, not
  optional.
- **Must not preclude larger-than-RAM (TB-scale) datasets.** RAM-sized is the dominant case,
  not a hard limit (CLAUDE.md §9): the engine must eventually serve a **TB-scale file far
  larger than RAM without falling over**, and nothing here may foreclose it. The
  non-foreclosure hooks are the page-structured format (§5), the page/block storage seam
  (§2), order-preserving keys (encoding.md), and *logical* per-page cost metering (cost.md).
  Most of the Phase-6 path has **landed**: incremental COW commit (dirty pages only; large
  write sets stage to disk pages, not all RAM — §4), B-tree interior pages (replacing the
  step-5b flat record chain — §6), and demand paging / a bounded **buffer pool** (resident
  set = a cache of pages with eviction — [pager.md](pager.md), §6). Sort, hash JOIN,
  aggregate and DISTINCT now **spill to disk** under `work_mem` ([spill.md](spill.md));
  source spools and streaming cost prepasses avoid direct scan materialization.
  Whole-query admission and other allocation owners remain in [memory.md](memory.md).
  **Binding rule for present work:** no code
  above the storage seam may assume full residency — no "load = whole file into one buffer," no
  operator that requires its whole input/output in RAM. The whole-image serializer now survives
  only as `create`'s from-scratch write and the golden generator (§4), not the commit path.
- **SSD-backed persistence.** Persistence targets SSDs: page-aligned I/O,
  write-amplification awareness, no HDD seek-minimization heuristics.
- **Single file per database.** One database = one file (plus possibly a transient
  side file during commit — see §4).

## 2. The seam: a block device interface

The core sees storage as a flat array of fixed-size **blocks** (pages) addressed by index,
behind a tiny interface each host implements:

```
read_block(index)        -> bytes            # read one page
write_block(index, bytes)                     # stage one page write
allocate_block()         -> index             # grow by one page
sync()                                         # durability barrier (fsync-equivalent)
block_count()            -> count
```

> **The formal interface is [hosts.md](hosts.md).** Those are the *pager's* block-level
> operations; the per-host **byte backing** beneath them — the five-method `BlockStore`
> (`read_at`/`write_at`/`sync`/`size`/`set_size`), the per-core idiomatic mapping, the host
> catalog (in-memory / file / OPFS), and the decoration layering (where the encryption codec
> and the replication tee sit) — is specified there. This section fixes the *model*; hosts.md
> fixes the *interface every host conforms to*.

Hosts:

- **Go core** — `os.File` with `ReadAt`/`WriteAt`/`Sync` (pure Go, no cgo — CLAUDE.md §2).
- **Rust core** — direct file access (`pread`/`pwrite`/`fsync`-equivalent).
- **TS core** — a Node host (direct `fs`, `fileblockstore.ts`) **and** the browser host (OPFS,
  `FileSystemSyncAccessHandle`, `opfsblockstore.ts`) both exist (hosts.md §5). The browser host
  landed as an *added seam, not a reshape* — exactly as the host-agnostic design intended — with the
  engine running in a Web Worker behind an async client.
- **In-memory** — a `Vec`/slice of pages; the natural fit for the in-RAM target and the
  default for tests (no filesystem, fully deterministic).

The core logic above this seam is **identical across implementations** and storage-host
agnostic. Only the few methods above are per-host. Keep the interface this small: every
method is something every host (including OPFS and pure memory) can implement cheaply.

## 3. Page model

- **Fixed-size pages**, page-aligned (SSD target, §1). **Default 8 KiB**, recorded in the
  file header so it is a format parameter, not a hardcoded constant — matches PostgreSQL's
  default block size (a well-proven choice on SSD/OS page granularity) and stays revisitable
  per the fixtures without code assumptions. The size must be a **power of two** in
  `[256, 65536]` (nine legal values; [../fileformat/format.md](../fileformat/format.md) *Page
  model*) — power-of-two keeps every page boundary sector-aligned (no read-modify-write
  amplification) and matches SQLite/PostgreSQL.
- **Page 0 is the header / meta page**: magic number, format version, page size, and the
  **root pointer(s)** for the committed state (§4). Byte layout is specified in
  [../fileformat/](../fileformat/) with fixtures, including the cross-core round-trip test
  (a file written by Rust must be byte-readable by Go and vice versa — CLAUDE.md §8).
- Keys within a page (and across pages, via the page structure) are stored in the
  order-preserving key encoding ([encoding.md](encoding.md)), so iteration is raw byte
  order — no comparator callback into the core.

## 4. Commit model (carries CLAUDE.md §3)

The §3 concurrency rule — single writer, readers blocked only during the commit window —
lands in the storage layer as a **root-pointer swap**:

1. The last committed state is reachable from a **root pointer** in the meta page. Readers
   follow the *current* root and see a stable, consistent snapshot. They never block on an
   in-flight writer.
2. A writer accumulates all changes in a **private in-memory staging area** (the pending
   write set), leaving committed pages untouched. New/modified pages are written to
   *unused* page slots — committed pages are never overwritten in place while readers may
   be reading them (copy-on-write discipline).
3. **Commit (v33)** = write new body pages and their content manifest, publish the alternate
   meta slot, then execute one durable `sync()`. Recovery validates the manifest before
   accepting that root. The meta publication and final barrier use the short commit lock.
   [Validated COW](validated-cow.md) specifies the protocol, recovery, and reuse proof.
4. After commit, the pages the old root referenced but the new one does not become free for
   reuse. **Not MVCC** (CLAUDE.md §3): exactly one committed version plus one writer's
   pending set — no version chains, no per-row timestamps, no vacuum. Page reclamation is
   free-list bookkeeping, not version GC.

The single-writer COW root-swap model began with bbolt-style ordered publication. Since v33,
**two checksummed meta slots plus explicit dependency validation** permit one commit barrier.
A meta page need not be atomically written: a torn page, incomplete manifest, or missing dirty
page rejects that candidate, preserving the preceding complete snapshot. The free list
protects every dependency of that preceding manifest, including orphan writes. Details are
in [validated-cow.md](validated-cow.md) and [../fileformat/format.md](../fileformat/format.md).

> **Status (P6.1, `format_version` 2): incremental copy-on-write has landed.** A commit now
> writes only the **dirty** pages a mutation introduced — the path the copy-on-write B-tree
> copied (root→leaf), plus the rewritten catalog chain — to fresh **appended** slots, then
> publishes the new root by writing the **alternate meta slot** (`txid & 1`) and `sync`ing.
> The two meta slots, checksum, root pointer, and original two-barrier ordering carried
> forward from step-5b; v33 replaces that ordering with validated COW. P6.1
> activated the **slot alternation** the whole-image writer had stubbed (both slots = same
> `txid`). Each table's rows are now a per-table **on-disk B-tree** (interior + leaf node
> pages) whose node layout and **size-driven split/merge** are a §8 byte contract
> ([../fileformat/format.md](../fileformat/format.md)). The block seam (§2) is real: a commit
> writes individual pages in place / appends, rather than rewriting the whole file.
>
> **Free-list reclamation has since landed** — P6.2 reconstruct-on-open, then **v25 persisted +
> continuous within-session** (§6): the commit allocator reuses dead pages from a free-list that
> is now **read from the persisted `page_type 7` chain on open** (no reachability walk) and
> **reclaimed in-commit** each commit, so the file stays bounded within a session too. **Open now
> reads only the interior spine** — the two reasons it used to touch every leaf are both gone (v25
> dropped the free-list reachability walk; v28 persists the exact per-table row count in the
> checksum-protected catalog, replacing the former eager leaf sum), making tree loading
> O(interior spine) rather than O(file). V33 recovery also hashes the latest dirty-page set;
> a large last transaction therefore increases open work. Demand paging / the bounded buffer pool (P6.4,
> [pager.md](pager.md)), overflow pages for over-large values, and LZ4 compression (both v3,
> [large-values.md](large-values.md)) have **also landed**, as have spilling hash JOIN,
> aggregate and DISTINCT ([spill.md](spill.md)). Complete query-memory admission remains
> separate ([memory.md](memory.md)). The
> whole-image `to_image` survives as the **from-scratch** serializer used by
> `create`'s initial write and the golden fixtures (the special case where every node is
> dirty); the live commit path is the incremental one.
>
> Go context cancellation covers writer acquisition and the last check before commit work;
> it does not interrupt publication or change an already-committed operation into a cancellation
> error ([api.md](api.md) §11.4). Callback panic cleanup rolls back before releasing the writer gate.
>
> The **host API** ([api.md](api.md)): the durability recipe is now a **dirty-page write +
> alternate-meta-slot publish + `fsync`** (replacing the step-5b temp-file + atomic-`rename`
> whole-file swap, which only worked because the whole file was rewritten). Atomicity comes
> from meta-slot alternation, manifest validation, and the final durable barrier. `commit` is **explicit** and `close` does not auto-flush (api.md §2).
>
> **Durable-commit preallocation ([pager.md](pager.md) §7).** That per-commit `fsync` was made
> ~3× cheaper without changing the model: the block seam **preallocates file growth geometrically**
> (≈doubling, floored at 16 KiB and capped at a 1 MiB chunk — real, durably-allocated zero blocks
> ahead of the committed `page_count`, SSD-target page-aligned writes, CLAUDE.md §9) and the body+meta
> barrier uses the host's durable data-sync primitive (**`fdatasync`** on Linux), so a steady-state commit overwrites already-allocated space and pays no
> ext4 file-growth metadata journaling. A small database's file stays proportional to its data (no
> fixed 1 MiB minimum); a large one still grows in 1 MiB chunks. Byte- and cost-neutral (the slack is
> unreferenced trailing zeros the loader ignores; `create`'s from-scratch image is **not**
> preallocated, so the goldens stay byte-exact).

**The root swap, in two backings (transactions.md).** The §3 staging buffer + atomic publish
this section describes is realized in [transactions.md](transactions.md): the writer's
pending set is an **immutable in-memory `Snapshot`** (a working root built from the committed
root via a persistent, structurally-shared ordered map), and the "root-pointer swap" of step
3 is **the in-memory `Snapshot` swap in Phase 5** and **the meta-page root pointer in Phase
6** — the same atomic publish, two backings. P6.1 realized the Phase-6 backing: the in-memory
store was already a copy-on-write B-tree (transactions.md §3), so "B-tree interior pages" and
"incremental COW commit" collapsed into **one slice — page-backing the tree that already
exists**. Each in-memory node carries an on-disk page id; copy-on-write leaves the new path
nodes without one (dirty); commit writes exactly those, assigns them appended pages, rewrites
the small catalog chain, and publishes the alternate meta slot. The transaction API is
unchanged (frozen) across the switch — only the materialization moved from whole-image to
dirty-page-only.

## 5. Pluggability (keep the door open — CLAUDE.md §9)

SQL is the primary access path and everything must be reachable through it (CLAUDE.md §1),
but the seam is deliberately positioned so it is **not** the only possible one:

- **Physical layout behind the relational layer.** The relational layer addresses tables
  and rows; *how* a table is laid out on pages (row-oriented now; column-oriented or
  key-value possible later, per CLAUDE.md §9) is below an internal table-access interface.
  Row-oriented is the only layout built now; the interface is shaped so an alternative
  layout is an added implementation, not a rerewrite. **Undecided whether either ships.**
- **Low-level direct access.** The block seam (§2) and the key encoding ([encoding.md](
  encoding.md)) together already make a sub-SQL access path *possible* (e.g.
  `value = getValue("tableName", key)` — CLAUDE.md §9). Not built now; the requirement is
  only that the architecture not foreclose it. Concretely: the key encoding and row format
  are specified independently of the SQL layer, so a direct reader could reuse them.

These are explicitly **not** commitments to build — they are constraints on where the seam
sits so the options stay open (CLAUDE.md §9).

## 6. Open / deferred

- **On-disk byte format** — ✅ **authored** in [../fileformat/format.md](../fileformat/format.md):
  magic/version, double-buffered meta with a checksum, the relocatable catalog (a page chain through
  v55; a B+tree from v56, below), the **per-table page-backed B-tree** (interior + leaf nodes), the size-driven split/merge byte
  contract, record layout, value codec, byte-exact fixtures, and the cross-core golden
  round-trip (CLAUDE.md §8). This doc fixes the *model*; that fixes the *bytes*. **`format_version`
  2** (page-backed; the step-5b whole-image v1 is a clean break, not read).
- **Incremental commit (COW path, B-tree interior pages)** — ✅ **landed (P6.1).** A commit
  writes only the dirty path of the copy-on-write B-tree + the rewritten catalog to fresh
  appended pages, then publishes the alternate meta slot (§4 status note). The no-PK rowid is
  a **monotonic counter**, reconstructed on load as `max key + 1`.
- **Free-list / page reclamation** — ✅ **landed (P6.2 reconstruct-on-open, then v25
  persisted + continuous).** P6.1 *leaked* every page an old root dropped (the file grew on
  every commit); P6.2 reconstructed a free-list — `[2, page_count)` minus the pages reachable
  from the committed root — **on open**, and the commit allocator (§4) reuses them (lowest
  index first) before extending the file. **v25 persists the free-list** (meta offset 28 →
  a `page_type 7` chain — [../fileformat/format.md](../fileformat/format.md) *Free-list page*),
  so **open reads it directly** rather than reconstructing it by walking every leaf (the second
  full leaf pass for spillable overflow chains is gone). Persistence is paired with **continuous within-session
  reclamation** for the file/in-memory main domain: a file commit **lists the pages it orphans in
  its own free list** (the live-delta walk's tree nodes and overflow chains plus the previous catalog
  chain, GiST, free-list and manifest pages; from v56 the catalog is one of the walked trees and has
  no chain), reusable from the next commit, so the file stays at its
  live pages plus the last commit's writes and the O(live) reachability walk runs only as a backstop
  for leaks (format.md *Reclamation*, [incremental-reclaim.md](incremental-reclaim.md)); an in-memory
  store rebuilds periodically once the pages off its free list pass ~2× the live count at the last
  rebuild — because with open no longer reconstructing, orphans left unpersisted would leak permanently
  (a short open→commit→close session especially). This is what makes the **oldest-live-snapshot
  watermark** (transactions.md §8 — a page listed by commit `T` is reusable only once
  `oldest_live_txid ≥ T`) **load-bearing**: reuse of a commit's listed orphans, and the rebuild, are
  deferred while any reader pins an older version. A free-list page is drawn from the free-list itself (never the
  high-water), so persisting the free-list does not grow the file, and it is torn-write-safe (a
  reused/rewritten page is dead at the fallback snapshot). An in-memory database reclaims the
  same way with **no persistence** (no meta, never reopened — post-commit RAM rebuild).
- **Open reads only the interior spine** — ✅ **landed; exact counts persisted in v28.** After v25
  removed the reachability walk, the *last* reason open touched every leaf was summing the per-table
  row count from each leaf header. `read_skeleton` builds the demand-paged interior skeleton
  **without reading the leaf level** — it exploits the B+tree
  same-depth invariant (an interior's children are homogeneous), resolving only the **first** child of
  each interior to classify the level, then referencing leaf siblings as `OnDisk` without reading
  them. v28 appends the table's exact nonnegative `i64` count to its catalog entry and installs it
  with that skeleton; `(root_data_page == 0) == (row_count == 0)` is checked without a leaf walk.
  Working-snapshot insert/remove maintains the count with the root, so rollback restores both.
  Tree loading remains **O(interior spine)**. For a nonempty table without a primary
  key, follow the last child at each level of the loaded skeleton and read the
  rightmost leaf's last key to recover the next synthetic rowid. Check that
  the key is present, is eight bytes and has a representable successor.
  Do not infer the next key from the row count, since deletes can leave gaps.
  Other leaves undergo the usual on-demand checks. This does not change
  manifest validation, the classify peeks or the full integrity walk.
- **Live page count** — ✅ **landed (v34).** Meta offset 56 records the exact number of pages
  reachable from the catalog root, so the file-backed `max_storage_bytes` limit
  ([memory.md](memory.md) §8.7) never walks the file at open. Each commit derives the new count from
  the previous one. Add every live page the commit writes and subtract the previous B-tree
  (including the v56 catalog) and GiST pages outside the subtrees the two snapshots share.
  Count each orphaned leaf's overflow pages from its external pointers' lengths,
  except the chains a rewritten record kept ([large-values.md](large-values.md) §15).
- **The catalog as a B+tree** — **`format_version` 56: landed in all three cores, the Ruby
  reference and the goldens (2026-11-28)**
  ([catalog-tree.md](catalog-tree.md); bytes in [../fileformat/format.md](../fileformat/format.md)
  *Catalog*). Through v55 the catalog is one chain of pages, rewritten whole by every commit that
  changes a byte of it: a moved root, a row count, a sequence's counter. With statistics in it that is
  about a megabyte for a single-row commit. v56 stores the catalog as one more copy-on-write tree of
  entries keyed by kind and name, with each table's mutable state (its roots and row count) in an
  entry apart from its definition, so a commit writes the catalog leaves whose entries changed and
  no others. Nothing above the storage layer changes: the catalog is still loaded whole at open and
  is not visible to SQL. The status notes above describe the chain, which is what the Rust and
  TypeScript cores still implement.
- **Persisted bindings.** The catalog retains the selected function signatures and their
  roles alongside stored expressions. This lets new SQL select a new overload while existing
  indexes, checks and stored generated columns keep their original meaning. See
  [extensibility.md §8.0](extensibility.md) and [format v91](../fileformat/format.md).
- **Multi-process file locking** — ✅ **landed ([locking.md](locking.md),
  [page-service.md](page-service.md)).** A stable `<path>.lock/` bundle (`protocol-v2`, carrying the
  `presence` and `arrival` OS locks) elects one owner, the `presence EX` holder, which alone reads and
  writes the file; under `locking = auto` other processes are page clients that read pages from, and
  commit whole deltas through, the owner. The owner keeps the current foreground path and allocator.
  Free-page reuse, free-list persistence/rebuild, truncation, and compaction run only on the owner,
  gated by its reader watermark, which counts client pins. File attachments are non-serving owners of
  their files. The bundle, rather than the replaceable database inode, remains locked across
  compaction (locking.md §3–§6).
- **File compaction / shrink (returning space to the OS)** — ✅ **landed (all three cores;
  host API [api.md](api.md) §2.6).** The free-list (above) recycles dead space for *jed*, but it
  gives back only free space at the *top* of the file (trailing truncation, below): `page_count`
  is otherwise a high-water (plus the pager.md §7 preallocation slack), so insert-a-lot-then-delete
  leaves the file near its peak size. (This
  is the SQLite/PostgreSQL default too — both reuse freed space and shrink only under an explicit
  `VACUUM`.) The host-invoked **`compact(name)`** re-serializes the committed snapshot at `txid + 1`
  through the from-scratch serializer — the **garbage-free packed image** `create` writes
  ([../fileformat/format.md](../fileformat/format.md) *From-scratch image*) — streaming it page by
  page into `<path>.jedtmp` (never a whole-image buffer, so a larger-than-RAM file compacts in
  bounded memory), then atomically swaps it in (the `create` temp-file + `fsync` + atomic `rename` +
  dir `fsync` recipe, [api.md](api.md) §3) and re-adopts the pager on the new, minimal file. One
  pass reclaims **all** dead space and **defragments** (the SQLite `VACUUM` / PostgreSQL `VACUUM
  FULL` flavor), and it is **crash-safe for free** — the atomic rename is all-or-nothing, so a crash
  leaves the prior file intact. It is **explicit, not automatic-per-commit** — a per-commit
  truncation would fight the §9/pager.md §7 preallocation (truncate → regrow → re-`fsync` churn) —
  and it **never waits**: a held writer gate, any pinned reader (the watermark, transactions.md §8),
  or a page client's pin (locking.md §6) is `55006`, as is compaction requested by a page client. Compaction renumbers pages but
  keeps every tree node, so later results **and costs** are unchanged. It **needs nothing new at
  the seam** (§2, [hosts.md](hosts.md)) beyond the host's atomic rename — which is why the OPFS host
  is `0A000` for now. An in-memory database compacts by replacing its `MemoryBlockStore` with the
  image.
- **In-place trailing-free truncation** — ✅ **landed (all three cores; no format bump).** The
  lighter, automatic complement to compaction (the PG-plain-`VACUUM` / SQLite-`incremental_vacuum`
  flavor): a file commit whose top pages `[k, page_count)` are all on the persisted free list
  lowers `page_count` to `k` and, after its final barrier, shortens the file to `k` plus one
  preallocation step (pager.md §7). No rewrite and no host call; it reclaims only *trailing* space
  the free list already holds, so interior dead pages still need `compact`. It is sequenced against
  the two-meta-slot fallback (only pages dead at the fallback are truncated, the shrink follows the
  barrier), the watermark (it uses the free-list reuse gate), validated-COW recovery (a truncated
  page is in no manifest), the live page count (unchanged: the pages were dead), and the page
  service (owner only; a client's delta never shrinks the high-water), and batched durability
  (under `synchronous = off` only a batch's first commit lowers the high-water and the file is
  shortened at the flush, validated-cow.md §4). Bytes:
  [../fileformat/format.md](../fileformat/format.md) *Trailing truncation*. A per-commit
  truncation does not fight preallocation because the shrink keeps one growth step of slack.
- **Buffer pool / demand paging** — ✅ **landed (P6.4)** ([pager.md](pager.md)). The resident
  set is a **bounded cache of pages** with eviction instead of the whole file (CLAUDE.md §9), so
  a database far larger than RAM is served by paging the working set in on demand through the
  block seam (§2). It is a **universal** buffer pool (every read paged, no full-residency fast
  path — pager.md §1), reached **seam-foundation-first** (P6.4a routed the load/commit through
  the pager with no residency change; P6.4b made `pmap` nodes lazy + bounded the resident set;
  P6.4c added the `cache_bytes` memory-budget API + hardening). The `page_read` cost unit (P6.3)
  is a **logical** count, so the cache stays invisible to the deterministic cost (pager.md §5,
  cost.md §3). The whole-image load survives only as `from_image`/`create`/the goldens (§1).
- **Within-page structure** — the tree is a **B+tree** (v24, [bplus-reshape.md](bplus-reshape.md)):
  a **leaf** page holds **all** the records, column-major (each record stores its key + each
  column's value in per-column class-shaped regions — format.md *Leaf node*); an **interior**
  page holds only `separator keys + N+1 child pointers` (record-free routing). Slotted-page
  layout (intra-page free space, in-place updates) is a later refinement; P6.1 rewrites a whole
  node page when it changes.
- **Crash-recovery story** — the meta double-buffer (§4) gives atomic commit; **no WAL is
  needed** — the copy-on-write + root-swap model gives both atomicity *and* reader/writer
  concurrency (transactions.md §10) for free, which are the two reasons an embedded engine
  usually grows a WAL ([replication.md](replication.md) §1). A separate WAL stays deferred and,
  on current analysis, unmotivated even for replication (block-shipping the commit delta
  suffices — replication.md). The atomicity is **verified at the actual commit points** by the
  **fault-injection seam** (§7): a per-core, test-only one-shot crash/tear armed on the pager,
  with a cross-core recovery matrix asserting that a crash anywhere recovers to a valid snapshot.
- **At-rest corruption detection** — distinct from crash recovery (which protects the *commit*
  boundary), this protects a *quiescent* page against bit-rot. Through `format_version` 6 only
  the two meta slots were checksummed; a flipped bit in any catalog page, B-tree node, or
  overflow page went undetected and silently produced wrong rows or a panic. **`format_version`
  7 adds a per-page CRC-32/IEEE to every body page** (the page header grows 12→16 bytes —
  [../fileformat/format.md](../fileformat/format.md) *Page header*), verified the instant a page
  is parsed: a mismatch is `data_corrupted` (`XX001`). Because every read funnels through that
  parse, corruption is caught the instant the page is read: **at open for a catalog or interior
  (routing-spine) page** — the pages the demand-paged loader reads — and **at fault for a leaf or
  overflow page**, which open no longer reads (open reads only the interior spine — the free-list
  reachability walk is gone and v28 loads row counts from the catalog). Either way it is caught **or inert**
  (a corrupted *dead* page is never read), never served as wrong rows; a full scan validates every
  live page. It is **not** end-to-end integrity (a malicious rewriter can recompute the CRC; that is
  the encryption-at-rest / authenticated-page door below, not this), and it is **not** metered
  (physical I/O, invisible to `page_read` cost). A dedicated per-core corruption test
  complements the fault-injection matrix.
- **Structural validation of CRC-valid pages** — the CRC proves a page was written whole, not that
  it is the page its referrer meant, nor that its lengths and offsets agree with each other. A
  misdirected pointer, a page copied from another tree, or a page whose structure lies with a
  resealed CRC (the shapes the deterministic simulator produces when pages are reused wrongly)
  reaches the decoders, so every decoder treats its input as untrusted (CLAUDE.md §13): any
  inconsistency is `XX001`, never a panic, an unbounded loop or recursion, an allocation sized by
  a stored count, or an index past a slice. Concretely, in every core: page-to-page walks (B-tree
  and GiST trees, the catalog's chain through v55 and its tree from v56, overflow chains) reject a
  page reached twice; recursive tree
  walks stop at depth 256 (far beyond any real tree, but within every core's native stack); B-tree
  leaves must sit at one depth; an item count must fit its page before it sizes anything; a stored
  length or count only hints a preallocation up to a fixed cap (decoding grows past it as bytes
  actually arrive); a leaf served from the buffer pool must have the column layout of the tree
  asking for it — the same value codec per column (the pool is keyed by page alone, so a pointer
  into another table's cached leaf is otherwise read with the wrong regions or types); a decimal
  digit group is ≤ 9999, a stored range's finite bounds are ordered, an array's upper bounds fit
  `i32`, a stored `json` or `jsonpath` text is UTF-8, a stored key column is never NULL, and a key value matches
  its column type; and the catalog facts the executor relies on are checked once at open — table
  names and index names are unique, a decimal typmod is one DDL accepts, a no-PK table's last
  rowid key is an in-range 8-byte key, a composite type has a field and every composite reference
  resolves before a table uses it, key columns are keyable, a GIN or GiST column has an operator
  class, a foreign key names its parent's PK or UNIQUE columns with equal types, an exclusion
  constraint matches its GiST index's columns with fitting operators, and a row count fits the
  file. A row count that disagrees with its tree is caught when a commit writes it, as is a GiST
  node rebuilt from corrupt keys that no longer fits its page; an index entry that disagrees with
  its table's rows is caught where the executor meets it. Opening retains GiST roots without
  reading the index. An invalid GiST page reports `XX001` on access, so a probe of a disjoint
  branch can still succeed. The shared regression is the Ruby-forged
  `malformed_*` fixture family ([../fileformat/verify.rb](../fileformat/verify.rb),
  `suites/storage/malformed_*.test`; the open-time cases use the `# fixture: <path> error XX001`
  form, conformance.md); per-core resealed-corruption fuzzers mutate every body page of every
  golden, reseal its CRC, and require an engine error or success. Wrong rows from a whole-page
  transposition between same-shaped trees remain undetectable here, as above.
- **Alternative physical layouts & direct-access API** — kept open (§5), not scheduled.
- **Encryption at rest (file-level)** — **the core variant is built** in the Rust, Go and TS
  (Node) cores (CLAUDE.md §9); **designed in [encryption.md](encryption.md)**, bytes in
  [../fileformat/encrypted.md](../fileformat/encrypted.md). Credential change, rotation and
  conversion, scratch encryption, page-service/replication support and the browser host are still
  to build and fail closed meanwhile (encrypted.md §10). The insertion point is a **page codec in the core, just
  above the block seam** (a thin layer, not a per-host duty — hosts.md §6), encrypting page
  bodies with standardized AEAD and envelope encryption. Credential changes rewrap the data
  key in a dedicated double-buffered key block, never in the meta slots; data-key rotation (and
  encrypting or decrypting an existing file) is compaction under a new key. Every page key is
  derived from a fresh random salt, so nothing is allocated across commits and `(page_index,
  txid)` is not relied on; identical crypto inputs must produce identical bytes. Every page type
  is authenticated, and every pointer in an encrypted file binds the full AEAD tag of the page
  it names, so page-level replay is `XX001` (or, for a page the newest commit's manifest lists, a
  clean fallback to the previous generation, as for any incomplete commit) and the encrypted file is a distinct format variant
  with its own goldens and cost family; whole-file rollback needs a separate contract. Manifest
  page identities are over on-disk (ciphertext) bytes. Page capacity excludes a reserved region
  that is never a user setting (a plaintext file reserves nothing); scratch encryption is a
  handle-level setting using an ephemeral per-file key, because scratch belongs to the session
  while encryption belongs to each attached file (encryption.md §4–§6). Vetted libraries
  use safe APIs, with reviewed accelerated backends under CLAUDE.md §14. The present requirement is only
  that the format and seam not foreclose it — concretely, don't bake in assumptions that page
  bytes are plaintext-comparable on disk (already satisfied — hosts keep page bytes opaque).
- **Replication** — kept open, not built; **designed in [replication.md](replication.md)**.
  Decided: **block-shipping** the per-commit page-delta (the dirty pages + meta swap §4 already
  produces), in `txid` order, **not a WAL**. Inherits the §8 byte-identity (a delta applies
  byte-identically on any core/host) and the §4 atomic-apply recipe; the tee sits **below** the
  encryption codec so a replica can be **keyless** (hosts.md §6). A *logical* changeset stream
  (compact wire / heterogeneous consumers) is a separate higher-layer door, not foreclosed.
- **Overflow pages + compression of large values** — kept open, not built (CLAUDE.md §9);
  **designed in [large-values.md](large-values.md)** (the TOAST-equivalent subsystem). A value
  that pushes a record over `RECORD_MAX` currently trips the `0A000` oversized-item narrowing
  ([types.md §11](types.md), [../fileformat/format.md](../fileformat/format.md)); the design
  lifts it by pushing large `text`/`bytea`/`json` values **out-of-line onto an overflow-page
  chain**, optionally **compressed** first (likely **LZ4**). Build order is **overflow first,
  compression second**, behind one `format_version` 3 design. The compressor is **hand-rolled
  per core** (a library cannot satisfy the cross-core byte-identity of §8 — large-values.md §6),
  so the feature needs **no** third-party dependency; any later proposal is gated on CLAUDE.md §14.
- **Cost unit for storage reads** — ✅ the store is now a page-backed B-tree, so the
  cost-accounting seam (CLAUDE.md §13, [cost.md](cost.md)) meters a scan with **two** coexisting
  units: `storage_row_read` (one row read from a store during a scan) **and** `page_read` (one
  B-tree node/page touched), added in **P6.3**. A full table scan walks the whole tree, so it
  charges `page_read` once per node (the tree's structural node count) — an empty table charges
  none. `storage_row_read` was **not** renamed (a row read and a page read are distinct events).
  `page_read` counts a **logical** page access (the structural node count), not a physical disk
  fetch, so a future buffer pool / cache (§1, larger-than-RAM) stays invisible to the
  deterministic cost. Accrual rules: [cost.md](cost.md) §3 "`page_read`".
- **Bounded scan / point lookup** — ✅ the store exposes an order-preserving **bounded range scan**
  (`range_entries(lo, hi)` + a matching `overlap_node_count(lo, hi)` for the cost, mirrored across
  cores). A single-table WHERE on the primary key (`pk = c`, ranges, `BETWEEN`, AND-combinations)
  pushes down to a B-tree **seek/range** instead of a full scan: a bounded in-order traversal prunes
  any subtree whose separator span cannot overlap the key range, so it faults **only** the leaves the
  range spans, and `overlap_node_count` counts exactly the visited nodes from the resident interior
  skeleton **without faulting a leaf** (keeping `page_read` a logical count). The unbounded range
  reproduces the full scan exactly (`overlap_node_count == node_count`), so existing costs are
  unchanged. The same seek/range also bounds a **correlated subquery's inner re-scan** when its inner
  PK is compared to an enclosing column (`inner.pk = o.col`) — the bound's source is the current outer
  row's value, resolved per outer row, so the inner seeks instead of re-scanning the whole table each
  time (`query.correlated_pushdown`). In a **JOIN**, each base table is likewise bounded by the WHERE
  predicates on its own primary key against a constant (`query.join_pushdown`), so a filtered join
  materializes a seek/range per table instead of a full scan. A cross-relation `b.pk = a.x`
  (index-nested-loop) and `IN (list)` are not bounded yet (a follow-on). Accrual rules:
  [cost.md](cost.md) §3 "Bounded scan / point lookup" + "/ JOIN" + "/ correlated".

## 7. Fault injection & crash-recovery testing

The crash-safety claim is the [v33 validated-COW protocol](validated-cow.md): body pages,
manifest overflow, alternate meta, then one durable sync. No write-order assumption is made
about unsynchronized pages. A recovered candidate must bind every new dependency by checksum;
the previous snapshot and its manifest dependencies remain untouched until commit succeeds.

The pager's per-core test seam can fail or tear a selected body write (including manifest
pages), the meta write, or the final sync. A write-through seam alone does **not** model
power loss: at final-sync failure it can expose all unsynced data. Fault-device tests must
also discard or reorder pending writes and persist partial pages. In particular, make the
new meta durable while withholding one body page, and replace a dependency with an older
page whose own CRC remains valid. Both must recover the preceding snapshot.

Shared Ruby-authored manifest fixtures and SQL recovery-and-continue corpus entries pin
cross-core outcomes. Per-core fault-device tests cover the internal write/sync boundaries,
poisoned handles, and a process crash followed by resumed writing and another power failure.
Real-process corpus scenarios cover foreign generation adoption, pinned readers, and
continued commits after a killed writer. The test mechanism is internal; the bytes, valid
recovery outcomes, and inability to continue on a poisoned storage handle are contracts.

| Interrupted point | Recovery requirement |
|---|---|
| Body/manifest write, meta not written | Prior snapshot |
| Torn alternate meta | Prior snapshot |
| Complete new meta, any dependency absent/torn/stale | Prior snapshot |
| Complete new meta and all dependencies | New snapshot permitted, even before acknowledgment |
| Successful final durable sync | New snapshot durable |

After recovery to either valid generation, further writes first stabilize any adopted
unacknowledged/foreign state, then continue under the same reuse rules. Read-only recovery
performs no sync. Allocation growth syncs are separate, amortized operations.
