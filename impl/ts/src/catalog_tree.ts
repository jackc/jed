// The catalog tree (spec/fileformat/format.md *Catalog*; spec/design/catalog-tree.md), mirroring the Go
// core's catalog_tree.go: the catalog is a copy-on-write B+tree of entries, one more table-shaped tree,
// rooted at the meta's root_page.
//
// The tree is a store of the snapshot under CAT_STORE_KEY, with one bytea value column, so the
// snapshot's clone, publish, reclamation and reachability walks cover it like a table's tree. Its
// entries:
//
//	group ‖ name_key [‖ column u16 ‖ stats_kind u8 ‖ item_ordinal u16]  →  body
//
// A body is the entry without the fields its key carries. A table has two entries: its definition
// (group 4) and its state (group 5: root, row count, index roots), so that ordinary DML does not
// rewrite the definition. One database entry (group 0) is always present, so the tree is never empty.
//
// A commit edits the tree (syncCatalogSteps) after the other trees are allocated, putting only the
// entries whose bytes changed, then plans and writes its dirty nodes (remap.ts planCatalog,
// catMigrateSteps). catTreeVerify re-checks every incremental sync against a full encoding.

import type { Cap } from "./cap.ts";
import { NO_TAG } from "./cap.ts";
import type { ColType, CompositeType, DomainType, SequenceDef, Table, ViewDef } from "./catalog.ts";
import type { EnumType } from "./enum_type.ts";
import type { Collation } from "./collation.ts";
import { encodeTerminated } from "./encoding.ts";
import { engineError } from "./errors.ts";
import type { Steps } from "./execution.ts";
import {
  checkTableRowCount,
  collationEntryBytes,
  compositeTypeEntryBytes,
  enumTypeEntryBody,
  domainEntryBody,
  aggEntryBody,
  castEntryBody,
  funcEntryBody,
  operEntryBody,
  type PageAlloc,
  readI64,
  readPointer,
  readSkeletonSteps,
  sequenceEntryBytes,
  statisticsColumnEntries,
  type TreeRef,
  tableEntryBytes,
  viewEntryBytes,
} from "./format.ts";
import type { SharedPaging } from "./paging.ts";
import {
  colAt,
  colAtNow,
  compareBytes,
  copyWithChildren,
  type KeyBound,
  keyChunker,
  newFreshInterior,
  type PNode,
  residentRef,
  unboundedBound,
} from "./pmap.ts";
import type { RemapState } from "./remap.ts";
import { type FuncDef, funcKey } from "./funcdef.ts";
import { type AggDef, aggKey, type CastDef, castKey, type OperDef, operKey } from "./opdef.ts";
import type { Snapshot } from "./snapshot.ts";
import type { ColumnStatistics } from "./statistics.ts";
import { type Row, TableStore } from "./storage.ts";
import { isByteaValue } from "./host_type.ts";
import { byteaValue, compareTextC } from "./value.ts";
import {
  CAT_GROUP_TYPE_DIR,
  TypeDirWriter,
  type TypeDirEntry,
  typeDirEntriesEqual,
} from "./type_directory.ts";

// catTreeVerify, when enabled, makes every incremental sync of the catalog tree check itself against a
// full encoding of the catalog, and throw on an entry it missed (a test and debugging aid).
export const catTreeVerify = { enabled: false };

// CAT_STORE_KEY is the catalog tree's key among a snapshot's stores. No table can take it: an
// identifier never holds a NUL byte.
export const CAT_STORE_KEY = "\0catalog";

// CAT_COL_TYPES is the catalog tree's value columns: one varbytes body (the class carrier, builtin-registration.md §3.6 item 5).
export const CAT_COL_TYPES: ColType[] = [{ kind: "scalar", scalar: "varbytes" }];

// CAT_GROUP_DATABASE is the group of the database entry: one entry, key the group byte alone, body
// empty. It is always present, so the tree is never empty and its root is always a page
// (catalog-tree.md §7 decision 4).
export const CAT_GROUP_DATABASE = 0;
export const CAT_GROUP_TYPE = 1;
export const CAT_GROUP_SEQUENCE = 2;
export const CAT_GROUP_COLLATION = 3;
export const CAT_GROUP_TABLE = 4;
export const CAT_GROUP_STATE = 5;
export const CAT_GROUP_STATS = 6;
export const CAT_GROUP_VIEW = 7;
// CAT_GROUP_ENUM is the enum-type entries (format v57, spec/design/enum.md §4).
export const CAT_GROUP_ENUM = 8;
// CAT_GROUP_DOMAIN is the domain entries (format v58, spec/design/domain.md §7).
export const CAT_GROUP_DOMAIN = 9;
// CAT_GROUP_TYPE_DIR (type_directory.ts) is the type directory entries (format v74, format.md *Type
// directory entry*; layout-classes.md §13.8).
export { CAT_GROUP_TYPE_DIR };
// CAT_GROUP_FUNCTION is the function entries (format v76, format.md *Function entry*): one per
// function definition, keyed by name(identity).
export const CAT_GROUP_FUNCTION = 11;
// CAT_GROUP_OPERATOR, CAT_GROUP_AGGREGATE and CAT_GROUP_CAST are the operator, aggregate and cast
// entries (format v77, format.md *Operator entry*, *Aggregate entry*, *Cast entry*).
export const CAT_GROUP_OPERATOR = 12;
export const CAT_GROUP_AGGREGATE = 13;
export const CAT_GROUP_CAST = 14;
// CAT_GROUP_MAX is the highest catalog group (format v77).
const CAT_GROUP_MAX = CAT_GROUP_CAST;

// CatEntry is one catalog entry, or one edit of the tree: a null body deletes the key.
export type CatEntry = { key: Uint8Array; body: Uint8Array | null };

// CatTableState is a table's state: what its state entry's body holds.
export type CatTableState = { root: TreeRef; rowCount: bigint; indexRoots: TreeRef[] };

// CatSync is what a snapshot's catalog tree holds, by identity: the catalog objects it was last
// brought to, and each table's state. Catalog objects are never mutated in place, so an object whose
// reference is unchanged has unchanged entries. root ties it to the tree it describes: the tree's
// root page (0: an empty tree), which names the tree's content while the snapshot is live. The root
// node itself would not do, since the post-commit residency flip replaces the node.
export type CatSync = {
  root: number;
  tables: Map<string, Table>;
  types: Map<string, CompositeType>;
  // The enum types (group 8, format v57); copied with types.
  enums: Map<string, EnumType>;
  // The domains (group 9, format v58); copied with types.
  domains: Map<string, DomainType>;
  sequences: Map<string, SequenceDef>;
  views: Map<string, ViewDef>;
  // The function definitions (group 11, format v76), by key.
  functions: Map<string, FuncDef>;
  // The operator, aggregate and cast definitions (groups 12–14, format v77), by key.
  operators: Map<string, OperDef>;
  aggregates: Map<string, AggDef>;
  casts: Map<string, CastDef>;
  collations: Map<string, Collation>;
  stats: Map<string, Map<number, ColumnStatistics>>;
  defaultCollation: string | null;
  state: Map<string, CatTableState>;
  // dir and dirEntries are the type directory the tree holds (format.md *Type directory entry*): the
  // writer of its references and its entries in key order.
  dir: TypeDirWriter | null;
  dirEntries: TypeDirEntry[];
  // grew says the sync that built this added an entry or lengthened a body: the catalog tree's form
  // of "the commit grows the catalog" in the storage limit's repair exemption (memory.md §8.3).
  grew: boolean;
};

const UTF8 = new TextEncoder();
const UTF8_STRICT = new TextDecoder("utf-8", { fatal: true });
const EMPTY = new Uint8Array(0);

function join(parts: (Uint8Array | number[])[]): Uint8Array {
  let n = 0;
  for (const p of parts) n += p.length;
  const out = new Uint8Array(n);
  let at = 0;
  for (const p of parts) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}

export function catKey(group: number, name: string): Uint8Array {
  return join([[group], encodeTerminated(UTF8.encode(name))]);
}

function catStatsPrefix(table: string, column: number): Uint8Array {
  return join([catKey(CAT_GROUP_STATS, table), [(column >> 8) & 0xff, column & 0xff]]);
}

// leadNameLen is the length of the name a chain-layout entry leads with (a u16 length, then the
// bytes).
function leadNameLen(entry: Uint8Array, at: number): number {
  return (entry[at]! << 8) | entry[at + 1]!;
}

// catStatsKey is the key of one chain-layout statistics entry: its table, column, kind, and (for an
// item) ordinal are the entry's leading fields.
function catStatsKey(entry: Uint8Array): Uint8Array {
  const kind = entry[1]!;
  const n = leadNameLen(entry, 2);
  const table = UTF8_STRICT.decode(entry.subarray(4, 4 + n));
  const rest = entry.subarray(4 + n);
  const tail = kind === 0 ? [0, 0] : [rest[2]!, rest[3]!];
  return join([catKey(CAT_GROUP_STATS, table), [rest[0]!, rest[1]!, kind], tail]);
}

// catStripName is a chain-layout entry (which leads with its name) without the name: the entry's v56
// body, since the key carries the name (format.md *Catalog*).
export function catStripName(entry: Uint8Array): Uint8Array {
  return entry.subarray(2 + leadNameLen(entry, 0));
}

// catCollationBody is a chain-layout collation entry (flags, then the name) as a v56 body.
function catCollationBody(entry: Uint8Array): Uint8Array {
  return join([[entry[0]!], catStripName(entry.subarray(1))]);
}

// catStatsBody is a chain-layout statistics entry (kind 4, stats_kind, table, column, and an item's
// ordinal) without those fields, which its key carries.
export function catStatsBody(entry: Uint8Array): Uint8Array {
  const kind = entry[1]!;
  const rest = catStripName(entry.subarray(2)).subarray(2); // past the table name and the column ordinal
  return kind !== 0 ? rest.subarray(2) : rest; // an item's ordinal
}

// catStateBody is a table state entry's body (format.md *Table state entry*): root_data_page,
// row_count, then one index_root_page per index of the definition, with no count.
export function catStateBody(st: CatTableState, cap: Cap): Uint8Array {
  const ptr = 4 + cap.tag;
  const out = new Uint8Array(ptr + 8 + ptr * st.indexRoots.length);
  const dv = new DataView(out.buffer);
  let at = 0;
  const pointer = (r: TreeRef): void => {
    dv.setUint32(at, r.page, false);
    if (cap.tag !== 0) out.set(r.tag.subarray(0, cap.tag), at + 4);
    at += ptr;
  };
  pointer(st.root);
  dv.setBigInt64(at, st.rowCount, false);
  at += 8;
  for (const r of st.indexRoots) pointer(r);
  return out;
}

function sameRef(a: TreeRef, b: TreeRef): boolean {
  return a.page === b.page && compareBytes(a.tag, b.tag) === 0;
}

// sameState reports whether two tables' state is equal, which is whether their state bodies are.
function sameState(a: CatTableState, b: CatTableState): boolean {
  if (
    !sameRef(a.root, b.root) ||
    a.rowCount !== b.rowCount ||
    a.indexRoots.length !== b.indexRoots.length
  )
    return false;
  return a.indexRoots.every((r, i) => sameRef(r, b.indexRoots[i]!));
}

export function decodeCatState(body: Uint8Array, tagLen: number): CatTableState {
  const cur = { pos: 0 };
  const root = readPointer(body, cur, tagLen);
  const rowCount = readI64(body, cur);
  checkTableRowCount(root.page, rowCount);
  // The body carries no count: the index roots run to its end, and the loader checks their number
  // against the table definition's indexes.
  const indexRoots: TreeRef[] = [];
  while (cur.pos < body.length) {
    if (cur.pos + 4 + tagLen > body.length)
      throw engineError("data_corrupted", "a table state entry has the wrong length");
    indexRoots.push(readPointer(body, cur, tagLen));
  }
  return { root, rowCount, indexRoots };
}

// catRootPage is the page of the tree's root: 0 for an empty tree and for a root not yet written.
function catRootPage(store: TableStore): number {
  return store.treeRoot()?.page ?? 0;
}

// catStore is the snapshot's catalog tree, created empty on first use (a database that was created,
// not loaded, has an empty catalog).
export function catStore(snap: Snapshot, cap: Cap): TableStore {
  let st = snap.stores.get(CAT_STORE_KEY);
  if (st === undefined) {
    st = new TableStore(cap, CAT_COL_TYPES);
    if (snap.storePaging !== null) st.attachPaging(snap.storePaging);
    snap.stores.set(CAT_STORE_KEY, st);
  }
  return st;
}

function catTableDef(snap: Snapshot, name: string, dir: TypeDirWriter): CatEntry {
  const t = snap.tables.get(name)!;
  if (t.name !== name) throw new Error("catalog tree: a table is not keyed by its name");
  return { key: catKey(CAT_GROUP_TABLE, name), body: catStripName(tableEntryBytes(t, dir)) };
}

// typeDirectory collects the directory of the snapshot's catalog: every scalar type its table
// definitions, composite types and domains reference. It returns the writer of that directory and
// its entries in key order (format.md *Type directory entry*).
export function typeDirectory(snap: Snapshot): { dir: TypeDirWriter; entries: TypeDirEntry[] } {
  const c = TypeDirWriter.collector();
  for (const ct of snap.compositeTypesSorted()) compositeTypeEntryBytes(ct, c);
  for (const d of snap.domainsSorted()) domainEntryBody(d, c);
  for (const t of snap.tables.values()) tableEntryBytes(t, c);
  return c.build();
}

// typedObjectsAre reports whether the snapshot's table definitions, composite types and domains — the
// objects whose entries hold type references — are the ones the sync describes.
function typedObjectsAre(c: CatSync, snap: Snapshot): boolean {
  if (
    c.tables.size !== snap.tables.size ||
    c.types.size !== snap.types.size ||
    c.domains.size !== snap.domains.size
  )
    return false;
  for (const [k, v] of snap.tables) if (c.tables.get(k) !== v) return false;
  for (const [k, v] of snap.types) if (c.types.get(k) !== v) return false;
  for (const [k, v] of snap.domains) if (c.domains.get(k) !== v) return false;
  return true;
}

function catCollations(snap: Snapshot): CatEntry[] {
  return snap.referencedCollations().map((c) => ({
    key: catKey(CAT_GROUP_COLLATION, c.name),
    body: catCollationBody(collationEntryBytes(c, snap.defaultCollation === c.name)),
  }));
}

// catStats is one column's statistics entries, in key order; none when the column has no facts or
// its table is gone.
function catStats(snap: Snapshot, table: string, column: number): CatEntry[] {
  const st = snap.statistics.get(table)?.get(column);
  if (st === undefined || !snap.tables.has(table)) return [];
  return statisticsColumnEntries(snap, table, column, st).map((e) => ({
    key: catStatsKey(e),
    body: catStatsBody(e),
  }));
}

// catAllEntries is every entry of the snapshot's catalog, in key order. state is each table's state
// body by name.
export function catAllEntries(
  snap: Snapshot,
  keys: string[],
  state: Map<string, Uint8Array>,
): CatEntry[] {
  const { dir, entries } = typeDirectory(snap);
  return catAllEntriesWith(snap, dir, entries, keys, state);
}

// catAllEntriesWith is catAllEntries with the snapshot's type directory already collected.
function catAllEntriesWith(
  snap: Snapshot,
  dir: TypeDirWriter,
  dirEntries: readonly TypeDirEntry[],
  keys: string[],
  state: Map<string, Uint8Array>,
): CatEntry[] {
  const out: CatEntry[] = [{ key: Uint8Array.of(CAT_GROUP_DATABASE), body: EMPTY }];
  for (const ct of snap.compositeTypesSorted()) {
    out.push({
      key: catKey(CAT_GROUP_TYPE, ct.name),
      body: catStripName(compositeTypeEntryBytes(ct, dir)),
    });
  }
  for (const sq of snap.sequencesSorted()) {
    out.push({
      key: catKey(CAT_GROUP_SEQUENCE, sq.name),
      body: catStripName(sequenceEntryBytes(sq)),
    });
  }
  out.push(...catCollations(snap));
  for (const k of keys) out.push(catTableDef(snap, k, dir));
  for (const k of keys) out.push({ key: catKey(CAT_GROUP_STATE, k), body: state.get(k)! });
  const tables = [...snap.statistics.keys()].sort(compareTextC);
  for (const t of tables) {
    for (const c of [...snap.statistics.get(t)!.keys()].sort((a, b) => a - b))
      out.push(...catStats(snap, t, c));
  }
  for (const v of snap.viewsSorted()) {
    out.push({ key: catKey(CAT_GROUP_VIEW, v.name), body: catStripName(viewEntryBytes(v)) });
  }
  for (const e of snap.enumTypesSorted()) {
    out.push({ key: catKey(CAT_GROUP_ENUM, e.name), body: enumTypeEntryBody(e) });
  }
  for (const d of snap.domainsSorted()) {
    out.push({ key: catKey(CAT_GROUP_DOMAIN, d.name), body: domainEntryBody(d, dir) });
  }
  for (const d of snap.functionsSorted()) {
    out.push({ key: catKey(CAT_GROUP_FUNCTION, funcKey(d)), body: funcEntryBody(d) });
  }
  for (const d of snap.operatorsSorted()) {
    out.push({ key: catKey(CAT_GROUP_OPERATOR, operKey(d)), body: operEntryBody(d) });
  }
  for (const d of snap.aggregatesSorted()) {
    out.push({ key: catKey(CAT_GROUP_AGGREGATE, aggKey(d)), body: aggEntryBody(d) });
  }
  for (const d of snap.castsSorted()) {
    out.push({ key: catKey(CAT_GROUP_CAST, castKey(d)), body: castEntryBody(d) });
  }
  for (const e of dirEntries) out.push(e);
  return out.sort((a, b) => compareBytes(a.key, b.key));
}

// syncDefs writes the edits that bring a tree holding have (keyed as group's entries) to want: a put
// for each new or changed definition, a delete for each removed one, in key order. It reports a
// change.
function* syncDefs<T>(
  group: number,
  have: ReadonlyMap<string, T>,
  want: ReadonlyMap<string, T>,
  body: (d: T) => Uint8Array,
  one: (group: number, name: string, body: Uint8Array | null) => Steps<void>,
): Steps<boolean> {
  let changed = have.size !== want.size;
  for (const key of [...want.keys()].sort(compareTextC)) {
    const d = want.get(key)!;
    if (have.get(key) === d) continue;
    changed = true;
    yield* one(group, key, body(d));
  }
  for (const key of [...have.keys()].sort(compareTextC)) {
    if (want.has(key)) continue;
    changed = true;
    yield* one(group, key, null);
  }
  return changed;
}

// prefixEnd is the least key greater than every key with the prefix, or null when there is none.
function prefixEnd(prefix: Uint8Array): Uint8Array | null {
  const end = prefix.slice();
  for (let i = end.length - 1; i >= 0; i--) {
    if (end[i] !== 0xff) {
      end[i]!++;
      return end.subarray(0, i + 1);
    }
  }
  return null;
}

// catScanSteps reads the tree's entries under prefix (null: all of them), in key order.
export function* catScanSteps(store: TableStore, prefix: Uint8Array | null): Steps<CatEntry[]> {
  const b: KeyBound =
    prefix === null
      ? unboundedBound()
      : { lo: prefix, loInc: true, hi: prefixEnd(prefix), hiInc: false };
  const out: CatEntry[] = [];
  // The catalog shape is a single bytea column. Resolve compressed and
  // external bodies on the stepping path, consuming inline bytes here.
  const key = keyChunker(false);
  yield* store.foldLeavesMaskedSteps(b, function* (node, first, last) {
    for (let i = first; i <= last; i++) {
      let v = colAtNow(node, i, 0) ?? colAt(node, i, 0);
      if (v.kind === "unfetched") v = yield* store.resolveValueSteps(0, v.ref);
      if (!isByteaValue(v)) throw engineError("data_corrupted", "malformed catalog tree entry");
      out.push({ key: key(node, i).slice(), body: v.body });
    }
  });
  return out;
}

// catDiff is the edits that take have to want (both in key order) — a delete for each key want lacks,
// a put for each entry that is new or whose body differs — and whether they add an entry or lengthen
// a body. An entry whose bytes are unchanged is never rewritten (catalog-tree.md §3.3).
export function catDiff(have: CatEntry[], want: CatEntry[]): { ops: CatEntry[]; grows: boolean } {
  const ops: CatEntry[] = [];
  let grows = false;
  let i = 0;
  let j = 0;
  while (i < have.length || j < want.length) {
    const c =
      i === have.length ? 1 : j === want.length ? -1 : compareBytes(have[i]!.key, want[j]!.key);
    if (c < 0) {
      ops.push({ key: have[i]!.key, body: null });
      i++;
    } else if (c > 0) {
      ops.push(want[j]!);
      grows = true;
      j++;
    } else {
      const old = have[i]!.body!;
      const body = want[j]!.body!;
      if (compareBytes(old, body) !== 0) {
        ops.push(want[j]!);
        grows = grows || body.length > old.length;
      }
      i++;
      j++;
    }
  }
  return { ops, grows };
}

// syncCatalogSteps brings store to the catalog of snap with the given tree roots and returns what it
// then holds. keys is the table names in ascending order. With a sync that describes store, only the
// objects that changed are encoded and compared against the tree; otherwise every entry is.
export function* syncCatalogSteps(
  snap: Snapshot,
  store: TableStore,
  sync: CatSync | null,
  keys: string[],
  rootDataPage: TreeRef[],
  indexRoots: TreeRef[][],
  cap: Cap,
): Steps<CatSync> {
  const facts: CatTableState[] = keys.map((k, ti) => {
    const rowCount = snap.stores.get(k)!.count();
    if (rowCount === null) throw new Error("table stores always carry an exact row count");
    checkTableRowCount(rootDataPage[ti]!.page, rowCount);
    return { root: rootDataPage[ti]!, rowCount, indexRoots: indexRoots[ti]! };
  });
  // bodies is every table's state body, for the paths that compare the whole catalog.
  const bodies = (): Map<string, Uint8Array> =>
    new Map(keys.map((k, ti) => [k, catStateBody(facts[ti]!, cap)]));
  const out: CatSync = {
    root: 0,
    tables: new Map(),
    types: new Map(),
    enums: new Map(),
    domains: new Map(),
    sequences: new Map(),
    views: new Map(),
    functions: new Map(),
    operators: new Map(),
    aggregates: new Map(),
    casts: new Map(),
    collations: new Map(),
    stats: new Map(),
    defaultCollation: snap.defaultCollation,
    state: new Map(),
    dir: null,
    dirEntries: [],
    grew: false,
  };
  // The type directory (format.md *Type directory entry*) is a function of the table definitions,
  // composite types and domains, so a commit that changed none of them keeps the one the tree holds.
  // A directory that changed may renumber references in entries whose objects did not change, so the
  // whole catalog is compared then (DDL that adds or drops a type's last use is rare).
  let dir: TypeDirWriter;
  let dirEntries: TypeDirEntry[];
  if (sync !== null && sync.dir !== null && typedObjectsAre(sync, snap)) {
    dir = sync.dir;
    dirEntries = sync.dirEntries;
  } else {
    ({ dir, entries: dirEntries } = typeDirectory(snap));
  }
  out.dir = dir;
  out.dirEntries = dirEntries;
  let ops: CatEntry[] = [];
  const full =
    sync === null ||
    sync.root !== catRootPage(store) ||
    (sync.root === 0 && store.treeRoot() !== null) ||
    !typeDirEntriesEqual(dirEntries, sync.dirEntries);
  if (full) {
    const want = catAllEntriesWith(snap, dir, dirEntries, keys, bodies());
    const have = yield* catScanSteps(store, null);
    const d = catDiff(have, want);
    ops = d.ops;
    out.grew = d.grows;
    keys.forEach((k, ti) => {
      out.state.set(k, facts[ti]!);
    });
    fillSync(out, snap, true, true, true, true, true, true);
  } else {
    // A map of sync is shared with out while its objects are the snapshot's; it is copied from the
    // snapshot once one differs. No map of a CatSync is written after the sync is built.
    out.types = sync.types;
    out.enums = sync.enums;
    out.domains = sync.domains;
    out.sequences = sync.sequences;
    out.views = sync.views;
    out.functions = sync.functions;
    out.operators = sync.operators;
    out.aggregates = sync.aggregates;
    out.casts = sync.casts;
    out.tables = sync.tables;
    out.collations = sync.collations;
    out.stats = sync.stats;
    out.state = sync.state;
    // candidate compares the tree's entries under prefix with want.
    const candidate = function* (prefix: Uint8Array, want: CatEntry[]): Steps<void> {
      const have = yield* catScanSteps(store, prefix);
      const d = catDiff(have, want);
      ops.push(...d.ops);
      out.grew = out.grew || d.grows;
    };
    const one = (group: number, name: string, body: Uint8Array | null): Steps<void> => {
      const key = catKey(group, name);
      return candidate(key, body === null ? [] : [{ key, body }]);
    };
    const typesCountChanged = sync.types.size !== snap.types.size;
    let typesChanged = typesCountChanged;
    for (const [name, ct] of snap.types) {
      if (sync.types.get(name) === ct) continue;
      typesChanged = true;
      yield* one(CAT_GROUP_TYPE, name, catStripName(compositeTypeEntryBytes(ct, dir)));
    }
    for (const name of sync.types.keys()) {
      if (!snap.types.has(name)) yield* one(CAT_GROUP_TYPE, name, null);
    }
    // The enum types (group 8): ADD VALUE replaces the type object, so identity finds a change.
    if (sync.enums.size !== snap.enums.size) typesChanged = true;
    for (const [name, e] of snap.enums) {
      if (sync.enums.get(name) === e) continue;
      typesChanged = true;
      yield* one(CAT_GROUP_ENUM, name, enumTypeEntryBody(e));
    }
    for (const name of sync.enums.keys()) {
      if (!snap.enums.has(name)) yield* one(CAT_GROUP_ENUM, name, null);
    }
    // The domains (group 9): ALTER DOMAIN replaces the domain object, so identity finds a change.
    if (sync.domains.size !== snap.domains.size) typesChanged = true;
    for (const [name, d] of snap.domains) {
      if (sync.domains.get(name) === d) continue;
      typesChanged = true;
      yield* one(CAT_GROUP_DOMAIN, name, domainEntryBody(d, dir));
    }
    for (const name of sync.domains.keys()) {
      if (!snap.domains.has(name)) yield* one(CAT_GROUP_DOMAIN, name, null);
    }
    let seqsChanged = sync.sequences.size !== snap.sequences.size;
    for (const [name, sq] of snap.sequences) {
      if (sync.sequences.get(name) === sq) continue;
      seqsChanged = true;
      yield* one(CAT_GROUP_SEQUENCE, name, catStripName(sequenceEntryBytes(sq)));
    }
    for (const name of sync.sequences.keys()) {
      if (!snap.sequences.has(name)) yield* one(CAT_GROUP_SEQUENCE, name, null);
    }
    let viewsChanged = sync.views.size !== snap.views.size;
    for (const [name, v] of snap.views) {
      if (sync.views.get(name) === v) continue;
      viewsChanged = true;
      yield* one(CAT_GROUP_VIEW, name, catStripName(viewEntryBytes(v)));
    }
    for (const name of sync.views.keys()) {
      if (!snap.views.has(name)) yield* one(CAT_GROUP_VIEW, name, null);
    }
    // Function definitions (group 11, format v76).
    let funcsChanged = sync.functions.size !== snap.functions.size;
    for (const [key, d] of snap.functions) {
      if (sync.functions.get(key) === d) continue;
      funcsChanged = true;
      yield* one(CAT_GROUP_FUNCTION, key, funcEntryBody(d));
    }
    for (const key of sync.functions.keys()) {
      if (snap.functions.has(key)) continue;
      funcsChanged = true;
      yield* one(CAT_GROUP_FUNCTION, key, null);
    }
    if (funcsChanged) out.functions = new Map(snap.functions);
    // Operator, aggregate and cast definitions (format v77).
    if (yield* syncDefs(CAT_GROUP_OPERATOR, sync.operators, snap.operators, operEntryBody, one)) {
      out.operators = new Map(snap.operators);
    }
    if (yield* syncDefs(CAT_GROUP_AGGREGATE, sync.aggregates, snap.aggregates, aggEntryBody, one)) {
      out.aggregates = new Map(snap.aggregates);
    }
    if (yield* syncDefs(CAT_GROUP_CAST, sync.casts, snap.casts, castEntryBody, one)) {
      out.casts = new Map(snap.casts);
    }
    // Table definitions. A changed or dropped table also makes its statistics candidates: their
    // entries carry the table's name and its column types.
    const changed = new Set<string>();
    for (const name of keys) {
      if (sync.tables.get(name) === snap.tables.get(name)) continue;
      changed.add(name);
      const def = catTableDef(snap, name, dir);
      yield* candidate(def.key, [def]);
    }
    for (const name of sync.tables.keys()) {
      if (snap.tables.has(name)) continue;
      changed.add(name);
      yield* one(CAT_GROUP_TABLE, name, null);
    }
    const tablesChanged = changed.size > 0;
    // Collation references derive from the columns and the default.
    let collsChanged = sync.collations.size !== snap.collations.size;
    for (const [name, c] of snap.collations) {
      collsChanged = collsChanged || sync.collations.get(name) !== c;
    }
    if (
      typesCountChanged ||
      tablesChanged ||
      collsChanged ||
      sync.defaultCollation !== snap.defaultCollation
    ) {
      yield* candidate(Uint8Array.of(CAT_GROUP_COLLATION), catCollations(snap));
    }
    // State: a table's facts are compared with the ones the tree holds, and a body is encoded only
    // for a table whose facts moved. A dropped table is in changed.
    let ownState = false;
    const setState = (name: string, st: CatTableState | null): void => {
      if (!ownState) {
        out.state = new Map(sync.state);
        ownState = true;
      }
      if (st === null) out.state.delete(name);
      else out.state.set(name, st);
    };
    keys.forEach((name, ti) => {
      const old = sync.state.get(name);
      const now = facts[ti]!;
      if (old !== undefined && sameState(old, now)) return;
      out.grew = out.grew || old === undefined || now.indexRoots.length > old.indexRoots.length;
      setState(name, now);
      ops.push({ key: catKey(CAT_GROUP_STATE, name), body: catStateBody(now, cap) });
    });
    for (const name of changed) {
      if (snap.tables.has(name)) continue;
      setState(name, null);
      ops.push({ key: catKey(CAT_GROUP_STATE, name), body: null });
    }
    // Statistics, per column.
    let statsChanged = false;
    for (const [t, cols] of snap.statistics) {
      const old = sync.stats.get(t);
      for (const [c, st] of cols) {
        if (old?.get(c) !== st) statsChanged = true;
        else if (!changed.has(t)) continue;
        yield* candidate(catStatsPrefix(t, c), catStats(snap, t, c));
      }
      for (const c of old?.keys() ?? []) {
        if (cols.has(c)) continue;
        statsChanged = true;
        yield* candidate(catStatsPrefix(t, c), []);
      }
    }
    for (const [t, old] of sync.stats) {
      if (snap.statistics.has(t)) continue;
      statsChanged = true;
      for (const c of old.keys()) yield* candidate(catStatsPrefix(t, c), []);
    }
    fillSync(
      out,
      snap,
      typesChanged,
      seqsChanged,
      viewsChanged,
      tablesChanged || sync.tables.size !== snap.tables.size,
      collsChanged,
      statsChanged,
    );
  }
  // Edits apply in ascending key order, so the tree is a function of the two catalogs.
  ops.sort((a, b) => compareBytes(a.key, b.key));
  for (const op of ops) {
    if (op.body === null) yield* store.deleteUnstagedSteps(op.key);
    else yield* store.putUnstagedSteps(op.key, [byteaValue(op.body)]);
  }
  if (catTreeVerify.enabled) {
    const want = catAllEntries(snap, keys, bodies());
    const have = yield* catScanSteps(store, null);
    if (catDiff(have, want).ops.length !== 0)
      throw new Error("catalog tree: an incremental sync missed a changed entry");
    if (out.state.size !== keys.length)
      throw new Error("catalog tree: the synced state does not cover the tables");
    keys.forEach((k, ti) => {
      const st = out.state.get(k);
      if (st === undefined || !sameState(st, facts[ti]!))
        throw new Error("catalog tree: the synced state is not the tables' state");
    });
  }
  out.root = catRootPage(store);
  return out;
}

// fillSync copies the snapshot's object maps into the sync, each one only when asked.
function fillSync(
  c: CatSync,
  snap: Snapshot,
  types: boolean,
  sequences: boolean,
  views: boolean,
  tables: boolean,
  collations: boolean,
  stats: boolean,
): void {
  if (types) {
    c.types = new Map(snap.types);
    c.enums = new Map(snap.enums);
    c.domains = new Map(snap.domains);
    c.functions = new Map(snap.functions);
    c.operators = new Map(snap.operators);
    c.aggregates = new Map(snap.aggregates);
    c.casts = new Map(snap.casts);
  }
  if (sequences) c.sequences = new Map(snap.sequences);
  if (views) c.views = new Map(snap.views);
  if (tables) c.tables = new Map(snap.tables);
  if (collations) c.collations = new Map(snap.collations);
  if (stats) {
    c.stats = new Map([...snap.statistics].map(([t, cols]) => [t, new Map(cols)]));
  }
}

// catTouchSteps puts the database entry with the body it already holds, dirtying its leaf and the
// path to it (catalog-tree.md §7 decision 3). No entry is deleted, so the tree keeps its shape.
export function* catTouchSteps(store: TableStore): Steps<void> {
  yield* store.putUnstagedSteps(Uint8Array.of(CAT_GROUP_DATABASE), [byteaValue(EMPTY)]);
}

// catMigrateTarget is the page catMigrateSteps should move: m when the next page the allocator would
// hand out is below it, else 0. The migration page is defined against the committed free list, but a
// commit may be barred from reusing it (a reader pins an older version, or a relaxed batch allows
// only its floor's free pages); the node would then land at the top of the file and be moved again by
// every commit. It consumes nothing.
export function catMigrateTarget(m: number, alloc: PageAlloc): number {
  return m !== 0 && alloc.peek() < m ? m : 0;
}

// catMigrateSteps makes the commit write the catalog tree node at page m fresh (m is the migration
// page, the top page of the file when it blocks trailing truncation; 0: none). The catalog tree is
// the last thing every commit allocates, so its pages land at the top of the file, and a commit that
// changes no catalog entry would otherwise leave them there. An interior is copied as a dirty node
// that replaces no page; a leaf has its first entry put with the row it holds, which copies the leaf
// and nothing in it. Each ancestor is a dirty copy that may still keep its page.
export function* catMigrateSteps(store: TableStore, m: number): Steps<void> {
  const root = store.treeRoot();
  if (m === 0 || root === null) return;
  // leaf is set when m is a leaf: its lower bound (null: unbounded).
  let leaf: { lo: Uint8Array | null } | null = null;
  const move = (n: PNode, lo: Uint8Array | null): PNode | null => {
    if (n.children.length === 0) {
      if (n.page === m) leaf = { lo };
      return null;
    }
    if (n.page === m) return newFreshInterior(n.keys, n.children);
    for (let i = 0; i < n.children.length; i++) {
      const c = n.children[i]!;
      const childLo = i > 0 ? n.keys[i - 1]! : lo;
      if (c.node === null) {
        if (c.page === m) {
          leaf = { lo: childLo };
          return null;
        }
        continue;
      }
      const r = move(c.node, childLo);
      if (leaf !== null) return null;
      if (r === null) continue;
      const children = n.children.slice();
      children[i] = residentRef(r);
      return copyWithChildren(n, children);
    }
    return null;
  };
  const moved = move(root, null);
  if (moved !== null) {
    store.replaceTreeRoot(moved);
    return;
  }
  const found = leaf as { lo: Uint8Array | null } | null;
  if (found === null) return;
  const b: KeyBound =
    found.lo === null ? unboundedBound() : { lo: found.lo, loInc: true, hi: null, hiInc: false };
  let first: { key: Uint8Array; row: Row } | null = null;
  // biome-ignore lint/correctness/useYield: the visitor stops at the first entry and awaits nothing.
  yield* store.scanRangeSteps(b, function* (key, row) {
    first = { key: key.slice(), row };
    return false;
  });
  const entry = first as { key: Uint8Array; row: Row } | null;
  if (entry !== null) yield* store.putUnstagedSteps(entry.key, entry.row);
}

// CatLoaded is a loaded catalog tree: the loader's entry stream (every entry but the database and
// state entries, in key order, each led by a kind byte and its name), its entry count, and each
// table's state by name.
export type CatLoaded = {
  store: TableStore;
  payload: Uint8Array;
  items: number;
  // ends[i] is where entry i ends in payload: its decoder must stop exactly there.
  ends: number[];
  state: Map<string, CatTableState>;
  // The type directory's entries (group 10) in key order, each with its name, which the loader
  // resolves before any entry that references a type (format.md *Load*).
  directory: { key: Uint8Array; name: string; body: Uint8Array }[];
  // The function entries (group 11, v76) in key order, each with its key's name, installed once
  // every type is (installLoadedFunctions).
  functions: { name: string; body: Uint8Array }[];
  // The operator, aggregate and cast entries (groups 12–14, v77) in key order, installed after the
  // functions (installLoadedDefinitions).
  definitions: { group: number; name: string; body: Uint8Array }[];
};

// loadCatalogTreeSteps reads the catalog tree rooted at root.
export function* loadCatalogTreeSteps(
  paging: SharedPaging,
  root: TreeRef,
  remap: RemapState,
): Steps<CatLoaded> {
  const cap = paging.cap();
  const store = new TableStore(cap, CAT_COL_TYPES);
  store.attachPaging(paging);
  const skeleton = yield* readSkeletonSteps(paging, root, CAT_COL_TYPES, remap);
  store.setSkeleton(skeleton, null);
  const entries = yield* catScanSteps(store, null);
  // The load is the only reader of most catalog leaves until an entry on one changes, so it does not
  // leave them in the pool.
  const drop = (n: PNode): void => {
    if (n.page !== 0 && n.children.length === 0) paging.invalidate(n.page);
    for (const c of n.children) {
      if (c.node === null) paging.invalidate(c.page);
      else drop(c.node);
    }
  };
  drop(skeleton);
  // Each body is given back the fields its key carries, led by a kind byte (the entry stream the
  // loader's entry loop reads: 0 table, 1 type, 2 sequence, 3 collation, 4 statistics, 5 view, 6 enum
  // type). A table definition stays without its roots (decodeTableEntry); they come from its state
  // entry. The enum types (group 8) lead the entry stream, so every table and composite field that
  // names one resolves it (format.md *Enum-type entry*: loaded with the composite types).
  const parts: Uint8Array[] = [];
  const ends: number[] = [];
  const state = new Map<string, CatTableState>();
  const directory: CatLoaded["directory"] = [];
  const functions: CatLoaded["functions"] = [];
  const definitions: CatLoaded["definitions"] = [];
  let length = 0;
  let database = false;
  // The domains (group 9) follow the enums, before any type or table that names one (v58).
  const ordered = [
    ...entries.filter((e) => e.key[0] === CAT_GROUP_ENUM),
    ...entries.filter((e) => e.key[0] === CAT_GROUP_DOMAIN),
    ...entries.filter((e) => e.key[0] !== CAT_GROUP_ENUM && e.key[0] !== CAT_GROUP_DOMAIN),
  ];
  // Reuse a validated table name only for an exact statistics prefix
  // followed by the five bytes of this entry's own suffix.
  let statsPrefix: Uint8Array = EMPTY;
  let named: Uint8Array = EMPTY;
  for (const e of ordered) {
    let group: number;
    let suffix: Uint8Array;
    let name = "";
    if (
      statsPrefix.length &&
      e.key.length === statsPrefix.length + 5 &&
      compareBytes(e.key.subarray(0, statsPrefix.length), statsPrefix) === 0
    ) {
      group = CAT_GROUP_STATS;
      suffix = e.key.subarray(statsPrefix.length);
    } else {
      ({ group, name, suffix } = catSplitKey(e.key));
      const nameBytes = UTF8.encode(name);
      named = join([[(nameBytes.length >> 8) & 0xff, nameBytes.length & 0xff], nameBytes]);
      statsPrefix = group === CAT_GROUP_STATS ? e.key.subarray(0, e.key.length - 5) : EMPTY;
    }
    const body = e.body!;
    let entry: Uint8Array;
    switch (group) {
      case CAT_GROUP_DATABASE:
        if (body.length !== 0)
          throw engineError("data_corrupted", "the catalog's database entry has a body");
        database = true;
        continue;
      case CAT_GROUP_STATE:
        state.set(name, decodeCatState(body, cap.tag));
        continue;
      case CAT_GROUP_TYPE_DIR:
        directory.push({ key: e.key, name, body });
        continue;
      case CAT_GROUP_FUNCTION:
        functions.push({ name, body });
        continue;
      case CAT_GROUP_OPERATOR:
      case CAT_GROUP_AGGREGATE:
      case CAT_GROUP_CAST:
        definitions.push({ group, name, body });
        continue;
      case CAT_GROUP_TYPE:
        entry = join([[1], named, body]);
        break;
      case CAT_GROUP_SEQUENCE:
        entry = join([[2], named, body]);
        break;
      case CAT_GROUP_COLLATION:
        if (body.length === 0) throw engineError("data_corrupted", "empty collation entry");
        entry = join([[3, body[0]!], named, body.subarray(1)]);
        break;
      case CAT_GROUP_TABLE:
        entry = join([[0], named, body]);
        break;
      case CAT_GROUP_STATS: {
        const kind = suffix[2]!;
        if (kind === 0 && (suffix[3] !== 0 || suffix[4] !== 0))
          throw engineError("data_corrupted", "a statistics summary's item ordinal is not 0");
        const ordinal = kind !== 0 ? [suffix[3]!, suffix[4]!] : [];
        entry = join([[4, kind], named, [suffix[0]!, suffix[1]!], ordinal, body]);
        break;
      }
      case CAT_GROUP_ENUM:
        entry = join([[6], named, body]);
        break;
      case CAT_GROUP_DOMAIN:
        entry = join([[7], named, body]);
        break;
      default: // CAT_GROUP_VIEW: catSplitKey admits no other group
        entry = join([[5], named, body]);
    }
    parts.push(entry);
    length += entry.length;
    ends.push(length);
  }
  if (!database) throw engineError("data_corrupted", "the catalog tree has no database entry");
  return {
    store,
    payload: join(parts),
    items: ends.length,
    ends,
    state,
    directory,
    functions,
    definitions,
  };
}

// catSplitKey splits a catalog key (format.md *Catalog*, *Keys*) into its group, the name its
// name_key encodes (empty for the database entry) and its suffix. A group above 14, a malformed or
// unterminated name_key, a suffix of the wrong length for the group, or a name that is not valid
// UTF-8 is corruption.
export function catSplitKey(key: Uint8Array): {
  group: number;
  name: string;
  suffix: Uint8Array;
} {
  const bad = (msg: string): never => {
    throw engineError("data_corrupted", msg);
  };
  if (key.length === 0) bad("empty catalog key");
  const group = key[0]!;
  if (group > CAT_GROUP_MAX) bad("unknown catalog entry group");
  if (group === CAT_GROUP_DATABASE) {
    if (key.length !== 1) bad("the catalog's database entry has a key longer than its group");
    return { group, name: "", suffix: EMPTY };
  }
  const raw: number[] = [];
  let i = 1;
  for (;;) {
    if (i >= key.length) bad("unterminated catalog key");
    const b = key[i]!;
    if (b !== 0) {
      raw.push(b);
      i++;
      continue;
    }
    if (i + 1 >= key.length) bad("unterminated catalog key");
    if (key[i + 1] === 0x01) {
      i += 2;
      break;
    }
    if (key[i + 1] !== 0xff) bad("malformed catalog key");
    raw.push(0);
    i += 2;
  }
  const suffix = key.subarray(i);
  if (suffix.length !== (group === CAT_GROUP_STATS ? 5 : 0))
    bad("a catalog key's suffix has the wrong length for its group");
  let name: string;
  try {
    name = UTF8_STRICT.decode(Uint8Array.from(raw));
  } catch {
    return bad("a catalog entry's name is not valid UTF-8");
  }
  return { group, name, suffix };
}

// adoptCatalogTree installs a loaded catalog tree in the snapshot the load built from it, which the
// tree then describes exactly.
export function adoptCatalogTree(snap: Snapshot, loaded: CatLoaded): void {
  snap.stores.set(CAT_STORE_KEY, loaded.store);
  const sync: CatSync = {
    root: catRootPage(loaded.store),
    tables: new Map(),
    types: new Map(),
    enums: new Map(),
    domains: new Map(),
    sequences: new Map(),
    views: new Map(),
    functions: new Map(),
    operators: new Map(),
    aggregates: new Map(),
    casts: new Map(),
    collations: new Map(),
    stats: new Map(),
    defaultCollation: snap.defaultCollation,
    state: new Map(),
    dir: TypeDirWriter.of(loaded.directory.map((e) => e.name)),
    dirEntries: loaded.directory.map((e) => ({ key: e.key, body: e.body })),
    grew: false,
  };
  for (const k of snap.tables.keys()) {
    sync.state.set(
      k,
      loaded.state.get(k) ?? { root: { page: 0, tag: NO_TAG }, rowCount: 0n, indexRoots: [] },
    );
  }
  fillSync(sync, snap, true, true, true, true, true, true);
  snap.catSync = sync;
}
