// In-memory storage seam (CLAUDE.md §9). A table's rows are held in a PMap — a persistent
// (copy-on-write) ordered map keyed by the primary-key encoding (spec/design/encoding.md), so
// iteration is in key order (the order-preserving encoding makes that the correct logical order
// with no comparator) and the whole store is an O(1) clone that snapshots independently of its
// source. That cheap, structurally-shared clone is what carries the §3 staging-buffer /
// transaction model (spec/design/transactions.md §2): a TableStore clone is the committed
// version a reader holds while a writer mutates its own copy.
//
// Since Phase 6 (P6.1) the PMap is the page-backed B-tree, so the store carries the page payload
// cap (= page_size − 16) and the column types to weigh each record (recordSize) for the
// size-driven split (spec/fileformat/format.md).

import type { Unfetched, Value } from "./value.ts";
import { type Cap, NO_TAG } from "./cap.ts";
import { hostGroupColumn, type ColType, type IndexDef } from "./catalog.ts";
import { ginRunSeparator } from "./gin_runs.ts";
import type { Meter } from "./cost.ts";
import { engineError } from "./errors.ts";
import { StagedKeys } from "./staged_keys.ts";
import {
  buildGistFromLeafKeys,
  type DiskGist,
  editGistSteps,
  gistEmpty,
  type GistOpclass,
  type ReadGist,
  sameGistOps,
} from "./gist.ts";
import {
  compareKeyAt,
  decodedLeafCopy,
  decodedRows,
  keyAt,
  nodeLen,
  search,
  isPointBound,
  LeafProbe,
  PMap,
  pmapFromSkeleton,
  storedIndex,
  storedLeaf,
  TreeStepIterator,
  unboundedBound,
} from "./pmap.ts";
import type {
  DeleteRun,
  IndexEditRun,
  IndexKeyEdit,
  KeyBound,
  LeafShape,
  LeafSource,
  PNode,
  Span,
} from "./pmap.ts";
import type { LeafScan, SharedPaging } from "./paging.ts";
import { COOPERATE, shouldCooperate, runSync, type StepIterator, type Steps } from "./execution.ts";
import {
  resolveUnfetched,
  resolveUnfetchedSteps,
  resolveUnfetchedSelfSteps,
  deferredInStoredForm,
  anySpillable,
  anySpillableMasked,
  CompressMemo,
  fixedValueWidth,
  leafShape,
  packedLeafSavings,
  recordCompressUnits,
  recordFootprint,
  recordScanUnits,
  spanScanUnits,
  stringPayload,
} from "./format.ts";
import { classInteger } from "./layout.ts";
import { isBool, isDecimal, isFloat, isText } from "./types.ts";

// The reusable span scratch for laneScanUnits (single-threaded).
const LANE_SPAN: Span = { buf: new Uint8Array(0), start: 0, end: 0 };

// Row is a stored row: one value per column, in column order.
// Only a column lane's reusable scratch row owns slots that the evaluator
// can replace on first use. Stored and buffered rows always stay untouched.
export type Row = Value[] & { resolveInPlace?: true };

// Entry is one stored (encoded key, row) pair.
export type Entry = { key: Uint8Array; row: Row };

// PagedSource is the buffer-pool leaf source for one store (spec/design/pager.md §4): faults a clean
// leaf page through this database's shared pool, decoding it with this table's column types. A store
// with no paging (in-memory) builds none (null) and never faults.
class PagedSource implements LeafSource {
  private readonly scan?: LeafScan;
  private paging: SharedPaging;
  private colTypes: ColType[];

  constructor(paging: SharedPaging, colTypes: ColType[], scan = false) {
    if (scan && !paging.batches) this.scan = paging.newScan();
    this.paging = paging;
    this.colTypes = colTypes;
  }

  loadLeaf(page: number, tag?: Uint8Array): PNode {
    return this.paging.faultLeaf(page, this.colTypes, tag ?? NO_TAG, this.scan);
  }

  loadLeafSteps(page: number, tag?: Uint8Array): Steps<PNode> {
    return this.paging.faultLeafSteps(page, this.colTypes, tag ?? NO_TAG, this.scan);
  }

  prefetches(): boolean {
    return this.paging.batches || this.scan?.window !== undefined;
  }

  prefetch(pages: { page: number; tag?: Uint8Array }[]): void {
    if (this.scan?.window) {
      this.scan.window.pages = pages;
      return;
    }
    this.paging.prefetchLeaves(
      pages.map((p) => ({ page: p.page, tag: p.tag ?? NO_TAG })),
      this.colTypes,
    );
  }
}

// TableStore holds one table's rows, keyed by encoded primary key.
export class TableStore {
  private rows: PMap;
  // The flat map holds build input only until the first statement ends.
  // Thereafter snapshots share immutable GiST roots, including private paths.
  private gist: ReadGist | null = null;

  get diskGist(): DiskGist | null {
    return this.gist !== null && "paging" in this.gist ? this.gist : null;
  }

  // nextRowid is the next synthetic rowid for a table with no primary key. Monotonic —
  // never reused, so a DELETE-then-INSERT cannot collide with a freed key. Unused for
  // tables with a primary key. Reconstructed on load (spec/fileformat).
  private nextRowid: bigint;
  // cap is the page capacities (spec/fileformat/format.md *Page model*; encrypted.md §1): C (the split
  // threshold) and the pointer tag width. colTypes are the column types, for computing record weights
  // (recordSize).
  private cap: Cap;
  private colTypes: ColType[];
  // shape is the leaf shape (the stored column-class counts, the tree's fixed key length, and the
  // sizer of content-dependent savings — format.md "Leaf node" / "Fan-out"), derived once from
  // colTypes: the B+tree's size arithmetic needs it on every size-driven split/merge decision
  // without seeing the types themselves.
  private shape: LeafShape;
  // paging is the shared pager + leaf buffer pool for a file-backed database (spec/design/pager.md):
  // the read/mutation path faults OnDisk leaves through it. null for an in-memory database and for a
  // table created in-session (fully resident until the file is reopened); attached by the demand-paged
  // file load. Shared (reference) — a snapshot clone shares the one pool per database.
  private paging: SharedPaging | null;
  // staged is the stored bytes (recordFootprint) of the record versions written since this store was
  // last published that it still holds — the transaction's pending writes (spec/design/memory.md §7).
  // Net: replacing or removing a version written since publication returns that version's bytes. It
  // travels with the store, so discarding a working snapshot discards it too; a commit clears it
  // before publishing.
  private staged = 0;
  // A copy-on-write directory records the bytes that replacing or
  // deleting a staged key can return (memory.md §7.1).
  private stagedKeys = new StagedKeys();
  // net is whether writes record their key in stagedKeys — set by the executor before each write from
  // the session's budget (memory.md §7.1). A version written without it is counted but not recorded,
  // so a later rewrite of it is counted again.
  private net = false;
  // memo is the writer's compression memo (CompressMemo): created on the first write that plans a
  // spillable column, never copied by clone, and dropped by the commit encoder.
  private memo: CompressMemo | null = null;
  // writeShapeMemo is shape with memo set (writeShape), kept while the memo is the same one.
  private writeShapeMemo: LeafShape | null = null;

  constructor(
    cap: Cap,
    colTypes: ColType[],
    rows: PMap = new PMap(),
    nextRowid = 0n,
    paging: SharedPaging | null = null,
    keyLen = 0,
  ) {
    this.cap = cap;
    this.colTypes = colTypes;
    // keyLen is the one length of every key of the tree (a table whose primary key is fixed-length,
    // format.ts tableKeyLen), or 0 when keys vary (an index tree).
    this.shape = leafShape(colTypes, keyLen);
    this.rows = rows;
    this.nextRowid = nextRowid;
    this.paging = paging;
  }

  // Every index is a zero-column tree. Only GIN posting lists have a
  // shorter routing key, so install that rule from the catalog kind.
  static index(cap: Cap, kind: IndexDef["kind"]): TableStore {
    const store = new TableStore(cap, []);
    if (kind === "gin") store.shape.separator = ginRunSeparator;
    return store;
  }

  // clone returns an independent O(1) snapshot of the store. PMap.clone shares the root while
  // invalidating its private mutation generation, so a later INSERT path-copies before it can reuse
  // a dirty suffix (transactions.md §3). The shared paging context is shared, not copied.
  clone(): TableStore {
    const store = new TableStore(
      this.cap,
      this.colTypes,
      this.rows.clone(),
      this.nextRowid,
      this.paging,
      this.shape.keyLen,
    );
    store.shape.separator = this.shape.separator;
    store.gist = this.gist;
    store.staged = this.staged;
    store.stagedKeys = this.stagedKeys.clone();
    store.net = this.net;
    return store;
  }

  // replaceColTypes replaces the table's resolved column types with an equivalent re-resolution —
  // after ALTER TYPE … ADD VALUE gave an enum column a new label table (spec/design/enum.md §3). The
  // leaf layout is unchanged (an enum column is variable-width whatever its labels), so the tree and
  // every resident leaf stay as they are; only values decoded from now on see the new labels.
  replaceColTypes(colTypes: ColType[], keyLen: number): void {
    this.colTypes = colTypes;
    this.shape = leafShape(colTypes, keyLen);
    this.writeShapeMemo = null;
  }

  // truncated returns an empty store with this store's shape and paging — the commit-time emptying of
  // an ON COMMIT DELETE ROWS temp table (spec/design/temp-tables.md §5.1). The synthetic rowid counter
  // carries over (it is monotonic, never reused); nothing is staged, since nothing is written.
  truncated(): TableStore {
    const store = this.forRebuild(this.cap, this.paging);
    store.net = this.net;
    return store;
  }

  // Rekeying and conversion keep the leaf copy-up rule even when
  // changing the page capacity and rebuilding the whole tree.
  forRebuild(cap: Cap, paging: SharedPaging | null): TableStore {
    const store = new TableStore(
      cap,
      this.colTypes,
      new PMap(),
      this.nextRowid,
      paging,
      this.shape.keyLen,
    );
    store.shape.separator = this.shape.separator;
    return store;
  }

  // emptied returns an empty store with this store's shape and paging whose synthetic rowid counter
  // restarts at 0 — a materialized view's table half emptied for a refresh (materialized-views.md
  // §3.1), PostgreSQL's new heap.
  emptied(): TableStore {
    const store = this.truncated();
    store.nextRowid = 0n;
    return store;
  }

  // leafKeyLen is the one length of every key of this store's tree, or 0 when keys vary (format.md
  // "Leaf node", fixed_key).
  leafKeyLen(): number {
    return this.shape.keyLen;
  }

  // stagedBytes is the net stored bytes of the versions written since this store was last published
  // (memory.md §7).
  stagedBytes(): number {
    return this.staged;
  }

  // setNetStaging records (or stops recording) staged keys for the writes that follow (memory.md §7.1).
  setNetStaging(net: boolean): void {
    this.net = net;
  }

  // hasStaging reports whether the store changed since publication (it holds staging state to clear).
  hasStaging(): boolean {
    return this.staged !== 0 || !this.stagedKeys.isEmpty();
  }

  // clearStaged forgets the staged bytes — the store is being published by a commit (memory.md §7).
  clearStaged(): void {
    this.staged = 0;
    this.stagedKeys = new StagedKeys();
  }

  // forgetStagedKeys forgets which staged version each key holds, keeping the balance (memory.md
  // §7.2): a savepoint frame now shares those versions, so a later rewrite or delete cannot release
  // them.
  forgetStagedKeys(): void {
    if (!this.stagedKeys.isEmpty()) this.stagedKeys = new StagedKeys();
  }

  // stage records key's new version as staged with stored bytes, returning the bytes of the staged
  // version it displaces, if any (memory.md §7.1): the pending bytes are net.
  private stage(key: Uint8Array, stored: number): void {
    if (!this.net) {
      // Not recorded: the version is counted, but a later write cannot return it.
      this.staged += stored;
      return;
    }
    this.staged += stored - this.stagedKeys.change(key, stored);
  }

  // unstage returns the bytes of key's staged version, if it has one (memory.md §7.1).
  private unstage(key: Uint8Array): void {
    if (this.stagedKeys.isEmpty()) return;
    this.staged -= this.stagedKeys.change(key);
  }

  freezeMutationGeneration(): void {
    this.rows.freezeMutationGeneration();
  }

  // compressMemo returns the store's compression memo, creating it on first use (writer only). A
  // store without a spillable column needs none.
  private compressMemo(): CompressMemo | null {
    if (this.memo === null && anySpillable(this.colTypes)) this.memo = new CompressMemo();
    return this.memo;
  }

  // writeShape is the store's leaf shape carrying its compression memo, for the tree's write paths.
  private writeShape(): LeafShape {
    if (this.shape.sizer === null) return this.shape;
    const memo = this.compressMemo();
    if (memo === null) return this.shape;
    let ws = this.writeShapeMemo;
    if (ws === null || ws.memo !== memo) {
      ws = { ...this.shape, memo };
      this.writeShapeMemo = ws;
    }
    return ws;
  }

  // writerCompressMemo is the memo the commit encoder plans this store's dirty leaves with, or null.
  writerCompressMemo(): CompressMemo | null {
    return this.memo;
  }

  // dropCompressMemo forgets the writer's compression outcomes: the commit has encoded the store, its
  // rows' last plan.
  dropCompressMemo(): void {
    this.memo = null;
  }

  // attachPaging attaches this database's shared paging context (the demand-paged file load,
  // format.ts): the store's OnDisk leaves now fault through the pool. One pool per database.
  attachPaging(paging: SharedPaging): void {
    this.paging = paging;
  }

  // leafSrc builds this store's leaf source, or null for an in-memory store that never faults.
  private leafSrc(scan = false): LeafSource | null {
    return this.paging === null ? null : new PagedSource(this.paging, this.colTypes, scan);
  }

  // pageCap is the page capacities this store's entries are sized for.
  pageCap(): Cap {
    return this.cap;
  }

  // weight is this row's on-disk record size — the weight the page-backed B-tree splits on. Accounts
  // for out-of-line spill at cap (an externalized value weighs its pointer, not its full body —
  // large-values.md §12), so split points match the serialized pages.
  // It also returns the record's stored bytes, the pending-write measure (memory.md §7).
  private weight(key: Uint8Array, row: Row): [number, number] {
    return recordFootprint(this.colTypes, key, row, this.cap, this.compressMemo());
  }

  // A first fill builds in canonical order. A staging pass may request
  // its image mid-statement, but only the statement boundary can switch
  // between bulk and path edits. A delete-then-insert stays on the same tree.
  *gistTreeSteps(ops: GistOpclass[], finish = false): Steps<ReadGist> {
    let tree = this.gist;
    if (tree === null) {
      const keys = (yield* this.entriesInKeyOrderSteps()).map((e) => e.key);
      tree = buildGistFromLeafKeys(ops, keys, this.cap);
      if (finish && !gistEmpty(tree)) {
        this.rows = new PMap();
        this.gist = tree;
      }
    } else {
      if (!sameGistOps(tree.ops, ops)) throw engineError("data_corrupted", "GiST opclass mismatch");
      if (finish && gistEmpty(tree)) {
        this.gist = null;
      }
    }
    return tree;
  }

  installDiskGist(tree: DiskGist): void {
    this.gist = tree;
    this.rows = new PMap();
  }

  // An established GiST tree edits one path. A first fill collects flat
  // entries for the bulk build, like an ordinary index.
  *insertIndexEntrySteps(key: Uint8Array, meter: Meter): Steps<boolean> {
    if (this.gist === null) return yield* this.insertSteps(key, []);
    const tree = yield* editGistSteps(this.gist, key, false, this.cap, meter);
    if (tree === null) return false;
    const [, stored] = this.weight(key, []);
    this.stage(key, stored);
    this.gist = tree;
    return true;
  }

  *removeIndexEntrySteps(key: Uint8Array, meter: Meter): Steps<boolean> {
    if (this.gist === null) return yield* this.removeSteps(key);
    const tree = yield* editGistSteps(this.gist, key, true, this.cap, meter);
    if (tree === null) return false;
    this.unstage(key);
    this.gist = tree;
    return true;
  }

  // insert adds a row under its encoded key. Returns false if the key already exists
  // (primary-key uniqueness); the caller decides how to surface that. May fault the target leaf
  // through the buffer pool (an I/O error then throws).
  insert(key: Uint8Array, row: Row): boolean {
    return runSync(this.insertSteps(key, row));
  }

  *insertSteps(key: Uint8Array, row: Row): Steps<boolean> {
    const src = this.leafSrc();
    if ((yield* this.rows.getSteps(key, src)) !== undefined) return false;
    const [weight, stored] = this.weight(key, row);
    yield* this.rows.putSteps(key, row, weight, this.cap, this.writeShape(), src);
    this.stage(key, stored);
    return true;
  }

  // allocRowid returns the next monotonic rowid (for a table with no primary key) and
  // advances the counter. Never returns a previously-issued value.
  allocRowid(): bigint {
    const r = this.nextRowid;
    this.nextRowid++;
    return r;
  }

  // bumpRowidTo ensures the rowid counter is at least n (used on load to set it past
  // every rowid already present, so future inserts don't collide).
  bumpRowidTo(n: bigint): void {
    if (n > this.nextRowid) this.nextRowid = n;
  }

  nextSyntheticRowid(): bigint {
    return this.nextRowid;
  }

  // replace overwrites the row stored at an existing key (UPDATE). The key is
  // unchanged, so key order and the rowid counter are untouched. May fault the target leaf.
  replace(key: Uint8Array, row: Row): void {
    runSync(this.replaceSteps(key, row));
  }

  replaceSteps(key: Uint8Array, row: Row): Steps<void> {
    return this.putSteps(key, row);
  }

  // An overwrite or an insertion whose caller has already proved uniqueness.
  *putSteps(key: Uint8Array, row: Row): Steps<void> {
    const [weight, stored] = this.weight(key, row);
    yield* this.rows.putSteps(key, row, weight, this.cap, this.writeShape(), this.leafSrc());
    this.stage(key, stored);
  }

  // remove deletes the row at key (DELETE). Returns whether a row was present. May fault leaves the
  // delete descends into / rebalances against.
  remove(key: Uint8Array): boolean {
    return runSync(this.removeSteps(key));
  }

  *removeSteps(key: Uint8Array): Steps<boolean> {
    const removed = yield* this.rows.deleteSteps(key, this.cap, this.writeShape(), this.leafSrc());
    if (removed) this.unstage(key);
    return removed;
  }

  *removeKeysSteps(keys: readonly { key: Uint8Array }[], meter: Meter): Steps<void> {
    if (!keys.length) return;
    if (keys.length === 1) {
      if (shouldCooperate()) yield COOPERATE;
      yield* this.removeSteps(keys[0]!.key);
      return;
    }
    const shape = this.writeShape(),
      src = this.leafSrc();
    const run: DeleteRun = { keys, start: 0, count: 1 };
    while (run.start < keys.length) {
      if (run.start) meter.guard();
      if (shouldCooperate(run.count)) yield COOPERATE;
      run.count = 1;
      const removed = yield* this.rows.deleteSteps(keys[run.start]!.key, this.cap, shape, src, run);
      if (removed && !this.stagedKeys.isEmpty()) {
        for (let j = run.start; j < run.start + run.count; j++) this.unstage(keys[j]!.key);
      }
      run.start += run.count;
    }
  }

  // Key-only index edits (gin.md §5.2). Each descent processes a group
  // in one current leaf and rebalances before the next seek. Sorted edits
  // never revisit a staged replacement in this batch.
  *editIndexKeysSteps(edits: readonly IndexKeyEdit[], meter?: Meter): Steps<void> {
    const shape = this.writeShape();
    const src = this.leafSrc();
    const unstage = !this.stagedKeys.isEmpty();
    const run: IndexEditRun = { edits, start: 0, count: 0, deleted: 0, slots: [] };
    while (run.start < edits.length) {
      if (shouldCooperate(run.count || 1)) yield COOPERATE;
      meter?.guard();
      const first = edits[run.start]!;
      if (!(yield* this.rows.deleteSteps(first.key, this.cap, shape, src, run))) {
        // The replacement would leave the old leaf's key range or might
        // overflow the leaf. Use ordinary removal and insertion.
        if (!(yield* this.removeSteps(first.key)))
          throw engineError("data_corrupted", "index record disappeared during maintenance");
        if (first.replacement !== null) yield* this.putSteps(first.replacement, []);
        run.start++;
        continue;
      }
      const end = run.start + run.count;
      for (; run.start < end; run.start++) {
        const { key, replacement } = edits[run.start]!;
        if (unstage) this.unstage(key);
        // A key-only record has neither value bytes nor overflow chains.
        if (replacement !== null) this.stage(replacement, replacement.length);
      }
    }
  }

  // putUnstagedSteps puts row at key without staging it: an edit of the catalog tree, which a commit
  // makes while it plans and which is no transaction's pending write (catalog_tree.ts).
  *putUnstagedSteps(key: Uint8Array, row: Row): Steps<void> {
    const [weight] = this.weight(key, row);
    yield* this.rows.putSteps(key, row, weight, this.cap, this.writeShape(), this.leafSrc());
  }

  // deleteUnstagedSteps deletes key without touching the staged bytes (putUnstagedSteps).
  *deleteUnstagedSteps(key: Uint8Array): Steps<void> {
    yield* this.rows.deleteSteps(key, this.cap, this.writeShape(), this.leafSrc());
  }

  // replaceTreeRoot replaces the tree's root with a node holding the same entries (the catalog
  // tree's migration copies a path of interiors). The row count is unchanged.
  replaceTreeRoot(root: PNode): void {
    this.rows.replaceRoot(root);
  }

  // get looks up a row by its exact encoded key. May fault the holding leaf through the buffer pool.
  get(key: Uint8Array): Row | undefined {
    return this.rows.get(key, this.leafSrc());
  }

  // Dense keys often preserve the distance between slots even when secondary
  // index order jumps between leaves. A complete key check rejects aliases,
  // gaps and wraparound. Keep at most 1/16 of the pool's capacity alive.
  integerIndexHints(width: number) {
    if (width < 2 || !this.paging) return undefined;
    const maxBytes = this.paging.capacity() / 16 / 128;
    if (maxBytes < this.cap.c) return undefined;
    const leaves = new Array<PNode | undefined>(128);
    const bases = new Int32Array(128);
    let misses = 0;
    const word = (key: Uint8Array) => (key[width - 2]! << 8) | key[width - 1]!;
    return {
      lookup(key: Uint8Array) {
        if (misses >= 64 || key.length !== width) return undefined;
        const low = word(key);
        const slot = (low >> 5) & 127;
        const leaf = leaves[slot];
        if (!leaf) return undefined;
        const index = low - bases[slot]!;
        if (index >= 0 && index < nodeLen(leaf) && compareKeyAt(leaf, index, key) === 0) {
          misses = 0;
          return { leaf, index };
        }
        return undefined;
      },
      remember(key: Uint8Array, leaf: PNode, index: number) {
        if (misses >= 64 || key.length !== width) return;
        misses++;
        if (!leaf.packed || leaf.packed.held > maxBytes) return;
        const low = word(key);
        const slot = (low >> 5) & 127;
        leaves[slot] = leaf;
        bases[slot] = low - index;
      },
    };
  }

  // A single leaf hint per index walk. Only an exact hit can avoid
  // another descent in this snapshot. Logical point costs stay unchanged.
  indexSlots(order?: "asc" | "desc", missing = "an index entry references a stored row") {
    const src = this.leafSrc();
    const rows = this.rows;
    let prev: PNode | null = null;
    let misses = 0;
    return function* (key: Uint8Array): Steps<{ leaf: PNode; index: number }> {
      // On scattered keys, skip redundant searches after two misses
      // and probe again in the next 32-entry window. On a monotonic
      // posting walk a key past the far edge cannot be on this leaf.
      if (
        prev &&
        (order === "asc"
          ? compareKeyAt(prev, nodeLen(prev) - 1, key) >= 0
          : order === "desc"
            ? compareKeyAt(prev, 0, key) <= 0
            : misses < 2)
      ) {
        const hit = search(prev, key);
        if (hit.found) {
          misses = 0;
          return { leaf: prev, index: hit.index };
        }
      }
      misses = (misses + 1) % 32;
      const { leaf, index } = yield* rows.pointSlotSteps(key, src);
      if (!leaf) throw engineError("data_corrupted", missing);
      prev = leaf;
      return { leaf, index };
    };
  }

  getSteps(key: Uint8Array, mask?: boolean[]): Steps<Row | undefined> {
    return this.rows.getSteps(key, this.leafSrc(), mask);
  }

  // A read-only gather can reconstruct and meter just the touched columns.
  pointSlotSteps(key: Uint8Array) {
    return this.rows.pointSlotSteps(key, this.leafSrc());
  }

  leafProbe() {
    return new LeafProbe(this.rows, this.leafSrc());
  }

  // iterInKeyOrder returns the rows in primary-key (encoded byte) order. Eager: leaves fault through
  // the pool during the walk and are dropped (GC) as their rows are collected, so the resident leaf
  // set stays bounded by the pool, not the table (spec/design/pager.md §4).
  iterInKeyOrder(): Row[] {
    return this.rows.inorder(this.leafSrc()).vals;
  }

  *iterInKeyOrderSteps(): Steps<Row[]> {
    return (yield* this.rows.rangeEntriesCountedSteps(unboundedBound(), this.leafSrc())).vals;
  }

  // nodeCount is the number of B-tree nodes (pages) in this store — the page_read count a full
  // scan charges (spec/design/cost.md §3 "page_read"). 0 for an empty table.
  nodeCount(): number {
    return this.rows.nodeCount();
  }

  statisticsScanUnits(
    key: Uint8Array,
    row: Row,
    column: number,
  ): { pages: number; decompress: number } {
    const mask = this.colTypes.map((_, i) => i === column);
    return recordScanUnits(this.colTypes, key, row, this.cap, mask);
  }

  height(): number {
    return this.rows.height();
  }

  // entriesInKeyOrder returns all (key, row) pairs in encoded-key order. Used by the
  // on-disk serializer, which stores each row's key verbatim (the key is not always
  // reconstructable from the row — e.g. a no-PK table's synthetic rowid).
  entriesInKeyOrder(): Entry[] {
    const { keys, vals } = this.rows.inorder(this.leafSrc());
    return keys.map((k, i) => ({ key: k, row: vals[i] }));
  }

  entriesInKeyOrderSteps(): Steps<Entry[]> {
    return this.rangeEntriesSteps(unboundedBound());
  }

  // rangeRows returns the rows whose primary key lies within the bound, in key order — a bounded
  // B-tree scan that faults only the leaves the bound spans (spec/design/cost.md §3 "bounded scan").
  rangeRows(b: KeyBound): Row[] {
    return this.rows.rangeEntries(b, this.leafSrc()).vals;
  }

  *rangeRowsSteps(b: KeyBound): Steps<Row[]> {
    return (yield* this.rows.rangeEntriesCountedSteps(b, this.leafSrc())).vals;
  }

  // rangeEntries returns the (key, row) pairs whose primary key lies within the bound, in key order
  // (the mutation paths need the keys to remove/replace).
  rangeEntries(b: KeyBound): Entry[] {
    const { keys, vals } = this.rows.rangeEntries(b, this.leafSrc());
    return keys.map((k, i) => ({ key: k, row: vals[i] }));
  }

  *rangeEntriesSteps(b: KeyBound): Steps<Entry[]> {
    const { keys, vals } = yield* this.rows.rangeEntriesCountedSteps(b, this.leafSrc());
    return keys.map((key, i) => ({ key, row: vals[i]! }));
  }

  // overlapNodeCount is the number of B-tree nodes a bounded scan over b visits — the page_read it
  // charges (cost.md §3). Equals nodeCount for the unbounded bound.
  overlapNodeCount(b: KeyBound): number {
    return this.rows.overlapNodeCount(b);
  }

  // scanUnits is the up-front cost block a FULL scan of this store charges, as
  // (page_read, value_decompress) units: every B-tree node plus — for the query's TOUCHED
  // columns (mask, cost.md §3 "The touched set") — one page_read per overflow chain page and
  // ceil(raw/C) value_decompress slabs per compressed stored value (spec/design/large-values.md
  // §8/§12/§14). Equals (nodeCount, 0) when no touched record spills or compresses — and the row
  // walk is skipped entirely when no touched column type can spill, so fixed-width tables and
  // untouching queries pay nothing extra.
  scanUnits(mask: boolean[]): { pages: number; slabs: number } {
    return runSync(this.scanUnitsSteps(mask));
  }

  scanUnitsSteps(mask: boolean[]): Steps<{ pages: number; slabs: number }> {
    return this.countScanUnitsSteps(unboundedBound(), mask, this.nodeCount());
  }

  // overlapScanUnits is the up-front cost block a BOUNDED scan over b charges, as
  // (page_read, value_decompress) units: the nodes the bound's key range intersects plus the chain
  // pages and decompress slabs of the records the bound admits (cost.md §3;
  // spec/design/large-values.md §8/§12/§13). An empty bound or a point-lookup miss admits no record
  // and adds nothing beyond the path nodes.
  overlapScanUnits(b: KeyBound, mask: boolean[]): { pages: number; slabs: number } {
    return runSync(this.overlapScanUnitsSteps(b, mask));
  }

  overlapScanUnitsSteps(b: KeyBound, mask: boolean[]): Steps<{ pages: number; slabs: number }> {
    return this.countScanUnitsSteps(b, mask, this.overlapNodeCount(b));
  }

  private *countScanUnitsSteps(
    b: KeyBound,
    mask: boolean[],
    pages: number,
  ): Steps<{ pages: number; slabs: number }> {
    let slabs = 0;
    if (anySpillableMasked(this.colTypes, mask)) {
      // Each admitted record's large-value units, read off its stored tags by the lanes' walk
      // (laneScanUnits) rather than off a reconstructed row — the same units.
      const units = { pages: 0, decompress: 0 };
      const store = this;
      yield* this.rows.foldLeavesSteps(
        b,
        this.leafSrc(),
        // biome-ignore lint/correctness/useYield: Reading stored tags needs no effect.
        function* (n: PNode, first: number, last: number): Steps<void> {
          for (let i = first; i <= last; i++) store.laneScanUnits(n, i, mask, units);
        },
      );
      pages += units.pages;
      slabs = units.decompress;
    }
    return { pages, slabs };
  }

  // rangeScanWithUnits is the fused single-descent bounded scan: the admitted (key, row) entries
  // PLUS the (page_read, value_decompress) cost block the bound charges — exactly rangeEntries +
  // overlapScanUnits, computed in ONE B-tree traversal instead of three (the windowed walk visits
  // precisely the nodes overlapNodeCount counts, and the per-admitted-record spill/compress units
  // are computed inline from the entries it collects). Byte-identical cost and rows by construction.
  // Serves the whole-row and touched-column feeds alike — the old masked/unmasked reconstruction
  // split is collapsed (bplus-reshape.md B4: reconstruction is uniformly lazy, so there is nothing
  // left to mask). `mask` is the cost touched set (which columns' spill/compress to charge — a §8
  // byte contract).
  rangeScanWithUnits(
    b: KeyBound,
    mask: boolean[],
  ): { entries: Entry[]; pages: number; slabs: number } {
    return runSync(this.rangeScanWithUnitsSteps(b, mask));
  }

  *rangeScanWithUnitsSteps(
    b: KeyBound,
    mask: boolean[],
  ): Steps<{ entries: Entry[]; pages: number; slabs: number }> {
    const { keys, vals, nodes } = yield* this.rows.rangeEntriesCountedSteps(b, this.leafSrc());
    const entries = keys.map((k, i) => ({ key: k, row: vals[i] }));
    let pages = nodes;
    let slabs = 0;
    if (anySpillableMasked(this.colTypes, mask)) {
      for (const e of entries) {
        const u = recordScanUnits(this.colTypes, e.key, e.row, this.cap, mask);
        pages += u.pages;
        slabs += u.decompress;
      }
    }
    return { entries, pages, slabs };
  }

  // scanWithUnits is the fused single-descent full scan: every (key, row) entry PLUS the full-scan
  // cost block — entriesInKeyOrder + scanUnits in one traversal (the unbounded bound visits every
  // node, so the count equals nodeCount).
  scanWithUnits(mask: boolean[]): { entries: Entry[]; pages: number; slabs: number } {
    return this.rangeScanWithUnits(unboundedBound(), mask);
  }

  scanWithUnitsSteps(mask: boolean[]): Steps<{ entries: Entry[]; pages: number; slabs: number }> {
    return this.rangeScanWithUnitsSteps(unboundedBound(), mask);
  }

  // laneScanUnits' touched variable-width columns for the mask and column types it last saw (both
  // are arrays replaced, never edited, so identity is the cache key).
  private laneUnitMask: boolean[] | null = null;
  private laneUnitTypes: ColType[] | null = null;
  private laneUnitCols: number[] = [];

  // laneScanUnits adds the large-value scan units (chain pages, decompress slabs) record i of leaf n
  // contributes for the touched columns mask (packed-leaf.md §11 Track A4; cost.md §3): on a Packed leaf
  // read off each touched variable column's stored tag (spanScanUnits), on a Decoded leaf the row path's
  // recordScanUnits over the row.
  laneScanUnits(
    n: PNode,
    i: number,
    mask: boolean[],
    units: { pages: number; decompress: number },
  ): void {
    const p = storedLeaf(n, i);
    if (p === undefined) {
      const u = recordScanUnits(this.colTypes, n.keys[i]!, n.vals[i]!, this.cap, mask);
      units.pages += u.pages;
      units.decompress += u.decompress;
      return;
    }
    const span = LANE_SPAN;
    // The touched variable-width columns of this mask, decided once per mask rather than per record.
    let cols = this.laneUnitCols;
    if (this.laneUnitMask !== mask || this.laneUnitTypes !== this.colTypes) {
      cols = [];
      for (let c = 0; c < this.colTypes.length; c++) {
        if (mask[c] && fixedValueWidth(this.colTypes[c]!) === null) cols.push(c);
      }
      this.laneUnitCols = cols;
      this.laneUnitMask = mask;
      this.laneUnitTypes = this.colTypes;
    }
    const at = storedIndex(n, i);
    for (const c of cols) {
      // A packed array is always inline. Asking for its span would
      // reconstruct every element just to read the inline tag.
      if (p.arrayCounts(c) !== undefined) continue;
      if (p.span(at, c, span)) spanScanUnits(span.buf, span.start, span.end, this.cap, units);
    }
  }

  // foldScanMasked is the columnar lanes' walk (packed-leaf.md §11 Tracks A2–A4): it walks the bounded
  // scan calling visit(n, i) per admitted row — which reads only the touched columns (via colAt, or their
  // stored bytes) — so a lane never materializes a full-width row. Returns { rowCount, nodes }, so the
  // caller charges the same page_read / storage_row_read as the row feed, adding each admitted record's
  // large-value units (laneScanUnits) itself.
  foldScanMasked(
    b: KeyBound,
    visit: (n: PNode, i: number) => void,
  ): { rowCount: number; nodes: number } {
    return this.rows.foldScan(b, this.leafSrc(true), visit);
  }

  foldScanMaskedSteps(
    b: KeyBound,
    visit: (n: PNode, i: number) => Steps<void>,
    progress?: { nodes: number },
  ): Steps<{ rowCount: number; nodes: number }> {
    return this.rows.foldScanSteps(b, this.leafSrc(true), visit, progress);
  }

  // foldLeavesMaskedSteps is foldScanMaskedSteps a leaf at a time (PMap.foldLeavesSteps).
  foldLeavesMaskedSteps(
    b: KeyBound,
    visitLeaf: (n: PNode, first: number, last: number) => Steps<void>,
    progress?: { nodes: number },
  ): Steps<{ rowCount: number; nodes: number }> {
    return this.rows.foldLeavesSteps(b, this.leafSrc(true), visitLeaf, progress);
  }

  // isFileBacked reports whether this store has a demand-paging pool — the gate for the Track A2/A3
  // columnar gather (packed-leaf.md §11): an in-memory store's Decoded leaves already share their rows
  // zero-copy on the row path, so a lane gather would only add allocation with no packed-leaf win.
  isFileBacked(): boolean {
    return this.paging !== null;
  }

  // anySpillableTouched reports whether any column mask selects can spill/compress — whether a scan's
  // cost block can include large-value units.
  anySpillableTouched(mask: boolean[]): boolean {
    return anySpillableMasked(this.colTypes, mask);
  }

  // The grouping lane accepts integer carriers and scalar keys (memory.md §5.4).
  columnIsGroupKey(ord: number): boolean {
    const ct = this.colTypes[ord];
    return (
      ct !== undefined &&
      ct.kind === "scalar" &&
      (classInteger(ct.scalar) ||
        hostGroupColumn(ct) ||
        (ct.host === undefined &&
          (isBool(ct.scalar) || isDecimal(ct.scalar) || isFloat(ct.scalar) || isText(ct.scalar))))
    );
  }

  // getWithUnits is the fused single-descent point lookup: the row at key (if any) PLUS the
  // (page_read, value_decompress) block its point bound charges — the index fetch path's get +
  // overlapScanUnits in one descent.
  getWithUnits(
    key: Uint8Array,
    mask: boolean[],
  ): { row: Row | undefined; pages: number; slabs: number } {
    return runSync(this.getWithUnitsSteps(key, mask));
  }

  *getWithUnitsSteps(
    key: Uint8Array,
    mask: boolean[],
  ): Steps<{ row: Row | undefined; pages: number; slabs: number }> {
    const got = yield* this.rows.getCountedSteps(key, this.leafSrc());
    let pages = got.nodes;
    let slabs = 0;
    if (got.row !== undefined && anySpillableMasked(this.colTypes, mask)) {
      const units = recordScanUnits(this.colTypes, key, got.row, this.cap, mask);
      pages += units.pages;
      slabs = units.decompress;
    }
    return { row: got.row, pages, slabs };
  }

  // descentFetches is the index_fetch a PK point descent into this tree charges (cost.md §3
  // "index_fetch"): 1 when the tree has an interior level, 0 when its root is its only leaf (or it is
  // empty) — that descent reads the one page a full scan reads, with a binary search in place of the
  // scan's per-row work.
  descentFetches(): number {
    return this.rows.height() >= 2 ? 1 : 0;
  }

  // pointFetches is the index_fetch count a scan of bound b over this tree charges: descentFetches
  // for a whole-key point, else 0 (a range walks its rows on one descent).
  pointFetches(b: KeyBound): number {
    return isPointBound(b) ? this.descentFetches() : 0;
  }

  pointNodeCount(): number {
    return this.rows.height();
  }

  // writeCompressUnits is the value_compress slabs storing this record costs — one ceil(raw/C)
  // block per disposition-plan compression attempt (cost.md §3; large-values.md §13). Charged by
  // the executor once per stored row version at the INSERT/UPDATE write site. Zero whenever the
  // record fits inline-plain (no attempt runs), so existing costs do not move.
  writeCompressUnits(key: Uint8Array, row: Row): number {
    if (!anySpillable(this.colTypes)) return 0;
    return recordCompressUnits(this.colTypes, key, row, this.cap, this.compressMemo());
  }

  // resolveColumns returns `row` with the unfetched values in the columns `mask` selects
  // materialized through this store's pager (spec/design/large-values.md §14). The scan layer
  // may omit metadata-only reads from this physical mask while charging the full static touched
  // set (large-values.md §20, cost.md §3). When nothing needs resolution the row is
  // returned as-is; otherwise a fresh copy is built — stored rows are shared with the tree and
  // must never be mutated in place. Repeated scans therefore re-read (and are re-charged)
  // consistently.
  resolveColumns(row: Row, mask: boolean[]): Row {
    return runSync(this.resolveColumnsSteps(row, mask));
  }

  *resolveColumnsSteps(row: Row, mask: boolean[]): Steps<Row> {
    if (!row.some((v, i) => mask[i] && v.kind === "unfetched")) return row;
    const paging = this.paging;
    if (paging === null) throw new Error("an unfetched value implies a paged store");
    const fetch = (p: number, tag: Uint8Array): Steps<Uint8Array> =>
      paging.readBodySteps(p, tag, "overflow");
    const resolved = row.slice();
    for (let i = 0; i < row.length; i++) {
      const value = row[i]!;
      if (mask[i] && value.kind === "unfetched")
        resolved[i] = yield* resolveUnfetchedSteps(
          this.colTypes[i]!,
          value.ref,
          fetch,
          this.cap.tag,
        );
    }
    return resolved;
  }

  // resolveColumnsBufferingSteps is resolveColumnsSteps for an eager-lane relation buffer
  // (large-values.md §16): a column `buffer` marks keeps a large text, bytea, or json value (stored
  // out of line or compressed) by reference, as a fresh copy marked buffered, instead of resolving
  // it. `buffer` is null, or marks columns of `mask`.
  *resolveColumnsBufferingSteps(row: Row, mask: boolean[], buffer: boolean[] | null): Steps<Row> {
    if (buffer === null) return yield* this.resolveColumnsSteps(row, mask);
    let kept: number[] | null = null;
    let resolve = mask;
    for (let i = 0; i < row.length; i++) {
      const v = row[i]!;
      if (
        buffer[i] === true &&
        v.kind === "unfetched" &&
        v.ref.form !== 0x00 &&
        stringPayload(this.colTypes[i]!)
      ) {
        if (kept === null) {
          kept = [];
          resolve = mask.slice();
        }
        resolve[i] = false;
        kept.push(i);
      }
    }
    let out = yield* this.resolveColumnsSteps(row, resolve);
    if (kept === null) return out;
    if (out === row) out = row.slice();
    for (const i of kept) {
      const v = out[i]!;
      if (v.kind !== "unfetched") throw new Error("BUG: a buffered column was resolved");
      // A long-lived buffer should retain an inline compressed block on
      // its own, without pinning the rest of the leaf through its view.
      out[i] = { kind: "unfetched", ref: { ...v.ref, comp: v.ref.comp?.slice(), buffered: true } };
    }
    return out;
  }

  // resolveInlineColumns returns `row` with only its inline-deferred values — the form 0x00
  // unfetched form L2 introduces (lazy-record.md §5b) — materialized, leaving the large-value forms
  // (0x02/0x03/0x04) deferred for the §14 touched-set path. The internal index/FK-maintenance write
  // paths read a faulted row's key columns directly (not via a touched-set mask); a key column is
  // always inline (a value too large to be a key cannot be one), so this restores exactly the pre-L2
  // picture those paths assume — inline values resident, large values deferred. It is cost-free: an
  // inline value's bytes are already owned, so it reads no overflow page and decompresses nothing.
  // Used in place of resolveAll, which would instead read an untouched spilled column's chain
  // (unmetered I/O the §14 contract forbids on these paths).
  resolveInlineColumns(row: Row): Row {
    if (!row.some((v) => v.kind === "unfetched" && v.ref.form === 0x00)) return row;
    // An inline form reads no overflow pages — the fetch is never invoked.
    const fetch = (): Uint8Array => {
      throw new Error("inline-deferred resolution reads no overflow pages");
    };
    return row.map((v, i) =>
      v.kind === "unfetched" && v.ref.form === 0x00
        ? resolveUnfetched(this.colTypes[i]!, v.ref, fetch, this.cap.tag)
        : v,
    );
  }

  // pagingContext returns this database's shared paging context (null for an unpaged store).
  pagingContext(): SharedPaging | null {
    return this.paging;
  }

  // resolveValue materializes one deferred value of column col through this store's pager.
  resolveValue(col: number, u: Unfetched): Value {
    return runSync(this.resolveValueSteps(col, u));
  }

  *resolveValueSteps(col: number, u: Unfetched): Steps<Value> {
    const paging = this.paging;
    if (paging === null) throw new Error("an unfetched value implies a paged store");
    return yield* resolveUnfetchedSteps(
      this.colTypes[col]!,
      u,
      (p, tag) => paging.readBodySteps(p, tag, "overflow"),
      this.cap.tag,
    );
  }

  // settleCarried settles the deferred values an UPDATE's new row carries over (large-values.md
  // §15): one stays deferred only where the row's disposition plan, under its storage key, stores it
  // in its stored form — so the commit writes it from its stored bytes and keeps its chain. Any other
  // is resolved (unmetered, part of the rewrite), so a stored row's deferred values always equal its
  // own plan's output — the invariant the scan cost walk and the commit encoder rely on. `row` is the
  // caller's own copy and is updated in place.
  settleCarried(key: Uint8Array, row: Row): Row {
    return runSync(this.settleCarriedSteps(key, row));
  }

  *settleCarriedSteps(key: Uint8Array, row: Row): Steps<Row> {
    if (!row.some((v) => v.kind === "unfetched")) return row;
    const kept = deferredInStoredForm(this.colTypes, key, row, this.cap);
    for (let i = 0; i < row.length; i++) {
      const v = row[i]!;
      if (v.kind === "unfetched" && !kept[i]) row[i] = yield* this.resolveValueSteps(i, v.ref);
    }
    return row;
  }

  // resolveAll materializes EVERY unfetched value in `row` (all columns). The mutation path uses
  // this on a row it is about to re-store (UPDATE), so the stored row is fully resident and its
  // weight/disposition re-plan exactly like an eager writer's (large-values.md §14).
  resolveAll(row: Row): Row {
    return runSync(this.resolveAllSteps(row));
  }

  resolveAllSteps(row: Row): Steps<Row> {
    return this.resolveColumnsSteps(
      row,
      this.colTypes.map(() => true),
    );
  }

  // scanRange streams the rows whose primary key lies within b to visit, in key order, stopping
  // (without faulting further leaves) the moment visit returns false — the genuine LIMIT short-circuit
  // (spec/design/cost.md §3 "LIMIT short-circuit").
  scanRange(b: KeyBound, visit: (key: Uint8Array, row: Row) => boolean): void {
    runSync(
      this.scanRangeSteps(
        b,
        // biome-ignore lint/correctness/useYield: A synchronous visitor is a continuation with no effects.
        function* (key, row) {
          return visit(key, row);
        },
      ),
    );
  }

  scanRangeSteps(b: KeyBound, visit: (key: Uint8Array, row: Row) => Steps<boolean>): Steps<void> {
    return this.visitRangeSteps(b, false, visit);
  }

  // scanRangeRev is scanRange in reverse: it yields the in-bound rows in DESCENDING key order — a
  // DESC reverse scan (spec/design/cost.md §3), stopping the same way on a false visit so a reverse
  // top-N short-circuits from the high end.
  scanRangeRev(b: KeyBound, visit: (key: Uint8Array, row: Row) => boolean): void {
    runSync(
      this.scanRangeRevSteps(
        b,
        // biome-ignore lint/correctness/useYield: A synchronous visitor is a continuation with no effects.
        function* (key, row) {
          return visit(key, row);
        },
      ),
    );
  }

  scanRangeRevSteps(
    b: KeyBound,
    visit: (key: Uint8Array, row: Row) => Steps<boolean>,
  ): Steps<void> {
    return this.visitRangeSteps(b, true, visit);
  }

  private *visitRangeSteps(
    b: KeyBound,
    reverse: boolean,
    visit: (key: Uint8Array, row: Row) => Steps<boolean>,
  ): Steps<void> {
    const iterator = this.scanStepsIter(b, reverse);
    try {
      for (;;) {
        const item = yield* iterator.nextSteps();
        if (item.done || !(yield* visit(item.value[0], item.value[1]))) return;
      }
    } finally {
      if (iterator.returnSteps !== undefined) yield* iterator.returnSteps();
    }
  }

  // scanIter is the PULL form of scanRange / scanRangeRev — a generator yielding (key, row) within b
  // in ascending (reverse=false) or descending (reverse=true) key order (the S2 pull cursor wrapped
  // for the S3 streaming pipeline, spec/design/streaming.md §4). The persistent map shares structure,
  // so this store (a snapshot clone) pins its pages for the cursor's life (transactions.md §5); a leaf
  // faults through the pool only on descent, so a caller that stops early faults no leaves past the
  // stop (the LIMIT short-circuit, cost.md §3).
  scanIter(b: KeyBound, reverse: boolean): Generator<[Uint8Array, Row]> {
    const src = this.leafSrc();
    return reverse ? this.rows.scanRangeRevIter(b, src) : this.rows.scanRangeIter(b, src);
  }

  scanStepsIter(b: KeyBound, reverse: boolean): StepIterator<[Uint8Array, Row]> {
    return this.rows.scanRangeStepsIter(b, this.leafSrc(), reverse);
  }

  // A one-key probe returns an independent byte string. No cursor or page
  // reference escapes, so a writer can keep editing its own generation.
  *firstKeySteps(b: KeyBound, reverse: boolean): Steps<Uint8Array | null> {
    const probe = new TreeStepIterator(this.rows.rootNode(), b, this.leafSrc(), reverse, keyAt);
    const first = yield* probe.nextSteps();
    return first.done ? null : first.value.slice();
  }

  // Sorted GIN removals seek [request, successor(term)) without changing
  // the tree until a flush. A bound past this term can still be the first
  // candidate for the next one, so leave the cursor at the lower bound.
  *seekRunSteps(
    b: KeyBound,
    cursor: { leaf: PNode | null; slot: number },
  ): Steps<Uint8Array | null> {
    const n = cursor.leaf;
    const key = b.lo!;
    if (n !== null) {
      let slot = cursor.slot;
      if (compareKeyAt(n, slot, key) < 0) slot++;
      if (slot < nodeLen(n)) {
        if (compareKeyAt(n, slot, key) < 0) slot = search(n, key).index;
        if (slot < nodeLen(n)) {
          cursor.slot = slot;
          if (b.hi !== null && compareKeyAt(n, slot, b.hi) >= 0) return null;
          return keyAt(n, slot).slice();
        }
      }
    }
    // The routed leaf may end in a separator gap. The ordinary bounded
    // walk also checks its successor when the term can extend that far.
    const probe = new TreeStepIterator(this.rows.rootNode(), b, this.leafSrc(), false, keyAt);
    const hit = yield* probe.nextLeafSteps();
    cursor.leaf = hit?.node ?? null;
    if (!hit) return null;
    cursor.slot = hit.first;
    return keyAt(hit.node, hit.first).slice();
  }

  scanRowsIter(b: KeyBound, reverse: boolean): Generator<Row> {
    return this.rows.scanRowsIter(b, this.leafSrc(true), reverse);
  }

  scanRowsStepsIter(b: KeyBound, reverse: boolean) {
    return this.rows.scanRowsStepsIter(b, this.leafSrc(true), reverse);
  }

  // checkPackedSizes compares, for every Packed leaf of the store's tree, the size facts read from
  // its page — measured in full from stored spans, and as the page shows them — with a measurement of
  // its decoded rows, throwing on a difference. It returns the leaves checked (tests).
  checkPackedSizes(): number {
    let leaves = 0;
    const shape = this.shape;
    const cap = this.cap;
    runSync(
      this.rows.foldLeavesSteps(
        unboundedBound(),
        this.leafSrc(),
        // biome-ignore lint/correctness/useYield: Measuring a resident leaf needs no effect.
        function* (n: PNode): Steps<void> {
          const got = packedLeafSavings(shape, cap, n);
          if (got === null) return;
          leaves++;
          if (got.spans !== got.rows) {
            throw new Error(
              `a leaf measured from its page saves ${got.spans} bytes, from its rows ${got.rows}`,
            );
          }
          if (got.shown !== got.rows) {
            throw new Error(
              `a leaf's page shows ${got.shown} bytes saved, its rows measure ${got.rows}`,
            );
          }
        },
      ),
    );
    return leaves;
  }

  // treeRoot is the root B-tree node of this store, for the page-backed serializer
  // (spec/fileformat/format.md). null for an empty table.
  treeRoot(): PNode | null {
    return this.rows.rootNode();
  }

  // unstale folds this store's stale interiors (deferred-interior.md §9.4; remap.ts).
  unstale(fold: (root: PNode | null) => PNode | null): void {
    this.rows.unstale(fold);
  }

  // demoteCleanLeaves demotes this store's clean, persisted resident leaves to OnDisk references —
  // the post-commit residency flip (bplus-reshape.md B4; pmap.ts PMap.demoteCleanLeaves). A no-op
  // for a store whose nodes were never persisted (a GiST leaf-key store — its on-disk form is the
  // R-tree, so its PMap nodes keep page 0 — or a bare scratch engine). A store created in-session
  // bound the domain pager at creation (Snapshot.storePaging), so it flips like a loaded one; the
  // flipped leaves fault back through the pool.
  //
  // A root leaf has no parent to hold an OnDisk reference, so it stays in the tree, re-faulted from
  // the page the commit just wrote: its rows become the stored forms on disk, so the next commit that
  // rewrites the leaf writes them from their stored bytes and keeps their chains (large-values.md
  // §15.2), as it does for any other leaf. A resident root would instead re-plan its values and write
  // them to fresh chains. When the commit resolved unfetched overflow references to re-encode the
  // root's rows, it wrote those values into fresh chains and the old chains joined the free list
  // (§14), so the resident rows' references would point at pages the next commit may reuse: if that
  // re-fault fails the pager is poisoned, and no later commit can reuse the old chains, which stay
  // intact until reopen. Any other failed re-fault keeps the root as it is, and a later read reports
  // the page.
  demoteCleanLeaves(): void {
    const page = this.demoteForRefault();
    if (page !== 0) runSync(this.refaultRootSteps(page));
  }

  // demoteForRefault runs the residency flip and returns the root leaf page to re-fault, or 0. The
  // re-fault is split off so Snapshot.demoteCleanLeavesSteps awaits only that read and a store with
  // no persisted, unpacked root leaf pays no continuation.
  demoteForRefault(): number {
    const paging = this.paging;
    if (paging === null) return 0;
    this.rows.demoteCleanLeaves();
    const root = this.rows.rootNode();
    if (root === null || root.children.length > 0 || root.page === 0 || root.packed !== undefined)
      return 0;
    return root.page;
  }

  *refaultRootSteps(page: number): Steps<void> {
    const paging = this.paging!;
    const root = this.rows.rootNode()!;
    const tag = root.tag ?? NO_TAG;
    // must: the root's rows hold references the commit may have invalidated.
    const must = rootReferencesChains(root);
    let fresh: PNode | null = null;
    try {
      fresh = yield* paging.faultLeafSteps(page, this.colTypes, tag);
    } catch {
      fresh = null;
    }
    if (fresh !== null) {
      this.rows.replaceRoot(fresh);
      return;
    }
    if (must) {
      paging.poison();
      return;
    }
    if (root.lazyBase === undefined) return;
    // A lazy root whose page just written does not read back keeps its rows decoded from its old
    // page, which it holds.
    let decoded: PNode;
    try {
      decoded = decodedLeafCopy(root);
    } catch {
      paging.poison();
      return;
    }
    this.rows.replaceRoot(decoded);
  }

  // faultLeaf faults the clean leaf at page through this store's pool — the whole-image
  // serializer's OnDisk-child materialization (format.ts serializeNode; under B3 every database is
  // demand-paged, in-memory included). A store with no paging context cannot hold an OnDisk child,
  // so the throw is an internal wiring invariant.
  faultLeaf(page: number, tag: Uint8Array = NO_TAG): PNode {
    const paging = this.paging;
    if (paging === null) throw new Error("an OnDisk leaf implies a paged store");
    return paging.faultLeaf(page, this.colTypes, tag);
  }

  // capacities is the store's page capacities (format.md *Page model*; encrypted.md §1).
  capacities(): Cap {
    return this.cap;
  }

  // columnTypes is the store's resolved per-column ColTypes (a scalar, or a composite resolved to
  // its field tree), for the composite-aware value codec / store coercion (spec/design/composite.md
  // §4). Built once at putTable and read back by the serializer/loader rather than re-walking the
  // type catalog on every row.
  columnTypes(): ColType[] {
    return this.colTypes;
  }

  // setSkeleton installs a disk-loaded B+tree skeleton as this store's contents (format.ts
  // loadEnginePaged). Tables pass the exact v28 catalog count; index stores pass null.
  setSkeleton(root: PNode | null, rowCount: bigint | null): void {
    this.rows = pmapFromSkeleton(root, rowCount);
  }

  // count returns the exact nonnegative row count, or null for an index skeleton.
  count(): bigint | null {
    if (this.gist !== null) return gistEmpty(this.gist) ? 0n : null;
    return this.rows.getCount();
  }
}

// The external value-codec forms (spec/fileformat/format.md): a value stored in an overflow chain,
// plain or LZ4-compressed.
const FORM_EXTERNAL = 0x02;
const FORM_EXTERNAL_COMP = 0x04;

// rootReferencesChains reports whether a persisted root leaf's rows hold an unfetched reference to an
// overflow chain: the rows in vals, and a lazy root's untouched rows on its base page. A lazy root
// whose base rows do not decode counts as holding one, so it is re-faulted from the page just written.
function rootReferencesChains(root: PNode): boolean {
  const base = root.lazyBase;
  if (base === undefined || !base.hasChains()) return rowsReferenceChains(root.vals, root.lazy);
  let rows: Row[];
  try {
    rows = decodedRows(root);
  } catch {
    return true;
  }
  return rowsReferenceChains(rows);
}

// rowsReferenceChains reports whether any value is an unfetched reference to an overflow chain.
function rowsReferenceChains(rows: Row[], lazy?: number[]): boolean {
  for (let i = 0; i < rows.length; i++) {
    // Untouched slots live on the page the caller already checked.
    if (lazy && lazy[i]! >= 0) continue;
    for (const v of rows[i]!) {
      if (
        v.kind === "unfetched" &&
        (v.ref.form === FORM_EXTERNAL || v.ref.form === FORM_EXTERNAL_COMP)
      ) {
        return true;
      }
    }
  }
  return false;
}

// settleRewrittenSteps settles the deferred values of a row a table rewrite copied (ALTER TABLE;
// large-values.md §15.2), as TableStore.settleCarried does an UPDATE's: a large value of a column
// outside the new primary key stays deferred where the row's plan under the new column types stores
// it in its stored form; any other is resolved through its own handles, unmetered. `row` is the
// caller's own copy and is updated in place.
export function* settleRewrittenSteps(
  colTypes: ColType[],
  pk: number[],
  key: Uint8Array,
  row: Row,
  cap: Cap,
): Steps<Row> {
  let deferred = false;
  for (let i = 0; i < row.length; i++) {
    const v = row[i]!;
    if (v.kind !== "unfetched") continue;
    if (v.ref.form === 0x00 || pk.includes(i)) {
      row[i] = yield* resolveUnfetchedSelfSteps(v.ref);
      continue;
    }
    deferred = true;
  }
  if (!deferred) return row;
  const kept = deferredInStoredForm(colTypes, key, row, cap);
  for (let i = 0; i < row.length; i++) {
    const v = row[i]!;
    if (v.kind === "unfetched" && !kept[i]) row[i] = yield* resolveUnfetchedSelfSteps(v.ref);
  }
  return row;
}

// retainedOldRow is the old row a rewrite keeps until its maintenance runs (index entries,
// foreign-key actions, RETURNING old.*): resolved, except that each column whose stored value is a
// large form (out of line or compressed) returns to that stored, deferred form unless keep marks it.
// That is the picture the maintenance paths expect (resolveInlineColumns: a key column is always
// inline, and the key encoders and evaluator resolve a deferred value on touch, as they do for the
// new row's carried values), so the statement holds each large value decoded only while it builds
// the row's new version. keep may be null (keep nothing resolved).
export function retainedOldRow(resolved: Row, stored: Row, keep: boolean[] | null): Row {
  let out = resolved;
  let copied = false;
  for (let i = 0; i < stored.length; i++) {
    const sv = stored[i]!;
    if (sv.kind !== "unfetched" || sv.ref.form === 0x00) continue;
    if (resolved[i]!.kind === "unfetched" || keep?.[i]) continue;
    if (!copied) {
      out = resolved.slice();
      copied = true;
    }
    out[i] = sv;
  }
  return out;
}
