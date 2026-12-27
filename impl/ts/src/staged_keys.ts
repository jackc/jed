// Pending-write credits (memory.md §7.1). Only the displaced size is
// observable. Directory shape and hash order are private to the store.
import { type LeafShape, PMap } from "./pmap.ts";

const BUCKET_SIZE = 64;

type Bucket = { owner: symbol; values: Map<string, number> };
type Branch = { owner: symbol; children: (Node | undefined)[] };
type Overflow = { owner: symbol; tree: PMap };
type Node = Branch | Bucket | Overflow;

// A binary string owns exactly the key bytes, even when a caller gives
// us a view into a page. Do not decode UTF-8 or retain the page buffer.
function binaryKey(bytes: Uint8Array): string {
  let key = "";
  let i = 0;
  for (; i + 8 <= bytes.length; i += 8) {
    key += String.fromCharCode(
      bytes[i]!,
      bytes[i + 1]!,
      bytes[i + 2]!,
      bytes[i + 3]!,
      bytes[i + 4]!,
      bytes[i + 5]!,
      bytes[i + 6]!,
      bytes[i + 7]!,
    );
  }
  for (; i < bytes.length; i++) key += String.fromCharCode(bytes[i]!);
  return key;
}

function hash(key: string): number {
  let h = 1;
  for (let i = 0; i < key.length; i++) h = (Math.imul(h, 31) + key.charCodeAt(i)) | 0;
  // Mix the high bytes into the low directory levels.
  h = Math.imul(h ^ (h >>> 16), 0x85ebca6b);
  return h ^ (h >>> 13);
}

// Only reached for more than one bucket of distinct keys with identical
// 32-bit hashes. Reuse the persistent tree to avoid ever copying an
// unbounded collision list. Leave room for maximum-size database keys
// and give each entry a minimum weight so leaves have at most 64 entries.
const OVERFLOW_CAP = { c: 2 * 65536, tag: 0 };
const OVERFLOW_SHAPE: LeafShape = {
  fixed: 0,
  var: 0,
  elided: 0,
  bits: 0,
  keyLen: 0,
  sizer: null,
};

function editOverflow(tree: PMap, key: string, size: number | undefined): number {
  const bytes = new Uint8Array(key.length);
  for (let i = 0; i < key.length; i++) bytes[i] = key.charCodeAt(i);
  const old =
    size === undefined
      ? tree.remove(bytes, OVERFLOW_CAP, OVERFLOW_SHAPE, null)
      : tree.insert(
          bytes,
          [{ kind: "int", int: BigInt(size) }],
          bytes.length + OVERFLOW_CAP.c / BUCKET_SIZE,
          OVERFLOW_CAP,
          OVERFLOW_SHAPE,
          null,
        );
  const v = old?.[0];
  return v?.kind === "int" ? Number(v.int) : 0;
}

function split(bucket: Bucket, shift: number): Node {
  const { owner, values } = bucket;
  if (shift === 32) {
    const tree = new PMap();
    for (const [key, size] of values) editOverflow(tree, key, size);
    return { owner, tree };
  }
  const buckets: (Bucket | undefined)[] = new Array(16);
  for (const [key, size] of values) {
    const i = (hash(key) >>> shift) & 15;
    let child = buckets[i];
    if (!child) {
      child = { owner, values: new Map<string, number>() };
      buckets[i] = child;
    }
    child.values.set(key, size);
  }
  const children: (Node | undefined)[] = buckets;
  for (let i = 0; i < children.length; i++) {
    const child = buckets[i];
    if (child && child.values.size > BUCKET_SIZE) children[i] = split(child, shift + 4);
  }
  return { owner, children };
}

export class StagedKeys {
  private root: Node | undefined;
  private owner = Symbol();
  private displaced = 0;

  // Neither snapshot owns shared nodes after a fork. The first write
  // to a path copies it and later writes reuse that private path.
  clone(): StagedKeys {
    const copy = new StagedKeys();
    copy.root = this.root;
    if (this.root) this.owner = Symbol();
    return copy;
  }

  isEmpty(): boolean {
    return this.root === undefined;
  }

  // An omitted size removes the entry. Zero is a stored size.
  change(bytes: Uint8Array, size?: number): number {
    if (!this.root && size === undefined) return 0;
    const key = binaryKey(bytes);
    // Most small statements never need a directory.
    const h = this.root && "children" in this.root ? hash(key) : 0;
    this.root = this.edit(this.root, key, h, 0, size);
    return this.displaced;
  }

  private edit(
    node: Node | undefined,
    key: string,
    h: number,
    shift: number,
    size: number | undefined,
  ): Node | undefined {
    if (!node) {
      this.displaced = 0;
      if (size === undefined) return undefined;
      return { owner: this.owner, values: new Map([[key, size]]) };
    }
    if ("children" in node) {
      const i = (h >>> shift) & 15;
      const old = node.children[i];
      const next = this.edit(old, key, h, shift + 4, size);
      if (old === next) return node;
      const children = node.owner === this.owner ? node.children : node.children.slice();
      children[i] = next;
      if (!next && !children.some(Boolean)) return undefined;
      return node.owner === this.owner ? node : { owner: this.owner, children };
    }
    if ("tree" in node) {
      const tree = node.owner === this.owner ? node.tree : node.tree.clone();
      this.displaced = editOverflow(tree, key, size);
      return tree.isEmpty() ? undefined : { owner: this.owner, tree };
    }
    const old = node.values.get(key);
    this.displaced = old ?? 0;
    if (old === size) return node;
    if (size === undefined && node.values.size === 1) return undefined;
    if (node.owner !== this.owner) node = { owner: this.owner, values: new Map(node.values) };
    if (size === undefined) node.values.delete(key);
    else node.values.set(key, size);
    return node.values.size > BUCKET_SIZE ? split(node, shift) : node;
  }
}
