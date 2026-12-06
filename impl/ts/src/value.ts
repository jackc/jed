import type { Steps } from "./execution.ts";
// Runtime values and three-valued (Kleene) logic.
//
// A Value is SQL NULL, an integer, a boolean, or text. Integers are held as `bigint`
// regardless of declared column type (so i64 is exact — JS `number` cannot represent
// the full i64 range); the declared type governs range checks and key-encoding width.
// A "bool" Value is produced by comparisons and connectives, can be projected/rendered,
// and — now that boolean is storable (spec/design/types.md §9) — is stored in a boolean
// column; a NULL boolean (unknown) is the "null" Value, so {true, false, NULL} is the
// three-valued domain, ordered false < true.

import type { Cap } from "./cap.ts";
import type { ColType } from "./catalog.ts";
import { Decimal, floatShortestExact } from "./decimal.ts";
import { type Interval, intervalCmp, renderInterval } from "./interval.ts";
import { NEG_INFINITY, POS_INFINITY, renderTimestamp, renderTimestamptz } from "./timestamp.ts";
import { renderDate } from "./date.ts";
import { renderTime } from "./time.ts";
import { type EngineError, engineError } from "./errors.ts";
import { rangeOut, rangeOutZoned, rangeTotalCmp } from "./range.ts";
import { type ZoneRef, renderTimestamptzIn } from "./timezone.ts";
import { type JsonNode, jsonNodeCmp, jsonbOut } from "./json.ts";
import { type EnumLabel, compareSortKeys } from "./enum_type.ts";
import type { HostTypeEntry } from "./host_type.ts";
import { hostCmp, hostOutput } from "./host_type.ts";

export type Value =
  | { kind: "null" }
  | { kind: "int"; int: bigint }
  | { kind: "bool"; value: boolean }
  // A zoneless timestamp / UTC-instant timestamptz; micros is the i64 microsecond instant
  // (held as `bigint`, never `number` — the sentinels NEG_INFINITY/POS_INFINITY are
  // -infinity/+infinity). They compare by the instant and never cross-family (timestamp.ts).
  | { kind: "timestamp"; micros: bigint }
  | { kind: "timestamptz"; micros: bigint }
  // A calendar date; days is the i32 day count since 1970-01-01 (held as `bigint`, the core's
  // uniform-integer discipline; the sentinels DATE_NEG_INFINITY/DATE_POS_INFINITY are
  // -infinity/+infinity). Compares by the day count; renders YYYY-MM-DD (spec/design/date.md).
  | { kind: "date"; days: bigint }
  // A time of day; micros is the i64 count of microseconds since midnight, 0 ..= 86_400_000_000
  // (24:00:00 at the top; held as `bigint`). Compares by the count; renders HH:MM:SS[.ffffff]
  // (spec/design/time.md).
  | { kind: "time"; micros: bigint }
  // An interval span — months/days/micros (spec/design/interval.md). Comparison/dedup go through
  // the canonical 128-bit span (intervalSpan), NOT field equality, so '1 mon' == '30 days' while
  // render preserves each value's fields. micros is a bigint (i64 exactness).
  | { kind: "interval"; iv: Interval }
  // The first stored non-integer value; compares by the C collation (UTF-8 byte /
  // code-point order — spec/design/types.md §11). NOT compared with JS `<`/localeCompare,
  // which use UTF-16 code-unit order and disagree above U+FFFF (see compareTextC below).
  | { kind: "text"; text: string }
  // A bpchar value — char(n) / bpchar (spec/design/bpchar.md §2): the string WITH its padding (a
  // char(n) value is exactly n code points). Equality, hashing, ordering and keys use the value with
  // its trailing U+0020 spaces stripped (bpcharTrim); render shows the padding.
  | { kind: "bpchar"; text: string }
  // An exact base-10 decimal (spec/design/decimal.md). Value-equality is scale-insensitive
  // (1.5 == 1.50) and goes through eq3/cmpValue / the DISTINCT value-canonical key.
  | { kind: "decimal"; dec: Decimal }
  // An IEEE 754 binary float (spec/design/float.md). `value` is a plain JS number — which IS
  // binary64, so a f64's number is exact; a f32's number is ALWAYS the `Math.fround`'d
  // value (true binary32), maintained by every constructor/op/cast/literal. NaN/±Infinity are
  // first-class. Comparison/dedup/keys use the TOTAL order (floatTotalCmp): -0 == +0, NaN == NaN,
  // NaN largest — NOT JS `<`/`===` (which give NaN!==NaN and -0===+0 wrong for ordering). Storage
  // preserves the bits verbatim (a stored -0.0 keeps its sign); canonicalization is a compare/key
  // concern only.
  | { kind: "f32"; value: number }
  | { kind: "f64"; value: number }
  // A raw byte string (the bytea column type); compares by UNSIGNED byte order (§13). It
  // holds a Uint8Array — already raw bytes, so unlike text there is NO UTF-16 trap here.
  | { kind: "bytea"; bytes: Uint8Array }
  // A fixed 16-byte UUID (RFC 4122); compares by UNSIGNED byte order over the 16 bytes (§14).
  // Holds a 16-byte Uint8Array — a distinct kind from bytea (renders 8-4-4-4-12, its own
  // comparison family), so a uuid never equals a bytea even with identical bytes.
  | { kind: "uuid"; bytes: Uint8Array }
  // A composite (row) value — an ordered list of field values, recursive (a field may itself be a
  // composite) — spec/design/composite.md §2. The field count and per-field types match the value's
  // composite type; the storage codec / comparator / record_out all recurse over this list.
  // Equality/hashing (DISTINCT/GROUP BY via the value-key path) and eq3/lt3/gt3 are STRUCTURAL
  // (element-wise), recursing into each field's own canonical comparison so a float/decimal/interval
  // field never compares by raw bits (the rule Decimal/Interval already follow).
  | { kind: "composite"; fields: Value[] }
  // A shaped array value (spec/design/array.md §2/§4). Shape is a value property: `dims` holds the
  // per-dimension element counts (row-major), `lbounds` the per-dimension lower bounds (default 1,
  // same length as dims), and `elements` the flattened row-major element values (its length is the
  // product of dims). ndim is dims.length; the empty array is ndim 0 (all arrays empty). Comparison
  // uses PG btree semantics (NULLs comparable and mutually equal — NOT the composite 3VL rule, §5)
  // and, like array_eq/array_cmp, considers dims and lbounds (so [2:4]={1,2,3} ≠ {1,2,3}).
  | { kind: "array"; dims: number[]; lbounds: number[]; elements: Value[] }
  // A range value (spec/design/ranges.md §2/§4) — the distinguished empty range or a non-empty
  // range over a scalar element. `lower`/`upper` are element values; a null bound is
  // unbounded/infinite on that side (and its inclusivity flag is then false). The element type comes
  // from the value's *type*, not stored here (the array precedent). The stored form is CANONICAL
  // (discrete ranges in `[)` form, the empty range normalized — §4), so structural equality on the
  // stored form is the correct value-level equality.
  | {
      kind: "range";
      empty: boolean;
      lower: Value | null;
      upper: Value | null;
      lowerInc: boolean;
      upperInc: boolean;
    }
  // A `json` value (spec/design/json.md §4) — JSON text stored VERBATIM (the original UTF-8 text,
  // preserving whitespace, key order, and duplicate keys), held in `text`. NOT comparable (PG ships
  // no btree/hash opclass — §5); the resolver maps any comparison attempt to 42883. Rendered verbatim
  // (json_out).
  | { kind: "json"; text: string }
  // A `jsonb` value (spec/design/json.md §2) — the canonical tagged-node tree (JsonNode): numbers
  // exact Decimal, object keys deduped + sorted. Comparable by PG's total btree order (§5);
  // equality/ordering go through eq3/lt3/gt3 / the value-key (jsonNodeCmp == 0 IS value equality —
  // the canonical form makes structural equality the value equality). Rendered canonically (jsonb_out).
  | { kind: "jsonb"; node: JsonNode }
  // A `jsonpath` value (spec/design/jsonpath.md, P1a) — the canonical normalized source text. NOT
  // comparable (the resolver maps any comparison to 42883); rendered as its text. Literal-only this
  // slice (a jsonpath column is 0A000), so it never reaches the storage / spill codecs.
  | { kind: "jsonpath"; text: string }
  // An ENUM value (spec/design/enum.md §3): the label and its immutable sort key, shared from the
  // type's label table. Equality, hashing and ordering use the sort key alone (unsigned bytes); render
  // is the label. Only values of one enum type ever meet (the resolver's gate).
  | { kind: "enum"; e: EnumLabel }
  // A HOST-TYPE value (spec/design/host-types.md §3): its type's name and, by its layout class
  // (§2.1), its canonical body (varbytes, bytes(n)) or its integer (int16/int32/int64; `body` is then
  // absent). Equality, hashing and ordering are the class's (§1: the body's bytes, or the integer);
  // render is the type's output. `entry` is the registered type the engine bound it to — absent on a
  // value a host built with hostValue / hostIntValue until the engine binds it to a declared type.
  // Only values of one host type ever meet (the resolver's gate).
  | { kind: "host"; type: string; body: Uint8Array; int?: undefined; entry?: HostTypeEntry }
  | { kind: "host"; type: string; int: bigint; body?: undefined; entry?: HostTypeEntry }
  // An UNFETCHED large-value reference (spec/design/large-values.md §14): a stored
  // external/compressed value loaded as its on-disk pointer instead of being materialized.
  // Internal to the storage/scan layers — the scan layer resolves every column a query
  // touches before the evaluator sees the row, so this kind must never reach a comparison,
  // render, or encode. It is POISONED: those paths throw loudly (an engine bug), never read
  // it as NULL.
  | { kind: "unfetched"; ref: Unfetched };

// The on-disk form of a lazily-loaded value (spec/design/large-values.md §14, generalized to every
// variable-length value by lazy-record.md §5a/L3; spec/fileformat/format.md "Large values") — the
// record's pointer fields (or, for the inline form, a view onto its body bytes), so the scan layer
// can resolve it through the pager (and the cost walk can count its chain pages / decompress slabs)
// without reading the value. `form` is the presence tag: 0x00 inline-deferred (an inline-plain value
// whose decode is deferred — `comp` is the span after the 0x00 tag, kept as a SUBARRAY view of the
// shared faulted page block, FORM (a), zero-copy §5a: the subarray shares (and keeps alive under GC)
// that one block's ArrayBuffer, so a leaf's deferred values share its bytes rather than each owning
// a copy — resident leaf memory ≈ pageSize, §9), 0x02 external-plain / 0x03 inline-compressed / 0x04
// external-compressed the large-value forms; firstPage/storedLen describe the chain for the external
// forms (the payload for plain, the LZ4 block for compressed); rawLen is the decompressed length for
// the compressed forms; comp holds the resident LZ4 block for inline-compressed, or the body-span
// view for inline-deferred. (A value read back from a spill run file owns a fresh copy in `comp` — a
// degenerate form (a), since its page block is long gone — spill.ts.)
//
// Since B4 (spec/design/bplus-reshape.md §5) every form is SELF-RESOLVING: it carries its column type
// (`ty`, a TypeRef — the store's shared column-type array + this value's ordinal) and — for the
// external forms — a plain reference to its database's paging context (`paging`; a GC language needs
// no Rust-style weak handle), so a value the static touched set missed is resolved ON DEMAND at the
// evaluator's column access (the demand-fault backstop, format.ts resolveUnfetchedSelf) instead of
// being read as NULL or poisoning. The handles are resolution PLUMBING, not value identity: any
// comparison/render/encode of an unfetched value stays poisoned (below) exactly as before — the
// stored identity is the pointer fields alone, never `ty`/`paging`. A spill-run-file reload carries
// the SENTINEL handles (sentinelTypeRef + null paging — spill.ts): it rides the sort output unread by
// contract, so touching one stays the loud pre-B4 poison.
export type Unfetched = {
  form: number;
  firstPage: number;
  // firstTag is the tag the external pointer binds to its chain's first page in an encrypted file
  // (spec/fileformat/encrypted.md §2); absent in a plaintext file and for the inline forms.
  firstTag?: Uint8Array;
  storedLen: number;
  rawLen: number;
  comp: Uint8Array | undefined;
  ty: TypeRef;
  paging: UnfetchedPager | null;
  // buffered marks a touched value an eager-lane relation buffer holds by reference instead of
  // resolved (large-values.md §16): every read is an expression's, which resolves it, and query
  // memory charges it at its resolved size (memsize.ts valueBytes). Always a text, bytea, or json
  // value stored out of line or compressed, set on a fresh copy — never on a leaf's shared reference.
  buffered?: boolean;
};

// bufferedPayloadLen is a buffered value's resolved payload length — the UTF-8 / byte length of the
// string it resolves to: the stored length of an external-plain value, the raw (decompressed) length
// of a compressed one.
export function bufferedPayloadLen(u: Unfetched): number {
  return u.form === 0x02 ? u.storedLen : u.rawLen;
}

// TypeRef is a cheap shared reference to a deferred value's column type (bplus-reshape.md B4): the
// store's shared column-type array plus this value's column ordinal — one reference per deferred
// value, no per-value ColType copy. resolveUnfetchedSelf reads cols[idx].
export type TypeRef = { cols: ColType[]; idx: number };

// sentinelTypeRef is the reference of a spill-run-file reload (spill.ts tags 9/10/11/21): the run
// file cannot carry runtime handles, so a reloaded deferred value keeps NO resolvable type — it
// rides the sort output UNREAD (spill.md §4). Touching one is an engine bug and throws loudly in
// resolveUnfetchedSelf, exactly like the pre-B4 poison contract.
export function sentinelTypeRef(): TypeRef {
  return { cols: [], idx: 0 };
}

export function isSentinelTypeRef(t: TypeRef): boolean {
  return t.cols.length === 0;
}

// UnfetchedPager is the opaque handle to the database's paging context a deferred EXTERNAL value
// carries so it can self-resolve at the evaluator's column access (the B4 demand-fault backstop).
// Typed minimally here (paging.ts's SharedPaging satisfies it structurally) so value.ts stays free
// of a value↔paging import cycle; null for the inline forms (they own their bytes) and for a dead
// handle (the open-time reachability walk, whose values are discarded right after chain-marking).
export interface UnfetchedPager {
  // readBodySteps reads the body page a (page, tag) pointer names, opened when the file is encrypted.
  readBodySteps(index: number, tag: Uint8Array): Steps<Uint8Array>;
  // cap is the database's page capacities (a chain page's successor tag width).
  cap(): Cap;
}

// intValue builds a non-null integer value.
export function intValue(n: bigint): Value {
  return { kind: "int", int: n };
}

// nullValue builds a NULL value.
export function nullValue(): Value {
  return { kind: "null" };
}

// boolValue builds a boolean value.
export function boolValue(b: boolean): Value {
  return { kind: "bool", value: b };
}

// textValue builds a non-null text value.
export function textValue(s: string): Value {
  return { kind: "text", text: s };
}

// bpcharValue builds a non-null bpchar value (the padded string).
export function bpcharValue(s: string): Value {
  return { kind: "bpchar", text: s };
}

// bpcharTrim is a bpchar value with its trailing U+0020 spaces removed — the string bpchar equality,
// hashing, ordering and keys use (spec/design/bpchar.md §2/§4). Only the ASCII space is stripped: a
// tab, newline or no-break space is significant.
export function bpcharTrim(s: string): string {
  let end = s.length;
  while (end > 0 && s.charCodeAt(end - 1) === 0x20) end--;
  return end === s.length ? s : s.slice(0, end);
}

// stringView is the string a text or bpchar value compares as — a text value's own string, a bpchar
// value's stripped one (bpchar.md §4/§5) — or null for any other value.
export function stringView(v: Value): string | null {
  if (v.kind === "text") return v.text;
  if (v.kind === "bpchar") return bpcharTrim(v.text);
  return null;
}

// stringPair is the pair of strings two text / bpchar values compare as (stringView), or null when
// either is another kind — the collated comparison paths' text test (bpchar.md §4).
export function stringPair(a: Value, b: Value): [string, string] | null {
  const x = stringView(a);
  if (x === null) return null;
  const y = stringView(b);
  if (y === null) return null;
  return [x, y];
}

// decimalValue builds a non-null decimal value.
export function decimalValue(d: Decimal): Value {
  return { kind: "decimal", dec: d };
}

// float64Value builds a non-null f64 value (the number IS already binary64; verbatim bits).
export function float64Value(n: number): Value {
  return { kind: "f64", value: n };
}

// float32Value builds a non-null f32 value, rounding to binary32 via Math.fround so the
// stored number is exactly the value the f32 width represents (spec/design/float.md §2).
// Every caller building a f32 — literal, cast, arithmetic result, decode — goes through here
// (or Math.fround directly) so a binary64-precision number can never leak into a f32 value.
export function float32Value(n: number): Value {
  return { kind: "f32", value: Math.fround(n) };
}

// canonFloat maps -0 → +0 for comparison / dedup / key encoding (NOT for storage, which keeps the
// sign bit). NaN is left as-is; floatTotalCmp collapses all NaNs to one equivalence class. This is
// the §3 negative-zero canonicalization: -0 and +0 must dedup to one bucket and key identically.
export function canonFloat(n: number): number {
  return Object.is(n, -0) ? 0 : n;
}

// encodeFloat64Key is the float-order-preserving KEY body for an f64 (spec/design/encoding.md §2.8):
// canonicalize (-0 → +0, every NaN → the one quiet pattern 0x7FF8…000), take the bits big-endian,
// then if the sign bit is set flip ALL 64 bits else flip just the sign bit — mapping the binary64
// TOTAL order (§3, -Inf < finite < +Inf < NaN) onto unsigned byte order. Fixed 8 bytes. -0/+0 and any
// two NaNs collapse to one key, so a UNIQUE float key treats them as one. (The stored VALUE codec
// keeps the bits verbatim — only a NaN is canonicalized — since a value never sorts; format.ts.)
export function encodeFloat64Key(n: number): Uint8Array {
  const dv = new DataView(new ArrayBuffer(8));
  if (Number.isNaN(n)) dv.setBigUint64(0, 0x7ff8000000000000n, false);
  else dv.setFloat64(0, canonFloat(n), false); // canonFloat maps -0 → +0
  let bits = dv.getBigUint64(0, false);
  bits ^= bits >> 63n === 1n ? 0xffffffffffffffffn : 0x8000000000000000n;
  dv.setBigUint64(0, bits, false);
  return new Uint8Array(dv.buffer);
}

// encodeFloat32Key is encodeFloat64Key at binary32 width (4 bytes; canonical NaN 0x7FC00000).
export function encodeFloat32Key(n: number): Uint8Array {
  const dv = new DataView(new ArrayBuffer(4));
  if (Number.isNaN(n)) dv.setUint32(0, 0x7fc00000, false);
  else dv.setFloat32(0, canonFloat(n), false);
  let bits = dv.getUint32(0, false);
  bits = (bits >>> 31 === 1 ? bits ^ 0xffffffff : bits ^ 0x80000000) >>> 0;
  dv.setUint32(0, bits, false);
  return new Uint8Array(dv.buffer);
}

// floatTotalCmp is the float TOTAL order (PostgreSQL's float8 btree order — spec/design/float.md
// §3), NOT raw IEEE: -Infinity < (finite) < +Infinity < NaN, with -0 == +0 and NaN == NaN (all
// NaNs one equivalence class). Returns <0, 0, >0. Raw JS `<`/`===` are wrong here (NaN!==NaN, NaN
// comparisons are all false), so the order is built explicitly. This drives =/</>/<=/>=, ORDER BY,
// MIN/MAX, DISTINCT/GROUP BY, and SUM/AVG's canonical sort for BOTH float widths.
export function floatTotalCmp(a: number, b: number): number {
  const an = Number.isNaN(a);
  const bn = Number.isNaN(b);
  // NaN is the single largest value (above +Infinity); two NaNs are equal.
  if (an || bn) return an && bn ? 0 : an ? 1 : -1;
  // Finite/Infinite: canonicalize -0 → +0 so -0 == +0, then compare numerically. JS `<`/`>` are
  // correct for the finite + ±Infinity range once NaN and -0 are handled.
  const ca = canonFloat(a);
  const cb = canonFloat(b);
  return ca < cb ? -1 : ca > cb ? 1 : 0;
}

// byteaValue builds a non-null bytea value from raw bytes.
export function byteaValue(b: Uint8Array): Value {
  return { kind: "bytea", bytes: b };
}

// Values may share storage inside the engine. At a host boundary copy their mutable payloads so
// changing a bind argument or returned row cannot alter committed data or a retained query plan.
export function copyHostValue(v: Value): Value {
  switch (v.kind) {
    case "bytea":
    case "uuid":
      return { ...v, bytes: new Uint8Array(v.bytes) };
    case "decimal":
      return { ...v, dec: Decimal.fromParts(v.dec.neg, v.dec.scale, v.dec.limbs.slice()) };
    case "interval":
      return { ...v, iv: { ...v.iv } };
    case "composite":
      return { ...v, fields: v.fields.map(copyHostValue) };
    case "array":
      return {
        ...v,
        dims: v.dims.slice(),
        lbounds: v.lbounds.slice(),
        elements: v.elements.map(copyHostValue),
      };
    case "range":
      return {
        ...v,
        lower: v.lower === null ? null : copyHostValue(v.lower),
        upper: v.upper === null ? null : copyHostValue(v.upper),
      };
    case "jsonb":
      return { ...v, node: copyHostJson(v.node) };
    case "enum":
      // An enum label entry is immutable and shared; the value object is copied.
      return { ...v };
    case "host":
      // The type entry is shared; the body is copied.
      return v.body === undefined ? { ...v } : { ...v, body: v.body.slice() };
    case "unfetched":
      throw new Error("BUG: unfetched large value escaped the storage layer");
    default:
      return { ...v };
  }
}

function copyHostJson(v: JsonNode): JsonNode {
  switch (v.kind) {
    case "number":
      return { ...v, dec: Decimal.fromParts(v.dec.neg, v.dec.scale, v.dec.limbs.slice()) };
    case "array":
      return { ...v, elements: v.elements.map(copyHostJson) };
    case "object":
      return {
        ...v,
        members: v.members.map(({ key, value }) => ({ key, value: copyHostJson(value) })),
      };
    default:
      return { ...v };
  }
}

// uuidValue builds a non-null uuid value from its 16 raw bytes (parseUuid guarantees 16).
export function uuidValue(b: Uint8Array): Value {
  return { kind: "uuid", bytes: b };
}

// timestampValue builds a non-null timestamp from its i64 microsecond instant.
export function timestampValue(m: bigint): Value {
  return { kind: "timestamp", micros: m };
}

// timestamptzValue builds a non-null timestamptz from its i64 microsecond instant.
export function timestamptzValue(m: bigint): Value {
  return { kind: "timestamptz", micros: m };
}

// intervalValue builds a non-null interval value.
export function intervalValue(iv: Interval): Value {
  return { kind: "interval", iv };
}

// dateValue builds a non-null date from its i32 day count since 1970-01-01 (as a bigint).
export function dateValue(days: bigint): Value {
  return { kind: "date", days };
}

// timeValue builds a non-null time from its µs since midnight (spec/design/time.md).
export function timeValue(micros: bigint): Value {
  return { kind: "time", micros };
}

// jsonValue builds a non-null json value from its verbatim UTF-8 text (spec/design/json.md §4).
export function jsonValue(text: string): Value {
  return { kind: "json", text };
}

// jsonbValue builds a non-null jsonb value from its canonical node tree (spec/design/json.md §2).
export function jsonbValue(node: JsonNode): Value {
  return { kind: "jsonb", node };
}

// jsonPathValue builds a non-null jsonpath value from its canonical normalized text
// (spec/design/jsonpath.md, P1a).
export function jsonPathValue(text: string): Value {
  return { kind: "jsonpath", text };
}

// compositeValue builds a composite (row) value from its ordered field values (spec/design/composite.md §2).
export function compositeValue(fields: Value[]): Value {
  return { kind: "composite", fields };
}

// arrayValue builds a 1-D array value with the default lower bound 1 (spec/design/array.md §2); an
// empty list is the empty array (ndim 0).
export function arrayValue(elements: Value[]): Value {
  if (elements.length === 0) return { kind: "array", dims: [], lbounds: [], elements: [] };
  return { kind: "array", dims: [elements.length], lbounds: [1], elements };
}

// emptyArray is the empty array `{}` (ndim 0).
export function emptyArray(): Value {
  return { kind: "array", dims: [], lbounds: [], elements: [] };
}

// emptyRangeValue is the empty range (the canonical representation: no bounds, no inclusivity —
// spec/design/ranges.md §4).
export function emptyRangeValue(): Value {
  return { kind: "range", empty: true, lower: null, upper: null, lowerInc: false, upperInc: false };
}

// rangeValue builds a non-empty range value from canonical bounds (a null bound is infinite).
export function rangeValue(
  lower: Value | null,
  upper: Value | null,
  lowerInc: boolean,
  upperInc: boolean,
): Value {
  return { kind: "range", empty: false, lower, upper, lowerInc, upperInc };
}

// arrayNdim is the dimension count of an array value (0 = the empty array).
export function arrayNdim(a: { dims: number[] }): number {
  return a.dims.length;
}

// arrayUbound is the upper bound of dimension d (lb + len - 1). JS numbers do not wrap, and every
// value the engine builds satisfies checkArrayBounds, so the result is always within the i32 domain.
export function arrayUbound(a: { dims: number[]; lbounds: number[] }, d: number): number {
  return a.lbounds[d] + a.dims[d] - 1;
}

// ARRAY_MAX_SIZE is PostgreSQL's MaxArraySize (MaxAllocSize / sizeof(Datum) = 134217727): the number
// quoted by the "array size exceeds the maximum allowed" message when a declared dimension's length
// overflows (spec/design/array.md §7).
export const ARRAY_MAX_SIZE = 134217727;

// checkArrayBounds is PostgreSQL's ArrayCheckBounds (spec/design/array.md §4): every dimension's
// `lb + len` must fit in an i32, so an array's last subscript is at most i32::MAX − 1 and subscript
// arithmetic can never overflow. Every value-producing path that can grow a dimension or set a lower
// bound (array_in, array_append/array_prepend, array_cat) runs it; a violation is 54000 "array lower
// bound is too large: <lb>" (PG's message, the offending lower bound).
export function checkArrayBounds(dims: number[], lbounds: number[]): void {
  for (let d = 0; d < dims.length; d++) {
    if (lbounds[d]! + dims[d]! > 2147483647) {
      throw engineError("program_limit_exceeded", `array lower bound is too large: ${lbounds[d]}`);
    }
  }
}

// compareBytea compares two byte strings by UNSIGNED byte order (Uint8Array elements are
// 0–255, so a direct element comparison is unsigned). Returns <0, 0, >0. No encoding step,
// so the UTF-16 trap that complicates text (compareTextC) does not apply. A shorter value
// that is a prefix of a longer one sorts first.
export function compareBytea(a: Uint8Array, b: Uint8Array): number {
  const n = a.length < b.length ? a.length : b.length;
  for (let i = 0; i < n; i++) {
    if (a[i] !== b[i]) return a[i]! < b[i]! ? -1 : 1;
  }
  return a.length === b.length ? 0 : a.length < b.length ? -1 : 1;
}

const HEX_DIGITS = "0123456789abcdef";

// renderByteaHex renders raw bytes as PostgreSQL's hex output form: a `\x` prefix followed
// by the LOWERCASE hex of each byte. The empty value renders as the bare prefix `\x`. The
// spelling must be byte-identical across cores (CLAUDE.md §8).
export function renderByteaHex(bytes: Uint8Array): string {
  let s = "\\x";
  for (let i = 0; i < bytes.length; i++) {
    const byte = bytes[i]!;
    s += HEX_DIGITS[byte >> 4]! + HEX_DIGITS[byte & 0xf]!;
  }
  return s;
}

// parseByteaHex decodes a bytea literal from its hex input form (spec/design/types.md §13):
// a `\x` prefix followed by hexadecimal digit pairs (case-insensitive), each pair one byte, with
// whitespace allowed between pairs (decodeHexPairs, over the string's UTF-8 bytes); `\x` alone is
// the empty byte string. The inverse of renderByteaHex, so a value round-trips. Returns the bytes
// on success, or { error } carrying PostgreSQL's message (the caller raises it as a 22P02).
// decodeByteaLiteral routes here only a string that begins with `\x`; any other string is the
// traditional escape input form, decoded by decode(s, 'escape')'s kernel instead.
export function parseByteaHex(s: string): { bytes: Uint8Array } | { error: string } {
  if (s.length < 2 || s[0] !== "\\" || s[1] !== "x") {
    return { error: "bytea hex input must begin with \\x" };
  }
  return decodeHexPairs(HEX_INPUT_ENCODER.encode(s.slice(2)));
}

const HEX_INPUT_ENCODER = new TextEncoder();
const HEX_ERROR_DECODER = new TextDecoder();

// Successful hex input is ASCII, so it can be scanned directly without an intermediate UTF-8
// buffer. Malformed input uses the byte decoder below: this keeps its first-error ordering and
// full UTF-8 error character, including TextEncoder's replacement of unpaired UTF-16 surrogates.
export function decodeHexString(s: string): { bytes: Uint8Array } | { error: string } {
  const out = new Uint8Array(s.length >> 1);
  let j = 0;
  let i = 0;
  while (i < s.length) {
    const c = s.charCodeAt(i);
    if (c === 32 || c === 10 || c === 9 || c === 13) {
      i++;
      continue;
    }
    const hi = hexVal(c);
    if (hi < 0 || i + 1 >= s.length) return decodeHexPairs(HEX_INPUT_ENCODER.encode(s));
    const lo = hexVal(s.charCodeAt(i + 1));
    if (lo < 0) return decodeHexPairs(HEX_INPUT_ENCODER.encode(s));
    i += 2;
    out[j++] = (hi << 4) | lo;
  }
  return { bytes: filledPrefix(out, j) };
}

// decodeHexPairs is PostgreSQL's hex_decode_safe (encode.c), shared by bytea hex input and
// decode(s, 'hex'): hexadecimal digit pairs (case-insensitive), each pair one byte. A space, tab,
// newline, or carriage return is skipped *between* pairs only — inside a pair it is an invalid
// digit. The scan is left to right, so the first failure wins: a non-hex byte is `invalid
// hexadecimal digit: "<c>"` (the whole UTF-8 character starting there, as pg_mblen_range takes it),
// and a final lone digit is `invalid hexadecimal data: odd number of digits`. Returns the bytes, or
// { error } carrying PostgreSQL's message; each caller picks the SQLSTATE.
export function decodeHexPairs(bytes: Uint8Array): { bytes: Uint8Array } | { error: string } {
  const out = new Uint8Array(bytes.length >> 1);
  let j = 0;
  let i = 0;
  while (i < bytes.length) {
    const c = bytes[i]!;
    if (c === 32 || c === 10 || c === 9 || c === 13) {
      i++; // ' ' '\n' '\t' '\r'
      continue;
    }
    const hi = hexVal(c);
    if (hi < 0) return { error: invalidHexDigit(bytes, i) };
    i++;
    if (i >= bytes.length) return { error: "invalid hexadecimal data: odd number of digits" };
    const lo = hexVal(bytes[i]!);
    if (lo < 0) return { error: invalidHexDigit(bytes, i) };
    i++;
    out[j++] = (hi << 4) | lo;
  }
  return { bytes: filledPrefix(out, j) };
}

// filledPrefix is the first n bytes a decoder wrote into out, sized for its longest possible output:
// out itself when it is full, else a copy, so the result never holds the unused tail.
export function filledPrefix(out: Uint8Array, n: number): Uint8Array {
  return n === out.length ? out : out.slice(0, n);
}

// invalidHexDigit is PostgreSQL's `invalid hexadecimal digit: "<c>"` message for the character
// starting at bytes[i]: its UTF-8 sequence length by lead byte (pg_utf_mblen), clamped to the
// input's end (pg_mblen_range).
function invalidHexDigit(bytes: Uint8Array, i: number): string {
  const lead = bytes[i]!;
  let n = 1;
  if ((lead & 0xe0) === 0xc0) n = 2;
  else if ((lead & 0xf0) === 0xe0) n = 3;
  else if ((lead & 0xf8) === 0xf0) n = 4;
  const end = Math.min(i + n, bytes.length);
  return `invalid hexadecimal digit: "${HEX_ERROR_DECODER.decode(bytes.subarray(i, end))}"`;
}

// hexVal returns one hex digit's value (0–15) from its char code, or -1 if not [0-9a-fA-F].
function hexVal(c: number): number {
  if (c >= 48 && c <= 57) return c - 48; // 0-9
  if (c >= 97 && c <= 102) return c - 97 + 10; // a-f
  if (c >= 65 && c <= 70) return c - 65 + 10; // A-F
  return -1;
}

// renderUuid formats 16 bytes as the canonical RFC 4122 text form: 32 LOWERCASE hex digits in
// the 8-4-4-4-12 grouping joined by hyphens (PostgreSQL uuid_out). Byte-identical across cores
// (CLAUDE.md §8), so the case and grouping are fixed here.
export function renderUuid(bytes: Uint8Array): string {
  let s = "";
  for (let i = 0; i < 16; i++) {
    if (i === 4 || i === 6 || i === 8 || i === 10) s += "-";
    const byte = bytes[i]!;
    s += HEX_DIGITS[byte >> 4]! + HEX_DIGITS[byte & 0xf]!;
  }
  return s;
}

// parseUuid decodes a uuid literal replicating PostgreSQL's uuid_in (spec/design/types.md §14):
// an optional surrounding `{ }`, then 16 bytes as two hex digits each (case-insensitive), with an
// optional hyphen consumed only after a whole pair of bytes (odd byte index, never the last) — so
// the canonical 8-4-4-4-12 form, a hyphen-less 32-hex run, and the every-4-digit grouping all
// parse, while a hyphen elsewhere is rejected (PG's exact algorithm, not a looser strip-all). The
// inverse of renderUuid for the canonical form, so a value round-trips. Returns the bytes, or
// { error } describing malformed input (the caller raises it as a 22P02).
export function parseUuid(s: string): { bytes: Uint8Array } | { error: string } {
  let pos = 0;
  const braces = s.length > 0 && s[0] === "{";
  if (braces) pos = 1;
  const out = new Uint8Array(16);
  for (let i = 0; i < 16; i++) {
    if (pos + 1 >= s.length) return { error: "invalid uuid: too few hexadecimal digits" };
    const hi = hexVal(s.charCodeAt(pos));
    const lo = hexVal(s.charCodeAt(pos + 1));
    if (hi < 0 || lo < 0) return { error: "invalid hexadecimal digit in uuid" };
    out[i] = (hi << 4) | lo;
    pos += 2;
    // A hyphen is consumed only after a whole pair of bytes (odd byte index) and never after
    // the last byte — exactly PostgreSQL's string_to_uuid rule.
    if (i % 2 === 1 && i < 15 && s[pos] === "-") pos++;
  }
  if (braces) {
    if (s[pos] !== "}") return { error: "invalid uuid: missing or misplaced closing brace" };
    pos++;
  }
  if (pos !== s.length) return { error: "invalid uuid: trailing characters after the 16 bytes" };
  return { bytes: out };
}

// numericCmp compares two numeric values by value, promoting an integer operand to decimal
// when its sibling is decimal (the integer↔decimal cross-family rule — spec/types/compare.toml).
// Returns undefined for any non-numeric pair (text, boolean, NULL), which callers treat as
// UNKNOWN.
function numericCmp(a: Value, b: Value): number | undefined {
  if (a.kind === "int" && b.kind === "int") return a.int < b.int ? -1 : a.int > b.int ? 1 : 0;
  if (a.kind === "decimal" && b.kind === "decimal") return a.dec.cmpValue(b.dec);
  if (a.kind === "int" && b.kind === "decimal") return Decimal.fromBigInt(a.int).cmpValue(b.dec);
  if (a.kind === "decimal" && b.kind === "int") return a.dec.cmpValue(Decimal.fromBigInt(b.int));
  // A mixed-width float pair (a row field, an IN-subquery row, …) compares at f64 under the total
  // order — an f32 value is already its exact f64 widening as a JS number (float.md §2/§3).
  if ((a.kind === "f32" && b.kind === "f64") || (a.kind === "f64" && b.kind === "f32")) {
    return floatTotalCmp(a.value, b.value);
  }
  return undefined;
}

// compareTextC compares two strings by the `C` collation: the lexicographic order of
// their UTF-8 byte encodings, which for UTF-8 equals Unicode code-point order. Returns
// <0, 0, >0. THIS IS THE CROSS-CORE DETERMINISM TRAP (CLAUDE.md §8, spec/design/types.md
// §11): JS string `<` and localeCompare compare by UTF-16 CODE UNITS, which disagree with
// UTF-8 byte order for any character above U+FFFF (e.g. U+F900 vs U+1F600). Rust (str Ord)
// and Go (string compare) are byte order natively; TS must encode to UTF-8 and memcmp to
// match them. Pinned by the astral-char case in spec/conformance/suites/types/text.test.
const TEXT_ENCODER = new TextEncoder();
export function compareTextC(a: string, b: string): number {
  if (a === b) return 0; // fast path: equal strings encode to equal bytes
  const ba = TEXT_ENCODER.encode(a);
  const bb = TEXT_ENCODER.encode(b);
  const n = ba.length < bb.length ? ba.length : bb.length;
  for (let i = 0; i < n; i++) {
    if (ba[i] !== bb[i]) return ba[i]! < bb[i]! ? -1 : 1;
  }
  return ba.length === bb.length ? 0 : ba.length < bb.length ? -1 : 1;
}

// ThreeValued is the result of a three-valued comparison (CLAUDE.md §4):
// TRUE / FALSE / UNKNOWN. UNKNOWN arises whenever a NULL participates.
export type ThreeValued = "true" | "false" | "unknown";

// isTrue reports whether a WHERE expression keeps a row: only boolean TRUE selects;
// FALSE and NULL/unknown both reject (CLAUDE.md §4, Kleene).
export function isTrue(v: Value): boolean {
  return v.kind === "bool" && v.value;
}

function bool3(b: boolean): ThreeValued {
  return b ? "true" : "false";
}

// sqlLiteral renders v as a SQL literal that re-parses to v when assigned to a column of its type
// (introspection.md §5 column_default): an integer, decimal, or boolean renders bare by render;
// every other value renders its canonical text quoted, ' doubled. NULL renders NULL.
export function sqlLiteral(v: Value): string {
  switch (v.kind) {
    case "null":
    case "int":
    case "bool":
    case "decimal":
      return render(v);
    default:
      return `'${render(v).replaceAll("'", "''")}'`;
  }
}

// render formats for conformance output: integers as shortest decimal, booleans as the
// canonical "true"/"false", NULL (including a NULL/unknown boolean) as the literal
// "NULL" (spec/design/conformance.md §1; the canonical spelling is a §8 decision).
// BigInt#toString gives the plain decimal with no `n` suffix, matching Go's FormatInt. This is the
// zone-free canonical render: a timestamptz renders in UTC (`+00`) at any depth, so the text
// re-parses to the same instant under any session zone. Session.render renders the way PostgreSQL
// shows a result column, in the session zone (spec/design/timezones.md §9.5).
export function render(v: Value): string {
  switch (v.kind) {
    case "null":
      return "NULL";
    case "bool":
      return v.value ? "true" : "false";
    case "text":
      return v.text;
    // A bpchar renders with its padding (bpchar.md §2).
    case "bpchar":
      return v.text;
    case "decimal":
      // Decimal renders as its canonical base-10 string, preserving display scale
      // (the D tag — spec/design/decimal.md §6).
      return v.dec.render();
    // PostgreSQL's float4out / float8out text (spec/design/float.md §9).
    case "f32":
      return renderFloatPg(v.value, true);
    case "f64":
      return renderFloatPg(v.value, false);
    case "bytea":
      return renderByteaHex(v.bytes);
    case "uuid":
      // Canonical 8-4-4-4-12 lowercase-hex form (PG uuid_out).
      return renderUuid(v.bytes);
    case "timestamp":
      return renderTimestamp(v.micros);
    case "timestamptz":
      // The zone-free canonical render (UTC, `+00`); renderIn renders in a session zone.
      return renderTimestamptz(v.micros);
    case "date":
      return renderDate(v.days);
    case "time":
      return renderTime(v.micros);
    case "interval":
      return renderInterval(v.iv);
    case "composite":
      // A composite renders as PG record_out: `(f1,f2,…)` with per-field quoting
      // (spec/design/composite.md §8). The renderer recurses (a composite field's text is itself
      // quoted because it contains parens/commas).
      return recordOut(v.fields);
    case "array":
      // An array renders as PG array_out: `{e1,e2,…}` (nested braces for a multidim value, an
      // optional `[l:u]=` prefix when any lower bound ≠ 1), with per-element quoting and an unquoted
      // `NULL` for a null element (spec/design/array.md §7).
      return arrayOut(v);
    case "range":
      // A range renders as PG range_out: `empty`, or `[lo,hi)` with bracket/inclusivity, an omitted
      // bound for infinite, and per-bound quoting where the element text has special chars (e.g. a
      // tsrange bound's space — spec/design/ranges.md §5).
      return rangeOut(v);
    case "json":
      // json renders its stored bytes verbatim (json_out — the identity, §4).
      return v.text;
    case "jsonb":
      // jsonb renders the canonical PG text (jsonb_out — §6.2).
      return jsonbOut(v.node);
    case "jsonpath":
      // jsonpath renders its stored canonical normalized text (spec/design/jsonpath.md §2).
      return v.text;
    case "enum":
      // An enum renders its label (enum_out, spec/design/enum.md §2).
      return v.e.label;
    case "host":
      // A host value renders through its type's output (host-types.md §3).
      return hostOutput(v);
    case "unfetched":
      throw new Error("BUG: unfetched large value escaped the storage layer");
    default:
      return v.int.toString();
  }
}

// renderIn renders v as PostgreSQL shows a result column in a session zone (timezones.md §9.5):
// exactly render, except every timestamptz — at any depth inside an array, composite, or range —
// renders in zone (`+HH` / `+HH:MM` / `+HH:MM:SS`; ±infinity bare). Throws 22008 only for a finite
// instant whose local reading leaves the i64 range (timezones.md §6).
export function renderIn(v: Value, zone: ZoneRef): string {
  return renderZoned(v, zone);
}

// renderZoned is the shared body of render (zone = null, the canonical UTC render, infallible) and
// renderIn (a zone).
function renderZoned(v: Value, zone: ZoneRef | null): string {
  switch (v.kind) {
    case "timestamptz":
      return zone === null ? renderTimestamptz(v.micros) : renderTimestamptzIn(zone, v.micros);
    case "composite":
      return recordOutZoned(v.fields, zone);
    case "array":
      return arrayOutZoned(v, zone);
    case "range":
      return rangeOutZoned(v, zone);
    default:
      return render(v);
  }
}

// zoneRenderCount is how many finite timestamptz values a session-zone render of v converts — each
// one timezone cost unit when the engine renders it (the array → text cast, timezones.md §9.5).
// NULL and ±infinity count nothing; containers are walked at every depth.
export function zoneRenderCount(v: Value): number {
  switch (v.kind) {
    case "timestamptz":
      return v.micros !== NEG_INFINITY && v.micros !== POS_INFINITY ? 1 : 0;
    case "composite":
      return v.fields.reduce((n, f) => n + zoneRenderCount(f), 0);
    case "array":
      return v.elements.reduce((n, e) => n + zoneRenderCount(e), 0);
    case "range":
      return (
        (v.lower !== null ? zoneRenderCount(v.lower) : 0) +
        (v.upper !== null ? zoneRenderCount(v.upper) : 0)
      );
    default:
      return 0;
  }
}

// recordOut is PostgreSQL record_out (spec/design/composite.md §8): render a composite's fields as
// `(f1,f2,…)`. A NULL field is the empty string between delimiters (unquoted); every other field is
// rendered by its own `render` and double-quoted iff it is empty or contains a delimiter / quote /
// backslash / whitespace. Inside the quotes PostgreSQL DOUBLES an embedded `"` → `""` and an embedded
// `\` → `\\` (NOT backslash-escaping — `record_in` is the exact inverse). Recurses naturally — a
// nested composite's text contains parens/commas, so it is quoted. The spelling must equal PG
// byte-for-byte (CLAUDE.md §8).
export function recordOut(fields: Value[]): string {
  return recordOutZoned(fields, null);
}

// recordOutZoned is recordOut with each field rendered by renderZoned — a timestamptz field in zone
// when one is given (timezones.md §9.5).
export function recordOutZoned(fields: Value[], zone: ZoneRef | null): string {
  let out = "(";
  for (let i = 0; i < fields.length; i++) {
    if (i > 0) out += ",";
    const f = fields[i]!;
    if (f.kind === "null") continue; // a NULL field is the empty string between delimiters (unquoted)
    const s = renderElementZoned(f, zone);
    if (recordFieldNeedsQuote(s)) {
      out += '"';
      for (const ch of s) {
        // PG doubles `"` and `\` (rowtypes.c record_out): emit the char twice.
        if (ch === '"' || ch === "\\") out += ch;
        out += ch;
      }
      out += '"';
    } else {
      out += s;
    }
  }
  out += ")";
  return out;
}

// renderElementZoned renders v as an element of a container's text (an array element or a composite
// field): exactly renderZoned, except a boolean is PostgreSQL's boolout spelling t/f — the text
// array_out / record_out embed ({t,f}, (t,1)). The top-level result cell keeps the canonical
// true/false (conformance.md §1), and a bool -> text cast stays true/false as PostgreSQL's booltext
// (spec/design/array.md §7).
function renderElementZoned(v: Value, zone: ZoneRef | null): string {
  if (v.kind === "bool") return v.value ? "t" : "f";
  return renderZoned(v, zone);
}

// recordFieldNeedsQuote reports whether a record_out field token must be double-quoted: the empty
// string, or any token containing a comma, parenthesis, double-quote, backslash, or whitespace
// (C-locale isspace: space, tab, newline, vertical tab \v=0x0b, form feed \f=0x0c, carriage return)
// — PostgreSQL's exact rule.
function recordFieldNeedsQuote(s: string): boolean {
  if (s.length === 0) return true;
  for (const c of s) {
    if (
      c === '"' ||
      c === "\\" ||
      c === "(" ||
      c === ")" ||
      c === "," ||
      c === " " ||
      c === "\t" ||
      c === "\n" ||
      c === "\v" ||
      c === "\f" ||
      c === "\r"
    ) {
      return true;
    }
  }
  return false;
}

// arrayOut is PostgreSQL array_out (spec/design/array.md §7): render an array as `{e1,e2,…}`, with
// nested braces for a multidimensional value and an optional `[l1:u1][l2:u2]=` lower-bound prefix
// when ANY lower bound differs from 1. A NULL element is the unquoted token `NULL`; every other
// element is rendered by its own `render` and double-quoted iff it is empty, equals the literal
// `NULL` (case-insensitive), or contains a delimiter / brace / quote / backslash / whitespace.
// Inside the quotes PostgreSQL BACKSLASH-ESCAPES an embedded `"` → `\"` and `\` → `\\` (the contrast
// with record_out doubling). The empty array renders `{}`. Equals PG byte-for-byte (CLAUDE.md §8).
export function arrayOut(a: { dims: number[]; lbounds: number[]; elements: Value[] }): string {
  return arrayOutZoned(a, null);
}

// arrayOutZoned is arrayOut with each element rendered by renderZoned — a timestamptz at any depth in
// zone when one is given (the session render and the array → text cast, timezones.md §9.5).
export function arrayOutZoned(
  a: { dims: number[]; lbounds: number[]; elements: Value[] },
  zone: ZoneRef | null,
): string {
  if (a.elements.length === 0) return "{}"; // the empty array (ndim 0)
  let out = "";
  if (a.lbounds.some((lb) => lb !== 1)) {
    for (let d = 0; d < a.dims.length; d++) {
      out += `[${a.lbounds[d]}:${arrayUbound(a, d)}]`;
    }
    out += "=";
  }
  const cursor = { i: 0 };
  return out + renderArrayDim(a, 0, cursor, zone);
}

// renderArrayDim renders the brace structure for dimension d of a, consuming flattened elements via
// the cursor (the helper for arrayOut). The innermost dimension renders elements; outer dims recurse.
function renderArrayDim(
  a: { dims: number[]; elements: Value[] },
  d: number,
  cursor: { i: number },
  zone: ZoneRef | null,
): string {
  let out = "{";
  for (let k = 0; k < a.dims[d]!; k++) {
    if (k > 0) out += ",";
    if (d + 1 === a.dims.length) {
      out += renderArrayElem(a.elements[cursor.i]!, zone);
      cursor.i++;
    } else {
      out += renderArrayDim(a, d + 1, cursor, zone);
    }
  }
  return out + "}";
}

// renderArrayElem renders one array element (PG array_out quoting; a NULL element is unquoted NULL).
function renderArrayElem(e: Value, zone: ZoneRef | null): string {
  if (e.kind === "null") return "NULL";
  const s = renderElementZoned(e, zone);
  if (!arrayElemNeedsQuote(s)) return s;
  let out = '"';
  for (const ch of s) {
    if (ch === '"' || ch === "\\") out += "\\";
    out += ch;
  }
  return out + '"';
}

// arrayElemNeedsQuote reports whether an array_out element token must be double-quoted: the empty
// string, the literal `NULL` (any case — else it would parse back as a NULL element), or any token
// containing a comma, brace, double-quote, backslash, or whitespace — PostgreSQL's exact rule.
function arrayElemNeedsQuote(s: string): boolean {
  if (s.length === 0 || s.toUpperCase() === "NULL") return true;
  for (const c of s) {
    if (
      c === '"' ||
      c === "\\" ||
      c === "{" ||
      c === "}" ||
      c === "," ||
      c === " " ||
      c === "\t" ||
      c === "\n" ||
      c === "\v" ||
      c === "\f" ||
      c === "\r"
    ) {
      return true;
    }
  }
  return false;
}

// ParsedArray is the result of parseArrayLiteral: the shape (dims/lbounds) and the flattened
// row-major elements, each already converted by the caller's convert function.
export interface ParsedArray<V> {
  dims: number[];
  lbounds: number[];
  elements: V[];
}

// ARRAY_MAXDIM is PostgreSQL's MAXDIM — the most dimensions an array literal may have
// (spec/design/array.md §7).
const ARRAY_MAXDIM = 6;

// malformedArray is the 22P02 `malformed array literal: "{input}"` error with PostgreSQL's Detail
// naming where the scan stopped (spec/design/error-fields.md §9.9.2); undefined leaves no Detail
// (jed's seventh-dimension case).
function malformedArray(input: string, detail: string | undefined): EngineError {
  return engineError(
    "invalid_text_representation",
    `malformed array literal: "${input}"`,
  ).withDetail(detail);
}

// ArrayToken is one token of the array contents (PostgreSQL's ReadArrayToken): a level start or
// end, a delimiter, or an element (text, or null for the unquoted NULL).
type ArrayToken =
  | { kind: "levelStart" }
  | { kind: "levelEnd" }
  | { kind: "delim" }
  | { kind: "elem"; text: string | null };

// parseArrayLiteral is PostgreSQL 18's array_in, step for step (spec/design/array.md §7,
// error-fields.md §9.9.2) — the inverse of arrayOut. It reads an optional dimension prefix
// `[l1:u1][l2:u2]…=` (or `[u]`), then the (possibly nested) brace contents as tokens, converting each
// element with convert AS IT IS READ (null = the unquoted NULL), so an element's own error precedes
// a later structural one. A malformed literal throws 22P02 with PostgreSQL's Detail; a declared bound
// with u<l is 2202E and the dimension-limit failures 54000. Empty braces at any depth with no element
// are the empty array (ndim 0).
export function parseArrayLiteral<V>(
  input: string,
  convert: (tok: string | null) => V,
): ParsedArray<V> {
  const s = input;
  let p = 0;

  // 1. Dimensions (ReadArrayDimensions).
  const dims: number[] = [];
  const lbounds: number[] = [];
  for (;;) {
    while (p < s.length && isArrWs(s[p]!)) p++;
    if (s[p] !== "[") break;
    p++;
    if (dims.length >= ARRAY_MAXDIM) throw malformedArray(input, undefined);
    const lowerRead = readDimensionInt(s, p);
    if (lowerRead === null) {
      throw malformedArray(input, '"[" must introduce explicitly-specified array dimensions.');
    }
    p = lowerRead.next;
    let lb: number;
    let ub: number;
    if (s[p] === ":") {
      lb = lowerRead.value;
      p++;
      const upperRead = readDimensionInt(s, p);
      if (upperRead === null) throw malformedArray(input, "Missing array dimension value.");
      p = upperRead.next;
      ub = upperRead.value;
    } else {
      lb = 1;
      ub = lowerRead.value;
    }
    if (s[p] !== "]") throw malformedArray(input, 'Missing "]" after array dimensions.');
    p++;
    // PG's order: an inverted bound, an upper bound of exactly i32::MAX (disallowed so `lb + len`
    // stays computable — checkArrayBounds), then a dimension length that overflows an i32.
    if (ub < lb) {
      throw engineError("array_subscript_error", "upper bound cannot be less than lower bound");
    }
    if (ub === 2147483647) {
      throw engineError("program_limit_exceeded", "array upper bound is too large: 2147483647");
    }
    if (ub - lb + 1 > 2147483647) {
      throw engineError(
        "program_limit_exceeded",
        `array size exceeds the maximum allowed (${ARRAY_MAX_SIZE})`,
      );
    }
    lbounds.push(lb);
    dims.push(ub - lb + 1);
  }

  // 2. The opening brace.
  const dimensionsSpecified = dims.length > 0;
  if (!dimensionsSpecified) {
    if (s[p] !== "{") {
      throw malformedArray(input, 'Array value must start with "{" or dimension information.');
    }
  } else {
    if (s[p] !== "=") throw malformedArray(input, 'Missing "=" after array dimensions.');
    p++;
    while (p < s.length && isArrWs(s[p]!)) p++;
    if (s[p] !== "{") throw malformedArray(input, 'Array contents must start with "{".');
  }

  // 3. The contents (ReadArrayStr). dimLen[d] is level d's length, -1 while unknown.
  let ndim = dims.length;
  const dimLen: number[] = [];
  for (let d = 0; d < ARRAY_MAXDIM; d++) dimLen.push(d < dims.length ? dims[d]! : -1);
  const nelems: number[] = new Array(ARRAY_MAXDIM).fill(0);
  const elements: V[] = [];
  let nestLevel = 0;
  let frozen = dimensionsSpecified;
  let expectDelim = false;
  const dimensionError = (): EngineError =>
    malformedArray(
      input,
      dimensionsSpecified
        ? "Specified array dimensions do not match array contents."
        : "Multidimensional arrays must have sub-arrays with matching dimensions.",
    );
  do {
    const read = readArrayToken(s, p, input);
    p = read.next;
    const tok = read.tok;
    switch (tok.kind) {
      case "levelStart":
        if (expectDelim) throw malformedArray(input, 'Unexpected "{" character.');
        if (nestLevel >= ARRAY_MAXDIM) throw malformedArray(input, undefined);
        nelems[nestLevel] = 0;
        nestLevel++;
        if (nestLevel > ndim) {
          if (frozen) throw dimensionError();
          ndim = nestLevel;
        }
        break;
      case "levelEnd":
        if (nelems[nestLevel - 1]! > 0 && !expectDelim) {
          throw malformedArray(input, 'Unexpected "}" character.');
        }
        nestLevel--;
        if (nestLevel > 0) nelems[nestLevel - 1]!++;
        if (dimLen[nestLevel]! < 0) dimLen[nestLevel] = nelems[nestLevel]!;
        else if (nelems[nestLevel] !== dimLen[nestLevel]) throw dimensionError();
        expectDelim = true;
        break;
      case "delim":
        if (!expectDelim) throw malformedArray(input, 'Unexpected "," character.');
        expectDelim = false;
        break;
      case "elem":
        if (expectDelim) throw malformedArray(input, "Unexpected array element.");
        elements.push(convert(tok.text));
        frozen = true;
        if (nestLevel !== ndim) throw dimensionError();
        nelems[nestLevel - 1]!++;
        expectDelim = true;
        break;
    }
  } while (nestLevel > 0);

  // 4. Trailing text.
  while (p < s.length) {
    if (!isArrWs(s[p]!)) throw malformedArray(input, "Junk after closing right brace.");
    p++;
  }

  // 5. No elements: the empty array, however many empty braces nested.
  if (elements.length === 0) return { dims: [], lbounds: [], elements: [] };
  const outDims = dimLen.slice(0, ndim);
  const outLbounds: number[] = [];
  for (let d = 0; d < ndim; d++) outLbounds.push(d < lbounds.length ? lbounds[d]! : 1);
  return { dims: outDims, lbounds: outLbounds, elements };
}

// readDimensionInt is PostgreSQL's ReadDimensionInt: an optional `+`/`-` then decimal digits at
// offset p. null when there is no integer (the next character is not a digit or sign, or no digit
// follows the sign); a value outside the i32 domain is 54000.
function readDimensionInt(s: string, p: number): { value: number; next: number } | null {
  let i = p;
  let negative = false;
  if (s[i] === "+" || s[i] === "-") {
    negative = s[i] === "-";
    i++;
  }
  const digitsStart = i;
  while (i < s.length && s[i]! >= "0" && s[i]! <= "9") i++;
  if (i === digitsStart) return null;
  const n = Number(s.slice(digitsStart, i));
  const value = negative ? -n : n;
  if (!Number.isFinite(value) || value < -2147483648 || value > 2147483647) {
    throw engineError("program_limit_exceeded", "array bound is out of integer range");
  }
  return { value: value === 0 ? 0 : value, next: i };
}

// readArrayToken is PostgreSQL's ReadArrayToken: skip whitespace, then read one token at offset p.
// A quoted element runs to its closing `"` (`\` copies the next character) and must be followed,
// past whitespace, by `,`, `{` or `}`; an unquoted element runs to the next `,` or `}`, drops its
// trailing unescaped whitespace, and is the NULL element when it is `NULL` (any case) with no
// backslash. The end of input anywhere is "Unexpected end of input.".
function readArrayToken(
  s: string,
  start: number,
  input: string,
): { tok: ArrayToken; next: number } {
  let p = start;
  for (;;) {
    if (p >= s.length) throw malformedArray(input, "Unexpected end of input.");
    const c = s[p]!;
    if (c === "{") return { tok: { kind: "levelStart" }, next: p + 1 };
    if (c === "}") return { tok: { kind: "levelEnd" }, next: p + 1 };
    if (c === ",") return { tok: { kind: "delim" }, next: p + 1 };
    if (c === '"') {
      p++;
      return readQuotedElement(s, p, input);
    }
    if (isArrWs(c)) {
      p++;
      continue;
    }
    break;
  }

  // An unquoted element. keep is how much of buf is known not to be trailing whitespace.
  let buf = "";
  let keep = 0;
  let hasEscapes = false;
  for (;;) {
    if (p >= s.length) throw malformedArray(input, "Unexpected end of input.");
    const c = s[p]!;
    if (c === "{") throw malformedArray(input, 'Unexpected "{" character.');
    if (c === '"') throw malformedArray(input, "Incorrectly quoted array element.");
    if (c === "\\") {
      p++;
      if (p >= s.length) throw malformedArray(input, "Unexpected end of input.");
      buf += s[p]!;
      p++;
      keep = buf.length;
      hasEscapes = true;
      continue;
    }
    if (c === "," || c === "}") {
      const text = buf.slice(0, keep);
      if (!hasEscapes && text.toUpperCase() === "NULL") {
        return { tok: { kind: "elem", text: null }, next: p };
      }
      return { tok: { kind: "elem", text }, next: p };
    }
    buf += c;
    if (!isArrWs(c)) keep = buf.length;
    p++;
  }
}

// readQuotedElement reads a quoted array element's body starting just past its opening quote.
function readQuotedElement(
  s: string,
  start: number,
  input: string,
): { tok: ArrayToken; next: number } {
  let p = start;
  let buf = "";
  for (;;) {
    if (p >= s.length) throw malformedArray(input, "Unexpected end of input.");
    const c = s[p]!;
    if (c === "\\") {
      p++;
      if (p >= s.length) throw malformedArray(input, "Unexpected end of input.");
      buf += s[p]!;
      p++;
      continue;
    }
    if (c === '"') {
      p++;
      while (p < s.length) {
        const d = s[p]!;
        if (d === "," || d === "}" || d === "{")
          return { tok: { kind: "elem", text: buf }, next: p };
        if (!isArrWs(d)) throw malformedArray(input, "Incorrectly quoted array element.");
        p++;
      }
      throw malformedArray(input, "Unexpected end of input.");
    }
    buf += c;
    p++;
  }
}

function isArrWs(c: string): boolean {
  return c === " " || c === "\t" || c === "\n" || c === "\v" || c === "\f" || c === "\r";
}

// parseRecordTokens is the PostgreSQL record_in tokenizer (spec/design/composite.md §8) — the exact
// inverse of recordOut. It splits the text of a composite literal `(f1,f2,…)` into its raw field
// tokens WITHOUT type coercion: the caller (the executor) coerces each token to its field type. A
// field is either quoted (`"…"` with `""`→`"` and `\x`→`x` un-escaping) or unquoted (read literally
// up to the next top-level `,`/`)`, with `\x`→`x`); an UNQUOTED EMPTY field is SQL-NULL (null), a
// quoted empty field is the empty string (""). Surrounding ASCII whitespace around the whole literal
// is ignored; whitespace INSIDE an unquoted token is preserved (PG leaves trimming to each field's
// input function). Returns null on a malformed literal — the executor maps that to 22P02 (kept
// error-free so this module need not depend on the error type). A per-field null means SQL-NULL.
export function parseRecordTokens(input: string): (string | null)[] | null {
  const s = input.replace(/^[\t\n\v\f\r ]+/, "").replace(/[\t\n\v\f\r ]+$/, "");
  let pos = 0;
  const isWs = (c: string): boolean =>
    c === " " || c === "\t" || c === "\n" || c === "\v" || c === "\f" || c === "\r";
  if (s[pos] !== "(") return null;
  pos++;
  const fields: (string | null)[] = [];
  for (;;) {
    let buf = "";
    let quoted = false;
    let present = false;
    if (s[pos] === '"') {
      quoted = true;
      present = true;
      pos++; // opening quote
      for (;;) {
        if (pos >= s.length) return null; // unterminated quoted field
        const c = s[pos]!;
        if (c === '"') {
          pos++;
          if (s[pos] === '"') {
            pos++;
            buf += '"'; // doubled quote → one quote
          } else {
            break; // closing quote
          }
        } else if (c === "\\") {
          pos++;
          if (pos >= s.length) return null;
          buf += s[pos]!;
          pos++;
        } else {
          buf += c;
          pos++;
        }
      }
      // A quoted field may be followed by ASCII whitespace before the delimiter (PG).
      while (pos < s.length && isWs(s[pos]!)) pos++;
    } else {
      // Unquoted: read literally until a top-level `,`/`)`, processing `\x`→`x`.
      for (;;) {
        if (pos >= s.length) return null; // missing ')'
        const c = s[pos]!;
        if (c === "," || c === ")") break;
        if (c === "\\") {
          pos++;
          if (pos >= s.length) return null;
          buf += s[pos]!;
          present = true;
          pos++;
        } else {
          buf += c;
          present = true;
          pos++;
        }
      }
    }
    // An unquoted empty field is SQL-NULL; a quoted (even empty) field is the string.
    fields.push(present || quoted ? buf : null);
    const d = s[pos];
    if (d === ",") {
      pos++;
      continue;
    }
    if (d === ")") {
      pos++;
      break;
    }
    return null;
  }
  // Nothing but trailing nothing may follow the closing ')'.
  if (pos !== s.length) return null;
  return fields;
}

// --- the PostgreSQL float8out / float4out text (spec/design/float.md §9) -------------------
//
// The text of a float wherever it is rendered: a result cell, CAST(float AS text), an array or
// composite's text, a JSON document, EXPLAIN. Its digits are those of PostgreSQL's Ryu (src/common/d2s.c / f2s.c, built with STRICTLY_SHORTEST 0):
// the fewest significant digits of a decimal STRICTLY inside the float's rounding interval, the
// one nearest the exact value, a tie to the even last digit. Its layout is Ryu's to_chars:
// fixed-point when the decimal exponent is in [-4, 15) for an f64 or [-4, 6) for an f32, otherwise
// d[.ddd]e±XX with at least two exponent digits.

// floatShortest is PostgreSQL's shortest decimal of a finite, nonzero float at its width: its sign,
// its significant digits (no leading or trailing zeros), and the decimal exponent of the first
// digit. An f64 takes the native shortest round trip (toExponential with no argument) when
// floatNativeShortestAgrees proves it equal; otherwise (and for every f32) the digits are computed
// exactly. The f64 search starts from the native length (a native formatter accepts every decimal
// Ryu does, so its shortest is never longer); the f32 one from 1, since TS has no native binary32
// formatter to bound it.
export function floatShortest(
  n: number,
  is32: boolean,
): { neg: boolean; digits: string; exp: number } {
  const dv = new DataView(new ArrayBuffer(8));
  let neg: boolean;
  let m: bigint;
  let e: number;
  let lowerTight: boolean;
  if (is32) {
    dv.setFloat32(0, n);
    const bits = dv.getUint32(0);
    const be = (bits >>> 23) & 0xff;
    const frac = BigInt(bits & 0x7fffff);
    neg = bits >>> 31 !== 0;
    [m, e] = be === 0 ? [frac, -149] : [frac | (1n << 23n), be - 150];
    lowerTight = frac === 0n && be > 1;
  } else {
    dv.setFloat64(0, n);
    const bits = dv.getBigUint64(0);
    const be = Number((bits >> 52n) & 0x7ffn);
    const frac = bits & ((1n << 52n) - 1n);
    neg = bits >> 63n !== 0n;
    [m, e] = be === 0 ? [frac, -1074] : [frac | (1n << 52n), be - 1075];
    lowerTight = frac === 0n && be > 1;
    const s = Math.abs(n).toExponential(); // "d.ddde±X"
    const i = s.indexOf("e");
    const digits = s.slice(0, i).replace(".", "");
    if (floatNativeShortestAgrees(m, e, lowerTight)) {
      return { neg, digits, exp: Number(s.slice(i + 1)) };
    }
    return { neg, ...floatShortestExact(m, e, lowerTight, digits.length) };
  }
  return { neg, ...floatShortestExact(m, e, lowerTight, 1) };
}

// floatNativeShortestAgrees reports that the binary64 m·2^e (m > 0) cannot be a case where a native
// shortest round trip (≤ 17 digits, the nearest of its length) differs from PostgreSQL's: neither
// an exact tie between two shortest candidates nor a candidate ON a bound of the rounding interval,
// which a native formatter may accept and Ryu does not. lowerTight says the interval's lower half
// is a quarter ulp (m is a power of two above the lowest binade).
//
// An integer below 2^53 has an interval at most one unit wide, whose bounds have more digits than
// the integer, so the integer is the only candidate of its length or shorter. Otherwise both
// failures need a value with few significant digits. A tie needs the exact value to have at most 18,
// so (with the odd part o and exponent k of the value o·2^k) k is in [-25, -1]: a negative k gives
// o·5^-k significant digits, at least 5^25's 18 for k ≤ -25, and an integer cannot tie (its
// shortest candidates lie a whole unit of their last digit apart, wider than the interval). A bound
// (2m±1)·2^(e-1), or (4m-1)·2^(e-2), is a candidate only if it has at most 17 significant digits:
// a negative exponent k needs k ≥ -24 by the same count; an integer bound needs to be under 10^17
// or to end in a zero, which needs a factor 5 in its odd part.
function floatNativeShortestAgrees(m: bigint, e: number, lowerTight: boolean): boolean {
  let o = m;
  let k = e;
  while ((o & 1n) === 0n) {
    o >>= 1n;
    k++;
  }
  if (k >= 0 && k < 53 && o < 1n << BigInt(53 - k)) return true;
  if (k >= -25 && k <= -1) return false;
  const boundMayBeShort = (o: bigint, k: number): boolean =>
    k < 0 ? k >= -25 : (k < 57 && o < 1n << BigInt(57 - k)) || o % 5n === 0n;
  if (boundMayBeShort(2n * m + 1n, e - 1)) return false;
  return lowerTight ? !boundMayBeShort(4n * m - 1n, e - 2) : !boundMayBeShort(2n * m - 1n, e - 1);
}

// renderFloatPg is PostgreSQL's float8out (or, for an f32, float4out) text of n, at the oracle's
// extra_float_digits = 1 (the shortest round trip).
export function renderFloatPg(n: number, is32: boolean): string {
  if (Number.isNaN(n)) return "NaN";
  if (n === Infinity) return "Infinity";
  if (n === -Infinity) return "-Infinity";
  if (n === 0) return Object.is(n, -0) ? "-0" : "0";
  const { neg, digits, exp } = floatShortest(n, is32);
  const fixedLimit = is32 ? 6 : 15;
  let body: string;
  if (exp < -4 || exp >= fixedLimit) {
    const mantissa = digits.length > 1 ? `${digits[0]}.${digits.slice(1)}` : digits;
    const abs = Math.abs(exp);
    body = `${mantissa}e${exp < 0 ? "-" : "+"}${abs < 10 ? "0" : ""}${abs}`;
  } else if (exp < 0) {
    body = `0.${"0".repeat(-exp - 1)}${digits}`;
  } else if (exp >= digits.length - 1) {
    body = digits + "0".repeat(exp - digits.length + 1);
  } else {
    body = `${digits.slice(0, exp + 1)}.${digits.slice(exp + 1)}`;
  }
  return neg ? `-${body}` : body;
}

// eq3 is three-valued equality. NULL compared with anything (including NULL) is
// UNKNOWN — equality is not reflexive across NULL (CLAUDE.md §4). Integers compare by
// value (all integer types promote losslessly into the common bigint); text by the C
// collation (UTF-8 byte order — string equality is exact for ===); booleans by value
// (false < true). A mixed cross-family pair never reaches here (the resolver rejects it,
// 42804); any other variant pair is a NULL.
export function eq3(a: Value, b: Value): ThreeValued {
  // Poisoned (large-values.md §14): an unfetched value must never be compared — falling
  // through to UNKNOWN would silently read it as NULL.
  if (a.kind === "unfetched" || b.kind === "unfetched") {
    throw new Error("BUG: unfetched large value escaped the storage layer");
  }
  if (a.kind === "null" || b.kind === "null") return "unknown";
  const c = numericCmp(a, b);
  if (c !== undefined) return bool3(c === 0);
  // Floats compare by the TOTAL order (NaN == NaN TRUE, -0 == +0). A mixed-width float pair never
  // reaches here — the resolver promotes both to f64 first. float is a strict island, so a
  // float never compares with int/decimal (resolver rejects 42804).
  if (a.kind === "f32" && b.kind === "f32") return bool3(floatTotalCmp(a.value, b.value) === 0);
  if (a.kind === "f64" && b.kind === "f64") return bool3(floatTotalCmp(a.value, b.value) === 0);
  if (a.kind === "text" && b.kind === "text") return bool3(a.text === b.text);
  // A bpchar compares stripped, and meets text as text: only the bpchar side is stripped (bpchar.md
  // §4/§5).
  if ((a.kind === "bpchar" || a.kind === "text") && (b.kind === "bpchar" || b.kind === "text"))
    return bool3(stringView(a) === stringView(b));
  if (a.kind === "bytea" && b.kind === "bytea") return bool3(compareBytea(a.bytes, b.bytes) === 0);
  // Host values compare by canonical body (host-types.md §1).
  if (a.kind === "host" && b.kind === "host") return bool3(hostCmp(a, b) === 0);
  if (a.kind === "uuid" && b.kind === "uuid") return bool3(compareBytea(a.bytes, b.bytes) === 0);
  if (a.kind === "bool" && b.kind === "bool") return bool3(a.value === b.value);
  // Timestamps compare by the i64 instant (infinity is just an extreme value).
  if (a.kind === "timestamp" && b.kind === "timestamp") return bool3(a.micros === b.micros);
  if (a.kind === "timestamptz" && b.kind === "timestamptz") return bool3(a.micros === b.micros);
  if (a.kind === "date" && b.kind === "date") return bool3(a.days === b.days);
  if (a.kind === "time" && b.kind === "time") return bool3(a.micros === b.micros);
  // Intervals compare by the canonical 128-bit span (spec/design/interval.md §2).
  if (a.kind === "interval" && b.kind === "interval") return bool3(intervalCmp(a.iv, b.iv) === 0);
  // Composite `=` is element-wise 3VL (PG row comparison, spec/design/composite.md §5): FALSE if any
  // field is FALSE; else UNKNOWN if any field is UNKNOWN; else TRUE. So a FALSE field dominates a
  // NULL field. Arity matches (the resolver only compares two composites of the same type). The
  // recursion bottoms out in the field comparators.
  if (a.kind === "composite" && b.kind === "composite") {
    let anyUnknown = false;
    for (let i = 0; i < a.fields.length; i++) {
      const r = eq3(a.fields[i]!, b.fields[i]!);
      if (r === "false") return "false";
      if (r === "unknown") anyUnknown = true;
    }
    return anyUnknown ? "unknown" : "true";
  }
  // Array `=` uses PG btree semantics (spec/design/array.md §5), NOT the composite 3VL rule: same
  // length and every element pair equal-or-both-NULL → TRUE, else FALSE. NULL elements are
  // comparable and mutually equal, so the result is ALWAYS definite (never UNKNOWN).
  if (a.kind === "array" && b.kind === "array") return bool3(arrayEqual(a, b));
  // Range `=` is structural over the canonical form (PG range btree, NOT 3VL): two canonical ranges
  // are equal iff rangeTotalCmp is 0, always definite (spec/design/ranges.md §6). NULLs propagate
  // only at the whole-value level (handled above), never per-bound.
  if (a.kind === "range" && b.kind === "range") return bool3(rangeTotalCmp(a, b) === 0);
  // jsonb `=` is structural over the canonical tree — always definite (PG btree, not 3VL; no SQL
  // NULLs inside a document, §5). Consistent with jsonNodeCmp == 0. (json never reaches here — the
  // resolver maps any json comparison to 42883; jsonb comparison resolves in J2.)
  if (a.kind === "jsonb" && b.kind === "jsonb") return bool3(jsonNodeCmp(a.node, b.node) === 0);
  // Enums compare by sort key (spec/design/enum.md §3).
  if (a.kind === "enum" && b.kind === "enum")
    return bool3(compareSortKeys(a.e.sortKey, b.e.sortKey) === 0);
  return "unknown";
}

// ArrayShape is the structural view of an array value (its shape + flattened elements).
export type ArrayShape = { dims: number[]; lbounds: number[]; elements: Value[] };

function numArrEqual(a: number[], b: number[]): boolean {
  return a.length === b.length && a.every((x, i) => x === b[i]);
}

// arrayEqual is PG array_eq (spec/design/array.md §5): same dimensionality AND lower bounds AND
// every element pair equal, where two NULL elements are mutually equal (NOT 3VL). So [2:4]={1,2,3}
// and {1,2,3} are not equal. Always definite.
function arrayEqual(a: ArrayShape, b: ArrayShape): boolean {
  if (!numArrEqual(a.dims, b.dims) || !numArrEqual(a.lbounds, b.lbounds)) return false;
  for (let i = 0; i < a.elements.length; i++) {
    // btree NULL semantics: an element pair is equal iff its total order is 0 — NULL elements are
    // comparable and mutually equal, and a composite element recurses through the composite total
    // order (NULLs-last per field), NOT the 3VL eq3 (which is UNKNOWN for a NULL field). This is the
    // array-of-composite fix (spec/design/array.md §5).
    if (elemTotalCmp(a.elements[i]!, b.elements[i]!) !== 0) return false;
  }
  return true;
}

// arrayTotalCmp is the PG array_cmp total order over two arrays (spec/design/array.md §5): walk the
// flattened element pairs (the first non-equal pair decides), then fewer total elements first, then
// smaller ndim, then per dimension smaller length and smaller lower bound. NULL elements are
// comparable — NULL sorts AFTER every non-NULL and two NULLs are equal (NULLs-last). Always definite.
function arrayTotalCmp(a: ArrayShape, b: ArrayShape): number {
  const n = Math.min(a.elements.length, b.elements.length);
  for (let i = 0; i < n; i++) {
    const c = elemTotalCmp(a.elements[i]!, b.elements[i]!);
    if (c !== 0) return c;
  }
  return arrayShapeCmp(a, b);
}

// arrayShapeCmp is arrayTotalCmp's tail once every shared element pair compared equal: fewer total
// elements first, then smaller ndim, then per dimension smaller length and smaller lower bound.
export function arrayShapeCmp(a: ArrayShape, b: ArrayShape): number {
  if (a.elements.length !== b.elements.length)
    return a.elements.length < b.elements.length ? -1 : 1;
  if (a.dims.length !== b.dims.length) return a.dims.length < b.dims.length ? -1 : 1;
  for (let d = 0; d < a.dims.length; d++) {
    if (a.dims[d] !== b.dims[d]) return a.dims[d]! < b.dims[d]! ? -1 : 1;
    if (a.lbounds[d] !== b.lbounds[d]) return a.lbounds[d]! < b.lbounds[d]! ? -1 : 1;
  }
  return 0;
}

// elemTotalCmp is a total order over two array elements with NULL the largest value (NULLs-last)
// and two NULLs equal. A composite element recurses through the composite total order (NULLs-last
// per field) and a nested array through arrayTotalCmp — NOT the composite 3VL eq3/lt3, which can be
// UNKNOWN for a NULL field and would break array comparison's "always a definite boolean" guarantee
// (spec/design/array.md §5 — the array-of-composite subtlety; this must agree with valueCmp, the
// ORDER BY path). A present scalar element uses its definite eq3/lt3.
function elemTotalCmp(x: Value, y: Value): number {
  const xn = x.kind === "null";
  const yn = y.kind === "null";
  if (xn && yn) return 0;
  if (xn) return 1; // NULL sorts last
  if (yn) return -1;
  if (x.kind === "composite" && y.kind === "composite")
    return compositeTotalCmp(x.fields, y.fields);
  if (x.kind === "array" && y.kind === "array") return arrayTotalCmp(x, y);
  if (eq3(x, y) === "true") return 0;
  return lt3(x, y) === "true" ? -1 : 1;
}

// compositeTotalCmp is the total order over two composite values of the same type: lexicographic
// over fields, each compared by elemTotalCmp (so a NULL field sorts last and two NULL fields are
// equal — the composite sort key, NOT the 3VL row comparison), with a field-count tiebreak for
// totality. Kept identical to the composite ORDER BY key (valueCmp's composite arm) so the array
// `<` operator and ORDER BY never disagree (spec/design/array.md §5).
function compositeTotalCmp(a: Value[], b: Value[]): number {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) {
    const c = elemTotalCmp(a[i]!, b[i]!);
    if (c !== 0) return c;
  }
  return a.length === b.length ? 0 : a.length < b.length ? -1 : 1;
}

// compositeOrder3 is three-valued lexicographic row ordering (PG row comparison,
// spec/design/composite.md §5), shared by lt3 (gt = false) and gt3 (gt = true): walk fields; the
// first whose `=` is FALSE decides via that field's `<`/`>`; the first whose `=` is UNKNOWN (a NULL
// operand) makes the whole comparison UNKNOWN; all-equal rows are neither `<` nor `>` (FALSE). Arity
// matches (same composite type — the resolver's gate).
function compositeOrder3(a: Value[], b: Value[], gt: boolean): ThreeValued {
  for (let i = 0; i < a.length; i++) {
    const r = eq3(a[i]!, b[i]!);
    if (r === "true") continue;
    if (r === "false") return gt ? gt3(a[i]!, b[i]!) : lt3(a[i]!, b[i]!);
    return "unknown"; // r === "unknown"
  }
  return "false";
}

// lt3 is the three-valued ordering predicate a < b (numerics by value with int↔decimal
// promotion; text by C collation = UTF-8 byte order; boolean by value, false < true).
export function lt3(a: Value, b: Value): ThreeValued {
  // Poisoned (large-values.md §14): an unfetched value must never be compared — falling
  // through to UNKNOWN would silently read it as NULL.
  if (a.kind === "unfetched" || b.kind === "unfetched") {
    throw new Error("BUG: unfetched large value escaped the storage layer");
  }
  if (a.kind === "null" || b.kind === "null") return "unknown";
  const c = numericCmp(a, b);
  if (c !== undefined) return bool3(c < 0);
  if (a.kind === "f32" && b.kind === "f32") return bool3(floatTotalCmp(a.value, b.value) < 0);
  if (a.kind === "f64" && b.kind === "f64") return bool3(floatTotalCmp(a.value, b.value) < 0);
  if (a.kind === "text" && b.kind === "text") return bool3(compareTextC(a.text, b.text) < 0);
  if ((a.kind === "bpchar" || a.kind === "text") && (b.kind === "bpchar" || b.kind === "text"))
    return bool3(compareTextC(stringView(a)!, stringView(b)!) < 0);
  if (a.kind === "bytea" && b.kind === "bytea") return bool3(compareBytea(a.bytes, b.bytes) < 0);
  if (a.kind === "host" && b.kind === "host") return bool3(hostCmp(a, b) < 0);
  if (a.kind === "uuid" && b.kind === "uuid") return bool3(compareBytea(a.bytes, b.bytes) < 0);
  if (a.kind === "bool" && b.kind === "bool") return bool3(!a.value && b.value);
  if (a.kind === "timestamp" && b.kind === "timestamp") return bool3(a.micros < b.micros);
  if (a.kind === "timestamptz" && b.kind === "timestamptz") return bool3(a.micros < b.micros);
  if (a.kind === "date" && b.kind === "date") return bool3(a.days < b.days);
  if (a.kind === "time" && b.kind === "time") return bool3(a.micros < b.micros);
  if (a.kind === "interval" && b.kind === "interval") return bool3(intervalCmp(a.iv, b.iv) < 0);
  // Composite `<` is lexicographic with PG row-comparison NULL propagation (spec/design/composite.md
  // §5): the first field that is not equal decides via its own `<`; a field whose `=` is UNKNOWN (a
  // NULL operand) makes the whole comparison UNKNOWN; all-equal rows are not `<`.
  if (a.kind === "composite" && b.kind === "composite")
    return compositeOrder3(a.fields, b.fields, false);
  // Array `<` uses the PG array_cmp total order (spec/design/array.md §5): element-wise, NULL after
  // every non-NULL, shorter prefix first. Always definite.
  if (a.kind === "array" && b.kind === "array") return bool3(arrayTotalCmp(a, b) < 0);
  // Range `<` uses the PG range_cmp total order (spec/design/ranges.md §6): `empty` below every
  // non-empty range, then by lower bound, then by upper bound. Always definite.
  if (a.kind === "range" && b.kind === "range") return bool3(rangeTotalCmp(a, b) < 0);
  // jsonb `<` uses PG's total btree order (spec/design/json.md §5): type rank, then per-kind ordering
  // (containers by count first). Always definite, never UNKNOWN.
  if (a.kind === "jsonb" && b.kind === "jsonb") return bool3(jsonNodeCmp(a.node, b.node) < 0);
  if (a.kind === "enum" && b.kind === "enum")
    return bool3(compareSortKeys(a.e.sortKey, b.e.sortKey) < 0);
  return "unknown";
}

// gt3 is the three-valued ordering predicate a > b (numerics by value with int↔decimal
// promotion; text by C collation = UTF-8 byte order; boolean by value, false < true).
export function gt3(a: Value, b: Value): ThreeValued {
  // Poisoned (large-values.md §14): an unfetched value must never be compared — falling
  // through to UNKNOWN would silently read it as NULL.
  if (a.kind === "unfetched" || b.kind === "unfetched") {
    throw new Error("BUG: unfetched large value escaped the storage layer");
  }
  if (a.kind === "null" || b.kind === "null") return "unknown";
  const c = numericCmp(a, b);
  if (c !== undefined) return bool3(c > 0);
  if (a.kind === "f32" && b.kind === "f32") return bool3(floatTotalCmp(a.value, b.value) > 0);
  if (a.kind === "f64" && b.kind === "f64") return bool3(floatTotalCmp(a.value, b.value) > 0);
  if (a.kind === "text" && b.kind === "text") return bool3(compareTextC(a.text, b.text) > 0);
  if ((a.kind === "bpchar" || a.kind === "text") && (b.kind === "bpchar" || b.kind === "text"))
    return bool3(compareTextC(stringView(a)!, stringView(b)!) > 0);
  if (a.kind === "bytea" && b.kind === "bytea") return bool3(compareBytea(a.bytes, b.bytes) > 0);
  if (a.kind === "host" && b.kind === "host") return bool3(hostCmp(a, b) > 0);
  if (a.kind === "uuid" && b.kind === "uuid") return bool3(compareBytea(a.bytes, b.bytes) > 0);
  if (a.kind === "bool" && b.kind === "bool") return bool3(a.value && !b.value);
  if (a.kind === "timestamp" && b.kind === "timestamp") return bool3(a.micros > b.micros);
  if (a.kind === "timestamptz" && b.kind === "timestamptz") return bool3(a.micros > b.micros);
  if (a.kind === "date" && b.kind === "date") return bool3(a.days > b.days);
  if (a.kind === "time" && b.kind === "time") return bool3(a.micros > b.micros);
  if (a.kind === "interval" && b.kind === "interval") return bool3(intervalCmp(a.iv, b.iv) > 0);
  // Composite `>` — the lexicographic mirror of `<` (spec/design/composite.md §5).
  if (a.kind === "composite" && b.kind === "composite")
    return compositeOrder3(a.fields, b.fields, true);
  // Array `>` — the total-order mirror of `<` (spec/design/array.md §5).
  if (a.kind === "array" && b.kind === "array") return bool3(arrayTotalCmp(a, b) > 0);
  // Range `>` — the total-order mirror of `<` (spec/design/ranges.md §6).
  if (a.kind === "range" && b.kind === "range") return bool3(rangeTotalCmp(a, b) > 0);
  // jsonb `>` — the total-order mirror of `<` (spec/design/json.md §5).
  if (a.kind === "jsonb" && b.kind === "jsonb") return bool3(jsonNodeCmp(a.node, b.node) > 0);
  if (a.kind === "enum" && b.kind === "enum")
    return bool3(compareSortKeys(a.e.sortKey, b.e.sortKey) > 0);
  return "unknown";
}

// valueEqual is value-level (NULL-safe) structural equality — the basis for DISTINCT/GROUP BY
// dedup and notDistinctFrom (spec/design/composite.md §5). NULL == NULL is TRUE here (unlike the
// 3VL eq3); a composite recurses element-wise; every other variant reduces to eq3 (definite when
// neither side is NULL). NOT used for the WHERE/3VL paths.
export function valueEqual(a: Value, b: Value): boolean {
  if (a.kind === "null" || b.kind === "null") return a.kind === "null" && b.kind === "null";
  if (a.kind === "composite" && b.kind === "composite") {
    if (a.fields.length !== b.fields.length) return false;
    for (let i = 0; i < a.fields.length; i++) {
      if (!valueEqual(a.fields[i]!, b.fields[i]!)) return false;
    }
    return true;
  }
  // Two arrays are "not distinct" iff structurally equal (btree equality; NULL elements mutually
  // equal — spec/design/array.md §5).
  if (a.kind === "array" && b.kind === "array") return arrayEqual(a, b);
  // Two ranges are "not distinct" iff structurally equal over the canonical form (the same equality
  // as `==`/`eq3` — rangeTotalCmp 0; spec/design/ranges.md §6).
  if (a.kind === "range" && b.kind === "range") return rangeTotalCmp(a, b) === 0;
  return eq3(a, b) === "true";
}

// notDistinctFrom is NULL-safe equality — the `IS NOT DISTINCT FROM` primitive
// (CLAUDE.md §4, spec/design/functions.md §3). NULL is a comparable value, not a poison:
// two NULLs are "not distinct" (the same), a NULL and a present value are distinct, and
// two present integers compare by value. The answer is always definite — there is no
// UNKNOWN here, which is the whole point of the operator. `IS DISTINCT FROM` is the
// negation of this. (The resolver guarantees integer/NULL operands, so non-null values
// reduce to eq3, which is definite when neither side is NULL.)
export function notDistinctFrom(a: Value, b: Value): boolean {
  if (a.kind === "null" || b.kind === "null") return a.kind === "null" && b.kind === "null";
  // Two composites are "not distinct" iff structurally equal — NULL-safe, so a NULL field equals a
  // NULL field (the value-level equality, not the 3VL eq3).
  if (a.kind === "composite" && b.kind === "composite") return valueEqual(a, b);
  return eq3(a, b) === "true";
}

// isNullTest is PostgreSQL's `IS [NOT] NULL` test (spec/design/composite.md §5) — for a composite
// these are **not** negations of each other, they are the all-fields rule, and it is **one level
// deep, NOT recursive** (the empirically-probed PG 18 behavior — the differential oracle). A field
// counts as "null" only if it is itself SQL-NULL; a *composite-valued* field is a non-null value, so
// it counts as PRESENT and is not descended into. negated = false (IS NULL): TRUE iff this value is
// SQL-NULL OR every immediate field is SQL-NULL. negated = true (IS NOT NULL): TRUE iff this value is
// non-NULL AND every immediate field is non-SQL-NULL. So `ROW(1, NULL)` is FALSE for both, and
// `ROW(ROW(NULL,NULL), ROW(NULL,NULL)) IS NULL` is FALSE (the inner rows are non-null values). A
// scalar follows the ordinary rule. Always definite.
export function isNullTest(v: Value, negated: boolean): boolean {
  if (v.kind === "composite") {
    return negated
      ? // IS NOT NULL: every immediate field is a non-(SQL-)NULL value.
        v.fields.every((f) => f.kind !== "null")
      : // IS NULL: every immediate field is SQL-NULL (a composite field is NOT).
        v.fields.every((f) => f.kind === "null");
  }
  // A whole-value NULL: IS NULL → true, IS NOT NULL → false. Any present scalar is the inverse.
  if (v.kind === "null") return !negated;
  return negated;
}

// --- boolean Value <-> ThreeValued bridges, and the Kleene connectives ----------
// A boolean Value carries the three-valued domain directly: TRUE = boolValue(true),
// FALSE = boolValue(false), UNKNOWN = null. The comparison primitives (eq3/lt3/gt3)
// speak ThreeValued; from3 lifts their result into a boolean Value, and to3 projects a
// Value back so the AND/OR/NOT connectives operate on one domain.

// from3 lifts a three-valued result into a boolean Value (UNKNOWN → NULL).
export function from3(t: ThreeValued): Value {
  if (t === "true") return boolValue(true);
  if (t === "false") return boolValue(false);
  return nullValue();
}

// to3 projects a Value into the three-valued domain. A non-boolean Value is UNKNOWN.
export function to3(v: Value): ThreeValued {
  if (v.kind !== "bool") return "unknown";
  return v.value ? "true" : "false";
}

// boolAnd is Kleene AND: FALSE dominates (false AND unknown = false); TRUE only when
// both are TRUE; otherwise UNKNOWN (NULL). This is why AND is not plain propagation.
export function boolAnd(a: Value, b: Value): Value {
  const ta = to3(a);
  const tb = to3(b);
  if (ta === "false" || tb === "false") return boolValue(false);
  if (ta === "true" && tb === "true") return boolValue(true);
  return nullValue();
}

// boolOr is Kleene OR: TRUE dominates (true OR unknown = true).
export function boolOr(a: Value, b: Value): Value {
  const ta = to3(a);
  const tb = to3(b);
  if (ta === "true" || tb === "true") return boolValue(true);
  if (ta === "false" && tb === "false") return boolValue(false);
  return nullValue();
}

// boolNot is Kleene NOT: genuine propagation — NOT NULL = NULL.
export function boolNot(a: Value): Value {
  const t = to3(a);
  if (t === "true") return boolValue(false);
  if (t === "false") return boolValue(true);
  return nullValue();
}
