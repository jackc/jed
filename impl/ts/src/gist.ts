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
// Determinism (gist.md §3): every operation is a pure function of its inputs, so the identical
// mutation sequence every core replays builds the byte-identical tree. Within a node, entries are
// ordered canonically (tupleTotalCmp, ties by storage key / subtree-min key), so a node's bytes are
// a pure function of its entry set; pages are assigned in a canonical post-order walk. This is the
// lockstep port of impl/rust/src/gist.rs (CLAUDE.md §2) — byte-identical by construction.

import type { ColType } from "./catalog.ts";
import { engineError } from "./errors.ts";
import { ioSteps, runSync, type Steps } from "./execution.ts";
import { encodeRangeBody, MAX_TREE_DEPTH, readRangeBody } from "./format.ts";
import { rangeContains, rangeOverlaps, rangeTotalCmp, rangeUnion } from "./range.ts";
import type { Value } from "./value.ts";
import type { HostGistEntry } from "./host_type.ts";

// GIST_FANOUT is the maximum entries per GiST node (gist.md §4.1); the (N+1)-th triggers a median
// picksplit. A pinned cross-core constant.
export const GIST_FANOUT = 4;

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
// A host opclass query (strategy "host") is `col hostSym hostQ`.
export type GistQuery =
  | { rng: RangeVal }
  | { skey: Uint8Array }
  | { any: true }
  | { hostSym: string; hostQ: Value };

type GistLeafEntry = { bound: GistBound[]; skey: Uint8Array };
type GistChildEntry = { bound: GistBound[]; node: GistNode };
type GistNode =
  | { leaf: true; entries: GistLeafEntry[] }
  | { leaf: false; children: GistChildEntry[] };

// GistTree is an operation-deterministic GiST R-tree over one or more columns.
export type GistTree = { root: GistNode; len: number };

// GistPage is one serialized GiST node page: page number, type (leaf 5 / interior 6), entry count
// (the header item_count), and payload bytes after the 16-byte header.
export type GistPage = {
  pageNo: number;
  pageType: number;
  itemCount: number;
  payload: Uint8Array;
};

export function newGistTree(): GistTree {
  return { root: { leaf: true, entries: [] }, len: 0 };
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

// gistInsert one row's (tuple bound, storage key) into the tree under ops.
export function gistInsert(
  tree: GistTree,
  ops: GistOpclass[],
  bound: GistBound[],
  skey: Uint8Array,
): void {
  const sib = insertNode(tree.root, ops, bound, skey);
  if (sib !== null) {
    // The root split: grow a new interior root over the old root (left) + the sibling.
    const left = tree.root;
    const children: GistChildEntry[] = [{ bound: nodeUnion(left), node: left }, sib];
    sortChildren(children);
    tree.root = { leaf: false, children };
  }
  tree.len++;
}

// gistSearch is the consistent-descent search: every storage key whose row satisfies the per-column
// query under the matching per-column strategy (a conjunction — descend iff EVERY component is
// consistent; recheck the exact operators at the leaf). query and strats are one entry per indexed
// column. Returns { keys, nodes, interior } — nodes (interior + leaf) is the page_read charge,
// interior the gist_descent charge (spec/design/gist.md §9).
export function gistSearch(
  tree: GistTree,
  query: GistQuery[],
  strats: GistStrategy[],
): { keys: Uint8Array[]; nodes: number; interior: number } {
  const out: Uint8Array[] = [];
  const counts = { nodes: 0, interior: 0 };
  searchNode(tree.root, query, strats, out, counts);
  return { keys: out, nodes: counts.nodes, interior: counts.interior };
}

// chooseChild picks the child to descend on insert: the one whose union, merged with the new entry,
// has the lexicographically-smallest serialized bound bytes; ties keep the lower slot (penalty).
function chooseChild(children: GistChildEntry[], ops: GistOpclass[], bound: GistBound[]): number {
  let best = 0;
  let bestKey: Uint8Array | null = null;
  for (let i = 0; i < children.length; i++) {
    const key = encodeBoundTuple(ops, tupleUnion(children[i]!.bound, bound));
    if (bestKey === null || cmpBytes(key, bestKey) < 0) {
      best = i;
      bestKey = key;
    }
  }
  return best;
}

// insertNode inserts into node, returning a new right-sibling child when the node split.
function insertNode(
  node: GistNode,
  ops: GistOpclass[],
  bound: GistBound[],
  skey: Uint8Array,
): GistChildEntry | null {
  if (node.leaf) {
    node.entries.push({ bound, skey });
    sortLeaf(node.entries);
  } else {
    const i = chooseChild(node.children, ops, bound);
    const sib = insertNode(node.children[i]!.node, ops, bound, skey);
    // The chosen child's union may have shrunk (after a split below) or grown; recompute it.
    node.children[i]!.bound = nodeUnion(node.children[i]!.node);
    if (sib !== null) node.children.push(sib);
    sortChildren(node.children);
  }
  return splitIfOverflow(node);
}

// splitIfOverflow splits an over-fan-out node at the median (entries already canonical) and returns
// the new right sibling; otherwise null.
function splitIfOverflow(node: GistNode): GistChildEntry | null {
  if (node.leaf) {
    if (node.entries.length <= GIST_FANOUT) return null;
    const mid = Math.ceil(node.entries.length / 2);
    const right: GistNode = { leaf: true, entries: node.entries.splice(mid) };
    return { bound: nodeUnion(right), node: right };
  }
  if (node.children.length <= GIST_FANOUT) return null;
  const mid = Math.ceil(node.children.length / 2);
  const right: GistNode = { leaf: false, children: node.children.splice(mid) };
  return { bound: nodeUnion(right), node: right };
}

// nodeUnion is the covering union of a node's entries (the convex-hull merge — never errors). The
// node must be non-empty (the empty tree's root leaf is never unioned).
function nodeUnion(node: GistNode): GistBound[] {
  if (node.leaf) {
    let u = node.entries[0]!.bound;
    for (let i = 1; i < node.entries.length; i++) u = tupleUnion(u, node.entries[i]!.bound);
    return u;
  }
  let u = node.children[0]!.bound;
  for (let i = 1; i < node.children.length; i++) u = tupleUnion(u, node.children[i]!.bound);
  return u;
}

// subtreeMinSkey is the smallest storage key anywhere in the subtree — a deterministic,
// sibling-unique tiebreak for canonical interior ordering.
function subtreeMinSkey(node: GistNode): Uint8Array {
  if (node.leaf) {
    let min = node.entries[0]!.skey;
    for (let i = 1; i < node.entries.length; i++) {
      if (cmpBytes(node.entries[i]!.skey, min) < 0) min = node.entries[i]!.skey;
    }
    return min;
  }
  let min = subtreeMinSkey(node.children[0]!.node);
  for (let i = 1; i < node.children.length; i++) {
    const s = subtreeMinSkey(node.children[i]!.node);
    if (cmpBytes(s, min) < 0) min = s;
  }
  return min;
}

function sortLeaf(entries: GistLeafEntry[]): void {
  entries.sort((a, b) => {
    const c = tupleTotalCmp(a.bound, b.bound);
    return c !== 0 ? c : cmpBytes(a.skey, b.skey);
  });
}

function sortChildren(children: GistChildEntry[]): void {
  // Recompute the subtree-min tiebreak inside the comparator (fan-out is tiny) so it tracks the live
  // element under sort's swaps.
  children.sort((a, b) => {
    const c = tupleTotalCmp(a.bound, b.bound);
    return c !== 0 ? c : cmpBytes(subtreeMinSkey(a.node), subtreeMinSkey(b.node));
  });
}

// The conservative interior descend predicate for one column (gist.md §5/§6). For && and @>, a
// matching row must overlap the query, and every row is contained in its subtree's union, so a
// non-overlapping union holds no match — overlaps prunes safely. For =, a matching value must lie
// within the subtree's [min,max] key interval, so a query key outside it prunes safely.
function descendComp(union: GistBound, query: GistQuery, strat: GistStrategy): boolean {
  if ("any" in query) return true;
  if (strat === "host") {
    const u = union as { host: HostGistEntry; hb: Uint8Array };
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

function searchNode(
  node: GistNode,
  query: GistQuery[],
  strats: GistStrategy[],
  out: Uint8Array[],
  counts: { nodes: number; interior: number },
): void {
  counts.nodes++;
  if (node.leaf) {
    for (const e of node.entries) {
      if (tupleLeafMatches(e.bound, query, strats)) out.push(e.skey);
    }
    return;
  }
  counts.interior++;
  for (const c of node.children) {
    if (tupleDescend(c.bound, query, strats)) searchNode(c.node, query, strats, out, counts);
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
  const root = serializeGistTreeTo(tree, ops, alloc, (p) => {
    pages.push(p);
    return NO_GIST_TAG;
  });
  return { pages, root: root.page };
}

const NO_GIST_TAG = new Uint8Array(16);

// serializeGistTreeTo is serializeGistTree handing each page to emit as soon as it is encoded (the same
// pages, in the same order), so a caller that writes pages out — host compaction's image stream — never
// holds the index's pages at once. emit returns the tag of the page it stored, which an interior entry
// carries after its child page when tagLen is 16 (an encrypted file — spec/fileformat/encrypted.md §2).
// Returns the root page and its tag.
export function serializeGistTreeTo(
  tree: GistTree,
  ops: GistOpclass[],
  alloc: () => number,
  emit: (page: GistPage) => Uint8Array,
  tagLen = 0,
): { page: number; tag: Uint8Array } {
  return serializeNode(tree.root, ops, emit, alloc, tagLen);
}

function serializeNode(
  node: GistNode,
  ops: GistOpclass[],
  emit: (page: GistPage) => Uint8Array,
  alloc: () => number,
  tagLen: number,
): { page: number; tag: Uint8Array } {
  if (node.leaf) {
    const parts: Uint8Array[] = [];
    for (const e of node.entries) {
      const b = encodeBoundTuple(ops, e.bound);
      parts.push(be16(b.length), b, be16(e.skey.length), e.skey);
    }
    const pageNo = alloc();
    const tag = emit({
      pageNo,
      pageType: PAGE_GIST_LEAF,
      itemCount: node.entries.length,
      payload: joinBytes(parts),
    });
    return { page: pageNo, tag };
  }
  // Children first (post-order), in the node's canonical entry order.
  const childPages = node.children.map((c) => serializeNode(c.node, ops, emit, alloc, tagLen));
  const parts: Uint8Array[] = [];
  for (let i = 0; i < node.children.length; i++) {
    const b = encodeBoundTuple(ops, node.children[i]!.bound);
    parts.push(be16(b.length), b, be32(childPages[i]!.page));
    if (tagLen !== 0) parts.push(childPages[i]!.tag.subarray(0, tagLen));
  }
  const pageNo = alloc();
  const tag = emit({
    pageNo,
    pageType: PAGE_GIST_INTERIOR,
    itemCount: node.children.length,
    payload: joinBytes(parts),
  });
  return { page: pageNo, tag };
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
    if ("host" in a) {
      // A host bound covers another when their union is the outer bound itself (an unavailable
      // opclass, whose routines are unknown, is not checked).
      const bh = (b as { hb: Uint8Array }).hb;
      if (a.host.usable() && a.hb.length > 0 && cmpBytes(a.host.union(a.hb, bh), a.hb) !== 0) {
        return false;
      }
      continue;
    }
    if ("rng" in a) {
      if (!rangeContains(a.rng, (b as { rng: RangeVal }).rng)) return false;
    } else {
      const bs = b as { smin: Uint8Array; smax: Uint8Array };
      if (cmpBytes(a.smin, bs.smin) > 0 || cmpBytes(bs.smax, a.smax) > 0) return false;
    }
  }
  return true;
}

// buildGistFromLeafKeys builds the persisted R-tree from the index store's leaf keys. The keys are
// decoded and inserted in CANONICAL order (tupleTotalCmp, ties by storage key), so the tree is a pure
// function of the leaf SET — content-deterministic, independent of the original mutation order
// (gist.md §3); the cross-core / golden round-trip property the build relies on.
export function buildGistFromLeafKeys(ops: GistOpclass[], keys: Uint8Array[]): GistTree {
  const entries = keys.map((k) => decodeGistLeafKey(ops, k));
  entries.sort((a, b) => {
    const c = tupleTotalCmp(a.bound, b.bound);
    return c !== 0 ? c : cmpBytes(a.skey, b.skey);
  });
  const tree = newGistTree();
  for (const e of entries) gistInsert(tree, ops, e.bound, e.skey);
  return tree;
}

// readGistLeafKeys walks a persisted GiST R-tree (rooted at root, page types 5/6), collecting each
// leaf's leaf key (bound ‖ skey — the tuple's self-delimiting bound bytes concatenated with the storage
// key). OPCLASS-AGNOSTIC: the whole bound blob is copied verbatim (single- or multi-column), so no
// element type is needed. read returns one page's { pageType, itemCount, payload }. seen holds the
// pages already walked: a page reached twice is a misdirected child pointer (data_corrupted), not a
// reason to recurse without bound; depth bounds the recursion the same way (MAX_TREE_DEPTH).
export function readGistLeafKeys(
  read: (pageNo: number) => GistPageRead,
  pageNo: number,
  out: Uint8Array[],
  seen: Set<number> = new Set<number>(),
  depth = 1,
): void {
  runSync(
    readGistLeafKeysSteps((p) => ioSteps(() => read(p)), pageNo, out, seen, depth, NO_GIST_TAG, 0),
  );
}

export type GistPageRead = { pageType: number; itemCount: number; payload: Uint8Array };

// readGistLeafKeysSteps is readGistLeafKeys over an awaitable page read (an asynchronous open,
// ts-runtime.md §11.1): each page is awaited before its children are followed.
// In an encrypted file (tagLen 16) every interior child pointer carries the child page's tag, which
// read receives with the page number (spec/fileformat/encrypted.md §2).
export function* readGistLeafKeysSteps(
  read: (pageNo: number, tag: Uint8Array) => Steps<GistPageRead>,
  pageNo: number,
  out: Uint8Array[],
  seen: Set<number> = new Set<number>(),
  depth = 1,
  tag: Uint8Array = NO_GIST_TAG,
  tagLen = 0,
): Steps<void> {
  if (seen.has(pageNo)) throw engineError("data_corrupted", "GiST page reached twice");
  seen.add(pageNo);
  if (depth > MAX_TREE_DEPTH)
    throw engineError("data_corrupted", "GiST tree deeper than any valid tree");
  const { pageType, itemCount, payload } = yield* read(pageNo, tag);
  const cur = { pos: 0 };
  if (pageType === PAGE_GIST_LEAF) {
    for (let i = 0; i < itemCount; i++) {
      const blen = readU16(payload, cur);
      const bound = takeBytes(payload, cur, blen);
      const slen = readU16(payload, cur);
      const skey = takeBytes(payload, cur, slen);
      out.push(joinBytes([bound, skey]));
    }
    return;
  }
  if (pageType === PAGE_GIST_INTERIOR) {
    // Each entry is at least a u16 bound length and a u32 child pointer; checking first keeps a
    // corrupt count from sizing the array.
    if (itemCount * (6 + tagLen) > payload.length)
      throw engineError("data_corrupted", "GiST interior item count overruns page");
    const children: { page: number; tag: Uint8Array }[] = [];
    for (let i = 0; i < itemCount; i++) {
      const blen = readU16(payload, cur);
      takeBytes(payload, cur, blen); // skip the union bound
      const page = readU32(payload, cur);
      const ctag = tagLen === 0 ? NO_GIST_TAG : takeBytes(payload, cur, tagLen).slice();
      if (page === 0 && ctag.some((b) => b !== 0))
        throw engineError("data_corrupted", "a pointer to no page carries a tag");
      children.push({ page, tag: ctag });
    }
    for (const c of children)
      yield* readGistLeafKeysSteps(read, c.page, out, seen, depth + 1, c.tag, tagLen);
    return;
  }
  throw engineError("data_corrupted", "expected a GiST node page");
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
