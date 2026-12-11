// The integrity check (spec/design/integrity-check.md): a host-API walk of one database's stored
// generation that reports structured findings instead of failing on the first problem. It reads every
// page the generation reaches — catalog, table and index trees, overflow chains, the free list —
// through the handle's paging context, checks the invariants between them, and, at level `full`,
// probes every index once per entry its table derives, deriving entries through the write path.
//
// The report is a cross-core contract (§4): the same findings in the same order, the same skips and
// counters, as spec/fileformat/integrity.rb. Finding order is the walk order: generation, then each
// table in name byte order (its tree, then each index's structure and agreement), then, under
// `constraints`, each table's column pass and named constraints, then space accounting.
//
// Memory is bounded independent of rows (§5.4, CLAUDE.md §9): one reachability bitmap of page_count
// bits, one root-to-leaf path per tree being walked, and one row at a time. Index agreement re-walks
// the table and probes the index for each derived entry; the constraint pass re-walks each table (and
// each unique index, keeping only the previous entry's key prefix) and probes the referenced table for
// each foreign key; nothing materializes a table or an index.
//
// It is unmetered, like compaction: no session cost or memory account is charged.

import type { DecimalTypmod, TemporalTypmod } from "./types.ts";
import { hostTypmodOf, typeCustomKeyUnavailable } from "./types.ts";
import { NO_TAG, capFirstBody, type Cap } from "./cap.ts";
import type {
  CheckConstraint,
  ColType,
  Column,
  ExclusionConstraint,
  ForeignKey,
  HostFuncDep,
  IndexDef,
  Table,
} from "./catalog.ts";
import { indexColumnOrdinals, indexKeyOrder } from "./catalog.ts";
import type { Collation } from "./collation.ts";
import {
  chainUpdate,
  type CommitMeta,
  ENTRY_SIZE,
  getEntry,
  manifestOverflowCapacity,
  metaChecksum,
  NO_STAMP_WINDOW,
  pageChecksum,
  pageDigest,
  parseCommitMeta,
  type StampWindow,
  stampInWindow,
} from "./commit_manifest.ts";
import { RemapState } from "./remap.ts";
import { cancellationCheckpoint, throwIfAborted } from "./cancel.ts";
import { EngineError, engineError } from "./errors.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import { Meter } from "./cost.ts";
import { type KeyOrder, keyOrderNullTag, keyOrderPresentTag } from "./encoding.ts";
import { keyBlockMismatch } from "./crypto.ts";
import { declContainsDomain, domainReaches, type DomainPlan } from "./domain.ts";
import { evalExprSteps } from "./eval.ts";
import {
  encodePkKey,
  type Engine,
  type ExclusionCheck,
  type ExclusionKey,
  exclusionConflictKeySteps,
  fkMatchFullViolated,
  fkProbeSteps,
  gistOpclassFor,
  indexEntryKeysSteps,
  keyTypeBodyLen,
  type ResolvedIndex,
  type RExpr,
  sameSet,
  sortedUnique,
  uniqueProbeBound,
  verifyOpclassDeps,
} from "./executor.ts";
import {
  CAT_COL_TYPES,
  CAT_GROUP_STATE,
  type CatEntry,
  catDiff,
  decodeCatState,
} from "./catalog_tree.ts";
import {
  catalogImageEntries,
  chainPayload,
  decodeLeafValueSteps,
  encodeValue,
  isExternalTag,
  type LeafView,
  leafValueTag,
  PAGE_FREELIST,
  PAGE_TYPE_INTERIOR,
  PAGE_TYPE_LEAF,
  type PageFetch,
  parseInterior,
  leafCanonical,
  parseLeafView,
  parsePage,
  type TreeRef,
} from "./format.ts";
import { ginDecodeRun, ginRunAtOrAfterSteps, ginRunPostings } from "./gin_runs.ts";
import {
  type GistBound,
  type GistOpclass,
  gistBoundContains,
  gistDecodeBound,
  gistOpsUsable,
  gistSplitLeafKey,
} from "./gist.ts";
import { isByteaValue } from "./host_type.ts";
import { depSigMatches } from "./host_signature.ts";
import { applyTypmod } from "./host_typmod.ts";
import { verifyIndexTimezoneDeps } from "./index_dependencies.ts";
import type { IntegrityKindName, IntegritySkipReasonName } from "./integrity_kinds.ts";
import type { SharedPaging } from "./paging.ts";
import { compareBytes } from "./pmap.ts";
import type { Snapshot } from "./snapshot.ts";
import type { Row, TableStore } from "./storage.ts";
import { indexUnparsed } from "./unparsed.ts";
import {
  adjustIntervalTypmod,
  adjustTimestampTypmod,
  coerceDecimal,
  coerceVarcharStore,
  coerceBpcharStore,
} from "./store.ts";
import {
  bpcharValue,
  compareTextC,
  decimalValue,
  intervalValue,
  textValue,
  type Value,
} from "./value.ts";

export {
  IntegrityKind,
  type IntegrityKindName,
  IntegritySkipReason,
  type IntegritySkipReasonName,
} from "./integrity_kinds.ts";

/** The checks to run (spec/design/integrity-check.md §3): `quick` omits index agreement. */
export type IntegrityLevel = "quick" | "full";

/** Options of `integrityCheck` (spec/design/integrity-check.md §2). */
export type IntegrityCheckOptions = {
  /** `quick` or `full` (the default). */
  level?: IntegrityLevel;
  /**
   * Also re-check declared constraints against the stored rows (default false): NOT NULL (composite
   * fields' included), column typmods, domains, CHECK, uniqueness of every unique B-tree index,
   * FOREIGN KEY, and EXCLUDE (§3.4). Independent of `level`; a CHECK, domain, or exclusion may need
   * host functions or loaded data the handle lacks, which it then skips.
   */
  constraints?: boolean;
  /** Stop after this many findings (default 100); 0 means no limit. */
  maxFindings?: number;
  /** Cancels the check with 57014; a canceled check returns no report. */
  signal?: AbortSignal;
};

/** One thing wrong with the database (spec/design/integrity-check.md §2, §4). */
export type IntegrityFinding = {
  kind: IntegrityKindName;
  database: string;
  object: string | null;
  page: number | null;
  key: Uint8Array | null;
  /** Human-readable; not part of the contract. */
  detail: string;
};

/** A requested check that could not run on an object, and why (§3.5). */
export type IntegritySkip = { object: string; reason: IntegritySkipReasonName };

/**
 * The result of `integrityCheck`. `pages` and `rows` are numbers: both are bounded by the u32 page
 * space (a page holds at most a few thousand records), far below 2^53.
 */
export type IntegrityReport = {
  findings: IntegrityFinding[];
  truncated: boolean;
  skipped: IntegritySkip[];
  /** Distinct pages the walk reached, plus the free-list pages it read. */
  pages: number;
  /** Records visited in table leaves. */
  rows: number;
  /** No findings and not truncated. */
  ok: boolean;
};

// IntegrityTarget is what both callers (Database.integrityCheck, the simulation's image checker) have:
// the pinned snapshot and its domain's storage. durable selects where the generation's facts live: a
// durable store (file, OPFS, page client) reads them from the meta slot and the persisted free list; a
// never-reopened in-memory store writes a meta without a live count, manifest or free list, and keeps
// its free list in RAM (persist.ts commitInMemory).
export type IntegrityTarget = {
  database: string;
  snap: Snapshot;
  storage: Engine;
  durable: boolean;
};

// Truncated stops the walk when max_findings is reached (§4).
class Truncated {}

// Reach is thrown by the overflow fetch when a chain names a page the walk must not read.
class Reach {
  readonly kind: "page_out_of_range" | "page_reached_twice";
  readonly page: number;
  constructor(kind: "page_out_of_range" | "page_reached_twice", page: number) {
    this.kind = kind;
    this.page = page;
  }
}

// fatal reports whether an error ends the check instead of becoming a finding: a cancellation, a
// device or connection error, a poisoned handle (§2), and any error that is not the codec's report of
// bad stored bytes (a plain JS error is a bug, never a finding). XX001 and the codec's class-22
// decode errors are findings.
function fatal(e: unknown): boolean {
  if (!(e instanceof EngineError)) return true;
  return e.code() !== "XX001" && !e.code().startsWith("22");
}

function message(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// The generation the check examines: its meta facts and the pages its manifest depends on.
type Generation = {
  rootPage: number;
  rootTag: Uint8Array;
  pageCount: number;
  freeHead: number;
  freeTag: Uint8Array;
  livePages: number | null; // null: not recorded (an in-memory store)
  protectedPages: Set<number>;
  memoryFree: number[] | null; // an in-memory store's RAM free list
  // remap is the generation's remap list, which its interior reads resolve through (format v53,
  // deferred-interior.md §9.3).
  remap: RemapState;
};

// One B+tree record handed to a table walk's visitor.
type Visit = (page: number, leaf: LeafView, i: number) => Steps<void> | undefined;

class Checker {
  private readonly findings: IntegrityFinding[] = [];
  private readonly skipped: IntegritySkip[] = [];
  private truncated = false;
  private rows = 0;
  private freeChainPages = 0;
  private damaged = false;
  // catalogWalk is set while the catalog tree is walked: its damaged pages are reported as catalog
  // pages, of no object.
  private catalogWalk = false;
  private reached: Uint8Array = new Uint8Array(0);
  private reachedCount = 0;
  // ginPostings counts a GIN tree's postings during its walk (§3.2).
  private ginPostings = 0;
  private first = 2;
  private pageCount = 0;
  private readonly tagLen: number;
  // remap is the checked generation's remap list (deferred-interior.md §9.3).
  private remap: RemapState = new RemapState();
  private readonly cap: Cap;
  private readonly paging: SharedPaging;
  private readonly target: IntegrityTarget;
  private readonly level: IntegrityLevel;
  private readonly constraints: boolean;
  private readonly max: number;
  private readonly signal: AbortSignal | undefined;
  // Whether each table's tree was readable, and whether each index's walk reported nothing, as the
  // constraint stage (§3.4, after every table) needs them.
  private readonly tableReadable = new Map<string, boolean>();
  private readonly indexClean = new Map<string, boolean>();

  constructor(
    target: IntegrityTarget,
    level: IntegrityLevel,
    constraints: boolean,
    max: number,
    signal: AbortSignal | undefined,
  ) {
    this.target = target;
    this.level = level;
    this.constraints = constraints;
    this.max = max;
    this.signal = signal;
    const paging = target.storage.paging;
    if (paging === null) throw engineError("io_error", "database storage is closed");
    this.paging = paging;
    this.cap = paging.cap();
    this.tagLen = this.cap.tag;
  }

  private add(
    kind: IntegrityKindName,
    object: string | null,
    page: number | null,
    key: Uint8Array | null,
    detail: string,
  ): void {
    if (this.max !== 0 && this.findings.length === this.max) {
      this.truncated = true;
      throw new Truncated();
    }
    // The catalog tree is no object, and its damaged pages are catalog pages (§3.1).
    if (this.catalogWalk) {
      object = null;
      if (kind === "page_corrupt") kind = "catalog_page_corrupt";
    }
    this.findings.push({
      kind,
      database: this.target.database,
      object,
      page,
      key: key === null ? null : key.slice(),
      detail,
    });
  }

  // poll is the cancellation point at every page read and row (§5.3).
  private *poll(): Steps<void> {
    if (shouldCooperate()) yield COOPERATE;
    cancellationCheckpoint();
    throwIfAborted(this.signal);
  }

  private isReached(p: number): boolean {
    return p >= 0 && p < this.pageCount && (this.reached[p >> 3]! & (1 << (p & 7))) !== 0;
  }

  private mark(p: number): void {
    this.reached[p >> 3]! |= 1 << (p & 7);
    this.reachedCount++;
  }

  private inRange(p: number): boolean {
    return p >= this.first && p < this.pageCount;
  }

  // reach records a page as reached, reporting (and returning false) when the walk must not read it.
  private reach(object: string, page: number): boolean {
    if (!this.inRange(page)) {
      this.add(
        "page_out_of_range",
        object,
        page,
        null,
        `page ${page} outside [${this.first}, ${this.pageCount})`,
      );
      return false;
    }
    if (this.isReached(page)) {
      this.add(
        "page_reached_twice",
        object,
        page,
        null,
        `page ${page} is already part of the database`,
      );
      return false;
    }
    this.mark(page);
    return true;
  }

  // readPage reads and verifies one body page through the handle's pager.
  private *readPage(page: number, tag: Uint8Array): Steps<ReturnType<typeof parsePage>> {
    yield* this.poll();
    return parsePage(yield* this.paging.readBodySteps(page, tag));
  }

  *run(): Steps<IntegrityReport> {
    try {
      const gen = yield* this.generation();
      if (gen !== null) {
        this.remap = gen.remap;
        this.pageCount = gen.pageCount;
        this.first = capFirstBody(this.cap);
        this.reached = new Uint8Array(Math.ceil(gen.pageCount / 8));
        yield* this.catalog(gen);
        this.sequences();
        const snap = this.target.snap;
        const names = [...snap.tables.keys()].sort(compareTextC);
        for (const name of names) yield* this.table(name);
        if (this.constraints) for (const name of names) yield* this.tableConstraints(name);
        yield* this.freeList(gen);
        if (!this.damaged && gen.livePages !== null && gen.livePages !== this.reachedCount) {
          this.add(
            "live_count_mismatch",
            null,
            null,
            null,
            `meta records ${gen.livePages} live pages, ${this.reachedCount} are reachable`,
          );
        }
      } else this.sequences();
    } catch (e) {
      if (!(e instanceof Truncated)) throw e;
    }
    return {
      findings: this.findings,
      truncated: this.truncated,
      skipped: this.skipped,
      pages: this.reachedCount + this.freeChainPages,
      rows: this.rows,
      ok: this.findings.length === 0 && !this.truncated,
    };
  }

  // --- generation (§3.1) ---

  // generation selects the pinned generation's meta slot and re-verifies it and its manifest. It
  // returns null when no slot carries the pinned generation in a form the walk can follow.
  private *generation(): Steps<Generation | null> {
    const st = this.target.storage;
    const paging = this.paging;
    const ps = paging.pageSize();
    const txid = this.target.snap.txid;
    const blocks = [yield* paging.readPageSteps(0), yield* paging.readPageSteps(1)];
    const rawTxid = (b: Uint8Array): bigint | null =>
      b.length >= 20 ? new DataView(b.buffer, b.byteOffset, b.byteLength).getBigUint64(12) : null;
    if (!this.target.durable) {
      // A never-reopened in-memory store keeps its generation's facts in RAM: the last commit's catalog
      // root and the high-water (an in-memory attachment's commit writes no meta at all — persist.ts
      // stageInMemory), and its free list. Before any commit, and after compaction, the meta of its
      // from-scratch image names the root — the slot holding the PINNED version, not the newest that
      // parses: an image deserialized after a crash can carry a newer slot whose generation the loader
      // rejected (its manifest invalid — validated-cow.md §1) and fell back from, and walking that
      // root would check a version the pin never saw.
      let root = st.storageBudget.lastCatRoot;
      if (root === 0) {
        const pinned = [0, 1]
          .map((s) => parseCommitMeta(blocks[s]!, ps, paging.physicalPages()))
          .find((m): m is CommitMeta => m !== null && m.txid === txid);
        if (pinned === undefined) return null;
        root = pinned.rootPage;
      }
      return {
        rootPage: root,
        rootTag: NO_TAG,
        pageCount: st.pageCount,
        freeHead: 0,
        freeTag: NO_TAG,
        livePages: null,
        protectedPages: new Set(),
        memoryFree: st.freePages.slice(),
        remap: paging.remap(),
      };
    }
    // The slot holding the pinned generation: the first of the slots carrying its txid whose meta
    // verifies, as open selects (both slots carry it after a from-scratch write).
    const holders = [0, 1].filter((s) => rawTxid(blocks[s]!) === txid);
    const physical = paging.physicalPages();
    const trusted = paging.trustsMeta();
    let slot = holders.find((s) => parseCommitMeta(blocks[s]!, ps, physical) !== null);
    let meta: CommitMeta | null =
      slot === undefined ? null : parseCommitMeta(blocks[slot]!, ps, physical);
    if (meta === null) {
      slot = holders[0] ?? Number(txid & 1n);
      if (!trusted)
        this.add("meta_invalid", null, slot, null, `meta slot ${slot} no longer verifies`);
      if (holders.length === 0) return null;
      // Follow the generation the handle pinned from the slot's fields as written.
      const patched = blocks[slot]!.slice();
      new DataView(patched.buffer).setUint32(32, metaChecksum(patched), false);
      meta = parseCommitMeta(patched, ps, 0xffff_ffff);
      if (meta === null) return null;
    }
    const block = blocks[slot!]!;
    // The stamp window, as recovery takes it (manifest-crc32.md §2.1): the other slot holds the
    // generation's durability floor when it is older. A later commit only ever writes a newer txid
    // there, so an older one is still the floor; a newer one (or a slot that does not parse) leaves the
    // floor unknown, and the CRC-32 is the only check.
    const sibling = parseCommitMeta(blocks[slot! ^ 1]!, ps, physical);
    const stamps =
      sibling !== null && sibling.txid < meta.txid
        ? { floor: sibling.txid, newest: meta.txid }
        : NO_STAMP_WINDOW;
    const protectedPages = yield* this.manifest(meta, slot!, block, !trusted, stamps);
    // The key block (§3.1), on the owner only: a page client's reads of pages 2–3 are answered with the
    // owner's held copy. A handle runs one operation at a time, and a credential change writes both
    // pages and adopts its new copy within one, so the pair read here is before or after a change.
    const codec = paging.codec();
    if (codec !== null && !trusted) {
      const page2 = yield* paging.readPageSteps(2);
      const page3 = yield* paging.readPageSteps(3);
      const page = keyBlockMismatch(page2, page3, codec.keyBlock);
      if (page !== null)
        this.add(
          "key_block_mismatch",
          null,
          page,
          null,
          `the key-block copy at page ${page} is not the copy this owner holds`,
        );
    }
    return {
      rootPage: meta.rootPage,
      rootTag: meta.rootTag,
      pageCount: meta.pageCount,
      freeHead: meta.freeListHead,
      freeTag: meta.freeListTag,
      livePages: meta.livePages,
      protectedPages,
      memoryFree: null,
      remap: meta.remap,
    };
  }

  // manifest re-reads the generation's commit manifest (validated-cow.md §1): each listed page and
  // each manifest-overflow page must carry its recorded identity. It returns the pages the generation
  // depends on (listed and overflow pages), which the free list must not name.
  private *manifest(
    meta: CommitMeta,
    slot: number,
    block: Uint8Array,
    report: boolean,
    stamps: StampWindow,
  ): Steps<Set<number>> {
    const deps = new Set<number>();
    if (meta.dirtyCount === 0) return deps;
    const paging = this.paging;
    const ps = paging.pageSize();
    const encrypted = meta.suite !== 0;
    const first = encrypted ? 4 : 2;
    const entries = meta.inline.slice();
    const chain: { index: number; bytes: Uint8Array }[] = [];
    let next = meta.overflowHead;
    let chainChecksum = 0n;
    const width = ENTRY_SIZE; // manifest-crc32.md §2: 8-byte entries, a CRC-32 chain digest
    const capacity = manifestOverflowCapacity(ps);
    let chainOk = true;
    for (let ordinal = 0; ordinal < meta.overflowCount; ordinal++) {
      if (next < first || next >= meta.pageCount || deps.has(next)) {
        if (report)
          this.add(
            "manifest_page_mismatch",
            null,
            next,
            null,
            "manifest chain leaves the body range",
          );
        chainOk = false;
        break;
      }
      yield* this.poll();
      const index = next;
      deps.add(index);
      const bytes = yield* paging.readPageSteps(index);
      chain.push({ index, bytes });
      const dv = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      const count = dv.getUint32(4, false);
      if (
        bytes[0] !== 8 ||
        dv.getUint32(12, false) !== pageChecksum(bytes) ||
        dv.getBigUint64(16, false) !== meta.txid ||
        dv.getUint32(24, false) !== ordinal ||
        count > capacity
      ) {
        if (report)
          this.add("manifest_page_mismatch", null, index, null, "manifest page does not verify");
        chainOk = false;
        break;
      }
      for (let i = 0; i < count; i++) entries.push(getEntry(dv, 32 + i * width));
      chainChecksum = chainUpdate(chainChecksum, index, bytes);
      next = dv.getUint32(8, false);
    }
    if (chainOk && chainChecksum !== meta.chainChecksum && report) {
      this.add(
        "manifest_page_mismatch",
        null,
        meta.overflowHead,
        null,
        "manifest chain digest differs",
      );
    }
    if (chainOk && report && encrypted) {
      const codec = paging.codec();
      if (codec !== null) {
        try {
          yield* codec.verifyMetaSteps(slot, block, chain);
        } catch (e) {
          if (fatal(e)) throw e;
          this.add("meta_invalid", null, slot, null, message(e));
        }
      }
    }
    for (const entry of entries) {
      deps.add(entry.index);
      if (!report) continue;
      if (entry.index < first || entry.index >= meta.pageCount) {
        this.add(
          "manifest_page_mismatch",
          null,
          entry.index,
          null,
          "listed page outside the body range",
        );
        continue;
      }
      yield* this.poll();
      const bytes = yield* paging.readPageSteps(entry.index);
      const dv = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      if (
        pageDigest(bytes, encrypted) !== entry.checksum ||
        (!encrypted &&
          (bytes[0]! < 1 ||
            bytes[0]! > 7 ||
            pageChecksum(bytes) !== dv.getUint32(12, false) ||
            !stampInWindow(dv.getUint16(2, false), stamps)))
      ) {
        this.add(
          "manifest_page_mismatch",
          null,
          entry.index,
          null,
          `page ${entry.index} no longer carries its recorded identity`,
        );
      }
    }
    return deps;
  }

  // catalog checks the generation's catalog (§3.1): it walks the catalog tree, reaching its pages
  // first (§3.2), and compares the stored entries with the encoding of the snapshot's catalog. The
  // walk then continues from the snapshot's catalog.
  private *catalog(gen: Generation): Steps<void> {
    const stored: CatEntry[] = [];
    if (gen.rootPage !== 0) {
      let rowFailed = false;
      let malformed = false;
      const rows = this.rows;
      let readable: boolean;
      this.catalogWalk = true;
      try {
        readable = yield* this.btree(
          "",
          { page: gen.rootPage, tag: gen.rootTag },
          CAT_COL_TYPES,
          function* (this: Checker, page: number, leaf: LeafView, i: number): Steps<void> {
            const row = yield* this.values("", CAT_COL_TYPES, () => "body", page, leaf, i);
            const v = row?.[0];
            if (row === null) rowFailed = true;
            else if (v === undefined || !isByteaValue(v)) malformed = true;
            else stored.push({ key: leaf.keys[i]!.slice(), body: v.body });
          }.bind(this),
        );
      } finally {
        this.catalogWalk = false;
      }
      this.rows = rows; // catalog entries are not table rows
      if (!readable || rowFailed) {
        this.damaged = true;
        return;
      }
      if (malformed) {
        this.damaged = true;
        this.add(
          "catalog_page_corrupt",
          null,
          gen.rootPage,
          null,
          "a catalog tree entry is not a byte string",
        );
        return;
      }
    }
    for (const e of stored) {
      if (e.key[0] !== CAT_GROUP_STATE) continue;
      try {
        decodeCatState(e.body!, this.tagLen);
      } catch (err) {
        if (fatal(err)) throw err;
        this.damaged = true;
        this.add("catalog_page_corrupt", null, gen.rootPage, null, message(err));
        return;
      }
    }
    let expected: CatEntry[];
    try {
      expected = catalogImageEntries(this.target.snap, this.cap);
    } catch (e) {
      if (fatal(e)) throw e;
      this.add("catalog_mismatch", null, gen.rootPage, null, message(e));
      return;
    }
    if (catDiff(stored, expected).ops.length !== 0) {
      this.add(
        "catalog_mismatch",
        null,
        gen.rootPage,
        null,
        "the stored catalog tree is not the encoding of the catalog",
      );
    }
  }

  private sequences(): void {
    for (const s of this.target.snap.sequencesSorted()) {
      if (s.lastValue >= s.minValue && s.lastValue <= s.maxValue) continue;
      this.add(
        "sequence_out_of_range",
        s.name,
        null,
        null,
        `value ${s.lastValue} outside [${s.minValue}, ${s.maxValue}]`,
      );
    }
  }

  // --- trees and pages (§3.2) ---

  private *table(name: string): Steps<void> {
    const snap = this.target.snap;
    const table = snap.tables.get(name)!;
    const store = snap.stores.get(name)!;
    const colTypes = store.columnTypes();
    const colls: (Collation | null)[] = table.columns.map((c) =>
      c.collation !== null ? (snap.resolveCollation(c.collation) ?? null) : null,
    );
    let walked = 0;
    let rowFailed = false;
    const readable = yield* this.btree(
      name,
      treeRef(store.treeRoot()),
      colTypes,
      function* (this: Checker, page: number, leaf: LeafView, i: number): Steps<void> {
        walked++;
        if (!(yield* this.row(name, table.pk, colTypes, colls, page, leaf, i))) rowFailed = true;
      }.bind(this),
    );
    const tableReadable = readable && !rowFailed;
    this.tableReadable.set(name, tableReadable);
    const count = store.count();
    if (tableReadable && count !== null && count !== BigInt(walked)) {
      this.add(
        "row_count_mismatch",
        name,
        null,
        null,
        `catalog records ${count} rows, the tree holds ${walked}`,
      );
    }
    if (!tableReadable) this.damaged = true;
    const indexes = [...table.indexes].sort((a, b) => compareTextC(a.name, b.name));
    for (const def of indexes) {
      const before = this.findings.length;
      let entries = 0;
      let indexReadable: boolean;
      const ops = def.kind === "gist" ? gistOpclasses(table, def) : [];
      if (def.kind === "gist") {
        const walk = yield* this.gist(def.name, snap.gistRoots.get(def.name) ?? NO_TREE_REF, ops);
        indexReadable = walk.readable;
        entries = walk.entries;
      } else {
        this.ginPostings = 0;
        indexReadable = yield* this.btree(
          def.name,
          treeRef(snap.indexStore(def.name).treeRoot()),
          [],
          (): undefined => {
            entries++;
          },
          def.kind === "gin",
        );
        if (def.kind === "gin") entries = this.ginPostings;
      }
      if (!indexReadable) this.damaged = true;
      this.indexClean.set(def.name, indexReadable && this.findings.length === before);
      if (this.level !== "full") continue;
      // §3.5: the definition's own skips first, decided before any row is read.
      const resolved = this.resolveForCheck(table, def);
      if (typeof resolved === "string") {
        this.skipped.push({ object: def.name, reason: resolved });
        continue;
      }
      const rindex = resolved;
      if (!tableReadable) {
        this.skipped.push({ object: def.name, reason: "table_unreadable" });
        continue;
      }
      // An index whose walk reported anything, even an order or bounds finding, is not checked for
      // agreement: its own lookups cannot be trusted to find what it holds (§5.2).
      if (!indexReadable || this.findings.length !== before) {
        this.skipped.push({ object: def.name, reason: "index_unreadable" });
        continue;
      }
      yield* this.agreement(name, def, rindex, ops, colTypes, colls, entries);
    }
  }

  // resolveForCheck resolves an index for the check, or returns the first of its definition-level
  // skips (§3.5): definitionSkip's, then a failure to resolve, then collationSkip's.
  private resolveForCheck(table: Table, def: IndexDef): ResolvedIndex | IntegritySkipReasonName {
    const reason = this.definitionSkip(def);
    if (reason !== null) return reason;
    // A GiST index over a host type whose opclass this environment does not provide: its entries
    // cannot be derived (host-types.md §9).
    if (def.kind === "gist" && !gistOpsUsable(gistOpclasses(table, def)))
      return "missing_host_type";
    // Nor from a host opclass other than the one that built them (builtin-registration.md §7 step
    // 7c).
    if (verifyOpclassDeps(table, def) !== null) return "missing_host_type";
    // Nor can a key over a custom-key host type whose key code is not registered (host-types.md
    // §2.3, §9).
    for (const ci of indexColumnOrdinals(def) ?? []) {
      const col = table.columns[ci];
      if (col !== undefined && typeCustomKeyUnavailable(col.type)) return "missing_host_type";
    }
    let rindex: ResolvedIndex;
    try {
      rindex = this.target.storage.resolveIndex(table, def);
    } catch (e) {
      return resolveSkip(e);
    }
    return this.collationSkip(table, rindex) ? "missing_loaded_data" : rindex;
  }

  // definitionSkip is the first of the definition-level skips (§3.5) that applies to an index, decided
  // from its definition and the handle's environment alone: a stored expression this binary cannot
  // parse; a host function the environment does not register at the component and version the index
  // pinned; a time zone the index pinned that is not loaded or is at another version. Collations are
  // collationSkip's, after the index resolves.
  private definitionSkip(def: IndexDef): IntegritySkipReasonName | null {
    if (indexUnparsed(def)) return "unparsable_definition";
    const env = this.target.storage.environment;
    if (this.hostDepsMissing(def.hostDeps)) return "missing_host_function";
    try {
      verifyIndexTimezoneDeps(def.timezoneDeps, env);
    } catch (e) {
      if (e instanceof EngineError && e.code() === "XX002") return "missing_loaded_data";
      throw e;
    }
    return null;
  }

  // reachesStaleDomainCheck reports whether col's type reaches a domain one of whose checks records a
  // host function this environment no longer registers at that signature, component and version.
  private reachesStaleDomainCheck(col: Column): boolean {
    const snap = this.target.snap;
    const du = col.domain ?? null;
    for (const d of snap.domains.values()) {
      for (const c of d.checks) {
        if (!this.hostDepsMissing(c.hostDeps)) continue;
        const direct = du !== null && !du.element && domainReaches(snap, du.name, d.name);
        if (direct || declContainsDomain(snap, col.type, du, d.name, 0)) return true;
      }
    }
    return false;
  }

  // hostDepsMissing reports whether a pinned host-function dependency is not registered by the
  // environment at its signature, component, and version (§3.5).
  private hostDepsMissing(deps: HostFuncDep[] | undefined): boolean {
    const registered = this.target.storage.environment.hostFunctions()?.entries() ?? [];
    return (deps ?? []).some(
      (dep) =>
        !registered.some(
          (hf) =>
            hf.scalar() &&
            depSigMatches(dep, hf) &&
            hf.componentId === dep.componentId &&
            hf.semanticVersion === dep.semanticVersion,
        ),
    );
  }

  // collationUnavailable reports whether a column collation is not loaded, or is loaded at a version
  // other than the catalog's pin (§3.5). C (no collation) is always available.
  private collationUnavailable(name: string | null | undefined): boolean {
    return (
      name !== null &&
      name !== undefined &&
      name !== "" &&
      (this.target.snap.collationSkew(name) !== undefined ||
        this.target.storage.environment.collation(name) === undefined)
    );
  }

  // collationSkip reports whether a resolved index depends on a collation the environment does not
  // load, or loads at a version other than the catalog's pin (§3.5): a bare column key's column
  // collation (any index kind), an expression key's derived collation, and the collation of every
  // column an expression key or the partial predicate reads. C (no collation) never counts.
  private collationSkip(table: Table, rindex: ResolvedIndex): boolean {
    const unavailable = (name: string | null | undefined): boolean =>
      this.collationUnavailable(name);
    const refs = (node: unknown): boolean =>
      rexprColumns(node).some((i) => unavailable(table.columns[i]?.collation));
    for (const key of rindex.keys) {
      if (key.kind === "column") {
        if (unavailable(table.columns[key.column]!.collation)) return true;
      } else if (unavailable(key.coll?.name) || refs(key.expr)) return true;
    }
    return rindex.predicate !== undefined && refs(rindex.predicate);
  }

  // agreement checks that an index holds exactly the entries its table derives (§3.4): each row's
  // entries, derived through the write path's own derivation (index-entry keys, the partial predicate
  // as a filter, GIN terms, the GiST leaf bound), are looked up through the index's own lookup, and
  // the entries found must number the index's entry count.
  private *agreement(
    table: string,
    def: IndexDef,
    rindex: ResolvedIndex,
    ops: GistOpclass[],
    colTypes: ColType[],
    colls: (Collation | null)[],
    entries: number,
  ): Steps<void> {
    const snap = this.target.snap;
    const columns = snap.tables.get(table)!.columns;
    const store = snap.stores.get(table)!;
    const ist = def.kind === "gist" ? null : snap.indexStore(def.name);
    const gistRoot = snap.gistRoots.get(def.name) ?? NO_TREE_REF;
    const env = this.target.storage.indexMaintenanceEnv();
    const tagLen = this.tagLen;
    const paging = this.paging;
    const fetch: PageFetch = (p, t) => paging.readBodySteps(p, t);
    let found = 0;
    yield* this.rewalk(
      treeRef(store.treeRoot()),
      colTypes,
      function* (this: Checker, _page: number, leaf: LeafView, i: number): Steps<void> {
        yield* this.poll();
        const key = leaf.keys[i]!;
        const row: Row = new Array(colTypes.length);
        for (let c = 0; c < colTypes.length; c++)
          row[c] = yield* decodeLeafValueSteps(leaf, colTypes, i, c, fetch, tagLen);
        let want: Uint8Array[];
        try {
          want = yield* indexEntryKeysSteps(columns, colTypes, colls, rindex, key, row, env);
        } catch (e) {
          if (evalFatal(e)) throw e;
          this.add("index_entry_error", def.name, null, key, message(e));
          return;
        }
        for (const entry of want) {
          let present: boolean;
          if (def.kind === "gin") present = yield* this.ginHolds(ist!, entry, key);
          else if (def.kind === "gist") present = yield* this.gistHolds(gistRoot, ops, entry);
          else {
            try {
              present = (yield* ist!.getSteps(entry)) !== undefined;
            } catch (e) {
              if (fatal(e)) throw e;
              present = false;
            }
          }
          if (present) found++;
          else this.add("index_entry_missing", def.name, null, key, "no entry for the row");
        }
      }.bind(this),
    );
    if (entries !== found) {
      this.add(
        "index_entry_count_mismatch",
        def.name,
        null,
        null,
        `index holds ${entries} entries, ${found} derive from rows`,
      );
    }
  }

  // ginHolds looks up one derived GIN posting (term ‖ storage key) as the index's own lookup does: the
  // first run at or after term ‖ key within the term's range, decoded with the term's length, holds
  // key. A run that does not decode holds nothing (§3.4).
  private *ginHolds(ist: TableStore, entry: Uint8Array, key: Uint8Array): Steps<boolean> {
    const term = entry.subarray(0, entry.length - key.length);
    try {
      const run = yield* ginRunAtOrAfterSteps(ist, term, key);
      if (run === null) return false;
      return ginDecodeRun(term.length, run).some((k) => compareBytes(k, key) === 0);
    } catch (e) {
      if (fatal(e)) throw e;
      return false;
    }
  }

  // gistHolds looks up one derived GiST leaf entry (bound ‖ storage key): it descends into every child
  // whose bound contains the derived bound, and the entry is present when a leaf holds the identical
  // bound bytes with that storage key (§3.4).
  private *gistHolds(root: TreeRef, ops: GistOpclass[], entry: Uint8Array): Steps<boolean> {
    if (root.page === 0) return false;
    try {
      const want = gistSplitLeafKey(ops, entry);
      const stack: TreeRef[] = [root];
      while (stack.length > 0) {
        const ref = stack.pop()!;
        const node = parseGistNode(yield* this.readPage(ref.page, ref.tag), this.tagLen, ops);
        if (node === null) continue;
        for (const it of node.items) {
          if (node.leaf) {
            if (
              compareBytes(it.raw, want.boundBytes) === 0 &&
              compareBytes(it.skey!, want.skey) === 0
            )
              return true;
          } else if (gistBoundContains(it.bound, want.bound)) {
            stack.push(it.child!);
          }
        }
      }
      return false;
    } catch (e) {
      if (fatal(e)) throw e;
      return false;
    }
  }

  // row decodes one table record (§3.2): each value as its column's type, an out-of-line value's
  // chain reached and verified, then the storage key against the primary-key encoding. It returns
  // false when a value did not decode (the table is then unreadable).
  private *row(
    table: string,
    pk: number[],
    colTypes: ColType[],
    colls: (Collation | null)[],
    page: number,
    leaf: LeafView,
    i: number,
  ): Steps<boolean> {
    const columns = this.target.snap.tables.get(table)!.columns;
    const column = (c: number): string => `${columns[c]?.name ?? c}`;
    const row = yield* this.values(table, colTypes, column, page, leaf, i);
    if (row === null) return false;
    const key = leaf.keys[i]!;
    if (pk.length > 0) {
      let want: Uint8Array | null;
      try {
        want = encodePkKey(colTypes, pk, colls, row);
      } catch (e) {
        if (fatal(e)) throw e;
        want = null;
      }
      if (want === null || compareBytes(want, key) !== 0) {
        this.add(
          "row_key_not_primary_key",
          table,
          page,
          key,
          "stored key is not the row's primary-key encoding",
        );
      }
    }
    return true;
  }

  // values decodes every value of record i of a leaf of object's tree, following its overflow chains
  // and reaching their pages; column names a column for a finding. null when a value finding stopped
  // the record.
  private *values(
    object: string,
    colTypes: ColType[],
    column: (c: number) => string,
    page: number,
    leaf: LeafView,
    i: number,
  ): Steps<Row | null> {
    this.rows++;
    yield* this.poll();
    const key = leaf.keys[i]!;
    const row: Row = new Array(colTypes.length);
    const paging = this.paging;
    const self = this;
    const fetch: PageFetch = function* (p, t) {
      if (!self.inRange(p)) throw new Reach("page_out_of_range", p);
      if (self.isReached(p)) throw new Reach("page_reached_twice", p);
      self.mark(p);
      yield* self.poll();
      return yield* paging.readBodySteps(p, t);
    };
    for (let c = 0; c < colTypes.length; c++) {
      const tag = leafValueTag(leaf, colTypes, i, c);
      try {
        row[c] = yield* decodeLeafValueSteps(leaf, colTypes, i, c, fetch, this.tagLen);
      } catch (e) {
        const name = `column ${column(c)}`;
        if (e instanceof Reach) {
          this.add(e.kind, object, e.page, key, `${name}: page ${e.page}`);
          return null;
        }
        if (fatal(e)) throw e;
        this.add(
          isExternalTag(tag) ? "overflow_chain_corrupt" : "value_undecodable",
          object,
          page,
          key,
          `${name}: ${message(e)}`,
        );
        return null;
      }
    }
    return row;
  }

  // btree walks one B+tree depth-first in child order (format.md *Interior node*): page reach and
  // verification, node types, uniform leaf depth, strict key order within a node, and every key within
  // the bounds its parent's separators give it. Each leaf record goes to visit in key order. The walk
  // keeps one root-to-leaf path. It returns false when part of the tree could not be read (§5.2).
  private *btree(
    object: string,
    root: TreeRef,
    colTypes: ColType[],
    visit: Visit,
    gin = false,
  ): Steps<boolean> {
    if (root.page === 0) return true;
    let readable = true;
    let leafDepth: number | null = null;
    const stack: Frame[] = [];
    let next: Pending | null = { page: root.page, tag: root.tag, depth: 0, lo: null, hi: null };
    while (next !== null) {
      const node = next;
      next = null;
      if (!this.reach(object, node.page)) readable = false;
      else if (node.depth >= INTEGRITY_MAX_TREE_DEPTH) {
        // Deeper than any tree the engine writes: misdirected pointers. Reached, not read (§5.2).
        readable = false;
        this.add(
          "page_corrupt",
          object,
          node.page,
          null,
          `tree deeper than ${INTEGRITY_MAX_TREE_DEPTH}`,
        );
      } else {
        let pg: ReturnType<typeof parsePage> | null = null;
        try {
          pg = yield* this.readPage(node.page, node.tag);
        } catch (e) {
          if (fatal(e)) throw e;
          readable = false;
          this.add("page_corrupt", object, node.page, null, message(e));
        }
        if (pg !== null && pg.pageType === PAGE_TYPE_INTERIOR) {
          let parsed: { children: TreeRef[]; seps: Uint8Array[] } | null = null;
          try {
            parsed = parseInterior(pg.payload, pg.itemCount, this.tagLen);
            // The generation's remap entries redirect this page's slots; one naming a slot past its
            // item count is corruption of this page.
            this.remap.resolve(node.page, parsed.children);
          } catch (e) {
            if (fatal(e)) throw e;
            readable = false;
            this.add("page_corrupt", object, node.page, null, message(e));
          }
          if (parsed !== null) {
            this.checkKeys(object, node.page, parsed.seps, node.lo, node.hi);
            stack.push({ ...parsed, i: 0, depth: node.depth, lo: node.lo, hi: node.hi });
          }
        } else if (pg !== null && pg.pageType === PAGE_TYPE_LEAF) {
          leafDepth ??= node.depth;
          if (node.depth !== leafDepth) {
            this.add(
              "tree_depth_uneven",
              object,
              node.page,
              null,
              `leaf at depth ${node.depth}, others at ${leafDepth}`,
            );
          }
          let leaf: LeafView | null = null;
          try {
            leaf = parseLeafView(pg.payload, pg.itemCount, colTypes);
          } catch (e) {
            if (fatal(e)) throw e;
            readable = false;
            this.add("page_corrupt", object, node.page, null, message(e));
          }
          if (leaf !== null) {
            this.checkKeys(object, node.page, leaf.keys, node.lo, node.hi);
            // The catalog tree is compared entry for entry instead (§3.1).
            if (!this.catalogWalk && !leafCanonical(leaf, colTypes)) {
              this.add(
                "leaf_not_canonical",
                object,
                node.page,
                null,
                "the leaf is not the writer's encoding of its keys and values",
              );
            }
            if (gin) {
              // A GIN tree's records are posting runs, counted from their tails (§3.2); the first run
              // that does not parse makes the leaf unreadable.
              let postings = 0;
              try {
                for (const k of leaf.keys) postings += ginRunPostings(k);
                this.ginPostings += postings;
              } catch (e) {
                if (fatal(e)) throw e;
                readable = false;
                this.add("page_corrupt", object, node.page, null, message(e));
                leaf = null;
              }
            }
          }
          if (leaf !== null) {
            for (let i = 0; i < leaf.n; i++) {
              const steps = visit(node.page, leaf, i);
              if (steps !== undefined) yield* steps;
            }
          }
        } else if (pg !== null) {
          readable = false;
          this.add(
            "page_type_wrong",
            object,
            node.page,
            null,
            `page type ${pg.pageType} in a B-tree`,
          );
        }
      }
      next = nextChild(stack);
    }
    return readable;
  }

  // rewalk visits a readable table's records again, in key order, for index agreement: no reach,
  // no findings (the structural walk already read every page of it).
  private *rewalk(root: TreeRef, colTypes: ColType[], visit: Visit): Steps<void> {
    if (root.page === 0) return;
    const stack: Frame[] = [];
    let next: Pending | null = { page: root.page, tag: root.tag, depth: 0, lo: null, hi: null };
    while (next !== null) {
      const pg = yield* this.readPage(next.page, next.tag);
      if (pg.pageType === PAGE_TYPE_INTERIOR) {
        const parsed = parseInterior(pg.payload, pg.itemCount, this.tagLen);
        this.remap.resolve(next.page, parsed.children); // as the structural walk resolved it
        stack.push({ ...parsed, i: 0, depth: next.depth, lo: null, hi: null });
      } else {
        const leaf = parseLeafView(pg.payload, pg.itemCount, colTypes);
        for (let i = 0; i < leaf.n; i++) {
          const steps = visit(next.page, leaf, i);
          if (steps !== undefined) yield* steps;
        }
      }
      next = nextChild(stack);
    }
  }

  // checkKeys reports at most one keys_unordered and one separator_violation per page.
  private checkKeys(
    object: string,
    page: number,
    keys: Uint8Array[],
    lo: Uint8Array | null,
    hi: Uint8Array | null,
  ): void {
    for (let i = 1; i < keys.length; i++) {
      if (compareBytes(keys[i - 1]!, keys[i]!) >= 0) {
        this.add("keys_unordered", object, page, null, "keys do not ascend strictly");
        break;
      }
    }
    for (const k of keys) {
      if ((lo !== null && compareBytes(k, lo) < 0) || (hi !== null && compareBytes(k, hi) >= 0)) {
        this.add(
          "separator_violation",
          object,
          page,
          null,
          "a key lies outside the bounds its parent gives it",
        );
        return;
      }
    }
  }

  // gist walks a GiST R-tree (gist.md §4.1) for page reach and verification, node types, uniform leaf
  // depth, every bound decoding under the index's opclasses, and each interior entry's bound containing
  // every bound in the child it names (§3.2). It returns whether the tree was readable and its leaf
  // entry count.
  private *gist(
    object: string,
    root: TreeRef,
    ops: GistOpclass[],
  ): Steps<{ readable: boolean; entries: number }> {
    if (root.page === 0) return { readable: true, entries: 0 };
    let readable = true;
    let entries = 0;
    let leafDepth: number | null = null;
    const stack: { items: GistItem[]; i: number; depth: number }[] = [];
    let next: { page: number; tag: Uint8Array; depth: number; parent: GistBound[] | null } | null =
      { page: root.page, tag: root.tag, depth: 0, parent: null };
    while (next !== null) {
      const node = next;
      next = null;
      if (!this.reach(object, node.page)) readable = false;
      else if (node.depth >= INTEGRITY_MAX_TREE_DEPTH) {
        // Deeper than any tree the engine writes: misdirected pointers. Reached, not read (§5.2).
        readable = false;
        this.add(
          "page_corrupt",
          object,
          node.page,
          null,
          `tree deeper than ${INTEGRITY_MAX_TREE_DEPTH}`,
        );
      } else {
        let pg: ReturnType<typeof parsePage> | null = null;
        let parsed: GistNode | null = null;
        try {
          pg = yield* this.readPage(node.page, node.tag);
          parsed = parseGistNode(pg, this.tagLen, ops);
        } catch (e) {
          if (fatal(e)) throw e;
          readable = false;
          pg = null;
          this.add("page_corrupt", object, node.page, null, message(e));
        }
        if (pg !== null && parsed === null) {
          readable = false;
          this.add(
            "page_type_wrong",
            object,
            node.page,
            null,
            `page type ${pg.pageType} in a GiST tree`,
          );
        } else if (parsed !== null) {
          if (parsed.leaf) {
            leafDepth ??= node.depth;
            if (node.depth !== leafDepth) {
              this.add(
                "tree_depth_uneven",
                object,
                node.page,
                null,
                `leaf at depth ${node.depth}, others at ${leafDepth}`,
              );
            }
          }
          const parent = node.parent;
          if (parent !== null && !parsed.items.every((it) => gistBoundContains(parent, it.bound))) {
            this.add(
              "gist_bounds_violation",
              object,
              node.page,
              null,
              "a bound lies outside its parent's bound for this page",
            );
          }
          if (parsed.leaf) entries += parsed.items.length;
          else stack.push({ items: parsed.items, i: 0, depth: node.depth });
        }
      }
      while (stack.length > 0) {
        const top = stack[stack.length - 1]!;
        if (top.i < top.items.length) {
          const it = top.items[top.i++]!;
          next = {
            page: it.child!.page,
            tag: it.child!.tag,
            depth: top.depth + 1,
            parent: it.bound,
          };
          break;
        }
        stack.pop();
      }
    }
    return { readable, entries };
  }

  // --- constraints (§3.4) ---

  // tableConstraints re-checks one table's declared constraints against its stored rows (§3.4, stage
  // 3 of §4): the column pass, then every named constraint in name byte order, ties by kind (CHECK,
  // then unique index, then foreign key, then EXCLUDE). A table whose tree was unreadable skips every
  // one of them.
  private *tableConstraints(name: string): Steps<void> {
    const snap = this.target.snap;
    const table = snap.tables.get(name)!;
    const named: Named[] = [
      ...table.checks.map((c): Named => ({ name: c.name, kind: 0, check: c })),
      ...table.indexes
        .filter((d) => d.unique && d.kind === "btree")
        .map((d): Named => ({ name: d.name, kind: 1, index: d })),
      ...table.fks.map((fk): Named => ({ name: fk.name, kind: 2, fk })),
      ...table.exclusions.map((exc): Named => ({ name: exc.name, kind: 3, exc })),
    ].sort((a, b) => compareTextC(a.name, b.name) || a.kind - b.kind);
    if (!this.tableReadable.get(name)) {
      this.skipped.push({ object: name, reason: "table_unreadable" });
      for (const n of named) this.skipped.push({ object: n.name, reason: "table_unreadable" });
      return;
    }
    yield* this.columnPass(table);
    for (const n of named) {
      if (n.kind === 0) yield* this.checkPass(table, n.check);
      else if (n.kind === 1) yield* this.uniquePass(table, n.index);
      else if (n.kind === 2) yield* this.foreignKeyPass(table, n.fk);
      else yield* this.exclusionPass(table, n.exc);
    }
  }

  // tableRows re-walks a readable table's records in storage-key order, decoding the columns `want`
  // names (every column when null) for visit.
  private *tableRows(
    table: Table,
    want: number[] | null,
    visit: (key: Uint8Array, row: Row) => Steps<void> | undefined,
  ): Steps<void> {
    const store = this.target.snap.stores.get(table.name)!;
    const colTypes = store.columnTypes();
    const tagLen = this.tagLen;
    const paging = this.paging;
    const fetch: PageFetch = (p, t) => paging.readBodySteps(p, t);
    const cols = want ?? colTypes.map((_, c) => c);
    yield* this.rewalk(
      treeRef(store.treeRoot()),
      colTypes,
      function* (this: Checker, _page: number, leaf: LeafView, i: number): Steps<void> {
        yield* this.poll();
        const row: Row = new Array(colTypes.length);
        for (const c of cols)
          row[c] = yield* decodeLeafValueSteps(leaf, colTypes, i, c, fetch, tagLen);
        const steps = visit(leaf.keys[i]!, row);
        if (steps !== undefined) yield* steps;
      }.bind(this),
    );
  }

  // columnPass reports, per row and column in ordinal order, at most one finding per column value, the
  // first that applies (§3.4): a NULL in a NOT NULL or primary-key column, or in a composite field
  // declared NOT NULL at any depth (not_null_violation); a value its column's write-time typmod
  // coercion would raise on or change (typmod_violation) — a scalar against its column's typmod, and
  // inside an array or a composite each element or field against its own; and a value its column's
  // domain check plan rejects (domain_violation) or raises on (domain_check_error).
  private *columnPass(table: Table): Steps<void> {
    const colTypes = this.target.snap.stores.get(table.name)!.columnTypes();
    const pk = new Set(table.pk);
    const storage = this.target.storage;
    // Each column's domain plan, built before any row is read; a plan this environment cannot build is
    // the column's skip (§3.5).
    const plans: (DomainPlan | null)[] = table.columns.map((col) => {
      if (col.generated && col.generatedVirtual === true) return null;
      try {
        return storage.columnDomainPlan(col);
      } catch (e) {
        let reason = resolveSkip(e);
        // XX002 is a stale collation, or a host function a domain check of the column's type
        // recorded at another component or version (builtin-registration.md §7 step 7a).
        if (reason === "missing_loaded_data" && this.reachesStaleDomainCheck(col)) {
          reason = "missing_host_function";
        }
        this.skipped.push({ object: `${table.name}.${col.name}`, reason });
        return null;
      }
    });
    yield* this.tableRows(table, null, (key, row): undefined => {
      for (let c = 0; c < table.columns.length; c++) {
        const col = table.columns[c]!;
        // A virtual generated column's slot is never read (generated-columns.md §9).
        if (col.generated && col.generatedVirtual === true) continue;
        const v = row[c]!;
        const ct = colTypes[c]!;
        if (v.kind === "null" && (col.notNull || col.primaryKey || pk.has(c))) {
          this.add("not_null_violation", table.name, null, key, `column ${col.name} is NULL`);
        } else if (!valueNotNullHolds(ct, v)) {
          this.add(
            "not_null_violation",
            table.name,
            null,
            key,
            `column ${col.name} holds NULL in a NOT NULL field`,
          );
        } else if (v.kind !== "null" && typmodViolated(col, ct, v)) {
          this.add(
            "typmod_violation",
            table.name,
            null,
            key,
            `column ${col.name} does not fit its typmod`,
          );
        } else if (plans[c] !== null) {
          // Each value's checks have a write's scalar allowance and their own statement and
          // transaction clocks, as one autocommit INSERT would (entropy.md §1, §5).
          storage.session.resetStandaloneRng();
          try {
            storage.applyDomainPlan(plans[c]!, v, storage.indexMaintenanceEnv(), new Meter());
          } catch (e) {
            if (evalFatal(e)) throw e;
            const err = e as EngineError;
            if (err.code() === "23502" || err.code() === "23514")
              this.add(
                "domain_violation",
                table.name,
                null,
                key,
                `column ${col.name}: ${err.message}`,
              );
            else
              this.add(
                "domain_check_error",
                table.name,
                null,
                key,
                `column ${col.name}: ${err.code()}: ${err.message}`,
              );
          }
        }
      }
    });
  }

  // checkPass evaluates a CHECK constraint against every row as a write does (constraints.md §4):
  // FALSE is check_violation, an error check_error. The definition-level skips come first (§3.5).
  private *checkPass(table: Table, c: CheckConstraint): Steps<void> {
    let reason: IntegritySkipReasonName | null = null;
    let node: RExpr | null = null;
    if (c.unparsed) reason = "unparsable_definition";
    else if (this.hostDepsMissing(c.hostDeps)) reason = "missing_host_function";
    else {
      try {
        node = this.target.storage.resolveCheck(table, c);
      } catch (e) {
        reason = resolveSkip(e);
      }
      if (
        node !== null &&
        rexprColumns(node).some((i) => this.collationUnavailable(table.columns[i]?.collation))
      )
        reason = "missing_loaded_data";
    }
    if (reason !== null) {
      this.skipped.push({ object: c.name, reason });
      return;
    }
    const env = this.target.storage.indexMaintenanceEnv();
    const self = this;
    yield* this.tableRows(table, null, function* (key, row) {
      let v: Value;
      try {
        // Unmetered, with a fresh scalar allowance per row.
        v = yield* evalExprSteps(node!, row, env, new Meter());
      } catch (e) {
        if (evalFatal(e)) throw e;
        self.add("check_error", c.name, null, key, message(e));
        return;
      }
      if (v.kind === "bool" && !v.value)
        self.add("check_violation", c.name, null, key, "the row fails the check");
    });
  }

  // uniquePass reads a unique B-tree index's entries in order and reports each whose key prefix (the
  // entry before its storage key) equals the previous entry's with no NULL element: jed's NULLs are
  // always distinct (§3.4). It keeps one prefix, never the index.
  private *uniquePass(table: Table, def: IndexDef): Steps<void> {
    const elems = this.uniqueElements(table, def);
    if (typeof elems === "string") {
      this.skipped.push({ object: def.name, reason: elems });
      return;
    }
    if (!this.indexClean.get(def.name)) {
      this.skipped.push({ object: def.name, reason: "index_unreadable" });
      return;
    }
    let prev: Uint8Array | null = null;
    yield* this.rewalk(
      treeRef(this.target.snap.indexStore(def.name).treeRoot()),
      [],
      function* (this: Checker, _page: number, leaf: LeafView, i: number): Steps<void> {
        yield* this.poll();
        const entry = leaf.keys[i]!;
        const split = splitIndexEntry(entry, elems);
        if (split === null) {
          // Unreachable for an index whose walk was clean and whose entries derive from rows; an
          // entry that does not split starts a new run.
          prev = null;
          return;
        }
        const prefix = entry.subarray(0, split.prefixLen);
        if (!split.hasNull && prev !== null && compareBytes(prefix, prev) === 0) {
          this.add(
            "unique_violation",
            def.name,
            null,
            entry.subarray(split.prefixLen),
            "the key repeats the previous entry's",
          );
        }
        prev = split.hasNull ? null : prefix.slice();
      }.bind(this),
    );
  }

  // uniqueElements is each key element's type, key form, and order, which split an entry into its key
  // prefix and storage key. An expression key's type needs the index resolved; a failure to resolve is
  // its skip reason (§3.5). A column key needs nothing evaluated, so it never skips here.
  private uniqueElements(table: Table, def: IndexDef): KeyElem[] | IntegritySkipReasonName {
    const snap = this.target.snap;
    const colTypes = snap.stores.get(table.name)!.columnTypes();
    let rindex: ResolvedIndex | null = null;
    if (def.keys.some((k) => k.kind !== "column")) {
      try {
        rindex = this.target.storage.resolveIndex(table, def);
      } catch (e) {
        return resolveSkip(e);
      }
    }
    return def.keys.map((k, i): KeyElem => {
      const order = indexKeyOrder(def, i);
      if (k.kind === "column")
        return {
          ct: colTypes[k.column]!,
          collated: table.columns[k.column]!.collation !== null,
          order,
        };
      const rk = rindex!.keys[i]!;
      if (rk.kind === "column")
        return {
          ct: colTypes[rk.column]!,
          collated: table.columns[rk.column]!.collation !== null,
          order,
        };
      return { ct: snap.resolveColType(rk.type), collated: rk.coll !== null, order };
    });
  }

  // foreignKeyPass looks up each referencing row's key in the referenced table as the write path's
  // enforcement does (constraints.md §6.3–§6.4): a point lookup by primary key, or a prefix lookup in
  // the unique index over the referenced columns. MATCH SIMPLE exempts a row with any NULL key column,
  // MATCH FULL one with all NULL, and a MATCH FULL row with some but not all NULL is a violation.
  private *foreignKeyPass(table: Table, fk: ForeignKey): Steps<void> {
    const snap = this.target.snap;
    const parent = snap.tables.get(fk.refTable);
    // The probe encodes under the referenced columns' collations; one this handle cannot use would make
    // every probe miss, so it skips like an index whose collation is not loaded (§3.5).
    if (
      parent !== undefined &&
      fk.refColumns.some((c) => this.collationUnavailable(parent.columns[c]?.collation))
    ) {
      this.skipped.push({ object: fk.name, reason: "missing_loaded_data" });
      return;
    }
    if (parent === undefined || !this.tableReadable.get(fk.refTable)) {
      this.skipped.push({ object: fk.name, reason: "table_unreadable" });
      return;
    }
    // The referenced key, as fkProbe chooses it: the primary key when it is exactly the referenced
    // set, else a unique index over exactly that set.
    const refSet = sortedUnique(fk.refColumns);
    const viaPk = parent.pk.length > 0 && sameSet(sortedUnique(parent.pk), refSet);
    if (!viaPk) {
      const idx = parent.indexes.find((d) => {
        const cols = indexColumnOrdinals(d);
        return d.unique && cols !== null && sameSet(sortedUnique(cols), refSet);
      });
      // A catalog the engine writes always has the index (it cannot be dropped under the key); without
      // one the key cannot be looked up, which is reported as that index being unreadable.
      if (idx === undefined || !this.indexClean.get(idx.name)) {
        this.skipped.push({ object: fk.name, reason: "index_unreadable" });
        return;
      }
    }
    const parentColls: (Collation | null)[] = parent.columns.map((c) =>
      c.collation !== null ? (snap.resolveCollation(c.collation) ?? null) : null,
    );
    const parentStore = snap.stores.get(parent.name)!;
    const self = this;
    yield* this.tableRows(table, fk.columns, function* (key, row) {
      let found: boolean;
      if (fkMatchFullViolated(fk, row)) found = false;
      else {
        const probe = yield* fkProbeSteps(fk, parent, parentColls, row, fk.columns);
        if (probe === null) return; // exempt under its MATCH rule
        if (probe.kind === "absent") found = false;
        else if (probe.kind === "pk")
          found = (yield* parentStore.getSteps(probe.bytes)) !== undefined;
        else
          found =
            (yield* snap.indexStore(probe.index).rangeEntriesSteps(uniqueProbeBound(probe.prefix)))
              .length > 0;
      }
      if (!found) self.add("foreign_key_violation", fk.name, null, key, "no referenced row");
    });
  }

  // exclusionPass re-checks an EXCLUDE constraint (§3.4; gist.md §7): each participating row is
  // probed through the backing index as the write path probes a new row, and reported when the least
  // storage key of a conflicting row other than itself is less than its own, so each conflicting pair
  // is reported once, at its later row. A row whose predicate raises takes no part.
  private *exclusionPass(table: Table, exc: ExclusionConstraint): Steps<void> {
    const def = table.indexes.find((d) => d.name === exc.index);
    if (def === undefined) return;
    const resolved = this.resolveForCheck(table, def);
    if (typeof resolved === "string") {
      this.skipped.push({ object: exc.name, reason: resolved });
      return;
    }
    if (!this.indexClean.get(def.name)) {
      this.skipped.push({ object: exc.name, reason: "index_unreadable" });
      return;
    }
    const snap = this.target.snap;
    const storage = this.target.storage;
    let chk: ExclusionCheck;
    try {
      chk = storage.newExclusionCheck(table, exc, def, resolved, storage.indexMaintenanceEnv());
    } catch (e) {
      // A host operator now missing or stale: the constraint cannot be checked (§7 step 7d).
      if (e instanceof EngineError && e.code() !== "57014") {
        this.skipped.push({ object: exc.name, reason: "missing_host_function" });
        return;
      }
      throw e;
    }
    const colTypes = snap.stores.get(table.name)!.columnTypes();
    const colls: (Collation | null)[] = table.columns.map((c) =>
      c.collation !== null ? (snap.resolveCollation(c.collation) ?? null) : null,
    );
    const indexes = {
      index: (name: string) => snap.indexStore(name),
      gist: (name: string) => snap.gistTreeFor(name),
      row: (k: Uint8Array) => snap.stores.get(table.name)!.getSteps(k),
    };
    const self = this;
    yield* this.tableRows(table, null, function* (key, row) {
      let probe: ExclusionKey | null;
      try {
        probe = yield* storage.exclusionKeySteps(chk, table.columns, colTypes, colls, row);
      } catch (e) {
        if (evalFatal(e)) throw e;
        return;
      }
      if (probe === null) return;
      const own = new Set([key.join(",")]);
      const other = yield* exclusionConflictKeySteps(indexes, chk, probe, own);
      if (other !== null && compareBytes(other, key) < 0)
        self.add(
          "exclusion_violation",
          exc.name,
          null,
          key,
          "the row conflicts with a row of lesser storage key",
        );
    });
  }

  // --- space accounting (§3.3) ---

  // freeList checks the generation's free list and returns how many chain pages it read: first the
  // chain (each page in range, not revisited, not reachable, verifying as a free-list page), then each
  // entry in list order. The entries are read in a second pass over the verified chain, so memory is a
  // bitmap of pages, never the list.
  private *freeList(gen: Generation): Steps<number> {
    const chainSeen = new Uint8Array(Math.ceil(this.pageCount / 8));
    let chain = 0;
    let page = gen.freeHead;
    let tag = gen.freeTag;
    while (page !== 0) {
      if (!this.inRange(page) || (chainSeen[page >> 3]! & (1 << (page & 7))) !== 0) {
        this.add("free_list_corrupt", null, page, null, `free-list chain names page ${page}`);
        break;
      }
      if (this.isReached(page))
        this.add("free_page_live", null, page, null, `free-list page ${page} is reachable`);
      let link: { next: number; nextTag: Uint8Array; content: Uint8Array; count: number };
      try {
        link = yield* this.freeListPage(page, tag);
      } catch (e) {
        if (fatal(e)) throw e;
        this.add("free_list_corrupt", null, page, null, message(e));
        break;
      }
      chainSeen[page >> 3]! |= 1 << (page & 7);
      chain++;
      this.freeChainPages++;
      page = link.next;
      tag = link.nextTag;
    }
    const seen = new Uint8Array(Math.ceil(this.pageCount / 8));
    const entry = (p: number): void => {
      if (!this.inRange(p)) {
        this.add(
          "free_page_out_of_range",
          null,
          p,
          null,
          `free page ${p} outside [${this.first}, ${this.pageCount})`,
        );
      } else if ((seen[p >> 3]! & (1 << (p & 7))) !== 0) {
        this.add("free_page_duplicate", null, p, null, `free page ${p} listed twice`);
      } else {
        seen[p >> 3]! |= 1 << (p & 7);
        if (this.isReached(p))
          this.add("free_page_live", null, p, null, `free page ${p} is reachable`);
        else if (gen.protectedPages.has(p))
          this.add(
            "free_page_manifest_dependency",
            null,
            p,
            null,
            `free page ${p} is a dependency of the generation`,
          );
      }
    };
    if (gen.memoryFree !== null) for (const p of gen.memoryFree) entry(p);
    page = gen.freeHead;
    tag = gen.freeTag;
    for (let n = 0; n < chain; n++) {
      const link = yield* this.freeListPage(page, tag);
      const dv = new DataView(
        link.content.buffer,
        link.content.byteOffset,
        link.content.byteLength,
      );
      for (let i = 0; i < link.count; i++) entry(dv.getUint32(i * 4, false));
      page = link.next;
      tag = link.nextTag;
    }
    return chain;
  }

  // freeListPage reads and verifies one free-list chain page (format.md *Free-list page*).
  private *freeListPage(
    page: number,
    tag: Uint8Array,
  ): Steps<{ next: number; nextTag: Uint8Array; content: Uint8Array; count: number }> {
    const pg = yield* this.readPage(page, tag);
    if (pg.pageType !== PAGE_FREELIST) throw engineError("data_corrupted", "not a free-list page");
    const link = chainPayload(pg, this.tagLen);
    if (pg.itemCount > Math.floor(link.content.length / 4))
      throw engineError("data_corrupted", "invalid free-list count");
    return { ...link, count: pg.itemCount };
  }
}

// INTEGRITY_MAX_TREE_DEPTH caps a walk's depth (root at 0; spec/design/integrity-check.md §5.2): a page
// at this depth or deeper is reached and reported page_corrupt without being read.
const INTEGRITY_MAX_TREE_DEPTH = 256;
const PAGE_GIST_LEAF = 5;
const PAGE_GIST_INTERIOR = 6;
const NO_TREE_REF: TreeRef = { page: 0, tag: NO_TAG };

type Pending = {
  page: number;
  tag: Uint8Array;
  depth: number;
  lo: Uint8Array | null;
  hi: Uint8Array | null;
};
type Frame = {
  children: TreeRef[];
  seps: Uint8Array[];
  i: number;
  depth: number;
  lo: Uint8Array | null;
  hi: Uint8Array | null;
};

// nextChild advances the walk's path to the next unvisited child: child i of an interior holds
// [sep[i−1], sep[i]), the first and last inheriting the interior's own bounds.
function nextChild(stack: Frame[]): Pending | null {
  while (stack.length > 0) {
    const top = stack[stack.length - 1]!;
    if (top.i < top.children.length) {
      const i = top.i++;
      const c = top.children[i]!;
      return {
        page: c.page,
        tag: c.tag,
        depth: top.depth + 1,
        lo: i === 0 ? top.lo : top.seps[i - 1]!,
        hi: i === top.seps.length ? top.hi : top.seps[i]!,
      };
    }
    stack.pop();
  }
  return null;
}

function treeRef(n: { page: number; tag?: Uint8Array } | null): TreeRef {
  return n === null || n.page === 0 ? NO_TREE_REF : { page: n.page, tag: n.tag ?? NO_TAG };
}

// One GiST node entry: its decoded bound, the bound's bytes, and the leaf's storage key or the
// interior's child pointer.
type GistItem = {
  bound: GistBound[];
  raw: Uint8Array;
  skey: Uint8Array | null;
  child: TreeRef | null;
};
type GistNode = { leaf: boolean; items: GistItem[] };

// parseGistNode parses a GiST page's entries (gist.md §4.1), decoding every bound under ops exactly
// (§3.2), or returns null for a page of another type. A malformed entry or bound is data_corrupted.
function parseGistNode(
  pg: ReturnType<typeof parsePage>,
  tagLen: number,
  ops: GistOpclass[],
): GistNode | null {
  const buf = pg.payload;
  let pos = 0;
  const take = (n: number): Uint8Array => {
    if (n > buf.length - pos) throw engineError("data_corrupted", "unexpected end of page data");
    const at = pos;
    pos += n;
    return buf.subarray(at, pos);
  };
  const u16 = (): number => {
    const b = take(2);
    return (b[0]! << 8) | b[1]!;
  };
  const items: GistItem[] = [];
  if (pg.pageType === PAGE_GIST_LEAF) {
    for (let i = 0; i < pg.itemCount; i++) {
      const raw = take(u16());
      const skey = take(u16());
      items.push({ bound: gistDecodeBound(ops, raw), raw, skey, child: null });
    }
    return { leaf: true, items };
  }
  if (pg.pageType !== PAGE_GIST_INTERIOR) return null;
  if (pg.itemCount * (6 + tagLen) > buf.length)
    throw engineError("data_corrupted", "GiST interior item count overruns page");
  for (let i = 0; i < pg.itemCount; i++) {
    const raw = take(u16());
    const p = take(4);
    const page = ((p[0]! << 24) | (p[1]! << 16) | (p[2]! << 8) | p[3]!) >>> 0;
    const tag = tagLen === 0 ? NO_TAG : take(tagLen).slice();
    if (page === 0 && tag.some((b) => b !== 0))
      throw engineError("data_corrupted", "a pointer to no page carries a tag");
    items.push({ bound: gistDecodeBound(ops, raw), raw, skey: null, child: { page, tag } });
  }
  return { leaf: false, items };
}

// gistOpclasses are a GiST index's per-column opclasses (gist.md §5, §6): its key columns in order.
function gistOpclasses(table: Table, def: IndexDef): GistOpclass[] {
  return (indexColumnOrdinals(def) ?? []).map((ci) => gistOpclassFor(table.columns[ci]!.type));
}

// resolveSkip maps a failure to resolve an index for maintenance onto its skip reason (§3.5): XX003 is
// an unparsed definition, 42883 a host function the environment no longer registers, and XX002 data
// (a collation or time zone) the environment does not load at the pinned version. Anything else ends
// the check.
function resolveSkip(e: unknown): IntegritySkipReasonName {
  if (e instanceof EngineError) {
    switch (e.code()) {
      case "XX003":
        return "unparsable_definition";
      case "42883":
        return "missing_host_function";
      case "XX002":
        return "missing_loaded_data";
    }
  }
  throw e;
}

// rexprColumns is the column ordinals a resolved index expression reads: every `column` node anywhere
// in it. An index expression holds no subquery or outer reference, so every column node is the table's.
function rexprColumns(root: unknown): number[] {
  const out: number[] = [];
  const seen = new Set<object>();
  const walk = (v: unknown): void => {
    if (v === null || typeof v !== "object" || ArrayBuffer.isView(v) || seen.has(v)) return;
    seen.add(v);
    if (Array.isArray(v)) {
      for (const x of v) walk(x);
      return;
    }
    const o = v as { kind?: unknown; index?: unknown };
    if (o.kind === "column" && typeof o.index === "number") out.push(o.index);
    for (const x of Object.values(v)) walk(x);
  };
  walk(root);
  return out;
}

// A named constraint object of the constraint pass (§3.4), with its kind's tie-break rank.
type Named =
  | { name: string; kind: 0; check: CheckConstraint }
  | { name: string; kind: 1; index: IndexDef }
  | { name: string; kind: 2; fk: ForeignKey }
  | { name: string; kind: 3; exc: ExclusionConstraint };

// One B-tree key element as an entry splitter reads it: its resolved type, whether a text body is a
// collation sort key, and its sort order (encoding.md §2.16).
type KeyElem = { ct: ColType; collated: boolean; order: KeyOrder };

// splitIndexEntry finds where an ordered index entry's key prefix ends and its storage key begins,
// reading each element's ordered slot (encoding.md §2.16), and whether an element is NULL. null for an
// entry whose slots do not read.
function splitIndexEntry(
  entry: Uint8Array,
  elems: KeyElem[],
): { prefixLen: number; hasNull: boolean } | null {
  let at = 0;
  let hasNull = false;
  for (const e of elems) {
    if (at >= entry.length) return null;
    const tag = entry[at]!;
    if (tag === keyOrderNullTag(e.order)) {
      hasNull = true;
      at++;
      continue;
    }
    if (tag !== keyOrderPresentTag(e.order)) return null;
    const n = keyTypeBodyLen(e.ct, e.collated, entry, at + 1, e.order.desc ? 0xff : 0);
    if (n === null) return null;
    at += 1 + n;
  }
  return at <= entry.length ? { prefixLen: at, hasNull } : null;
}

// valueNotNullHolds reports whether a value of type ct holds no NULL in a composite field declared NOT
// NULL, descending into each field of a non-NULL composite and each element of a non-NULL array as the
// write path's store coercion does (§3.4).
function valueNotNullHolds(ct: ColType, v: Value): boolean {
  if (ct.kind === "array" && v.kind === "array")
    return v.elements.every((e) => valueNotNullHolds(ct.elem, e));
  if (ct.kind === "composite" && v.kind === "composite") {
    return ct.fields.every((f, i) => {
      const fv = v.fields[i];
      if (fv === undefined) return true;
      return fv.kind === "null" ? !f.notNull : valueNotNullHolds(f.type, fv);
    });
  }
  return true;
}

// typmodViolated reports whether a stored non-NULL value of a column would raise, or change its
// stored bytes, under the column's write-time typmod coercion (§3.4): varchar(n), decimal(p, s),
// timestamp(p) / timestamptz(p), an interval qualifier or precision, and a host type's typmod — on a
// scalar, on each element of an array (its element typmod), and on each field of a composite (the
// field's).
function typmodViolated(col: Column, ct: ColType, v: Value): boolean {
  return !valueTypmodHolds(
    ct,
    col.decimal,
    col.varcharLen,
    col.temporal,
    hostTypmodOf(col.type),
    v,
    col.name,
  );
}

// valueTypmodHolds is typmodViolated's negation over one value of type ct with the given typmod,
// descending into array elements and composite fields; a NULL holds (a NOT NULL field is not this
// check's).
function valueTypmodHolds(
  ct: ColType,
  decimal: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
  hostTypmod: number | null,
  v: Value,
  name: string,
): boolean {
  if (v.kind === "null") return true;
  if (ct.kind === "array" && v.kind === "array") {
    return v.elements.every((e) =>
      valueTypmodHolds(ct.elem, decimal, varcharLen, temporal, hostTypmod, e, name),
    );
  }
  if (ct.kind === "composite" && v.kind === "composite") {
    return ct.fields.every((f, i) => {
      const fv = v.fields[i];
      return (
        fv === undefined ||
        valueTypmodHolds(f.type, f.typmod, f.varcharLen, f.temporal, f.hostTypmod, fv, f.name)
      );
    });
  }
  if (ct.kind !== "scalar") return true;
  if (ct.host !== undefined && ct.host.inlineTypmod !== null) {
    // A built-in with no scalar member whose codec applies its own typmod (time(p)): as a scalar's,
    // the store's rounding must leave the value's bytes as they are.
    const tm = { decimal, varcharLen, temporal };
    if (decimal === null && varcharLen === null && temporal === null) return true;
    let stored: Value;
    try {
      stored = ct.host.applyInlineTypmod(v, tm);
    } catch (e) {
      if (evalFatal(e)) throw e;
      return false;
    }
    return compareBytes(encodeValue(ct, v), encodeValue(ct, stored)) === 0;
  }
  if (ct.host !== undefined) {
    // A host typmod (host-types.md §2.5): the store's typmod_apply (explicit false) must succeed
    // and leave the value as it is. An unavailable type is the column's skip, not this check's.
    if (hostTypmod === null || ct.host.unavailable !== "" || v.kind !== "host") return true;
    let stored: Value;
    try {
      stored = applyTypmod(ct.host, v, hostTypmod, false);
    } catch (e) {
      if (evalFatal(e)) throw e;
      return false;
    }
    return compareBytes(encodeValue(ct, v), encodeValue(ct, stored)) === 0;
  }
  let out: Value;
  try {
    switch (v.kind) {
      case "text":
        if (varcharLen === null) return true;
        out = textValue(coerceVarcharStore(v.text, varcharLen, name));
        break;
      // A char(n) value is exactly n code points (bpchar.md §8): the assignment rule pads or cuts.
      case "bpchar":
        if (varcharLen === null) return true;
        out = bpcharValue(coerceBpcharStore(v.text, varcharLen, name));
        break;
      case "decimal":
        if (decimal === null) return true;
        out = decimalValue(coerceDecimal(v.dec, decimal));
        break;
      case "timestamp":
      case "timestamptz":
        if (temporal === null) return true;
        out = { ...v, micros: adjustTimestampTypmod(v.micros, temporal) };
        break;
      case "interval":
        if (temporal === null) return true;
        out = intervalValue(adjustIntervalTypmod(v.iv, temporal));
        break;
      default:
        return true;
    }
  } catch (e) {
    if (evalFatal(e)) throw e;
    return false;
  }
  return compareBytes(encodeValue(ct, v), encodeValue(ct, out)) === 0;
}

// evalFatal reports whether an error deriving a row's index entries ends the check instead of being
// the row's index_entry_error (§3.4): a cancellation, a device or connection error, or anything that
// is not an engine error (a bug). An evaluation that raises is a finding.
function evalFatal(e: unknown): boolean {
  if (!(e instanceof EngineError)) return true;
  const code = e.code();
  return code === "57014" || code.startsWith("58") || code.startsWith("08");
}

// integrityCheckSteps runs the check over target (spec/design/integrity-check.md §3–§5). The caller
// pins target.snap for the duration (Database.integrityCheck; the simulation's image checker owns its
// copy outright).
export function* integrityCheckSteps(
  target: IntegrityTarget,
  opts: IntegrityCheckOptions = {},
): Steps<IntegrityReport> {
  const level = opts.level ?? "full";
  if (level !== "quick" && level !== "full")
    throw engineError(
      "invalid_parameter_value",
      `invalid integrity check level "${String(level)}"`,
    );
  const max = opts.maxFindings ?? 100;
  if (!Number.isSafeInteger(max) || max < 0)
    throw engineError("invalid_parameter_value", "maxFindings must be a nonnegative integer");
  throwIfAborted(opts.signal);
  return yield* new Checker(target, level, opts.constraints === true, max, opts.signal).run();
}
