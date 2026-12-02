// Enum types (spec/design/enum.md): the label table of a `CREATE TYPE … AS ENUM` type and the
// immutable per-label SORT KEY that orders it.
//
// An enum value in memory is a shared EnumLabel — the label and its sort key — taken from the type's
// EnumType label table, so decoding a stored value allocates nothing. Equality, hashing and ordering
// use the sort key alone (unsigned bytes, never JS string order); rendering uses the label (§3).

import { engineError } from "./errors.ts";
import { utf8Length } from "./memsize.ts";

// MAX_LABEL_BYTES is the longest label, in UTF-8 bytes (PostgreSQL's NAMEDATALEN − 1, enum.md §1).
export const MAX_LABEL_BYTES = 63;
// MAX_SORT_KEY is the longest sort key, in bytes (enum.md §3).
export const MAX_SORT_KEY = 255;

// EnumLabel is one label of an enum type: its text and its immutable sort key. Never mutated.
export type EnumLabel = { readonly label: string; readonly sortKey: Uint8Array };

// compareSortKeys orders two sort keys by unsigned bytes, a proper prefix first.
export function compareSortKeys(a: Uint8Array, b: Uint8Array): number {
  const n = a.length < b.length ? a.length : b.length;
  for (let i = 0; i < n; i++) {
    const d = a[i]! - b[i]!;
    if (d !== 0) return d < 0 ? -1 : 1;
  }
  return a.length === b.length ? 0 : a.length < b.length ? -1 : 1;
}

// sortKeysEqual reports byte equality of two sort keys.
export function sortKeysEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

// EnumType is an enum type's definition: its name and its labels in ascending sort-key order (= the
// declaration order). Immutable: `ALTER TYPE … ADD VALUE` builds a new one (withLabel).
export class EnumType {
  readonly name: string;
  readonly labels: readonly EnumLabel[];
  // Label text → index into labels (a lookup only; never iterated).
  private readonly byLabelMap: Map<string, number>;

  constructor(name: string, labels: readonly EnumLabel[]) {
    this.name = name;
    this.labels = labels;
    this.byLabelMap = new Map();
    for (let i = 0; i < labels.length; i++) this.byLabelMap.set(labels[i]!.label, i);
  }

  // create is `CREATE TYPE name AS ENUM (labels…)`: k₀ = [0x80], kᵢ₊₁ = after(kᵢ) (enum.md §3). The
  // caller has checked each label's length and uniqueness.
  static create(name: string, labels: readonly string[]): EnumType {
    const out: EnumLabel[] = [];
    let prev: Uint8Array | null = null;
    for (const l of labels) {
      const key: Uint8Array = keyBetween(prev, null);
      prev = key;
      out.push({ label: l, sortKey: key });
    }
    return new EnumType(name, out);
  }

  // byLabel is the entry for a label text, if the type has it.
  byLabel(label: string): EnumLabel | undefined {
    const i = this.byLabelMap.get(label);
    return i === undefined ? undefined : this.labels[i];
  }

  // position is a label text's index in declaration order, if the type has it.
  position(label: string): number | undefined {
    return this.byLabelMap.get(label);
  }

  // indexOfKey is the index of the label whose sort key is `key` (a binary search), or -1.
  indexOfKey(key: Uint8Array): number {
    let lo = 0;
    let hi = this.labels.length;
    while (lo < hi) {
      const mid = (lo + hi) >>> 1;
      const c = compareSortKeys(this.labels[mid]!.sortKey, key);
      if (c === 0) return mid;
      if (c < 0) lo = mid + 1;
      else hi = mid;
    }
    return -1;
  }

  // byKey is the entry whose sort key is `key`, if any.
  byKey(key: Uint8Array): EnumLabel | undefined {
    const i = this.indexOfKey(key);
    return i < 0 ? undefined : this.labels[i];
  }

  // parse is `enum_in`: the entry for an exact label, else 22P02.
  parse(text: string): EnumLabel {
    const e = this.byLabel(text);
    if (e === undefined) {
      throw engineError(
        "invalid_text_representation",
        `invalid input value for enum ${this.name}: "${text}"`,
      );
    }
    return e;
  }

  // withLabel is a copy of this type with label `label` inserted at index `at` (0 = first), its sort
  // key keyBetween(predecessor, successor) — 54000 when that key would exceed 255 bytes. The
  // existing entries keep their identities: the new table shares them.
  withLabel(label: string, at: number): EnumType {
    const lo = at > 0 ? this.labels[at - 1]!.sortKey : null;
    const hi = at < this.labels.length ? this.labels[at]!.sortKey : null;
    const key = keyBetween(lo, hi);
    if (key.length > MAX_SORT_KEY) {
      throw engineError(
        "program_limit_exceeded",
        `enum "${this.name}" has no room for a new label here`,
      );
    }
    const labels = this.labels.slice();
    labels.splice(at, 0, { label, sortKey: key });
    return new EnumType(this.name, labels);
  }

  // equals is structural equality (name + labels by text and key) — the catalog-tree sync's change
  // test (the Rust PartialEq).
  equals(other: EnumType): boolean {
    if (this === other) return true;
    if (this.name !== other.name || this.labels.length !== other.labels.length) return false;
    for (let i = 0; i < this.labels.length; i++) {
      const a = this.labels[i]!;
      const b = other.labels[i]!;
      if (a !== b && (a.label !== b.label || !sortKeysEqual(a.sortKey, b.sortKey))) return false;
    }
    return true;
  }
}

// labelByteLength is a label's UTF-8 length (the 63-byte limit and the memory size measure bytes,
// never UTF-16 code units).
export function labelByteLength(label: string): number {
  return utf8Length(label);
}

// validSortKey reports whether `key` is a well-formed sort key (enum.md §3): 1 to 255 bytes, every
// byte 01 … FF, the last byte not 01.
export function validSortKey(key: Uint8Array): boolean {
  if (key.length === 0 || key.length > MAX_SORT_KEY) return false;
  for (let i = 0; i < key.length; i++) if (key[i] === 0) return false;
  return key[key.length - 1] !== 0x01;
}

// keyBetween is the sort key of a label placed after `lo` and before `hi`, either absent (enum.md §3
// — a compatibility pin: every core assigns these exact bytes). The result may exceed 255 bytes; the
// caller bounds it.
export function keyBetween(lo: Uint8Array | null, hi: Uint8Array | null): Uint8Array {
  if (lo === null && hi === null) return Uint8Array.of(0x80);
  if (hi === null) return after(lo!);
  if (lo === null) return before(hi);
  return midpoint(lo, hi);
}

function after(k: Uint8Array): Uint8Array {
  const out: number[] = [];
  let i = 0;
  for (;;) {
    if (k[i]! < 0xff) {
      out.push(k[i]! + 1);
      return Uint8Array.from(out);
    }
    out.push(0xff);
    if (i + 1 < k.length) {
      i++;
    } else {
      out.push(0x80);
      return Uint8Array.from(out);
    }
  }
}

function before(k: Uint8Array): Uint8Array {
  const out: number[] = [];
  let i = 0;
  for (;;) {
    const b = k[i]!;
    if (b >= 0x03) {
      out.push(b - 1);
      return Uint8Array.from(out);
    }
    if (b === 0x02) {
      out.push(0x01, 0x80);
      return Uint8Array.from(out);
    }
    // 0x01: never a key's last byte, so k[i + 1..] is a valid key.
    out.push(0x01);
    i++;
  }
}

function midpoint(lo: Uint8Array, hi: Uint8Array): Uint8Array {
  const pad = (i: number): number => (i < lo.length ? lo[i]! : 0x01);
  let n = 0;
  while (pad(n) === hi[n]) n++;
  const a = pad(n);
  const b = hi[n]!;
  const out: number[] = Array.from(hi.subarray(0, n));
  if (b - a >= 2) {
    out.push(Math.floor((a + b) / 2));
  } else if (hi.length > n + 1) {
    out.push(hi[n]!);
  } else {
    out.push(a);
    if (n + 1 < lo.length) {
      for (const x of after(lo.subarray(n + 1))) out.push(x);
    } else {
      out.push(0x80);
    }
  }
  return Uint8Array.from(out);
}
