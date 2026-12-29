// GiST access method — the operation-deterministic R-tree (spec/design/gist.md).
//
// A GiST index covers ONE OR MORE columns (gist.md §4/§7), each with its own opclass. The opclasses
// this feature ships: range_ops (GX1) over a range column accelerating && and @>, and the scalar `=`
// opclass (GX2, the in-core btree_gist equivalent) over a fixed-width keyable scalar column
// accelerating =. A range_ops component bound is the row's exact range (leaf) / covering union
// (interior) via encodeRangeBody; a scalar `=` component bound is [min,max] over the ORDER-PRESERVING
// KEY ENCODING (gist.md §6) — the executor encodes a value to its key bytes and the tree only ever
// COMPARES those bytes (no decode, no per-type comparator, no collation; the fixed-width set).
//
// A MULTI-COLUMN index (GX3, the backing structure of an EXCLUDE constraint, gist.md §7) carries one
// component bound per column — its tree bound is the TUPLE of per-column bounds, compared
// lexicographically, unioned componentwise, and descended/rechecked by the conjunction (descend iff
// EVERY column's component is consistent). A single-column index is the one-component case, and its
// on-disk bytes are unchanged by this generalization (a one-element tuple encodes to exactly the
// single component's bytes — the GX1/GX2 goldens hold).
//
// Fresh builds pack canonical leaf order. Equal covers always keep slot order,
// so path copying never needs an unchanged child's subtree to break a tie (gist.md §3).

import type { ColType } from "./catalog.ts";
import { engineError } from "./errors.ts";
import { COOPERATE, runSync, shouldCooperate, type Steps } from "./execution.ts";
import { type Cap, capEncrypted, capFirstBody, RESERVE, TAG_LEN } from "./cap.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY } from "./costs.ts";
import type { SharedPaging } from "./paging.ts";
import {
  encodeRangeBody,
  fixedValueWidth,
  MAX_TREE_DEPTH,
  parsePage,
  readRangeBody,
  type TreeRef,
} from "./format.ts";
import { cmpBound, rangeContains, rangeOverlaps, rangeTotalCmp, rangeUnion } from "./range.ts";
import type { Value } from "./value.ts";
import type { HostGistEntry } from "./host_type.ts";

// An interior entry's child pointer, counted at its encrypted width in every file.
const CHILD_PTR = 4 + TAG_LEN;

// gistNodeCap is the bytes of entries a GiST node holds (gist.md §4.1): the payload of an encrypted
// page, with every child pointer counted at its encrypted width. A plaintext tree therefore has the
// shape of its encrypted copy, and a rekey can rewrite it node for node.
export function gistNodeCap(cap: Cap): number {
  return capEncrypted(cap) ? cap.c : cap.c - RESERVE;
}

// gistMaxCover is the longest covering bound an interior entry may hold: two entries fit any node, so
// every level of a tree is smaller than the one below it.
function gistMaxCover(nodeCap: number): number {
  return Math.floor(nodeCap / 2) - 2 - CHILD_PTR;
}

function checkSize(size: number, limit: number): void {
  if (size > limit) {
    throw engineError(
      "program_limit_exceeded",
      `index row size ${size} exceeds maximum ${limit} for index`,
    );
  }
}

// checkGistEntry refuses a bound or entry over its limit, before the flat store's own cap can.
export function checkGistEntry(entryLen: number, skeyLen: number, cap: Cap): void {
  const nodeCap = gistNodeCap(cap);
  checkSize(entryLen - skeyLen, gistMaxCover(nodeCap));
  checkSize(4 + entryLen, nodeCap);
}

// GiST page types (gist.md §4.1, format.md *Page header*).
export const PAGE_GIST_LEAF = 5;
export const PAGE_GIST_INTERIOR = 6;

// The query operator a GiST opclass serves. range_ops accelerates "overlaps" (&&) and "contains"
// (@>); the scalar `=` opclass accelerates "equal" (=). A multi-column probe supplies one per column.
// "host" is a host opclass's operator (host-types.md §7): the query carries the symbol, and descent
// and the leaf both ask the opclass's consistent; the scan's residual filter rechecks.
export type GistStrategy = "overlaps" | "contains" | "equal" | "host";

// The operator class of one column — the only type-specific part (gist.md §2). Range is range_ops
// over a range column whose element ColType is elem; Scalar is the `=` opclass over a fixed-width
// keyable scalar (whose bound is opaque key bytes the executor produces — no element type). A
// multi-column index threads one per column.
// A host type's opclass (host-types.md §7) carries its registered (or placeholder) GiST entry.
export type GistOpclass =
  | { scalar: false; elem: ColType; host?: undefined }
  | { scalar: true; host?: undefined }
  | { scalar: false; host: HostGistEntry };

export const GIST_SCALAR_OPCLASS: GistOpclass = { scalar: true };
export function gistRangeOpclass(elem: ColType): GistOpclass {
  return { scalar: false, elem };
}

// gistOpsUsable reports whether every host opclass of a GiST index has its routines.
export function gistOpsUsable(ops: readonly GistOpclass[]): boolean {
  return ops.every((op) => op.host === undefined || op.host.usable());
}

// rangeElemCol interns the element descriptors. Host entries and range
// element types can therefore both be compared by identity.
export function sameGistOps(a: GistOpclass[], b: GistOpclass[]): boolean {
  return (
    a.length === b.length &&
    a.every((op, i) => {
      const other = b[i]!;
      if ("elem" in op) return "elem" in other && op.elem === other.elem;
      return op.scalar === other.scalar && op.host === other.host;
    })
  );
}

type RangeVal = Value & { kind: "range" };

// One column's bounding key: a range value (range_ops) or a [min,max] pair over the order-preserving
// key encoding (scalar `=`). A leaf's scalar component is the degenerate [v,v]. Narrowed by `"rng" in
// b`. A tree bound is a GistBound[] — one component per indexed column (length 1 for GX1/GX2).
// A host opclass bound (host-types.md §7.1) is the opaque bytes its leafKey/union produce.
export type GistBound =
  | { rng: RangeVal }
  | { smin: Uint8Array; smax: Uint8Array }
  | { host: HostGistEntry; hb: Uint8Array };

// One column's search operand: a range constant (rng) for &&/@>, or a scalar equality constant's
// order-preserving KEY bytes (skey) for =. A multi-column probe supplies one per column.
// `any` marks an unconstrained column: every component is consistent and every leaf matches. A
// multi-column read bound uses it for a `col @> 'empty'` component (gist.md §5.2).
// Host strategies use an operator query or a test prepared for one function call.
export type GistQuery =
  | { rng: RangeVal }
  | { skey: Uint8Array }
  | { any: true }
  | { hostTest: (bound: Uint8Array) => boolean }
  | { hostSym: string; hostQ: Value };

type GistLeafEntry = { bound: GistBound[]; skey: Uint8Array };
type GistChildEntry = { bound: GistBound[]; node: GistNode };

// A copied node keeps its original address only for the commit-time byte
// comparison. Unchanged children are immutable references to their own pages.
type ResidentNode = (
  | { leaf: true; entries: GistLeafEntry[] }
  | { leaf: false; children: GistChildEntry[] }
) & { origin?: DiskGist };
export type GistNode = ResidentNode | DiskGist;
export type GistTree = { root: GistNode; ops: GistOpclass[] };

// A snapshot owns the root pointer (including its authentication tag), the
// decoding context and the generation's high-water mark. No decoded child
// survives a probe. Snapshot clones can share this descriptor unchanged.
export type DiskGist = {
  root: TreeRef;
  paging: SharedPaging;
  ops: GistOpclass[];
  pageCount: number;
};
export type ReadGist = GistTree | DiskGist;

// GistPage is one serialized GiST node page: page number, type (leaf 5 / interior 6), entry count
// (the header item_count), and payload bytes after the 16-byte header.
export type GistPage = {
  pageNo: number;
  pageType: number;
  itemCount: number;
  payload: Uint8Array;
};

export function newGistTree(ops: GistOpclass[]): GistTree {
  return { root: { leaf: true, entries: [] }, ops };
}

export function gistEmpty(tree: ReadGist): boolean {
  if ("paging" in tree) return false;
  const node = tree.root;
  return !("paging" in node) && node.leaf && node.entries.length === 0;
}

function asRange(v: Value): RangeVal {
  if (v.kind !== "range") throw engineError("data_corrupted", "gist: expected a range value");
  return v;
}

function mustUnion(a: RangeVal, b: RangeVal): RangeVal {
  return asRange(rangeUnion(a, b, false)); // strict=false (the convex hull) never errors
}

function cmpBytes(a: Uint8Array, b: Uint8Array): number {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) {
    if (a[i]! !== b[i]!) return a[i]! < b[i]! ? -1 : 1;
  }
  return a.length - b.length;
}

// encodeComp serializes one component bound to its self-delimiting bytes (no outer length prefix —
// the node codec adds the bound_len framing over the whole tuple).
function encodeComp(op: GistOpclass, b: GistBound): Uint8Array {
  if (op.host !== undefined) {
    // A host bound: u16 len ‖ bytes (host-types.md §7.1).
    const hb = (b as { hb: Uint8Array }).hb;
    return joinBytes([be16(hb.length), hb]);
  }
  if (!op.scalar) return encodeRangeBody(op.elem, (b as { rng: RangeVal }).rng);
  const s = b as { smin: Uint8Array; smax: Uint8Array };
  return joinBytes([be16(s.smin.length), s.smin, be16(s.smax.length), s.smax]);
}

// compSize is encodeComp's length.
function compSize(op: GistOpclass, b: GistBound): number {
  if ("host" in b) return 2 + b.hb.length;
  if ("rng" in b) {
    if (b.rng.empty) return 1;
    const elem = (op as { elem: ColType }).elem;
    return 1 + endSize(elem, b.rng.lower) + endSize(elem, b.rng.upper);
  }
  return 4 + b.smin.length + b.smax.length;
}

// endSize is the bytes one finite or infinite end takes in a range body.
function endSize(elem: ColType, v: Value | null): number {
  if (v === null) return 0;
  const width = fixedValueWidth(elem);
  if (width !== null) return width;
  const one: RangeVal = {
    kind: "range",
    empty: false,
    lower: v,
    upper: null,
    lowerInc: true,
    upperInc: false,
  };
  return encodeRangeBody(elem, one).length - 1;
}

function tupleSize(ops: GistOpclass[], bound: GistBound[]): number {
  let n = 0;
  for (let i = 0; i < ops.length; i++) n += compSize(ops[i]!, bound[i]!);
  return n;
}

// readComp reads one self-delimiting component bound starting at cur.pos, advancing it past the bound.
function readComp(op: GistOpclass, buf: Uint8Array, cur: { pos: number }): GistBound {
  if (op.host !== undefined) {
    const n = readU16(buf, cur);
    return { host: op.host, hb: takeBytes(buf, cur, n) };
  }
  if (!op.scalar) {
    const v = readRangeBody(op.elem, buf, cur, "construct");
    if (v.kind !== "range") throw engineError("data_corrupted", "gist: bound is not a range");
    return { rng: v };
  }
  const mlen = readU16(buf, cur);
  const smin = takeBytes(buf, cur, mlen);
  const xlen = readU16(buf, cur);
  const smax = takeBytes(buf, cur, xlen);
  return { smin, smax };
}

// encodeBoundTuple serializes a whole tuple bound (one component per opclass) — the components
// concatenated in column order. For a single-column index this is exactly the one component's bytes.
function encodeBoundTuple(ops: GistOpclass[], bound: GistBound[]): Uint8Array {
  const parts: Uint8Array[] = [];
  for (let i = 0; i < ops.length; i++) parts.push(encodeComp(ops[i]!, bound[i]!));
  return joinBytes(parts);
}

// readBoundTuple reads a whole tuple bound (one component per opclass) starting at cur.pos.
function readBoundTuple(ops: GistOpclass[], buf: Uint8Array, cur: { pos: number }): GistBound[] {
  const bound: GistBound[] = [];
  for (const op of ops) bound.push(readComp(op, buf, cur));
  return bound;
}

// compTotalCmp is the canonical total order over one component bound (gist.md §3): rangeTotalCmp for
// ranges; the [min,max] key bytes lexicographically for scalars. Dispatched on the bound kind.
function compTotalCmp(a: GistBound, b: GistBound): number {
  if ("host" in a) return cmpBytes(a.hb, (b as { hb: Uint8Array }).hb);
  if ("rng" in a) return rangeTotalCmp(a.rng, (b as { rng: RangeVal }).rng);
  const bs = b as { smin: Uint8Array; smax: Uint8Array };
  const c = cmpBytes(a.smin, bs.smin);
  return c !== 0 ? c : cmpBytes(a.smax, bs.smax);
}

// tupleTotalCmp is the canonical total order over a tuple bound: lexicographic over its components.
function tupleTotalCmp(a: GistBound[], b: GistBound[]): number {
  for (let i = 0; i < a.length; i++) {
    const c = compTotalCmp(a[i]!, b[i]!);
    if (c !== 0) return c;
  }
  return 0;
}

// compUnion is the covering union of two component bounds — the convex-hull merge for ranges; the
// componentwise [min(min), max(max)] (byte-wise, the order-preserving key order) for scalars.
function compUnion(a: GistBound, b: GistBound): GistBound {
  if ("host" in a) return { host: a.host, hb: a.host.union(a.hb, (b as { hb: Uint8Array }).hb) };
  if ("rng" in a) return { rng: mustUnion(a.rng, (b as { rng: RangeVal }).rng) };
  const bs = b as { smin: Uint8Array; smax: Uint8Array };
  return {
    smin: cmpBytes(bs.smin, a.smin) < 0 ? bs.smin : a.smin,
    smax: cmpBytes(bs.smax, a.smax) > 0 ? bs.smax : a.smax,
  };
}

// tupleUnion is the componentwise covering union of two tuple bounds.
function tupleUnion(a: GistBound[], b: GistBound[]): GistBound[] {
  const out: GistBound[] = [];
  for (let i = 0; i < a.length; i++) out.push(compUnion(a[i]!, b[i]!));
  return out;
}

// gistSearch is the consistent-descent search: every storage key whose row satisfies the per-column
// query under the matching per-column strategy (a conjunction — descend iff EVERY component is
// consistent; recheck the exact operators at the leaf). query and strats are one entry per indexed
// column. Returns the keys, the nodes visited (the page_read charge) and the entry bounds tested in
// them (the gist_descent charge, spec/design/gist.md §9).
export function* gistSearchSteps(
  tree: ReadGist,
  query: GistQuery[],
  strats: GistStrategy[],
  meter?: Meter,
): Steps<{ keys: Uint8Array[]; nodes: number; tested: number }> {
  const keys: Uint8Array[] = [];
  const counts = { nodes: 0, tested: 0 };
  const charge = meter?.stateCharge();
  const visit = () => {
    charge?.reserve(meter!, MEMORY_ENTRY + 4);
    counts.nodes++;
  };
  try {
    yield* probeNodeSteps(
      "paging" in tree ? tree : tree.root,
      { query, strats, visit, counts, keys },
      new Set(),
      1,
      null,
    );
    return { keys, nodes: counts.nodes, tested: counts.tested };
  } finally {
    charge?.releaseAll();
  }
}

// tighter orders two merged covers, the tighter first (gist.md §3): the greater lower end, then the
// lesser upper end, an empty cover the tightest; for a host class, the greater union bytes.
function tighter(a: GistBound, b: GistBound): number {
  if ("host" in a) return cmpBytes((b as { hb: Uint8Array }).hb, a.hb);
  if ("rng" in a) {
    const x = a.rng;
    const y = (b as { rng: RangeVal }).rng;
    if (x.empty || y.empty) return Number(y.empty) - Number(x.empty);
    const c = cmpBound(y.lower, y.lowerInc, x.lower, x.lowerInc, true);
    return c !== 0 ? c : cmpBound(x.upper, x.upperInc, y.upper, y.upperInc, false);
  }
  const bs = b as { smin: Uint8Array; smax: Uint8Array };
  const c = cmpBytes(bs.smin, a.smin);
  return c !== 0 ? c : cmpBytes(a.smax, bs.smax);
}

// chooseChild picks the child to descend on insert (gist.md §3 penalty), comparing the children column
// by column: a cover that already holds the entry first, then the tighter merged cover. A host class
// covers an entry when the union returns the old bytes. Ties take the higher slot, where a split puts
// its new sibling: a run of equal bounds then grows at its end.
function chooseChild(children: GistChildEntry[], bound: GistBound[]): number {
  let best = 0;
  let top: { covers: boolean; merged: GistBound }[] = [];
  for (let i = 0; i < children.length; i++) {
    let order = 0;
    const next: typeof top = [];
    for (let k = 0; k < bound.length; k++) {
      const cover = children[i]!.bound[k]!;
      const merged = compUnion(cover, bound[k]!);
      const covers =
        "host" in cover
          ? cmpBytes((merged as { hb: Uint8Array }).hb, cover.hb) === 0
          : gistBoundContains([cover], [bound[k]!]);
      const old = top[k];
      if (order === 0 && old !== undefined) {
        order = Number(old.covers) - Number(covers);
        if (order === 0) order = tighter(merged, old.merged);
      }
      next.push({ covers, merged });
    }
    if (order <= 0) {
      best = i;
      top = next;
    }
  }
  return best;
}

// split divides an overfull node, in slot order, into nodes that fit; the first keeps this node's origin
// (gist.md §4.1, the split point of format.md's "Fan-out"). lastEdit marks a new last entry on the
// tree's right edge, and the bulk build: each left node then stays full. Otherwise the halves are even.
function split(
  node: ResidentNode,
  ops: GistOpclass[],
  nodeCap: number,
  lastEdit: boolean,
): ResidentNode[] {
  // The bytes each entry takes in its page, a child pointer at its encrypted width.
  const sizes = node.leaf
    ? node.entries.map((e) => 4 + tupleSize(ops, e.bound) + e.skey.length)
    : node.children.map((c) => 2 + tupleSize(ops, c.bound) + CHILD_PTR);
  let right = 0;
  for (const s of sizes) right += s;
  if (right <= nodeCap) return [node];
  const slice = (from: number, to?: number): ResidentNode =>
    node.leaf
      ? { leaf: true, entries: node.entries.slice(from, to) }
      : { leaf: false, children: node.children.slice(from, to) };
  const out: ResidentNode[] = [];
  let at = 0;
  // A lone entry stays: only a damaged file holds one over nodeCap.
  while (right > nodeCap && at < sizes.length - 1) {
    // m entries go left: at least one, and as many as leave the rest one.
    const total = right;
    let left = 0;
    let m = 0;
    while (at + m < sizes.length - 1) {
      const next = left + sizes[at + m]!;
      const even = !lastEdit && 2 * left >= total && total - left <= nodeCap;
      if (m > 0 && (next > nodeCap || even)) break;
      left = next;
      m++;
    }
    out.push(slice(at, at + m));
    at += m;
    right -= left;
  }
  out.push(slice(at));
  out[0]!.origin = node.origin;
  return out;
}

// nodeUnion is the covering union of a node's entries, folded in slot order. The node must be
// non-empty (the empty tree's root leaf is never unioned).
function nodeUnion(node: ResidentNode): GistBound[] {
  const items: { bound: GistBound[] }[] = node.leaf ? node.entries : node.children;
  let u = items[0]!.bound;
  for (let i = 1; i < items.length; i++) u = tupleUnion(u, items[i]!.bound);
  return u;
}

// coverNodes gives nodes their covers, refusing one so long that a node could not hold two of them.
function coverNodes(ops: GistOpclass[], nodeCap: number, nodes: ResidentNode[]): GistChildEntry[] {
  return nodes.map((node) => {
    const bound = nodeUnion(node);
    checkSize(tupleSize(ops, bound), gistMaxCover(nodeCap));
    return { bound, node };
  });
}

// rootOver puts interiors over the nodes of one level until a single root is left.
function rootOver(
  ops: GistOpclass[],
  nodeCap: number,
  nodes: ResidentNode[],
  bulk: boolean,
): ResidentNode {
  while (nodes.length > 1) {
    const children = coverNodes(ops, nodeCap, nodes);
    sortChildren(children);
    nodes = split({ leaf: false, children }, ops, nodeCap, bulk);
  }
  return nodes[0]!;
}

// checkRow admits a row's bound only if no union with other admitted bounds can be too long for an
// interior entry, so an edit never fails on a cover: each column has an equal share of the longest
// cover, and a range counts its longer end twice. The leaf entry itself must fit a node.
function checkRow(ops: GistOpclass[], { bound, skey }: GistLeafEntry, nodeCap: number): void {
  const limit = Math.floor(gistMaxCover(nodeCap) / ops.length);
  for (let i = 0; i < ops.length; i++) {
    const op = ops[i]!;
    const b = bound[i]!;
    let size = compSize(op, b);
    if ("rng" in b && !b.rng.empty) {
      const elem = (op as { elem: ColType }).elem;
      size = 1 + 2 * Math.max(endSize(elem, b.rng.lower), endSize(elem, b.rng.upper));
    }
    checkSize(size, limit);
  }
  checkSize(4 + tupleSize(ops, bound) + skey.length, nodeCap);
}

function leafCmp(a: GistLeafEntry, b: GistLeafEntry): number {
  const c = tupleTotalCmp(a.bound, b.bound);
  return c !== 0 ? c : cmpBytes(a.skey, b.skey);
}

// leafSlot is the first slot whose entry is not below entry.
function leafSlot(entries: GistLeafEntry[], entry: GistLeafEntry): number {
  let lo = 0;
  let hi = entries.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (leafCmp(entries[mid]!, entry) < 0) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

// sortChildren orders slots by bound, equal bounds keeping their order.
function sortChildren(children: GistChildEntry[]): void {
  children.sort((a, b) => tupleTotalCmp(a.bound, b.bound));
}

// Decode a node without touching its children. Writers and best-first scans
// can retain its detached bounds, storage keys and references across page faults.
export function* loadGistNodeSteps(
  ref: GistNode,
  depth: number,
  parent: GistBound[] | null,
  seen: Set<number>,
): Steps<ResidentNode> {
  if (shouldCooperate()) yield COOPERATE;
  if (!("paging" in ref)) return ref;
  const node = yield* readGistNodeSteps(ref, ref.root, depth, parent, seen, "edit");
  if (node.leaf) {
    return {
      origin: ref,
      leaf: true,
      entries: node.items.map(({ bound, skey }) => ({ bound, skey: skey! })),
    };
  }
  return {
    origin: ref,
    leaf: false,
    children: node.items.map(({ bound, child }) => ({ bound, node: { ...ref, root: child! } })),
  };
}

// A canonical host union can exclude an old leaf after the native checks.
// Structural validation still checks host covers by folding the whole child.
function mayContainLeaf(cover: GistBound[], leaf: GistBound[]): boolean {
  if (!gistBoundContains(cover, leaf)) return false;
  for (let i = 0; i < cover.length; i++) {
    const a = cover[i]!;
    if (!("host" in a) || !a.host.canonicalUnion || a.hb.length === 0) continue;
    const b = leaf[i]!;
    if ("host" in b && cmpBytes(a.host.union(a.hb, b.hb), a.hb) !== 0) return false;
  }
  return true;
}

// A mutation returns the new root, or null for a duplicate insert or missed
// remove. Older statement snapshots and savepoints share every untouched node.
export function* editGistSteps(
  tree: ReadGist,
  key: Uint8Array,
  remove: boolean,
  cap: Cap,
  meter: Meter,
): Steps<GistTree | null> {
  const ops = tree.ops;
  const entry = decodeGistLeafKey(ops, key);
  const pageBytes = cap.c;
  const nodeCap = gistNodeCap(cap);
  if (!remove) checkRow(ops, entry, nodeCap);
  const seen = new Set<number>();
  const charge = meter.stateCharge();

  // Each resident or paged node needs a payload until its frame returns.
  // The logical visited set stays live for the whole descent (gist.md §4.1).
  function* visit(ref: GistNode, depth: number, parent: GistBound[] | null): Steps<ResidentNode> {
    meter.charge(COSTS.pageRead);
    meter.guard();
    charge.reserve(meter, pageBytes);
    charge.reserve(meter, MEMORY_ENTRY + 4);
    const node = yield* loadGistNodeSteps(ref, depth, parent, seen);
    if (!node.leaf) {
      meter.charge(COSTS.gistDescent * BigInt(node.children.length));
      meter.guard();
    }
    return node;
  }

  // The changed node (empty after its last entry is removed), then any new
  // right siblings. edge says the descent took the last slot of every node above.
  function* edit(
    ref: GistNode,
    depth: number,
    parent: GistBound[] | null,
    edge: boolean,
  ): Steps<ResidentNode[] | null> {
    const node = yield* visit(ref, depth, parent);
    try {
      if (node.leaf) {
        const i = leafSlot(node.entries, entry);
        const found = i < node.entries.length && leafCmp(node.entries[i]!, entry) === 0;
        if (remove !== found) return null;
        const entries = node.entries.slice();
        if (remove) entries.splice(i, 1);
        else entries.splice(i, 0, entry);
        const last = edge && !remove && i === entries.length - 1;
        return split({ leaf: true, entries, origin: node.origin }, ops, nodeCap, last);
      }

      // Insert follows one penalty path. Delete follows every possible path
      // in slot order until it finds the exact leaf.
      const first = remove ? 0 : chooseChild(node.children, entry.bound);
      const end = remove ? node.children.length : first + 1;
      edge &&= !remove && end === node.children.length;
      for (let i = first; i < end; i++) {
        const child = node.children[i]!;
        if (remove && !mayContainLeaf(child.bound, entry.bound)) continue;
        const nodes = yield* edit(child.node, depth + 1, child.bound, edge);
        if (nodes === null) continue;
        const children = node.children.slice();
        const changed = nodes[0]!;
        if ((changed.leaf ? changed.entries : changed.children).length === 0) {
          children.splice(i, 1);
        } else {
          // The first node keeps the slot. New siblings go after every
          // other slot, and equal bounds keep that order.
          const [kept, ...siblings] = coverNodes(ops, nodeCap, nodes);
          children[i] = kept!;
          children.push(...siblings);
          sortChildren(children);
          edge &&= siblings.length > 0 && children.at(-1) === siblings.at(-1);
        }
        // A shrunken cover can take more bytes, so a removal can also split.
        return split({ leaf: false, children, origin: node.origin }, ops, nodeCap, edge);
      }
      return null;
    } finally {
      charge.release(pageBytes);
    }
  }

  try {
    const nodes = yield* edit("paging" in tree ? tree : tree.root, 1, null, true);
    if (nodes === null) return null;
    const root = rootOver(ops, nodeCap, nodes, false);
    if (root.leaf || root.children.length > 1) return { root, ops };
    if (!root.children.length) return newGistTree(ops);

    // Only the root collapses. Its survivor may be an untouched disk page
    // that was already visited on an unsuccessful search path.
    seen.clear();
    charge.releaseAll();
    let survivor = root.children[0]!;
    for (let depth = 2; ; depth++) {
      const child = yield* visit(survivor.node, depth, survivor.bound);
      charge.release(pageBytes);
      if (child.leaf || child.children.length !== 1) return { root: survivor.node, ops };
      survivor = child.children[0]!;
    }
  } finally {
    charge.releaseAll();
  }
}

// The conservative interior descend predicate for one column (gist.md §5/§6). For && and @>, a
// matching row must overlap the query, and every row is contained in its subtree's union, so a
// non-overlapping union holds no match — overlaps prunes safely. For =, a matching value must lie
// within the subtree's [min,max] key interval, so a query key outside it prunes safely.
function descendComp(union: GistBound, query: GistQuery, strat: GistStrategy): boolean {
  if ("any" in query) return true;
  if (strat === "host") {
    const u = union as { host: HostGistEntry; hb: Uint8Array };
    // An older rewrite without the host could only persist an opaque,
    // empty cover. It cannot safely exclude any descendant.
    if (u.hb.length === 0) return true;
    if ("hostTest" in query) return query.hostTest(u.hb);
    const q = query as { hostSym: string; hostQ: Value };
    return u.host.consistent(u.hb, q.hostSym, q.hostQ);
  }
  if (strat === "equal") {
    const u = union as { smin: Uint8Array; smax: Uint8Array };
    const q = (query as { skey: Uint8Array }).skey;
    return cmpBytes(u.smin, q) <= 0 && cmpBytes(q, u.smax) <= 0;
  }
  return rangeOverlaps((union as { rng: RangeVal }).rng, (query as { rng: RangeVal }).rng);
}

// tupleDescend descends into a child iff EVERY column's component is consistent with its query (a
// conjunction — the exclusion-probe and single-column descent are the one- and many-column cases).
function tupleDescend(union: GistBound[], query: GistQuery[], strats: GistStrategy[]): boolean {
  for (let i = 0; i < union.length; i++) {
    if (!descendComp(union[i]!, query[i]!, strats[i]!)) return false;
  }
  return true;
}

// leafMatchComp is the exact operator for one column, applied at the leaf. A leaf's scalar component
// is the degenerate [v,v], so equality is min == query key.
function leafMatchComp(bound: GistBound, query: GistQuery, strat: GistStrategy): boolean {
  if ("any" in query) return true;
  if (strat === "host") {
    // A leaf bound may be lossy: consistent admits, the scan's residual filter rechecks.
    const b = bound as { host: HostGistEntry; hb: Uint8Array };
    if ("hostTest" in query) return query.hostTest(b.hb);
    const q = query as { hostSym: string; hostQ: Value };
    return b.host.consistent(b.hb, q.hostSym, q.hostQ);
  }
  if (strat === "equal") {
    return (
      cmpBytes((bound as { smin: Uint8Array }).smin, (query as { skey: Uint8Array }).skey) === 0
    );
  }
  const r = (bound as { rng: RangeVal }).rng;
  const q = (query as { rng: RangeVal }).rng;
  return strat === "overlaps" ? rangeOverlaps(r, q) : rangeContains(r, q);
}

// tupleLeafMatches: a leaf row matches iff EVERY column's exact operator is TRUE (the full
// conjunction). For a single-column index this is the lone operator; for an EXCLUDE probe it is the
// whole (expr_i op_i) conjunction, so a leaf hit IS a conflicting row (gist.md §7).
function tupleLeafMatches(bound: GistBound[], query: GistQuery[], strats: GistStrategy[]): boolean {
  for (let i = 0; i < bound.length; i++) {
    if (!leafMatchComp(bound[i]!, query[i]!, strats[i]!)) return false;
  }
  return true;
}

// A single visit set and charge span the private path and all the disk
// subtrees it enters. Depth and covering bounds follow the current root.
function* probeNodeSteps(
  node: GistNode,
  probe: GistProbe,
  seen: Set<number>,
  depth: number,
  parent: GistBound[] | null,
): Steps<void> {
  if ("paging" in node) {
    yield* walkDiskGistSteps(node, { probe }, seen, depth, parent);
    return;
  }
  probe.visit();
  probe.counts.tested += node.leaf ? node.entries.length : node.children.length;
  if (node.leaf) {
    for (const e of node.entries) {
      if (tupleLeafMatches(e.bound, probe.query, probe.strats)) probe.keys.push(e.skey);
    }
    return;
  }
  for (const c of node.children) {
    if (tupleDescend(c.bound, probe.query, probe.strats))
      yield* probeNodeSteps(c.node, probe, seen, depth + 1, c.bound);
  }
}

// ---- on-disk node codec (gist.md §4.1) -------------------------------------------------------

function be16(n: number): Uint8Array {
  return Uint8Array.of((n >>> 8) & 0xff, n & 0xff);
}
function be32(n: number): Uint8Array {
  return Uint8Array.of((n >>> 24) & 0xff, (n >>> 16) & 0xff, (n >>> 8) & 0xff, n & 0xff);
}
function joinBytes(parts: Uint8Array[]): Uint8Array {
  let len = 0;
  for (const p of parts) len += p.length;
  const out = new Uint8Array(len);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

// serializeGistTree serializes the whole tree to its node pages in canonical post-order (children
// before parent, the root last). alloc hands out the next page number. Returns the pages (each with
// its allocated number) and the root page.
export function serializeGistTree(
  tree: GistTree,
  ops: GistOpclass[],
  alloc: () => number,
): { pages: GistPage[]; root: number } {
  const pages: GistPage[] = [];
  const root = runSync(
    serializeGistTreeSteps(
      tree,
      ops,
      alloc,
      (p) => {
        pages.push(p);
        return NO_GIST_TAG;
      },
      0,
    ),
  );
  return { pages, root: root.page };
}

const NO_GIST_TAG = new Uint8Array(16);

// Assign pages post-order. A child's final location and tag are part of
// its parent's bytes. Reuse is local to the committed source index and
// only available on incremental passes writing to that very pager.
export function* serializeGistTreeSteps(
  tree: ReadGist,
  ops: GistOpclass[],
  alloc: () => number,
  emit: (page: GistPage) => Uint8Array,
  tagLen: number,
  reuse?: { paging: SharedPaging; kept: Set<number> },
): Steps<TreeRef> {
  const seen = new Set<number>();
  function keep(ref: TreeRef): TreeRef {
    if (reuse!.kept.has(ref.page)) throw engineError("data_corrupted", "GiST page retained twice");
    reuse!.kept.add(ref.page);
    return ref;
  }
  function* serialize(node: GistNode, depth: number, parent: GistBound[] | null): Steps<TreeRef> {
    if (shouldCooperate()) yield COOPERATE;
    if ("paging" in node) {
      if (reuse?.paging === node.paging) return keep(node.root);
      return yield* walkDiskGistSteps(node, { copy: { tagLen, alloc, emit } }, seen, depth, parent);
    }
    const parts: Uint8Array[] = [];
    if (node.leaf) {
      for (const e of node.entries) {
        const b = encodeBoundTuple(ops, e.bound);
        parts.push(be16(b.length), b, be16(e.skey.length), e.skey);
      }
    } else {
      for (const c of node.children) {
        const child = yield* serialize(c.node, depth + 1, c.bound);
        const b = encodeBoundTuple(ops, c.bound);
        parts.push(be16(b.length), b, be32(child.page));
        if (tagLen !== 0) parts.push(child.tag.subarray(0, tagLen));
      }
    }
    const pageType = node.leaf ? PAGE_GIST_LEAF : PAGE_GIST_INTERIOR;
    const itemCount = node.leaf ? node.entries.length : node.children.length;
    const payload = joinBytes(parts);
    if (reuse && node.origin?.paging === reuse.paging) {
      const candidate = node.origin.root;
      const old = parsePage(yield* reuse.paging.readBodyPageSteps(candidate.page, candidate.tag));
      // Counts and self-delimiting fields make the equal prefix the
      // complete used payload. Ignore the page stamp, CRC and padding.
      if (
        old.pageType === pageType &&
        old.itemCount === itemCount &&
        cmpBytes(old.payload.subarray(0, payload.length), payload) === 0
      ) {
        return keep(candidate);
      }
    }
    const pageNo = alloc();
    const tag = emit({ pageNo, pageType, itemCount, payload });
    return { page: pageNo, tag };
  }
  return yield* serialize("paging" in tree ? tree : tree.root, 1, null);
}

// ---- the leaf-key codec + canonical-order build (the executor/serializer API) -----------------

// gistLeafKey builds a row's leaf-store key from its tuple bound (the GIN term ‖ skey pattern): each
// component's self-delimiting bytes in column order, then the storage key. For a single-column index
// the bytes equal the one component's encoding (the GX1/GX2 leaf-store form is unchanged).
export function gistLeafKey(ops: GistOpclass[], bound: GistBound[], skey: Uint8Array): Uint8Array {
  return joinBytes([encodeBoundTuple(ops, bound), skey]);
}

// One column's leaf-bound input, the executor → tree hand-off when building a multi-column row's leaf
// key (gist.md §4.1/§7). The executor knows the value; the tree owns the byte layout. A range carries
// its element ColType (for encodeRangeBody); a scalar carries the value's already-encoded
// order-preserving KEY bytes (gist.ts never encodes a value).
export type GistLeafInput =
  | { range: ColType; value: RangeVal }
  | { scalarKey: Uint8Array }
  | { host: HostGistEntry; hb: Uint8Array };

// gistLeafKeyMulti builds a row's leaf-store key from one input per indexed column (the GIN term ‖
// skey pattern) — each component's self-delimiting bytes in column order, then the storage key. For a
// single-column index the bytes equal the one component's encoding (GX1/GX2 unchanged).
export function gistLeafKeyMulti(inputs: GistLeafInput[], skey: Uint8Array): Uint8Array {
  const ops: GistOpclass[] = [];
  const bound: GistBound[] = [];
  for (const inp of inputs) {
    if ("host" in inp) {
      ops.push({ scalar: false, host: inp.host });
      bound.push({ host: inp.host, hb: inp.hb });
    } else if ("range" in inp) {
      ops.push(gistRangeOpclass(inp.range));
      bound.push({ rng: inp.value });
    } else {
      ops.push(GIST_SCALAR_OPCLASS);
      bound.push({ smin: inp.scalarKey, smax: inp.scalarKey });
    }
  }
  return gistLeafKey(ops, bound, skey);
}

// rangeGistLeafKey builds a single-column range_ops leaf-store key (the GX1 convenience).
export function rangeGistLeafKey(elem: ColType, bound: RangeVal, skey: Uint8Array): Uint8Array {
  return gistLeafKey([gistRangeOpclass(elem)], [{ rng: bound }], skey);
}

// scalarGistLeafKey builds a single-column scalar `=` leaf-store key (the GX2 convenience): the
// value's order-preserving KEY bytes as the degenerate [v,v] bound, then its storage key. valueKey is
// encodeKeyValue of the row's scalar value — the executor computes it (gist.ts never encodes a value).
export function scalarGistLeafKey(valueKey: Uint8Array, skey: Uint8Array): Uint8Array {
  return gistLeafKey([GIST_SCALAR_OPCLASS], [{ smin: valueKey, smax: valueKey }], skey);
}

function decodeGistLeafKey(
  ops: GistOpclass[],
  key: Uint8Array,
): { bound: GistBound[]; skey: Uint8Array } {
  const cur = { pos: 0 };
  const bound = readBoundTuple(ops, key, cur);
  return { bound, skey: key.subarray(cur.pos) };
}

// gistDecodeBound decodes one stored tuple bound under ops, consuming raw exactly (integrity-check.md
// §3.2): trailing bytes, like a short or malformed component, are data_corrupted.
export function gistDecodeBound(ops: GistOpclass[], raw: Uint8Array): GistBound[] {
  const cur = { pos: 0 };
  const bound = readBoundTuple(ops, raw, cur);
  if (cur.pos !== raw.length) throw engineError("data_corrupted", "GiST bound has trailing bytes");
  return bound;
}

// gistSplitLeafKey splits a leaf-store key (bound ‖ storage key) into its decoded bound, the bound's
// bytes, and the storage key.
export function gistSplitLeafKey(
  ops: GistOpclass[],
  key: Uint8Array,
): { bound: GistBound[]; boundBytes: Uint8Array; skey: Uint8Array } {
  const cur = { pos: 0 };
  const bound = readBoundTuple(ops, key, cur);
  return { bound, boundBytes: key.subarray(0, cur.pos), skey: key.subarray(cur.pos) };
}

// gistBoundContains reports whether tuple bound outer contains inner, per component
// (integrity-check.md §3.2): a range component by `@>` (anything contains empty, empty contains only
// empty), a scalar component's [min, max] key bytes by min ≤ inner min and inner max ≤ max, bytewise.
export function gistBoundContains(outer: GistBound[], inner: GistBound[]): boolean {
  for (let i = 0; i < outer.length; i++) {
    const a = outer[i]!;
    const b = inner[i]!;
    // Generic containment cannot assume that a host union is canonical.
    if ("host" in a) continue;
    if ("rng" in a) {
      if (!rangeContains(a.rng, (b as { rng: RangeVal }).rng)) return false;
    } else {
      const bs = b as { smin: Uint8Array; smax: Uint8Array };
      if (cmpBytes(a.smin, bs.smin) > 0 || cmpBytes(bs.smax, a.smax) > 0) return false;
    }
  }
  return true;
}

// A fresh index (including the first fill of an empty index) sorts its leaf
// entries and packs each level full. Later edits preserve the existing tree's shape.
export function buildGistFromLeafKeys(ops: GistOpclass[], keys: Uint8Array[], cap: Cap): GistTree {
  const nodeCap = gistNodeCap(cap);
  const entries = keys.map((k) => {
    const entry = decodeGistLeafKey(ops, k);
    checkRow(ops, entry, nodeCap);
    return entry;
  });
  entries.sort(leafCmp);
  const leaves = split({ leaf: true, entries }, ops, nodeCap, true);
  return { ops, root: rootOver(ops, nodeCap, leaves, true) };
}

// The integrity walk and the query/maintenance paths share the node codec.
// A transient walk borrows the page's bytes. Path edits detach fields so a
// single surviving key cannot hold a whole page image in the writer.
export type GistItem = {
  bound: GistBound[];
  raw: Uint8Array;
  skey: Uint8Array | null;
  child: TreeRef | null;
};
export type DiskGistNode = { leaf: boolean; items: GistItem[] };

export function parseGistNode(
  pg: ReturnType<typeof parsePage>,
  tagLen: number,
  ops: GistOpclass[],
  detach = false,
): DiskGistNode | null {
  const leaf = pg.pageType === PAGE_GIST_LEAF;
  if (!leaf && pg.pageType !== PAGE_GIST_INTERIOR) return null;
  // An empty tree has no root page, and the payload bounds the count from above.
  if (pg.itemCount === 0) throw engineError("data_corrupted", "a GiST node has no entries");
  const items: GistItem[] = [];
  const cur = { pos: 0 };
  const buf = pg.payload;
  const field = () => {
    const bytes = takeBytes(buf, cur, readU16(buf, cur));
    return detach ? bytes.slice() : bytes;
  };
  for (let i = 0; i < pg.itemCount; i++) {
    const raw = field();
    const bound = gistDecodeBound(ops, raw);
    if (!leaf && i > 0 && tupleTotalCmp(items[i - 1]!.bound, bound) > 0)
      throw engineError("data_corrupted", "unordered GiST interior entries");
    if (leaf) {
      const skey = field();
      const prev = items[i - 1];
      if (prev !== undefined) {
        const c = tupleTotalCmp(prev.bound, bound);
        if (c > 0 || (c === 0 && cmpBytes(prev.skey!, skey) >= 0))
          throw engineError("data_corrupted", "GiST leaf entries are not strictly ordered");
      }
      items.push({ bound, raw, skey, child: null });
    } else {
      const page = readU32(buf, cur);
      const tag = tagLen === 0 ? NO_GIST_TAG : takeBytes(buf, cur, tagLen).slice();
      if (page === 0 && tag.some((b) => b !== 0))
        throw engineError("data_corrupted", "a pointer to no page carries a tag");
      items.push({ bound, raw, skey: null, child: { page, tag } });
    }
  }
  return { leaf, items };
}

// Host unions can carry metadata that depends on the fold order. Replay
// the writer's actual fold, without invoking a missing or stale class.
export function validGistCover(parent: GistBound[], items: GistItem[]): boolean {
  if (!items.every((item) => gistBoundContains(parent, item.bound))) return false;
  for (let i = 0; i < parent.length; i++) {
    const outer = parent[i]!;
    if (!("host" in outer) || !outer.host.usable() || outer.hb.length === 0) continue;
    let union: Uint8Array | undefined;
    for (const it of items) {
      const b = it.bound[i]!;
      if (!("host" in b) || b.hb.length === 0) {
        union = undefined;
        break;
      }
      union = union === undefined ? b.hb : outer.host.union(union, b.hb);
    }
    if (union !== undefined && cmpBytes(union, outer.hb) !== 0) return false;
  }
  return true;
}

type GistProbe = {
  query: GistQuery[];
  strats: GistStrategy[];
  visit: () => void;
  counts: { tested: number };
  keys: Uint8Array[];
};
type GistWalk = {
  probe?: GistProbe;
  page?: (page: number) => void;
  kept?: ReadonlySet<number>;
  leaf?: (key: Uint8Array) => void;
  prefetch?: boolean;
  copy?: {
    tagLen: number;
    alloc: () => number;
    emit: (page: GistPage) => Uint8Array;
  };
};

// One validated fault for a query, mutation or maintenance walk.
function* readGistNodeSteps(
  tree: DiskGist,
  ref: TreeRef,
  depth: number,
  parent: GistBound[] | null,
  seen: Set<number>,
  mode: "query" | "edit" | "maintenance" | "prefetch",
): Steps<DiskGistNode> {
  const { paging, ops, pageCount } = tree;
  const { page, tag } = ref;
  const cap = paging.cap();
  if (depth > MAX_TREE_DEPTH || page < capFirstBody(cap) || page >= pageCount)
    throw engineError("data_corrupted", "invalid GiST page reference or depth");
  if (seen.has(page)) throw engineError("data_corrupted", "GiST page reached twice");
  seen.add(page);
  const block =
    mode === "prefetch"
      ? yield* paging.prefetchSteps(page, tag)
      : mode === "query" || mode === "edit"
        ? yield* paging.readBodySteps(page, tag)
        : yield* paging.readBodyPageSteps(page, tag);
  const node = parseGistNode(parsePage(block), cap.tag, ops, mode === "edit");
  if (node === null) throw engineError("data_corrupted", "expected a GiST node page");
  if (parent !== null && !validGistCover(parent, node.items))
    throw engineError("data_corrupted", "GiST child outside parent bound");
  return node;
}

// Queries only visit consistent subtrees. A full copy preserves opaque
// bounds and rewrites child pointers and tags post-order.
export function* walkDiskGistSteps(
  tree: DiskGist,
  walk: GistWalk,
  seen = new Set<number>(),
  startDepth = 1,
  startParent: GistBound[] | null = null,
): Steps<TreeRef> {
  const { copy, probe } = walk;
  const mode = walk.prefetch ? "prefetch" : probe || walk.leaf ? "query" : "maintenance";
  function* visit(ref: TreeRef, depth: number, parent: GistBound[] | null): Steps<TreeRef> {
    if (walk.kept?.has(ref.page)) return ref;
    if (shouldCooperate()) yield COOPERATE;
    probe?.visit();
    const node = yield* readGistNodeSteps(tree, ref, depth, parent, seen, mode);
    walk.page?.(ref.page);
    if (probe) probe.counts.tested += node.items.length;
    const parts: Uint8Array[] = [];
    for (const it of node.items) {
      if (copy) parts.push(be16(it.raw.length), it.raw);
      if (it.skey !== null) {
        if (probe && tupleLeafMatches(it.bound, probe.query, probe.strats))
          probe.keys.push(it.skey.slice());
        walk.leaf?.(joinBytes([it.raw, it.skey]));
        if (copy) parts.push(be16(it.skey.length), it.skey);
      } else if (!probe || tupleDescend(it.bound, probe.query, probe.strats)) {
        const child = yield* visit(it.child!, depth + 1, it.bound);
        if (copy) {
          parts.push(be32(child.page));
          if (copy.tagLen !== 0) parts.push(child.tag.subarray(0, copy.tagLen));
        }
      }
    }
    if (!copy) return ref;
    const pageNo = copy.alloc();
    const newTag = copy.emit({
      pageNo,
      pageType: node.leaf ? PAGE_GIST_LEAF : PAGE_GIST_INTERIOR,
      itemCount: node.items.length,
      payload: joinBytes(parts),
    });
    return { page: pageNo, tag: newTag };
  }
  return yield* visit(tree.root, startDepth, startParent);
}

function readU16(buf: Uint8Array, cur: { pos: number }): number {
  if (cur.pos + 2 > buf.length) throw engineError("data_corrupted", "gist: truncated u16");
  const v = (buf[cur.pos]! << 8) | buf[cur.pos + 1]!;
  cur.pos += 2;
  return v;
}
function readU32(buf: Uint8Array, cur: { pos: number }): number {
  if (cur.pos + 4 > buf.length) throw engineError("data_corrupted", "gist: truncated u32");
  const v =
    ((buf[cur.pos]! << 24) |
      (buf[cur.pos + 1]! << 16) |
      (buf[cur.pos + 2]! << 8) |
      buf[cur.pos + 3]!) >>>
    0;
  cur.pos += 4;
  return v;
}
function takeBytes(buf: Uint8Array, cur: { pos: number }, n: number): Uint8Array {
  if (n > buf.length - cur.pos) throw engineError("data_corrupted", "gist: truncated bytes");
  const v = buf.subarray(cur.pos, cur.pos + n);
  cur.pos += n;
  return v;
}
