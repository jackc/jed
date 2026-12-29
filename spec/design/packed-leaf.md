# Packed (block-backed) leaves — decode-in-place resident representation over PAX

> **Status note (v24, [bplus-reshape.md](bplus-reshape.md)):** the B+tree reshape supersedes this
> doc's v23-era framing in three places. (a) **Interior nodes no longer hold records** — the
> "interior nodes are always Decoded (with separator rows)" case below *ceased to exist*: an
> interior node is a record-free `separator keys + children` skeleton, and every record-bearing
> node is a leaf. (b) The **leaf region encoding gained the v24 region header** (a flags byte;
> fixed-width columns a null bitmap + dense untagged slots, variable columns end-offset
> directories with zero-span NULLs — [../fileformat/format.md](../fileformat/format.md) *Leaf
> node*), which is exactly the dense stride §11's vectorized tracks want. (c) The remaining
> Decoded-residency cases and the two-form `rowAtMaybeMasked`/`rowAtMasked` read seam **have
> retired** (reshape B3/B4): in-memory databases page from a `MemoryBlockStore`, a commit demotes
> its clean leaves back to pool-faulted `OnDisk` references, the masked-reconstruction lanes are
> deleted (reconstruction is uniformly lazy; a touched-set miss resolves on demand — the
> demand-fault backstop), and `Decoded` survives only as the writer's transient
> materialize–mutate–repack buffer plus the deliberately-resident temp-table stores
> ([bplus-reshape.md](bplus-reshape.md) status note). (d) Since the 2026-07 point-lookup pass, a
> clean Packed leaf also retains **keys and record weights only as page-backed directory facts**:
> navigation borrows key spans, weights are derived lazily, and owned keys/weights appear only at
> the Packed→Decoded mutation boundary. (e) Since the 2026-07 cold-fault pass, those PAX
> end-offset directories themselves stay as **validated byte ranges in the retained page**: fault
> parsing still scans every entry for ascending/bounds validation, then access reads the needed
> big-endian `u32` directly instead of retaining per-record integer arrays. Body text below is kept as
> the design rationale; where it says "interior nodes are always Decoded" or "B-tree stores
> records in interior nodes too", read it as v23 history.
>
> The reasoning behind giving a **demand-paged, file-backed B+tree leaf** a *packed* resident form:
> stop faulting each clean leaf into a fully-decoded `Vec<Row>` / `[]storedRow` detached from the page,
> and instead keep the leaf as its **raw page block + the PAX directories the fault already parses**,
> reconstructing each row (or, better, each *touched column*) **on demand** at scan/emit time — the
> moment the query pulls it. This is jed's equivalent of PostgreSQL's raw `shared_buffers` page +
> `slot_getsomeattrs` and SQLite's raw page-cache page + `OP_Column`. It is the completion of
> [lazy-record.md](lazy-record.md): lazy-record made *variable-length* values compact block-slices but
> left *fixed-width* values eagerly inflated in the resident node; this doc removes the resident
> `Vec<Row>` entirely, so a resident leaf is `≈ page_size` for **all** data. It is also the missing
> consumer half of **PAX** ([../fileformat/format.md](../fileformat/format.md) *Leaf node*,
> `format_version` 23): PAX made leaf bytes **column-major** and the fault parse them into per-column
> directories — then throws those directories away and materializes full rows. This doc keeps them.
> This is a *design* doc; the touched-set cost contract is [cost.md](cost.md) §3, the lazy-value path it
> builds on is [lazy-record.md](lazy-record.md), the residency model it extends is [pager.md](pager.md),
> the byte format it does **not** change is [../fileformat/format.md](../fileformat/format.md), and the
> snapshot lifetime it composes with is [transactions.md](transactions.md) §5/§8. When a decision here
> changes, update [CLAUDE.md](../../CLAUDE.md) §9, [lazy-record.md](lazy-record.md) §12, and
> [pager.md](pager.md) §3 in the same edit.

**Status: built in all three cores (§11 lists the slices).** Designed against PAX (`format_version`
23, column-major leaves).
An earlier prototype (`origin/feat/packed-leaf`, Rust S1–S2 + Go/TS ports) was written against the
**row-major** leaf layout that predated PAX; it used a per-*record* offset index (`rec_off`) and a
row-major whole-record walk (`decode_record_lazy`). PAX made leaves **column-major** — records are no
longer contiguous — so the per-record index and the row-major walk are **obsolete** and that code is
**superseded** (§13). The reshape remains **cost-, byte-, and result-neutral** (§8) — a
resident-representation / decode-timing change above the block seam, over the *already-bumped* v23
format — so there is **no `format_version` bump**, the conformance corpus is transparent by
construction, and each core lands green independently (the pager P6.4 / lazy-record L1–L3 precedent).
Built **Rust-first, then Go, then TS** (§11). Resident representation is explicitly **not** a §8 byte
contract (lazy-record §5), so each core implements it idiomatically.

**The one-line change:** the fault (`decode_leaf_node` / `decodeLeafNode`) already calls
`parse_pax_leaf` / `parsePaxLeaf` to get the column directories, then runs a full decode loop and
**discards the directories**. Packed = *keep the directories + the block as the resident form, skip the
decode loop, and reconstruct on demand.*

---

## 1. The gap this closes (the fixed-width hole, retold column-major)

[lazy-record.md §1](lazy-record.md) tabulated four lazy-decode levels and closed all four *for
variable-length values*. But its §6 deliberately left **fixed-width scalars eagerly decoded even on the
lazy path** ("deferring them buys nothing"), and — the finding this doc rests on — a faulted leaf still
stores a fully-decoded row vector ([`Node.vals`](../../impl/rust/src/pmap.rs), `[]storedRow`, `Row[]`).
PAX changed the *bytes* (column-major); it did **not** change the *residency*. On master today
`decodeLeafNode` ([format.go](../../impl/go/format.go)) does exactly this:

```
leaf, _ := parsePaxLeaf(pg.payload, n, K)     // parse key dir + column dir + K value dirs
for i in 0..n:                                 // FULL DECODE — every record …
    for c, ty in colTypes:                     //   … every column
        row[c] = readValueLazy(ty, leaf.value(c, i))   // leaf.value(c,i) = O(1) span via colOff
    vals = append(vals, row)                    // materialize a storedRow, detached from the block
return &pnode{keys, vals, weights}              // leaf (the directories) is DISCARDED
```

So the resident cost of a leaf is the **inflated decoded form**, not the page bytes:

- A decoded `Value` is a **32-byte struct in Go** (post the vectorized Stage-0 shrink, `04080cab`;
  it was 104 bytes when the original packed-leaf prototype measured it) and a 24–32-byte tagged enum in
  Rust — still larger than most values' on-disk bytes, and a `storedRow` adds a 24-byte slice header +
  `N × 32 B` on top.
- A **narrow all-fixed-width** leaf is the worst case: a record that is ~16 B on disk becomes ~90 B+
  resident in Go (`storedRow` header + inline 32-byte `Value`s), so an 8 KB page still balloons to
  several× resident (the Stage-0 shrink narrowed the pre-shrink ~16× to roughly ~6×, but did **not**
  close it). lazy-record's block retention drops the page block entirely when nothing defers (all
  fixed-width), so the honest `≈ page_size` bound is *not* reached.
- The buffer pool ([pager.md §3](pager.md)) bounds **page count**, but resident *bytes* run well above
  `resident_leaves × page_size` — the two diverge hardest exactly for fixed-width leaves.

The framing: **lazy-record generalized the `Unfetched` deferral to variable-length values; this doc
removes the resident row vector itself.** The faulted leaf becomes the page block + the PAX directories,
and a row is reconstructed *on demand at emit* by the **same** `readValueLazy` the fault runs today —
moved from fault-time (once, for every column of every row, stored) to emit-time (per pull, per touched
column, transient). Fixed-width then costs its on-disk bytes resident, not a `storedRow` of 32-byte
`Value`s.

---

## 2. What PostgreSQL and SQLite do (the reference behavior)

Both keep the page cache as **raw page images** and decode **transiently, in place**, never storing a
decoded row in the cache — the shape this doc adopts.

- **PostgreSQL** — `shared_buffers` holds raw 8 KB page images; `slot_getsomeattrs(n)` /
  `heap_deform_tuple` deform a tuple **in place in the buffer** into a transient `TupleTableSlot`
  (`tts_values[]` Datum + `tts_isnull[]`), only up to the highest referenced attribute. A `Datum` is a
  `uintptr_t` — fixed-width by-value packed into the word, by-reference a **pointer into the page**
  (`fetchatt`), never a copy. The slot is overwritten row by row.
- **SQLite** — the pager cache holds raw page images; `OP_Column` extracts **one column on demand** out
  of the resident page into a transient `Mem` register (`zData = pC->aRow + aOffset[p2]`), caching the
  parsed column offsets on the cursor (`pC->aOffset`) and stopping at the max referenced column. A text
  `Mem` is often `MEM_Ephem` — a zero-copy pointer into the page.

**Net:** raw page in the cache; decode transient, in place, per touched column; fixed-width in a machine
word; variable-length a pointer into the page; offsets memoized. jed already matches the *raw page in
the cache* half (the block is read into the pool). This doc matches the *decode-in-place* half — and, on
PAX, the *per-column offset memo* half comes **for free from disk** (§6): PAX's value directories *are*
`aOffset`, materialized by the format rather than derived on the cursor.

---

## 3. The model: a Decoded/Packed leaf duality

A leaf `Node` is in one of two forms; **all interior nodes are always Decoded** (separators are small,
row-major on disk — v23 regroups leaves only — and read constantly by navigation):

- **Decoded** — `vals: Vec<Row>` / `[]storedRow`, as today. The form for **in-memory / `from_image` /
  mutated / dirty** leaves. A pure in-memory database (no pager) stays fully Decoded — it has nothing to
  page from and no resident pressure to relieve (lazy-record §4's carve-out, verbatim).
- **Packed** — the leaf's whole page image + **validated, page-backed PAX directory ranges**
  (`key_end` plus the variable column end-offset directories) and thin per-column region
  descriptors. Holds **no per-record key objects, decoded rows, eager weights, or decoded directory
  arrays**. Produced **only** by `decode_leaf_node` on a demand-paged fault.

Navigation uses a form-neutral `key_at(i)` accessor: Decoded returns its owned key and Packed returns a
borrowed span of the page's key blob. Binary search therefore reads the retained bytes directly and
allocates no key wrapper or copy. Per-record **weights** (split math) are likewise derived only when
mutation/rebalance/serialization needs them, without decoding a value:
`weight(i) = key_len(i) + Σ_c value_region_len(c, i)`. A Packed leaf carries neither a weight vector nor
per-record key objects while clean.

---

## 4. The `row_at` accessor seam

All value reads go through a single accessor that hides the form. Two shapes, the second the PAX
dividend:

- `Node::row_at(i) -> Row` (and a borrow helper that materializes-then-lends `&Row` for the
  streaming-visit callbacks) — reconstructs the **whole** record `i`.
- `Node::col_at(i, c) -> Value` / a touched-mask variant `row_at_masked(i, mask)` — reconstructs **only
  the touched columns**. This is the shape row-major could not offer cheaply and PAX makes O(1).

Behavior by form:

- **Decoded** → `vals[i].clone()` (whole row) or `vals[i][c].clone()` (one column) — exactly today's
  `.vals[i].clone()`.
- **Packed** → reconstruct on demand from the retained directories: `readValueLazy(colTypes[c],
  paxLeaf.value(c, i))` for each touched column `c`, where `paxLeaf.value(c, i)` is the **O(1)** byte
  span `colVals[c][colOff[c][i] : colOff[c][i+1]]`. Fixed-width columns decode into the `Value`;
  variable-length columns become `Unfetched::Inline` **block-slices** — *identical* to what the fault
  builds today, just built now, and only for the columns the query asks for.

Emit then proceeds exactly as before: `resolve_columns(row, mask)` resolves the touched columns
([lazy-record.md §4](lazy-record.md)); the executor consumes the owned `Row`. Landing the accessor
first (S1), while the representation is still all-Decoded, is a **no-behavior-change** seam — the
lazy-record L1 / pager P6.4a "seam first" move. It is also *absent from master* today (value reads still
index `.vals[i]` directly — 6 sites in `format.rs`, 16 in `pmap.rs`, and the Go/TS equivalents), so S1
is still the correct, layout-independent first slice.

---

## 5. The Packed representation (per-core idiomatic, not a byte contract)

Like lazy-record's (a)/(b) choice ([lazy-record.md §5](lazy-record.md)), the Packed form is
**invisible** — results and cost are identical either way (§8) — so it is **not** a §8 byte contract and
each core chooses idiomatically. The representation is **validated views/offsets for the PAX
directories**, retained instead of decoded into owned integer arrays and then discarded:

- **Rust** — `packed: Option<PackedLeaf>` on `Node` (leaves only; `None` for Decoded/interior), where
  `PackedLeaf { block: Arc<Vec<u8>>, dirs: PaxDirs }` — `PaxDirs { key_dir, regions, … }` retains
  payload offsets for the key and variable-value directories plus one descriptor per column
  ([format.rs](../../impl/rust/src/format.rs)). A block-slice is
  `(Arc clone, off, len)`; the `Arc` keeps the page alive past pool eviction (the existing
  `Unfetched::Inline` L3 mechanism, generalized from "held when a value defers" to "the leaf's backing
  store").
- **Go** — the retained `*paxLeaf` (`{keyBlob, keyEnd, regions}`); `keyEnd` and variable `ends` are
  `[]byte` views into the page, while `key(i)` and the column accessors return page subslices. There
  is no resident decoded end-offset array.
- **TS** — numeric payload offsets for the key and variable-value directories over the retained
  `Uint8Array.subarray` block view (single-threaded), plus one descriptor per column.

The decisive difference from the pre-PAX prototype: **no fault-time offset pass.** Row-major needed a
`decode_record_lazy` cursor advance to compute per-record start offsets (`rec_off`) at fault time. PAX
delivers the boundary index **on disk** — `parse_pax_leaf` scans the directories in one pass with **no
value decode at all**, validates every entry's ordering and bounds, and retains only their page ranges
or offsets. The fault therefore does no per-value copy, no per-value decode, no boundary computation,
and no decoded end-offset-array allocation. Keys are block spans located by direct big-endian reads
from the shared `key_end` directory; search compares those spans directly.

---

## 6. Per-column offsets — provided by PAX, not memoized (the prototype's S3, obsoleted)

The pre-PAX prototype carried a deferred **S3**: a write-once, on-leaf per-*column* offset memo (SQLite
`aOffset`) so repeated scans of a cached row-major leaf could skip re-walking each record's columns
left-to-right by their length prefixes. **PAX obsoletes this.** The whole rationale was "avoid
re-deriving column boundaries"; PAX's **value directories (`colOff`) *are* those boundaries**, written
in the page, validated once at fault, and giving `value(c, i)` in O(1) by a direct big-endian directory
read — no left-to-right walk ever, first scan or hundredth. There is nothing left to memoize at the
column-span level.

The one residual the prototype's S3 gestured at — skipping a nested `jsonb` / array / composite
**structural** re-walk *inside* a value on repeated access — is a separate, much narrower concern (it is
about re-parsing a single value's interior, not locating columns), and it stays a §11 follow-on,
addable per-core if a workload ever needs it. The drift risk that made row-major's S3 unattractive (a
second, cache-driven decode path) does not arise for column *location* under PAX, because location is
read straight from the on-disk directory that every core already parses identically.

**The strict upgrade PAX unlocks.** Because `colOff` gives direct per-column offsets, `row_at` can
reconstruct **only the touched columns** (§4's `row_at_masked`) at O(1) per column — the true
`OP_Column` / `slot_getsomeattrs` model. Row-major packed-leaf could not do this cheaply: skipping to
column `c` there required walking columns `0…c−1` to find `c`'s offset. So PAX + packed-leaf together
reach the PG/SQLite decode-in-place ideal that neither reaches alone.

---

## 7. Snapshot lifetime, copy-on-write, mutation (composition only)

No new lifetime model — it composes with the three already in place ([lazy-record.md §7](lazy-record.md)):

- **Copy-on-write immutability.** A clean leaf's page is immutable on disk; a Packed leaf's directories
  and block-slices read bytes that never change under them. Reconstruction works on the scan's own
  cloned row, never the shared tree — so repeated scans re-reconstruct (and re-charge) consistently.
- **The buffer-pool pin.** Under Packed the leaf's `Arc<Vec<u8>>` (Go/TS GC view) **is** the pin — a
  reconstructed row's block-slice values outlive pool eviction, identical to how an in-flight
  `Unfetched::Inline` value already survives it.
- **The streaming cursor's snapshot.** A row of block-slice values a streaming `Rows` yields is
  `'static` for the same reason its `Unfetched::Inline` values already are.

**Mutation.** A copy-on-write insert/delete descends to a leaf. On reaching a **Packed** leaf it first
**materializes keys, rows, and weights together to Decoded** (`decoded_parts()`), then the existing
`build` / `node_insert` / `node_remove` / `merge_rebalance` logic runs with the same split/merge rules.
A mutated leaf is always Decoded (and dirty, page `0`), so serialization (`serialize_dirty`, which
only touches dirty nodes, re-emits PAX column-major from the Decoded rows) stays unchanged. Rust may
subsequently edit that Decoded leaf in place for INSERT, DELETE, and a delete's merge only when
`Arc::get_mut` proves unique ownership; Go/TypeScript edit in place for INSERT only, requiring the
leaf's private mutation-generation stamp to match the map's still-active token. All three additionally
require `page == 0`; a Packed/clean or aliased leaf always takes the ordinary rebuild path
([transactions.md §3](transactions.md)). Go/TypeScript delete/rebalance stays copy-on-write. The write side stays metered by `value_compress` per stored row version
([cost.md §3](cost.md)).

---

## 8. Determinism & cost — invariant (why each core lands green)

Identical in spirit to the buffer pool and lazy-record: the reshape changes **when** a value is decoded
and **where** the leaf's bytes live, never **what** a query observes or **what** it costs.

- **No format change.** On-disk bytes, key encoding, goldens, the cross-core round-trip — untouched.
  PAX already owns v23; packed-leaf is a residency change *over* v23, so **no `format_version` bump.**
- **Cost is invariant.** Cost is the **static touched set** — `page_read` per node, `value_decompress`
  per compressed slab — computed at plan time ([cost.md §3](cost.md)). jed meters **no per-column-decode
  unit**, so moving a decode from fault-time to emit-time (and touched-column-only) moves no charge.
  Every `# cost:` corpus value holds; the per-core cost suites are unchanged.
- **Results are invariant.** A reconstructed value equals the eagerly-decoded value byte-for-byte (same
  `readValueLazy` over the same `value(c,i)` span, §4). Row order is still defined only by `ORDER BY`
  (CLAUDE.md §8).
- **Errors move only in timing.** A malformed inline body surfaces `XX001` **when touched**, exactly as
  lazy-record already moved it to touch-time; an *untouched* corrupt body is not read (the established
  lazy-decode consequence). A malformed *directory* still surfaces `data_corrupted` at fault, exactly as
  master's `parsePaxLeaf` already does (it is parsed eagerly either way).
- **The poison guard holds.** An `Unfetched` that escapes resolution panics/throws — never read as NULL.

Because cost, bytes, and results are invariant, the slices are **corpus-transparent** and each core
lands independently — no new capability flag.

---

## 9. Memory — the honest buffer-pool bound, now for all data

The dividend lazy-record §9 could not reach for fixed-width. Under Packed a resident leaf is **≈ its
page block** (one `page_size` buffer + thin per-column descriptors; the end-offset directory bytes are
already inside that buffer and are not copied into per-record `u32` arrays), the literal PG/SQLite
model. Resident memory becomes
`≈ pinned_pages × page_size` for **fixed-width and variable-length alike**, so the `cache_bytes` budget
finally *means what it says*, and the narrow-fixed-width blow-up is gone. This is a real step toward the
larger-than-RAM end state (CLAUDE.md §9): a faulted leaf holds compact page bytes + column offsets, not
expanded row vectors.

---

## 10. What does NOT change

- **The §8 byte contract** — on-disk format, key encoding, goldens, the round-trip. No `format_version`
  bump (PAX already owns v23).
- **The cost contract** — the static touched set and every `# cost:` value.
- **B-tree navigation / split / merge** — keys are raw bytes through `key_at(i)`; values going Packed
  does not touch them, and per-record weights are derivable from the directories (§3).
- **Interior nodes** — always Decoded, row-major on disk (small separators, read constantly).
- **Pure in-memory databases** — stay Decoded via `from_image` (§3), like the buffer pool and
  lazy-record.
- **The large-value / lazy-record path** — `Unfetched::Inline` block-slices are exactly what `row_at`
  reconstructs; this generalizes the resident store, it does not replace the value path.
- **PAX validation and corruption timing** — `parse_pax_leaf` / `parsePaxLeaf` still scans and validates
  every directory entry at fault. Only the retained representation changes from decoded end-offset
  arrays to page-backed ranges/offsets.
- **Snapshot / watermark / mutation contracts** — composition only (§7).

---

## 11. Slicing (Rust-first; each mergeable, cost/byte/corpus-neutral)

Ordered index fetches can use the same touched-column readers as a
contiguous window, one verified leaf slot at a time ([gin.md §6](gin.md)).
Packed array counts and offsets can also supply exact leaf size facts
after deletion. Recompute the surviving element count and extrema from
the retained slots, accounting for NULL and empty arrays separately.
Use the ordinary measurement for an unsupported region or edit.
The underflow decision, rebalance order and emitted bytes must match
measuring all the surviving rows.

- **S0 — spec (this doc).** + the lazy-record.md §12 / CLAUDE.md §9 / pager.md §3 / TODO.md updates.
  *No code.*
- **S1 — the `row_at` / `col_at` accessor seam (no observable change).** ✅ **landed (Rust).** Introduce
  `Node::row_at(i)` and the touched-column `col_at(i, c)` / `row_at_masked(i, mask)` (+ the `with_row`
  borrow helper and `decoded_rows` for mutation materialization) and route the `.vals[i]` read sites in
  `pmap.rs` through them (the `format.rs` serialize sites keep direct `vals` reads — `serialize_dirty`
  only touches dirty/Decoded nodes; `serialize_node` materializes a Packed root leaf via the seam).
  Representation stays all-Decoded, so `row_at = vals[i].clone()` — byte-identical. *Mergeable, no
  behavior change.*
- **S2 — Packed leaf (the memory win).** ✅ **landed in all three cores.** `decode_leaf_node` retains
  `(block, PaxDirs, col_types, n)` and stores **no** per-record key, row, or weight vector; `key_at`
  borrows the page key span, weights derive from the directories, and `row_at` / `col_at`
  reconstruct via `read_value_lazy(col_types[c], dirs.value(c, i))`; mutation descent materializes
  Packed→Decoded through `decoded_parts` (§7). The touched-column accessors
  are built and unit-tested here even though the executor does not yet *drive* masked reconstruction —
  that is the deferred S3 below. Unit tests: a faulted-leaf reconstruction shares one page block across
  all its deferred inline values (resident `≈ page_size`, §9), and `col_at`/`row_at_masked` reconstruct
  only the touched columns byte-identically to the whole row. Representation-invariant tests also
  pin that a faulted leaf has empty resident key/weight vectors and that key/weight access matches
  the encoder facts.
- **Cold-fault P1 — zero-copy PAX directories.** ✅ **landed in all three cores 2026-07.** Fault
  parsing still scans every key and variable-value end offset and rejects descending/out-of-bounds
  directories immediately, but retains a byte range (Go) or payload offset (Rust/TypeScript) instead
  of an owned `N`-entry integer array. Direct big-endian reads preserve O(1) key/value location while
  removing `1 + V` per-leaf allocations for `V` variable-width columns. White-box tests pin both the
  page-backed representation and fault-time `XX001` behavior for malformed directories.
- **S3 — touched-column-only reconstruction wired through the executor (the PAX dividend).** *Landed
  in all three cores 2026-07 (Track A1, a per-core internal optimization like the vectorized executor —
  results/cost/byte-neutral, no `format_version` bump). Go first (`materializeRel`/`scanRange`/`storeScan`
  masked feeds), then Rust (`row_at_maybe_masked` + a `recon` seam through `collect_range` /
  `walk_range_visit` / `RangeCursor`; the whole-row scans stay for mutation/FK/index-maintenance) and TS
  (`rowAtMaybeMasked` + a `recon` seam through `rangeEntriesCounted` / `scanRange` / the pull iterators),
  each verified by a per-core paged-vs-resident `masked_scan` battery.* The scan feed threads the
  query's touched-column mask (`relMasks`, a `[]bool` already computed at plan time and used by
  `resolveColumns`) through the pmap traversals (`scanRange`/`scanRangeRev`/`rangeCursor`/
  `rangeEntriesCounted`) and the SELECT eager feed (`materializeRel` → `ScanWithUnitsMasked`), so a Packed
  leaf calls `row_at_masked` and skips decoding untouched columns.
  **The "marginal" assessment was disproven by a wide-table scan bench.** On a file-backed, all-fixed-
  width table, a scan touching one column pays a **width-linear** reconstruction tax (~32 B + a decode per
  *untouched* column); at 64 columns the touched-column path runs **~2.3–3.0× faster** (`count(*)` most,
  since it decodes nothing) with **B/op unchanged** — the decode-CPU dividend is large for wide tables,
  negligible for narrow ones. (The *allocation* dividend — B/op, the still-full-width `storedRow` — is
  captured by the columnar gather of Track A2, landed below.) **The silent-wrong-result risk is contained, not traded
  away:** untouched columns are left `Null` (no poison sentinel), which is safe because the mask is a
  **complete superset** of every column any consumer reads — the same invariant `resolveColumns` already
  relies on for deferred variable-length values, now load-bearing for fixed-width too and guarded by the
  paged-vs-resident battery (`impl/go/masked_scan_test.go`, a wide fixed-width table × a spread of query
  shapes). Mutation / FK / index-maintenance reads keep the **whole-row** `ScanWithUnits`/`GetWithUnits`
  (they recompute keys from the old row), so masking is scoped to read-only SELECT feeds. Cost-neutral (no
  per-column cost unit, §8). *This also subsumes the pre-PAX prototype's deferred S3 offset memo, which PAX
  obsoletes (§6).*
- **S4 — port S1+S2 to Go**, then **S5 — port S1+S2 to TS.** Mirror the Rust reshape idiomatically (Go
  retains `*paxLeaf`; TS retains the parsed directories over a `Uint8Array.subarray`); each lands green
  independently. The `col_at`/`row_at_masked` accessors are ported too (S3-ready), just not driven.
- **Track A2 — columnar gather (the allocation dividend).** *Landed in all three cores 2026-07 (per-core
  internal, like A1 — results/cost/byte-neutral, no `format_version` bump). Go first; then the **vectorized
  aggregate executor** itself was ported to Rust (`exec_vectorized_agg` / `agg_columnar`) and TS
  (`execVectorizedAgg` / `aggColumnar`) so the AGGREGATE gather rides it there too — the executor is a
  single-base-table SUM/COUNT/MIN/MAX/AVG (whole-table or grouped as in [memory.md](memory.md) §5.4) that folds
  over rows in memory or over columns on the file-backed path, reusing each core's
  scalar `Acc`/fold/finalize so the fold is byte-identical (the scalar grouped path already folds through
  the same accumulator). Conformance (in-memory) exercises the row path byte-identically; the file-backed
  columnar path is proven by the paged-vs-resident batteries.* A1 removed the
  untouched-column **decode** but still allocated a **full-width `storedRow`** per record (untouched
  columns left `Null`), so the B/op stayed width-linear — a 64-column `count(*)` allocated ~100 MB of
  all-`Null` rows. A2 gathers **only** the touched columns into dense per-column lanes straight off the
  leaves (the new `pMap.columnarScan` → `colAt` per admitted entry, an O(1) PAX span on a Packed leaf;
  interior-node separator entries gathered alongside the leaves, as a B-tree stores records there too),
  **never** building a full-width row. Wired for the **filter-free vectorized aggregate** path only
  (`batch.go aggColumnar` → `foldAggColumnar` / `groupByIntKeyColumnar`, mirroring the row-fed
  `foldAggBatch` / `groupByIntKey` but reading `lane[i]` instead of `survivors[i][idx]`): a wide-table
  single-column aggregate drops from O(rows × columns) to O(rows) allocation (bench: 64-column `count(*)`
  ~100 MB → a few KB and ~19× faster; `sum(col)` ~12× less allocation, ~5× faster; both now **flat**
  across table width). **Cost-neutral by construction** — `ColumnarScanMasked` charges the identical
  `page_read` (same node visits) / `value_decompress` / `storage_row_read` block as the row feed, and
  the fold charges the identical `aggregate_accumulate` — proven by the `masked_scan_test.go` paged-vs-
  resident battery (single-leaf **and** a multi-level tree, whole-table + grouped kernels, rows AND cost).
  **Gated to file-backed stores** (`store.paging != nil`; an in-memory store's row path already shares
  its rows zero-copy, so a lane gather would only add allocation) and **declines to the row path** on any
  spillable touched column (so no value-resolution step is needed and the lanes carry no unfetched
  values). A `WHERE` filter is handled by **Track A3** below (a selection vector over the lanes), not a
  decline.

- **Track A2 — projection feed (the allocation dividend for bare-column projections).** *Landed in all
  three cores 2026-07 (per-core internal, like A1 — results/cost/byte-neutral, no `format_version` bump).
  Go first (`projectColumnar` → the `emitColumnar` drive), then Rust (`Emitter::Columnar` + `project_columnar`,
  driven eagerly and lazily) and TS (a `"columnar"` `EmitMode` + `projectColumnar`, same two drives). Unlike
  the aggregate gather, this needs no vectorized executor — it is a standalone emit mode.* The sibling of
  the aggregate gather: a **bare-column projection** over a single-table
  full/PK-bounded scan with no ORDER BY / LIMIT / OFFSET / blocking operator (`SELECT c0, c3 FROM
  t [WHERE …]`) previously materialized a **full-width `storedRow`** per record just to project a few
  columns — the same width-linear B/op the aggregate feed removed (`project_c0` bench: 64-column `SELECT
  c0 FROM t` allocated ~136 MB). `batch.go projectColumnar` (gated + shaped exactly like `aggColumnar`)
  gathers **only** the touched columns into dense lanes via the same `ColumnarScanMasked`, then returns a
  new **`emitColumnar`** emitter that builds each output row directly from the lanes on emission — never a
  full-width row. Bench: `project_c0` **~136 MB → ~10 MB (≈13× less) and ~7× faster** at 64 columns, B/op
  now **flat across width** (a bare column ref is a zero-cost slot read, so the lane read is cost-identical
  to the row-fed projection eval). **Cost-neutral by construction** — the same `page_read` / `storage_row_read`
  block, then `row_produced` per emitted row charged by the `emitColumnar` drive exactly like the
  `emitProject` drive over a bare-column projection (lazy: an early exit skips the `row_produced` of rows
  it never pulls). Same **file-backed / non-spillable** gate; **declines** (falls through to the identical-cost
  materialize path) for an in-memory store, a spillable column, or any non-column projection — verified by
  the `masked_scan_test.go` battery (projection cases added to the multi-level tree for the
  interior-separator gather). A `WHERE` filter is handled by **Track A3** below.

- **Track A3 — filter vectorization (a selection vector over the lanes).** *Go core landed 2026-07
  (per-core internal, like A1/A2 — results/cost/byte-neutral, no `format_version` bump). Landed in all three
  cores 2026-07: the **projection** path first (`filterColumnar` + a `sel` selection vector threaded through
  the columnar emit drive in each core), then the **aggregate** path once the vectorized aggregate executor
  was ported to Rust + TS (each core's `filter_columnar`/`filterColumnar` feeds the same selection vector to
  its columnar aggregate fold).*
  A2 gathered only **filter-free** aggregates and projections; a `WHERE` predicate forced the full-width
  row path. A3 lifts that: `batch.go filterColumnar` evaluates `plan.filter` over the gathered lanes into a
  **selection vector** (`[]int32` of survivor indices), and the fold (`foldAggColumnar` /
  `groupByIntKeyColumnar`) / emit (`emitColumnar`, which gains an optional `sel` field) visits **only** the
  selected lane positions — so a **filtered** aggregate or projection also gathers columnar, never a
  full-width row. The crux is cost- and result-identity, and it holds **by construction**: `filterColumnar`
  reuses the scalar `rExpr.eval` **verbatim** over a *single reusable scratch row* (the masked columns
  filled from the lanes at that row index, untouched columns left `Null`), so the predicate's
  `operator_eval` charges, its 3VL survivor test (keep iff `TRUE`), and its **result** are byte-identical to
  the scalar `WHERE` loop — because the row path *also* feeds the filter a **masked** row (untouched columns
  `Null` via `resolveColumns` / `rowAtMasked`) and the filter references only masked columns
  (`collectTouched` includes `plan.filter`), so a scratch row filled from the lanes is the same input. The
  one reusable scratch row is the allocation win: no full-width `storedRow` per scanned row, only the
  `int32` survivor indices. Same **file-backed / non-spillable** gate (a filter over a spillable
  text/decimal column keeps the row path — the lanes carry no unfetched values). Bench (64-column table,
  filter over 1 column, ~50% selectivity): `sum(c0) WHERE c0 > 500` **~128 MB → ~9 MB (≈14× less) and ~5.9×
  faster**; `SELECT c0 WHERE c0 > 500` **~132 MB → ~10 MB (≈13.5× less) and ~6× faster**; B/op **flat across
  width**. Verified by the `masked_scan_test.go` battery — the filtered aggregates + projections (single-leaf
  and multi-level tree, partial/empty/full selectivity, AND/OR predicates, filtered GROUP BY) now take the
  columnar path and must agree with the resident row path on rows **and** cost, so a mis-indexed selection
  vector diverges loudly.

- **Track A4 — variable-width lanes + encoded-span predicates.** *Landed in all three cores 2026-10
  (per-core internal, like A1–A3 — results/cost/plan/byte-neutral, no `format_version` bump; the only
  corpus change is the query-memory thresholds of the statements whose lane moved, memory.md §5.4).*
  A2/A3 **declined** whenever a touched column was spillable (text, bytea, decimal, json/jsonb,
  arrays, ranges, composites), so any scan touching one fell back to the row path: a full owned row per
  stored row, a heap `String` per text value, an array value plus a `String` per element — measured at
  ~400–800 ns/row in Rust (~4× that in TS), ~10× PostgreSQL, which evaluates `WHERE s = 'x'` as a
  `memcmp` against its shared-buffer tuple. `count(tags)` cost the same as `tags @> '{all}'`, and
  `s IS NULL` already paid most of it for a value it never reads: the cost was materialization, not the
  operators. A4 lifts the decline and teaches the lanes to read variable-width values **in place**:
  1. **Admission.** `agg_columnar` / `project_columnar` (and the bounded-whole-aggregate test that
     routes a file-backed whole-table aggregate to the vectorized executor instead of the bounded-spill
     lane) accept spillable touched columns. Each admitted record's touched spillable columns add the
     record's large-value units read straight off its stored tag — one `page_read` per overflow-chain
     page, `ceil(raw/C)` `value_decompress` slabs per compressed value — exactly the numbers
     `record_scan_units` reads off the unfetched references on the row path. A consumer needing the
     **value** still performs ordinary inline decode, chain read or decompression. A direct
     [metadata read](large-values.md#20-reads-from-stored-metadata) can use nullness or the
     uncompressed byte count directly in a projection, predicate, or aggregate. Never use an
     encoded span's full width as the payload length.
  2. **Encoded-span predicates.** At lane entry the `WHERE` compiles once into a *span filter* that
     mirrors `eval_filter`'s structure exactly: each `AND` node stays a node (guard + its `and` charge on
     entry, left-then-right short-circuit), so charge order and the stop point are unchanged. A leaf of
     one of the shapes below becomes a **span atom**; every other leaf stays a generic predicate,
     evaluated by the ordinary evaluator over a reusable scratch row after the columns it reads (its
     `collect_touched` set — the analysis that built the lane's mask) are resolved, each at most once
     per record. An atom reads its column's page span — the null bitmap / zero-length
     span for NULL, otherwise the inline-plain (`0x00`) body — and evaluates on the encoded bytes:
     - `col IS [NOT] NULL` over any non-composite column (a composite's `IS NULL` is the all-fields
       rule, composite.md §5, so it stays generic): reads only nullness, never the value (an
       out-of-line value is non-NULL by construction).
     - A [stored length](large-values.md#20-reads-from-stored-metadata) compared with an
       integer constant or bound integer parameter can use a direct integer comparison.
       Bind the threshold once per execution, including on prepared statement reuse.
       Support equality, inequality and all four order comparisons in either direction.
       Keep the full signed threshold and compute bits in a wide enough integer.
       NULL never passes the comparison, including inequality. Exclude custom comparisons,
       character counts and conversions that change the argument. Unsupported constants
       and failing conversions stay in ordinary evaluation so errors still depend on
       whether the expression is reached.
     - `col = k` / `col <> k` (either operand order) over a type of layout class `varbytes` that
       uses its class's equality (layout-classes.md §3: `text`, `bytea`, or a host type — a host
       body is stored as a `bytea`'s and its equality is byte identity, host-types.md §1/§8; not
       `bpchar`, whose equality is custom, nor `json`/`jsonpath`, which have none), `k` a
       constant: equality is byte identity under every collation (collation.md §7), so the atom
       compares the body's bytes (after its length, where one is stored) with `k`'s bytes (a host constant's body).
     - Compare inline text with a constant under `C` ordering (`<`, `<=`, `>`, `>=`,
       either operand order). Compare the validated UTF-8 bytes lexicographically. A comparison
       requiring collation keys stays with the ordinary evaluator.
     - Recognize `col [NOT] LIKE pattern` when the bound text pattern, after any folded
       `ESCAPE` rewrite, consists of literal characters followed by one or more unescaped
       percent signs. Remove backslash quoting from the literal prefix once. An empty prefix
       matches every non-NULL string. Leave other patterns, dangling escapes and `ILIKE` to
       the matcher so errors still depend on the characters reached (grammar.md §22).
     - `col @> k` / `col <@ k` / `col && k` (either operand order) over an array whose element
       type is one of the above or of an integer class's integer types (`text[]` / `bytea[]` /
       `i16[]` / `i32[]` / `i64[]`; the temporal types of an integer class are layout-classes.md
       §3's array-containment widening row, a pin change of its own) column, `k` a constant array: the array body (array.md §4) is walked
       and its non-NULL element bodies compared bytewise with `k`'s encoded element bodies — equal
       bodies ⇔ `strict_elem_eq` for these element types; a NULL element matches nothing, any
       dimensionality.
     The constant operand `k` must be a literal shape — a text / bytea / host / integer / NULL literal, a
     folded array constant, a bind parameter, or a flat `ARRAY[...]` of those.
     A built-in integer cast of an integer parameter may also supply an
     array element. If pre-evaluation would fail, leave it to normal
     evaluation on the first row that reaches it. Include the cast and
     any constructor growth in the per-row charge. Any other operand keeps
     the leaf generic. It is evaluated **once** at compile time with a private meter; its value is
     encoded and its charge is replayed per evaluated row, so a per-row atom charges exactly what the
     evaluator charges for the same subtree: the node's operator charge, the constant's replayed
     charge, and for equality and ordering the data-dependent `varlen_compare × (max(min(W_col, W_k), 1) − 1)`
     (`W` = code points of text, bytes of bytea or of a host body; nothing extra for a NULL operand) — the code points
     counted from the UTF-8 bytes. LIKE charges only the operator and its operands.
     A constant whose value does not fit the column (a NULL `k`, an
     integer outside the element type) keeps the leaf generic.
     **Length predicates.** For a direct length comparison the required span is the record
     header, including the complete pointer or compressed span framing when present.
     A decoder can read the length and logical scan units together. For COUNT(*) and
     plain COUNT of that column, a scan can fold up to eight comparisons on one column
     joined by AND directly, without a scratch row. The cap bounds expression work
     between scan checkpoints. Longer conjunctions can still use individual span atoms.
     Keep the filter's left-to-right short circuit, including its charge
     for each reached comparison, function, constant and AND node. Charge every
     admitted record for the original scan, including NULL and rejected records,
     and each survivor for its aggregate work. Keep other consumers' column charges.
     Use the same global 256-row [checkpoints](cost.md#61-the-columnar-lanes-under-a-ceiling),
     cost ceilings and cancellation checks as other reductions. Retain native path
     reporting and the original scan, filter and aggregate attribution. Fall back
     before consuming the unsupported input. Never apply a predicate twice.

     **Fallback.** An atom uses the ordinary evaluator whenever its required span is unavailable
     or malformed. This includes a Decoded (writer-dirty) leaf or a malformed record header.
     Atoms that need the body also fall back for out-of-line or compressed values and for
     malformed bodies (length overruns, trailing bytes, invalid UTF-8, a malformed array header).
     For those atoms a malformed inline body still surfaces `XX001` through the decoder,
     and results, charges, and errors are those of the evaluator by construction.
     For a single non-NULL constant element, containment by the stored
     array and overlap can probe the packed integer offsets directly.
     Match the encoded value at the column's width, with no reconstructed
     array body. Stop at the first match but charge traversal for the full
     cardinalities as usual. A NULL column has no traversal charge.
     **Array cardinality.** For a direct `cardinality(column)` operand
     of COUNT, integer SUM, MIN or MAX, a whole-table reduction can read
     the validated integer-array region's count bytes (255 means NULL,
     zero means empty). For an inline body use the flattened dimension
     product, including NULL elements, only when the full encoding
     is valid for that element layout. Otherwise use normal decoding.
     Do not bypass a value constraint or a corruption check. Share the
     length across consumers, charge one operator evaluation per occurrence
     including NULL inputs, and keep the ordinary aggregate charges and
     global 256-row checkpoints. The same rules apply with either ceiling
     and with native profiles. Report the path actually taken.
     **Integer batches.** A scan can decode a bounded window of fixed integer
     slots once per input and reuse the values for comparisons, group folds,
     or aggregate operands. Keep NULL distinct from every representable value.
     Compare in the logical signed domain or an equivalent biased interval.
     Propagate separate TRUE and FALSE sets through AND, OR and NOT. UNKNOWN
     belongs to neither set. At the top of a WHERE conjunction only TRUE
     continues. In a value context UNKNOWN also reaches the right side of AND.
     For OR only TRUE short-circuits. Charge each operator for exactly the
     active rows reaching it, even if a pure comparison covers a full vector.
     Keep the [scan checkpoints](cost.md), selected
     row order, and independent operand nullness. Use the slot reader for
     unsupported layouts, key-backed values and pending writes.

     Selection, projection, whole-table reductions and grouping may share
     the same signed integer windows through 64 bits. A dense four-byte
     reduction can add the unsigned words and apply their shared bias once
     when the bounded window guarantees that every partial sum fits.
     For a comparison against a constant on an unpatched offset window,
     translate the predicate once into the unsigned offset domain. Handle
     literals beyond either end without narrowing or wrapping the literal.
     A reduction may combine the selected count and offset total with the
     shared base once, subject to the same range proof. Preserve the
     distinction between no matches and a total of zero.
     Keep validity separate for full-width comparisons. A NULL test can
     use the column bitmap alone.
     Carry the selection into each consumer in source order. A numeric
     representation with a narrower exact range must decline the window
     before committing results or charges if a value is unrepresentable.
     All bit patterns are valid, so resolve any ambiguous marker against
     the NULL bitmap. For a patched base-plus-offset region, decode the
     ordinary offsets and replace only the exception positions in this
     window with their full-width values before probing groups or folding
     operands. A short direct lookup table can map an exact interval of
     integer keys to group ordinals. A consecutive prefix in first-seen
     order also permits lookup by subtraction. Check full key equality
     or prove the mapping for the entire interval. A gap or NULL must
     never alias a prior key. Misses still use ordinary first-seen
     admission and must respect the [group budget](cost.md).
     Typed readers of intermediate results can use the same bounded
     lookup when a projection or filter breaks the consecutive run.
  3. **Aggregates.** `COUNT(col)` folds the column's nullness only — no value is decoded; every other
     eligible aggregate operand resolves its value. Go can also feed byte comparisons, LIKE prefixes and NULL
     atoms into the [shared batch selection](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
     for packed integer aggregates.

     For a plain floating-point region, a reader can bind the validated
     binary32 or binary64 slots and validity map for a leaf window and feed
     selected positions directly into typed projections and aggregate
     state. Keep the borrow within the leaf and the working window bounded.
     Use the ordinary reader for other encodings. Every IEEE bit pattern
     can be data, including negative zero and NaN. Widen a binary32 input
     only after reading it at its stored width.

     Share decoding and a running total with its non-NULL count across
     compatible grouped or whole-table reductions of the same operand,
     width, selection and input order. A repeated pure expression can be
     evaluated once within a stage when the operation tree, operand order,
     widths, casts and literal bits agree. Preserve per-step
     [rounding and special-value flags](float.md), the first equal
     representative for extrema and independent output finalization. Keep
     logical charges and memory reservations for each aggregate. Use the
     same bounded checkpoints with both cost limits enabled and report the
     physical path actually taken under native instrumentation.
  4. **Projection lane — survivors only.** During the tree walk the projection lane evaluates the
     filter and gathers the projected columns of surviving records only. Go can reuse the
     [shared bitmap](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
     for a bare-column projection. Walk the selected positions in scan order and gather each
     distinct output column once per survivor. A column used only for output needs no decoding
     on rejected rows. Its storage charges still apply to every admitted row. Check the stored
     tags of touched variable columns outside the predicate and leave the leaf to the record
     callback when inline storage cannot be established. Without a `WHERE` every record is
     gathered. The reservation (memory.md §6.5) is the `key_bytes` of gathered survivor values.
  The one observable timing consequence is the established lazy-decode one (§8): a malformed body in a
  column a query reads only for nullness (`IS NULL`, `COUNT(col)`), or one a span atom never reaches,
  is not decoded and does not raise — corruption below the page checksum is an engine bug, never user
  data. Verified by each core's `varwidth_lanes` battery — a variable-width table (NULLs, empty
  values, embedded `0x00` bytes, multibyte text, `NULL` array elements, compressed and out-of-line
  values, a writer's dirty leaves) where every query runs on the lane and on the row path
  (with the ceiling attempt disabled by the test harness) and must agree on
  rows **and** cost — plus the `varwidth_span` NoREC relation pairing each atom shape with a spelling
  the span compiler does not recognize (conformance.md §8).
  Go also uses the bitmap to skip rows on forward and reverse
  [streaming scans](streaming.md) with LIMIT or OFFSET.
  Deferred follow-ons (none foreclosed): span atoms on joins and other row-path scans,
  text ordering and LIKE prefixes in Rust and TypeScript,
  the GIN-relevant `jsonb` operators and fixed-width comparisons outside the packed integer folds.

- **Track A5 — the lanes widened (2026-11).** *Rows, cost, and bytes are unchanged. Items 2, 3, 5 and
  7 change which lane a statement takes, and so what it reserves under a query-memory budget; that
  choice is contract (memory.md §5.4, §6.6.1; spill.md §4.1) and every core makes it, as are items
  8–10. Items 1, 4 and 6 are per-core internals.*
  1. **Inline values decode straight from the page.** A reader that uses a value at once
     (`PackedLeaf::value_resolved`: an aggregate operand, a projected column, a predicate's own
     column) runs `read_inline_body` on the stored span rather than building a deferred handle and
     resolving it — the handle cost three `Arc` bumps each way per value. An out-of-line or compressed
     value keeps the deferred route. The plain lane filter resolves only the columns its predicate
     reads (its `collect_touched` set, as the span filter's generic leaf already did); a touched
     column only the aggregate or projection reads is read for survivors alone.
  2. **The decimal folds take the aggregate lane**: `SUM(i64)`, `SUM(decimal)`, and `AVG` over an
     integer or decimal. Their `decimal_work` depends on the running sum (cost.md §3), but it is
     charged inside the shared `Acc::fold`, and each accumulator meets its group's survivors in scan
     order on either path, so every fold charges the same amount; the fold raises no data error (the
     cap is checked at finalize, decimal.md §2).
  3. **A grouped aggregate on a spill-capable host takes the lane and hands over.** The lane's group
     table cannot spill, which is why a file-backed grouped aggregate went to the bounded-spill lane.
     Now the lane tracks the table's size on the state map's schedule (memory.md §6.6:
     `ENTRY + key + packed state` per group — a fixed part, plus each decimal sum's digit groups and
     each MIN/MAX value's bytes as they change), and past `work_mem` it **hands the table over**: every
     group, in creation order, moves into the structures `blocking_aggregate` keeps (a key spool for
     emission order, a state map of packed accumulators), and the *same scan* carries on with
     `blocking_aggregate`'s per-row step — load the state, fold, store it back — with no relation or
     `WHERE` spool. The result is then a spool, emitted like the bounded-spill lane's. Nothing is
     evaluated twice (a restart would re-run the filter, visible through sequences, entropy, and the
     scalar allowance). Each group folds the same values in the same order through the same `Acc::fold`
     either side of the hand-over, so rows, emission order, and every charge are unchanged.
  4. **The bounded-spill lane's scan reads less.** `scan_blocking_relation` reads only the touched
     columns, each resolved straight from its leaf (it used to reconstruct every column, then NULL the
     untouched ones); a scan's large-value units (`scan_units` / `overlap_scan_units`) are read off
     the stored tags by the lanes' walk rather than off reconstructed rows; and that walk
     (`fold_walk`) issues the same read-ahead hints as the row walk, so a page client fetches a
     lane's leaves in batches (page-service.md §5.3).
  5. **An ordered grouped aggregate takes the lane.** A single-key grouped fold whose groups are
     then sorted (`GROUP BY k ORDER BY …`) used to go to the bounded-spill lane for the `ORDER BY`
     alone. Now the lane's groups — handed over or not — enter a spool and take the bounded-spill
     lane's own `ORDER BY` stage (`blocking_order`: decorate, charge the sort keys, sort), so the row
     order, ties, and every charge are that stage's.
  6. **The streaming sort reads only what it sorts.** The single-table `ORDER BY` scan
     (`exec_streaming_sort`) walks the bound with the lanes' walk, reading each touched column
     straight from its leaf into one reused row whose untouched slots stay NULL — the form sort state
     already held (memory.md §6.1). It used to reconstruct every column of every row, copy the row,
     and NULL the untouched slots. The top-k heap takes the row only when it retains it
     (`TopKKeeper::offer`); a row it rejects stays with the scan and is overwritten by the next one.
     Charges are unchanged: the sort-key charge is per survivor, and the heap reserves only what it
     retains (memory.md §6.4), so this item applies under a query-memory budget too.
     Go can apply the [shared selection bitmap](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
     before reading the masked row. The same scan feeds the heap, the external sorter
     and the collated buffer. A full heap can also exclude strictly worse first keys
     on the packed page. Collation decoration and spill decisions keep their usual order.
  7. **A bounded decimal fits the file-backed top-k heap.** On a file-backed database the heap is
     used only when `k` rows fit `work_mem`, which needed every touched column to be fixed-width; a
     `numeric(p,s)` column now counts too, at its largest logical size (`4 × ⌈p/4⌉` bytes more per
     row; `4 × ⌈(p − s)/4⌉` for a negative scale, whose values keep `|s|` trailing zeros — spill.md). Otherwise the statement sorted every survivor externally to return `k` rows.

  8. **Expression operands fold on the lane.** `sum(a * b)`, `count(a + 1)`, `min(abs(a))`: an operand
     on the safe-to-discard allowlist (cost.md §6.1) is evaluated per survivor over the scratch row
     (file-backed) or the materialized row (in memory). Such a run is always an attempt, so the row
     path's error order is kept.
  9. **An ordered grouping takes the unbounded lane too** (in memory, `work_mem = 0`), sorting its
     group rows as the eager aggregate lane does.
  10. **A failed statement accrues what the row path accrues** (cost.md §6.2): a lane that stops on a
     filter error settles its scan charges for the whole bound and gives back its fold charges.

  **Fixed-width decimals (format v51; v61 widens it to `p ≤ 38`).** A `numeric(p,s)` column with
  `p ≤ 18` (since v61, `p ≤ 38`) is now a fixed-width slot ([decimal.md](decimal.md) §6a), so every lane above reads it as it reads an
  integer column — no value directory, tag, or group fold — and item 1's direct decode applies only
  to wider and unconstrained decimal columns. Lane choices, charges, and the logical sizes of items
  3 and 7 are unchanged: they are defined on the value, not on its stored form.

  **The compact leaf (format v52).** A packed leaf's regions may now be stored in a form a lane
  cannot read in place ([leaf-structural.md](leaf-structural.md), format.md *Leaf node*): an elided
  key column (its slots come from the keys), a base-plus-offsets fixed-width region, a packed
  integer-array region, and keys split into a shared prefix and suffixes. A core can decode
  individual slots in place or rebuild a dense region at page fault or on first use.
  For an elided integer, a typed window may read the shared part of the
  member once and combine it with each row's remaining bytes. Apply the
  sign bias to the complete member, including when the split falls inside it. A rebuilt
  leaf is larger than its page by the bytes the page saved. A dictionary region is read
  in place through one indirection. Lane choices, charges and logical sizes are unchanged: they are
  defined on the value, not on its stored form.

  **TS: numbers in place of values (2026-11, per-core internal).** The TS core's lanes read a
  fixed-width `numeric(p,s)` or integer slot as a JS number straight from the page
  (`PackedLeaf.numSlot`). This includes elided integer members of a primary key. The validated
  key offset locates exactly the same sign-biased bytes as a plain integer slot. Read the member
  from the shared prefix, the row suffix or both, without materializing a key or retaining a
  separate column. A TS integer fold can bind an unpatched frame-of-reference column
  once per borrowed range. Read NULLs from the same bitmap and offsets with the same
  numeric decoder. Use the ordinary reader for other encodings. Decoded rows and magnitudes of 2⁵³ or more still use the exact value path
  (NaN from the slot reader). Use the number where a value would only be taken apart again:
  a `SUM`/`AVG` over such a column folds the unscaled integer into a running sum held as a safe
  integer at the column's scale (back to a `Decimal` the first time a fold would leave the safe
  integers, change the scale, or anything else reads it); a single integer `GROUP BY` key is looked
  up by number; and `col OP k` over a fixed-width decimal column and a constant `k` (a literal, a
  parameter, or casts of one, at a scale no larger than the column's) is a span atom comparing the
  slot's integer with `k` scaled to the column — the fixed-width comparison atom deferred above, for
  decimals. Each charges what the value path charges: the running sum's `decimal_work` is computed
  from the two digit counts, and the lane charges what its folds owe at least every 256 records and
  before the scan ends (the same total; charge order is invisible unmetered, and under a ceiling the
  lane is an attempt that checks its earned cost at the same points, cost.md §6.1). Rust and Go
  keep their own forms. Go feeds [signed coefficients](go-typed-execution.md#fixed-width-decimal-inputs)
  to SUM and AVG from all four slot widths.

  In the TS streaming top-k sort, a full heap can reject a row using just its first sort
  key. With no filter, a fixed-width decimal first and only native integer columns otherwise
  touched, compare the slot and heap root as safe integers at the column's scale. A strictly
  worse slot cannot enter the heap. Charge its storage read and decimal key payload (one
  `DECIMAL_GROUP` per four coefficient digits, zero for zero) at the usual guard points.
  The integer keys cost nothing. Ties, NULLs, unavailable slots and values outside the safe
  range take the ordinary comparison path. Only retained rows occupy heap memory as before.

  **Budgets.** The lane choice decides which buffers a statement reserves, so under a query-memory
  budget it decides where `54P05` trips; memory.md §5.4 and §6.6.1 specify the choice and the
  bounded group table's charges, and `mise run conformance:query_memory` holds the three cores to the
  same peak on completed queries ([memory.md §9](memory.md)). Under a cost ceiling or lifetime budget the aggregate lane runs
  with bounded checkpoints, as does the columnar projection lane. Cost exhaustion is terminal
  on both lanes ([cost.md §6.1](cost.md)).
  Verified by the `varwidth_lanes` battery
  (lane against row path on rows **and** cost: the decimal folds over sums that grow past 2⁶⁴ and
  2¹²⁸; grouped folds at `work_mem` settings that place the hand-over after the first row, after a few
  groups, part-way through a many-group scan, and never, each with the hand-over itself asserted; and
  equal outcomes at several query-memory budgets) and by the forced-spill corpus run, which hands
  over in every grouped query the lane takes; ordered groups are checked the same way with the row
  sequence compared, and every top-N window against the same slice of the full sort, on a file and in
  memory. Measured on 1M rows, file-backed: `sum(numeric)` 739 →
  44 ns/row, a 10,000-group `sum(numeric)` 770 → 72, `max(numeric)` 70 → 33; after a hand-over the
  fold costs slightly less than the bounded-spill lane at the same `work_mem`.

The columnar read-path work is now **complete across all three cores** (2026-07): A1 (touched-column scan
wiring), the A2 projection feed + aggregate gather, and A3 filter vectorization for both projections and
aggregates — including the **vectorized aggregate executor** (single-base-table SUM/COUNT/MIN/MAX/AVG,
whole-table or grouped as in [memory.md](memory.md) §5.4) that the aggregate gather rides — have all landed in Rust, Go,
and TS. Deferred follow-ons (none foreclosed): **Nested-value structural memo** (skip re-parsing a single `jsonb`/array/composite value's
*interior* on repeated access — the narrow residual of §6, not the column-location memo PAX already
provides); **in-memory databases adopting
deferral** only if a Memory pager backing lands ([pager.md §6](pager.md)).

---

## 12. Determinism & cross-core notes (summary)

- **Results + cost are the only contract**, and both are invariant (§8); the Packed representation, the
  reconstruct-at-emit timing, and the touched-column reconstruction are internal machinery — **not** a
  byte contract — each core implements them idiomatically (the pager / spill / lazy-record precedent).
- **No format change, no new cost unit** — decode timing, byte location, and which columns are
  reconstructed are invisible to the on-disk bytes and the static touched-set cost.
- **No nondeterminism leaks** — reconstruction keys on column position + the static mask (both
  deterministic) and reads the on-disk directory (identical across cores), never on iteration order or
  timing; a touched value decodes to the byte-identical result the eager path produced.
- **Memory safety holds** — block-slice traversal is owned-cursor / sliced-buffer in every core (no
  `unsafe`, no cgo; CLAUDE.md §2/§13); the shared block is an `Arc`/GC view, the directories are parsed
  once and immutable under copy-on-write — so concurrent readers race on nothing.

---

## 13. Relationship to the pre-PAX prototype (`origin/feat/packed-leaf`)

The prototype landed the *thesis* (raw-page-resident faulted leaf, reconstruct at emit, no inflated row
vector) but built its *mechanism* against the **row-major** layout that PAX replaced. What carries over
and what is superseded:

| Prototype element | Under PAX (this doc) |
|---|---|
| Goal: no resident `Vec<Row>`, leaf ≈ page_size, reconstruct at emit | **Kept** — still unmet on master (§1) |
| Decoded/Packed duality; interior always Decoded; in-memory stays Decoded | **Kept** (§3); the in-memory part was later retired ([bplus-reshape.md](bplus-reshape.md) B3) |
| `row_at` accessor seam (S1) | **Kept + extended** with touched-column `col_at` (§4) |
| Snapshot / COW / mutation-materializes-to-Decoded / `Arc` pin (§7) | **Kept** (§7) |
| Cost/byte/result invariance, no format bump (§8) | **Kept** (§8) |
| `rec_off: Vec<u32>` per-*record* offset index | **Obsolete** — records aren't contiguous under PAX; the index is per-*column* (`colOff`), and it comes from disk |
| Fault-time offset-computation pass (`decode_record_lazy` cursor advance) | **Obsolete** — `parse_pax_leaf` already produces the directories with no value decode (§5) |
| Row-major whole-record walk to reconstruct row `i` | **Obsolete** — replaced by per-column O(1) gather via `dirs.value(c, i)` (§4) |
| Deferred S3 on-leaf column-offset memo (SQLite `aOffset`) | **Obsolete** — PAX's value directories *are* `aOffset`, on disk (§6) |
| §1 row-major worked examples / 104-byte `Value` figures | **Retold** column-major over the 32-byte `Value` (§1) |

Consequently the prototype's per-core code (`format.{rs,go,ts}`, `pmap.{rs,go,ts}`) is **re-derived
against `parse_pax_leaf`, not rebased** — a forward-rebase would conflict heavily and the reconstruction
logic is rewritten, not replayed. A fresh branch off the PAX master (`feat/packed-leaf-pax`) carries
this redesign; `origin/feat/packed-leaf` is retained only for reference.

### Full row reconstruction

The validated shape gives the exact slot count of a complete row. A reader
can allocate that many slots once and decode in column order, stopping on
the first error. Use the same lazy value decoding and touched-column rules
as the individual slot reader.

### Point reads from secondary-index scans

When a non-covering index supplies a table key, a read-only gather can
reconstruct just the touched slots of a packed row. Preserve the column
ordinals and the ordinary point and touched-value charges. Mutation
gathers retain every column of the old row.

For a prefixed fixed-width key with a short suffix, the unsigned big-endian
difference between the probe suffix and the first suffix gives a candidate
slot for consecutive keys. Accept only an in-range slot with an exact
byte match after verifying the prefix and length. Otherwise use the
ordinary ordered search for the hit or insertion position. Gaps, composite
keys and deletes need no density invariant or extra metadata.

### Packed text selections for integer reductions

A text column that can spill may still contain plain inline strings throughout a
packed window. Select directly over those UTF-8 spans and feed one bounded
selection to the integer reductions, including `COUNT(*)` with `SUM(bigint)`.
Use the layout and comparison rules above. A parameter is constant only for
its current binding. Preserve empty strings, NULLs and the distinction between
WHERE short-circuiting and three-valued logic inside a predicate.

For two bounds on one column, reuse validation and the span. The
[comparison charge](cost.md#varlen_compare--a-text--bytea-comparisons-length-scaled-byte-scan)
uses the shorter character count for each reached non-NULL comparison.
One count capped at the longer bound suffices. Repeated dictionary entries
can share the comparison result and width while each occurrence still pays
for the operations it reaches. A prefix LIKE pays its usual expression charge.

Keep selection and reduction state private to a bounded batch until its
inputs and arithmetic are supported. If an input needs chain resolution,
decompression or ordinary error handling, leave that work to the normal
reader before committing the batch. Preserve exact decimal accumulation,
including the charges for intermediate totals. Attribute comparison work to
the filter and reduction work to the aggregate. Cost ceilings and plan capture
use the same fast path, with the usual deterministic batch checks. No file
format, planning or cost schedule change is needed.
