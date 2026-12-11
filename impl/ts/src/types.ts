// Scalar type system (CLAUDE.md §4). Step-1 scope: signed integers only. Hand-written
// per CLAUDE.md §5, cross-checked against spec/types/scalars.toml in tests so the two
// never drift.
//
// ScalarType is a string-literal union (not a TS enum — the elidable subset forbids
// enums); the member IS the canonical name. All bounds are `bigint` (CLAUDE.md: i64
// exceeds JS's safe-integer range, so every integer flows through bigint — uniform,
// exact at all widths).

import { classKeyWidth, hasEquality, isClass } from "./layout.ts";
import { RANGES } from "./ranges_gen.ts";
import {
  HOST_CLASS_OF_CODE,
  HOST_KIND_CUSTOM_KEY,
  HOST_KIND_NOT_COMPARABLE,
  type HostLayout,
  type HostTypeEntry,
  placeholderEntry,
  UUID_HOST,
  BYTEA_HOST,
  I16_HOST,
  I32_HOST,
  I64_HOST,
  DATE_HOST,
  TIME_HOST,
  TIMESTAMP_HOST,
  TIMESTAMPTZ_HOST,
  BOOL_HOST,
  F32_HOST,
  F64_HOST,
  TEXT_HOST,
  BPCHAR_HOST,
  DECIMAL_HOST,
  INTERVAL_HOST,
  JSON_HOST,
  JSONB_HOST,
  JSONPATH_HOST,
} from "./host_type.ts";

// ScalarType's members are the nine role types (the integer, text, bpchar, boolean, decimal and float
// built-ins the engine reaches by role) and the four class carriers (bytes, varbytes, jsonbcarrier,
// intervalcarrier). Every other built-in — uuid, bytea, json, jsonb, jsonpath, date, time, timestamp,
// timestamptz, interval — has no scalar member: it is its preloaded entry alone, as a host type is
// (builtin-registration.md §3.6 item 5).
export type ScalarType =
  | "i16"
  | "i32"
  | "i64"
  | "f32"
  | "f64"
  | "text"
  | "boolean"
  | "decimal"
  // The blank-padded character type `bpchar` — `char(n)` / `character(n)` (spec/design/bpchar.md).
  // A text-shaped value (the same codec, leaf layout and length typmod slot as text, on-disk type
  // code 23) whose trailing spaces are insignificant to comparison, hashing and keys. The `char(n)`
  // length lives in the column's varcharLen, as varchar(n)'s does.
  | "bpchar"
  // The storage carrier of the bytes(n) layout class (host-types.md §8: n raw bytes, compared by
  // unsigned byte order), the scalar of a column whose use stores in that class — the preloaded
  // uuid's or a host type's (builtin-registration.md §3.6 item 5). It is no type: it names no
  // family or catalog token, no value is of it, and no name resolves to it. Its layout row is the
  // class's own (layout.ts), answering bytes(16)'s widths; a use of another width reads its n from
  // the layout.
  | "bytes"
  // The storage carrier of the varbytes layout class (variable-width raw bytes, compared by unsigned
  // byte order): the preloaded bytea's or a host type's, as "bytes" (builtin-registration.md §3.6
  // item 5). No type, and no name resolves to it.
  | "varbytes"
  // The storage carrier of the jsonb layout class (json.md §2: the canonical tagged-node tree,
  // compared by PG's total jsonb order): the preloaded jsonb's, whose values keep their inline kind
  // ({kind: "jsonb"}; builtin-registration.md §3.6 item 5). As "varbytes", no type, and no name
  // resolves to it; it is not spelled "jsonb", so no type-name test can mistake it for the type.
  | "jsonbcarrier"
  // The storage carrier of the interval layout class (interval.md: three independent fields,
  // months/days/micros, compared by the canonical 128-bit span): the preloaded interval's, whose values
  // keep their inline kind ({kind: "interval"}; builtin-registration.md §3.6 item 5), and the computing
  // type of a node whose result is an interval. As "jsonbcarrier", no type, and no name resolves to it.
  | "intervalcarrier";

export const ALL_SCALAR_TYPES: readonly ScalarType[] = [
  "i16",
  "i32",
  "i64",
  "f32",
  "f64",
  "text",
  "boolean",
  "decimal",
  "bpchar",
];

// CARRIER_BYTES_WIDTH is the width the "bytes" carrier's layout row answers (bytes(16)): a bytes(n)
// use of another width reads its n from the layout, and a key bound seeks a bytes(n) host type by
// the carrier only at this width (hostKeyScalar).
export const CARRIER_BYTES_WIDTH = 16;

// DecimalTypmod is a decimal column's numeric(precision, scale) type modifier. precision >= 1;
// an unconstrained numeric column carries no typmod (spec/design/decimal.md §2). Validated at
// resolve (1 <= precision <= 1000, 0 <= scale <= precision; else 22023).
export type DecimalTypmod = { precision: number; scale: number };

// TemporalTypmod is a timestamp(p) / timestamptz(p) / interval type modifier
// (spec/design/timestamp.md §8, interval.md §6.1). A timestamp always carries a precision and no
// qualifier; an interval carries a field qualifier (`interval DAY TO SECOND`), a precision
// (`interval(3)`), or both (`interval DAY TO SECOND(3)`). An unmodified column carries null instead.
// fields is the qualifier's stable code (spec/types/datetime_units.toml `interval_qualifier`,
// 1..13), or 0 for none — always 0 for a timestamp; precision is 0..6, or null for full
// (microsecond) precision.
export type TemporalTypmod = { fields: number; precision: number | null };

// isText reports whether this is the variable-width text type (vs a fixed-width integer).
// text has collation C (UTF-8 byte / code-point order — spec/design/types.md §11). The
// integer-only helpers below (widthBytes/minOf/maxOf/rank) throw on "text"/"boolean"/"decimal";
// callers route those through their own paths (the value codec, the comparators), never these.
export function isText(t: ScalarType): boolean {
  return t === "text";
}

// isBpchar reports whether this is the blank-padded bpchar type (spec/design/bpchar.md).
export function isBpchar(t: ScalarType): boolean {
  return t === "bpchar";
}

// isTextLike reports whether this type stores a text-shaped value — text or bpchar: the same value
// codec, leaf regions, large-value forms and length typmod slot (spec/fileformat/format.md v60).
// Only the key and the comparison differ (bpchar.md §4).
export function isTextLike(t: ScalarType): boolean {
  return t === "text" || t === "bpchar";
}

// scalarIsKeyable reports whether this scalar has an order-preserving key encoding (encoding.md §2):
// a built-in scalar with an equality (json and jsonpath have none and so no key, layout-classes.md
// §13.3 item 4), except the jsonb class's, whose key is authored but deferred (§2.13) — kept by name
// of the class (layout-classes.md §13.7 7j item 3). Used by the composite key gate (§2.15) and the
// container element gates. A new scalar opts in through its scalars.toml equality rule, the data
// every core reads, so the cores stay in lockstep.
export function scalarIsKeyable(t: ScalarType): boolean {
  return hasEquality(t) && !isClass(t, "jsonb");
}

// isBool reports whether this is the boolean type (false/true; stored as a bool-byte —
// spec/design/types.md §9).
export function isBool(t: ScalarType): boolean {
  return t === "boolean";
}

// isDecimal reports whether this is the exact decimal type.
export function isDecimal(t: ScalarType): boolean {
  return t === "decimal";
}

// isVarbytesCarrier reports the varbytes class's storage carrier: the scalar of a bytea or varbytes
// host column (builtin-registration.md §3.6 item 5).
export function isVarbytesCarrier(t: ScalarType): boolean {
  return t === "varbytes";
}

// isBytesCarrier reports the bytes(n) class's storage carrier: the scalar of a uuid or bytes(n)
// host column (builtin-registration.md §3.6 item 5).
export function isBytesCarrier(t: ScalarType): boolean {
  return t === "bytes";
}

// isInterval reports the interval class's storage carrier: an interval column's scalar, and the
// computing type of a node whose result is an interval (builtin-registration.md §3.6 item 5).
export function isInterval(t: ScalarType): boolean {
  return t === "intervalcarrier";
}

// isJsonbCarrier reports the jsonb class's storage carrier: a jsonb column's scalar
// (builtin-registration.md §3.6 item 5).
export function isJsonbCarrier(t: ScalarType): boolean {
  return t === "jsonbcarrier";
}

// isInteger reports whether this is one of the fixed-width signed integer types.
export function isInteger(t: ScalarType): boolean {
  return t === "i16" || t === "i32" || t === "i64";
}

// isFloat reports whether this is one of the two IEEE 754 binary float types
// (spec/design/float.md). f32 = binary32 (single), f64 = binary64 (double).
export function isFloat(t: ScalarType): boolean {
  return t === "f32" || t === "f64";
}

// btreeOpclass is the PostgreSQL name of the type's default B-tree operator class (btree_opclass in
// spec/types/scalars.toml) — the class every jed B-tree key over the type uses, matched by an ON
// CONFLICT inference decoration (spec/design/upsert.md §2). null for a type with no B-tree class
// (json, jsonpath).
export function btreeOpclass(t: ScalarType): string | null {
  switch (t) {
    case "i16":
      return "int2_ops";
    case "i32":
      return "int4_ops";
    case "i64":
      return "int8_ops";
    case "text":
      return "text_ops";
    case "boolean":
      return "bool_ops";
    case "decimal":
      return "numeric_ops";
    // The class carriers are no type, so name no class; a uuid, bytea or jsonb column's class is
    // named for its type (columnBtreeOpclass).
    case "bytes":
    case "varbytes":
    case "jsonbcarrier":
      return null;
    case "intervalcarrier":
      // The interval class's carrier: its one type's class (no host claims the class).
      return "interval_ops";
    case "f32":
      return "float4_ops";
    case "f64":
      return "float8_ops";
    case "bpchar":
      return "bpchar_ops";
  }
}

// canonicalName is the single name used in all output (determinism — CLAUDE.md §10).
// It is the identity for this union, but kept as a function to mirror the Go/Rust API.
export function canonicalName(t: ScalarType): string {
  // The interval class carrier is no type; its name is its class's.
  if (t === "intervalcarrier") return "interval";
  return t;
}

// scalarTypeFromName resolves a type name (canonical or alias) by exact (folded) name (grammar.md §3), or
// undefined. Canonical names state width in bits under the i/f prefix (i16/i32/i64, f32/f64
// — the Rust/Zig convention). Accepted aliases: the SQL-standard words (smallint/int/integer/
// bigint, real/double precision/float) AND PG's byte-shorthand (int2/int4/int8, float4/float8).
// The byte-shorthand is safe to accept BECAUSE of the i/f prefix: jed's bit-namespace (i8…i64)
// is lexically disjoint from PG's byte-namespace (int2…int8), so int8 → i64 with no collision
// and a future 8-bit i8 stays free (spec/design/types.md §11; CLAUDE.md §1/§4).
export function scalarTypeFromName(name: string): ScalarType | undefined {
  switch (name) {
    case "i16":
    case "smallint":
    case "int2":
      return "i16";
    case "i32":
    case "int":
    case "integer":
    case "int4":
      return "i32";
    case "i64":
    case "bigint":
    case "int8":
      return "i64";
    // Float types (spec/design/float.md §2). The promotion tower's canonical ids state width
    // in bits (f32/f64); the SQL-standard names (real, double precision, float) and PG's
    // byte-shorthand (float4/float8) are aliases. Note the C/Java-counterintuitive PG rule:
    // a bare `float` (no precision) IS double precision (so it maps to f64, not f32).
    case "f32":
    case "real":
    case "float4":
      return "f32";
    case "f64":
    case "double precision":
    case "float":
    case "float8":
      return "f64";
    // The two-word "character varying" alias is recognized, though this slice's parser
    // only produces single-word type names (a documented narrowing — types.md §11).
    case "text":
    case "varchar":
    case "string":
    case "character varying":
      return "text";
    case "boolean":
    case "bool":
      return "boolean";
    case "decimal":
    case "numeric":
    case "dec":
      return "decimal";
    // The unbounded blank-padded type (bpchar.md §1). The `char` / `character` / `nchar` spellings
    // are type-grammar keywords the parser turns into `bpchar` with a length, so a quoted "char"
    // reaches here as an unknown name.
    case "bpchar":
      return "bpchar";
    default:
      return undefined;
  }
}

// widthBytes is the fixed KEY-encoding width in bytes — the bare key body, no presence tag — of a
// type whose layout class has a constant key width (layout-classes.md §3): bool 1, int16 2, int32 4,
// int64 8 (the integers, date, time and the two timestamps), float32 4, float64 8, bytes(n) n (uuid
// 16), interval 16. It throws for a variable-width class. Its consumers (the index tail-slot skip,
// the table-key peel, the foreign-key reverse tail, the adjacency merge of key intervals, the
// estimator's key width, the streaming top-k) only skip, compare or count key bytes. A float,
// bytes(n) or interval body is not an integer: callers branch on the class before the integer
// decode path, since decodeInt would sign-flip it (and interval's key is a lossy span, never
// decoded). boolean's VALUE codec has its own 1-byte branch; this width is the key path only.
export function widthBytes(t: ScalarType): number {
  const w = classKeyWidth(t);
  if (w === 0) throw new Error(`${t} has no fixed key width; widthBytes is fixed-width only`);
  return w;
}

// isFixedWidth reports whether this scalar has a fixed KEY-encoding width — exactly the types
// widthBytes returns a value for (rather than throwing). These two MUST
// agree: any caller that skips a key component by widthBytes (the index tail-slot skip,
// executor.ts) is sound only when this returns true, so the index-bound pushdown gates on it (a
// variable-width tail column ⇒ no pushdown, full scan instead).
export function isFixedWidth(t: ScalarType): boolean {
  return classKeyWidth(t) > 0;
}

// minOf is the inclusive minimum value (integer-only).
export function minOf(t: ScalarType): bigint {
  switch (t) {
    case "i16":
      return -32768n;
    case "i32":
      return -2147483648n;
    case "i64":
      return -9223372036854775808n;
    case "f32":
    case "f64":
      throw new Error("float has no integer range");
    case "text":
    case "bpchar":
      throw new Error("text has no integer range");
    case "boolean":
      throw new Error("boolean has no integer range");
    case "decimal":
      throw new Error("decimal has no integer range");
    case "bytes":
    case "varbytes":
      throw new Error("a bytes class carrier has no integer range");
    case "intervalcarrier":
      throw new Error("interval has no integer range");
    case "jsonbcarrier":
      throw new Error("the jsonb class carrier has no integer range");
  }
}

// maxOf is the inclusive maximum value (integer-only).
export function maxOf(t: ScalarType): bigint {
  switch (t) {
    case "i16":
      return 32767n;
    case "i32":
      return 2147483647n;
    case "i64":
      return 9223372036854775807n;
    case "f32":
    case "f64":
      throw new Error("float has no integer range");
    case "text":
    case "bpchar":
      throw new Error("text has no integer range");
    case "boolean":
      throw new Error("boolean has no integer range");
    case "decimal":
      throw new Error("decimal has no integer range");
    case "bytes":
    case "varbytes":
      throw new Error("a bytes class carrier has no integer range");
    case "intervalcarrier":
      throw new Error("interval has no integer range");
    case "jsonbcarrier":
      throw new Error("the jsonb class carrier has no integer range");
  }
}

// rank is the promotion-tower rank: i16 < i32 < i64 (spec/types/compare.toml).
// Integer-only — text does not promote (there is one text type).
export function rank(t: ScalarType): number {
  switch (t) {
    case "i16":
      return 1;
    case "i32":
      return 2;
    case "i64":
      return 3;
    case "f32":
    case "f64":
      throw new Error("float uses floatRank, not the integer promotion rank");
    case "text":
    case "bpchar":
      throw new Error("text has no promotion rank");
    case "boolean":
      throw new Error("boolean has no promotion rank");
    case "decimal":
      throw new Error("decimal has no integer promotion rank");
    case "bytes":
    case "varbytes":
      throw new Error("a bytes class carrier has no promotion rank");
    case "intervalcarrier":
      throw new Error("interval has no promotion rank");
    case "jsonbcarrier":
      throw new Error("the jsonb class carrier has no promotion rank");
  }
}

// inRange reports whether v fits this type's inclusive range.
export function inRange(t: ScalarType, v: bigint): boolean {
  return v >= minOf(t) && v <= maxOf(t);
}

// floatRank is the float-family promotion-tower rank: f32 (1) < f64 (2)
// (spec/types/compare.toml `max-rank`; spec/design/float.md §2). When two floats of different
// width meet (arithmetic / comparison) both widen to the higher rank — f32 → f64,
// which is lossless. Separate from the integer `rank`: the two towers never mix (cross-family
// int↔float is an explicit cast, never an implicit promotion). float-only; throws otherwise.
export function floatRank(t: ScalarType): number {
  if (t === "f32") return 1;
  if (t === "f64") return 2;
  throw new Error("floatRank is float-only");
}

// promoteFloat is the higher-rank of two float types (the float tower; float.md §2). Used to
// settle the result type of a mixed-width float arithmetic / comparison node.
export function promoteFloat(a: ScalarType, b: ScalarType): ScalarType {
  return floatRank(a) >= floatRank(b) ? a : b;
}

// roundToWidth rounds a JS number to the exact value representable at this float type's width:
// identity for f64 (JS `number` IS binary64) and `Math.fround` for f32 (true binary32
// rounding). It MUST be applied on EVERY f32 operation, literal, cast, and result — JS does
// all arithmetic in binary64, so without it a f32 value would carry binary64 precision and
// diverge from the Rust/Go cores (spec/design/float.md §2, the one extra TS discipline).
export function roundToWidth(ty: ScalarType, v: number): number {
  return ty === "f32" ? Math.fround(v) : v;
}

// Type is a column / value type: either a built-in ScalarType or a by-name reference to a
// user-defined COMPOSITE (row) type (spec/design/composite.md). This is the *open* wrapper above
// the closed ScalarType union (CLAUDE.md §4): the scalar set stays a fixed compiled-in union, but
// a column type can now also name a composite living in the database's type catalog. Modeled as a
// discriminated union (keyed on `kind`, like Value), with free-function helpers below to match the
// boring/explicit style (CLAUDE.md §10) — never methods on the union. As of slice S1 no composite
// can yet be created; scalar-only paths call typeScalar(t).
export type Type =
  // A built-in scalar. `entry` is the preloaded registry entry every built-in scalar is bound to
  // (i16, i32, i64, date, time, timestamp, timestamptz, boolean, f32, f64, text, bpchar, decimal,
  // interval — layout-classes.md §13.7 7b–7j):
  // the type-level binding (the registry's names, the class, persistence by stable code), read only
  // where a type's identity is asked. Every scalar reader reads `scalar`, the type's own scalar, so
  // a preloaded type's identity is never its class's carrier. Its values stay inline; the type is
  // never on the host-type path (kind "host").
  | { kind: "scalar"; scalar: ScalarType; entry?: HostTypeEntry }
  | { kind: "composite"; name: string }
  | { kind: "array"; elem: Type }
  | { kind: "range"; elem: Type }
  // An ANONYMOUS composite — PostgreSQL's `record`, the type of a ROW(…) result — carrying its
  // (field name, field type) list inline (spec/design/composite.md §1). Structural like array: two
  // records are the same type iff their field lists are equal. Only a derived relation's synthetic
  // column (a CTE, derived table, VALUES list, or view output) has this type; it is never stored —
  // no table, composite field, or file carries it.
  | { kind: "record"; fields: RecordField[] }
  // A by-name reference to a user-defined ENUM type in the database's type catalog
  // (spec/design/enum.md) — like a composite; the label table lives once in the catalog.
  | { kind: "enum"; name: string }
  // A HOST type (spec/design/host-types.md): its persisted identity (name, component, version),
  // bound to the environment's entry (or an unavailable placeholder) when the catalog is loaded or the
  // type is named in DDL. `entry` is null until bound.
  // `layout` is its recorded layout class, bytes width and GiST-opclass flag (host-types.md §8).
  // `typmod` is this use's type modifier (host-types.md §2.5: a column, field, element or domain base
  // declared `bounded(3)`), absent or null for none — the type reference's i32 (format.md *Type
  // reference*, v74). It is part of the use, not of the type's identity.
  | {
      kind: "host";
      name: string;
      componentId: string;
      version: number;
      layout: HostLayout;
      entry: HostTypeEntry | null;
      typmod?: number | null;
    };

// UUID_TYPE is the catalog type of a uuid column, field or element: the preloaded uuid host type
// (host-types.md §2.2), persisted by its stable type code 8. Built on first use (the host_type.ts ↔
// types.ts import cycle), then shared — a bound host Type is never mutated.
let uuidType: Type | null = null;
// uuidT is the preloaded uuid type, which has no scalar member: its registered entry
// (builtin-registration.md §3.6 item 5).
export function uuidT(): Type {
  if (uuidType === null) {
    uuidType = {
      kind: "host",
      name: UUID_HOST.name,
      componentId: UUID_HOST.componentId,
      version: UUID_HOST.version,
      layout: UUID_HOST.layout(),
      entry: UUID_HOST,
    };
  }
  return uuidType;
}

// BYTEA_TYPE is the catalog type of a bytea column, field or element: the preloaded bytea host type
// (layout-classes.md §13.7), persisted by its stable type code 7. Built on first use, as uuidT.
let byteaType: Type | null = null;
// byteaT is the preloaded bytea type: its entry, with no scalar member (builtin-registration.md §3.6
// item 5).
export function byteaT(): Type {
  if (byteaType === null) {
    byteaType = {
      kind: "host",
      name: BYTEA_HOST.name,
      componentId: BYTEA_HOST.componentId,
      version: BYTEA_HOST.version,
      layout: BYTEA_HOST.layout(),
      entry: BYTEA_HOST,
    };
  }
  return byteaType;
}

// jsonT is the preloaded json type: its entry, with no scalar member (builtin-registration.md §3.6
// item 5). Its values stay inline ({kind: "json"}, the value kind its codec names), held and stored as
// the varbytes class's body. Built on first use, as uuidT.
let jsonType: Type | null = null;
export function jsonT(): Type {
  if (jsonType === null) {
    jsonType = {
      kind: "host",
      name: JSON_HOST.name,
      componentId: JSON_HOST.componentId,
      version: JSON_HOST.version,
      layout: JSON_HOST.layout(),
      entry: JSON_HOST,
    };
  }
  return jsonType;
}

// jsonbT is the preloaded jsonb type: its entry, with no scalar member (builtin-registration.md §3.6
// item 5). Its values stay inline ({kind: "jsonb"}, the value kind its codec names), held and stored
// as the jsonb class's tree through that class's carrier. Built on first use, as uuidT.
let jsonbType: Type | null = null;
export function jsonbT(): Type {
  if (jsonbType === null) {
    jsonbType = {
      kind: "host",
      name: JSONB_HOST.name,
      componentId: JSONB_HOST.componentId,
      version: JSONB_HOST.version,
      layout: JSONB_HOST.layout(),
      entry: JSONB_HOST,
    };
  }
  return jsonbType;
}

// jsonpathT is the preloaded jsonpath type: its entry, with no scalar member (builtin-registration.md
// §3.6 item 5). Its values stay inline ({kind: "jsonpath"}, the value kind its codec names), held and
// stored as the varbytes class's body (its canonical text). Built on first use, as uuidT.
let jsonpathType: Type | null = null;
export function jsonpathT(): Type {
  if (jsonpathType === null) {
    jsonpathType = {
      kind: "host",
      name: JSONPATH_HOST.name,
      componentId: JSONPATH_HOST.componentId,
      version: JSONPATH_HOST.version,
      layout: JSONPATH_HOST.layout(),
      entry: JSONPATH_HOST,
    };
  }
  return jsonpathType;
}

// timeT is the preloaded time type: its entry, with no scalar member (builtin-registration.md §3.6
// item 5). Its values stay inline ({kind: "time"}, the value kind its codec names), stored as the
// int64 class's body through that class's carrier. Built on first use, as uuidT.
let timeType: Type | null = null;
export function timeT(): Type {
  if (timeType === null) {
    timeType = {
      kind: "host",
      name: TIME_HOST.name,
      componentId: TIME_HOST.componentId,
      version: TIME_HOST.version,
      layout: TIME_HOST.layout(),
      entry: TIME_HOST,
    };
  }
  return timeType;
}

// dateT is the preloaded date type: its entry, with no scalar member (builtin-registration.md §3.6
// item 5). Its values stay inline ({kind: "date"}, the value kind its codec names), stored as the
// int32 class's body through that class's carrier. Built on first use, as uuidT.
let dateType: Type | null = null;
export function dateT(): Type {
  if (dateType === null) {
    dateType = {
      kind: "host",
      name: DATE_HOST.name,
      componentId: DATE_HOST.componentId,
      version: DATE_HOST.version,
      layout: DATE_HOST.layout(),
      entry: DATE_HOST,
    };
  }
  return dateType;
}

// timestampT is the preloaded timestamp type: its entry, with no scalar member
// (builtin-registration.md §3.6 item 5). Its values stay inline ({kind: "timestamp"}, the value kind
// its codec names), stored as the int64 class's body through that class's carrier. Built on first
// use, as uuidT.
let timestampType: Type | null = null;
export function timestampT(): Type {
  if (timestampType === null) {
    timestampType = {
      kind: "host",
      name: TIMESTAMP_HOST.name,
      componentId: TIMESTAMP_HOST.componentId,
      version: TIMESTAMP_HOST.version,
      layout: TIMESTAMP_HOST.layout(),
      entry: TIMESTAMP_HOST,
    };
  }
  return timestampType;
}

// timestamptzT is the preloaded timestamptz type: its entry, with no scalar member
// (builtin-registration.md §3.6 item 5). Its values stay inline ({kind: "timestamptz"}, the value
// kind its codec names), stored as the int64 class's body through that class's carrier. Built on
// first use, as uuidT.
let timestamptzType: Type | null = null;
export function timestamptzT(): Type {
  if (timestamptzType === null) {
    timestamptzType = {
      kind: "host",
      name: TIMESTAMPTZ_HOST.name,
      componentId: TIMESTAMPTZ_HOST.componentId,
      version: TIMESTAMPTZ_HOST.version,
      layout: TIMESTAMPTZ_HOST.layout(),
      entry: TIMESTAMPTZ_HOST,
    };
  }
  return timestamptzType;
}

// intervalT is the preloaded interval type: its entry, with no scalar member (builtin-registration.md
// §3.6 item 5). Its values stay inline ({kind: "interval"}, the value kind its codec names), stored as
// the interval class's body through that class's carrier. Built on first use, as uuidT.
let intervalType: Type | null = null;
export function intervalT(): Type {
  if (intervalType === null) {
    intervalType = {
      kind: "host",
      name: INTERVAL_HOST.name,
      componentId: INTERVAL_HOST.componentId,
      version: INTERVAL_HOST.version,
      layout: INTERVAL_HOST.layout(),
      entry: INTERVAL_HOST,
    };
  }
  return intervalType;
}

// The catalog types of the built-in types with a scalar member, every built-in but uuid, bytea, json,
// jsonb, jsonpath and time: the integers, date, timestamp, timestamptz, boolean, the floats, the string types,
// decimal and interval (layout-classes.md §13.7 7b–7j): a scalar Type bound to its entry. Built on first use (the import cycle, as uuidT), then shared; never
// mutated. A varchar(n) or char(n), a numeric(p,s) and an interval qualifier or precision keep their
// typmods in the column's, as before: the Type is the type's alone.
type InlineScalar = Exclude<ScalarType, "bytes" | "varbytes" | "jsonbcarrier" | "intervalcarrier">;
let inlineTypes: Record<InlineScalar, Type> | null = null;
function inlineT(s: InlineScalar): Type {
  if (inlineTypes === null) {
    inlineTypes = {
      i16: { kind: "scalar", scalar: "i16", entry: I16_HOST },
      i32: { kind: "scalar", scalar: "i32", entry: I32_HOST },
      i64: { kind: "scalar", scalar: "i64", entry: I64_HOST },
      boolean: { kind: "scalar", scalar: "boolean", entry: BOOL_HOST },
      f32: { kind: "scalar", scalar: "f32", entry: F32_HOST },
      f64: { kind: "scalar", scalar: "f64", entry: F64_HOST },
      text: { kind: "scalar", scalar: "text", entry: TEXT_HOST },
      bpchar: { kind: "scalar", scalar: "bpchar", entry: BPCHAR_HOST },
      decimal: { kind: "scalar", scalar: "decimal", entry: DECIMAL_HOST },
    };
  }
  return inlineTypes[s];
}

// hostT builds a Type from a registered (or placeholder) entry: a host Type, or a built-in type's with
// a scalar member (every built-in but uuid, bytea, json, jsonb and jsonpath) own scalar Type.
export function hostT(e: HostTypeEntry): Type {
  if (e.scalarMember()) return scalarT(e.scalar!);
  if (e === UUID_HOST) return uuidT();
  if (e === BYTEA_HOST) return byteaT();
  if (e === JSON_HOST) return jsonT();
  if (e === JSONB_HOST) return jsonbT();
  if (e === JSONPATH_HOST) return jsonpathT();
  if (e === TIME_HOST) return timeT();
  if (e === DATE_HOST) return dateT();
  if (e === TIMESTAMP_HOST) return timestampT();
  if (e === TIMESTAMPTZ_HOST) return timestamptzT();
  if (e === INTERVAL_HOST) return intervalT();
  return {
    kind: "host",
    name: e.name,
    componentId: e.componentId,
    version: e.version,
    layout: e.layout(),
    entry: e,
  };
}

// hostTypmodOf is the host typmod a catalog type carries (host-types.md §2.5): a host type's, or an
// array's host element's; null for none.
export function hostTypmodOf(ty: Type): number | null {
  const t = ty.kind === "array" ? ty.elem : ty;
  return t.kind === "host" ? (t.typmod ?? null) : null;
}

// withHostTypmod is ty with its host type (or an array's host element) carrying typmod tm. The type is
// copied, never changed in place: types are shared. A null tm, or a type with no host leaf, returns ty
// unchanged.
export function withHostTypmod(ty: Type, tm: number | null): Type {
  if (tm === null) return ty;
  if (ty.kind === "array") return { kind: "array", elem: withHostTypmod(ty.elem, tm) };
  if (ty.kind !== "host" || ty.entry?.preloaded()) return ty;
  if (ty.entry !== null && ty.entry.classRule !== null) {
    // The use stores in its typmod's class (layout-classes.md §13.7 7i item 3): the descriptor
    // records it, and every byte rule reads it from the layout. hostTypmodIn checked the rule.
    const uc = ty.entry.useClass(tm);
    if (uc !== null) {
      return {
        ...ty,
        layout: { ...ty.layout, classCode: uc.classCode, width: uc.width },
        typmod: tm,
      };
    }
  }
  return { ...ty, typmod: tm };
}

// typeHostEntry is a host Type's bound entry, or a not-registered placeholder for an unbound one.
export function typeHostEntry(t: Type & { kind: "host" }): HostTypeEntry {
  return (
    t.entry ?? placeholderEntry(t.name, t.componentId, t.version, "it is not registered", t.layout)
  );
}

// typePreloaded reports a preloaded type on the host-type path (uuid, bytea — host-types.md §2.2): a
// built-in type whose values are host values, persisted through the type directory like every type. Every other
// preloaded type (the integers, temporal types, boolean, floats, string types, decimal, interval and
// json types) is a scalar Type bound to its entry, never counted here.
export function typePreloaded(t: Type): boolean {
  return t.kind === "host" && t.entry !== null && t.entry.preloaded();
}

// enumT makes a by-name reference to an enum type (spec/design/enum.md).
export function enumT(name: string): Type {
  return { kind: "enum", name };
}

// isEnumType reports whether this is an enum type.
export function isEnumType(t: Type): boolean {
  return t.kind === "enum";
}

// enumRefName is the enum type this type references, looking through ONE array level (`mood` for
// both `mood` and `mood[]`) — the enum mirror of compositeRefName.
export function enumRefName(t: Type): string | null {
  if (t.kind === "enum") return t.name;
  if (t.kind === "array") return enumRefName(t.elem);
  return null;
}

// userTypeName is the user-defined type (composite or enum) this type names, looking through one
// array level — what DROP TYPE dependency tracking matches (composite.md §7, enum.md §1.2).
export function userTypeName(t: Type): string | null {
  return compositeRefName(t) ?? enumRefName(t);
}

// RecordField is one field of an anonymous record Type.
export type RecordField = { name: string; ty: Type };

// recordT builds an anonymous record Type over the given fields (spec/design/composite.md §1).
export function recordT(fields: RecordField[]): Type {
  return { kind: "record", fields };
}

// scalarT wraps a ScalarType as a Type.
// Every built-in scalar (an integer, a temporal type, boolean, a float, a string type, decimal,
// interval) is bound to its preloaded entry and keeps its own scalar beside it (layout-classes.md
// §13.7 7b–7j): its values stay inline, so it is a scalar Type to every reader, and its identity is
// its own scalar, never its class's carrier (date is never i32; f32 is never f64; text is never
// bpchar; decimal is never interval). uuid, bytea, json, jsonb and jsonpath have no scalar member
// (uuidT, byteaT, jsonT, jsonbT, jsonpathT; builtin-registration.md §3.6 item 5), and a class
// carrier ("bytes", "varbytes", the jsonb class's) is no type: a carrier here is a bug.
export function scalarT(s: ScalarType): Type {
  if (s === "bytes" || s === "varbytes" || s === "jsonbcarrier" || s === "intervalcarrier") {
    throw new Error(`BUG: the ${s} class carrier is no type (builtin-registration.md §3.6 item 5)`);
  }
  return inlineT(s);
}

// compositeT makes a by-name reference to a composite type in the database's type catalog. The
// display name is case-preserved; lookups lowercase it (the table-name convention).
export function compositeT(name: string): Type {
  return { kind: "composite", name };
}

// arrayT builds a structural array Type over an element type (spec/design/array.md §2). The element
// type is carried inline (no catalog object, unlike a composite); the element is a scalar or
// composite, never another array (multidimensionality is a value property, not array-of-array).
export function arrayT(elem: Type): Type {
  return { kind: "array", elem };
}

// isArrayType reports whether this is an array type.
export function isArrayType(t: Type): boolean {
  return t.kind === "array";
}

// rangeT builds a structural range Type over a scalar element/subtype (spec/design/ranges.md §2).
export function rangeT(elem: Type): Type {
  return { kind: "range", elem };
}

// isRangeType reports whether this is a range type.
export function isRangeType(t: Type): boolean {
  return t.kind === "range";
}

// compositeRefName returns the composite type this type references, looking through one array level —
// the name for both `addr` and `addr[]`, null for a scalar or a `scalar[]`. There is at most one
// (arrays are over a single element; composites are referenced by name, never inlined), so the
// dependency-tracking (DROP TYPE) and two-pass-load validation paths use this to find a composite
// reference whether it is direct or wrapped in an array field/column (spec/design/array.md §12).
export function compositeRefName(t: Type): string | null {
  if (t.kind === "composite") return t.name;
  if (t.kind === "array") return compositeRefName(t.elem);
  return null;
}

// typeScalar returns the inner scalar type. Scalar-only paths (the integer codec, the scalar value
// codec, the scalar resolver) call this; a composite column reaches those paths only after the
// caller has branched on isCompositeType, so a composite here is an engine-invariant violation —
// it throws (mirroring Rust's unreachable!). In S1 no composite Type exists yet.
export function typeScalar(t: Type): ScalarType {
  if (t.kind === "scalar") return t.scalar;
  if (t.kind === "array") {
    throw new Error("array type used where a scalar was expected (spec/design/array.md)");
  }
  if (t.kind === "range") {
    throw new Error("range type used where a scalar was expected (spec/design/ranges.md)");
  }
  if (t.kind === "record") {
    throw new Error("record type used where a scalar was expected (spec/design/composite.md)");
  }
  if (t.kind === "enum") {
    throw new Error(
      `enum type ${t.name} used where a scalar was expected; the enum path must branch before this point (spec/design/enum.md)`,
    );
  }
  // A host type takes every byte rule of its class's carrier scalar (host-types.md §8): the varbytes
  // carrier for varbytes, the integer of an integer class, boolean for bool, the bytes carrier for
  // bytes(n) (builtin-registration.md §3.6 item 5).
  if (t.kind === "host") return hostLayoutCarrier(t.layout);
  throw new Error(
    `composite type ${t.name} used where a scalar was expected; the composite path must branch before this point (spec/design/composite.md)`,
  );
}

// typeAsScalar returns the inner scalar type, or undefined for a composite/array.
export function typeAsScalar(t: Type): ScalarType | undefined {
  return t.kind === "scalar" ? t.scalar : undefined;
}

// typeKeyScalar is the scalar key form a bound detector seeks the type by (indexes.md §5.1): the
// type's own scalar, or a host type's class carrier (hostKeyScalar), whose key is its body's (host-types.md §8).
// undefined for a type no bound seeks (composite, array, range, record, enum). A host key never
// meets another type's operand: a comparison pairs a host type only with itself (host-types.md §3).
export function typeKeyScalar(t: Type): ScalarType | undefined {
  if (t.kind === "host") return hostKeyScalar(t.layout);
  return typeAsScalar(t);
}

// hostLayoutCarrier is the carrier scalar of a recorded host type's class (HostTypeEntry.carrier):
// i16/i32/i64 for the integer classes, boolean for bool, the bytes carrier for bytes(n) (its width
// read from the layout wherever a width is taken), the jsonb carrier for jsonb, the varbytes carrier
// for varbytes.
export function hostLayoutCarrier(l: HostLayout): ScalarType {
  switch (HOST_CLASS_OF_CODE.get(l.classCode)) {
    case "int16":
      return "i16";
    case "int32":
      return "i32";
    case "int64":
      return "i64";
    case "bool":
      return "boolean";
    case "bytes":
      return "bytes";
    case "jsonb":
      return "jsonbcarrier";
    case "interval":
      return "intervalcarrier";
    // A float or decimal class's carrier is its built-in type (builtin-registration.md §7 step 6c
    // item 6d).
    case "float32":
      return "f32";
    case "float64":
      return "f64";
    case "decimal":
      return "decimal";
    default:
      return "varbytes";
  }
}

// hostKeyScalar is the scalar a recorded host type's key bounds seek by: its class's carrier for an
// integer class, bool and bytes(16), the varbytes carrier (the terminated key form, which no
// fixed-width rule reads) otherwise. The bound encoders key a host value by its class whatever this is (host-types.md
// §8).
export function hostKeyScalar(l: HostLayout): ScalarType {
  switch (HOST_CLASS_OF_CODE.get(l.classCode)) {
    case "int16":
      return "i16";
    case "int32":
      return "i32";
    case "int64":
      return "i64";
    case "bool":
      return "boolean";
    case "bytes":
      return l.width === CARRIER_BYTES_WIDTH ? "bytes" : "varbytes";
    case "interval":
    case "float32":
    case "float64":
    case "decimal":
    case "jsonb":
      // A float, decimal, interval or jsonb class's carrier: the key of the built-in type of the
      // class (builtin-registration.md §7 step 6c item 6d).
      return hostLayoutCarrier(l);
    default:
      return "varbytes";
  }
}

// typePeelWidth is a catalog type's constant key width for the planner's fixed-width key paths (the
// table-key peel, the foreign-key reverse tail, the adjacency merge, the estimator's key width, top-k
// admission): a scalar's widthBytes, a host type's class key width (host-types.md §8). 0 for every
// other type. Every consumer only skips, compares or counts key bytes — none decodes a value from
// them, so interval's lossy span key (1 month and 30 days share it) is admitted.
export function typePeelWidth(t: Type): number {
  if (t.kind === "scalar") return classKeyWidth(t.scalar);
  if (t.kind === "host") {
    switch (HOST_CLASS_OF_CODE.get(t.layout.classCode)) {
      case "int16":
        return 2;
      case "int32":
        return 4;
      case "int64":
        return 8;
      case "bytes":
        return t.layout.width;
      case "interval":
        return classKeyWidth("intervalcarrier");
      // A float class's key width is its built-in's (builtin-registration.md §7 step 6c item 6d).
      case "float32":
        return classKeyWidth("f32");
      case "float64":
        return classKeyWidth("f64");
      default:
        return 0;
    }
  }
  return 0;
}

// isCompositeType reports whether this is a composite (user-defined row) type.
export function isCompositeType(t: Type): boolean {
  return t.kind === "composite";
}

// typeCanonicalName is this type's canonical name for output / error messages — the scalar's
// canonical name, the composite's name, or `<elem>[]` for an array.
export function typeCanonicalName(t: Type): string {
  if (t.kind === "scalar") return canonicalName(t.scalar);
  if (t.kind === "array") return typeCanonicalName(t.elem) + "[]";
  if (t.kind === "range") {
    // A range's canonical name comes from ranges.toml keyed by the element type's name (i32 →
    // i32range): a scalar's, or a scalarless built-in entry's. The RANGES table is pure data (no
    // import cycle), so the lookup lives here directly.
    const ename =
      t.elem.kind === "scalar"
        ? canonicalName(t.elem.scalar)
        : t.elem.kind === "host" && t.elem.entry !== null
          ? t.elem.entry.name
          : undefined;
    if (ename !== undefined) {
      const name = RANGES.find((r) => r.element === ename)?.id;
      if (name !== undefined) return name;
    }
    return `range<${typeCanonicalName(t.elem)}>`;
  }
  if (t.kind === "record") return "record";
  return t.name;
}

// Scalar-predicate delegates. A composite answers false to every scalar predicate — it is none of
// these families — so keyability checks (isInteger || isUuid || …) correctly reject a composite
// (0A000), and family branches fall through to their composite handling.
export function typeIsInteger(t: Type): boolean {
  return t.kind === "scalar" && isInteger(t.scalar);
}
export function typeIsDecimal(t: Type): boolean {
  return t.kind === "scalar" && isDecimal(t.scalar);
}
export function typeIsFloat(t: Type): boolean {
  return t.kind === "scalar" && isFloat(t.scalar);
}
export function typeIsBoolean(t: Type): boolean {
  return t.kind === "scalar" && isBool(t.scalar);
}
export function typeIsText(t: Type): boolean {
  return t.kind === "scalar" && isText(t.scalar);
}
// typeIsBpchar reports whether this is the blank-padded bpchar type (spec/design/bpchar.md).
export function typeIsBpchar(t: Type): boolean {
  return t.kind === "scalar" && isBpchar(t.scalar);
}
// typeIsTextLike reports whether this is text or bpchar — a text-shaped scalar (bpchar.md §8).
export function typeIsTextLike(t: Type): boolean {
  return t.kind === "scalar" && isTextLike(t.scalar);
}
// typeIsCollatable reports whether this type carries a collation (spec/design/collation.md §1): text
// or bpchar, or an array of either (an array of a collatable type is itself collatable, PostgreSQL's
// rule).
export function typeIsCollatable(t: Type): boolean {
  return typeIsTextLike(t) || (t.kind === "array" && typeIsTextLike(t.elem));
}
// typeIsBytea reports the bytea type: the preloaded bytea host type (layout-classes.md §13.7).
export function typeIsBytea(t: Type): boolean {
  return t.kind === "host" && t.entry === BYTEA_HOST;
}
// typeIsTimestamp reports the timestamp type, its preloaded entry (builtin-registration.md §3.6
// item 5; false for a composite or array).
export function typeIsTimestamp(t: Type): boolean {
  return t.kind === "host" && t.entry === TIMESTAMP_HOST;
}
// typeIsTimestamptz reports the timestamptz type, its preloaded entry (builtin-registration.md §3.6
// item 5; false for a composite or array).
export function typeIsTimestamptz(t: Type): boolean {
  return t.kind === "host" && t.entry === TIMESTAMPTZ_HOST;
}
// typeIsDate reports the date type, its preloaded entry (builtin-registration.md §3.6 item 5; false
// for a composite or array).
export function typeIsDate(t: Type): boolean {
  return t.kind === "host" && t.entry === DATE_HOST;
}
// typeIsTime reports the time type, its preloaded entry (builtin-registration.md §3.6 item 5; false
// for a composite or array).
export function typeIsTime(t: Type): boolean {
  return t.kind === "host" && t.entry === TIME_HOST;
}
// typeIsInterval reports the interval type, its preloaded entry (builtin-registration.md §3.6 item 5;
// false for a composite or array).
export function typeIsInterval(t: Type): boolean {
  return t.kind === "host" && t.entry === INTERVAL_HOST;
}
export function typeIsRange(t: Type): boolean {
  return t.kind === "range";
}
// typeEquatable reports a type with an equality, and so an order (layout-classes.md §13.3): false
// for a scalar whose scalars.toml row says `equality = "none"` (json, jsonpath) and a host type
// registered not comparable (host-types.md §2.3). A container is not looked into.
export function typeEquatable(t: Type): boolean {
  if (t.kind === "host") return t.layout.kind !== HOST_KIND_NOT_COMPARABLE;
  return t.kind !== "scalar" || hasEquality(t.scalar);
}

// typeCustomKeyUnavailable reports a host type, or an array of one, recorded with a custom key whose
// host code this environment lacks (host-types.md §2.3, §9): its keys cannot be derived.
export function typeCustomKeyUnavailable(t: Type): boolean {
  const h = t.kind === "array" ? t.elem : t;
  return (
    h.kind === "host" &&
    h.layout.kind === HOST_KIND_CUSTOM_KEY &&
    (h.entry === null || h.entry.key === null)
  );
}

// typeIsJson reports the json type, its preloaded entry (builtin-registration.md §3.6 item 5; false
// for a composite or array).
export function typeIsJson(t: Type): boolean {
  return t.kind === "host" && t.entry === JSON_HOST;
}
// typeIsJsonb reports the jsonb type, its preloaded entry (builtin-registration.md §3.6 item 5;
// false for a composite or array).
export function typeIsJsonb(t: Type): boolean {
  return t.kind === "host" && t.entry === JSONB_HOST;
}
// typeIsJsonPath reports the jsonpath type, its preloaded entry (builtin-registration.md §3.6 item 5;
// false for a composite or array).
export function typeIsJsonPath(t: Type): boolean {
  return t.kind === "host" && t.entry === JSONPATH_HOST;
}
