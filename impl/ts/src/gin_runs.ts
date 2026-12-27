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
import { prefixSuccessor } from "./encoding.ts";
import { engineError } from "./errors.ts";
import { COOPERATE, shouldCooperate, runSync, type Steps } from "./execution.ts";
import { compareBytes, type IndexKeyEdit, type KeyBound, type PNode } from "./pmap.ts";
import type { TableStore } from "./storage.ts";

// GIN_RUN_MAX_BYTES is the longest run key maintenance builds by adding a storage key to a run
// (gin.md §4.5). A run of one storage key may be longer.
export const GIN_RUN_MAX_BYTES = 64;

// Posting order and window boundaries are part of the tree shape (gin.md §5.1).
export const GIN_BATCH_MIN = 64;
export const GIN_BATCH_MAX = 1024;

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

// The body follows the uncompressed maximum. A malformed run is XX001.
function runBodyStart(termLen: number, run: Uint8Array): number {
  const n = run.length;
  if (n < termLen + 3) throw corrupt();
  const bodyLen = (run[n - 2]! << 8) | run[n - 1]!;
  const lastEnd = n - 2 - bodyLen;
  if (lastEnd <= termLen) throw corrupt();
  return lastEnd;
}

// Append the ascending storage keys of one run. A posting scan can append
// successive runs to a single list, while each run still uses its own last
// key as the first prefix source.
export function ginDecodeRun(
  termLen: number,
  run: Uint8Array,
  keys: Uint8Array[] = [],
): Uint8Array[] {
  const lastEnd = runBodyStart(termLen, run);
  const last = run.subarray(termLen, lastEnd);
  const body = run.subarray(lastEnd, run.length - 2);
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

// In a multi-posting run that fits 64 bytes each length fits one byte.
function deltaSize(prev: Uint8Array, key: Uint8Array): number {
  return 2 + key.length - sharedPrefix(prev, key);
}

// The new maximum is stored in full. The body is the first key relative
// to it, then all adjacent deltas among the previous keys (gin.md §5.1).
function fitsAppend(termLen: number, first: Uint8Array, deltas: number, key: Uint8Array): boolean {
  const base = termLen + key.length + 2 + deltas;
  return (
    base < GIN_RUN_MAX_BYTES &&
    first.length <= GIN_RUN_MAX_BYTES &&
    base + deltaSize(key, first) <= GIN_RUN_MAX_BYTES
  );
}

// ginPackRuns is the runs of term over ascending, distinct keys, packed greedily: a run takes each
// next key while its key stays within GIN_RUN_MAX_BYTES (a from-scratch build, gin.md §4.5).
export function ginPackRuns(term: Uint8Array, keys: Uint8Array[]): Uint8Array[] {
  const runs: Uint8Array[] = [];
  let start = 0;
  while (start < keys.length) {
    let end = start + 1;
    let deltas = 0;
    while (end < keys.length && fitsAppend(term.length, keys[start]!, deltas, keys[end]!)) {
      deltas += deltaSize(keys[end - 1]!, keys[end]!);
      end++;
    }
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

function concat(a: Uint8Array, b: Uint8Array): Uint8Array {
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

// ginTermBound is the posting range of term: every run key that starts with it.
export function ginTermBound(term: Uint8Array): KeyBound {
  return { lo: term, loInc: true, hi: prefixSuccessor(term), hiInc: false };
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
  if (
    runs.length === 1 &&
    old.length <= GIN_RUN_MAX_BYTES &&
    runs[0]!.length <= GIN_RUN_MAX_BYTES
  ) {
    // A single bounded edit within the caller's checkpoint. The leaf
    // checks its original extrema and available space before growing.
    yield* store.editIndexKeysSteps([{ key: old, replacement: runs[0]!, slot: -1 }]);
    return;
  }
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
  if (run !== null) return yield* insertIntoRunSteps(store, term, key, run);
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

function* insertIntoRunSteps(
  store: TableStore,
  term: Uint8Array,
  key: Uint8Array,
  run: Uint8Array,
): Steps<boolean> {
  const keys = ginDecodeRun(term.length, run);
  const { at, found } = searchKeys(keys, key);
  if (found) return false;
  keys.splice(at, 0, key);
  const runs: Uint8Array[] = [];
  splitRuns(term, keys, runs);
  yield* replaceRunSteps(store, run, runs);
  return true;
}

// A fixed-width key and its shared length use w+1 scratch bytes. Each
// body key takes at least three encoded bytes, so at most
// (w+1) * (1 + (62-w)/3) <= 363 bytes suffice. Reserve a further
// 64 bytes for the replacement, copying out only the final record.
const FIXED_SCRATCH = GIN_RUN_MAX_BYTES * 7;

// Validate the entire run even after finding the target. Unusual shapes
// use the general decoder below.
// null means absent, undefined requests the general path.
function removeFixedRun(
  term: Uint8Array,
  run: Uint8Array,
  key: Uint8Array,
  offset: number,
  scratch?: Uint8Array,
): Uint8Array | null | undefined {
  const w = key.length - offset;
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
  const stride = w + 1;
  const base = GIN_RUN_MAX_BYTES;
  const keys = scratch ?? new Uint8Array(base + stride * (1 + Math.floor((end - start) / 3)));
  for (let i = 0; i < w; i++) keys[base + i] = run[term.length + i]!;
  let matched = 0;
  while (matched < w && keys[base + matched] === key[offset + matched]) matched++;
  let removed = matched === w ? base : -1;
  let last = base;
  for (let p = start; p < end; ) {
    const shared = run[p++]!;
    const suffix = run[p++]!;
    if (!suffix || shared + suffix !== w || p + suffix > end) return undefined;
    // In canonical front coding the first suffix byte determines the
    // order. The first body key compares against the maximum.
    const prev = keys[last + shared]!;
    if (last === base ? run[p]! >= prev : run[p]! <= prev) return undefined;
    const at = last + stride;
    for (let i = 0; i < shared; i++) keys[at + i] = keys[last + i]!;
    for (let i = shared; i < w; i++) keys[at + i] = run[p++]!;
    keys[at + w] = shared;
    // Only the changed suffix can alter the known target prefix.
    if (removed < 0 && shared <= matched) {
      matched = shared;
      while (matched < w && keys[at + matched] === key[offset + matched]) matched++;
      if (matched === w) removed = at;
    }
    last = at;
  }
  let i = 0;
  while (i < w && keys[last + i] === keys[base + i]) i++;
  if (i === w || keys[last + i]! > keys[base + i]!) throw corrupt();
  if (removed < 0) return null;

  // Only a posting with a changed predecessor needs a fresh prefix.
  // The first posting's predecessor is the surviving maximum.
  const max = removed === base ? last : base;
  let prev = max;
  let pos = start;
  keys.set(term);
  keys.copyWithin(term.length, max, max + w);
  for (let at = base + stride; at <= last; at += stride) {
    if (at === removed || at === max) continue;
    let shared = keys[at + w]!;
    if (prev + stride !== at) {
      shared = 0;
      while (shared < w && keys[prev + shared] === keys[at + shared]) shared++;
    }
    keys[pos++] = shared;
    keys[pos++] = w - shared;
    for (let i = shared; i < w; i++) keys[pos++] = keys[at + i]!;
    prev = at;
  }
  keys[pos] = 0;
  keys[pos + 1] = pos - start;
  return keys.slice(0, pos + 2);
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
  const replacements = removeFromRun(term, key, run);
  if (replacements === null) return false;
  yield* replaceRunSteps(store, run, replacements);
  return true;
}

// null means unchanged, an empty array means the record disappears.
function removeFromRun(
  term: Uint8Array,
  key: Uint8Array,
  run: Uint8Array,
  offset = 0,
  scratch?: Uint8Array,
): Uint8Array[] | null {
  const edited = removeFixedRun(term, run, key, offset, scratch);
  if (edited === null) return null;
  if (edited !== undefined) return [edited];
  const keys = ginDecodeRun(term.length, run);
  const { at, found } = searchKeys(keys, offset ? key.subarray(offset) : key);
  if (!found) return null;
  keys.splice(at, 1);
  const runs: Uint8Array[] = [];
  if (keys.length > 0) splitRuns(term, keys, runs);
  return runs;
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

// The seek and request group already established the same term.
// Compare only the storage keys, excluding the run's encoded body.
function throughMaximum(entry: Uint8Array, run: Uint8Array, start: number, end: number): boolean {
  const n = Math.min(entry.length, end);
  for (let i = start; i < n; i++) {
    if (entry[i] !== run[i]) return entry[i]! < run[i]!;
  }
  return entry.length <= end;
}

// Phase-two GIN maintenance owns the prepared keys. Sort only a bounded
// window of references. The last short window keeps the scalar edit order.
export function* ginBatchSteps(
  store: TableStore,
  entries: IndexEntry[],
  edit: "insert" | "remove",
  meter: Meter,
): Steps<boolean> {
  for (let start = 0; start < entries.length; start += GIN_BATCH_MAX) {
    meter.guard();
    const window =
      entries.length <= GIN_BATCH_MAX ? entries : entries.slice(start, start + GIN_BATCH_MAX);
    if (window.length < GIN_BATCH_MIN) {
      for (const e of window) {
        if (shouldCooperate()) yield COOPERATE;
        if (edit === "remove") yield* indexEntryRemoveSteps(store, "gin", e.key, e.skeyLen, meter);
        else if (!(yield* indexEntryInsertSteps(store, "gin", e.key, e.skeyLen, meter)))
          return false;
      }
      continue;
    }
    sortIndexEntries(window);
    // Across terms, sorted removals only move forward. Buffered old runs
    // cannot satisfy any later seek in the same window (gin.md §5.2).
    const pending: IndexKeyEdit[] = [];
    const scratch = edit === "remove" ? new Uint8Array(FIXED_SCRATCH) : undefined;
    const cursor: { leaf: PNode | null; slot: number } = { leaf: null, slot: 0 };
    for (let i = 0; i < window.length; ) {
      const first = window[i]!;
      const term = first.key.subarray(0, first.key.length - first.skeyLen);
      let end = i + 1;
      while (end < window.length) {
        const next = window[end]!;
        if (
          next.key.length - next.skeyLen !== term.length ||
          sharedPrefix(term, next.key) !== term.length
        )
          break;
        end++;
      }
      const bound = ginTermBound(term);
      while (i < end) {
        if (shouldCooperate()) yield COOPERATE;
        meter.guard();
        const entry = window[i]!.key;
        bound.lo = entry;
        const run =
          edit === "remove"
            ? yield* store.seekRunSteps(bound, cursor)
            : yield* store.firstKeySteps(bound, false);
        if (run === null) {
          if (edit === "insert" && !(yield* appendTailSteps(store, term, window, i, end, meter)))
            return false;
          i = end;
        } else if (edit === "insert") {
          // Interior splits affect the next insertion, so do each in order.
          if (!(yield* insertIntoRunSteps(store, term, entry.subarray(term.length), run)))
            return false;
          i++;
        } else {
          // A malformed maximum could be a prefix of the request and
          // satisfy the seek only because the body bytes follow it.
          const lastEnd = runBodyStart(term.length, run);
          const from = i;
          while (i < end && throughMaximum(window[i]!.key, run, term.length, lastEnd)) i++;
          if (from === i) throw corrupt();
          const runs =
            i === from + 1
              ? removeFromRun(term, entry, run, term.length, scratch)
              : subtractRun(term, run, window, from, i);
          if (runs === null) continue;
          if (
            run.length <= GIN_RUN_MAX_BYTES &&
            (runs.length === 0 || (runs.length === 1 && runs[0]!.length <= run.length))
          ) {
            pending.push({ key: run, replacement: runs[0] ?? null, slot: cursor.slot });
          } else {
            cursor.leaf = null;
            if (pending.length) {
              yield* store.editIndexKeysSteps(pending, meter);
              pending.length = 0;
            }
            meter.guard();
            yield* replaceRunSteps(store, run, runs);
          }
        }
      }
    }
    cursor.leaf = null;
    if (pending.length) yield* store.editIndexKeysSteps(pending, meter);
  }
  return true;
}

// Validate the entire run, then merge the sorted requests against its
// postings. Keep survivors in the same buffer, including across missing keys.
function subtractRun(
  term: Uint8Array,
  run: Uint8Array,
  entries: IndexEntry[],
  i: number,
  end: number,
): Uint8Array[] | null {
  const keys = ginDecodeRun(term.length, run);
  let kept = 0;
  let request = entries[i]!.key.subarray(term.length);
  for (const key of keys) {
    while (i < end && compareBytes(request, key) < 0) {
      if (++i < end) request = entries[i]!.key.subarray(term.length);
    }
    if (i === end || compareBytes(request, key) !== 0) keys[kept++] = key;
  }
  if (kept === keys.length) return null;
  keys.length = kept;
  const runs: Uint8Array[] = [];
  if (kept) splitRuns(term, keys, runs);
  return runs;
}

// Every remaining key of this term exceeds its old maximum. Grow the
// existing tail if it fits, then publish each new run only when complete.
function* appendTailSteps(
  store: TableStore,
  term: Uint8Array,
  entries: IndexEntry[],
  start: number,
  end: number,
  meter: Meter,
): Steps<boolean> {
  let tail = yield* store.firstKeySteps(
    { lo: term, loInc: true, hi: entries[start]!.key, hiInc: false },
    true,
  );
  const keys = tail === null ? [] : ginDecodeRun(term.length, tail);
  let i = start;
  while (i < end) {
    if (shouldCooperate()) yield COOPERATE;
    meter.guard();
    const oldCount = keys.length;
    let deltas = 0;
    for (let j = 1; j < oldCount; j++) deltas += deltaSize(keys[j - 1]!, keys[j]!);
    while (i < end) {
      const key = entries[i]!.key.subarray(term.length);
      if (keys.length) {
        const last = keys[keys.length - 1]!;
        if (compareBytes(last, key) === 0) return false;
        if (!fitsAppend(term.length, keys[0]!, deltas, key)) break;
        deltas += deltaSize(last, key);
      }
      keys.push(key);
      i++;
    }
    if (keys.length > oldCount) {
      const run = ginEncodeRun(term, keys);
      if (tail !== null) yield* replaceRunSteps(store, tail, [run]);
      else if (!(yield* store.insertSteps(run, []))) return false;
    }
    tail = null;
    keys.length = 0;
  }
  return true;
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
