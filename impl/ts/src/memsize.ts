// The logical query-memory size schedule (spec/design/memory.md §3).
//
// Representation-independent byte counts the query-memory account reserves and releases. They are a
// pure function of a value's logical content — never of the JS object layout, a leaf's physical state,
// or whether a column was decoded — so a 54P05 abort is cross-core identical. The constants are
// codegen'd from spec/cost/schedule.toml [memory]; the shared vectors in spec/cost/memory_sizes.toml
// pin the measurement (tests/memory_sizes.test.ts). Plain numbers: the live account stays far below
// 2^53.

import {
  MEMORY_ARRAY_DIM,
  MEMORY_DECIMAL_GROUP,
  MEMORY_ENTRY,
  MEMORY_ROW,
  MEMORY_VALUE,
} from "./costs.ts";
import type { JsonNode } from "./json.ts";
import { type Value, bufferedPayloadLen } from "./value.ts";

// codePointCount counts a JS (UTF-16) string's Unicode code points without allocating: a surrogate
// pair is one, a lone surrogate one, as the [...s] code-point iterator counts. A string with no high
// surrogate (always a one-byte string, which V8 rejects without scanning) is its UTF-16 length.
export function codePointCount(s: string): number {
  if (!HIGH_SURROGATE.test(s)) return s.length;
  const len = s.length;
  let pairs = 0;
  for (let i = 0; i + 1 < len; i++) {
    if ((s.charCodeAt(i) & 0xfc00) === 0xd800 && (s.charCodeAt(i + 1) & 0xfc00) === 0xdc00) {
      pairs++;
      i++;
    }
  }
  return len - pairs;
}

const HIGH_SURROGATE = /[\uD800-\uDBFF]/;

// utf8Length is the UTF-8 byte length of a JS (UTF-16) string, measured without allocating an encoded
// copy. A surrogate pair is one 4-byte code point; a lone surrogate encodes as U+FFFD (3 bytes), the
// TextEncoder behavior. A long string is measured by TextEncoder.encodeInto in chunks that never split
// a surrogate pair, which runs natively and is many times faster than the loop; the counts agree.
export function utf8Length(s: string): number {
  const len = s.length;
  if (len > UTF8_NATIVE_MIN) return utf8LengthNative(s);
  let n = 0;
  for (let i = 0; i < len; i++) {
    const c = s.charCodeAt(i);
    if (c < 0x80) n += 1;
    else if (c < 0x800) n += 2;
    else if (c >= 0xd800 && c <= 0xdbff && i + 1 < len) {
      const d = s.charCodeAt(i + 1);
      if (d >= 0xdc00 && d <= 0xdfff) {
        n += 4;
        i++;
      } else n += 3;
    } else n += 3;
  }
  return n;
}

const UTF8_NATIVE_MIN = 256;
const UTF8_CHUNK = 16384;
const utf8Encoder = new TextEncoder();
// Each UTF-16 unit of a chunk encodes to at most three bytes.
const utf8Scratch = new Uint8Array(3 * UTF8_CHUNK);

function utf8LengthNative(s: string): number {
  const len = s.length;
  let n = 0;
  for (let i = 0; i < len; ) {
    let end = Math.min(i + UTF8_CHUNK, len);
    // A high surrogate ending the chunk starts the next one, so a pair is encoded whole; a lone one
    // is U+FFFD wherever it falls.
    if (end < len) {
      const c = s.charCodeAt(end - 1);
      if (c >= 0xd800 && c <= 0xdbff) end--;
    }
    n += utf8Encoder.encodeInto(s.slice(i, end), utf8Scratch).written;
    i = end;
  }
  return n;
}

// payloadBytes is payload(v) = value_bytes(v) − VALUE: the logical bytes an output-constructing
// kernel charges as scalar_byte (spec/design/cost.md §8.1).
export function payloadBytes(v: Value): number {
  return valueBytes(v) - MEMORY_VALUE;
}

// valueBytes is value_bytes(v) = VALUE + payload(v). A hole (undefined — never a touched slot) is a
// bare node, like NULL.
export function valueBytes(v: Value | undefined): number {
  if (v === undefined) return MEMORY_VALUE;
  switch (v.kind) {
    case "text":
    case "bpchar":
    case "json":
    case "jsonpath":
      return MEMORY_VALUE + utf8Length(v.text);
    case "bytea":
      // The API's bytea form (a result row a host measures) counts as the engine's value does.
      return MEMORY_VALUE + v.bytes.length;
    case "host":
      // A host value counts as its class (memory.md §3): a fixed-width class as a fixed scalar,
      // varbytes (bytea's, the preloaded type, among them) by body length; a float, decimal,
      // interval or jsonb class's value as the built-in value of its class.
      if (v.carried !== undefined) return valueBytes(v.carried);
      if (v.body === undefined || v.entry?.cls === "bytes") return MEMORY_VALUE;
      return MEMORY_VALUE + v.body.length;
    case "enum":
      // An enum counts its label's UTF-8 length, the text it renders (memory.md §3).
      return MEMORY_VALUE + utf8Length(v.e.label);
    case "decimal":
      // The decimal's limbs ARE the codec's base-10^4 groups (no high zero limb; empty for zero).
      return MEMORY_VALUE + MEMORY_DECIMAL_GROUP * v.dec.limbs.length;
    case "array": {
      let n = MEMORY_VALUE + MEMORY_ARRAY_DIM * v.dims.length;
      for (const e of v.elements) n += valueBytes(e);
      return n;
    }
    case "composite": {
      let n = MEMORY_VALUE;
      for (const f of v.fields) n += valueBytes(f);
      return n;
    }
    case "range": {
      let n = MEMORY_VALUE;
      if (v.lower !== null) n += valueBytes(v.lower);
      if (v.upper !== null) n += valueBytes(v.upper);
      return n;
    }
    case "jsonb":
      return jsonbBytes(v.node);
    case "unfetched":
      // A buffered touched value counts as the string it resolves to (large-values.md §16); any
      // other reference is an untouched slot, a bare node.
      return v.ref.buffered === true ? MEMORY_VALUE + bufferedPayloadLen(v.ref) : MEMORY_VALUE;
    default:
      // NULL and fixed-width scalars are a bare node.
      return MEMORY_VALUE;
  }
}

// jsonbBytes is one VALUE per jsonb node plus its string/key bytes and number groups.
function jsonbBytes(node: JsonNode): number {
  switch (node.kind) {
    case "string":
      return MEMORY_VALUE + utf8Length(node.value);
    case "number":
      return MEMORY_VALUE + MEMORY_DECIMAL_GROUP * node.dec.limbs.length;
    case "array": {
      let n = MEMORY_VALUE;
      for (const e of node.elements) n += jsonbBytes(e);
      return n;
    }
    case "object": {
      let n = MEMORY_VALUE;
      for (const m of node.members) n += utf8Length(m.key) + jsonbBytes(m.value);
      return n;
    }
    default:
      return MEMORY_VALUE;
  }
}

// rowBytes is row_bytes(row) = ROW + Σ value_bytes — a projected row, every slot a computed value.
export function rowBytes(row: Value[]): number {
  let n = MEMORY_ROW;
  for (let i = 0; i < row.length; i++) n += valueBytes(row[i]);
  return n;
}

// rowBytesMasked measures a pre-projection row under the plan's touched mask (memory.md §3): an
// untouched slot (i < mask.length && !mask[i]) is a bare VALUE whatever its physical form; touched and
// appended slots count in full.
export function rowBytesMasked(row: Value[], mask: boolean[]): number {
  let n = MEMORY_ROW;
  for (let i = 0; i < row.length; i++) {
    n += i < mask.length && !mask[i] ? MEMORY_VALUE : valueBytes(row[i]);
  }
  return n;
}

// keyBytes is key_bytes(values) = Σ value_bytes — a key or state tuple with no ROW header (memory.md
// §6.1).
export function keyBytes(values: Value[]): number {
  let n = 0;
  for (let i = 0; i < values.length; i++) n += valueBytes(values[i]);
  return n;
}

// entryBytes is entry_bytes(values) = ENTRY + key_bytes — one hash/dedup/group entry (memory.md §6.1).
export function entryBytes(values: Value[]): number {
  return MEMORY_ENTRY + keyBytes(values);
}

// entryBytesAt is entry_bytes of the key at `indices` of `row`, without copying the key out.
export function entryBytesAt(row: Value[], indices: number[]): number {
  let n = MEMORY_ENTRY;
  for (const i of indices) n += valueBytes(row[i]);
  return n;
}

// mapEntryBytes is a spill-capable structure's resident measure of one keyed state-map element
// (memory.md §6.6).
export function mapEntryBytes(key: Value[], value: Value[]): number {
  return MEMORY_ENTRY + keyBytes(key) + keyBytes(value);
}

// hashRowBytes is a spill-capable hash row table's resident measure of one row (memory.md §6.6).
export function hashRowBytes(row: Value[]): number {
  return MEMORY_ENTRY + rowBytes(row);
}

// sortKeyBytes is a collation decoration's measure (memory.md §6.8): each non-NULL collated key counts
// as the bytea value of its sort key, VALUE + length; a NULL key (an absent slot) counts nothing.
export function sortKeyBytes(keys: (Uint8Array | null)[]): number {
  let n = 0;
  for (const k of keys) if (k !== null) n += MEMORY_VALUE + k.length;
  return n;
}
