// GIN posting runs (spec/design/gin.md §4.5, format_version 47). Mirrors impl/rust/src/gin_runs.rs.
//
// A GIN entry tree stores each term's posting list as runs: one record key holds the term, the run's
// last (largest) storage key, then the run's earlier storage keys front-coded, then the coded length.
// The record keys of one term sort by their last storage key, so the run that holds — or would hold —
// a storage key k is the first record at or after term ‖ k, and every term's runs are the prefix range
// [term, successor(term)). A from-scratch build packs each posting list greedily, and maintenance
// edits one run at a time by the rules below, so the same statements produce the same records in
// every core.

import type { Meter } from "./cost.ts";
import { engineError } from "./errors.ts";
import { COOPERATE, shouldCooperate, runSync, type Steps } from "./execution.ts";
import { compareBytes, type KeyBound } from "./pmap.ts";
import type { TableStore } from "./storage.ts";

// GIN_RUN_MAX_BYTES is the longest run key maintenance builds by adding a storage key to a run
// (gin.md §4.5). A run of one storage key may be longer.
export const GIN_RUN_MAX_BYTES = 64;

function corrupt(): Error {
  return engineError("data_corrupted", "a GIN posting run is malformed");
}

function pushVarint(out: number[], v: number): void {
  for (;;) {
    const b = v & 0x7f;
    v >>>= 7;
    if (v === 0) {
      out.push(b);
      return;
    }
    out.push(b | 0x80);
  }
}

function sharedPrefix(a: Uint8Array, b: Uint8Array): number {
  let n = 0;
  while (n < a.length && n < b.length && a[n] === b[n]) n++;
  return n;
}

// ginEncodeRun is the run key of term over the ascending, distinct storage keys (non-empty):
// term ‖ last ‖ body ‖ u16 BE len(body), the body front-coding every key but the last, in ascending
// order, each as varint(shared) ‖ varint(suffix length) ‖ suffix against the previous key (the first
// against the last).
export function ginEncodeRun(term: Uint8Array, keys: Uint8Array[]): Uint8Array {
  const last = keys[keys.length - 1]!;
  const body: number[] = [];
  let prev = last;
  for (let i = 0; i < keys.length - 1; i++) {
    const k = keys[i]!;
    const shared = sharedPrefix(prev, k);
    pushVarint(body, shared);
    pushVarint(body, k.length - shared);
    for (let j = shared; j < k.length; j++) body.push(k[j]!);
    prev = k;
  }
  const out = new Uint8Array(term.length + last.length + body.length + 2);
  out.set(term, 0);
  out.set(last, term.length);
  out.set(body, term.length + last.length);
  out[out.length - 2] = (body.length >>> 8) & 0xff;
  out[out.length - 1] = body.length & 0xff;
  return out;
}

// Append the ascending storage keys of one run. A malformed run is XX001.
// A posting scan can append successive runs to a single list, while each
// run still uses its own last key as the first prefix source.
export function ginDecodeRun(
  termLen: number,
  run: Uint8Array,
  keys: Uint8Array[] = [],
): Uint8Array[] {
  const n = run.length;
  if (n < termLen + 3) throw corrupt();
  const bodyLen = (run[n - 2]! << 8) | run[n - 1]!;
  const bodyEnd = n - 2;
  const lastEnd = bodyEnd - bodyLen;
  if (lastEnd <= termLen) throw corrupt();
  const last = run.subarray(termLen, lastEnd);
  const body = run.subarray(lastEnd, bodyEnd);
  const first = keys.length;
  const cur = { at: 0 };
  let prev = last;
  while (cur.at < body.length) {
    const shared = readRunVarint(body, cur);
    const suffix = readRunVarint(body, cur);
    const at = cur.at;
    if (shared > prev.length || at + suffix > body.length || shared + suffix === 0) throw corrupt();
    const key = new Uint8Array(shared + suffix);
    // Integer keys have short prefixes and suffixes. Copy them without
    // constructing temporary typed-array views for every posting.
    if (shared <= 16) {
      for (let i = 0; i < shared; i++) key[i] = prev[i]!;
    } else key.set(prev.subarray(0, shared));
    if (suffix <= 16) {
      for (let i = 0; i < suffix; i++) key[shared + i] = body[at + i]!;
    } else key.set(body.subarray(at, at + suffix), shared);
    cur.at = at + suffix;
    if (keys.length > first && compareBytes(prev, key) >= 0) throw corrupt();
    keys.push(key);
    prev = key;
  }
  if (keys.length > first && compareBytes(prev, last) >= 0) throw corrupt();
  keys.push(last.slice());
  return keys;
}

// readRunVarint reads one run-body varint (at most three bytes) at cur.at, advancing it.
function readRunVarint(body: Uint8Array, cur: { at: number }): number {
  let v = 0;
  for (let shift = 0; shift < 21; shift += 7) {
    if (cur.at >= body.length) throw corrupt();
    const c = body[cur.at++]!;
    v |= (c & 0x7f) << shift;
    if ((c & 0x80) === 0) return v;
  }
  throw corrupt();
}

// ginRunPostings is a run key's posting count, counted from its tail without the term's length
// (spec/design/integrity-check.md §3.2): the body (its length in the last two bytes, after at least a
// term byte and a `last` byte) parses exactly as shared/suffix triples, each with shared + suffix > 0
// and the suffix within the body. One plus the triples. A run that does not parse is XX001.
export function ginRunPostings(run: Uint8Array): number {
  const n = run.length;
  if (n < 4) throw corrupt();
  const bodyLen = (run[n - 2]! << 8) | run[n - 1]!;
  if (n - 2 - bodyLen < 2) throw corrupt();
  const body = run.subarray(n - 2 - bodyLen, n - 2);
  const cur = { at: 0 };
  let count = 1;
  while (cur.at < body.length) {
    const shared = readRunVarint(body, cur);
    const suffix = readRunVarint(body, cur);
    if (cur.at + suffix > body.length || shared + suffix === 0) throw corrupt();
    cur.at += suffix;
    count++;
  }
  return count;
}

// ginPackRuns is the runs of term over ascending, distinct keys, packed greedily: a run takes each
// next key while its key stays within GIN_RUN_MAX_BYTES (a from-scratch build, gin.md §4.5).
export function ginPackRuns(term: Uint8Array, keys: Uint8Array[]): Uint8Array[] {
  const runs: Uint8Array[] = [];
  let start = 0;
  while (start < keys.length) {
    let end = start + 1;
    while (
      end < keys.length &&
      ginEncodeRun(term, keys.slice(start, end + 1)).length <= GIN_RUN_MAX_BYTES
    )
      end++;
    runs.push(ginEncodeRun(term, keys.slice(start, end)));
    start = end;
  }
  return runs;
}

// splitRuns is the runs of a run's key list after an edit: one run when it fits, else the first
// ceil(n/2) keys and the rest, each split again the same way until it fits or holds one key.
function splitRuns(term: Uint8Array, keys: Uint8Array[], out: Uint8Array[]): void {
  const run = ginEncodeRun(term, keys);
  if (run.length <= GIN_RUN_MAX_BYTES || keys.length === 1) {
    out.push(run);
    return;
  }
  const mid = Math.ceil(keys.length / 2);
  splitRuns(term, keys.slice(0, mid), out);
  splitRuns(term, keys.slice(mid), out);
}

function successor(p: Uint8Array): Uint8Array | null {
  const s = Array.from(p);
  while (s.length > 0) {
    const last = s.pop()!;
    if (last !== 0xff) {
      s.push(last + 1);
      return Uint8Array.from(s);
    }
  }
  return null;
}

function concat(a: Uint8Array, b: Uint8Array): Uint8Array {
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

// ginTermBound is the posting range of term: every run key that starts with it.
export function ginTermBound(term: Uint8Array): KeyBound {
  return { lo: term, loInc: true, hi: successor(term), hiInc: false };
}

// ginRunAtOrAfter is the first run key of term at or after term ‖ key — the run holding key if any
// holds it.
export function ginRunAtOrAfter(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
): Uint8Array | null {
  return runSync(ginRunAtOrAfterSteps(store, term, key));
}

export function ginRunAtOrAfterSteps(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
): Steps<Uint8Array | null> {
  const b = { ...ginTermBound(term), lo: concat(term, key) };
  return store.firstKeySteps(b, false);
}

function runBeforeSteps(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
): Steps<Uint8Array | null> {
  const b = { ...ginTermBound(term), hi: concat(term, key) };
  return store.firstKeySteps(b, true);
}

function* replaceRunSteps(store: TableStore, old: Uint8Array, runs: Uint8Array[]): Steps<void> {
  yield* store.removeSteps(old);
  // The replacement maxima are strictly between the neighbouring runs.
  for (const r of runs) yield* store.putSteps(r, []);
}

function searchKeys(keys: Uint8Array[], key: Uint8Array): { at: number; found: boolean } {
  let lo = 0;
  let hi = keys.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (compareBytes(keys[mid]!, key) < 0) lo = mid + 1;
    else hi = mid;
  }
  return { at: lo, found: lo < keys.length && compareBytes(keys[lo]!, key) === 0 };
}

// ginInsert adds the posting (term, key) (gin.md §4.5). The run at or after term ‖ key takes the key
// (it holds a larger last key), split in halves when it outgrows GIN_RUN_MAX_BYTES. A key above every
// run joins the term's last run when that run stays within the limit, else starts a new run. false
// when the posting is already present.
export function ginInsert(store: TableStore, term: Uint8Array, key: Uint8Array): boolean {
  return runSync(ginInsertSteps(store, term, key));
}

export function* ginInsertSteps(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
): Steps<boolean> {
  const run = yield* ginRunAtOrAfterSteps(store, term, key);
  if (run !== null) {
    const keys = ginDecodeRun(term.length, run);
    const { at, found } = searchKeys(keys, key);
    if (found) return false;
    keys.splice(at, 0, key.slice());
    const runs: Uint8Array[] = [];
    splitRuns(term, keys, runs);
    yield* replaceRunSteps(store, run, runs);
    return true;
  }
  const prev = yield* runBeforeSteps(store, term, key);
  if (prev !== null) {
    const keys = ginDecodeRun(term.length, prev);
    keys.push(key.slice());
    const grown = ginEncodeRun(term, keys);
    if (grown.length <= GIN_RUN_MAX_BYTES) {
      yield* replaceRunSteps(store, prev, [grown]);
      return true;
    }
  }
  return yield* store.insertSteps(ginEncodeRun(term, [key.slice()]), []);
}

// Common case: a short run of equal-width keys. Decode into one bounded
// buffer, retaining the maximum in slot zero. Validate the entire run even
// after finding the target. Unusual shapes use the general decoder below.
// null means absent, undefined requests the general path.
function removeFixedRun(
  term: Uint8Array,
  run: Uint8Array,
  key: Uint8Array,
): Uint8Array | null | undefined {
  const w = key.length;
  const end = run.length - 2;
  const start = term.length + w;
  if (
    run.length > GIN_RUN_MAX_BYTES ||
    !w ||
    start >= end ||
    run[end] !== 0 ||
    run[end + 1] !== end - start
  )
    return undefined;
  // A distinct fixed-width key needs at least two varints and one suffix byte.
  const keys = new Uint8Array(w * (1 + Math.floor((end - start) / 3)));
  keys.set(run.subarray(term.length, start));
  let removed = compareBytes(key, keys.subarray(0, w)) === 0 ? 0 : -1;
  let last = 0;
  for (let p = start; p < end; ) {
    const shared = run[p++]!;
    const suffix = run[p++]!;
    if (!suffix || shared + suffix !== w || p + suffix > end) return undefined;
    // In canonical front coding the first suffix byte determines the
    // order. The first body key compares against the maximum.
    if (last === 0 ? run[p]! >= keys[shared]! : run[p]! <= keys[last + shared]!) return undefined;
    const at = last + w;
    for (let i = 0; i < shared; i++) keys[at + i] = keys[last + i]!;
    for (let i = shared; i < w; i++) keys[at + i] = run[p++]!;
    let i = 0;
    while (i < w && keys[at + i] === key[i]) i++;
    if (i === w) removed = at;
    last = at;
  }
  if (compareBytes(keys.subarray(last, last + w), keys.subarray(0, w)) >= 0) throw corrupt();
  if (removed < 0) return null;

  // Recode against the surviving maximum, including when the old maximum
  // was itself removed. For equal widths the run can only shrink.
  const max = removed === 0 ? last : 0;
  let prev = max;
  let pos = start;
  const out = new Uint8Array(run.length);
  out.set(term);
  out.set(keys.subarray(max, max + w), term.length);
  for (let at = w; at <= last; at += w) {
    if (at === removed || at === max) continue;
    let shared = 0;
    while (shared < w && keys[prev + shared] === keys[at + shared]) shared++;
    out[pos++] = shared;
    out[pos++] = w - shared;
    for (let i = shared; i < w; i++) out[pos++] = keys[at + i]!;
    prev = at;
  }
  out[pos + 1] = pos - start;
  return out.subarray(0, pos + 2);
}

// ginRemove removes the posting (term, key) (gin.md §4.5): its run loses the key, and an emptied run is
// removed. false when the posting is absent.
export function ginRemove(store: TableStore, term: Uint8Array, key: Uint8Array): boolean {
  return runSync(ginRemoveSteps(store, term, key));
}

export function* ginRemoveSteps(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
): Steps<boolean> {
  const run = yield* ginRunAtOrAfterSteps(store, term, key);
  if (run === null) return false;
  const edited = removeFixedRun(term, run, key);
  if (edited === null) return false;
  if (edited !== undefined) {
    yield* replaceRunSteps(store, run, [edited]);
    return true;
  }
  const keys = ginDecodeRun(term.length, run);
  const { at, found } = searchKeys(keys, key);
  if (!found) return false;
  keys.splice(at, 1);
  const runs: Uint8Array[] = [];
  if (keys.length > 0) splitRuns(term, keys, runs);
  yield* replaceRunSteps(store, run, runs);
  return true;
}

// IndexEntry is one logical index entry with the length of its storage-key suffix.
export type IndexEntry = { key: Uint8Array; skeyLen: number };

// indexEntryInsert inserts one logical index entry (entry ends in a skeyLen-byte storage key). A GIN
// entry joins its term's posting runs (gin.md §4.5). An established GiST tree uses a metered path
// edit. Returns false when the entry is already present.
export function indexEntryInsert(
  istore: TableStore,
  kind: string,
  entry: Uint8Array,
  skeyLen: number,
  meter: Meter,
): boolean {
  return runSync(indexEntryInsertSteps(istore, kind, entry, skeyLen, meter));
}

export function indexEntryInsertSteps(
  istore: TableStore,
  kind: string,
  entry: Uint8Array,
  skeyLen: number,
  meter: Meter,
): Steps<boolean> {
  if (kind === "gin") {
    const split = entry.length - skeyLen;
    return ginInsertSteps(istore, entry.subarray(0, split), entry.subarray(split));
  }
  return istore.insertIndexEntrySteps(entry, meter);
}

// indexEntryRemove removes one logical index entry (see indexEntryInsert). false when it is absent.
export function indexEntryRemove(
  istore: TableStore,
  kind: string,
  entry: Uint8Array,
  skeyLen: number,
  meter: Meter,
): boolean {
  return runSync(indexEntryRemoveSteps(istore, kind, entry, skeyLen, meter));
}

export function indexEntryRemoveSteps(
  istore: TableStore,
  kind: string,
  entry: Uint8Array,
  skeyLen: number,
  meter: Meter,
): Steps<boolean> {
  if (kind === "gin") {
    const split = entry.length - skeyLen;
    return ginRemoveSteps(istore, entry.subarray(0, split), entry.subarray(split));
  }
  return istore.removeIndexEntrySteps(entry, meter);
}

// sortIndexEntries sorts entries by key (then storage-key length), the build order.
export function sortIndexEntries(entries: IndexEntry[]): void {
  entries.sort((a, b) => compareBytes(a.key, b.key) || a.skeyLen - b.skeyLen);
}

// indexBuildInsert fills an empty index store from its complete entry list, sorted by entry key
// (indexes.md §1): each entry its own record, or for GIN each term's storage keys packed greedily into
// posting runs (gin.md §4.5). Every insert is a right-edge append, so the built tree's shape is a
// function of the entry set — part of the byte contract.
export function indexBuildInsert(istore: TableStore, kind: string, entries: IndexEntry[]): void {
  return runSync(indexBuildInsertSteps(istore, kind, entries));
}

export function* indexBuildInsertSteps(
  istore: TableStore,
  kind: string,
  entries: IndexEntry[],
): Steps<void> {
  const dup = () =>
    engineError("data_corrupted", "index entry keys are unique (storage-key suffix)");
  if (kind !== "gin") {
    for (const e of entries) {
      if (shouldCooperate()) yield COOPERATE;
      if (!(yield* istore.insertSteps(e.key, []))) throw dup();
    }
    return;
  }
  let i = 0;
  while (i < entries.length) {
    if (shouldCooperate()) yield COOPERATE;
    const first = entries[i]!;
    const term = first.key.subarray(0, first.key.length - first.skeyLen);
    const keys: Uint8Array[] = [];
    let j = i;
    for (; j < entries.length; j++) {
      const e = entries[j]!;
      const split = e.key.length - e.skeyLen;
      if (compareBytes(e.key.subarray(0, split), term) !== 0) break;
      keys.push(e.key.subarray(split));
    }
    for (const run of ginPackRuns(term, keys))
      if (!(yield* istore.insertSteps(run, []))) throw dup();
    i = j;
  }
}
