// Host types, host casts, host operators and host GiST opclasses (spec/design/host-types.md;
// mirrors impl/go/host_type.go).
//
// A host type is a name, a layout class (host-types.md §2.1) and a text input and output. A value of
// a bytes class (varbytes, the default, or bytes(n)) is a CANONICAL BODY — the byte string the input
// produces; a value of an integer class (int16/int32/int64) is a bigint, and one of the bool class a
// boolean. Equality and order are the
// class's (host-types.md §1) unless a varbytes type registers a custom key, whose bytes order and
// equate its values, or registers as not comparable (§2.3). On disk a host value takes every byte
// rule of the built-in type of its class (§8); only the type descriptor (code 25) is new. A host
// value carries its type's name and, once the engine has bound it, its registered entry, so it
// renders itself through the type's output.

import { encodeBool, encodeInt, encodeTerminated } from "./encoding.ts";
import { EngineError, engineError } from "./errors.ts";
import {
  LAYOUT_CLASSES,
  type LayoutClass,
  RULE_CUSTOM,
  RULE_NONE,
  SCALAR_LAYOUTS,
} from "./layout_gen.ts";
import { INTERVAL_QUALIFIERS } from "./datetime_units_gen.ts";
import {
  ALL_SCALAR_TYPES,
  type DecimalTypmod,
  isDecimal,
  isFloat,
  isInteger,
  isInterval,
  type ScalarType,
  scalarTypeFromName,
  type TemporalTypmod,
} from "./types.ts";
import { parseUuid, renderUuid } from "./uuid.ts";
import { decodeByteaLiteral, renderByteaHex } from "./bytea.ts";
import { parseDate, renderDate } from "./date.ts";
import { parseTime, renderTime } from "./time.ts";
import {
  MAX_TIMESTAMP_PRECISION,
  parseTimestamp,
  renderTimestamp,
  renderTimestamptz,
} from "./timestamp.ts";
import type { Value } from "./value.ts";
import type { ResolvedType } from "./executor.ts";
import type { OperDef } from "./opdef.ts";
import type { Decimal } from "./decimal.ts";
import type { Interval } from "./interval.ts";
import type { Typmod } from "./resolve.ts";
import type { JsonNode } from "./json.ts";

// HostTypeInput parses a host type's text form into its canonical body; it throws to fail. A thrown
// EngineError is raised as is; anything else is SQLSTATE 22P02 (invalid input syntax for type NAME).
// It must be a pure function of text.
export type HostTypeInput = (text: string) => Uint8Array;

// HostTypeOutput renders a host type's canonical body as text. It must be a pure function of body
// and cannot fail.
export type HostTypeOutput = (body: Uint8Array) => string;

// HostIntInput parses an integer-class host type's text form into its value (host-types.md §2.1); it
// throws to fail, as HostTypeInput does. A value outside the class's range is SQLSTATE 22003. It must
// be a pure function of text.
export type HostIntInput = (text: string) => bigint;

// HostIntOutput renders an integer-class host type's value as text. It must be a pure function of v.
export type HostIntOutput = (v: bigint) => string;

// HostBoolInput parses a bool-class host type's text form into its value (host-types.md §2.1); it
// throws to fail, as HostTypeInput does. It must be a pure function of text.
export type HostBoolInput = (text: string) => boolean;

// HostBoolOutput renders a bool-class host type's value as text. It must be a pure function of v.
export type HostBoolOutput = (v: boolean) => string;

// HostTypmodIn turns the integer modifiers written after a type's name (`bounded(3)`: [3n]) into its
// typmod, a non-negative int32 (spec/design/host-types.md §2.5); it throws to fail. A thrown
// EngineError is raised as is; anything else is SQLSTATE 22023. It must be a pure function of mods.
export type HostTypmodIn = (mods: bigint[]) => number;

// HostTypmodOut renders a typmod as the text that follows the type's name (`(3)`). It must be a pure
// function of typmod.
export type HostTypmodOut = (typmod: number) => string;

// HostTypmodApply coerces a bytes-class value's body to a typmod: explicit is true for a cast or typed
// literal, false for a store into a column, field, domain or array element declared with it
// (spec/design/host-types.md §2.5). It throws to fail, as a host function does. It must be a pure
// function of its arguments.
export type HostTypmodApply = (body: Uint8Array, typmod: number, explicit: boolean) => Uint8Array;

// HostIntTypmodApply is HostTypmodApply for an integer-class type: it takes and returns the value.
export type HostIntTypmodApply = (v: bigint, typmod: number, explicit: boolean) => bigint;

// HostClassOf is a type's class rule (spec/design/host-types.md §2.5; layout-classes.md §13.7 7i): the
// layout class a use declared with typmod stores in, as a `class` string of HostTypeSpec ("int16",
// "bytes(3)", "varbytes", …). It must be a pure function of typmod and may name only a class of the
// registered class's value form — int16, int32 or int64 for an integer type, bytes(n) or varbytes for
// a bytes type.
export type HostClassOf = (typmod: number) => string;

// HostTypmodSpec is a type's type modifier (host-types.md §2.5): `in` reads the modifiers written
// after the name, `out` renders a typmod after the name, and `apply` coerces a value to a typmod
// wherever one is declared or cast to — over the body for a bytes class, over the bigint for an
// integer class. All three are required together. `classOf`, optional, is the type's class rule
// (§2.5, format v73): a use declared with a typmod — a column, composite field, array element or
// domain base written `t(3)` — stores, keys and indexes its values in classOf(3)'s class, while its
// values keep the registered class's form, equality and order everywhere else. registerType rejects
// it without in/out/apply, with a custom key or not comparable (22023), and registerGistOpclass a
// type that has one.
export interface HostTypmodSpec<A> {
  in: HostTypmodIn;
  out: HostTypmodOut;
  apply: A;
  classOf?: HostClassOf;
}

// HostTypeSpec is the registration a host passes to EnvironmentBuilder.registerType
// (host-types.md §2). `version` defaults to 0; bump it when a change to the body format or its byte
// order would make stored values or index entries wrong. `class` is the type's layout class
// (host-types.md §2.1): "varbytes" (the default) or "bytes(n)", 1 ≤ n ≤ 255, take a byte input and
// output; "int16", "int32" and "int64" an integer (bigint) input and output; "bool" a boolean input
// and output. `category` and
// `preferred` are PostgreSQL's typcategory and typispreferred (host-types.md §2.4): one printable
// ASCII character, "U" (user-defined) by default, and false by default. The upper-case letters are
// PostgreSQL's own categories (N numeric, S string, I network, …), and a type may claim one to join
// it. The category steers which host candidate an unknown argument selects and how the type unifies
// with others in CASE, COALESCE, VALUES and set operations; a preferred type is its category's
// preferred one, as text is among the string types.
export type HostTypeSpec = HostBytesTypeSpec | HostIntTypeSpec | HostBoolTypeSpec;

// HostTypeKey is a host type's custom key (spec/design/host-types.md §2.3): a total function of a
// value's body whose bytes order and equate the type's values. It cannot fail and must be pure.
export type HostTypeKey = (body: Uint8Array) => Uint8Array;

// HostBytesTypeSpec registers a type of a bytes class: varbytes or bytes(n). A varbytes type may
// compare by a custom `key` instead of its body, or set `comparable: false` to have no equality or
// order at all, as json has none (host-types.md §2.3); not both, and neither on bytes(n) (22023).
export interface HostBytesTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class?: "varbytes" | `bytes(${number})`;
  input: HostTypeInput;
  output: HostTypeOutput;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostTypmodApply>;
}

// HostIntTypeSpec registers a type of an integer class. `key` and `comparable: false` are varbytes
// only (22023 here, host-types.md §2.3).
export interface HostIntTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "int16" | "int32" | "int64";
  input: HostIntInput;
  output: HostIntOutput;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostIntTypmodApply>;
}

// HostBoolTypeSpec registers a type of the bool class (layout-classes.md §13.7 7d): stored, keyed and
// indexed as boolean is, false before true, but not boolean — WHERE and the other places that need a
// boolean refuse it. It takes no type modifier (22023), and `key` and `comparable: false` are
// varbytes only (22023, host-types.md §2.3).
export interface HostBoolTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "bool";
  input: HostBoolInput;
  output: HostBoolOutput;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostTypmodApply | HostIntTypmodApply>;
}

// HOST_CLASS_OF_CODE maps a class byte to its class (every class: a preloaded type's entry records
// its class's code even where no host may claim it, the floats', layout-classes.md §13.7 7f), and
// HOST_CLASS_CODE is the inverse. HOST_CLASS_CODE_OK holds the codes a host may claim
// (layout_classes.toml `code`, `host`; host-types.md §8): a descriptor is read only after it admits
// its byte.
export const HOST_CLASS_OF_CODE = new Map<number, LayoutClass>();
export const HOST_CLASS_CODE = new Map<LayoutClass, number>();
export const HOST_CLASS_CODE_OK = new Set<number>();
for (const c of LAYOUT_CLASSES) {
  HOST_CLASS_OF_CODE.set(c.code, c.name);
  HOST_CLASS_CODE.set(c.name, c.code);
  if (c.host) HOST_CLASS_CODE_OK.add(c.code);
}
const VARBYTES_CODE = HOST_CLASS_CODE.get("varbytes")!;

// HOST_FLAG_GIST is a type directory entry's flags bit 6: the type registers its own GiST opclass,
// so a GiST index over it uses the host bound codec, not the scalar `=` opclass's (layout-classes.md
// §9, host-types.md §8). Bits 0–4 are the kind (HOST_KIND_MASK, §2.3), bit 5 the class-rule pairs
// (format.md *Type directory entry*); bit 7 reads as XX001.
export const HOST_FLAG_GIST = 0x40;

// A host type's kind (host-types.md §2.3) and its descriptor flags bits 0–4 (§8, format v69).
export const HOST_KIND_CLASS = 0;
export const HOST_KIND_CUSTOM_KEY = 0x07; // custom equality, order and key
export const HOST_KIND_NOT_COMPARABLE = 0x18; // not equatable, not orderable
export const HOST_KIND_MASK = 0x1f;

// HostLayout is a host type's recorded layout: its class byte, its bytes(n) width (0 otherwise),
// whether it registers its own GiST opclass (the descriptor's flags bit 6) and its kind (bits 0–4).
export type HostLayout = { classCode: number; width: number; gist: boolean; kind: number };

// layoutGistScalar reports whether the scalar `=` GiST opclass serves a column of a host type of this
// recorded layout: the type registers no opclass of its own and its class has a constant key width
// (int*, bool, bytes(n); host-types.md §4, gist.md §6).
export function layoutGistScalar(l: HostLayout): boolean {
  if (l.gist) return false;
  const c = HOST_CLASS_OF_CODE.get(l.classCode);
  return c === "int16" || c === "int32" || c === "int64" || c === "bool" || c === "bytes";
}

// VARBYTES_LAYOUT is the layout of a type registered with no class and no opclass.
export const VARBYTES_LAYOUT: HostLayout = { classCode: 0, width: 0, gist: false, kind: 0 };

// hostLayoutName renders a recorded layout for a message: the class name, bytes(n) with its width,
// its kind, and whether the type has its own GiST opclass.
export function hostLayoutName(l: HostLayout): string {
  const c = HOST_CLASS_OF_CODE.get(l.classCode) ?? "varbytes";
  let name: string = c === "bytes" ? `bytes(${l.width})` : c;
  if (l.kind === HOST_KIND_CUSTOM_KEY) name += " with a custom key";
  else if (l.kind === HOST_KIND_NOT_COMPARABLE) name += ", not comparable";
  if (l.gist) name += " with a GiST operator class";
  return name;
}

// HostGistOperatorSpec is one operator a GiST opclass accelerates: a host operator registered with
// this symbol, the opclass's type on the left, and `right` on the right.
export interface HostGistOperatorSpec {
  symbol: string;
  right: string;
}

// HostGistOpclassSpec is a GiST operator class for a host type (host-types.md §7). The index stores
// a bound for every row (leafKey of its body, the body itself by default) and, for every subtree, a
// bound covering its rows (union). A query `col SYMBOL q` descends only into subtrees whose bound is
// consistent with q, and every row found is rechecked by evaluating the operator.
export interface HostGistOpclassSpec {
  name: string;
  operators?: HostGistOperatorSpec[];
  leafKey?: (body: Uint8Array) => Uint8Array;
  union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean;
}

// CastContext says where a registered host cast applies (host-types.md §5.2).
export type CastContext = "explicit" | "assignment" | "implicit";

// DEFAULT_COERCION_COST is an implicit cast's coercion cost when its registration declares none
// (HostCastSpec.cost, builtin-registration.md D9).
export const DEFAULT_COERCION_COST = 10;

// HostCastSpec is the registration a host passes to EnvironmentBuilder.registerCast
// (host-types.md §5.2): a cast from `source` to `target`, applying in `context`, computed by exactly
// one of:
//
//   - `function`: a registered host function taking exactly source and returning target;
//   - `engineKernel`: an engine kernel (spec/functions/kernels.toml, builtin-registration.md §3.5
//     item 3) computing it directly, with no SQL-callable function behind it. The kernel's contract
//     must admit source as its one argument and target as its result, as for a function naming it
//     (HostFunctionSpec.engineKernel).
//
// `cost` declares an implicit cast's coercion cost (builtin-registration.md D9): what an argument
// converted through it adds to a candidate's cost when function and operator overloads are graded
// (arg-coercion.md §3). A positive integer, DEFAULT_COERCION_COST when undeclared. jed's own implicit
// casts cost 1 or 2 inside a family and 3 leaving one, so a host's widening chain declares rising
// costs (1 for one step, 2 for two) to grade as jed's integers do. Only an implicit cast declares one.
export interface HostCastSpec {
  source: string;
  target: string;
  function?: string;
  engineKernel?: string;
  context: CastContext;
  cost?: number;
}

// HostOperatorSpec is the registration a host passes to EnvironmentBuilder.registerOperator: the
// binary `symbol` over (`left`, `right`) bound to the host function `function` taking exactly those
// two types (extensibility.md §4.2.2), with the planner facts PostgreSQL's CREATE OPERATOR declares
// (builtin-registration.md §3.3 items 5, 6). With `prefix: true` it is the prefix operator `symbol`
// over an operand of type `right` (PostgreSQL's CREATE OPERATOR without LEFTARG, builtin-registration.md
// §3.4 item 2), `left` omitted, computed by a function taking exactly (right): `~ x`, `- x`. Its
// symbol is unary minus or any symbol the grammar parses as a prefix operator (grammar.md §4) — not
// one it parses only as infix (`+`, `*`, `/`, `%`, `^`, a comparison: 0A000). A prefix operator has
// no commutator (42P13); its negator is another prefix operator over the same operand.
//
//   - `commutator` (PostgreSQL's COMMUTATOR): the operator symbol over (right, left) for which
//     `a OP b` equals `b commutator a` for every a and b. The planner reads it to serve
//     `constant OP column` as `column commutator constant` — a GiST operator class listing the
//     commutator then bounds the scan. It must already be registered, unless it is this operator
//     itself (the same symbol, left equal to right); registering this operator then records it as
//     the commutator's commutator too, so only the later of a pair declares it.
//   - `negator` (PostgreSQL's NEGATOR): the operator symbol over (left, right) for which
//     `NOT (a OP b)` equals `a negator b` whenever both operands are non-NULL. Both operators must
//     return boolean, and an operator cannot be its own negator. It must already be registered;
//     registering this operator records it as the negator's negator too.
//   - `selectivity`: the estimator class of a predicate `a OP b` (default "opaque"); only an
//     operator returning boolean may declare another. It picks plans, never changes results.
//
// jed trusts the declarations: a false commutator can make an index scan miss rows.
export interface HostOperatorSpec {
  symbol: string;
  function: string;
  // The left operand type; omitted for a prefix operator.
  left?: string;
  right: string;
  // A prefix operator (left omitted).
  prefix?: boolean;
  commutator?: string;
  negator?: string;
  selectivity?: OperatorSelectivity;
}

// OperatorSelectivity is an operator's estimator selectivity class (spec/design/estimator.md §4):
// "opaque" (1/3, the default), "match" (PostgreSQL's DEFAULT_MATCH_SEL, 1/200: LIKE and the regular
// expression operators) or "matching" (DEFAULT_MATCHING_SEL, 1/100: another matching operator, such
// as containment or overlap).
export type OperatorSelectivity = "opaque" | "match" | "matching";

// Preload is what makes an entry one of jed's preloaded types (host-types.md §2.2): the catalog
// family its intrinsic functions, operators and casts name, the family's scalar (the ScalarType the
// catalog names), whether its values keep their built-in inline form (every preloaded type but uuid
// and bytea, layout-classes.md §13.7 7b item 6, 7c item 4, 7d item 4, 7f item 3, 7g item 5, 7h item
// 5, 7j item 6) rather than being host values (uuid, bytea), and, for a type that takes a typmod, its
// packing into a type reference's i32 (§13.8 item 5; format.md *Type reference*).
export type Preload = {
  family: string;
  scalar: ScalarType;
  inline?: boolean;
  typmod?: PreloadedTypmod;
};

// TypmodParts is a scalar typmod's three catalog parts — the numeric(p,s), the varchar(n) length,
// and the temporal precision / qualifier — as a column, field, or domain carries them. For an array
// type they are its element's (spec/design/array.md §13).
export interface TypmodParts {
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
}

// NO_TYPMOD_PARTS is the typmod of a use declared with none.
export const NO_TYPMOD_PARTS: TypmodParts = { decimal: null, varcharLen: null, temporal: null };

// PreloadedTypmod is a preloaded type's typmod packing (layout-classes.md §13.8 item 5): pack is the
// reference's i32 of a declaration (−1 for none), unpack its inverse, null for a value the type never
// packs (XX001 at load).
export type PreloadedTypmod = {
  pack: (tm: TypmodParts) => number;
  unpack: (v: number) => TypmodParts | null;
};

// MAX_LENGTH_TYPMOD is varchar(n)'s and char(n)'s largest n (types.md §15).
const MAX_LENGTH_TYPMOD = 10485760;

// LENGTH_TYPMOD is text's, varchar's and bpchar's packing: the length n.
const LENGTH_TYPMOD: PreloadedTypmod = {
  pack: (tm) => tm.varcharLen ?? -1,
  unpack: (v) =>
    v < 1 || v > MAX_LENGTH_TYPMOD ? null : { decimal: null, varcharLen: v, temporal: null },
};

// DECIMAL_TYPMOD is decimal's packing: p << 16 | (s & 0xFFFF), s as an i16.
const DECIMAL_TYPMOD: PreloadedTypmod = {
  pack: (tm) =>
    tm.decimal === null ? -1 : (tm.decimal.precision << 16) | (tm.decimal.scale & 0xffff) | 0,
  unpack: (v) => {
    const p = v >>> 16;
    const raw = v & 0xffff;
    const s = raw >= 0x8000 ? raw - 0x10000 : raw;
    if (v < 0 || p < 1 || p > 1000 || s < -1000 || s > 1000) return null;
    return { decimal: { precision: p, scale: s }, varcharLen: null, temporal: null };
  },
};

// PRECISION_TYPMOD is timestamp's, timestamptz's and time's packing: the fractional-second precision.
const PRECISION_TYPMOD: PreloadedTypmod = {
  pack: (tm) => tm.temporal?.precision ?? -1,
  unpack: (v) =>
    v < 0 || v > MAX_TIMESTAMP_PRECISION
      ? null
      : { decimal: null, varcharLen: null, temporal: { fields: 0, precision: v } },
};

// INTERVAL_NO_PRECISION is the low half of interval's typmod when it has no precision.
const INTERVAL_NO_PRECISION = 0xffff;

// INTERVAL_TYPMOD is interval's packing: fields << 16 | precision, the fields its datetime_units.toml
// qualifier code (0 for none) and 0xFFFF for no precision; neither is −1.
const INTERVAL_TYPMOD: PreloadedTypmod = {
  pack: (tm) => {
    const t = tm.temporal;
    if (t === null) return -1;
    const prec = t.precision ?? INTERVAL_NO_PRECISION;
    if (t.fields === 0 && prec === INTERVAL_NO_PRECISION) return -1;
    return (t.fields << 16) | prec | 0;
  },
  unpack: (v) => {
    if (v < 0) return null;
    const fields = v >>> 16;
    const prec = v & 0xffff;
    if (fields > 0xff) return null;
    if (prec !== INTERVAL_NO_PRECISION && prec > MAX_TIMESTAMP_PRECISION) return null;
    if (fields === 0 && prec === INTERVAL_NO_PRECISION) return null;
    if (fields !== 0) {
      const q = INTERVAL_QUALIFIERS.find((x) => x.code === fields);
      if (q === undefined || (prec !== INTERVAL_NO_PRECISION && q.least !== "second")) return null;
    }
    return {
      decimal: null,
      varcharLen: null,
      temporal: { fields, precision: prec === INTERVAL_NO_PRECISION ? null : prec },
    };
  },
};

// preloadedDirFlags is a preloaded type's type-directory flags from its scalars.toml rules
// (layout-classes.md §13.8 item 3): bits 0–2 for a custom equality, order and key, bits 3–4 for no
// equality and no order.
function preloadedDirFlags(s: ScalarType): number {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  let f = 0;
  if (row.equality === RULE_CUSTOM) f |= 0x01;
  if (row.order === RULE_CUSTOM) f |= 0x02;
  if (row.key === RULE_CUSTOM) f |= 0x04;
  if (row.equality === RULE_NONE) f |= 0x08;
  if (row.order === RULE_NONE) f |= 0x10;
  return f;
}

// HostTypeEntry is a registered host type, or a placeholder for a persisted identity the environment
// does not provide (`unavailable` non-empty, no input/output). A placeholder carries the layout its
// descriptor records, so the bytes stay readable (host-types.md §8, §9). A preloaded type (uuid) is an
// entry too, entered by the engine before any host registration (host-types.md §2.2).
export class HostTypeEntry {
  readonly name: string;
  readonly componentId: string;
  readonly version: number;
  readonly input: HostTypeInput | null;
  readonly output: HostTypeOutput | null;
  // The type's GiST opclass, or null. Set by registerGistOpclass on the builder's own entry; build()
  // copies entries, so an Environment built earlier never sees it.
  gist: HostGistEntry | null;
  // The reason the type cannot be used ("" for a registered type).
  readonly unavailable: string;
  // The layout class as its descriptor byte (host-types.md §8) and, for bytes(n), its width.
  readonly classCode: number;
  readonly width: number;
  // A placeholder's recorded descriptor bit 6; a registered entry answers from gist (ownGist).
  readonly gistFlag: boolean;
  // An integer class's input and output (null for another class or a placeholder).
  readonly intInput: HostIntInput | null;
  readonly intOutput: HostIntOutput | null;
  // The bool class's input and output (null for another class or a placeholder).
  readonly boolInput: HostBoolInput | null;
  readonly boolOutput: HostBoolOutput | null;
  // A preloaded float's input and output (layout-classes.md §13.7 7f; null otherwise): no host type
  // claims a float class, so they have no API type. An f32's value is carried as the number of its
  // binary32 value.
  readonly floatInput: ((text: string) => number) | null;
  readonly floatOutput: ((v: number) => string) | null;
  // The input and output of a preloaded type whose inline value is a string (layout-classes.md §13.7
  // 7g, 7j; null otherwise): text, bpchar, json and jsonpath. Their values stay inline ({kind:
  // "text"}, {kind: "bpchar"}, {kind: "json"}, {kind: "jsonpath"}), never bodies like bytea's (the
  // same class), so they have no API type.
  readonly stringInput: ((text: string) => string) | null;
  readonly stringOutput: ((v: string) => string) | null;
  // The preloaded jsonb's input and output (layout-classes.md §13.7 7j; null otherwise): its values
  // stay inline ({kind: "jsonb"}), and no host type claims the class, so they have no API type.
  readonly jsonbInput: ((text: string) => JsonNode) | null;
  readonly jsonbOutput: ((v: JsonNode) => string) | null;
  // The preloaded decimal's and interval's input and output (layout-classes.md §13.7 7h; null
  // otherwise): their values stay inline ({kind: "decimal"}, {kind: "interval"}), and no host type
  // claims either class, so they have no API type.
  readonly decimalInput: ((text: string) => Decimal) | null;
  readonly decimalOutput: ((v: Decimal) => string) | null;
  readonly intervalInput: ((text: string) => Interval) | null;
  readonly intervalOutput: ((v: Interval) => string) | null;
  // widthOfTypmod is the type's rule from a declared typmod to the stored width of a table column's
  // slot (layout-classes.md §14 item 11; §13.7 7h item 2): 0 keeps the class's variable-width codec.
  // Read once per column when its stored type is built (catalog.ts storeColType), never per value.
  // Only the preloaded decimal has one; null for every other type.
  readonly widthOfTypmod: WidthOfTypmod | null;
  // The class, whether it is an integer class, whether it is the bool class, and the built-in scalar
  // whose byte rules a column of this type takes (host-types.md §8): i16/i32/i64 for the integer
  // classes, boolean for bool, uuid for bytes(n) (its width read from the entry wherever a width is
  // taken), bytea for varbytes.
  readonly cls: LayoutClass;
  readonly isInt: boolean;
  readonly isBool: boolean;
  readonly carrier: ScalarType;
  // Whether this is one of jed's preloaded types (false for a host-registered type or a
  // placeholder), the catalog family its intrinsics name ("" otherwise, which the catalog never
  // names), and that family's scalar (null otherwise) — host-types.md §2.2.
  readonly isPreloaded: boolean;
  readonly family: string;
  readonly scalar: ScalarType | null;
  // A preloaded type's type-directory flags, its scalars.toml rules (layout-classes.md §13.8 item 3);
  // 0 for any other entry. typmodPacking is its typmod packing into a type reference's i32 (item 5),
  // null for a type that takes no typmod.
  readonly dirFlags: number;
  readonly typmodPacking: PreloadedTypmod | null;
  // inline marks a preloaded type whose values keep their built-in inline form (every preloaded type
  // but uuid and bytea, layout-classes.md §13.7 7b item 6, 7c item 4, 7d item 4, 7f item 3, 7g item
  // 5, 7h item 5, 7j item 6): a value is never a host value, and the type's catalog binding is a scalar Type carrying this entry (types.ts scalarT), which every
  // scalar reader reads as the scalar it is. The type is never on the host-type path (kind "host").
  readonly inline: boolean;
  // How the type compares (host-types.md §2.3), as its descriptor's flags bits 0–4 record it, and a
  // registered custom-key type's key (null otherwise, and on a placeholder, which never compares).
  // customKey and comparable are the kind's two questions, answered once here.
  readonly kind: number;
  readonly key: HostTypeKey | null;
  readonly customKey: boolean;
  readonly comparable: boolean;
  // PostgreSQL's typcategory and typispreferred (host-types.md §2.4): "U" and false unless the
  // registration sets them; a preloaded type takes its scalars.toml pair.
  readonly category: string;
  readonly preferred: boolean;
  // The type's type modifier (host-types.md §2.5): typmodIn, typmodOut and, by class, typmodApply or
  // intTypmodApply; null when it takes none (and on a placeholder).
  readonly typmodIn: HostTypmodIn | null;
  readonly typmodOut: HostTypmodOut | null;
  readonly typmodApply: HostTypmodApply | null;
  readonly intTypmodApply: HostIntTypmodApply | null;
  // classRule is the type's class rule (HostTypmodSpec.classOf, layout-classes.md §13.7 7i): the class
  // a use with a typmod stores in. null when every use takes the registered class (and on a
  // placeholder, which carries the class its descriptor records).
  readonly classRule: HostClassOf | null;

  constructor(
    name: string,
    componentId: string,
    version: number,
    input: HostTypeInput | null,
    output: HostTypeOutput | null,
    gist: HostGistEntry | null,
    unavailable: string,
    layout: HostLayout = VARBYTES_LAYOUT,
    intInput: HostIntInput | null = null,
    intOutput: HostIntOutput | null = null,
    preload: Preload | null = null,
    key: HostTypeKey | null = null,
    category = "U",
    preferred = false,
    typmod: HostEntryTypmod | null = null,
    boolIO: HostBoolIO | null = null,
    floatIO: PreloadedFloatIO | null = null,
    stringIO: PreloadedStringIO | null = null,
    decimalIO: PreloadedDecimalIO | null = null,
    intervalIO: PreloadedIntervalIO | null = null,
    widthOfTypmod: WidthOfTypmod | null = null,
    jsonbIO: PreloadedJsonbIO | null = null,
  ) {
    this.name = name;
    this.componentId = componentId;
    this.version = version;
    this.input = input;
    this.output = output;
    this.gist = gist;
    this.unavailable = unavailable;
    this.classCode = layout.classCode;
    this.width = layout.width;
    this.gistFlag = layout.gist;
    this.intInput = intInput;
    this.intOutput = intOutput;
    this.boolInput = boolIO?.input ?? null;
    this.boolOutput = boolIO?.output ?? null;
    this.floatInput = floatIO?.input ?? null;
    this.floatOutput = floatIO?.output ?? null;
    this.stringInput = stringIO?.input ?? null;
    this.stringOutput = stringIO?.output ?? null;
    this.decimalInput = decimalIO?.input ?? null;
    this.decimalOutput = decimalIO?.output ?? null;
    this.intervalInput = intervalIO?.input ?? null;
    this.intervalOutput = intervalIO?.output ?? null;
    this.widthOfTypmod = widthOfTypmod;
    this.jsonbInput = jsonbIO?.input ?? null;
    this.jsonbOutput = jsonbIO?.output ?? null;
    this.cls = HOST_CLASS_OF_CODE.get(layout.classCode) ?? "varbytes";
    this.isInt = this.cls === "int16" || this.cls === "int32" || this.cls === "int64";
    this.isBool = this.cls === "bool";
    this.carrier = CARRIER[this.cls] ?? "bytea";
    this.isPreloaded = preload !== null;
    this.family = preload?.family ?? "";
    this.scalar = preload?.scalar ?? null;
    this.dirFlags = preload === null ? 0 : preloadedDirFlags(preload.scalar);
    this.typmodPacking = preload?.typmod ?? null;
    this.inline = preload?.inline === true;
    this.kind = layout.kind;
    this.key = key;
    this.customKey = layout.kind === HOST_KIND_CUSTOM_KEY;
    this.comparable = layout.kind !== HOST_KIND_NOT_COMPARABLE;
    this.category = category;
    this.preferred = preferred;
    this.typmodIn = typmod?.in ?? null;
    this.typmodOut = typmod?.out ?? null;
    this.typmodApply = typmod?.apply ?? null;
    this.intTypmodApply = typmod?.intApply ?? null;
    this.classRule = typmod?.classOf ?? null;
  }

  // hasTypmod reports a type that registers a type modifier (host-types.md §2.5).
  hasTypmod(): boolean {
    return this.typmodIn !== null;
  }

  // entryTypmod is the registration's type modifier as the constructor takes it, or null.
  entryTypmod(): HostEntryTypmod | null {
    if (this.typmodIn === null || this.typmodOut === null) return null;
    return {
      in: this.typmodIn,
      out: this.typmodOut,
      apply: this.typmodApply,
      intApply: this.intTypmodApply,
      classOf: this.classRule,
    };
  }

  // useClass is the layout (class code and bytes width) a use of the type declared with typmod tm
  // stores in (layout-classes.md §13.7 7i): its class rule's for a use with a typmod, the registered
  // class otherwise. null when the rule names a class of another value form than the registered
  // class's (item 2) — int16, int32 or int64 for an integer type, bytes(n) with 1 ≤ n ≤ 255 or
  // varbytes for a bytes type — or no class at all.
  useClass(tm: number | null): { classCode: number; width: number } | null {
    if (tm === null || this.classRule === null) {
      return { classCode: this.classCode, width: this.width };
    }
    const c = this.classRule(tm);
    if (typeof c !== "string") return null;
    if (this.isInt) {
      if (c === "int16" || c === "int32" || c === "int64") {
        return { classCode: HOST_CLASS_CODE.get(c)!, width: 0 };
      }
      return null;
    }
    if (this.cls !== "bytes" && this.cls !== "varbytes") return null;
    if (c === "varbytes") return { classCode: VARBYTES_CODE, width: 0 };
    const m = /^bytes\(([0-9]+)\)$/.exec(c);
    if (m === null) return null;
    const n = Number(m[1]);
    if (n < 1 || n > 255) return null;
    return { classCode: HOST_CLASS_CODE.get("bytes")!, width: n };
  }

  // checkClassRule is the 22023 of a class rule naming a class outside the registered class's value
  // form for typmod tm (layout-classes.md §13.7 7i item 2), raised where the typmod is resolved.
  checkClassRule(tm: number): void {
    if (this.useClass(tm) !== null) return;
    const c = this.classRule!(tm);
    throw engineError(
      "invalid_parameter_value",
      `class rule for type ${this.name} returned class ${typeof c === "string" ? c : "none"}`,
    );
  }

  // preloaded reports one of jed's own types entered through the host-type path (host-types.md
  // §2.2): a built-in name, persisted in the type directory with an empty component, never a host
  // value at the API.
  preloaded(): boolean {
    return this.isPreloaded;
  }

  // typmodOf is the reference typmod of a preloaded type's use declared with tm (layout-classes.md
  // §13.8 item 5): −1 for a type that takes none.
  typmodOf(tm: TypmodParts): number {
    return this.typmodPacking === null ? -1 : this.typmodPacking.pack(tm);
  }

  // clone copies the registration (the GiST opclass is re-pointed by the caller).
  clone(): HostTypeEntry {
    return new HostTypeEntry(
      this.name,
      this.componentId,
      this.version,
      this.input,
      this.output,
      this.gist,
      this.unavailable,
      this.layout(),
      this.intInput,
      this.intOutput,
      this.preloaded()
        ? {
            family: this.family,
            scalar: this.scalar!,
            inline: this.inline,
            ...(this.typmodPacking !== null ? { typmod: this.typmodPacking } : {}),
          }
        : null,
      this.key,
      this.category,
      this.preferred,
      this.entryTypmod(),
      this.boolInput === null || this.boolOutput === null
        ? null
        : { input: this.boolInput, output: this.boolOutput },
      this.floatInput === null || this.floatOutput === null
        ? null
        : { input: this.floatInput, output: this.floatOutput },
      this.stringInput === null || this.stringOutput === null
        ? null
        : { input: this.stringInput, output: this.stringOutput },
      this.decimalInput === null || this.decimalOutput === null
        ? null
        : { input: this.decimalInput, output: this.decimalOutput },
      this.intervalInput === null || this.intervalOutput === null
        ? null
        : { input: this.intervalInput, output: this.intervalOutput },
      this.widthOfTypmod,
      this.jsonbInput === null || this.jsonbOutput === null
        ? null
        : { input: this.jsonbInput, output: this.jsonbOutput },
    );
  }

  // ownGist reports whether the type registers its own GiST opclass: the descriptor's flags bit 6.
  ownGist(): boolean {
    return this.gist !== null || this.gistFlag;
  }

  // layout is the entry's recorded layout (its descriptor's class, width and GiST flag).
  layout(): HostLayout {
    return { classCode: this.classCode, width: this.width, gist: this.ownGist(), kind: this.kind };
  }

  // keyOf is a custom-key type's key of body (host-types.md §2.3); a placeholder (an unavailable
  // type, §9) has no key code and raises its XX002.
  keyOf(body: Uint8Array): Uint8Array {
    if (this.key === null) throw this.unavailableErr();
    return this.key(body);
  }

  // gistScalar reports whether the scalar `=` GiST opclass serves a column of this type: the type
  // registers no opclass of its own and its class has a constant key width (int*, bool, bytes(n);
  // host-types.md §4, gist.md §6).
  gistScalar(): boolean {
    return layoutGistScalar(this.layout());
  }

  // bytesWidth is a bytes(n) type's n, 0 for every other class.
  bytesWidth(): number {
    return this.cls === "bytes" ? this.width : 0;
  }

  // keyWidth is the class's constant key width: 2/4/8 for an integer class, 1 for bool, n for
  // bytes(n), 0 for varbytes.
  keyWidth(): number {
    switch (this.cls) {
      case "bool":
        return 1;
      case "int16":
        return 2;
      case "int32":
        return 4;
      case "int64":
        return 8;
      case "bytes":
        return this.width;
      default:
        return 0;
    }
  }

  // outOfRange is the 22003 of an integer the type's class cannot hold (checkInt).
  outOfRange(): EngineError {
    return engineError("numeric_value_out_of_range", `value out of range for type ${this.name}`);
  }

  // checkInt is the 22003 of an integer outside an integer class's range (host-types.md §2.1).
  checkInt(n: bigint): void {
    let ok: boolean;
    switch (this.cls) {
      case "int16":
        ok = n >= -32768n && n <= 32767n;
        break;
      case "int32":
        ok = n >= -2147483648n && n <= 2147483647n;
        break;
      default:
        ok = n >= -9223372036854775808n && n <= 9223372036854775807n;
    }
    if (!ok) throw this.outOfRange();
  }

  // checkBytes is the 22000 of a bytes(n) value that is not n bytes long (host-types.md §2.1).
  checkBytes(m: number): void {
    if (this.cls === "bytes" && m !== this.width) {
      throw engineError(
        "data_exception",
        `a value of host type ${this.name} must be ${this.width} bytes, not ${m}`,
      );
    }
  }

  // unavailableErr is the XX002 a statement touching an unavailable host type raises (§9).
  unavailableErr(): EngineError {
    return engineError(
      "collation_version_mismatch",
      `type ${JSON.stringify(this.name)} is not available: ${this.unavailable}`,
    );
  }
}

// HostBoolIO is a bool-class type's input and output as an entry holds them.
export type HostBoolIO = { input: HostBoolInput; output: HostBoolOutput };

// HostEntryTypmod is a registered type's type modifier as an entry holds it: one of apply (a bytes
// class) and intApply (an integer class).
export type HostEntryTypmod = {
  in: HostTypmodIn;
  out: HostTypmodOut;
  apply: HostTypmodApply | null;
  intApply: HostIntTypmodApply | null;
  classOf?: HostClassOf | null;
};

const CARRIER: Partial<Record<LayoutClass, ScalarType>> = {
  int16: "i16",
  int32: "i32",
  int64: "i64",
  bool: "boolean",
  bytes: "uuid",
  varbytes: "bytea",
};

// UUID_LAYOUT_ROW is uuid's scalars.toml row, whose category and preferred flag the preloaded type
// takes (host-types.md §2.4).
const UUID_LAYOUT_ROW = SCALAR_LAYOUTS.find((r) => r.id === "uuid")!;

// UUID_HOST is the preloaded `uuid` (layout-classes.md §13.2, host-types.md §2.2): class bytes(16)
// from its scalars.toml row, uuid_in and uuid_out as its input and output (its input raises its own
// 22P02 text). It is never in a registry: SQL finds it by name before the registered types
// (hostTypeNamed), and its values carry this one entry.
export const UUID_HOST: HostTypeEntry = new HostTypeEntry(
  "uuid",
  "jed",
  0,
  (text: string): Uint8Array => {
    const r = parseUuid(text);
    if ("error" in r) {
      throw engineError(
        "invalid_text_representation",
        "invalid input syntax for type uuid: " + r.error,
      );
    }
    return r.bytes;
  },
  renderUuid,
  null,
  "",
  { classCode: HOST_CLASS_CODE.get("bytes")!, width: 16, gist: false, kind: 0 },
  null,
  null,
  { family: "uuid", scalar: "uuid" },
  null,
  UUID_LAYOUT_ROW.category,
  UUID_LAYOUT_ROW.preferred,
);

// UUID_RT is uuid's resolved type: the preloaded host type.
export const UUID_RT: ResolvedType = { kind: "host", t: UUID_HOST };

// BYTEA_LAYOUT_ROW is bytea's scalars.toml row, whose category and preferred flag the preloaded type
// takes (host-types.md §2.4).
const BYTEA_LAYOUT_ROW = SCALAR_LAYOUTS.find((r) => r.id === "bytea")!;

// BYTEA_HOST is the preloaded `bytea` (layout-classes.md §13.7, host-types.md §2.2): class varbytes
// from its scalars.toml row, byteain and byteaout (types.md §13) as its input and output (its input
// raises its own 22P02 texts). It is entered after uuid and, like it, is never in a registry.
export const BYTEA_HOST: HostTypeEntry = new HostTypeEntry(
  "bytea",
  "jed",
  0,
  decodeByteaLiteral,
  renderByteaHex,
  null,
  "",
  { classCode: HOST_CLASS_CODE.get("varbytes")!, width: 0, gist: false, kind: 0 },
  null,
  null,
  { family: "bytea", scalar: "bytea" },
  null,
  BYTEA_LAYOUT_ROW.category,
  BYTEA_LAYOUT_ROW.preferred,
);

// BYTEA_RT is bytea's resolved type: the preloaded host type.
export const BYTEA_RT: ResolvedType = { kind: "host", t: BYTEA_HOST };

// intInputHook is the integers' text input, parseIntLiteral (set by kernels.ts, which owns it and
// imports this module).
let intInputHook: ((text: string, ty: ScalarType) => bigint) | null = null;

export function setIntInputHook(f: (text: string, ty: ScalarType) => bigint): void {
  intInputHook = f;
}

// timestamptzInputHook is timestamptz_in in UTC, parseTimestamptz with an offset-less input read at
// +00 (set by timezone.ts, which owns it and imports, through format.ts, this module).
let timestamptzInputHook: ((text: string) => bigint) | null = null;

export function setTimestamptzInputHook(f: (text: string) => bigint): void {
  timestamptzInputHook = f;
}

// preloadedInlineType builds a preloaded type of an integer class whose values stay inline (an
// integer, a temporal type: layout-classes.md §13.7 7b, 7c): its class, category and preferred flag
// from its scalars.toml row, input and output as its I/O. Its entry is type-level only: the catalog
// binding, the registry's names, persistence by stable code.
function preloadedInlineType(
  s: ScalarType,
  family: string,
  input: HostIntInput,
  output: HostIntOutput,
  typmod: PreloadedTypmod | null = null,
): HostTypeEntry {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  return new HostTypeEntry(
    s,
    "jed",
    0,
    null,
    null,
    null,
    "",
    { classCode: HOST_CLASS_CODE.get(row.class)!, width: row.param, gist: false, kind: 0 },
    input,
    output,
    { family, scalar: s, inline: true, ...(typmod !== null ? { typmod } : {}) },
    null,
    row.category,
    row.preferred,
  );
}

// preloadedIntType builds a preloaded integer (layout-classes.md §13.7 7b): int2in/int4in/int8in
// (parseIntLiteral: types.md §5's 22P02 and 22003) and int2out/int4out/int8out (the decimal digits)
// as its input and output.
function preloadedIntType(s: "i16" | "i32" | "i64"): HostTypeEntry {
  return preloadedInlineType(
    s,
    "integer",
    (text: string): bigint => intInputHook!(text, s),
    (v: bigint): string => v.toString(),
  );
}

// I16_HOST, I32_HOST and I64_HOST are the preloaded integers (layout-classes.md §13.7 7b,
// host-types.md §2.2), entered third to fifth after uuid and bytea, of classes int16, int32 and
// int64, persisted as stable type codes 1, 2 and 3. Their values stay inline ({kind: "int"}), so no
// value carries one, and their resolved type stays the intrinsic integer type.
export const I16_HOST: HostTypeEntry = preloadedIntType("i16");
export const I32_HOST: HostTypeEntry = preloadedIntType("i32");
export const I64_HOST: HostTypeEntry = preloadedIntType("i64");

// DATE_HOST, TIME_HOST, TIMESTAMP_HOST and TIMESTAMPTZ_HOST are the preloaded temporal types
// (layout-classes.md §13.7 7c, host-types.md §2.2), entered sixth to ninth: date of class int32,
// time, timestamp and timestamptz of class int64, persisted as stable type codes 16, 24, 9 and 10.
// Their input and output are the existing literal parsing and canonical rendering (date_in/date_out,
// time_in/time_out, timestamp_in/timestamp_out, timestamptz_in/timestamptz_out: date.md §2–§3,
// time.md §2–§3, timestamp.md §3–§4), with their 22007/22008 texts; timestamptz's, which read and
// render an instant relative to a zone, are taken in UTC (renderTimestamptz's canonical +00). None
// reads the clock-relative specials. Like the integers' their values stay inline ({kind: "date"},
// {kind: "time"}, {kind: "timestamp"}, {kind: "timestamptz"}), so the entries are type-level only:
// the session-zone input and rendering, the specials and every cast stay the intrinsic ones (7c
// item 3).
export const DATE_HOST: HostTypeEntry = preloadedInlineType("date", "date", parseDate, renderDate);
export const TIME_HOST: HostTypeEntry = preloadedInlineType(
  "time",
  "time",
  parseTime,
  renderTime,
  PRECISION_TYPMOD,
);
export const TIMESTAMP_HOST: HostTypeEntry = preloadedInlineType(
  "timestamp",
  "timestamp",
  parseTimestamp,
  renderTimestamp,
  PRECISION_TYPMOD,
);
export const TIMESTAMPTZ_HOST: HostTypeEntry = preloadedInlineType(
  "timestamptz",
  "timestamptz",
  (text: string): bigint => timestamptzInputHook!(text),
  renderTimestamptz,
  PRECISION_TYPMOD,
);

// boolInputHook is boolean's text input, parseBoolLiteral (set by kernels.ts, which owns it and
// imports this module).
let boolInputHook: ((text: string) => boolean) | null = null;

export function setBoolInputHook(f: (text: string) => boolean): void {
  boolInputHook = f;
}

// BOOLEAN_LAYOUT_ROW is boolean's scalars.toml row, whose class, category and preferred flag the
// preloaded type takes (host-types.md §2.4).
const BOOLEAN_LAYOUT_ROW = SCALAR_LAYOUTS.find((r) => r.id === "boolean")!;

// BOOL_HOST is the preloaded `boolean` (layout-classes.md §13.7 7d, host-types.md §2.2), entered
// tenth: class bool from its scalars.toml row, persisted as stable type code 5, boolin
// (parseBoolLiteral: PostgreSQL's literal forms, 22P02) and boolout (`t` and `f`) as its input and
// output. Like the integers' its values stay inline ({kind: "bool"}), so the entry is type-level
// only: three-valued logic, the connectives and every cast stay intrinsic.
export const BOOL_HOST: HostTypeEntry = new HostTypeEntry(
  "boolean",
  "jed",
  0,
  null,
  null,
  null,
  "",
  {
    classCode: HOST_CLASS_CODE.get(BOOLEAN_LAYOUT_ROW.class)!,
    width: BOOLEAN_LAYOUT_ROW.param,
    gist: false,
    kind: 0,
  },
  null,
  null,
  { family: "boolean", scalar: "boolean", inline: true },
  null,
  BOOLEAN_LAYOUT_ROW.category,
  BOOLEAN_LAYOUT_ROW.preferred,
  null,
  { input: (text: string): boolean => boolInputHook!(text), output: (v) => (v ? "t" : "f") },
);

// floatInputHook is the floats' text input, parseFloatLiteral (set by kernels.ts, which owns it and
// imports this module); floatOutputHook is their output, renderFloatPg (set by value.ts, likewise).
let floatInputHook: ((text: string, ty: ScalarType) => number) | null = null;
let floatOutputHook: ((v: number, is32: boolean) => string) | null = null;

export function setFloatInputHook(f: (text: string, ty: ScalarType) => number): void {
  floatInputHook = f;
}

export function setFloatOutputHook(f: (v: number, is32: boolean) => string): void {
  floatOutputHook = f;
}

// PreloadedFloatIO is a preloaded float's input and output (HostTypeEntry.floatInput, floatOutput).
type PreloadedFloatIO = { input: (text: string) => number; output: (v: number) => string };

// preloadedFloatType builds a preloaded float (layout-classes.md §13.7 7f): its class, category and
// preferred flag from its scalars.toml row, float4in/float8in (parseFloatLiteral: float.md §4's
// spellings, with its 22P02 and 22003 texts) and float4out/float8out (renderFloatPg: the shortest
// round trip, float.md §9) as its input and output.
function preloadedFloatType(s: "f32" | "f64"): HostTypeEntry {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  return new HostTypeEntry(
    s,
    "jed",
    0,
    null,
    null,
    null,
    "",
    { classCode: HOST_CLASS_CODE.get(row.class)!, width: row.param, gist: false, kind: 0 },
    null,
    null,
    { family: "float", scalar: s, inline: true },
    null,
    row.category,
    row.preferred,
    null,
    null,
    {
      input: (text: string): number => floatInputHook!(text, s),
      output: (v: number): string => floatOutputHook!(v, s === "f32"),
    },
  );
}

// F32_HOST and F64_HOST are the preloaded floats (layout-classes.md §13.7 7f, host-types.md §2.2),
// entered eleventh and twelfth, of classes float32 and float64 (category N, f64 preferred),
// persisted as stable type codes 13 and 12. Like the integers' their values stay inline ({kind:
// "f32"}, {kind: "f64"}), so the entries are type-level only: no engine path calls this input or
// output, and the arithmetic, casts, promotion, aggregates, functions and renderings stay intrinsic
// (7f item 2). No host may claim a float class (float32 and float64 stay `host = false`).
export const F32_HOST: HostTypeEntry = preloadedFloatType("f32");
export const F64_HOST: HostTypeEntry = preloadedFloatType("f64");

// stringInputHook is the string types' text check, checkTextEncoding (set by kernels.ts, which imports
// lexer.ts, its owner, and this module; host_type.ts importing lexer.ts would close an import cycle).
let stringInputHook: ((text: string) => void) | null = null;

export function setStringInputHook(f: (text: string) => void): void {
  stringInputHook = f;
}

// PreloadedStringIO is a preloaded string type's input and output (HostTypeEntry.stringInput,
// stringOutput).
type PreloadedStringIO = { input: (text: string) => string; output: (v: string) => string };

// preloadedStringType builds a preloaded string type (layout-classes.md §13.7 7g): its class,
// category and preferred flag from its scalars.toml row, textin/bpcharin (checkTextEncoding: valid
// UTF-8 without NUL, else 22021 naming the bad sequence, the text kept as written) and
// textout/bpcharout (the text itself) as its input and output. bpchar's padding is its length
// typmod's (bpchar.md §3), which stays intrinsic like varchar(n)'s (7g item 3): the type-level input
// of an unbounded bpchar keeps the text as written.
function preloadedStringType(s: "text" | "bpchar"): HostTypeEntry {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  return new HostTypeEntry(
    s,
    "jed",
    0,
    null,
    null,
    null,
    "",
    { classCode: HOST_CLASS_CODE.get(row.class)!, width: row.param, gist: false, kind: 0 },
    null,
    null,
    { family: s, scalar: s, inline: true, typmod: LENGTH_TYPMOD },
    null,
    row.category,
    row.preferred,
    null,
    null,
    null,
    {
      input: (text: string): string => {
        stringInputHook!(text);
        return text;
      },
      output: (v: string): string => v,
    },
  );
}

// TEXT_HOST and BPCHAR_HOST are the preloaded string types (layout-classes.md §13.7 7g,
// host-types.md §2.2), entered thirteenth and fourteenth, both of class varbytes (category S, text
// preferred), persisted as stable type codes 4 and 23. varchar(n) is text with a length typmod, not
// a type of its own. Like the integers' their values stay inline ({kind: "text"}, {kind: "bpchar"}),
// never held as bodies like bytea's (the same class), so the entries are type-level only: no engine
// path calls this input or output, and collation, bpchar's key and padding, the varchar(n) check,
// pattern matching and every string function, operator and cast stay intrinsic (7g item 3).
export const TEXT_HOST: HostTypeEntry = preloadedStringType("text");
export const BPCHAR_HOST: HostTypeEntry = preloadedStringType("bpchar");

// decimalInputHook is numeric_in with no typmod, parseDecimalLiteral plus the unconstrained value caps
// (Decimal.checkCap), and intervalInputHook and intervalOutputHook are interval_in with no typmod and
// interval_out, parseInterval and renderInterval (set by kernels.ts, which imports their owners and
// this module; host_type.ts importing interval.ts would evaluate timezone.ts, which sets a hook here,
// before this module).
let decimalInputHook: ((text: string) => Decimal) | null = null;
let intervalInputHook: ((text: string) => Interval) | null = null;
let intervalOutputHook: ((v: Interval) => string) | null = null;

export function setDecimalIntervalHooks(
  decimalInput: (text: string) => Decimal,
  intervalInput: (text: string) => Interval,
  intervalOutput: (v: Interval) => string,
): void {
  decimalInputHook = decimalInput;
  intervalInputHook = intervalInput;
  intervalOutputHook = intervalOutput;
}

// PreloadedDecimalIO and PreloadedIntervalIO are the preloaded decimal's and interval's input and
// output (HostTypeEntry.decimalInput, decimalOutput, intervalInput, intervalOutput).
type PreloadedDecimalIO = { input: (text: string) => Decimal; output: (v: Decimal) => string };
type PreloadedIntervalIO = { input: (text: string) => Interval; output: (v: Interval) => string };

// WidthOfTypmod is a type's rule from a declared typmod to a table column's stored slot width
// (HostTypeEntry.widthOfTypmod): 0 keeps the class's variable-width codec.
export type WidthOfTypmod = (tm: Typmod) => 0 | 2 | 4 | 8 | 16;

// decimalWidthOfTypmod is decimal's rule from typmod to stored width (layout-classes.md §13.7 7h
// item 2; decimal.md §6a): a numeric(p,s) table column takes a 2-byte slot for p <= 4, 4 for p <= 9,
// 8 for p <= 18 and 16 for p <= 38 (format.md "Fixed-width column slot"; v61 for 16); a wider
// precision or an unconstrained numeric keeps the variable-width codec (0). The class is decimal at
// every width (§14 item 10).
function decimalWidthOfTypmod(tm: Typmod): 0 | 2 | 4 | 8 | 16 {
  if (tm.decimal === null) return 0;
  const p = tm.decimal.precision;
  if (p < 1 || p > 38) return 0;
  return p <= 4 ? 2 : p <= 9 ? 4 : p <= 18 ? 8 : 16;
}

// preloadedDecimalIntervalType builds the preloaded decimal or interval (layout-classes.md §13.7
// 7h): its class, category and preferred flag from its scalars.toml row (decimal category N, not
// preferred; interval category T, preferred). decimal's input is numeric_in (decimal.md §6's
// spellings and 22P02 texts, with the value caps of an unconstrained numeric, 22003) and its output
// numeric_out (the value at its display scale); interval's are interval_in (interval.md §3's
// PostgreSQL subset with its 22007 and 22008 texts) and interval_out (IntervalStyle postgres). The
// type-level input takes no typmod: a numeric(p,s) or an interval qualifier or precision stays the
// typmod's, intrinsic (7h item 3). decimal's entry carries its typmod-to-width rule (7h item 2).
function preloadedDecimalIntervalType(s: "decimal" | "interval"): HostTypeEntry {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  const dec = s === "decimal";
  return new HostTypeEntry(
    s,
    "jed",
    0,
    null,
    null,
    null,
    "",
    { classCode: HOST_CLASS_CODE.get(row.class)!, width: row.param, gist: false, kind: 0 },
    null,
    null,
    { family: s, scalar: s, inline: true, typmod: dec ? DECIMAL_TYPMOD : INTERVAL_TYPMOD },
    null,
    row.category,
    row.preferred,
    null,
    null,
    null,
    null,
    dec
      ? {
          input: (text: string): Decimal => decimalInputHook!(text),
          output: (v: Decimal): string => v.render(),
        }
      : null,
    dec
      ? null
      : {
          input: (text: string): Interval => intervalInputHook!(text),
          output: (v: Interval): string => intervalOutputHook!(v),
        },
    dec ? decimalWidthOfTypmod : null,
  );
}

// DECIMAL_HOST and INTERVAL_HOST are the preloaded decimal and interval (layout-classes.md §13.7 7h,
// host-types.md §2.2), entered fifteenth and sixteenth, of classes decimal and interval, persisted
// as stable type codes 6 and 11 (numeric and dec name decimal). Like the integers' their values stay
// inline ({kind: "decimal"}, {kind: "interval"}), so the entries are type-level only: no engine path
// calls this input or output, and the arithmetic, casts, promotion, aggregates, functions and
// renderings stay intrinsic. No host may claim either class (decimal and interval stay
// `host = false`).
export const DECIMAL_HOST: HostTypeEntry = preloadedDecimalIntervalType("decimal");
export const INTERVAL_HOST: HostTypeEntry = preloadedDecimalIntervalType("interval");

// jsonInputHook, jsonbInputHook, jsonbOutputHook and jsonpathInputHook are json_in (validateJson: the
// well-formedness check, the text kept verbatim), jsonb_in and jsonb_out (jsonbIn, jsonbOut) and
// jsonpath_in (the jsonpath compiler and its canonical render), set by kernels.ts, which imports
// their owners and this module (jsonpath.ts imports kernels.ts, so host_type.ts importing it would
// close an import cycle).
let jsonInputHook: ((text: string) => void) | null = null;
let jsonbInputHook: ((text: string) => JsonNode) | null = null;
let jsonbOutputHook: ((v: JsonNode) => string) | null = null;
let jsonpathInputHook: ((text: string) => string) | null = null;

export function setJsonHooks(
  jsonInput: (text: string) => void,
  jsonbInput: (text: string) => JsonNode,
  jsonbOutput: (v: JsonNode) => string,
  jsonpathInput: (text: string) => string,
): void {
  jsonInputHook = jsonInput;
  jsonbInputHook = jsonbInput;
  jsonbOutputHook = jsonbOutput;
  jsonpathInputHook = jsonpathInput;
}

// PreloadedJsonbIO is the preloaded jsonb's input and output (HostTypeEntry.jsonbInput,
// jsonbOutput).
type PreloadedJsonbIO = { input: (text: string) => JsonNode; output: (v: JsonNode) => string };

// preloadedJsonType builds a preloaded json type (layout-classes.md §13.7 7j): its class, category
// and preferred flag from its scalars.toml row (each of category U, not preferred), and its
// comparability from the row's rules: json and jsonpath, whose equality and order are `none`, are not
// comparable (§13.3 item 4, 7j item 3), jsonb compares by its class. json's input is json_in (the
// well-formedness check with its 22P02 and 54001 texts, the text kept verbatim, json.md §4, §6.2,
// §6.4), its output the text; jsonb's are jsonb_in (the canonicalized node tree with its 22P02,
// 22P05 and 54001 texts) and jsonb_out (the canonical rendering, json.md §2, §6.2); jsonpath's input
// is jsonpath_in (the compiler with its 42601, 22P02 and 0A000 texts; no casing table, as the
// type-level input reads no environment, jsonpath.md §2, §8) and its output the canonical text
// (§2.3). Every one is storable: a jsonpath value is stored as its canonical text, as json's
// (jsonpath.md §1, format v75).
function preloadedJsonType(s: "json" | "jsonb" | "jsonpath"): HostTypeEntry {
  const row = SCALAR_LAYOUTS.find((r) => r.id === s)!;
  const kind =
    row.equality === RULE_NONE && row.order === RULE_NONE
      ? HOST_KIND_NOT_COMPARABLE
      : HOST_KIND_CLASS;
  let stringIO: PreloadedStringIO | null = null;
  let jsonbIO: PreloadedJsonbIO | null = null;
  if (s === "json") {
    stringIO = {
      input: (text: string): string => {
        jsonInputHook!(text);
        return text;
      },
      output: (v: string): string => v,
    };
  } else if (s === "jsonpath") {
    stringIO = {
      input: (text: string): string => jsonpathInputHook!(text),
      output: (v: string): string => v,
    };
  } else {
    jsonbIO = {
      input: (text: string): JsonNode => jsonbInputHook!(text),
      output: (v: JsonNode): string => jsonbOutputHook!(v),
    };
  }
  return new HostTypeEntry(
    s,
    "jed",
    0,
    null,
    null,
    null,
    "",
    { classCode: HOST_CLASS_CODE.get(row.class)!, width: row.param, gist: false, kind },
    null,
    null,
    { family: s, scalar: s, inline: true },
    null,
    row.category,
    row.preferred,
    null,
    null,
    null,
    stringIO,
    null,
    null,
    null,
    jsonbIO,
  );
}

// JSON_HOST, JSONB_HOST and JSONPATH_HOST are the preloaded json types (layout-classes.md §13.7 7j,
// host-types.md §2.2), entered seventeenth to nineteenth, of classes varbytes, jsonb and varbytes,
// persisted as stable type codes 18, 19 and 20. Like the integers' their values stay inline ({kind:
// "json"}, {kind: "jsonb"}, {kind: "jsonpath"}), never held as bodies like bytea's (json's and
// jsonpath's class), so the entries are type-level only: no engine path calls this input or output,
// and the operators, functions, casts, the jsonpath compiler and evaluator and the GIN jsonb_ops
// terms stay intrinsic (7j item 4). No host may claim the class jsonb (`host = false`).
export const JSON_HOST: HostTypeEntry = preloadedJsonType("json");
export const JSONB_HOST: HostTypeEntry = preloadedJsonType("jsonb");
export const JSONPATH_HOST: HostTypeEntry = preloadedJsonType("jsonpath");

// preloadedOfScalar is the preloaded type the catalog family of scalar s names (UUID_HOST for
// "uuid", BYTEA_HOST for "bytea", and every other built-in scalar's inline entry for its own), or
// null.
export function preloadedOfScalar(s: ScalarType): HostTypeEntry | null {
  switch (s) {
    case "boolean":
      return BOOL_HOST;
    case "uuid":
      return UUID_HOST;
    case "bytea":
      return BYTEA_HOST;
    case "i16":
      return I16_HOST;
    case "i32":
      return I32_HOST;
    case "i64":
      return I64_HOST;
    case "date":
      return DATE_HOST;
    case "time":
      return TIME_HOST;
    case "timestamp":
      return TIMESTAMP_HOST;
    case "timestamptz":
      return TIMESTAMPTZ_HOST;
    case "f32":
      return F32_HOST;
    case "f64":
      return F64_HOST;
    case "text":
      return TEXT_HOST;
    case "bpchar":
      return BPCHAR_HOST;
    case "decimal":
      return DECIMAL_HOST;
    case "interval":
      return INTERVAL_HOST;
    case "json":
      return JSON_HOST;
    case "jsonb":
      return JSONB_HOST;
    case "jsonpath":
      return JSONPATH_HOST;
    default:
      return null;
  }
}

// bodyPreloadedOfScalar is preloadedOfScalar for a preloaded type whose values are host values
// (uuid, bytea), or null: the scalar its family names runs on the host-type path. An inline preloaded
// type (every other built-in scalar) keeps its scalar on every value path; text, bpchar, json and
// jsonpath share bytea's class but are never bodies (layout-classes.md §13.7 7g item 5, 7j item 6).
export function bodyPreloadedOfScalar(s: ScalarType): HostTypeEntry | null {
  return s === "uuid" ? UUID_HOST : s === "bytea" ? BYTEA_HOST : null;
}

// preloadedNamed is the body-held preloaded type named name (its canonical name; neither has an
// alias), or null. Every other built-in scalar (the integers, the temporal types, boolean, the floats,
// the string types, decimal, interval and the json types) is named through scalarTypeFromName (its
// aliases included) and answers as the built-in scalar there.
export function preloadedNamed(name: string): HostTypeEntry | null {
  return name === "uuid" ? UUID_HOST : name === "bytea" ? BYTEA_HOST : null;
}

// byteaHostValue is a value of the preloaded bytea type over body (taken, not copied): the engine's
// bytea value. The API's bytea form ({kind: "bytea"}) is mapped to and from it at the boundary
// (layout-classes.md §13.7 item 6).
export function byteaHostValue(body: Uint8Array): HostValue {
  return { kind: "host", type: "bytea", body, entry: BYTEA_HOST };
}

// isByteaValue reports a value of the preloaded bytea type.
export function isByteaValue(v: Value): v is HostValue & { body: Uint8Array } {
  return v.kind === "host" && v.entry === BYTEA_HOST;
}

// rtIsBytea reports the resolved bytea type: the preloaded host type (layout-classes.md §13.7).
export function rtIsBytea(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === BYTEA_HOST;
}

// isPreloadedValue reports a value of a preloaded type (uuid, bytea): never a host value at the API,
// and never a type with a custom key.
export function isPreloadedValue(v: Value): v is HostValue & { body: Uint8Array } {
  return v.kind === "host" && (v.entry === BYTEA_HOST || v.entry === UUID_HOST);
}

// uuidHostValue is a value of the preloaded uuid type from its 16 raw bytes (taken, not copied).
export function uuidHostValue(body: Uint8Array): HostValue {
  return { kind: "host", type: "uuid", body, entry: UUID_HOST };
}

// isUuidValue reports a value of the preloaded uuid type, which the API reports in its own uuid form
// (host-types.md §2.2).
export function isUuidValue(v: Value): v is HostValue & { body: Uint8Array } {
  return v.kind === "host" && v.entry === UUID_HOST;
}

// placeholderEntry is an unavailable entry for a persisted identity.
export function placeholderEntry(
  name: string,
  componentId: string,
  version: number,
  reason: string,
  layout: HostLayout = VARBYTES_LAYOUT,
): HostTypeEntry {
  return new HostTypeEntry(name, componentId, version, null, null, null, reason, layout);
}

// HostSig is one declared type of a host function, cast or operator: a built-in scalar (its
// canonical name) or a host type.
export type HostSig = ScalarType | HostTypeEntry;

export function sigIsHost(t: HostSig): t is HostTypeEntry {
  return typeof t !== "string";
}

export function sigEqual(a: HostSig, b: HostSig): boolean {
  if (typeof a === "string" || typeof b === "string") return a === b;
  return a.name === b.name;
}

export function sameSig(a: readonly HostSig[], b: readonly HostSig[]): boolean {
  return a.length === b.length && a.every((t, i) => sigEqual(t, b[i]!));
}

// sigName is the type's name for messages and EXPLAIN.
export function sigName(t: HostSig): string {
  return typeof t === "string" ? t : t.name;
}

// hostGistOp is one (symbol, right type) pair a host opclass accelerates.
export type HostGistOp = { symbol: string; right: HostSig };

// HostGistEntry is a resolved host GiST opclass.
export class HostGistEntry {
  readonly name: string;
  readonly ops: HostGistOp[];
  readonly leafKey: ((body: Uint8Array) => Uint8Array) | null;
  readonly union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  readonly consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean;

  constructor(
    name: string,
    ops: HostGistOp[],
    leafKey: ((body: Uint8Array) => Uint8Array) | null,
    union: (a: Uint8Array, b: Uint8Array) => Uint8Array,
    consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean,
  ) {
    this.name = name;
    this.ops = ops;
    this.leafKey = leafKey;
    this.union = union;
    this.consistent = consistent;
  }

  // accelerates reports whether the opclass serves `col symbol right`.
  accelerates(symbol: string, right: HostSig): boolean {
    return this.ops.some((op) => op.symbol === symbol && sigEqual(op.right, right));
  }

  // leafBound is a row's GiST bound: leafKey of its body, or (a copy of) the body itself.
  leafBound(body: Uint8Array): Uint8Array {
    return this.leafKey === null ? body.slice() : this.leafKey(body);
  }

  // usable reports whether the opclass has its routines (not MISSING_HOST_GIST).
  usable(): boolean {
    return this !== MISSING_HOST_GIST;
  }
}

// MISSING_HOST_GIST is the opclass of a GiST index over a host type whose opclass this environment
// does not provide (an unavailable type, or one registered without an opclass): its bounds decode,
// but it has no routines, so no resident tree is built and the index is never used (§9). A commit
// still rewrites the R-tree from its unchanged leaf entries, with every interior bound empty — the
// empty union.
export const MISSING_HOST_GIST: HostGistEntry = new HostGistEntry(
  "",
  [],
  null,
  () => new Uint8Array(0),
  () => true,
);

// MAX_HOST_GIST_BOUND is the longest host GiST bound a row may produce (host-types.md §7.1): a node
// of GIST_FANOUT entries must fit a page.
export const MAX_HOST_GIST_BOUND = 1024;

// HostCastEntry is a registered cast (host-types.md §5.2).
export type HostCastEntry = {
  source: HostSig;
  target: HostSig;
  fn: number; // the host function id
  context: CastContext;
  // cost is an implicit cast's coercion cost (HostCastSpec.cost, builtin-registration.md D9).
  cost: number;
  // srcRT and dstRT are a catalog cast's source and target (HostFunctions.catalogCasts, a database's
  // CREATE CAST over a type no signature type names, builtin-registration.md D12b), whose signature
  // types are NO_SIG; absent for a registered cast.
  srcRT?: ResolvedType;
  dstRT?: ResolvedType;
};

// HostOperatorEntry is a registered host operator (extensibility.md §4.2.2) with its declared
// planner facts (builtin-registration.md §3.3 items 5, 6): the symbols of its commutator (an operator
// registered for (right, left)) and its negator (one registered for (left, right)), "" when it has
// none, and its estimator selectivity class.
export type HostOperatorEntry = {
  symbol: string;
  left: HostSig;
  right: HostSig;
  fn: number;
  commutator: string;
  negator: string;
  selectivity: OperatorSelectivity;
  // prefix marks a prefix operator (left unset): a host's prefix registration (HostOperatorSpec.prefix),
  // or a database's CREATE OPERATOR without LEFTARG (builtin-registration.md §3.4 item 2, D12 item 7).
  prefix?: boolean;
  // def is the database's operator definition this entry binds (opdef.ts), absent for a preloaded one.
  def?: OperDef;
};

// ---- names -----------------------------------------------------------------------------------

// isHostTypeName reports whether name is a valid host type name: a lowercase identifier of at most
// 63 bytes.
export function isHostTypeName(name: string): boolean {
  if (name === "" || name.length > 63) return false;
  for (let i = 0; i < name.length; i++) {
    const c = name.charCodeAt(i);
    const lower = c >= 0x61 && c <= 0x7a;
    const digit = c >= 0x30 && c <= 0x39;
    if (lower || c === 0x5f) continue;
    if (digit && i > 0) continue;
    return false;
  }
  return true;
}

const BUILTIN_TYPE_ALIASES = new Set([
  "record",
  "char",
  "character",
  "bpchar",
  "time",
  "varchar",
  "int4range",
  "int8range",
  "numrange",
  "tsrange",
  "tstzrange",
  "daterange",
  "i32range",
  "i64range",
]);

// POLYMORPHIC_TYPE_NAMES are PostgreSQL's polymorphic pseudo-type names a host function signature
// reads as a polymorphic slot (host_signature.ts, extensibility.md §4.2.6), so no host type may take
// one.
export const POLYMORPHIC_TYPE_NAMES: readonly string[] = [
  "anyelement",
  "anyarray",
  "anycompatible",
  "anycompatiblearray",
  "anyrange",
  "anyenum",
  "any",
];

// builtinTypeName reports whether name is a built-in type name or alias.
export function builtinTypeName(name: string): boolean {
  return scalarTypeFromName(name) !== undefined || BUILTIN_TYPE_ALIASES.has(name);
}

// scalarSigOf resolves a declared built-in type name of a host function, cast or operator: a
// canonical scalar name or an alias; undefined otherwise.
export function scalarSigOf(name: string): ScalarType | undefined {
  if ((ALL_SCALAR_TYPES as readonly string[]).includes(name)) return name as ScalarType;
  return scalarTypeFromName(name);
}

// ---- values ----------------------------------------------------------------------------------

// hostValue builds a value of the host type named typeName with the given canonical body, to return
// from a host function or bind as a parameter. The body is taken as canonical: it is not run through
// the type's input. Returned from a host function, the value is bound to the declared result type in
// place, without a lookup or a new value (host-types.md §3 "Building a value"): it is built with its
// `entry` slot present (and empty) so binding it fills a field the value already has.
export function hostValue(typeName: string, body: Uint8Array): Value {
  return { kind: "host", type: typeName, body, entry: undefined };
}

// hostIntValue builds a value of the integer-class host type named typeName (host-types.md §2.1, §3),
// bound in place as hostValue's is. A value outside the class's range is SQLSTATE 22003 where the
// engine receives it.
export function hostIntValue(typeName: string, v: bigint): Value {
  return { kind: "host", type: typeName, int: v, entry: undefined };
}

// hostBoolValue builds a value of the bool-class host type named typeName (host-types.md §2.1, §3),
// bound in place as hostValue's is.
export function hostBoolValue(typeName: string, v: boolean): Value {
  return { kind: "host", type: typeName, bool: v, entry: undefined };
}

export type HostValue = Value & { kind: "host" };

// hostValueOf builds a value of a registered (or placeholder) host type of a bytes class (varbytes or
// bytes(n)) from its body.
export function hostValueOf(e: HostTypeEntry, body: Uint8Array): HostValue {
  return { kind: "host", type: e.name, body, entry: e };
}

// hostIntValueOf builds a value of an integer-class host type: the integer, as an i64's is, and the
// entry.
export function hostIntValueOf(e: HostTypeEntry, n: bigint): HostValue {
  return { kind: "host", type: e.name, int: n, entry: e };
}

// hostBoolValueOf builds a value of a bool-class host type: the boolean, as a boolean's is, and the
// entry.
export function hostBoolValueOf(e: HostTypeEntry, b: boolean): HostValue {
  return { kind: "host", type: e.name, bool: b, entry: e };
}

// retagHost is v, a value of a host type named as e is, carrying e: the form is kept and nothing is
// checked.
export function retagHost(v: HostValue, e: HostTypeEntry): HostValue {
  if (v.body !== undefined) return hostValueOf(e, v.body);
  if (v.bool !== undefined) return hostBoolValueOf(e, v.bool);
  return hostIntValueOf(e, v.int);
}

// hostFormRank orders a host value's forms for a mixed pair, which never meets (one host type per
// comparison): a boolean, then an integer, then bytes.
function hostFormRank(v: HostValue): number {
  return v.bool !== undefined ? 0 : v.body === undefined ? 1 : 2;
}

// hostCmp orders two values of one host type by its class (host-types.md §1): an integer class
// numerically, the bool class false before true, a bytes class by its body's bytes (unsigned) — or,
// for a custom-key type, by its key's bytes (§2.3).
export function hostCmp(a: HostValue, b: HostValue): number {
  if (a.body === undefined || b.body === undefined) {
    if (a.bool !== undefined && b.bool !== undefined)
      return a.bool === b.bool ? 0 : a.bool ? 1 : -1;
    if (a.int !== undefined && b.int !== undefined)
      return a.int < b.int ? -1 : a.int > b.int ? 1 : 0;
    return hostFormRank(a) - hostFormRank(b) < 0 ? -1 : 1;
  }
  const e = a.entry;
  if (e !== undefined && e.customKey) return compareBytes(e.keyOf(a.body), e.keyOf(b.body));
  return compareBytes(a.body, b.body);
}

// compareBytes is the unsigned bytewise order of x and y (-1, 0, 1).
function compareBytes(x: Uint8Array, y: Uint8Array): number {
  const n = Math.min(x.length, y.length);
  for (let i = 0; i < n; i++) {
    if (x[i] !== y[i]) return x[i]! < y[i]! ? -1 : 1;
  }
  return x.length - y.length < 0 ? -1 : x.length > y.length ? 1 : 0;
}

// encodeHostKey is a host value's key body: the key of the built-in value of its class
// (host-types.md §8) — an integer class's as the integer of its width (int-be-signflip), the bool
// class's as a boolean's byte, a bytes(n) class's as its n bytes (unframed), a varbytes class's as a
// bytea (terminated-escaped). A custom-key type's is its key under the same bytea framing (§2.3);
// without its host code (an unavailable type, §9) it has none (XX002).
export function encodeHostKey(v: HostValue): Uint8Array {
  if (v.bool !== undefined) return encodeBool(v.bool);
  if (v.body === undefined) return encodeInt(v.entry?.carrier ?? "i64", v.int);
  const e = v.entry;
  if (e !== undefined) {
    if (e.cls === "bytes") return v.body.slice();
    if (e.customKey) return encodeTerminated(e.keyOf(v.body));
  }
  return encodeTerminated(v.body);
}

// hostKeyBytes is a custom-key value's key (host-types.md §2.3); null for any other value.
export function hostKeyBytes(v: HostValue): Uint8Array | null {
  const e = v.entry;
  if (v.body === undefined || e === undefined || !e.customKey) return null;
  return e.keyOf(v.body);
}

// hostCarrier is a host value as the built-in value of its class (host-types.md §8): an integer
// class's as an int value, the bool class's as a boolean. A bytes(n) or varbytes value is its own carrier: no built-in scalar value
// has those classes (uuid and bytea are themselves preloaded host types, §2.2), so every codec reads a
// host value of bytes(n) as its n raw bytes and one of varbytes as a bytea body. The storage layer
// encodes by the column's carrier scalar (hostColType).
export function hostCarrier(v: HostValue): Value {
  if (v.bool !== undefined) return { kind: "bool", value: v.bool };
  if (v.body === undefined) return { kind: "int", int: v.int };
  return v;
}

// renderedHostValue rebuilds a host value received from another thread (the async transport): its
// type name, body (or integer, or boolean) and the output text the engine rendered — a value no host
// routine can reach again, so it carries a private entry whose output is that text.
export function renderedHostValue(
  typeName: string,
  body: Uint8Array | bigint | boolean,
  text: string,
): Value {
  if (typeof body === "boolean") {
    const layout: HostLayout = {
      classCode: HOST_CLASS_CODE.get("bool")!,
      width: 0,
      gist: false,
      kind: 0,
    };
    const e = new HostTypeEntry(
      typeName,
      "",
      0,
      null,
      null,
      null,
      "",
      layout,
      null,
      null,
      null,
      null,
      "U",
      false,
      null,
      {
        input: () => body,
        output: () => text,
      },
    );
    return { kind: "host", type: typeName, bool: body, entry: e };
  }
  if (typeof body === "bigint") {
    const layout: HostLayout = {
      classCode: HOST_CLASS_CODE.get("int64")!,
      width: 0,
      gist: false,
      kind: 0,
    };
    const e = new HostTypeEntry(typeName, "", 0, null, null, null, "", layout, null, () => text);
    return { kind: "host", type: typeName, int: body, entry: e };
  }
  const e = new HostTypeEntry(typeName, "", 0, null, () => text, null, "");
  return { kind: "host", type: typeName, body, entry: e };
}

// hostOutput renders a host value through its type's output. A value the engine never bound (a
// host printing its own unchecked value) or of an unavailable type gets a neutral form.
export function hostOutput(v: Value & { kind: "host" }): string {
  if (v.bool !== undefined) {
    const out = v.entry?.boolOutput;
    if (out === null || out === undefined) return `${v.type}:${v.bool}`;
    return out(v.bool);
  }
  if (v.body === undefined) {
    const out = v.entry?.intOutput;
    if (out === null || out === undefined) return `${v.type}:${v.int}`;
    return out(v.int);
  }
  const out = v.entry?.output;
  if (out === null || out === undefined) {
    let hex = "";
    for (const b of v.body) hex += b.toString(16).padStart(2, "0");
    return `${v.type}:\\x${hex}`;
  }
  return out(v.body);
}

// hostValueForm names the form a host value was built in (host-types.md §2.1): "bytes", "an
// integer" or "a boolean", as entryValueForm names a class's.
function hostValueForm(v: HostValue): string {
  return v.bool !== undefined ? "a boolean" : v.body === undefined ? "an integer" : "bytes";
}

// entryValueForm names the form a value of e's class is built in: "an integer" for an integer
// class, "a boolean" for bool, "bytes" for bytes(n) and varbytes.
function entryValueForm(e: HostTypeEntry): string {
  return e.isBool ? "a boolean" : e.isInt ? "an integer" : "bytes";
}

// checkHostForm checks a value of e's name against e's class (host-types.md §2.1): 22000 for a value
// built in another class's form (bytes, an integer or a boolean) or a bytes(n) value of another
// length, 22003 for an integer outside the class's range.
export function checkHostForm(v: HostValue, e: HostTypeEntry): void {
  const form = entryValueForm(e);
  if (hostValueForm(v) !== form) {
    throw engineError(
      "data_exception",
      `a value of host type ${e.name} must be built from ${form}`,
    );
  }
  if (v.body !== undefined) e.checkBytes(v.body.length);
  else if (v.int !== undefined) e.checkInt(v.int);
}

// bindHost attaches a host value to the expected type entry: a value built with hostValue,
// hostIntValue or hostBoolValue carries only a type name. A value of another type, or one its class cannot hold, is
// checkHostForm's error.
export function bindHost(v: HostValue, e: HostTypeEntry): HostValue {
  if (v.entry === e) return v;
  if (v.type !== e.name) {
    throw engineError(
      "data_exception",
      `a value of host type ${v.type} where ${e.name} was expected`,
    );
  }
  checkHostForm(v, e);
  return retagHost(v, e);
}

// hostInputErr is a host input's error as raised: a host EngineError as is, any other 22P02.
function hostInputErr(e: HostTypeEntry, text: string, err: unknown): unknown {
  if (err instanceof EngineError) return err;
  return engineError(
    "invalid_text_representation",
    `invalid input syntax for type ${e.name}: "${text}"`,
  );
}

// parseHost runs a host type's input over text (the I/O cast, a literal, a text parameter): a host
// EngineError passes through; any other error is 22P02. The result is checked against the class.
export function parseHost(e: HostTypeEntry, text: string): HostValue {
  if (e.unavailable !== "") throw e.unavailableErr();
  if (e.inline) {
    throw new Error(
      `BUG: the preloaded ${e.name} type's value is inline, never a host value (layout-classes.md §13.7)`,
    );
  }
  if (e.isBool) {
    if (e.boolInput === null) throw e.unavailableErr();
    let b: boolean;
    try {
      b = e.boolInput(text);
    } catch (err) {
      throw hostInputErr(e, text, err);
    }
    if (typeof b !== "boolean") throw hostInputErr(e, text, null);
    return hostBoolValueOf(e, b);
  }
  if (e.isInt) {
    if (e.intInput === null) throw e.unavailableErr();
    let n: bigint;
    try {
      n = e.intInput(text);
    } catch (err) {
      throw hostInputErr(e, text, err);
    }
    if (typeof n !== "bigint") throw hostInputErr(e, text, null);
    e.checkInt(n);
    return hostIntValueOf(e, n);
  }
  if (e.input === null) throw e.unavailableErr();
  let body: Uint8Array;
  try {
    body = e.input(text);
  } catch (err) {
    throw hostInputErr(e, text, err);
  }
  e.checkBytes(body.length);
  return hostValueOf(e, body);
}

// parseTypeInput runs a type entry's input over text: a host-path type's (parseHost), or an inline
// preloaded type's, whose value is its own scalar's inline form (layout-classes.md §13.7 7b–7j): an
// integer's int2in/int4in/int8in with its 22P02 and 22003 texts, a temporal type's date_in/time_in/
// timestamp_in/timestamptz_in with its 22007 and 22008 texts, boolean's boolin with its 22P02, a
// float's float4in/float8in with its 22P02 and 22003, a string type's textin/bpcharin with its 22021,
// decimal's numeric_in with its 22P02 and 22003, interval's interval_in with its 22007 and 22008,
// json's json_in with its 22P02 and 54001, jsonb's jsonb_in with its 22P02, 22P05 and 54001,
// jsonpath's jsonpath_in with its 42601, 22P02 and 0A000.
export function parseTypeInput(e: HostTypeEntry, text: string): Value {
  if (!e.inline) return parseHost(e, text);
  if (e.isBool) return { kind: "bool", value: e.boolInput!(text) };
  if (e.floatInput !== null) {
    // A preloaded float's value is its own scalar's (layout-classes.md §13.7 7f), an f32's rounded
    // to binary32 (value.ts float32Value).
    const f = e.floatInput(text);
    return e.scalar === "f32" ? { kind: "f32", value: Math.fround(f) } : { kind: "f64", value: f };
  }
  if (e.stringInput !== null) {
    // A preloaded string-valued type's value is its own scalar's, never a body (layout-classes.md
    // §13.7 7g, 7j): bytea shares the class, text, bpchar, json and jsonpath do not share its form.
    const s = e.stringInput(text);
    switch (e.scalar) {
      case "bpchar":
        return { kind: "bpchar", text: s };
      case "json":
        return { kind: "json", text: s };
      case "jsonpath":
        return { kind: "jsonpath", text: s };
      default:
        return { kind: "text", text: s };
    }
  }
  // The preloaded jsonb's value is its own scalar's, never a host value (layout-classes.md §13.7
  // 7j); no host type claims the class.
  if (e.jsonbInput !== null) return { kind: "jsonb", node: e.jsonbInput(text) };
  // The preloaded decimal's and interval's values are their own scalars' (layout-classes.md §13.7
  // 7h); no host type claims either class.
  if (e.decimalInput !== null) return { kind: "decimal", dec: e.decimalInput(text) };
  if (e.intervalInput !== null) return { kind: "interval", iv: e.intervalInput(text) };
  const n = e.intInput!(text);
  e.checkInt(n);
  switch (e.scalar) {
    case "date":
      return { kind: "date", days: n };
    case "time":
      return { kind: "time", micros: n };
    case "timestamp":
      return { kind: "timestamp", micros: n };
    case "timestamptz":
      return { kind: "timestamptz", micros: n };
    default:
      return { kind: "int", int: n };
  }
}

// ---- persisted identities ---------------------------------------------------------------------

// HostTypeRef is a persisted reference to a host type: its identity and layout as the file records
// them (§8; from format v74 through the file's type directory), bound to the environment's entry (or
// an unavailable placeholder) when the catalog is loaded or the type is named in DDL.
export type HostTypeRef = {
  name: string;
  componentId: string;
  version: number;
  layout: HostLayout;
  entry: HostTypeEntry | null;
  typmod?: number | null;
};

// refEntry is the entry a reference is bound to, or a not-registered placeholder for an unbound one.
export function refEntry(ref: HostTypeRef): HostTypeEntry {
  return (
    ref.entry ??
    placeholderEntry(ref.name, ref.componentId, ref.version, "it is not registered", ref.layout)
  );
}

// hostKindOK reports a recorded kind legal on class code: the class kind on any class, a custom key or
// not comparable on varbytes only (host-types.md §8).
export function hostKindOK(kind: number, classCode: number): boolean {
  if (kind === HOST_KIND_CLASS) return true;
  if (kind !== HOST_KIND_CUSTOM_KEY && kind !== HOST_KIND_NOT_COMPARABLE) return false;
  return HOST_CLASS_OF_CODE.get(classCode) === "varbytes";
}

// ---- registration ----------------------------------------------------------------------------

// The comparison and pattern symbols no registration may bind (builtin-registration.md D8): their
// meaning comes from a type's equality and order, or is the regex / LIKE match. `~~` and its
// relatives are PostgreSQL's spellings of LIKE, which jed lexes as generic operators.
export const CLOSED_OPERATORS = [
  "=",
  "<>",
  "!=",
  "<",
  ">",
  "<=",
  ">=",
  "~",
  "~*",
  "!~",
  "!~*",
  "~~",
  "~~*",
  "!~~",
  "!~~*",
];

// OperatorLexing is what registerHostOperator needs from the lexer (passed in by environment.ts:
// host_type.ts importing lexer.ts would close an import cycle). lexes: does the symbol lex as exactly
// one operator token (grammar.md §4)? generic: is that token a generic operator (one the grammar does
// not rank)? prefix: does the symbol have a prefix form a host may bind (prefixSymbol)?
export type OperatorLexing = {
  lexes: (symbol: string) => boolean;
  generic: (symbol: string) => boolean;
  prefix: (symbol: string) => boolean;
};

// NONE_LEFT is a prefix operator's left operand type: none (host_signature.ts NO_SIG's value).
const NONE_LEFT = "" as ScalarType;

// builtinPrefixAccepts reports whether a built-in prefix operator accepts an operand of type t:
// unary minus over the numeric families and interval, the only built-in prefix operator.
export function builtinPrefixAccepts(symbol: string, t: HostSig): boolean {
  if (symbol !== "-" || typeof t !== "string") return false;
  return isInteger(t) || isDecimal(t) || isFloat(t) || isInterval(t);
}

// HostRegistration is the mutable host-extension state of an EnvironmentBuilder.
export type HostRegistration = {
  types: HostTypeEntry[];
  casts: HostCastEntry[];
  operators: HostOperatorEntry[];
};

// builtinOperatorAcceptsHook runs the built-in resolution of a binary symbol over two typed NULLs of
// built-in types (set by host_resolve.ts, which owns the resolver).
let builtinOperatorAcceptsHook:
  | ((symbol: string, left: ScalarType, right: ScalarType) => boolean)
  | null = null;

export function setBuiltinOperatorAcceptsHook(
  f: (symbol: string, left: ScalarType, right: ScalarType) => boolean,
): void {
  builtinOperatorAcceptsHook = f;
}

// builtinOperatorAccepts reports whether the built-in resolution of symbol accepts operands of types
// left and right (extensibility.md §4.2.2: a registration it would always shadow is 42723).
export function builtinOperatorAccepts(symbol: string, left: HostSig, right: HostSig): boolean {
  if (sigIsHost(left) || sigIsHost(right)) {
    // The built-ins accept a host operand only in `||` beside text (host-types.md §3).
    if (symbol !== "||") return false;
    const other = sigIsHost(left) ? right : left;
    return !sigIsHost(other) && (other === "text" || other === "bpchar");
  }
  if (builtinOperatorAcceptsHook === null) return false;
  try {
    return builtinOperatorAcceptsHook(symbol, left, right);
  } catch {
    return false;
  }
}

export function findHostType(types: readonly HostTypeEntry[], name: string): HostTypeEntry | null {
  for (const e of types) if (e.name === name) return e;
  return null;
}

// sigType resolves a declared type name of a host function, cast or operator: a built-in scalar name
// or a registered host type (42704 otherwise).
export function sigType(types: readonly HostTypeEntry[], name: string): HostSig {
  const s = scalarSigOf(name);
  if (s !== undefined) return s;
  const e = findHostType(types, name.toLowerCase());
  if (e !== null) return e;
  throw engineError("undefined_object", `type ${JSON.stringify(name)} does not exist`);
}

// registerHostType validates and adds a host type (host-types.md §2): 42602 for a name that is not a
// lowercase identifier, 42710 for a built-in type name or a host type already registered, and 22023
// for an empty component identity, a missing input or output, a category that is not one printable
// ASCII character (§2.4), or a custom key or `comparable: false` that is combined or not on varbytes
// (§2.3).
export function registerHostType(reg: HostRegistration, t: HostTypeSpec): void {
  if (typeof t.name !== "string" || !isHostTypeName(t.name)) {
    throw engineError("invalid_name", `invalid host type name ${JSON.stringify(t.name)}`);
  }
  if (
    builtinTypeName(t.name) ||
    POLYMORPHIC_TYPE_NAMES.includes(t.name) ||
    findHostType(reg.types, t.name) !== null
  ) {
    throw engineError("duplicate_object", `type ${JSON.stringify(t.name)} already exists`);
  }
  if (typeof t.componentId !== "string" || t.componentId === "") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: component identity must not be empty`,
    );
  }
  const layout = parseHostClass(t.name, t.class);
  if (typeof t.input !== "function" || typeof t.output !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: input and output are required`,
    );
  }
  const version = t.version ?? 0;
  if (!Number.isInteger(version) || version < 0 || version > 0xffffffff) {
    throw engineError("invalid_parameter_value", `host type ${t.name}: version must be a u32`);
  }
  const category = t.category ?? "U";
  if (!validCategory(category)) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a category must be one printable ASCII character, not ${categoryText(category)}`,
    );
  }
  const preferred = t.preferred === true;
  const cls = HOST_CLASS_OF_CODE.get(layout.classCode);
  const isInt = cls === "int16" || cls === "int32" || cls === "int64";
  if (cls === "bool" && t.typmod !== undefined && t.typmod !== null) {
    // A bool type takes no typmod (layout-classes.md §13.7 7d item 2).
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a bool class takes no type modifier`,
    );
  }
  const tmSpec = t.typmod as
    | HostTypmodSpec<HostTypmodApply>
    | HostTypmodSpec<HostIntTypmodApply>
    | undefined;
  const classOf = tmSpec?.classOf ?? null;
  if (classOf !== null && typeof classOf !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a class rule must be a function`,
    );
  }
  if (classOf !== null && tmSpec!.in === undefined) {
    // A class rule maps a typmod to a class (layout-classes.md §13.7 7i item 1): a typmod spec of
    // only classOf registers no type modifier.
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a class rule needs a type modifier`,
    );
  }
  const typmod = registrationTypmod(t.name, tmSpec, isInt);
  const key = t.key ?? null;
  if (key !== null && typeof key !== "function") {
    throw engineError("invalid_parameter_value", `host type ${t.name}: key must be a function`);
  }
  const notComparable = t.comparable === false;
  if (classOf !== null && (key !== null || notComparable)) {
    // A class rule keeps the class's own equality, order and key (layout-classes.md §13.7 7i item 1).
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a class rule needs the class's own equality, order and key`,
    );
  }
  if (key !== null && notComparable) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a custom key and not comparable cannot be combined`,
    );
  }
  if ((key !== null || notComparable) && cls !== "varbytes") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a custom key or not comparable needs layout class varbytes`,
    );
  }
  if (key !== null) layout.kind = HOST_KIND_CUSTOM_KEY;
  else if (notComparable) layout.kind = HOST_KIND_NOT_COMPARABLE;
  if (cls === "bool") {
    const bt = t as HostBoolTypeSpec;
    reg.types.push(
      new HostTypeEntry(
        t.name,
        t.componentId,
        version,
        null,
        null,
        null,
        "",
        layout,
        null,
        null,
        null,
        null,
        category,
        preferred,
        null,
        { input: bt.input, output: bt.output },
      ),
    );
    return;
  }
  if (isInt) {
    const it = t as HostIntTypeSpec;
    reg.types.push(
      new HostTypeEntry(
        t.name,
        t.componentId,
        version,
        null,
        null,
        null,
        "",
        layout,
        it.input,
        it.output,
        null,
        null,
        category,
        preferred,
        typmod,
      ),
    );
    return;
  }
  const bt = t as HostBytesTypeSpec;
  reg.types.push(
    new HostTypeEntry(
      t.name,
      t.componentId,
      version,
      bt.input,
      bt.output,
      null,
      "",
      layout,
      null,
      null,
      null,
      key,
      category,
      preferred,
      typmod,
    ),
  );
}

// registrationTypmod reads a registration's `typmod` (host-types.md §2.5): absent, or `in`, `out` and
// `apply` all functions (22023 otherwise) — apply over the body for a bytes class, over the bigint for
// an integer class.
function registrationTypmod(
  name: string,
  tm: HostTypmodSpec<HostTypmodApply> | HostTypmodSpec<HostIntTypmodApply> | undefined,
  isInt: boolean,
): HostEntryTypmod | null {
  if (tm === undefined || tm === null) return null;
  if (
    typeof tm.in !== "function" ||
    typeof tm.out !== "function" ||
    typeof tm.apply !== "function"
  ) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${name}: typmod_in, typmod_out and typmod_apply are required together`,
    );
  }
  const classOf = tm.classOf ?? null;
  return isInt
    ? { in: tm.in, out: tm.out, apply: null, intApply: tm.apply as HostIntTypmodApply, classOf }
    : { in: tm.in, out: tm.out, apply: tm.apply as HostTypmodApply, intApply: null, classOf };
}

// validCategory reports a registration's category is one printable ASCII character, 0x20–0x7E
// (host-types.md §2.4).
function validCategory(c: unknown): c is string {
  if (typeof c !== "string" || c.length !== 1) return false;
  const code = c.charCodeAt(0);
  return code >= 0x20 && code <= 0x7e;
}

// categoryText names a rejected category in the 22023 message: a single character by its code, as
// Go's byte and Rust's char are named, anything else as written.
function categoryText(c: unknown): string {
  if (typeof c === "string" && [...c].length === 1) return String(c.codePointAt(0));
  return typeof c === "string" ? JSON.stringify(c) : String(c);
}

// parseHostClass reads a registration's `class` (host-types.md §2.1): absent or "varbytes", "int16",
// "int32", "int64", "bool", or "bytes(n)" with 1 ≤ n ≤ 255 written in decimal digits. Anything else
// is 22023.
function parseHostClass(name: string, cls: unknown): HostLayout {
  if (cls === undefined || cls === "varbytes")
    return { classCode: VARBYTES_CODE, width: 0, gist: false, kind: 0 };
  if (cls === "int16" || cls === "int32" || cls === "int64" || cls === "bool") {
    return { classCode: HOST_CLASS_CODE.get(cls)!, width: 0, gist: false, kind: 0 };
  }
  if (typeof cls === "string") {
    const m = /^bytes\(([0-9]+)\)$/.exec(cls);
    if (m !== null) {
      const n = Number(m[1]);
      if (n < 1 || n > 255) {
        throw engineError(
          "invalid_parameter_value",
          `host type ${name}: a bytes width must be 1 to 255, not ${m[1]}`,
        );
      }
      return { classCode: HOST_CLASS_CODE.get("bytes")!, width: n, gist: false, kind: 0 };
    }
  }
  throw engineError(
    "invalid_parameter_value",
    `host type ${name}: unknown layout class ${JSON.stringify(String(cls))}`,
  );
}

// registerHostGistOpclass gives a registered host type its GiST operator class (host-types.md §7):
// 42704 for an unknown type, 42710 when the type already has one, 42602 for an empty name, 22023 for
// a missing union or consistent, and 42883 for an operator that is not a registered host operator.
export function registerHostGistOpclass(
  reg: HostRegistration,
  typeName: string,
  op: HostGistOpclassSpec,
): void {
  const e = findHostType(reg.types, typeName);
  if (e === null) {
    throw engineError("undefined_object", `type ${JSON.stringify(typeName)} does not exist`);
  }
  if (e.gist !== null) {
    throw engineError(
      "duplicate_object",
      `type ${JSON.stringify(typeName)} already has a GiST operator class`,
    );
  }
  if (e.classRule !== null) {
    // A type whose class follows its typmod has the scalar `=` opclass of each use's class, if any
    // (layout-classes.md §13.7 7i item 1).
    throw engineError(
      "invalid_parameter_value",
      `host type ${e.name}: a type with a class rule takes no GiST operator class`,
    );
  }
  if (e.isInt || e.isBool) {
    // An integer- or bool-class type has the scalar `=` opclass instead (host-types.md §7, a
    // follow-on).
    throw engineError(
      "feature_not_supported",
      `a GiST operator class on host type ${JSON.stringify(typeName)} of class ${hostLayoutName({ ...e.layout(), gist: false })} is not supported yet`,
    );
  }
  if (typeof op.name !== "string" || op.name === "") {
    throw engineError("invalid_name", `host type ${e.name}: GiST opclass name must not be empty`);
  }
  if (typeof op.union !== "function" || typeof op.consistent !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${e.name}: GiST opclass needs union and consistent`,
    );
  }
  const ops: HostGistOp[] = [];
  for (const o of op.operators ?? []) {
    const right = sigType(reg.types, o.right);
    const found = reg.operators.some(
      (ho) => ho.symbol === o.symbol && ho.left === e && sigEqual(ho.right, right),
    );
    if (!found) {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${e.name} ${o.symbol} ${sigName(right)}`,
      );
    }
    ops.push({ symbol: o.symbol, right });
  }
  e.gist = new HostGistEntry(op.name, ops, op.leafKey ?? null, op.union, op.consistent);
}

// A host function as registration needs it: its name, argument types and result.
// ekernel is set (non-null) on a function naming an engine kernel (HostFuncEntry.ekernel); slots on
// a generic one (HostFuncEntry.slots, extensibility.md §4.2.6), which no cast or operator binds.
type FnSig = {
  name: string;
  argTypes: readonly HostSig[];
  result: HostSig;
  ekernel?: object | null;
  slots?: readonly object[] | null;
  prepare?: unknown;
  scalar?: () => boolean;
};

// concreteFn reports a function a cast or operator may bind: a scalar one (neither set-returning nor
// a window function) of concrete scalar types.
function concreteFn(f: FnSig): boolean {
  return (f.slots ?? null) === null && (f.scalar === undefined || f.scalar());
}

// registerHostCast adds cast c (host-types.md §5.2). A cast is registered by the component that owns
// its source or its target type (builtin-registration.md D1): one of them must be a host type this
// builder registered, so a cast between two built-in types is refused, explicit ones included. A
// registered cast to or from text replaces the type's I/O cast of that pair (§5.1). It fails, checked
// in this order, with 42704 for an unknown type, 42501 when neither type is a host type this builder
// registered, 42P17 when the types are the same, 22023 for an unknown context, a coercion cost
// declared on a cast that is not implicit or one that is not a positive integer, or not exactly one
// of function and engineKernel, 42883 when no such function (or engine kernel) exists, 22023 when the
// kernel's contract does not admit the types, 0A000 when the function has a prepare hook, and 42710
// when the pair already has a registered cast. A cast naming an engine kernel adds the unnamed
// function entry backing it (kernelCast builds it): the entry to append to the builder's functions,
// returned; null for a function cast.
export function registerHostCast<F extends FnSig>(
  reg: HostRegistration,
  functions: readonly F[],
  c: HostCastSpec,
  kernelCast: (kernel: string, src: HostSig, dst: HostSig) => F,
): F | null {
  const src = sigType(reg.types, c.source);
  const dst = sigType(reg.types, c.target);
  const owns = (t: HostSig): boolean => sigIsHost(t) && reg.types.includes(t);
  if (!owns(src) && !owns(dst)) {
    // PostgreSQL's CREATE CAST check: "must be owner of type %s or type %s".
    throw engineError(
      "insufficient_privilege",
      `must be owner of type ${sigName(src)} or type ${sigName(dst)}`,
    );
  }
  if (sigEqual(src, dst)) {
    throw engineError(
      "invalid_object_definition",
      "source data type and target data type are the same",
    );
  }
  const context = c.context;
  if (context !== "explicit" && context !== "assignment" && context !== "implicit") {
    throw engineError("invalid_parameter_value", `unknown cast context ${String(context)}`);
  }
  if (c.cost !== undefined && context !== "implicit") {
    throw engineError(
      "invalid_parameter_value",
      `cast from type ${sigName(src)} to type ${sigName(dst)}: only an implicit cast declares a coercion cost`,
    );
  }
  const cost = c.cost ?? DEFAULT_COERCION_COST;
  if (!Number.isSafeInteger(cost) || cost < 1) {
    throw engineError(
      "invalid_parameter_value",
      `cast from type ${sigName(src)} to type ${sigName(dst)}: coercion cost ${cost} must be positive`,
    );
  }
  if ((c.function === undefined) === (c.engineKernel === undefined)) {
    throw engineError(
      "invalid_parameter_value",
      `cast from type ${sigName(src)} to type ${sigName(dst)}: exactly one of function or engineKernel must be given`,
    );
  }
  let fn: number;
  let entry: F | null = null;
  if (c.engineKernel !== undefined) {
    entry = kernelCast(c.engineKernel, src, dst);
    fn = functions.length;
  } else {
    fn = functions.findIndex(
      (f) =>
        f.name === c.function &&
        concreteFn(f) &&
        sameSig(f.argTypes, [src]) &&
        sigEqual(f.result, dst),
    );
    if (fn < 0) {
      throw engineError(
        "undefined_function",
        `function ${c.function}(${sigName(src)}) returning ${sigName(dst)} does not exist`,
      );
    }
    if ((functions[fn]!.prepare ?? null) !== null) {
      // A cast is applied where no call is resolved as a call (extensibility.md §4.2.8): its prepare
      // hook would have nowhere to run.
      throw engineError(
        "feature_not_supported",
        `function ${c.function} has a prepare hook, which cannot back a registered cast`,
      );
    }
  }
  if (reg.casts.some((x) => sigEqual(x.source, src) && sigEqual(x.target, dst))) {
    throw engineError(
      "duplicate_object",
      `cast from type ${sigName(src)} to type ${sigName(dst)} already exists`,
    );
  }
  reg.casts.push({ source: src, target: dst, fn, context, cost });
  return entry;
}

// registerHostOperator binds a binary operator symbol (extensibility.md §4.2.2): 42601 for a symbol
// that does not lex as one operator, 0A000 for one that cannot be overloaded, 42704 for an unknown
// type, 42883 when no such function is registered or the declared commutator or negator is not
// registered, 42723 when the operator is already registered or a built-in operator already accepts
// the operand types, 22023 for an unknown selectivity class, and 42P13 when a declared fact
// contradicts itself (an operator as its own negator, a negator or selectivity class on an operator
// that does not return boolean, a commutator or negator already linked to another operator). A
// failed registration changes nothing. A host may bind a generic operator (a symbol the grammar does
// not rank), or a ranked symbol whose built-in meaning an overload extends (catalog.toml
// `overloadable_operators`) — never a closed comparison or pattern symbol.
export function registerHostOperator(
  reg: HostRegistration,
  functions: readonly FnSig[],
  overloadable: readonly string[],
  lexing: OperatorLexing,
  o: HostOperatorSpec,
): void {
  const symbol = o.symbol;
  if (!lexing.lexes(symbol)) {
    throw engineError("syntax_error", `"${symbol}" is not an operator`);
  }
  if (o.prefix === true) {
    registerHostPrefixOperator(reg, functions, lexing, o);
    return;
  }
  if (
    CLOSED_OPERATORS.includes(symbol) ||
    !(overloadable.includes(symbol) || lexing.generic(symbol))
  ) {
    throw engineError("feature_not_supported", `operator ${symbol} cannot be overloaded`);
  }
  const l = sigType(reg.types, o.left ?? "");
  const r = sigType(reg.types, o.right);
  const fn = functions.findIndex(
    (f) => f.name === o.function && concreteFn(f) && sameSig(f.argTypes, [l, r]),
  );
  if (fn < 0) {
    throw engineError(
      "undefined_function",
      `function ${o.function}(${sigName(l)}, ${sigName(r)}) does not exist`,
    );
  }
  if (hostOperatorIndex(reg, symbol, l, r) >= 0 || builtinOperatorAccepts(symbol, l, r)) {
    throw engineError(
      "duplicate_function",
      `operator ${symbol}(${sigName(l)}, ${sigName(r)}) already exists`,
    );
  }
  const selectivity = o.selectivity ?? "opaque";
  if (selectivity !== "opaque" && selectivity !== "match" && selectivity !== "matching") {
    throw engineError(
      "invalid_parameter_value",
      `operator ${symbol}: unknown selectivity class ${String(selectivity)}`,
    );
  }
  const boolResult = (f: number): boolean => functions[f]!.result === "boolean";
  const commutator = o.commutator ?? "";
  const negator = o.negator ?? "";
  if (!boolResult(fn)) {
    if (negator !== "") {
      throw engineError("invalid_function_definition", "only boolean operators can have negators");
    }
    if (selectivity !== "opaque") {
      throw engineError(
        "invalid_function_definition",
        "only boolean operators can have restriction selectivity",
      );
    }
  }
  const entry: HostOperatorEntry = {
    symbol,
    left: l,
    right: r,
    fn,
    commutator: "",
    negator: "",
    selectivity,
  };
  // The commutator and negator are validated before anything is recorded, so a failed registration
  // changes nothing (PostgreSQL's link fill-in, pg_operator.c OperatorUpd, without shell operators).
  let com = -1;
  let neg = -1;
  if (commutator !== "") {
    const self = commutator === symbol && sigEqual(l, r);
    if (!self) {
      com = hostOperatorIndex(reg, commutator, r, l);
      if (com < 0) {
        throw engineError(
          "undefined_function",
          `operator does not exist: ${sigName(r)} ${commutator} ${sigName(l)}`,
        );
      }
      const c = reg.operators[com]!.commutator;
      if (c !== "") {
        throw engineError(
          "invalid_function_definition",
          `commutator operator ${commutator} is already the commutator of operator ${c}`,
        );
      }
    }
    entry.commutator = commutator;
  }
  if (negator !== "") {
    if (negator === symbol) {
      throw engineError("invalid_function_definition", "operator cannot be its own negator");
    }
    neg = hostOperatorIndex(reg, negator, l, r);
    if (neg < 0) {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${sigName(l)} ${negator} ${sigName(r)}`,
      );
    }
    if (!boolResult(reg.operators[neg]!.fn)) {
      throw engineError("invalid_function_definition", "only boolean operators can have negators");
    }
    const n = reg.operators[neg]!.negator;
    if (n !== "") {
      throw engineError(
        "invalid_function_definition",
        `negator operator ${negator} is already the negator of operator ${n}`,
      );
    }
    entry.negator = negator;
  }
  if (com >= 0) reg.operators[com]!.commutator = symbol;
  if (neg >= 0) reg.operators[neg]!.negator = symbol;
  reg.operators.push(entry);
}

// registerHostPrefixOperator is registerHostOperator for a prefix operator: PostgreSQL's CREATE
// OPERATOR without LEFTARG. It has no commutator; a negator (the prefix operator of the symbol over
// the same operand) and a selectivity class need a boolean result, as for a binary operator.
function registerHostPrefixOperator(
  reg: HostRegistration,
  functions: readonly FnSig[],
  lexing: OperatorLexing,
  o: HostOperatorSpec,
): void {
  const symbol = o.symbol;
  if (!lexing.prefix(symbol)) {
    throw engineError(
      "feature_not_supported",
      `a prefix operator ${symbol} is not supported: the grammar parses no prefix form of ${symbol}`,
    );
  }
  const r = sigType(reg.types, o.right);
  const fn = functions.findIndex(
    (f) => f.name === o.function && concreteFn(f) && sameSig(f.argTypes, [r]),
  );
  if (fn < 0) {
    throw engineError("undefined_function", `function ${o.function}(${sigName(r)}) does not exist`);
  }
  if (hostOperatorIndex(reg, symbol, NONE_LEFT, r, true) >= 0 || builtinPrefixAccepts(symbol, r)) {
    throw engineError(
      "duplicate_function",
      `operator ${symbol}(NONE, ${sigName(r)}) already exists`,
    );
  }
  const selectivity = o.selectivity ?? "opaque";
  if (selectivity !== "opaque" && selectivity !== "match" && selectivity !== "matching") {
    throw engineError(
      "invalid_parameter_value",
      `operator ${symbol}: unknown selectivity class ${String(selectivity)}`,
    );
  }
  if ((o.commutator ?? "") !== "") {
    throw engineError("invalid_function_definition", "only binary operators can have commutators");
  }
  const boolResult = (f: number): boolean => functions[f]!.result === "boolean";
  const negator = o.negator ?? "";
  if (!boolResult(fn)) {
    if (negator !== "") {
      throw engineError("invalid_function_definition", "only boolean operators can have negators");
    }
    if (selectivity !== "opaque") {
      throw engineError(
        "invalid_function_definition",
        "only boolean operators can have restriction selectivity",
      );
    }
  }
  const entry: HostOperatorEntry = {
    symbol,
    left: NONE_LEFT,
    right: r,
    fn,
    commutator: "",
    negator: "",
    selectivity,
    prefix: true,
  };
  let neg = -1;
  if (negator !== "") {
    if (negator === symbol) {
      throw engineError("invalid_function_definition", "operator cannot be its own negator");
    }
    neg = hostOperatorIndex(reg, negator, NONE_LEFT, r, true);
    if (neg < 0) {
      throw engineError("undefined_function", `operator does not exist: ${negator} ${sigName(r)}`);
    }
    if (!boolResult(reg.operators[neg]!.fn)) {
      throw engineError("invalid_function_definition", "only boolean operators can have negators");
    }
    const n = reg.operators[neg]!.negator;
    if (n !== "") {
      throw engineError(
        "invalid_function_definition",
        `negator operator ${negator} is already the negator of operator ${n}`,
      );
    }
    entry.negator = negator;
  }
  if (neg >= 0) reg.operators[neg]!.negator = symbol;
  reg.operators.push(entry);
}

// hostOperatorIndex is the index of the host operator symbol over (left, right) in reg.operators —
// the prefix operator over (right) when prefix — or -1.
export function hostOperatorIndex(
  reg: HostRegistration,
  symbol: string,
  left: HostSig,
  right: HostSig,
  prefix = false,
): number {
  return reg.operators.findIndex(
    (x) =>
      x.symbol === symbol &&
      (x.prefix === true) === prefix &&
      (prefix || sigEqual(x.left, left)) &&
      sigEqual(x.right, right),
  );
}

// remapSig re-points a host signature type through an entry map (freezing / thawing a registry).
export function remapSig(t: HostSig, remap: Map<HostTypeEntry, HostTypeEntry>): HostSig {
  if (typeof t === "string") return t;
  return remap.get(t) ?? t;
}

// copyRegistration copies host type entries (and their opclasses) and re-points every signature in
// the casts and operators to the copies, so a builder and the environments it builds never share a
// mutable entry. remap receives the old → new entry map for the caller's functions.
export function copyRegistration(
  reg: HostRegistration,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): HostRegistration {
  const types: HostTypeEntry[] = [];
  for (const e of reg.types) {
    const c = e.clone();
    remap.set(e, c);
    types.push(c);
  }
  for (const c of types) {
    if (c.gist !== null) {
      const g = c.gist;
      c.gist = new HostGistEntry(
        g.name,
        g.ops.map((op) => ({ symbol: op.symbol, right: remapSig(op.right, remap) })),
        g.leafKey,
        g.union,
        g.consistent,
      );
    }
  }
  return {
    types,
    casts: reg.casts.map((c) => ({
      ...c,
      source: remapSig(c.source, remap),
      target: remapSig(c.target, remap),
    })),
    operators: reg.operators.map((o) => ({
      ...o,
      left: remapSig(o.left, remap),
      right: remapSig(o.right, remap),
    })),
  };
}
