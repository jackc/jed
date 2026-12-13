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
  type ScalarLayoutRow,
} from "./layout_gen.ts";
import {
  ALL_SCALAR_TYPES,
  type DecimalTypmod,
  isDecimal,
  isFloat,
  isInteger,
  isInterval,
  hostT,
  type ScalarType,
  scalarT,
  scalarTypeFromName,
  type TemporalTypmod,
  type Type,
} from "./types.ts";
import {
  type EngineCodec,
  engineCodecNamed,
  hostCodecError,
  validateStoredJsonPath,
  type InlineValueKind,
  type ClockLiteral,
  type ZoneInput,
  type ZoneReading,
  type SessionInput,
  type PreloadedDecimalIO,
  type PreloadedFloatIO,
  type PreloadedIntervalIO,
  type PreloadedJsonbIO,
  type PreloadedStringIO,
} from "./engine_codec.ts";
import { ENGINE_CODEC_ROWS } from "./kernels_gen.ts";
import { HOST_PREDICATE_OPERATORS } from "./operators.ts";
import type { CarriedValue, Value } from "./value.ts";
import type { TypeMod } from "./ast.ts";
import type { ResolvedType } from "./executor.ts";
import type { OperDef } from "./opdef.ts";
import { Decimal } from "./decimal.ts";
import type { Interval } from "./interval.ts";
import type { Typmod } from "./resolve.ts";
import type { JsonNode } from "./json.ts";
import type { InputZone, ZoneRef } from "./timezone.ts";
import type { HostFuncEntry } from "./extension.ts";
import type { HostSlot } from "./host_signature.ts";
import type { HostContext } from "./host_context.ts";
import { builtinTier, type ReservedTier } from "./reserved_tier.ts";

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

// A bytes-class type can read identifiers as well as integers. Integers arrive in decimal form.
export type HostTextTypmodIn = (mods: string[]) => number;

type HostTypmodReader =
  | { in: HostTypmodIn; textIn?: never }
  | { textIn: HostTextTypmodIn; in?: never };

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

// HostTypmodInput reads a bytes-class type's text under a declared typmod (spec/design/host-types.md
// §2.5), PostgreSQL's typinput(text, typioparam, typmod): it replaces the input followed by
// typmod_apply wherever text is read into a use declared with a typmod. It throws to fail, as
// HostTypeInput does, and must be a pure function of its arguments.
export type HostTypmodInput = (text: string, typmod: number) => Uint8Array;

// HostIntTypmodInput is HostTypmodInput for an integer-class type: it returns the value.
export type HostIntTypmodInput = (text: string, typmod: number) => bigint;

// HostSessionInput is a bytes-class type's session-reading input (spec/design/host-types.md §5.1): it
// reads text as HostTypeInput does, and may read the session time zone, the input collation and the
// transaction clock through ctx (HostContext.timeZoneOffset, collation, transactionTime), which makes
// the type's input STABLE, as timestamptz's is. It must be a pure function of its arguments and what
// it reads through ctx; the random source is not readable (SQLSTATE 38004). ctx is valid only during
// the call.
export type HostSessionInput = (ctx: HostContext, text: string) => Uint8Array;

// HostIntSessionInput is HostSessionInput for an integer-class type: it returns the value.
export type HostIntSessionInput = (ctx: HostContext, text: string) => bigint;

// HostSessionTypmodInput is a bytes-class type's typmod-aware input that reads the session: a
// HostTypmodInput taking the context of a HostSessionInput.
export type HostSessionTypmodInput = (ctx: HostContext, text: string, typmod: number) => Uint8Array;

// HostIntSessionTypmodInput is HostSessionTypmodInput for an integer-class type.
export type HostIntSessionTypmodInput = (ctx: HostContext, text: string, typmod: number) => bigint;

// HostFloatInput parses a float-class type's text form into its value (host-types.md §2.1,
// builtin-registration.md §7 step 6c item 6d): a number, which a float32 class rounds to binary32. It
// throws to fail, as HostTypeInput does, and must be a pure function of text.
export type HostFloatInput = (text: string) => number;

// HostFloatOutput renders a float-class type's value as text. It must be a pure function of v.
export type HostFloatOutput = (v: number) => string;

// HostDecimalInput parses a decimal-class type's text form into its value; a value beyond the
// decimal class's limits is SQLSTATE 22003. It throws to fail and must be a pure function of text.
export type HostDecimalInput = (text: string) => Decimal;

// HostDecimalOutput renders a decimal-class type's value as text. It must be a pure function of v.
export type HostDecimalOutput = (v: Decimal) => string;

// HostIntervalInput parses an interval-class type's text form into its value. It throws to fail and
// must be a pure function of text.
export type HostIntervalInput = (text: string) => Interval;

// HostIntervalOutput renders an interval-class type's value as text. It must be a pure function of v.
export type HostIntervalOutput = (v: Interval) => string;

// HostJsonbInput parses a jsonb-class type's text form into its value, a canonical node tree (object
// members sorted and unique, as jsonb_in builds them). It throws to fail and must be a pure function
// of text.
export type HostJsonbInput = (text: string) => JsonNode;

// HostJsonbOutput renders a jsonb-class type's value as text. It must be a pure function of v.
export type HostJsonbOutput = (v: JsonNode) => string;

// HostFloatTypmodApply, HostDecimalTypmodApply, HostIntervalTypmodApply and HostJsonbTypmodApply are
// HostTypmodApply for a float, decimal, interval or jsonb class: they take and return the value.
export type HostFloatTypmodApply = (v: number, typmod: number, explicit: boolean) => number;
export type HostDecimalTypmodApply = (v: Decimal, typmod: number, explicit: boolean) => Decimal;
export type HostIntervalTypmodApply = (v: Interval, typmod: number, explicit: boolean) => Interval;
export type HostJsonbTypmodApply = (v: JsonNode, typmod: number, explicit: boolean) => JsonNode;

// HostClassOf is a type's class rule (spec/design/host-types.md §2.5; layout-classes.md §13.7 7i): the
// layout class a use declared with typmod stores in, as a `class` string of HostTypeSpec ("int16",
// "bytes(3)", "varbytes", …). It must be a pure function of typmod and may name only a class of the
// registered class's value form — int16, int32 or int64 for an integer type, bytes(n) or varbytes for
// a bytes type.
export type HostClassOf = (typmod: number) => string;

// HostTypmodSpec is a type's type modifier (host-types.md §2.5): `in` reads the modifiers written
// after the name (`textIn` instead for a bytes type accepting identifiers), `out` renders a typmod
// after the name, and `apply` coerces a value to a typmod wherever one is declared or cast to —
// over the body for a bytes class, over the bigint for an
// integer class. All three are required together. `classOf`, optional, is the type's class rule
// (§2.5, format v73): a use declared with a typmod — a column, composite field, array element or
// domain base written `t(3)` — stores, keys and indexes its values in classOf(3)'s class, while its
// values keep the registered class's form, equality and order everywhere else. registerType rejects
// it without in/out/apply, with a custom key or not comparable (22023), and registerGistOpclass a
// type that has one.
//
// `input`, optional, is the type's typmod-aware input (§2.5, builtin-registration.md §7 step 6c item
// 6c): a typed or cast literal `t(3) '…'`, a cast of text to `t(3)`, a store of text into a `t(3)` use
// and a record or array text read under a declared typmod read the text with it, in place of the
// input followed by `apply`; a value that is not text still takes `apply`. `sessionInput` is the same
// input reading the session through its context, as the registration's sessionInput does; it makes
// the type's input STABLE. Not both (22023).
export type HostTypmodSpec<A, I = never, S = never> = {
  out: HostTypmodOut;
  apply: A;
  classOf?: HostClassOf;
  input?: I;
  sessionInput?: S;
} & (HostTypmodApply extends A ? HostTypmodReader : { in: HostTypmodIn; textIn?: never });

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
export type HostTypeSpec =
  | HostBytesTypeSpec
  | HostIntTypeSpec
  | HostBoolTypeSpec
  | HostFloatTypeSpec
  | HostDecimalTypeSpec
  | HostIntervalTypeSpec
  | HostJsonbTypeSpec;

// HostCodecTypeSpec registers a type whose text input and output are the named engine type codec
// `codec` (spec/functions/kernels.toml [[codec]], builtin-registration.md §3.6 item 1; host-types.md
// §2): its layout class is the codec's, and its values are of that class's host form — a body for
// bytes(n) and varbytes, a bigint for an integer class, a boolean for bool. engineCodecs() lists the
// codecs offered; naming one that does not exist is SQLSTATE 42883 at registration, and one not
// offered to a host type 0A000. A type can supply a typmod when the codec does not bring one.
// Its apply function takes the codec's lane value. The codec still supplies all text input.
// `key` and `comparable: false` are varbytes only, as for HostBytesTypeSpec. registerType takes
// it as an overload beside HostTypeSpec, so a HostTypeSpec literal keeps its contextual typing.
//
// `storedRange`, optional, is a stored-range check on a type naming an integer codec, as on
// HostIntTypeSpec; time_io brings its own (0 … 24:00:00), so one beside it is 22023.
export interface HostCodecTypeSpec {
  name: string;
  componentId: string;
  codec: string;
  version?: number;
  typmod?: HostTypmodSpec<
    | HostTypmodApply
    | HostIntTypmodApply
    | HostFloatTypmodApply
    | HostDecimalTypmodApply
    | HostIntervalTypmodApply
    | HostJsonbTypmodApply
  >;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  storedRange?: (v: bigint) => boolean;
}

// HostTypeKey is a host type's custom key (spec/design/host-types.md §2.3): a total function of a
// value's body whose bytes order and equate the type's values. It cannot fail and must be pure.
export type HostTypeKey = (body: Uint8Array) => Uint8Array;

// HostBytesTypeSpec registers a type of a bytes class: varbytes or bytes(n). A varbytes type may
// compare by a custom `key` instead of its body, or set `comparable: false` to have no equality or
// order at all, as json has none (host-types.md §2.3); not both, and neither on bytes(n) (22023).
//
// `sessionInput`, optional, is a session-reading input (host-types.md §5.1, builtin-registration.md
// §4 C2) in place of `input`, which may then be omitted: every cast, literal, store and bound
// parameter reads text with it, passing the session context. Its input is STABLE, as timestamptz's
// is: a literal whose read consulted the session (a context read of the time zone, the input
// collation or the transaction clock) is not folded into a cached plan and is not admitted in an
// index expression or predicate or a generated column (SQLSTATE 42P17), and a cast of text to the
// type is STABLE; a literal that read nothing stays immutable. The output stays pure.
export interface HostBytesTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class?: "varbytes" | `bytes(${number})`;
  input?: HostTypeInput;
  sessionInput?: HostSessionInput;
  output: HostTypeOutput;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostTypmodApply, HostTypmodInput, HostSessionTypmodInput>;
}

// HostIntTypeSpec registers a type of an integer class. `key` and `comparable: false` are varbytes
// only (22023 here, host-types.md §2.3). `sessionInput` is HostBytesTypeSpec's, returning the value.
//
// `storedRange`, optional, is a stored-range check (builtin-registration.md §7 step 6c item 6d, A-3),
// as time's 0 … 24:00:00 is time_io's: a value decoded from storage that it rejects is SQLSTATE
// XX001 (a corrupt file), never a value. It must be a pure function of v and accept every value the
// type's input and kernels produce. On a class but an integer one it is 22023.
export interface HostIntTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "int16" | "int32" | "int64";
  input?: HostIntInput;
  sessionInput?: HostIntSessionInput;
  output: HostIntOutput;
  key?: HostTypeKey;
  comparable?: boolean;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostIntTypmodApply, HostIntTypmodInput, HostIntSessionTypmodInput>;
  storedRange?: (v: bigint) => boolean;
}

// HostFloatTypeSpec, HostDecimalTypeSpec, HostIntervalTypeSpec and HostJsonbTypeSpec register a type
// of the float32 or float64, decimal, interval or jsonb class (host-types.md §2.1,
// builtin-registration.md §7 step 6c item 6d): its values are the class's built-in value (a number,
// a Decimal, an Interval, a JsonNode), stored, keyed, indexed, compared and estimated as the built-in
// type of the class (f32 or f64, decimal, interval, jsonb), but it is not that type — no function,
// operator or cast of the built-in applies to it but the I/O casts. A float32 type's values round to
// binary32 where they enter the engine. Such a type takes a typmod in its lane form (`apply` over the
// value), but no session or typmod-aware input and no class rule (22023), no custom key or `comparable:
// false` (varbytes only, 22023), and no GiST opclass of its own (0A000). A jsonb-class type is not a
// key nor a GIN column (0A000, as jsonb's GIN is jsonb's own), and a decimal-class one no GiST column
// (0A000, as decimal is not). Build values with hostFloatValue / hostDecimalValue / hostIntervalValue
// / hostJsonbValue and read them with hostFloat / hostDecimal / hostInterval / hostJsonb.
export interface HostFloatTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "float32" | "float64";
  input: HostFloatInput;
  output: HostFloatOutput;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostFloatTypmodApply>;
}

export interface HostDecimalTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "decimal";
  input: HostDecimalInput;
  output: HostDecimalOutput;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostDecimalTypmodApply>;
}

export interface HostIntervalTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "interval";
  input: HostIntervalInput;
  output: HostIntervalOutput;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostIntervalTypmodApply>;
}

export interface HostJsonbTypeSpec {
  name: string;
  componentId: string;
  version?: number;
  class: "jsonb";
  input: HostJsonbInput;
  output: HostJsonbOutput;
  category?: string;
  preferred?: boolean;
  typmod?: HostTypmodSpec<HostJsonbTypmodApply>;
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
// (format.md *Type directory entry*); bit 7 is HOST_FLAG_DEC_PACK.
export const HOST_FLAG_GIST = 0x40;

// HOST_FLAG_DEC_PACK is a type directory entry's flags bit 7 (format v89; builtin-registration.md §7
// step 7f): a decimal-class host type naming decimal_io, so its typmod is numeric(p,s)'s packing and a
// table column declared with one stores in numeric(p,s)'s 2-, 4-, 8- or 16-byte slot (catalog.ts
// storeColType). XX001 on any other class or on a preloaded entry.
export const HOST_FLAG_DEC_PACK = 0x80;

// A host type's kind (host-types.md §2.3) and its descriptor flags bits 0–4 (§8, format v69).
export const HOST_KIND_CLASS = 0;
export const HOST_KIND_CUSTOM_KEY = 0x07; // custom equality, order and key
export const HOST_KIND_NOT_COMPARABLE = 0x18; // not equatable, not orderable
export const HOST_KIND_MASK = 0x1f;

// HostLayout is a host type's recorded layout: its class byte, its bytes(n) width (0 otherwise),
// whether it registers its own GiST opclass (the descriptor's flags bit 6) and its kind (bits 0–4).
// decPack is the flags bit 7 (HOST_FLAG_DEC_PACK, format v89): a decimal-class type naming
// decimal_io; absent means false.
export type HostLayout = {
  classCode: number;
  width: number;
  gist: boolean;
  kind: number;
  decPack?: boolean;
};

// layoutGistScalar reports whether the scalar `=` GiST opclass serves a column of a host type of this
// recorded layout: the type registers no opclass of its own and its class has a constant key width
// (int*, bool, bytes(n), interval and the floats; host-types.md §4, gist.md §6; builtin-registration.md
// §7 step 6c item 6d).
export function layoutGistScalar(l: HostLayout): boolean {
  if (l.gist) return false;
  const c = HOST_CLASS_OF_CODE.get(l.classCode);
  return (
    c === "int16" ||
    c === "int32" ||
    c === "int64" ||
    c === "bool" ||
    c === "bytes" ||
    c === "interval" ||
    c === "float32" ||
    c === "float64"
  );
}

// layoutKeyable is HostTypeEntry.keyable for a recorded host type use: its kind and class are the
// descriptor's.
export function layoutKeyable(l: HostLayout): boolean {
  return l.kind !== HOST_KIND_NOT_COMPARABLE && HOST_CLASS_OF_CODE.get(l.classCode) !== "jsonb";
}

// layoutInClass reports a recorded host type use of class c (layout-classes.md §13.7 7j item 5: no
// host type may claim the jsonb class, so a rule stated on it is jsonb's alone).
export function layoutInClass(l: HostLayout, c: LayoutClass): boolean {
  return HOST_CLASS_OF_CODE.get(l.classCode) === c;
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
  if (l.decPack === true) name += " with numeric(p,s) slots";
  return name;
}

// HostGistOperatorSpec is one operator a GiST opclass accelerates: a host operator registered with
// this symbol, the opclass's type on the left, and `right` on the right.
export interface HostGistOperatorSpec {
  symbol: string;
  right: string;
}

// A lossy GiST strategy for one concrete, strict, immutable boolean overload (§7.2.1).
// Positions are zero-based. prepare receives the other arguments in declaration order
// once per lookup. Its test may admit extra rows, and null admits every candidate.
export interface HostGistPredicate {
  name: string;
  args: string[];
  indexedArgs: number[];
  prepare: (indexedArg: number, values: Value[]) => ((bound: Uint8Array) => boolean) | null;
}

// A distance strategy for a strict immutable binary f64 operator (§7.2.2).
// prepare receives the converted non-NULL probe. The lower bound must not
// overestimate any exact distance, and must be -Infinity if a call could
// fail. Returning null (or NaN for a bound) forces exhaustive rechecks.
export interface HostGistOrder {
  symbol: string;
  right: string;
  prepare: (probe: Value) => ((bound: Uint8Array) => number) | null;
}

// HostGistOpclassSpec is a GiST operator class for a host type (host-types.md §7). The index stores
// a bound for every row (leafKey of its body, the body itself by default) and, for every subtree, a
// bound covering its rows (union). A query `col SYMBOL q` descends only into subtrees whose bound is
// consistent with q, and every row found is rechecked by evaluating the operator.
export interface HostGistOpclassSpec {
  name: string;
  operators?: HostGistOperatorSpec[];
  predicateBounds?: HostGistPredicate[];
  ordering?: HostGistOrder[];
  leafKey?: (body: Uint8Array) => Uint8Array;
  union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  // Enables pruning on removal. For every nonempty cover P and every leaf L
  // below it, union(P, L) must equal P byte for byte, even for a single leaf.
  canonicalUnion?: boolean;
  // Required for search operators. Predicate and distance strategies have their own tests.
  consistent?: (bound: Uint8Array, symbol: string, query: Value) => boolean;
  // componentId and version identify the opclass's routines, which a GiST index over it records
  // (builtin-registration.md §7 step 7c): a reopen under another identity or version makes the
  // index unusable until REINDEX. Absent (or "" and 0) take the type's own.
  componentId?: string;
  version?: number;
}

// GinSearchMode is how a host GIN opclass's query terms combine (builtin-registration.md §7 step 7e;
// PostgreSQL's GIN search modes): "any" — a row holding any of the terms is a candidate, no terms
// match nothing; "all" — a row holding every term is a candidate, no terms make every row one;
// "everything" — every row is a candidate (the index cannot narrow the query).
export type GinSearchMode = "any" | "all" | "everything";

// HostGinOpclassSpec is a GIN operator class for a host type that is not an array
// (builtin-registration.md §7 step 7e; host-types.md §7.4): the index holds, for every row, the terms
// extractValue yields from its value, and answers `col SYMBOL query` from the terms extractQuery
// yields. jed sorts and deduplicates terms by their bytes and rechecks every candidate row with the
// operator, so a term set that is too wide costs work, never a wrong row. A bytes-class type's
// routines see its body; an integer- or bool-class type's its key bytes, as a GiST opclass's do.
export interface HostGinOpclassSpec {
  // The opclass name, accepted after the column in CREATE INDEX … USING gin (col name).
  name: string;
  // The operators the index can accelerate: each a registered host operator (symbol, the type,
  // right).
  operators?: HostGistOperatorSpec[];
  // The terms of one stored value (in any order; duplicates are dropped).
  extractValue: (body: Uint8Array) => Uint8Array[];
  // The terms a row must hold to satisfy `value SYMBOL query`, and how they combine.
  extractQuery: (symbol: string, query: Value) => { terms: Uint8Array[]; mode: GinSearchMode };
  // componentId and version identify the opclass's routines, which a GIN index over it records: a
  // reopen under another identity or version makes the index unusable until REINDEX. Absent (or ""
  // and 0) take the type's own.
  componentId?: string;
  version?: number;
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

// Preload is what makes an entry one of jed's preloaded types (host-types.md §2.2): a role type's
// scalar (the ScalarType the catalog names; a non-role type's name is the catalog slot its intrinsic
// functions, operators and casts name, builtin-registration.md §7 step 6c item 6b), whether its values keep their built-in inline form (every preloaded type but uuid
// and bytea, layout-classes.md §13.7 7b item 6, 7c item 4, 7d item 4, 7f item 3, 7g item 5, 7h item
// 5, 7j item 6) rather than being host values (uuid, bytea), and, for a type that takes a typmod, its
// packing into a type reference's i32 (§13.8 item 5; format.md *Type reference*).
export type Preload = {
  // The type's own scalar member; null for a built-in with none (uuid, bytea), which is its entry
  // alone (builtin-registration.md §3.6 item 5).
  scalar: ScalarType | null;
  inline?: boolean;
  // The value kind its codec names for an inline-only type (EngineCodec.valueKind).
  valueKind?: InlineValueKind;
  // Its codec's cast rules (EngineCodec.sessionInput, castIdentityBare).
  sessionInput?: SessionInput;
  castIdentityBare?: boolean;
  // Its codec's literal, stored-range and typmod rules (EngineCodec.selectLiteral, storedValid,
  // inlineTypmod, declTypmod).
  selectLiteral?: boolean;
  storedValid?: (v: bigint) => boolean;
  inlineTypmod?: (v: Value, tm: TypmodParts) => Value;
  declTypmod?: (tm: TypeMod) => TypmodParts;
  typmodInput?: (text: string, tm: TypmodParts) => Value;
  clockLiteral?: ClockLiteral;
  zoneInput?: ZoneInput;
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

// typmodPartsEmpty reports a typmod with none of its parts.
export function typmodPartsEmpty(tm: TypmodParts): boolean {
  return tm.decimal === null && tm.varcharLen === null && tm.temporal === null;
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

// preloadedDirFlags is a preloaded type's type-directory flags from its scalars.toml rules
// (layout-classes.md §13.8 item 3): bits 0–2 for a custom equality, order and key, bits 3–4 for no
// equality and no order.
function preloadedDirFlags(id: string): number {
  const row = SCALAR_LAYOUTS.find((r) => r.id === id)!;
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
  // component is the extension-level component that registered the type, which owns its casts and
  // GiST opclass (builtin-registration.md D1 item 5, component_order.ts); distinct from componentId,
  // the type's persisted identity.
  component = "";
  readonly version: number;
  readonly input: HostTypeInput | null;
  readonly output: HostTypeOutput | null;
  // One default GiST class and optionally additional classes selected explicitly by name.
  gist: HostGistEntry | null;
  namedGist?: Map<string, HostGistEntry>;
  // The type's own GIN opclass (builtin-registration.md §7 step 7e), or null; set like gist.
  gin: HostGinEntry | null = null;
  // The reason the type cannot be used ("" for a registered type).
  readonly unavailable: string;
  // The layout class as its descriptor byte (host-types.md §8) and, for bytes(n), its width.
  readonly classCode: number;
  readonly width: number;
  // A placeholder's recorded descriptor bit 6; a registered entry answers from gist (ownGist).
  readonly gistFlag: boolean;
  // decPack is the type directory's flags bit 7 (builtin-registration.md §7 step 7f): a decimal-class
  // host type that names decimal_io, so its typmod is numeric(p,s)'s packing and a table column
  // declared with one takes numeric(p,s)'s fixed-width slot (catalog.ts storeColType). A registered
  // entry sets it from its codec, a placeholder from its recorded descriptor, so the slot decodes
  // without the registration (host-types.md §9).
  readonly decPack: boolean;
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
  // valueKind is an inline-only preloaded type's value kind, its codec's ("text", "bpchar", "json",
  // "jsonpath", "jsonb"); null for every other entry.
  readonly valueKind: InlineValueKind | null;
  // sessionInput and castIdentityBare are its codec's cast rules (EngineCodec): jsonpath's
  // session-aware, metered compile and its node-free identity cast; null and false for every other
  // entry.
  readonly sessionInput: SessionInput | null;
  readonly castIdentityBare: boolean;
  // selectLiteral and storedValid are its codec's (EngineCodec): a bare string literal an INSERT ...
  // SELECT list projects adapts to it, and the range its stored integer-class body must hold.
  readonly selectLiteral: boolean;
  readonly storedValid: ((v: bigint) => boolean) | null;
  // inlineTypmod is its codec's rule applying a declared typmod to an inline value (time(p)'s
  // rounding), and declTypmodIn its declared-typmod rule; null for a type whose typmod is applied
  // elsewhere or that takes none.
  readonly inlineTypmod: ((v: Value, tm: TypmodParts) => Value) | null;
  readonly declTypmodIn: ((tm: TypeMod) => TypmodParts) | null;
  // typmodInput is its codec's input under a declared typmod (an interval read under its qualifier,
  // interval.md §6.1); null where the typmod applies after the input.
  readonly typmodInput: ((text: string, tm: TypmodParts) => Value) | null;
  // zoneInput is its codec's input under the session's time zone (timestamptz's, EngineCodec); null
  // for every other entry.
  readonly zoneInput: ZoneInput | null;
  // clockLiteral is its codec's classification of a literal naming the transaction clock (date's
  // 'today'); null for none.
  readonly clockLiteral: ClockLiteral | null;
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
  // placeholder), and a role type's scalar (null otherwise) — host-types.md §2.2. A non-role
  // preloaded type's name is the catalog slot its intrinsics name (builtin-registration.md §7 step
  // 6c item 6b).
  readonly isPreloaded: boolean;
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
  // The type's modifier (host-types.md §2.5), including its integer or text reader.
  readonly hostModifier: HostEntryTypmod | null;
  readonly typmodOut: HostTypmodOut | null;
  readonly typmodApply: HostTypmodApply | null;
  readonly intTypmodApply: HostIntTypmodApply | null;
  // classRule is the type's class rule (HostTypmodSpec.classOf, layout-classes.md §13.7 7i): the class
  // a use with a typmod stores in. null when every use takes the registered class (and on a
  // placeholder, which carries the class its descriptor records).
  readonly classRule: HostClassOf | null;
  // hostTypmodInput or hostIntTypmodInput is a registered type's typmod-aware input (host-types.md
  // §2.5, builtin-registration.md §7 step 6c item 6c, A-2), in its class's lane form; it takes the
  // session context when typmodReadsSession (null otherwise). null for none.
  readonly hostTypmodInput: EntrySessionTypmodInput | null;
  readonly hostIntTypmodInput: EntryIntSessionTypmodInput | null;
  readonly typmodReadsSession: boolean;
  // hostSessionInput or hostIntSessionInput is a registered type's session-reading input
  // (host-types.md §5.1, C2), which replaces input / intInput wherever text is read; null for none.
  readonly hostSessionInput: HostSessionInput | null;
  readonly hostIntSessionInput: HostIntSessionInput | null;
  // zoneOutput marks a type whose value renders in the session time zone wherever the engine renders
  // a timestamptz in it (timezones.md §9.5): a host type naming timestamptz_io, whose codec's session
  // output is timestamptz_out (§7 step 6c item 6c). Its output (hostOutput) renders in UTC where no
  // session is in scope.
  readonly zoneOutput: boolean;
  // classInput, classOutput, classTypmodApply and classTypmodInput are a host-registered type's of the
  // float32, float64, decimal, interval or jsonb class (builtin-registration.md §7 step 6c item 6d),
  // each over its class's built-in value (CarriedValue; an f32's for float32): its input, output and
  // typmod_apply, and the typmod input interval_io brings. null for every other entry.
  readonly classInput: ((text: string) => CarriedValue) | null;
  readonly classOutput: ((c: CarriedValue) => string) | null;
  readonly classTypmodApply: HostClassTypmodApply | null;
  readonly classTypmodInput: ((text: string, tm: number) => CarriedValue) | null;
  // carriesClass marks a host type of a float, decimal, interval or jsonb class whose values are host
  // values carrying its class's built-in value (hostCarried): every one but a built-in's own entry,
  // whose values keep their inline kind.
  readonly carriesClass: boolean;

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
    forms: HostInputForms | null = null,
    lanes: HostClassLanes | null = null,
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
    this.decPack = layout.decPack === true;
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
    this.carrier = CARRIER[this.cls] ?? "varbytes";
    this.isPreloaded = preload !== null;
    this.scalar = preload?.scalar ?? null;
    this.dirFlags = preload === null ? 0 : preloadedDirFlags(name);
    this.typmodPacking = preload?.typmod ?? null;
    this.inline = preload?.inline === true;
    this.valueKind = preload?.valueKind ?? null;
    this.sessionInput = preload?.sessionInput ?? null;
    this.castIdentityBare = preload?.castIdentityBare === true;
    this.selectLiteral = preload?.selectLiteral === true;
    this.storedValid = preload?.storedValid ?? lanes?.storedValid ?? null;
    this.inlineTypmod = preload?.inlineTypmod ?? null;
    this.declTypmodIn = preload?.declTypmod ?? null;
    this.typmodInput = preload?.typmodInput ?? null;
    this.clockLiteral = preload?.clockLiteral ?? null;
    this.zoneInput = preload?.zoneInput ?? forms?.zoneInput ?? null;
    this.hostTypmodInput = forms?.typmodInput ?? null;
    this.hostIntTypmodInput = forms?.intTypmodInput ?? null;
    this.typmodReadsSession = forms?.typmodReadsSession === true;
    this.hostSessionInput = forms?.sessionInput ?? null;
    this.hostIntSessionInput = forms?.intSessionInput ?? null;
    this.zoneOutput = forms?.zoneOutput === true;
    this.kind = layout.kind;
    this.key = key;
    this.customKey = layout.kind === HOST_KIND_CUSTOM_KEY;
    this.comparable = layout.kind !== HOST_KIND_NOT_COMPARABLE;
    this.category = category;
    this.preferred = preferred;
    this.hostModifier = typmod;
    this.typmodOut = typmod?.out ?? null;
    this.typmodApply = typmod?.apply ?? null;
    this.intTypmodApply = typmod?.intApply ?? null;
    this.classRule = typmod?.classOf ?? null;
    this.classTypmodApply = typmod?.classApply ?? null;
    this.classInput = lanes?.input ?? null;
    this.classOutput = lanes?.output ?? null;
    this.classTypmodInput = lanes?.typmodInput ?? null;
    this.carriesClass = preload === null && CARRIED_CLASSES.has(this.cls);
  }

  // hasTypmod reports a type that registers a type modifier (host-types.md §2.5).
  hasTypmod(): boolean {
    return this.hostModifier !== null;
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

  // scalarMember reports a built-in type with a scalar member, which every scalar accessor reads (a
  // role type, and each built-in not yet retired; builtin-registration.md §3.6 item 5).
  scalarMember(): boolean {
    return this.isPreloaded && this.scalar !== null;
  }

  // selectLiteralAdapts reports a type a bare string literal in an INSERT ... SELECT list adapts to
  // (grammar.md §24): every host type and every built-in entry with a class codec, and an inline one
  // whose codec says so (the datetime types); any other inline one (json, jsonb, jsonpath:
  // builtin-registration.md §3.6 item 5) takes it as text and is 42804, as its scalar was.
  selectLiteralAdapts(): boolean {
    return !this.inline || this.selectLiteral;
  }

  // declTypmod validates a typmod declared on a built-in with no scalar member by its codec's rule
  // (time(p): 0..6, reduced to 6 above); 0A000 for a type that takes none.
  declTypmod(tm: TypeMod): TypmodParts {
    if (this.declTypmodIn === null || this.inlineTypmod === null) {
      throw engineError(
        "feature_not_supported",
        "a type modifier is not supported for type " + this.name,
      );
    }
    return this.declTypmodIn(tm);
  }

  // clockRelative reports a literal of the type naming a moment of the transaction clock (date's
  // 'today', 'now', 'tomorrow', 'yesterday'; not 'epoch', a constant — date.md §6).
  clockRelative(text: string): boolean {
    if (this.clockLiteral === null) return false;
    const sp = this.clockLiteral(text);
    return sp !== null && !sp.epoch;
  }

  // clockSpecial reports a literal of the type naming the transaction clock or its constant 'epoch'
  // (date.md §6).
  clockSpecial(text: string): boolean {
    return this.clockLiteral !== null && this.clockLiteral(text) !== null;
  }

  // readUnderTypmod reads text as a value of the type under declared typmod tm (and host typmod
  // hostTm, null for none): its codec's typmod input where it has one (an interval under its
  // qualifier, interval.md §6.1), a host type's typmod input under hostTm (host-types.md §2.5), else
  // its input in a session iz (parseTypeInputIn), with the typmod then applied (timestamp(p) and
  // time(p) round, timestamp.md §8).
  readUnderTypmod(
    text: string,
    tm: TypmodParts | null,
    iz: InputZone | undefined,
    hostTm: number | null = null,
  ): Value {
    if (this.typmodInput !== null && tm !== null && !typmodPartsEmpty(tm)) {
      return this.typmodInput(text, tm);
    }
    if (hostTm !== null && this.hasTypmodInput()) return readTypmodInput(this, text, hostTm, iz);
    return this.applyInlineTypmod(parseTypeInputIn(this, text, iz), tm);
  }

  // readsSession reports a type whose input reads the session (its casing table or its time zone): a
  // codec with a session input or a zone input, or a host type with a session-reading input or typmod
  // input (host-types.md §5.1, C2).
  readsSession(): boolean {
    return this.sessionInput !== null || this.zoneInput !== null || this.stableInput();
  }

  // stableInput reports a type whose input is STABLE (host-types.md §5.1, builtin-registration.md §4
  // C2): a host type with a session-reading input or typmod input, or one naming timestamptz_io (its
  // zone input). A cast of runtime text to it is then STABLE, never folded and not admitted where an
  // immutable expression is required. jsonpath's codec reads the casing table but stays immutable,
  // as PostgreSQL declares jsonpath_in (§7 step 6c item 6c records it for a decision).
  stableInput(): boolean {
    return (
      this.hostSessionInput !== null ||
      this.hostIntSessionInput !== null ||
      this.typmodReadsSession ||
      (this.zoneInput !== null && !this.isPreloaded)
    );
  }

  // hasTypmodInput reports a host type with a typmod-aware input (host-types.md §2.5, A-2), a carried
  // class's codec's among them (interval_io's).
  hasTypmodInput(): boolean {
    return (
      this.hostTypmodInput !== null ||
      this.hostIntTypmodInput !== null ||
      this.classTypmodInput !== null
    );
  }

  // classLanes is the entry's carried-class forms and stored range as the constructor takes them, or
  // null.
  classLanes(): HostClassLanes | null {
    if (
      this.classInput === null &&
      this.classOutput === null &&
      this.classTypmodInput === null &&
      (this.storedValid === null || this.isPreloaded)
    ) {
      return null;
    }
    return {
      input: this.classInput,
      output: this.classOutput,
      typmodInput: this.classTypmodInput,
      storedValid: this.isPreloaded ? null : this.storedValid,
    };
  }

  // inputForms is the registration's input forms as the constructor takes them, or null.
  inputForms(): HostInputForms | null {
    if (
      !this.hasTypmodInput() &&
      this.hostSessionInput === null &&
      this.hostIntSessionInput === null &&
      !this.zoneOutput &&
      (this.zoneInput === null || this.isPreloaded)
    ) {
      return null;
    }
    return {
      typmodInput: this.hostTypmodInput,
      intTypmodInput: this.hostIntTypmodInput,
      typmodReadsSession: this.typmodReadsSession,
      sessionInput: this.hostSessionInput,
      intSessionInput: this.hostIntSessionInput,
      zoneInput: this.isPreloaded ? null : this.zoneInput,
      zoneOutput: this.zoneOutput,
    };
  }

  // applyInlineTypmod applies a declared typmod tm to a built-in's inline value v by its codec's rule
  // (time(p) rounds, time.md §4); v unchanged when the type has none or tm is empty.
  applyInlineTypmod(v: Value, tm: TypmodParts | null): Value {
    if (this.inlineTypmod === null || tm === null) return v;
    if (tm.decimal === null && tm.varcharLen === null && tm.temporal === null) return v;
    return this.inlineTypmod(v, tm);
  }

  // keyable reports a type with a key encoding: a comparable one, but not one of the jsonb class,
  // which has an equality and no key yet — kept by name of the class (layout-classes.md §13.7 7j
  // item 3).
  keyable(): boolean {
    return this.comparable && this.cls !== "jsonb";
  }

  // typmodOf is the reference typmod of a preloaded type's use declared with tm (layout-classes.md
  // §13.8 item 5): −1 for a type that takes none.
  typmodOf(tm: TypmodParts): number {
    return this.typmodPacking === null ? -1 : this.typmodPacking.pack(tm);
  }

  gistClass(name?: string): HostGistEntry | null {
    if (!name || name === this.gist?.name) return this.gist;
    return this.namedGist?.get(name) ?? null;
  }

  // clone copies the registration (the opclasses are re-pointed by the caller).
  clone(): HostTypeEntry {
    const c = this.cloneEntry();
    c.component = this.component;
    c.gin = this.gin;
    if (this.namedGist) c.namedGist = new Map(this.namedGist);
    return c;
  }

  private cloneEntry(): HostTypeEntry {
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
            scalar: this.scalar,
            inline: this.inline,
            ...(this.valueKind !== null ? { valueKind: this.valueKind } : {}),
            ...(this.sessionInput !== null ? { sessionInput: this.sessionInput } : {}),
            ...(this.castIdentityBare ? { castIdentityBare: true } : {}),
            ...(this.selectLiteral ? { selectLiteral: true } : {}),
            ...(this.storedValid !== null ? { storedValid: this.storedValid } : {}),
            ...(this.inlineTypmod !== null ? { inlineTypmod: this.inlineTypmod } : {}),
            ...(this.declTypmodIn !== null ? { declTypmod: this.declTypmodIn } : {}),
            ...(this.typmodInput !== null ? { typmodInput: this.typmodInput } : {}),
            ...(this.clockLiteral !== null ? { clockLiteral: this.clockLiteral } : {}),
            ...(this.zoneInput !== null ? { zoneInput: this.zoneInput } : {}),
            ...(this.typmodPacking !== null ? { typmod: this.typmodPacking } : {}),
          }
        : null,
      this.key,
      this.category,
      this.preferred,
      this.hostModifier,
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
      this.inputForms(),
      this.classLanes(),
    );
  }

  // ownGist reports whether the type registers its own GiST opclass: the descriptor's flags bit 6.
  ownGist(): boolean {
    return this.gist !== null || this.gistFlag;
  }

  // layout is the entry's recorded layout (its descriptor's class, width and GiST flag).
  layout(): HostLayout {
    return {
      classCode: this.classCode,
      width: this.width,
      gist: this.ownGist(),
      kind: this.kind,
      decPack: this.decPack,
    };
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
      case "float32":
        return 4;
      case "int64":
      case "float64":
        return 8;
      case "interval":
        return 16;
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

// EntrySessionTypmodInput and EntryIntSessionTypmodInput are a typmod input as an entry holds it: in
// its session form, the context null for one that reads no session (a pure typmod input, wrapped).
export type EntrySessionTypmodInput = (
  ctx: HostContext | null,
  text: string,
  typmod: number,
) => Uint8Array;
export type EntryIntSessionTypmodInput = (
  ctx: HostContext | null,
  text: string,
  typmod: number,
) => bigint;

// HostInputForms is a registered type's typmod-aware and session-reading inputs as an entry holds
// them (builtin-registration.md §7 step 6c item 6c), and a type naming a codec with a session input
// its codec's zone input and session output (timestamptz_io's).
export type HostInputForms = {
  typmodInput: EntrySessionTypmodInput | null;
  intTypmodInput: EntryIntSessionTypmodInput | null;
  typmodReadsSession: boolean;
  sessionInput: HostSessionInput | null;
  intSessionInput: HostIntSessionInput | null;
  zoneInput?: ZoneInput | null;
  zoneOutput?: boolean;
};

// HostClassTypmodApply is a carried class's typmod_apply as an entry holds it: over the class's
// built-in value.
export type HostClassTypmodApply = (c: CarriedValue, tm: number, explicit: boolean) => CarriedValue;

// HostClassLanes is a host type's carried-class forms as an entry holds them (builtin-registration.md
// §7 step 6c item 6d): its input and output over the class's built-in value, a codec's typmod input
// (interval_io's), and an integer class's stored range (time_io's, or the registration's own).
export type HostClassLanes = {
  input: ((text: string) => CarriedValue) | null;
  output: ((c: CarriedValue) => string) | null;
  typmodInput: ((text: string, tm: number) => CarriedValue) | null;
  storedValid: ((v: bigint) => boolean) | null;
};

// CARRIED_CLASSES are the classes whose host values carry the class's built-in value (hostCarried):
// float32, float64, decimal, interval and jsonb.
export const CARRIED_CLASSES: ReadonlySet<LayoutClass> = new Set<LayoutClass>([
  "float32",
  "float64",
  "decimal",
  "interval",
  "jsonb",
]);

// HostBoolIO is a bool-class type's input and output as an entry holds them.
export type HostBoolIO = { input: HostBoolInput; output: HostBoolOutput };

// HostEntryTypmod is a registered type's type modifier as an entry holds it: one of apply (a bytes
// class) and intApply (an integer class).
export type HostEntryTypmod = HostTypmodReader & {
  out: HostTypmodOut;
  apply: HostTypmodApply | null;
  intApply: HostIntTypmodApply | null;
  classOf?: HostClassOf | null;
  classApply?: HostClassTypmodApply | null;
};

const CARRIER: Partial<Record<LayoutClass, ScalarType>> = {
  int16: "i16",
  int32: "i32",
  int64: "i64",
  bool: "boolean",
  bytes: "bytes",
  varbytes: "varbytes",
  jsonb: "jsonbcarrier",
  interval: "intervalcarrier",
  float32: "f32",
  float64: "f64",
  decimal: "decimal",
};

// WidthOfTypmod is a type's rule from a declared typmod to a table column's stored slot width
// (HostTypeEntry.widthOfTypmod): 0 keeps the class's variable-width codec.
export type WidthOfTypmod = (tm: Typmod) => 0 | 2 | 4 | 8 | 16;

// The built-in scalar types are registrations (builtin-registration.md §3.6 items 1–2, D6): each is
// a HostCodecTypeSpec built from its scalars.toml row (BUILTIN_TYPES) that names its type codec
// (spec/functions/kernels.toml [[codec]]), and registerBuiltins registers every one through the
// host-type registration path (addHostType), the role types first. A built-in's entry is built once
// per process by the same conversion the path applies to a host type (newEntry), in a fixed order
// below, so every environment registers the same entry (§3.6 item 2): uuid first, then bytea, the
// integers, the temporal types, boolean, the floats, the string types, decimal, interval and the json
// types (host-types.md §2.2).
//
// uuid and bytea hold their values as host bodies (layout-classes.md §13.2, §13.7); every other
// built-in keeps its inline value form ({kind: "int"}, {kind: "date"}, {kind: "text"}, {kind:
// "jsonb"}, …: 7b item 6, 7c item 4, 7d item 4, 7f item 3, 7g item 5, 7h item 5, 7j item 6), its
// catalog binding carrying its own scalar, which every scalar reader reads. The type-level input and
// output are its codec's; the session-zone input and rendering of timestamptz, the typmods'
// application and every cast stay the engine's (7c item 3, 7g item 3, 7h item 3). The role (with a
// role type's family group) and the inline value form are fields a host type does not set
// (builtin-registration.md §5); a non-role type's family is the type alone (§7 step 6c item 6b).

// BuiltinType is one of jed's own types as a registration: the spec registerBuiltins passes, its
// scalars.toml row, its codec, and its one process-wide entry (set by builtinEntry).
type BuiltinType = {
  spec: HostCodecTypeSpec;
  row: ScalarLayoutRow;
  codec: EngineCodec;
  entry: HostTypeEntry | null;
};

// BUILTIN_TYPES is every built-in scalar type as a registration, in scalars.toml order
// (builtin-registration.md §3.6 item 1), under the reserved empty component. Each names its codec,
// the codec row naming the type. A row whose equality and order are `none` (json, jsonpath) is a
// not-comparable type (layout-classes.md §13.3 item 4, §13.7 7j item 3); bpchar's custom comparison
// stays the engine's (7g item 3), so it keeps the class kind.
const BUILTIN_TYPES: readonly BuiltinType[] = SCALAR_LAYOUTS.map((row) => {
  let codec = "";
  for (const c of ENGINE_CODEC_ROWS) if (c.builtin === row.id) codec = c.name;
  return {
    spec: {
      name: row.id,
      componentId: "",
      codec,
      comparable: !(row.equality === RULE_NONE && row.order === RULE_NONE),
      category: row.category,
      preferred: row.preferred,
    },
    row,
    codec: engineCodecNamed(codec)!,
    entry: null,
  };
});

// builtinEntry builds the process-wide entry of the built-in type named name.
function builtinEntry(name: string): HostTypeEntry {
  const b = BUILTIN_TYPES.find((t) => t.row.id === name);
  if (b === undefined) throw new Error(`BUG: no built-in type ${name}`);
  const kind = b.spec.comparable === false ? HOST_KIND_NOT_COMPARABLE : HOST_KIND_CLASS;
  const layout: HostLayout = {
    classCode: HOST_CLASS_CODE.get(b.row.class)!,
    width: b.row.param,
    gist: false,
    kind,
  };
  b.entry = newEntry(
    b.spec,
    layout,
    0,
    b.row.category,
    b.row.preferred,
    null,
    null,
    b.codec,
    b.row,
  );
  return b.entry;
}

// UUID_HOST is the preloaded `uuid` (layout-classes.md §13.2, host-types.md §2.2): class bytes(16)
// from its scalars.toml row, uuid_in and uuid_out (uuid_io) as its input and output (its input raises
// its own 22P02 text). It is in no frozen registry's name lookups: SQL finds it by name before the
// registered types (hostTypeNamed), and its values carry this one entry.
export const UUID_HOST: HostTypeEntry = builtinEntry("uuid");

// UUID_RT is uuid's resolved type: the preloaded host type.
export const UUID_RT: ResolvedType = { kind: "host", t: UUID_HOST };

// BYTEA_HOST is the preloaded `bytea` (layout-classes.md §13.7, host-types.md §2.2): class varbytes
// from its scalars.toml row, byteain and byteaout (bytea_io, types.md §13) as its input and output
// (its input raises its own 22P02 texts). Like uuid it is in no frozen registry's name lookups.
export const BYTEA_HOST: HostTypeEntry = builtinEntry("bytea");

// BYTEA_RT is bytea's resolved type: the preloaded host type.
export const BYTEA_RT: ResolvedType = { kind: "host", t: BYTEA_HOST };

// rtIsJson reports the resolved json type: its preloaded entry (builtin-registration.md §3.6 item 5).
export function rtIsJson(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === JSON_HOST;
}

// I16_HOST, I32_HOST and I64_HOST are the preloaded integers (layout-classes.md §13.7 7b,
// host-types.md §2.2), of classes int16, int32 and int64, persisted as stable type codes 1, 2 and 3.
// Their values stay inline ({kind: "int"}), so no value carries one, and their resolved type stays
// the intrinsic integer type.
export const I16_HOST: HostTypeEntry = builtinEntry("i16");
export const I32_HOST: HostTypeEntry = builtinEntry("i32");
export const I64_HOST: HostTypeEntry = builtinEntry("i64");

// DATE_HOST, TIME_HOST, TIMESTAMP_HOST and TIMESTAMPTZ_HOST are the preloaded temporal types
// (layout-classes.md §13.7 7c, host-types.md §2.2): date of class int32, time, timestamp and
// timestamptz of class int64, persisted as stable type codes 16, 24, 9 and 10. Their values stay
// inline ({kind: "date"}, {kind: "time"}, {kind: "timestamp"}, {kind: "timestamptz"}); time has no
// scalar member (builtin-registration.md §3.6 item 5): its entry alone, its values of its codec's
// inline kind, its column the int64 class's carrier with the entry.
export const DATE_HOST: HostTypeEntry = builtinEntry("date");
export const TIME_HOST: HostTypeEntry = builtinEntry("time");
export const TIMESTAMP_HOST: HostTypeEntry = builtinEntry("timestamp");
export const TIMESTAMPTZ_HOST: HostTypeEntry = builtinEntry("timestamptz");

// TIME_RT is time's resolved type: its preloaded entry, as json's is (builtin-registration.md §3.6
// item 5).
export const TIME_RT: ResolvedType = { kind: "host", t: TIME_HOST };

// rtIsTime reports the resolved time type: its preloaded entry.
export function rtIsTime(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === TIME_HOST;
}

// DATE_RT is date's resolved type: its preloaded entry, as time's is (builtin-registration.md §3.6
// item 5).
export const DATE_RT: ResolvedType = { kind: "host", t: DATE_HOST };

// rtIsDate reports the resolved date type: its preloaded entry.
export function rtIsDate(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === DATE_HOST;
}

// TIMESTAMP_RT is timestamp's resolved type: its preloaded entry (builtin-registration.md §3.6
// item 5).
export const TIMESTAMP_RT: ResolvedType = { kind: "host", t: TIMESTAMP_HOST };

// rtIsTimestamp reports the resolved timestamp type: its preloaded entry.
export function rtIsTimestamp(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === TIMESTAMP_HOST;
}

// TIMESTAMPTZ_RT is timestamptz's resolved type: its preloaded entry (builtin-registration.md §3.6
// item 5).
export const TIMESTAMPTZ_RT: ResolvedType = { kind: "host", t: TIMESTAMPTZ_HOST };

// rtIsTimestamptz reports the resolved timestamptz type: its preloaded entry.
export function rtIsTimestamptz(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === TIMESTAMPTZ_HOST;
}

// rtRendersInZone reports a type whose text render reads the session zone: timestamptz, or a host
// type naming timestamptz_io (builtin-registration.md §7 step 6c item 6c), whose cast to text is then
// STABLE.
export function rtRendersInZone(t: ResolvedType): boolean {
  return t.kind === "host" && (t.t === TIMESTAMPTZ_HOST || t.t.zoneOutput);
}

// BOOL_HOST is the preloaded `boolean` (layout-classes.md §13.7 7d, host-types.md §2.2): class bool,
// persisted as stable type code 5. Its values stay inline ({kind: "bool"}).
export const BOOL_HOST: HostTypeEntry = builtinEntry("boolean");

// F32_HOST and F64_HOST are the preloaded floats (layout-classes.md §13.7 7f, host-types.md §2.2), of
// classes float32 and float64 (category N, f64 preferred), persisted as stable type codes 13 and 12.
// Their values stay inline ({kind: "f32"}, {kind: "f64"}). No host may claim a float class.
export const F32_HOST: HostTypeEntry = builtinEntry("f32");
export const F64_HOST: HostTypeEntry = builtinEntry("f64");

// TEXT_HOST and BPCHAR_HOST are the preloaded string types (layout-classes.md §13.7 7g,
// host-types.md §2.2), both of class varbytes (category S, text preferred), persisted as stable type
// codes 4 and 23. Their values stay inline ({kind: "text"}, {kind: "bpchar"}), never held as bodies
// like bytea's (the same class).
export const TEXT_HOST: HostTypeEntry = builtinEntry("text");
export const BPCHAR_HOST: HostTypeEntry = builtinEntry("bpchar");

// DECIMAL_HOST and INTERVAL_HOST are the preloaded decimal and interval (layout-classes.md §13.7 7h,
// host-types.md §2.2), of classes decimal and interval, persisted as stable type codes 6 and 11.
// Their values stay inline ({kind: "decimal"}, {kind: "interval"}); decimal's entry carries its
// codec's typmod-to-width rule (7h item 2). No host may claim either class.
export const DECIMAL_HOST: HostTypeEntry = builtinEntry("decimal");
export const INTERVAL_HOST: HostTypeEntry = builtinEntry("interval");

// INTERVAL_RT is interval's resolved type: its preloaded entry, as time's is (interval has no scalar
// member, builtin-registration.md §3.6 item 5).
export const INTERVAL_RT: ResolvedType = { kind: "host", t: INTERVAL_HOST };

// rtIsInterval reports the resolved interval type: its preloaded entry.
export function rtIsInterval(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === INTERVAL_HOST;
}

// JSON_HOST, JSONB_HOST and JSONPATH_HOST are the preloaded json types (layout-classes.md §13.7 7j,
// host-types.md §2.2), of classes varbytes, jsonb and varbytes (json and jsonpath not comparable),
// persisted as stable type codes 18, 19 and 20. Their values stay inline ({kind: "json"}, {kind:
// "jsonb"}, {kind: "jsonpath"}). No host may claim the class jsonb.
export const JSON_HOST: HostTypeEntry = builtinEntry("json");
export const JSONB_HOST: HostTypeEntry = builtinEntry("jsonb");
export const JSONPATH_HOST: HostTypeEntry = builtinEntry("jsonpath");

// TYPE_SLOT_ENTRIES maps each non-role built-in type's name to its entry: a catalog slot naming it is
// that entry's exact slot (builtin-registration.md §7 step 6c item 6b), as a host function's
// "family:uuid" is. The role types (D6) are not in it: a slot naming one of their groups is a family
// slot. Built after every built-in's entry above.
const TYPE_SLOT_ENTRIES: ReadonlyMap<string, HostTypeEntry> = new Map(
  BUILTIN_TYPES.filter((b) => !b.row.role).map((b) => [b.row.id, b.entry!]),
);

// typeSlotEntry is the entry of the non-role built-in type named name (TYPE_SLOT_ENTRIES), or null.
export function typeSlotEntry(name: string): HostTypeEntry | null {
  return TYPE_SLOT_ENTRIES.get(name) ?? null;
}

// JSON_RT is json's resolved type: its preloaded entry, as uuid's and bytea's are (json has no scalar
// member, builtin-registration.md §3.6 item 5).
export const JSON_RT: ResolvedType = { kind: "host", t: JSON_HOST };

// JSONB_RT is jsonb's resolved type: its preloaded entry, as json's is (builtin-registration.md §3.6
// item 5).
export const JSONB_RT: ResolvedType = { kind: "host", t: JSONB_HOST };

// rtIsJsonb reports the resolved jsonb type: its preloaded entry.
export function rtIsJsonb(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === JSONB_HOST;
}

// JSONPATH_RT is jsonpath's resolved type: its preloaded entry, as json's is (builtin-registration.md
// §3.6 item 5).
export const JSONPATH_RT: ResolvedType = { kind: "host", t: JSONPATH_HOST };

// rtIsJsonPath reports the resolved jsonpath type: its preloaded entry.
export function rtIsJsonPath(t: ResolvedType): boolean {
  return t.kind === "host" && t.t === JSONPATH_HOST;
}

// rtInClass reports a type on the host path whose entry's layout class is c (a property no type
// name states: no host type may claim the jsonb class, layout-classes.md §13.7 7j item 5).
export function rtInClass(t: ResolvedType, c: LayoutClass): boolean {
  return t.kind === "host" && t.t.cls === c;
}

// registerBuiltins registers jed's own scalar types through the host-type registration path, as a
// host registers its own (builtin-registration.md §2, §3.6, D6): the role types first, then every
// other built-in type, each group in scalars.toml order, under the reserved empty component, which
// only this routine may register under (§3.6 item 3), and then the catalog's functions, operators
// and aggregates as the reserved component's tier (§7 step 6a). The EnvironmentBuilder constructor
// calls it before the host's first call, so a host type reusing a built-in's name is 42710 like any
// duplicate (D6), and the built-in names' kinds are fixed before a host registers one (D10).
export function registerBuiltins(reg: HostRegistration): void {
  for (const role of [true, false]) {
    for (const b of BUILTIN_TYPES) {
      if (b.row.role === role) addHostType(reg, b.spec, b);
    }
  }
  // Then jed's functions, operators and aggregates: the catalog rows, as the reserved component's
  // tier (builtin-registration.md §7 step 6a), built once per process.
  registerReservedTier(reg, builtinTier());
}

// registerReservedTier registers the reserved component's function and operator tier (only by
// registerBuiltins, and once).
function registerReservedTier(reg: HostRegistration, t: ReservedTier): void {
  if (reg.reserved !== undefined) {
    throw new Error("BUG: the reserved tier is registered once, by registerBuiltins");
  }
  reg.reserved = t;
}

// preloadedOfScalar is the preloaded type the catalog family of scalar s names (every built-in
// scalar's inline entry for its own), or null. uuid, bytea, json, jsonb and jsonpath have no scalar
// member (builtin-registration.md §3.6 item 5).
export function preloadedOfScalar(s: ScalarType): HostTypeEntry | null {
  switch (s) {
    case "boolean":
      return BOOL_HOST;
    case "i16":
      return I16_HOST;
    case "i32":
      return I32_HOST;
    case "i64":
      return I64_HOST;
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
    default:
      return null;
  }
}

// preloadedNamed is the built-in type named name that has no scalar member (uuid, bytea, json, jsonb,
// jsonpath: builtin-registration.md §3.6 item 5; its canonical name, none has an alias), or null:
// such a type is its registered entry alone, and every place a built-in type name resolves reads it
// as that entry. Every other built-in type (the integers, the temporal types, boolean, the floats,
// the string types, decimal and interval) is named through scalarTypeFromName (its aliases included)
// and answers as the built-in scalar there.
export function preloadedNamed(name: string): HostTypeEntry | null {
  for (const b of BUILTIN_TYPES) {
    const e = b.entry;
    if (e !== null && e.scalar === null && (e.name === name || b.row.aliases.includes(name))) {
      return e;
    }
  }
  return null;
}

// scalarlessBuiltins is every built-in type with no scalar member (uuid, bytea, json, jsonb, jsonpath),
// in scalars.toml order (builtin-registration.md §3.6 item 5).
export function scalarlessBuiltins(): HostTypeEntry[] {
  const out: HostTypeEntry[] = [];
  for (const b of BUILTIN_TYPES) if (b.entry !== null && b.entry.scalar === null) out.push(b.entry);
  return out;
}

// builtinTypeNamed is the built-in type name (canonical or alias) names: a scalar member's
// (scalarTypeFromName), or a scalarless built-in's entry (preloadedNamed); undefined for any other
// name (builtin-registration.md §3.6 item 5).
export function builtinTypeNamed(name: string): Type | undefined {
  const st = scalarTypeFromName(name);
  if (st !== undefined) return scalarT(st);
  const e = preloadedNamed(name);
  return e === null ? undefined : hostT(e);
}

// builtinSigNamed is builtinTypeNamed as a signature type: a scalar member's canonical name, or a
// scalarless built-in's entry.
export function builtinSigNamed(name: string): HostSig | undefined {
  const st = scalarTypeFromName(name);
  if (st !== undefined) return st;
  return preloadedNamed(name) ?? undefined;
}

// inlineEntryOf is the built-in type whose inline-only value kind v's is ({kind: "jsonb"}'s jsonb,
// {kind: "json"}'s json, …), null for any other value.
export function inlineEntryOf(v: Value): HostTypeEntry | null {
  for (const b of BUILTIN_TYPES) {
    const e = b.entry;
    if (e !== null && e.valueKind !== null && e.valueKind === v.kind) return e;
  }
  return null;
}

// inlineValueText is the output of v, a value of e's inline kind (inlineEntryOf): its codec's.
export function inlineValueText(e: HostTypeEntry, v: Value): string {
  if (v.kind === "jsonb") return e.jsonbOutput!(v.node);
  if (v.kind === "text" || v.kind === "bpchar" || v.kind === "json" || v.kind === "jsonpath") {
    return e.stringOutput!(v.text);
  }
  throw new Error(`BUG: inlineValueText over a ${v.kind} value`);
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
// canonical name) or a host type — a registered one, or a built-in with no scalar member (uuid,
// bytea: builtin-registration.md §3.6 item 5).
export type HostSig = ScalarType | HostTypeEntry;

// Operators keep the full declared type. A fixed container's key is its function
// slot's canonical spelling. Its values are already converted by the call binder.
export type HostOperand = HostSig | `${string}[]`;
export function arrayOperand(t: HostOperand): t is `${string}[]` {
  return typeof t === "string" && t.endsWith("[]");
}

export function sigIsHost(t: HostOperand): t is HostTypeEntry {
  return typeof t !== "string";
}

// sigIsRegistered reports a host-registered type: a host signature type that is no built-in (a
// scalarless built-in's entry answers as the built-in type it is).
export function sigIsRegistered(t: HostOperand): t is HostTypeEntry {
  return typeof t !== "string" && !t.preloaded();
}

// sigNodeScalar is the scalar a built-in node computing a value of signature type t runs at: its
// scalar, or the class carrier of a built-in with none whose class the engine's arms compute in (the
// interval class's, builtin-registration.md §3.6 item 5); null for any other.
export function sigNodeScalar(t: HostSig): ScalarType | null {
  if (typeof t === "string") return t;
  if (t.preloaded() && t.cls === "interval") return "intervalcarrier";
  return null;
}

export function sigEqual(a: HostOperand, b: HostOperand): boolean {
  if (typeof a === "string" || typeof b === "string") return a === b;
  return a.name === b.name;
}

export function sameSig(a: readonly HostSig[], b: readonly HostSig[]): boolean {
  return a.length === b.length && a.every((t, i) => sigEqual(t, b[i]!));
}

// sigName is the type's name for messages and EXPLAIN.
export function sigName(t: HostOperand): string {
  return typeof t === "string" ? t : t.name;
}

// hostGistOp is one (symbol, right type) pair a host opclass accelerates.
export type HostGistOp = { symbol: string; right: HostOperand };

// The environment preserves function IDs when freezing, as for host casts and operators.
// Only the prepare callbacks are retained. No host entry from a builder is captured.
type GistPredicateMap = ReadonlyMap<number, ReadonlyMap<number, HostGistPredicate["prepare"]>>;

type GistOrder = {
  readonly symbol: string;
  readonly right: string;
  readonly fn: number;
  readonly prepare: HostGistOrder["prepare"];
};

// HostGistEntry is a resolved host GiST opclass.
export class HostGistEntry {
  readonly name: string;
  // componentId and version are the opclass's identity, recorded by a GiST index over it
  // (builtin-registration.md §7 step 7c).
  readonly componentId: string;
  readonly version: number;
  readonly ops: HostGistOp[];
  readonly predicates: GistPredicateMap;
  readonly ordering: readonly GistOrder[];
  readonly leafKey: ((body: Uint8Array) => Uint8Array) | null;
  readonly union: (a: Uint8Array, b: Uint8Array) => Uint8Array;
  readonly canonicalUnion: boolean;
  readonly consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean;

  constructor(
    name: string,
    ops: HostGistOp[],
    leafKey: ((body: Uint8Array) => Uint8Array) | null,
    union: (a: Uint8Array, b: Uint8Array) => Uint8Array,
    consistent: (bound: Uint8Array, symbol: string, query: Value) => boolean,
    componentId = "",
    version = 0,
    predicates: GistPredicateMap = new Map(),
    canonicalUnion = false,
    ordering: readonly GistOrder[] = [],
  ) {
    this.name = name;
    this.componentId = componentId;
    this.version = version;
    this.ops = ops;
    this.predicates = predicates;
    this.ordering = ordering;
    this.leafKey = leafKey;
    this.union = union;
    this.canonicalUnion = canonicalUnion;
    this.consistent = consistent;
  }

  // accelerates reports whether the opclass serves `col symbol right`.
  accelerates(symbol: string, right: HostOperand): boolean {
    return this.ops.some((op) => op.symbol === symbol && sigEqual(op.right, right));
  }

  // The declared operand type of the class's own equality, when listed.
  equalType(): HostOperand | undefined {
    return this.ops.find((op) => op.symbol === "=")?.right;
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

// HostGinEntry is a resolved host GIN opclass (builtin-registration.md §7 step 7e).
export class HostGinEntry {
  readonly name: string;
  readonly componentId: string;
  readonly version: number;
  readonly ops: HostGistOp[];
  readonly extractValue: (body: Uint8Array) => Uint8Array[];
  readonly extractQuery: (
    symbol: string,
    query: Value,
  ) => { terms: Uint8Array[]; mode: GinSearchMode };

  constructor(
    name: string,
    ops: HostGistOp[],
    extractValue: (body: Uint8Array) => Uint8Array[],
    extractQuery: (symbol: string, query: Value) => { terms: Uint8Array[]; mode: GinSearchMode },
    componentId: string,
    version: number,
  ) {
    this.name = name;
    this.ops = ops;
    this.extractValue = extractValue;
    this.extractQuery = extractQuery;
    this.componentId = componentId;
    this.version = version;
  }

  // opIndex is the position of (symbol, right) in the opclass's operator list, or -1.
  opIndex(symbol: string, right: HostOperand): number {
    return this.ops.findIndex((op) => op.symbol === symbol && sigEqual(op.right, right));
  }
}

// MISSING_HOST_GIST is the opclass of a GiST index over a host type whose opclass this environment
// does not provide (an unavailable type, or one registered without an opclass): its bounds decode,
// but it has no routines, so no resident tree is built and the index is never used (§9). A copy
// carries the encoded bounds through unchanged without invoking the unavailable opclass.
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
  left: HostOperand;
  right: HostOperand;
  fn: number;
  commutator: string;
  negator: string;
  selectivity: OperatorSelectivity;
  // prefix marks a prefix operator (left unset): a host's prefix registration (HostOperatorSpec.prefix),
  // or a database's CREATE OPERATOR without LEFTARG (builtin-registration.md §3.4 item 2, D12 item 7).
  prefix?: boolean;
  // def is the database's operator definition this entry binds (opdef.ts), absent for a preloaded one.
  def?: OperDef;
  // component is the extension-level component the operator was registered in, its D1 tier
  // (component_order.ts): the operator's own, not its function's.
  component?: string;
  // reserved marks one of jed's own operators (reserved_operators.ts registerReservedOperators): fn
  // is then an id of the reserved tier's operator functions (ReservedTier.opFns), not of the host
  // registry's — the first level of an operator's two-level function id (builtin-registration.md §7
  // step 6c item 3).
  reserved?: boolean;
  // closed marks a reserved comparison or pattern operator (D8). SQL definitions
  // cannot bind its symbol. Hosts have the restricted infix predicate exception.
  closed?: boolean;
  // slots names a reserved polymorphic operator's operand pseudo-types (left, right; "" for a
  // concrete operand), whose left and right are then NO_SIG; absent on a concrete operator.
  slots?: readonly [string, string];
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
  return builtinTypeNamed(name) !== undefined || BUILTIN_TYPE_ALIASES.has(name);
}

// scalarSigOf resolves a declared built-in type name of a host function, cast or operator: a
// canonical scalar name or an alias, or a scalarless built-in's entry (builtinSigNamed); undefined
// otherwise.
export function scalarSigOf(name: string): HostSig | undefined {
  if ((ALL_SCALAR_TYPES as readonly string[]).includes(name)) return name as ScalarType;
  return builtinSigNamed(name);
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

// hostFloatValue builds a value of the float-class host type named typeName (host-types.md §2.1,
// builtin-registration.md §7 step 6c item 6d), bound in place as hostValue's is: a float32 class's
// value rounds to binary32 where the engine receives it.
export function hostFloatValue(typeName: string, v: number): Value {
  return { kind: "host", type: typeName, carried: { kind: "f64", value: v }, entry: undefined };
}

// hostDecimalValue builds a value of the decimal-class host type named typeName, bound in place as
// hostValue's is. A value beyond the decimal class's limits is SQLSTATE 22003 where the engine
// receives it.
export function hostDecimalValue(typeName: string, v: Decimal): Value {
  return { kind: "host", type: typeName, carried: { kind: "decimal", dec: v }, entry: undefined };
}

// hostIntervalValue builds a value of the interval-class host type named typeName, bound in place as
// hostValue's is.
export function hostIntervalValue(typeName: string, v: Interval): Value {
  return { kind: "host", type: typeName, carried: { kind: "interval", iv: v }, entry: undefined };
}

// hostJsonbValue builds a value of the jsonb-class host type named typeName from a canonical node
// tree (as jsonbValue takes one), bound in place as hostValue's is.
export function hostJsonbValue(typeName: string, v: JsonNode): Value {
  return { kind: "host", type: typeName, carried: { kind: "jsonb", node: v }, entry: undefined };
}

// hostFloat is the number of a float-class host value (a float32 class's binary32 value), or null for
// any other value.
export function hostFloat(v: Value): number | null {
  if (v.kind !== "host" || v.carried === undefined) return null;
  const c = v.carried;
  return c.kind === "f32" || c.kind === "f64" ? c.value : null;
}

// hostDecimal is the Decimal of a decimal-class host value, or null for any other value.
export function hostDecimal(v: Value): Decimal | null {
  return v.kind === "host" && v.carried?.kind === "decimal" ? v.carried.dec : null;
}

// hostInterval is the Interval of an interval-class host value, or null for any other value.
export function hostInterval(v: Value): Interval | null {
  return v.kind === "host" && v.carried?.kind === "interval" ? v.carried.iv : null;
}

// hostJsonb is the node tree of a jsonb-class host value, or null for any other value. The tree is
// shared with the value: do not modify it.
export function hostJsonb(v: Value): JsonNode | null {
  return v.kind === "host" && v.carried?.kind === "jsonb" ? v.carried.node : null;
}

export type HostValue = Value & { kind: "host" };

// hostClassValueOf is the value of host type e (of a float, decimal, interval or jsonb class) whose
// carrier is c, the built-in value of e's class: it takes c without a copy.
export function hostClassValueOf(e: HostTypeEntry, c: CarriedValue): HostValue {
  return { kind: "host", type: e.name, carried: c, entry: e };
}

// hostCarried is a host value of a float, decimal, interval or jsonb class as the built-in value of
// its class (its carrier), which every byte rule reads; null for any other value. It allocates
// nothing.
export function hostCarried(v: Value): CarriedValue | null {
  return v.kind === "host" ? (v.carried ?? null) : null;
}

// carrierOf is v's carrier when v is a carried host value (hostCarried), else v.
export function carrierOf(v: Value): Value {
  return v.kind === "host" && v.carried !== undefined ? v.carried : v;
}

// isCarriedValue reports a built-in value of a float, decimal, interval or jsonb class (a carrier).
export function isCarriedValue(v: Value): v is CarriedValue & Value {
  return (
    v.kind === "f32" ||
    v.kind === "f64" ||
    v.kind === "decimal" ||
    v.kind === "interval" ||
    v.kind === "jsonb"
  );
}

// carriedForm names the form a carried value is built in (host-types.md §2.1): "a float", "a
// decimal", "an interval", "a jsonb value".
function carriedForm(k: CarriedValue["kind"]): string {
  switch (k) {
    case "f32":
    case "f64":
      return "a float";
    case "decimal":
      return "a decimal";
    case "interval":
      return "an interval";
    default:
      return "a jsonb value";
  }
}

// classCarriedKind is the carried value kind of carried class c (the f32 of float32, …).
function classCarriedKind(c: LayoutClass): CarriedValue["kind"] {
  switch (c) {
    case "float32":
      return "f32";
    case "float64":
      return "f64";
    case "decimal":
      return "decimal";
    case "interval":
      return "interval";
    default:
      return "jsonb";
  }
}

// floatCarrier is the built-in value of a float class holding f: an f32 of f rounded to binary32 when
// f32, else an f64.
export function floatCarrier(f: number, f32: boolean): CarriedValue {
  return f32 ? { kind: "f32", value: Math.fround(f) } : { kind: "f64", value: f };
}

// bindCarried re-forms a carried value built for type e (its form already checked) into e's class: a
// float32 class rounds its float to binary32, a float64 class holds an f64, and a decimal is checked
// against the decimal class's limits (22003).
export function bindCarried(c: CarriedValue, e: HostTypeEntry): HostValue {
  switch (e.cls) {
    case "float32":
      if (c.kind === "f32" || c.kind === "f64") c = floatCarrier(c.value, true);
      break;
    case "float64":
      if (c.kind === "f32") c = { kind: "f64", value: c.value };
      break;
    case "decimal":
      if (c.kind === "decimal") c = { kind: "decimal", dec: c.dec.checkCap() };
      break;
  }
  return hostClassValueOf(e, c);
}

// checkCarriedResult is a carried class's host routine result (an input's, a typmod_apply's) checked
// against the class's lane form: a number for a float class, a Decimal, an interval or a node tree;
// a result of another form is null, which the caller raises as its routine's error.
function carriedOfLane(cls: LayoutClass, r: unknown): CarriedValue | null {
  switch (cls) {
    case "float32":
    case "float64":
      return typeof r === "number" ? floatCarrier(r, cls === "float32") : null;
    case "decimal":
      return r instanceof Decimal ? { kind: "decimal", dec: r.checkCap() } : null;
    case "interval":
      return typeof r === "object" && r !== null && "months" in r && "days" in r && "micros" in r
        ? { kind: "interval", iv: r as Interval }
        : null;
    case "jsonb":
      return typeof r === "object" && r !== null && "kind" in r
        ? { kind: "jsonb", node: r as JsonNode }
        : null;
    default:
      return null;
  }
}

// carriedLaneValue is a carried value as its class's lane value: the number, the Decimal, the
// Interval or the node tree.
function carriedLaneValue(c: CarriedValue): number | Decimal | Interval | JsonNode {
  switch (c.kind) {
    case "f32":
    case "f64":
      return c.value;
    case "decimal":
      return c.dec;
    case "interval":
      return c.iv;
    default:
      return c.node;
  }
}

// carriedCmpHook orders two carried values of one class as the built-in type of the class does
// (value.ts carriedCmp: floats by the total order, decimals by value, intervals by their span, jsonb
// by json.md §5's order); set by value.ts, which owns those comparisons.
let carriedCmpHook: ((a: CarriedValue, b: CarriedValue) => number) | null = null;

export function setCarriedCmpHook(f: (a: CarriedValue, b: CarriedValue) => number): void {
  carriedCmpHook = f;
}

// hostValueOf builds a value of a registered (or placeholder) host type of a bytes class (varbytes or
// bytes(n)) from its body.
export function hostValueOf(e: HostTypeEntry, body: Uint8Array): HostValue {
  return { kind: "host", type: e.name, body, entry: e };
}

// STORED_UTF8 decodes a stored inline body, rejecting an invalid sequence.
const STORED_UTF8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

// storedHostValue is a host value built from a body read from storage: a string-valued inline type's
// body (json's) is its value of its inline kind, UTF-8 checked as the scalar codec checked it (XX001,
// format.md *Value codec*; builtin-registration.md §3.6 item 5); any other's is hostValueOf's.
export function storedHostValue(e: HostTypeEntry, body: Uint8Array): Value {
  if (e.stringInput === null) return hostValueOf(e, body);
  let text: string;
  try {
    text = STORED_UTF8.decode(body);
  } catch {
    throw engineError("data_corrupted", `non-UTF-8 ${e.name} value`);
  }
  if (e.valueKind === "jsonpath") validateStoredJsonPath(text);
  return { kind: e.valueKind, text } as Value;
}

// storedIntValueOf is the value of an integer read from storage for a column of e, an integer-class
// type with no scalar member: a built-in's inline value of its codec's kind (time's {kind: "time"}),
// its stored body checked against its codec's range (XX001, time.md §5), or a host value
// (hostIntValueOf).
export function storedIntValueOf(e: HostTypeEntry, n: bigint): Value {
  // A stored range is a built-in's (time's) or, from step 6c item 6d, a host type's (A-3): its own or
  // its codec's (time_io's).
  if (e.storedValid !== null && !e.storedValid(n)) {
    throw engineError("data_corrupted", `${e.name} value out of range`);
  }
  if (e.valueKind === null) return hostIntValueOf(e, n);
  return inlineIntValue(e, n);
}

// intEntryValue is the value of n under e, an integer-class type on the host path: a built-in's
// inline value of its codec's kind (time's), or a host value (hostIntValueOf).
export function intEntryValue(e: HostTypeEntry, n: bigint): Value {
  return e.valueKind === null ? hostIntValueOf(e, n) : inlineIntValue(e, n);
}

// inlineIntValue is the inline value of an integer-class built-in with no scalar member: its codec's
// kind over n (time's {kind: "time"}; builtin-registration.md §3.6 item 5).
export function inlineIntValue(e: HostTypeEntry, n: bigint): Value {
  if (e.valueKind === "time") return { kind: "time", micros: n };
  if (e.valueKind === "date") return { kind: "date", days: n };
  if (e.valueKind === "timestamp") return { kind: "timestamp", micros: n };
  if (e.valueKind === "timestamptz") return { kind: "timestamptz", micros: n };
  throw new Error(`BUG: no integer inline value kind for ${e.name}`);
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
  if (v.carried !== undefined) return hostClassValueOf(e, v.carried);
  return hostIntValueOf(e, v.int);
}

// hostFormRank orders a host value's forms for a mixed pair, which never meets (one host type per
// comparison): a boolean, then an integer, then a carried value, then bytes.
function hostFormRank(v: HostValue): number {
  return v.bool !== undefined ? 0 : v.int !== undefined ? 1 : v.carried !== undefined ? 2 : 3;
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
    // A float, decimal, interval or jsonb class's values order as the built-in type of the class
    // (builtin-registration.md §7 step 6c item 6d).
    if (a.carried !== undefined && b.carried !== undefined)
      return carriedCmpHook!(a.carried, b.carried);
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
  if (v.carried !== undefined) return carriedKeyHook!(v.carried);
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
  if (v.carried !== undefined) return v.carried;
  if (v.body === undefined) return { kind: "int", int: v.int };
  return v;
}

// carriedKeyHook is the key of a carried value, the built-in value's (executor.ts encodeKeyValue over
// its own kind); set by executor.ts, which owns the key encoders.
let carriedKeyHook: ((c: CarriedValue) => Uint8Array) | null = null;

export function setCarriedKeyHook(f: (c: CarriedValue) => Uint8Array): void {
  carriedKeyHook = f;
}

// renderedHostValue rebuilds a host value received from another thread (the async transport): its
// type name, body (or integer, or boolean) and the output text the engine rendered — a value no host
// routine can reach again, so it carries a private entry whose output is that text.
export function renderedHostValue(
  typeName: string,
  body: Uint8Array | bigint | boolean | CarriedValue,
  text: string,
): Value {
  if (typeof body === "object" && !(body instanceof Uint8Array)) {
    const cls: LayoutClass =
      body.kind === "f32"
        ? "float32"
        : body.kind === "f64"
          ? "float64"
          : body.kind === "decimal"
            ? "decimal"
            : body.kind === "interval"
              ? "interval"
              : "jsonb";
    const layout: HostLayout = {
      classCode: HOST_CLASS_CODE.get(cls)!,
      width: 0,
      gist: false,
      kind: 0,
    };
    const lanes: HostClassLanes = {
      input: null,
      output: () => text,
      typmodInput: null,
      storedValid: null,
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
      null,
      null,
      null,
      null,
      null,
      null,
      null,
      null,
      lanes,
    );
    return { kind: "host", type: typeName, carried: body, entry: e };
  }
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
  if (v.carried !== undefined) {
    const out = v.entry?.classOutput;
    // An unchecked or unavailable value renders in its class's built-in form (§9).
    if (out === null || out === undefined) return `${v.type}:${carriedText(v.carried)}`;
    return out(v.carried);
  }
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
// integer", "a boolean", "a float", "a decimal", "an interval" or "a jsonb value", as entryValueForm
// names a class's.
function hostValueForm(v: HostValue): string {
  if (v.carried !== undefined) return carriedForm(v.carried.kind);
  return v.bool !== undefined ? "a boolean" : v.body === undefined ? "an integer" : "bytes";
}

// entryValueForm names the form a value of e's class is built in: "an integer" for an integer
// class, "a boolean" for bool, a float, decimal, interval or jsonb class's, "bytes" for bytes(n) and
// varbytes.
function entryValueForm(e: HostTypeEntry): string {
  if (CARRIED_CLASSES.has(e.cls)) return carriedForm(classCarriedKind(e.cls));
  return e.isBool ? "a boolean" : e.isInt ? "an integer" : "bytes";
}

// carriedTextHook renders a carried value as the built-in value of its class (value.ts render); set
// by value.ts.
let carriedTextHook: ((c: CarriedValue) => string) | null = null;

export function setCarriedTextHook(f: (c: CarriedValue) => string): void {
  carriedTextHook = f;
}

function carriedText(c: CarriedValue): string {
  return carriedTextHook!(c);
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
  // A float32 class rounds to binary32; a decimal is checked against its class's limits.
  if (v.carried !== undefined) return bindCarried(v.carried, e);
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

// newHostContextHook makes a HostContext (set by extension.ts, which imports host_context.ts: importing
// it here would close an import cycle).
let newHostContextHook: (() => HostContext) | null = null;

export function setNewHostContextHook(f: () => HostContext): void {
  newHostContextHook = f;
}

// UTC_ZONE is the zone a session-reading input reads where no session is in scope.
const UTC_ZONE: ZoneRef = { fixed: true, off: 0 };

// inputContext is the call context of host type e's input read in session iz (undefined: none — the
// input reads UTC and the C collation, and the transaction clock is not available): the reads its
// stable input may make, each recorded on the context (noteInputRead copies it to iz).
function inputContext(e: HostTypeEntry, iz: InputZone | undefined): HostContext {
  const c = newHostContextHook!();
  if (iz === undefined) c.bindInput(e, UTC_ZONE, null, null);
  else c.bindInput(e, iz.zone, iz.meter, iz.exec);
  return c;
}

// noteInputRead records an input call's session reads in its session iz (inputZone.consulted: the
// literal it read then consulted the session — not folded into a cached plan, not admitted where an
// immutable expression is required).
function noteInputRead(c: HostContext | null, iz: InputZone | undefined): void {
  if (c !== null && iz !== undefined && c.inputRead()) iz.consulted = true;
}

// readSessionInput runs host type e's session-reading input over text in session iz (undefined:
// none): a host EngineError passes through, any other error is 22P02, and the result is checked
// against the class.
function readSessionInput(e: HostTypeEntry, text: string, iz: InputZone | undefined): HostValue {
  if (e.unavailable !== "") throw e.unavailableErr();
  const c = inputContext(e, iz);
  if (e.hostIntSessionInput !== null) {
    let n: bigint;
    try {
      n = e.hostIntSessionInput(c, text);
    } catch (err) {
      throw hostInputErr(e, text, err);
    } finally {
      noteInputRead(c, iz);
    }
    const u = c.unreported();
    if (u !== null) throw hostInputErr(e, text, u.error);
    if (typeof n !== "bigint") throw hostInputErr(e, text, null);
    e.checkInt(n);
    return hostIntValueOf(e, n);
  }
  let body: Uint8Array;
  try {
    body = e.hostSessionInput!(c, text);
  } catch (err) {
    throw hostInputErr(e, text, err);
  } finally {
    noteInputRead(c, iz);
  }
  const u = c.unreported();
  if (u !== null) throw hostInputErr(e, text, u.error);
  if (!(body instanceof Uint8Array)) throw hostInputErr(e, text, null);
  e.checkBytes(body.length);
  return hostValueOf(e, body);
}

// readTypmodInput runs host type e's typmod input over text under typmod tm in session iz
// (undefined: none), in place of the input followed by typmod_apply (host-types.md §2.5, A-2): its
// errors are the input's, and its result is checked as typmod_apply's is, against the class the use
// declared with tm stores in (layout-classes.md §13.7 7i item 5).
export function readTypmodInput(
  e: HostTypeEntry,
  text: string,
  tm: number,
  iz: InputZone | undefined,
): HostValue {
  if (e.unavailable !== "") throw e.unavailableErr();
  if (e.classTypmodInput !== null) {
    // A carried class's codec typmod input (interval_io's, builtin-registration.md §7 step 6c item
    // 6d).
    let cv: CarriedValue;
    try {
      cv = e.classTypmodInput(text, tm);
    } catch (err) {
      throw hostInputErr(e, text, err);
    }
    return hostClassValueOf(e, cv);
  }
  const c = e.typmodReadsSession ? inputContext(e, iz) : null;
  let v: HostValue;
  if (e.hostIntTypmodInput !== null) {
    let n: bigint;
    try {
      n = e.hostIntTypmodInput(c, text, tm);
    } catch (err) {
      throw hostInputErr(e, text, err);
    } finally {
      noteInputRead(c, iz);
    }
    const u = c?.unreported() ?? null;
    if (u !== null) throw hostInputErr(e, text, u.error);
    if (typeof n !== "bigint") throw hostInputErr(e, text, null);
    e.checkInt(n);
    v = hostIntValueOf(e, n);
  } else {
    let body: Uint8Array;
    try {
      body = e.hostTypmodInput!(c, text, tm);
    } catch (err) {
      throw hostInputErr(e, text, err);
    } finally {
      noteInputRead(c, iz);
    }
    const u = c?.unreported() ?? null;
    if (u !== null) throw hostInputErr(e, text, u.error);
    if (!(body instanceof Uint8Array)) throw hostInputErr(e, text, null);
    e.checkBytes(body.length);
    v = hostValueOf(e, body);
  }
  if (e.classRule !== null) checkUseClass(e, tm, v);
  return v;
}

// checkUseClass is the class error of v, a value of e, that the class e's use declared with typmod tm
// stores in cannot hold (layout-classes.md §13.7 7i item 5): 22003 outside an integer class's range,
// 22000 for a bytes(n) body of another width (catalog.ts checkHostUse over the use's class).
function checkUseClass(e: HostTypeEntry, tm: number, v: HostValue): void {
  const u = e.useClass(tm);
  if (u === null) return;
  const cls = HOST_CLASS_OF_CODE.get(u.classCode);
  if (cls === "int16" || cls === "int32" || cls === "int64") {
    const n = v.int;
    if (n === undefined) return;
    const ok =
      cls === "int16"
        ? n >= -32768n && n <= 32767n
        : cls === "int32"
          ? n >= -2147483648n && n <= 2147483647n
          : n >= -9223372036854775808n && n <= 9223372036854775807n;
    if (!ok) throw e.outOfRange();
  } else if (cls === "bytes") {
    const m = v.body?.length ?? 0;
    if (m !== u.width) {
      throw engineError(
        "data_exception",
        `a value of host type ${e.name} must be ${u.width} bytes, not ${m}`,
      );
    }
  }
}

// parseHost runs a host type's input over text (the I/O cast, a literal, a text parameter): a host
// EngineError passes through; any other error is 22P02. The result is checked against the class. A
// session-reading input reads here with no session in scope (an aggregate's INITCOND): UTC, the C
// collation and no transaction clock.
export function parseHost(e: HostTypeEntry, text: string): HostValue {
  if (e.unavailable !== "") throw e.unavailableErr();
  if (e.inline) {
    throw new Error(
      `BUG: the preloaded ${e.name} type's value is inline, never a host value (layout-classes.md §13.7)`,
    );
  }
  if (e.hostSessionInput !== null || e.hostIntSessionInput !== null) {
    return readSessionInput(e, text, undefined);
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
  if (e.carriesClass) {
    // A host type of a float, decimal, interval or jsonb class (builtin-registration.md §7 step 6c
    // item 6d): its input's value in its class's built-in form, carried with the type; a decimal is
    // checked against the class's limits.
    if (e.classInput === null) throw e.unavailableErr();
    let c: CarriedValue;
    try {
      c = e.classInput(text);
    } catch (err) {
      throw hostInputErr(e, text, err);
    }
    if (c.kind === "decimal") c = { kind: "decimal", dec: c.dec.checkCap() };
    return hostClassValueOf(e, c);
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

// parseTypeInputIn is parseTypeInput for a cast, a literal, a store or a bound parameter read in
// session iz (undefined: none — the ASCII casing table, UTC): a type whose codec reads the session
// (builtin-registration.md §3.6 item 5) reads text under it — jsonpath's compile under iz's casing
// table, unmetered; timestamptz's offset-less wall clock in iz's zone, the consult recorded in iz
// (timezones.md §9.3); any other type is parseTypeInput.
export function parseTypeInputIn(e: HostTypeEntry, text: string, iz: InputZone | undefined): Value {
  if (e.hostSessionInput !== null || e.hostIntSessionInput !== null) {
    // A host type's session-reading input (host-types.md §5.1, C2).
    return readSessionInput(e, text, iz);
  }
  if (e.zoneInput !== null && iz !== undefined) {
    let r: ZoneReading;
    try {
      r = e.zoneInput(text, iz.zone);
    } catch (err) {
      throw hostInputErr(e, text, err);
    }
    if (r.consulted) iz.consulted = true;
    return intEntryValue(e, r.micros);
  }
  if (e.sessionInput === null) return parseTypeInput(e, text);
  let out: string;
  try {
    out = e.sessionInput(text, iz?.prop, null);
  } catch (err) {
    throw hostInputErr(e, text, err);
  }
  return { kind: e.valueKind, text: out } as Value;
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
    // A preloaded string-valued type's value is its inline value of its codec's kind, never a body
    // (layout-classes.md §13.7 7g, 7j): bytea shares the class, text, bpchar, json and jsonpath do
    // not share its form.
    return {
      kind: e.valueKind as "text" | "bpchar" | "json" | "jsonpath",
      text: e.stringInput(text),
    };
  }
  // The preloaded jsonb's value is its inline value of its codec's kind, never a host value
  // (layout-classes.md §13.7 7j); no host type claims the class.
  if (e.jsonbInput !== null) return { kind: "jsonb", node: e.jsonbInput(text) };
  // The preloaded decimal's and interval's values are their own scalars' (layout-classes.md §13.7
  // 7h); no host type claims either class.
  if (e.decimalInput !== null) return { kind: "decimal", dec: e.decimalInput(text) };
  if (e.intervalInput !== null) return { kind: "interval", iv: e.intervalInput(text) };
  const n = e.intInput!(text);
  e.checkInt(n);
  // An integer-class built-in with no scalar member (date, time, timestamp, timestamptz) keeps its
  // codec's inline kind.
  if (e.valueKind !== null) return inlineIntValue(e, n);
  return { kind: "int", int: n };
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

// The comparison and pattern symbols SQL definitions may not bind (builtin-registration.md D8): their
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
export function builtinPrefixAccepts(symbol: string, t: HostOperand): boolean {
  if (symbol !== "-" || typeof t !== "string" || arrayOperand(t)) return false;
  return isInteger(t) || isDecimal(t) || isFloat(t) || isInterval(t);
}

// HostRegistration is the mutable host-extension state of an EnvironmentBuilder.
export type HostRegistration = {
  // A builder's types: jed's own (registerBuiltins, first) and then the host's. A frozen
  // registration (copyRegistration) holds only the host's, the built-ins in builtins.
  types: HostTypeEntry[];
  // builtins are jed's own types in a frozen registration (copyRegistration), in registration order:
  // process-wide entries, shared by every environment and never copied. SQL still names them through
  // the built-in names (scalarTypeFromName, preloadedNamed), so they are kept apart from the host
  // types the name lookups search. Absent on a builder's registration.
  builtins?: readonly HostTypeEntry[];
  casts: HostCastEntry[];
  operators: HostOperatorEntry[];
  // reserved is the reserved component's function and operator tier (reserved_tier.ts), which
  // registerBuiltins registers: the process-wide tier, shared by reference, never copied.
  reserved?: ReservedTier;
};

// The resolver owns container signatures and the probe of the built-in
// operator set. Avoid importing it while the preloaded types initialize.
type OperatorHooks = {
  accepts(
    symbol: string,
    left: HostOperand,
    right: HostOperand,
    types: readonly HostTypeEntry[],
  ): boolean;
  operand(types: readonly HostTypeEntry[], name: string): HostOperand;
  slotName(slot: HostSlot): string;
};
let operatorHooks: OperatorHooks;

export function setOperatorHooks(hooks: OperatorHooks): void {
  operatorHooks = hooks;
}

// builtinOperatorAccepts reports whether the built-in resolution of symbol accepts operands of types
// left and right (extensibility.md §4.2.2: a registration it would always shadow is 42723).
export function builtinOperatorAccepts(
  symbol: string,
  left: HostOperand,
  right: HostOperand,
  types: readonly HostTypeEntry[] = [],
): boolean {
  if (
    !arrayOperand(left) &&
    !arrayOperand(right) &&
    (sigIsRegistered(left) || sigIsRegistered(right))
  ) {
    // The built-ins accept a host operand only in `||` beside text (host-types.md §3).
    if (symbol !== "||") return false;
    const other = sigIsRegistered(left) ? right : left;
    return !sigIsHost(other) && (other === "text" || other === "bpchar");
  }
  try {
    return operatorHooks.accepts(symbol, left, right, types);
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
// lowercase identifier, 42710 for a built-in type name or a host type already registered, 22023
// for an empty component identity, a missing input or output, a category that is not one printable
// ASCII character (§2.4), or a custom key or `comparable: false` that is combined or not on varbytes
// (§2.3), and, for a type naming a type codec (HostCodecTypeSpec), 42883 for an unknown codec and
// 0A000 for one not offered to a host type. jed's own types are registered through this path too,
// first, by the builder itself (registerBuiltins): only they register under the reserved empty
// component.
export function registerHostType(reg: HostRegistration, t: HostTypeSpec | HostCodecTypeSpec): void {
  addHostType(reg, t, null);
}

// addHostType is registerHostType's path; builtin is set only by registerBuiltins (the seeding of
// builtin-registration.md §3.6 item 3), which registers each built-in's one process-wide entry.
function addHostType(
  reg: HostRegistration,
  t: HostTypeSpec | HostCodecTypeSpec,
  builtin: BuiltinType | null,
): void {
  if (typeof t.name !== "string" || !isHostTypeName(t.name)) {
    throw engineError("invalid_name", `invalid host type name ${JSON.stringify(t.name)}`);
  }
  const reserved = builtin !== null;
  if (
    (!reserved && builtinTypeName(t.name)) ||
    POLYMORPHIC_TYPE_NAMES.includes(t.name) ||
    findHostType(reg.types, t.name) !== null
  ) {
    throw engineError("duplicate_object", `type ${JSON.stringify(t.name)} already exists`);
  }
  if (typeof t.componentId !== "string" || (t.componentId === "" && !reserved)) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: component identity must not be empty`,
    );
  }
  let codec: EngineCodec | null = builtin?.codec ?? null;
  if (codec === null && "codec" in t && t.codec !== undefined) {
    const name = String(t.codec);
    const err = hostCodecError(t.name, name);
    if (err !== null) throw err;
    codec = engineCodecNamed(name)!;
  }
  const spec = t as HostBytesTypeSpec | HostIntTypeSpec | HostBoolTypeSpec;
  let layout: HostLayout;
  if (codec !== null) {
    // The codec supplies the class and the input and output (bound for every row: the engine_codec
    // unit test), and its typmod rules and session input (builtin-registration.md §7 step 6c item
    // 6c), and time_io its stored range (6d).
    if (builtin === null) checkCodecForms(t.name, spec, codec);
    layout = {
      classCode: HOST_CLASS_CODE.get(codec.row.class)!,
      width: codec.row.class === "bytes" ? codec.row.param : 0,
      gist: false,
      kind: 0,
      // decimal_io's typmod is numeric(p,s)'s packing, recorded in the type directory (flags bit 7),
      // so a column declared with one takes numeric(p,s)'s fixed-width slot (§7 step 7f). A
      // built-in's own entry never records it.
      decPack: builtin === null && codec.row.typmod === "decimal",
    };
  } else {
    layout = parseHostClass(t.name, spec.class);
    const lc = HOST_CLASS_OF_CODE.get(layout.classCode)!;
    if (CARRIED_CLASSES.has(lc)) {
      // A float, decimal, interval or jsonb class (builtin-registration.md §7 step 6c item 6d).
      checkClassLanes(t.name, spec, lc);
    } else {
      const session = layout.classCode !== HOST_CLASS_CODE.get("bool") && "sessionInput" in spec;
      if (
        (typeof spec.input !== "function" &&
          !(session && typeof spec.sessionInput === "function")) ||
        typeof spec.output !== "function"
      ) {
        throw engineError(
          "invalid_parameter_value",
          `host type ${t.name}: input and output are required`,
        );
      }
      checkInputForms(t.name, spec, layout);
    }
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
  const tmSpec = spec.typmod;
  if (cls === "bool" && tmSpec !== undefined && tmSpec !== null) {
    // A bool type takes no typmod (layout-classes.md §13.7 7d item 2).
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a bool class takes no type modifier`,
    );
  }
  const tm = tmSpec as
    | HostTypmodSpec<HostTypmodApply>
    | HostTypmodSpec<HostIntTypmodApply>
    | undefined;
  const classOf = tm?.classOf ?? null;
  if (classOf !== null && typeof classOf !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a class rule must be a function`,
    );
  }
  if (classOf !== null && tm!.in === undefined && tm!.textIn === undefined) {
    // A class rule maps a typmod to a class (layout-classes.md §13.7 7i item 1): a typmod spec of
    // only classOf registers no type modifier.
    throw engineError(
      "invalid_parameter_value",
      `host type ${t.name}: a class rule needs a type modifier`,
    );
  }
  const typmod = registrationTypmod(t.name, tm, isInt, cls!);
  const storedRange = (t as HostIntTypeSpec).storedRange;
  if (storedRange !== undefined && storedRange !== null) {
    if (typeof storedRange !== "function") {
      throw engineError(
        "invalid_parameter_value",
        `host type ${t.name}: a stored range must be a function`,
      );
    }
    if (codec !== null && codec.storedValid !== null) {
      throw engineError(
        "invalid_parameter_value",
        `host type ${t.name}: type codec ${codec.row.name} brings its own stored range`,
      );
    }
    if (!isInt) {
      // A stored range is an integer class's (A-3, builtin-registration.md §7 step 6c item 6d).
      throw engineError(
        "invalid_parameter_value",
        `host type ${t.name}: a stored range needs an integer class`,
      );
    }
  }
  const key = (t as HostBytesTypeSpec).key ?? null;
  if (key !== null && typeof key !== "function") {
    throw engineError("invalid_parameter_value", `host type ${t.name}: key must be a function`);
  }
  const notComparable = (t as HostBytesTypeSpec).comparable === false;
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
  if (builtin !== null) {
    // A built-in's one process-wide entry, built by the same conversion (§3.6 item 2).
    reg.types.push(builtin.entry!);
    return;
  }
  reg.types.push(newEntry(t, layout, version, category, preferred, typmod, key, codec, null));
}

// newEntry is the entry the registration path registers for t (its layout, version, category,
// preferred flag, typmod and key validated by it): t's own input and output, or its codec's in its
// class's value form. A built-in's entry (row set) also takes its codec's inline forms and typmod
// packing, its inline flag and a role type's scalar, whose rules give its directory flags
// (builtin-registration.md §3.6 item 1).
function newEntry(
  t: HostTypeSpec | HostCodecTypeSpec,
  layout: HostLayout,
  version: number,
  category: string,
  preferred: boolean,
  typmod: HostEntryTypmod | null,
  key: HostTypeKey | null,
  codec: EngineCodec | null,
  row: ScalarLayoutRow | null,
): HostTypeEntry {
  const cls = HOST_CLASS_OF_CODE.get(layout.classCode);
  let input: HostTypeInput | null = null;
  let output: HostTypeOutput | null = null;
  let intInput: HostIntInput | null = null;
  let intOutput: HostIntOutput | null = null;
  let boolIO: HostBoolIO | null = null;
  let forms: HostInputForms | null = null;
  let lanes: HostClassLanes | null = null;
  const storedRange = (t as HostIntTypeSpec).storedRange ?? null;
  if (storedRange !== null) {
    // An integer-class type's stored range (A-3, builtin-registration.md §7 step 6c item 6d).
    lanes = { input: null, output: null, typmodInput: null, storedValid: storedRange };
  }
  if (codec !== null) {
    input = codec.input;
    output = codec.output;
    intInput = codec.intInput;
    intOutput = codec.intOutput;
    boolIO = codec.boolIO;
    if (row === null) {
      // A host type naming a codec takes its typmod rules and session input as the host fields
      // express them (builtin-registration.md §7 step 6c item 6c): timestamp_io's and
      // timestamptz_io's precision as typmod_in / typmod_out / typmod_apply, timestamptz_io's zone
      // input, and its session output, rendering in the session zone.
      // From 6d a float, decimal, interval or jsonb codec's input and output in its class's lane,
      // with decimal_io's numeric(p,s) and interval_io's precision (and its typmod input), and
      // time_io's stored range (A-3).
      typmod = codec.hostTypmod ?? typmod;
      if (codec.hostLanes !== null) lanes = codec.hostLanes;
      if (codec.row.sessionInput && codec.zoneInput !== null) {
        forms = {
          typmodInput: null,
          intTypmodInput: null,
          typmodReadsSession: false,
          sessionInput: null,
          intSessionInput: null,
          zoneInput: codec.zoneInput,
          zoneOutput: true,
        };
      }
    }
  } else if (cls === "bool") {
    const bt = t as HostBoolTypeSpec;
    boolIO = { input: bt.input, output: bt.output };
  } else if (cls === "int16" || cls === "int32" || cls === "int64") {
    const it = t as HostIntTypeSpec;
    intInput = it.input ?? null;
    intOutput = it.output;
    forms = registrationForms(it, true);
  } else if (cls !== undefined && CARRIED_CLASSES.has(cls)) {
    // A float, decimal, interval or jsonb class (builtin-registration.md §7 step 6c item 6d): its
    // input and output over the class's built-in value, a float32 class's input rounded to binary32.
    const ct = t as unknown as {
      input: (text: string) => unknown;
      output: (v: unknown) => string;
    };
    const name = t.name;
    const form = carriedForm(classCarriedKind(cls));
    lanes = {
      input: (text: string): CarriedValue => {
        const r = carriedOfLane(cls, ct.input(text));
        if (r === null) {
          throw engineError(
            "data_exception",
            `a value of host type ${name} must be built from ${form}`,
          );
        }
        return r;
      },
      output: (c: CarriedValue): string => ct.output(carriedLaneValue(c)),
      typmodInput: null,
      storedValid: null,
    };
  } else {
    const bt = t as HostBytesTypeSpec;
    input = bt.input ?? null;
    output = bt.output;
    forms = registrationForms(bt, false);
  }
  if (codec === null || row === null) {
    return new HostTypeEntry(
      t.name,
      t.componentId,
      version,
      input,
      output,
      null,
      "",
      layout,
      intInput,
      intOutput,
      null,
      key,
      category,
      preferred,
      typmod,
      boolIO,
      null,
      null,
      null,
      null,
      null,
      null,
      forms,
      lanes,
    );
  }
  const scalar = scalarTypeFromName(row.id) ?? null;
  return new HostTypeEntry(
    t.name,
    t.componentId,
    version,
    input,
    output,
    null,
    "",
    layout,
    intInput,
    intOutput,
    {
      scalar,
      // A built-in type with a scalar member keeps its inline value form and its scalar. One with
      // none is its entry alone (§3.6 item 5): its values are host bodies (uuid, bytea), or keep the
      // inline value form its codec gives them (json's {kind: "json"}), which no host form shares.
      inline: scalar !== null || codec.valueKind !== null,
      ...(codec.valueKind !== null ? { valueKind: codec.valueKind } : {}),
      ...(codec.sessionInput !== null ? { sessionInput: codec.sessionInput } : {}),
      ...(codec.castIdentityBare ? { castIdentityBare: true } : {}),
      ...(codec.selectLiteral ? { selectLiteral: true } : {}),
      ...(codec.storedValid !== null ? { storedValid: codec.storedValid } : {}),
      ...(codec.inlineTypmod !== null ? { inlineTypmod: codec.inlineTypmod } : {}),
      ...(codec.declTypmod !== null ? { declTypmod: codec.declTypmod } : {}),
      ...(codec.typmodInput !== null ? { typmodInput: codec.typmodInput } : {}),
      ...(codec.clockLiteral !== null ? { clockLiteral: codec.clockLiteral } : {}),
      ...(codec.zoneInput !== null ? { zoneInput: codec.zoneInput } : {}),
      ...(codec.typmod !== null ? { typmod: codec.typmod } : {}),
    },
    key,
    category,
    preferred,
    typmod,
    boolIO,
    codec.floatIO,
    codec.stringIO,
    codec.decimalIO,
    codec.intervalIO,
    codec.widthOfTypmod,
    codec.jsonbIO,
  );
}

// checkClassLanes is registerType's check of a float, decimal, interval or jsonb class type
// (builtin-registration.md §7 step 6c item 6d): its input and output, and no form a carried class does
// not take — a session or typmod-aware input, a class rule (the integer and bytes lanes'), each SQLSTATE
// 22023. The fields are not its spec's: a JavaScript caller may still pass them.
function checkClassLanes(
  name: string,
  spec: HostBytesTypeSpec | HostIntTypeSpec | HostBoolTypeSpec,
  cls: LayoutClass,
): void {
  const bad = (msg: string): never => {
    throw engineError("invalid_parameter_value", `host type ${name}: ${msg}`);
  };
  if (typeof spec.input !== "function" || typeof spec.output !== "function") {
    bad("input and output are required");
  }
  if ("sessionInput" in spec && spec.sessionInput !== undefined) {
    bad(`a ${cls} class takes no session input`);
  }
  const tm = spec.typmod as HostTypmodSpec<unknown, unknown, unknown> | undefined | null;
  if (tm !== undefined && tm !== null) {
    if (tm.input !== undefined || tm.sessionInput !== undefined) {
      bad(`a ${cls} class takes no typmod input`);
    }
  }
}

// checkCodecForms is registerType's check of a type naming codec (builtin-registration.md §7 step 6c
// item 6c): the codec brings its input, so no input of the registration's own beside it, and a codec
// with a type modifier brings that too (SQLSTATE 22023).
function checkCodecForms(
  name: string,
  spec: HostBytesTypeSpec | HostIntTypeSpec | HostBoolTypeSpec,
  codec: EngineCodec,
): void {
  const tm = spec.typmod as HostTypmodSpec<unknown, unknown, unknown> | undefined | null;
  if (
    spec.input !== undefined ||
    ("sessionInput" in spec && spec.sessionInput !== undefined) ||
    (tm !== undefined && tm !== null && (tm.input !== undefined || tm.sessionInput !== undefined))
  ) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${name}: a type naming a codec takes its input from the codec`,
    );
  }
  if (codec.row.typmod !== "none" && tm !== undefined && tm !== null) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${name}: type codec ${codec.row.name} brings its own type modifier`,
    );
  }
}

// checkInputForms is registerType's check of a type's typmod-aware and session-reading inputs
// (builtin-registration.md §7 step 6c item 6c): functions where given, a bool class taking neither,
// a typmod input only on a type with a type modifier, and one form of typmod input (SQLSTATE 22023).
function checkInputForms(
  name: string,
  spec: HostBytesTypeSpec | HostIntTypeSpec | HostBoolTypeSpec,
  layout: HostLayout,
): void {
  const bad = (msg: string): never => {
    throw engineError("invalid_parameter_value", `host type ${name}: ${msg}`);
  };
  const bool = layout.classCode === HOST_CLASS_CODE.get("bool");
  if ("sessionInput" in spec && spec.sessionInput !== undefined) {
    if (bool) bad("a bool class takes no session input");
    if (typeof spec.sessionInput !== "function") bad("a session input must be a function");
  }
  const tm = spec.typmod as HostTypmodSpec<unknown, unknown, unknown> | undefined | null;
  if (tm === undefined || tm === null || bool) return;
  if (tm.input === undefined && tm.sessionInput === undefined) return;
  if (tm.in === undefined && tm.textIn === undefined) {
    bad("a typmod input needs a type modifier");
  }
  if (tm.input !== undefined && tm.sessionInput !== undefined) {
    bad("a typmod input and a session typmod input cannot be combined");
  }
  if (typeof (tm.input ?? tm.sessionInput) !== "function") bad("a typmod input must be a function");
}

// registrationForms is a registration's input forms as an entry holds them: its typmod input (a pure
// one wrapped in the session form, the context unused) and its session input; null for neither.
function registrationForms(
  spec: HostBytesTypeSpec | HostIntTypeSpec,
  isInt: boolean,
): HostInputForms | null {
  const tm = spec.typmod;
  const pure = tm?.input;
  const session = tm?.sessionInput;
  let typmodInput: EntrySessionTypmodInput | null = null;
  let intTypmodInput: EntryIntSessionTypmodInput | null = null;
  if (isInt) {
    const ip = pure as HostIntTypmodInput | undefined;
    const is = session as HostIntSessionTypmodInput | undefined;
    if (ip !== undefined) intTypmodInput = (_c, text, t) => ip(text, t);
    else if (is !== undefined) intTypmodInput = (c, text, t) => is(c!, text, t);
  } else {
    const bp = pure as HostTypmodInput | undefined;
    const bs = session as HostSessionTypmodInput | undefined;
    if (bp !== undefined) typmodInput = (_c, text, t) => bp(text, t);
    else if (bs !== undefined) typmodInput = (c, text, t) => bs(c!, text, t);
  }
  const sessionInput = isInt ? null : ((spec as HostBytesTypeSpec).sessionInput ?? null);
  const intSessionInput = isInt ? ((spec as HostIntTypeSpec).sessionInput ?? null) : null;
  if (
    typmodInput === null &&
    intTypmodInput === null &&
    sessionInput === null &&
    intSessionInput === null
  ) {
    return null;
  }
  return {
    typmodInput,
    intTypmodInput,
    typmodReadsSession: session !== undefined,
    sessionInput,
    intSessionInput,
  };
}

// registrationTypmod reads a registration's `typmod` (host-types.md §2.5): a reader, `out` and
// `apply` all functions (22023 otherwise) — apply over the body for a bytes class, over the bigint for
// an integer class.
function registrationTypmod(
  name: string,
  tm: HostTypmodSpec<HostTypmodApply> | HostTypmodSpec<HostIntTypmodApply> | undefined,
  isInt: boolean,
  cls: LayoutClass,
): HostEntryTypmod | null {
  if (tm === undefined || tm === null) return null;
  if (
    (tm.textIn === undefined ? typeof tm.in !== "function" : typeof tm.textIn !== "function") ||
    (tm.textIn !== undefined && tm.in !== undefined) ||
    typeof tm.out !== "function" ||
    typeof tm.apply !== "function"
  ) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${name}: typmod_in, typmod_out and typmod_apply are required together`,
    );
  }
  if (tm.textIn !== undefined && cls !== "varbytes" && cls !== "bytes") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${name}: a text type modifier needs a bytes class`,
    );
  }
  const reader: HostTypmodReader = tm.textIn === undefined ? { in: tm.in } : { textIn: tm.textIn };
  const classOf = tm.classOf ?? null;
  if (CARRIED_CLASSES.has(cls)) {
    if (classOf !== null) {
      throw engineError(
        "invalid_parameter_value",
        `host type ${name}: a class rule needs an integer or bytes class`,
      );
    }
    // A float, decimal, interval or jsonb class's typmod_apply takes and returns the class's lane value
    // (builtin-registration.md §7 step 6c item 6d); a result of another form is 22000.
    const apply = tm.apply as unknown as (v: unknown, typmod: number, explicit: boolean) => unknown;
    const classApply: HostClassTypmodApply = (c, typmod, explicit) => {
      const r = carriedOfLane(cls, apply(carriedLaneValue(c), typmod, explicit));
      if (r === null) {
        throw engineError(
          "data_exception",
          `a value of host type ${name} must be built from ${carriedForm(classCarriedKind(cls))}`,
        );
      }
      return r;
    };
    return { ...reader, out: tm.out, apply: null, intApply: null, classOf: null, classApply };
  }
  return isInt
    ? { ...reader, out: tm.out, apply: null, intApply: tm.apply as HostIntTypmodApply, classOf }
    : { ...reader, out: tm.out, apply: tm.apply as HostTypmodApply, intApply: null, classOf };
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
// "int32", "int64", "bool", "float32", "float64", "decimal", "interval", "jsonb", or "bytes(n)" with
// 1 ≤ n ≤ 255 written in decimal digits. Anything else is 22023.
function parseHostClass(name: string, cls: unknown): HostLayout {
  if (cls === undefined || cls === "varbytes")
    return { classCode: VARBYTES_CODE, width: 0, gist: false, kind: 0 };
  if (
    cls === "int16" ||
    cls === "int32" ||
    cls === "int64" ||
    cls === "bool" ||
    cls === "float32" ||
    cls === "float64" ||
    cls === "decimal" ||
    cls === "interval" ||
    cls === "jsonb"
  ) {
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

// Default and additional GiST classes share ownership, layout and operator checks (host-types.md §7).
export function registerHostGistOpclass(
  reg: HostRegistration,
  functions: readonly HostFuncEntry[],
  scope: string,
  typeName: string,
  op: HostGistOpclassSpec,
  named = false,
): void {
  const e = findHostType(reg.types, typeName);
  if (e === null) {
    throw engineError("undefined_object", `type ${JSON.stringify(typeName)} does not exist`);
  }
  if (!ownsType(reg, scope, e)) {
    // A type is its registering component's (builtin-registration.md D1 item 5's ownership, as a
    // cast's; jed's own types are the reserved component's): a component gives an opclass only to
    // a type it registered.
    throw engineError("insufficient_privilege", `must be owner of type ${typeName}`);
  }
  if (named && e.gist === null) {
    throw engineError("undefined_object", "register the default GiST operator class first");
  }
  if ((!named && e.gist !== null) || (op.name && e.gistClass(op.name) !== null)) {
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
  if (!hostGistClass(e.cls)) {
    // A type of another class has the scalar `=` opclass of its class, if any, instead
    // (host-types.md §7): only the bytes, integer and bool classes take an opclass of their own.
    throw engineError(
      "feature_not_supported",
      `a GiST operator class on host type ${JSON.stringify(typeName)} of class ${hostLayoutName({ ...e.layout(), gist: false, decPack: false })} is not supported yet`,
    );
  }
  if (typeof op.name !== "string" || op.name === "") {
    throw engineError("invalid_name", `host type ${e.name}: GiST opclass name must not be empty`);
  }
  const needsConsistent =
    (op.operators?.length ?? 0) > 0 || (!op.predicateBounds?.length && !op.ordering?.length);
  if (
    typeof op.union !== "function" ||
    ((needsConsistent || op.consistent !== undefined) && typeof op.consistent !== "function")
  ) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${e.name}: GiST opclass needs union and consistent`,
    );
  }
  const ops: HostGistOp[] = [];
  for (const o of op.operators ?? []) {
    const right = operandSig(reg, o.right);
    if (o.symbol === "=") {
      // The type's own equality (D8, not an overload): listed over (type, type), on a type that has
      // one (builtin-registration.md §7 step 7d).
      if (right !== e || !e.comparable) {
        throw engineError(
          "undefined_function",
          `operator does not exist: ${e.name} = ${sigName(right)}`,
        );
      }
      ops.push({ symbol: o.symbol, right });
      continue;
    }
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
  const entry = new HostGistEntry(
    op.name,
    ops,
    op.leafKey ?? null,
    op.union,
    op.consistent ?? (() => true),
    op.componentId !== undefined && op.componentId !== "" ? op.componentId : e.componentId,
    op.version !== undefined && op.version !== 0 ? op.version : e.version,
    resolveGistPredicates(reg, functions, e, op.predicateBounds ?? []),
    op.canonicalUnion === true,
    resolveGistOrdering(reg, functions, e, op.ordering ?? []),
  );
  if (named) {
    e.namedGist ??= new Map();
    e.namedGist.set(entry.name, entry);
  } else e.gist = entry;
}

function resolveGistOrdering(
  reg: HostRegistration,
  functions: readonly HostFuncEntry[],
  type: HostTypeEntry,
  ordering: HostGistOrder[],
): GistOrder[] {
  const result: GistOrder[] = [];
  for (const o of ordering) {
    const right = operandSig(reg, o.right);
    const op = reg.operators[hostOperatorIndex(reg, o.symbol, type, right)];
    if (op === undefined || op.reserved) {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${type.name} ${o.symbol} ${sigName(right)}`,
      );
    }
    const fn = functions[op.fn]!;
    if (fn.component !== type.component) {
      throw engineError(
        "insufficient_privilege",
        "GiST ordering function must belong to the indexed type's component",
      );
    }
    if (
      !fn.strict ||
      fn.volatility !== "immutable" ||
      fn.result !== "f64" ||
      fn.variadic ||
      result.some((d) => d.symbol === op.symbol && d.fn === op.fn)
    ) {
      throw engineError(
        "invalid_parameter_value",
        "GiST ordering requires a unique strict immutable f64 operator",
      );
    }
    if (typeof o.prepare !== "function") {
      throw engineError("invalid_parameter_value", "GiST ordering requires prepare");
    }
    result.push({ symbol: op.symbol, right: sigName(right), fn: op.fn, prepare: o.prepare });
  }
  return result;
}

function resolveGistPredicates(
  reg: HostRegistration,
  functions: readonly HostFuncEntry[],
  type: HostTypeEntry,
  predicates: HostGistPredicate[],
): GistPredicateMap {
  const byFunction = new Map<number, Map<number, HostGistPredicate["prepare"]>>();
  for (const p of predicates) {
    if (!Array.isArray(p.args) || !p.args.every((name) => typeof name === "string")) {
      throw engineError("invalid_parameter_value", "GiST predicate requires argument types");
    }
    const args = p.args.map((name) => sigType(reg.types, name));
    const id = operatorFunction(functions, p.name, p.args, args, false);
    if (id < 0) {
      throw engineError(
        "undefined_function",
        `GiST predicate function does not exist: ${p.name}(${p.args.join(", ")})`,
      );
    }
    const fn = functions[id]!;
    if (fn.component !== type.component) {
      throw engineError(
        "insufficient_privilege",
        "GiST predicate must belong to the indexed type's component",
      );
    }
    if (!fn.strict || fn.volatility !== "immutable" || fn.result !== "boolean" || fn.variadic) {
      throw engineError(
        "invalid_parameter_value",
        "GiST predicate must be a strict immutable boolean function",
      );
    }
    if (typeof p.prepare !== "function" || !Array.isArray(p.indexedArgs) || !p.indexedArgs.length) {
      throw engineError(
        "invalid_parameter_value",
        "GiST predicate requires prepare and an indexed argument",
      );
    }
    let positions = byFunction.get(id);
    if (positions === undefined) {
      positions = new Map();
      byFunction.set(id, positions);
    }
    for (const pos of p.indexedArgs) {
      if (!Number.isInteger(pos) || args[pos] !== type || positions.has(pos)) {
        throw engineError(
          "invalid_parameter_value",
          "invalid or repeated GiST predicate key position",
        );
      }
      positions.set(pos, p.prepare);
    }
  }
  return byFunction;
}

// registerHostGinOpclass gives a registered host type that is not an array a GIN operator class of
// its own (builtin-registration.md §7 step 7e), which CREATE INDEX … USING gin over a column of the
// type takes, in the component scope: 42704 for an unknown type, 42501 for a type another component
// (or jed) registered, 42710 when the type already has one, 22023 for a type with a class rule or a
// missing routine, 0A000 for a class other than bytes, integer or bool, 42602 for an empty name, and
// 42883 for an operator that is not a registered host operator.
export function registerHostGinOpclass(
  reg: HostRegistration,
  scope: string,
  typeName: string,
  op: HostGinOpclassSpec,
): void {
  const e = findHostType(reg.types, typeName);
  if (e === null) {
    throw engineError("undefined_object", `type ${JSON.stringify(typeName)} does not exist`);
  }
  if (!ownsType(reg, scope, e)) {
    throw engineError("insufficient_privilege", `must be owner of type ${typeName}`);
  }
  if (e.gin !== null) {
    throw engineError(
      "duplicate_object",
      `type ${JSON.stringify(typeName)} already has a GIN operator class`,
    );
  }
  if (e.classRule !== null) {
    throw engineError(
      "invalid_parameter_value",
      `host type ${typeName}: a type with a class rule takes no GIN operator class`,
    );
  }
  if (!hostGistClass(e.cls)) {
    throw engineError(
      "feature_not_supported",
      `a GIN operator class on host type ${JSON.stringify(typeName)} of class ${hostLayoutName({ ...e.layout(), gist: false, decPack: false })} is not supported yet`,
    );
  }
  if (typeof op.name !== "string" || op.name === "") {
    throw engineError("invalid_name", `host type ${typeName}: GIN opclass name must not be empty`);
  }
  if (typeof op.extractValue !== "function" || typeof op.extractQuery !== "function") {
    throw engineError(
      "invalid_parameter_value",
      `host type ${typeName}: GIN opclass needs extractValue and extractQuery`,
    );
  }
  const ops: HostGistOp[] = [];
  for (const o of op.operators ?? []) {
    const right = operandSig(reg, o.right);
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
  e.gin = new HostGinEntry(
    op.name,
    ops,
    op.extractValue,
    op.extractQuery,
    op.componentId !== undefined && op.componentId !== "" ? op.componentId : e.componentId,
    op.version !== undefined && op.version !== 0 ? op.version : e.version,
  );
}

// hostGistClass reports a layout class whose host type may register its own GiST opclass
// (host-types.md §7; builtin-registration.md §7 step 7c): the bytes classes, whose routines see the
// stored body, and the integer and bool classes, whose routines see the class's key bytes.
export function hostGistClass(cls: LayoutClass | undefined): boolean {
  if (cls === "varbytes" || cls === "bytes" || cls === "bool") return true;
  return LAYOUT_CLASSES.some((c) => c.name === cls && c.integer);
}

// A host function as registration needs it: its name, argument types and result.
// ekernel is set (non-null) on a function naming an engine kernel (HostFuncEntry.ekernel); slots on
// a generic one (HostFuncEntry.slots, extensibility.md §4.2.6), which no registered cast binds.
type FnSig = {
  name: string;
  argTypes: readonly HostSig[];
  result: HostSig;
  ekernel?: object | null;
  slots?: readonly object[] | null;
  prepare?: unknown;
  scalar?: () => boolean;
};

// concreteFn reports a function a cast may bind: a scalar one (neither set-returning nor
// a window function) of concrete scalar types.
function concreteFn(f: FnSig): boolean {
  return (f.slots ?? null) === null && (f.scalar === undefined || f.scalar());
}

// ownsType reports whether host type e was registered by the component scope (the builder's current
// one, EnvironmentBuilder.component): the types a cast or GiST opclass registered in it may name
// (builtin-registration.md D1 item 5).
function ownsType(reg: HostRegistration, scope: string, e: HostTypeEntry): boolean {
  return !e.preloaded() && reg.types.includes(e) && e.component === scope;
}

// registerHostCast adds cast c (host-types.md §5.2) in the component scope. A cast is registered by
// the component that owns its source or its target type (builtin-registration.md D1 item 5): one of
// them must be a host type the component registered, so a cast between two built-in types is
// refused, explicit ones included, as is one over a type another component registered. A registered
// cast to or from text replaces the type's I/O cast of that pair (§5.1). It fails, checked in this
// order, with 42704 for an unknown type, 42501 when neither type is a host type the component
// registered, 42P17 when the types are the same, 22023 for an unknown context, a coercion cost
// declared on a cast that is not implicit or one that is not a positive integer, or not exactly one
// of function and engineKernel, 42883 when no such function (or engine kernel) exists, 22023 when the
// kernel's contract does not admit the types, 0A000 when the function has a prepare hook, and 42710
// when the pair already has a registered cast. A cast naming an engine kernel adds the unnamed
// function entry backing it (kernelCast builds it): the entry to append to the builder's functions,
// returned; null for a function cast.
export function registerHostCast<F extends FnSig>(
  reg: HostRegistration,
  scope: string,
  functions: readonly F[],
  c: HostCastSpec,
  kernelCast: (kernel: string, src: HostSig, dst: HostSig) => F,
): F | null {
  const src = sigType(reg.types, c.source);
  const dst = sigType(reg.types, c.target);
  const owns = (t: HostSig): boolean => sigIsHost(t) && ownsType(reg, scope, t);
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
// `overloadable_operators`). The two restricted infix predicates require a host type (D8).
export function registerHostOperator(
  reg: HostRegistration,
  functions: readonly HostFuncEntry[],
  overloadable: readonly string[],
  lexing: OperatorLexing,
  o: HostOperatorSpec,
  seeding = false,
): void {
  const symbol = o.symbol;
  if (!lexing.lexes(symbol)) {
    throw engineError("syntax_error", `"${symbol}" is not an operator`);
  }
  if (o.prefix === true) {
    registerHostPrefixOperator(reg, functions, lexing, o, seeding);
    return;
  }
  // jed's own comparison and pattern operators register while seeding, closed (D8).
  const closed =
    CLOSED_OPERATORS.includes(symbol) || !(overloadable.includes(symbol) || lexing.generic(symbol));
  const predicate = !seeding && HOST_PREDICATE_OPERATORS.includes(symbol);
  if (closed && !seeding && !predicate) {
    throw engineError("feature_not_supported", `operator ${symbol} cannot be overloaded`);
  }
  const left = o.left ?? "";
  const l = operandSig(reg, left, seeding);
  const r = operandSig(reg, o.right, seeding);
  if (predicate && !sigIsRegistered(l) && !sigIsRegistered(r)) {
    throw engineError("feature_not_supported", `operator ${symbol} cannot be overloaded`);
  }
  const fn = operatorFunction(functions, o.function, [left, o.right], [l, r], seeding);
  if (fn < 0) {
    throw engineError(
      "undefined_function",
      `function ${o.function}(${sigName(l)}, ${sigName(r)}) does not exist`,
    );
  }
  if (
    !seeding &&
    (hostOperatorIndex(reg, symbol, l, r) >= 0 || builtinOperatorAccepts(symbol, l, r, reg.types))
  ) {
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
    if (predicate) {
      throw engineError(
        "invalid_function_definition",
        `the infix ${symbol} predicate must return boolean`,
      );
    }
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
  if (seeding) markReservedOperator(entry, left, o.right, closed);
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
  functions: readonly HostFuncEntry[],
  lexing: OperatorLexing,
  o: HostOperatorSpec,
  seeding: boolean,
): void {
  const symbol = o.symbol;
  if (!lexing.prefix(symbol)) {
    throw engineError(
      "feature_not_supported",
      `a prefix operator ${symbol} is not supported: the grammar parses no prefix form of ${symbol}`,
    );
  }
  const r = operandSig(reg, o.right, seeding);
  const fn = operatorFunction(functions, o.function, [o.right], [r], seeding);
  if (fn < 0) {
    throw engineError("undefined_function", `function ${o.function}(${sigName(r)}) does not exist`);
  }
  if (
    !seeding &&
    (hostOperatorIndex(reg, symbol, NONE_LEFT, r, true) >= 0 || builtinPrefixAccepts(symbol, r))
  ) {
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
  if (seeding) markReservedOperator(entry, "", o.right, false);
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

// operandSig is an operator registration's operand type named name: a registered type, or — only
// while jed's own registrations seed — a polymorphic pseudo-type, as NONE_LEFT (its function's slot
// carries it).
function operandSig(reg: HostRegistration, name: string, seeding = false): HostOperand {
  if (seeding && POLYMORPHIC_TYPE_NAMES.includes(name)) return NONE_LEFT;
  return operatorHooks.operand(reg.types, name);
}

// operatorFunction is the index of the scalar function an operator registration names: name taking
// exactly sigs (a concrete signature), or — while seeding — the function of name whose declared
// argument types are spelled names (a polymorphic one included); -1 when none.
function operatorFunction(
  functions: readonly HostFuncEntry[],
  name: string,
  names: readonly string[],
  sigs: readonly HostOperand[],
  seeding: boolean,
): number {
  // Fixed array slots go through the same declared signature lookup as scalars.
  // Only the reserved tier can name a polymorphic function.
  const id = namedFunction(
    functions,
    name,
    sigs.map((s, i) => (s === NONE_LEFT ? names[i]! : sigName(s))),
  );
  if (id < 0 || seeding) return id;
  const r = functions[id]!.rule;
  return r === null ||
    (r.kind === "fixed" &&
      r.fixed.kind === "exact" &&
      (r.fixed.ctype === null || r.fixed.ctype.kind === "array"))
    ? id
    : -1;
}

// namedFunction is the index of the scalar function of name whose declared argument types are
// spelled names — a polymorphic slot by its pseudo-type, any other by its type's name — or -1.
export function namedFunction(
  functions: readonly HostFuncEntry[],
  name: string,
  names: readonly string[],
): number {
  return functions.findIndex((f) => {
    if (f.name !== name || f.argTypes.length !== names.length) return false;
    if (!f.scalar()) return false;
    for (let i = 0; i < names.length; i++) {
      const sl = f.slots?.[i];
      const n = sl === undefined ? sigName(f.argTypes[i]!) : operatorHooks.slotName(sl);
      if (n !== names[i]) return false;
    }
    return true;
  });
}

// markReservedOperator marks an operator registered while jed's own registrations seed as reserved
// (its function id the reserved tier's), closed when its symbol takes no host operator (D8), and
// records its polymorphic operands.
function markReservedOperator(
  e: HostOperatorEntry,
  left: string,
  right: string,
  closed: boolean,
): void {
  e.reserved = true;
  if (closed) e.closed = true;
  const pl = POLYMORPHIC_TYPE_NAMES.includes(left) ? left : "";
  const pr = POLYMORPHIC_TYPE_NAMES.includes(right) ? right : "";
  if (pl !== "" || pr !== "") e.slots = [pl, pr];
}

// hostOperatorIndex is the index of the host operator symbol over (left, right) in reg.operators —
// the prefix operator over (right) when prefix — or -1.
export function hostOperatorIndex(
  reg: HostRegistration,
  symbol: string,
  left: HostOperand,
  right: HostOperand,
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
export function remapSig(t: HostSig, remap: Map<HostTypeEntry, HostTypeEntry>): HostSig;
export function remapSig(t: HostOperand, remap: Map<HostTypeEntry, HostTypeEntry>): HostOperand;
export function remapSig(t: HostOperand, remap: Map<HostTypeEntry, HostTypeEntry>): HostOperand {
  if (typeof t === "string") return t;
  return remap.get(t) ?? t;
}

// copyRegistration copies host type entries (and their opclasses) and re-points every signature in
// the casts and operators to the copies, so a builder and the environments it builds never share a
// mutable entry. remap receives the old → new entry map for the caller's functions. jed's own types
// (preloaded entries, registerBuiltins) are not copied: they move, as they are, to the result's
// builtins, out of its types (builtin-registration.md §3.6 item 2).
export function copyRegistration(
  reg: HostRegistration,
  remap: Map<HostTypeEntry, HostTypeEntry>,
): HostRegistration {
  const types: HostTypeEntry[] = [];
  const builtins: HostTypeEntry[] = [];
  for (const e of reg.types) {
    if (e.preloaded()) {
      // A built-in's entry is process-wide and immutable (builtin-registration.md §3.6 item 2).
      builtins.push(e);
      continue;
    }
    const c = e.clone();
    remap.set(e, c);
    types.push(c);
  }
  const remapGist = (g: HostGistEntry) =>
    new HostGistEntry(
      g.name,
      g.ops.map((op) => ({ symbol: op.symbol, right: remapSig(op.right, remap) })),
      g.leafKey,
      g.union,
      g.consistent,
      g.componentId,
      g.version,
      g.predicates,
      g.canonicalUnion,
      g.ordering,
    );
  for (const c of types) {
    if (c.gin !== null) {
      const g = c.gin;
      c.gin = new HostGinEntry(
        g.name,
        g.ops.map((op) => ({ symbol: op.symbol, right: remapSig(op.right, remap) })),
        g.extractValue,
        g.extractQuery,
        g.componentId,
        g.version,
      );
    }
    if (c.gist !== null) c.gist = remapGist(c.gist);
    if (c.namedGist) for (const [name, g] of c.namedGist) c.namedGist.set(name, remapGist(g));
  }
  return {
    types,
    builtins,
    reserved: reg.reserved,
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
