// GIN posting runs (spec/design/gin.md §4.5, format_version 93). Mirrors impl/rust/src/gin_runs.rs.
//
// A GIN entry tree stores each term's posting list as runs: one record key holds the term, the run's
// last (largest) storage key, the earlier keys as reverse gaps or front-coded suffixes, then a trailer.
// The record keys of one term sort by their last storage key, so the run that holds — or would hold —
// a storage key k is the first record at or after term ‖ k, and every term's runs are the prefix range
// [term, successor(term)). A from-scratch build packs each posting list greedily, and maintenance
// edits one run at a time by the rules below, so the same statements produce the same records in
// every core.

import type { Meter } from "./cost.ts";
import { prefixSuccessor } from "./encoding.ts";
import { engineError } from "./errors.ts";
import { COOPERATE, shouldCooperate, runSync, type Steps } from "./execution.ts";
import { checkGistEntry } from "./gist.ts";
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

// Keep storage keys as two unsigned words. A Number cannot represent
// every 64-bit key, even when the individual gaps fit in one byte.
function word(b: Uint8Array, i: number): number {
  return ((b[i]! << 24) | (b[i + 1]! << 16) | (b[i + 2]! << 8) | b[i + 3]!) >>> 0;
}

function putWord(b: Uint8Array, i: number, v: number): void {
  b[i] = v >>> 24;
  b[i + 1] = v >>> 16;
  b[i + 2] = v >>> 8;
  b[i + 3] = v;
}

// Subtract the low words with borrow, then emit the positive difference
// as unsigned LEB128. A null output measures the same encoding.
function putGap(out: Uint8Array | null, at: number, high: number, low: number): number {
  if (low < 0) {
    low >>>= 0;
    high--;
  }
  if (high < 0 || (high === 0 && low === 0)) throw corrupt();
  if (!out) return at + Math.ceil((high ? 64 - Math.clz32(high) : 32 - Math.clz32(low)) / 7);
  while (high || low >= 128) {
    out[at++] = (low & 127) | 128;
    low = ((low >>> 7) | (high << 25)) >>> 0;
    high >>>= 7;
  }
  out[at++] = low;
  return at;
}

// Gap bodies are always bounded by the 64-byte run limit, except
// during a trial encode before splitting. A singleton has no flag.
const GAP_FLAG = 0x80;

function finishGaps(out: Uint8Array, start: number, end: number): Uint8Array {
  out[end] = end === start ? 0 : GAP_FLAG;
  out[end + 1] = end - start;
  return out.slice(0, end + 2);
}

// A cursor starts at the full maximum and visits the other keys in
// descending order. Validate before subtracting, including bit 63.
class GapCursor {
  high: number;
  low: number;
  at: number;

  constructor(run: Uint8Array, start: number) {
    this.high = word(run, start - 8);
    this.low = word(run, start - 4);
    this.at = start;
  }

  next(run: Uint8Array): void {
    // Common posting lists have one-byte gaps. All callers begin a
    // step only while there is another body byte.
    const first = run[this.at]!;
    if (first > 0 && first < 128 && first <= this.low) {
      this.low -= first;
      this.at++;
      return;
    }
    let high = 0;
    let low = 0;
    for (let shift = 0; ; shift += 7) {
      if (this.at >= run.length - 2) throw corrupt();
      const byte = run[this.at++]!;
      if (shift === 63 && byte > 1) throw corrupt();
      const digit = byte & 127;
      if (shift < 32) {
        low |= digit << shift;
        if (shift === 28) high = digit >>> 4;
      } else high |= digit << (shift - 32);
      if (byte < 128) {
        if (!byte) throw corrupt(); // zero or a redundant final group
        break;
      }
    }
    low >>>= 0;
    high >>>= 0;
    if (this.low < low) high++;
    if (high > this.high) throw corrupt();
    this.low = (this.low - low) >>> 0;
    this.high -= high;
  }
}

// ginEncodeRun emits term ‖ last ‖ body ‖ trailer over ascending,
// distinct keys. Only a run made entirely of eight-byte keys uses
// gaps. Mixed widths always use the original front coding.
export function ginEncodeRun(term: Uint8Array, keys: Uint8Array[]): Uint8Array {
  const last = keys[keys.length - 1]!;
  if (keys.length > 1 && keys.every((k) => k.length === 8)) {
    const start = term.length + 8;
    const out = new Uint8Array(start + (keys.length - 1) * 10 + 2);
    out.set(term);
    out.set(last, term.length);
    let at = start;
    let high = word(last, 0);
    let low = word(last, 4);
    for (let i = keys.length - 2; i >= 0; i--) {
      const k = keys[i]!;
      const h = word(k, 0);
      const l = word(k, 4);
      at = putGap(out, at, high - h, low - l);
      high = h;
      low = l;
    }
    return finishGaps(out, start, at);
  }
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

// Without a known term length, require at least one byte each for the
// term and maximum (eight for a gap run's maximum). All multi-posting
// runs fit 64 bytes, so the trailer's high byte holds only the flag.
function runBodyStart(termLen: number | null, run: Uint8Array): number {
  const n = run.length;
  const flag = run[n - 2];
  const bodyLen = run[n - 1]!;
  if (n < 3 || (flag !== 0 && flag !== GAP_FLAG)) throw corrupt();
  if (bodyLen && n > GIN_RUN_MAX_BYTES) throw corrupt();
  const start = n - 2 - bodyLen;
  if (start <= (termLen ?? 1)) throw corrupt();
  if (flag && (!bodyLen || (termLen === null ? start < 9 : start !== termLen + 8))) throw corrupt();
  return start;
}

// A GIN leaf split copies up term ‖ last. Changes to the body alone
// cannot move a record across that boundary (gin.md §4.5).
export function ginRunSeparator(run: Uint8Array): Uint8Array {
  return run.slice(0, runBodyStart(null, run));
}

// Skip scans already own the candidate keys. Match them directly
// against the descending postings instead of materializing a whole
// dense run for each probe. False leaves the ordinary decoder in charge.
export function ginMatchGaps(
  termLen: number,
  run: Uint8Array,
  group: Uint8Array[],
  start: number,
  end: number,
  found: Uint8Array[],
): boolean {
  if (run[run.length - 2] !== GAP_FLAG) return false;
  for (let i = start; i < end; i++) if (group[i]!.length !== 8) return false;
  const cur = new GapCursor(run, runBodyStart(termLen, run));
  const first = found.length;
  for (let i = end - 1; i >= start; i--) {
    const key = group[i]!;
    const high = word(key, 0);
    const low = word(key, 4);
    while (cur.at < run.length - 2 && (cur.high > high || (cur.high === high && cur.low > low)))
      cur.next(run);
    if (cur.high === high && cur.low === low) found.push(key);
  }
  // Validate the remaining gaps even after the last hit.
  while (cur.at < run.length - 2) cur.next(run);
  reverseFrom(found, first);
  return true;
}

// Reverse only this run's contribution, preserving earlier runs.
function reverseFrom(keys: Uint8Array[], first: number): void {
  for (let i = first, j = keys.length - 1; i < j; i++, j--) {
    const t = keys[i]!;
    keys[i] = keys[j]!;
    keys[j] = t;
  }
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
  if (run[run.length - 2] === GAP_FLAG) {
    const cur = new GapCursor(run, lastEnd);
    const first = keys.length;
    for (;;) {
      const key = new Uint8Array(8);
      putWord(key, 0, cur.high);
      putWord(key, 4, cur.low);
      keys.push(key);
      if (cur.at === run.length - 2) break;
      cur.next(run);
    }
    reverseFrom(keys, first);
    return keys;
  }
  const last = run.subarray(termLen, lastEnd);
  const body = run.subarray(lastEnd, run.length - 2);
  const first = keys.length;
  const cur = { at: 0 };
  let prev = last;
  let allEight = last.length === 8;
  while (cur.at < body.length) {
    const shared = readRunVarint(body, cur);
    const suffix = readRunVarint(body, cur);
    const at = cur.at;
    if (shared > prev.length || at + suffix > body.length || shared + suffix === 0) throw corrupt();
    if (suffix > 0 && prev[shared] === body[at]) throw corrupt();
    if (shared + suffix !== 8) allEight = false;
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
  if (keys.length > first && (allEight || compareBytes(prev, last) >= 0)) throw corrupt();
  keys.push(last.slice());
  return keys;
}

// In a bounded run, every front-coded prefix or suffix length fits
// a single byte. Longer representations would be non-minimal.
function readRunVarint(body: Uint8Array, cur: { at: number }): number {
  if (cur.at >= body.length || body[cur.at]! >= 128) throw corrupt();
  return body[cur.at++]!;
}

// Count and structurally validate postings without the term length
// (integrity-check.md §3.2). The agreement probe also decodes the run
// with the actual term length and checks its ordering and codec.
export function ginRunPostings(run: Uint8Array): number {
  const start = runBodyStart(null, run);
  let count = 1;
  if (run[run.length - 2] === GAP_FLAG) {
    const cur = new GapCursor(run, start);
    while (cur.at < run.length - 2) {
      cur.next(run);
      count++;
    }
    return count;
  }
  const body = run.subarray(start, run.length - 2);
  const cur = { at: 0 };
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

// Maintain both sizes so appending a different-width key can switch
// from gaps to front coding without rescanning the run. Front coding
// bases the first key on the new maximum and keeps the old adjacencies.
class RunSize {
  deltas = 0;
  gaps = 0;

  // A stored run need not be a greedy build. Its intermediate prefixes
  // may be larger than the final run, so count every old adjacency.
  add(last: Uint8Array, key: Uint8Array): void {
    this.deltas += deltaSize(last, key);
    if (this.gaps >= 0 && last.length === 8 && key.length === 8) {
      this.gaps = putGap(
        null,
        this.gaps,
        word(key, 0) - word(last, 0),
        word(key, 4) - word(last, 4),
      );
    } else this.gaps = -1;
  }

  // A failed append ends the run and the caller resets the sizer.
  append(termLen: number, first: Uint8Array, last: Uint8Array, key: Uint8Array): boolean {
    const base = termLen + key.length + 2;
    if (base >= GIN_RUN_MAX_BYTES || first.length > GIN_RUN_MAX_BYTES) return false;
    const prior = this.deltas;
    this.add(last, key);
    const body = this.gaps >= 0 ? this.gaps : prior + deltaSize(key, first);
    return base + body <= GIN_RUN_MAX_BYTES;
  }
}

// ginPackRuns is the runs of term over ascending, distinct keys, packed greedily: a run takes each
// next key while its key stays within GIN_RUN_MAX_BYTES (a from-scratch build, gin.md §4.5).
export function ginPackRuns(term: Uint8Array, keys: Uint8Array[]): Uint8Array[] {
  const runs: Uint8Array[] = [];
  let start = 0;
  while (start < keys.length) {
    let end = start + 1;
    const size = new RunSize();
    while (end < keys.length && size.append(term.length, keys[start]!, keys[end - 1]!, keys[end]!))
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

// Removing a key from a gap run can only shorten the body or join
// two gaps. Walk the whole run to validate it, copying surviving keys
// into a bounded encoded buffer without allocating per posting.
function removeGapRun(
  term: Uint8Array,
  run: Uint8Array,
  key: Uint8Array,
  offset: number,
  scratch?: Uint8Array,
): Uint8Array | null {
  const start = runBodyStart(term.length, run);
  const cur = new GapCursor(run, start);
  const high = word(key, offset);
  const low = word(key, offset + 4);
  const out = scratch ?? new Uint8Array(run.length);
  out.set(term);
  let prevHigh = -1;
  let prevLow = 0;
  let at = start;
  let removed = false;
  for (;;) {
    if (cur.high === high && cur.low === low) {
      removed = true;
    } else {
      if (prevHigh < 0) {
        putWord(out, term.length, cur.high);
        putWord(out, term.length + 4, cur.low);
      } else {
        at = putGap(out, at, prevHigh - cur.high, prevLow - cur.low);
      }
      prevHigh = cur.high;
      prevLow = cur.low;
    }
    if (cur.at === run.length - 2) break;
    cur.next(run);
  }
  return removed ? finishGaps(out, start, at) : null;
}

// A front-coded fixed-width key and its shared length use w+1 scratch bytes. Each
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
  if (w === 8) {
    // An eight-byte request can also be part of a mixed-width front
    // run. Only its general decoder can validate the codec choice.
    if (run[end] !== GAP_FLAG) return undefined;
    return removeGapRun(term, run, key, offset, scratch);
  }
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
  if (kind === "gist") checkGistEntry(entry.length, skeyLen, istore.pageCap());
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
    const size = new RunSize();
    for (let j = 1; j < oldCount; j++) size.add(keys[j - 1]!, keys[j]!);
    while (i < end) {
      const key = entries[i]!.key.subarray(term.length);
      if (keys.length) {
        const last = keys[keys.length - 1]!;
        if (compareBytes(last, key) === 0) return false;
        if (!size.append(term.length, keys[0]!, last, key)) break;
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
      if (kind === "gist") checkGistEntry(e.key.length, e.skeyLen, istore.pageCap());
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
