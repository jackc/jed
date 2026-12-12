// Type codecs (spec/functions/kernels.toml [[codec]]; spec/design/builtin-registration.md §3.6
// item 1; mirrors impl/go/engine_codec.go): the named engine kernels that supply a scalar type's text
// input and output and, for a type that takes one, its type modifier's packing. Every built-in scalar
// type names its codec when registerBuiltins registers it through the host-type path; a host type
// may name one whose row says `host` (HostCodecTypeSpec). The rows (name, type, class, typmod,
// session input, host flag) are generated (kernels_gen.ts); the binding of a name to its code is this
// file, hand-written (CLAUDE.md §5), and the engine_codec unit test checks that every row has a
// binder.
//
// Several inputs and outputs are owned by modules that import host_type.ts (directly or through an
// import cycle), so they are installed here as hooks by their owners (kernels.ts, value.ts,
// timezone.ts) and read only when a codec runs.

import { engineError } from "./errors.ts";
import { INTERVAL_QUALIFIERS } from "./datetime_units_gen.ts";
import { ENGINE_CODEC_ROWS, type EngineCodecRow } from "./kernels_gen.ts";
import type { ScalarType, TemporalTypmod } from "./types.ts";
import { parseUuid, renderUuid } from "./uuid.ts";
import { decodeByteaLiteral, renderByteaHex } from "./bytea.ts";
import { dateClockSpecial, parseDate, renderDate } from "./date.ts";
import { adjustTimeForTypmod, isValidTime, parseTime, renderTime } from "./time.ts";
import {
  adjustTimestampForTypmod,
  MAX_TIMESTAMP_PRECISION,
  parseTimestamp,
  renderTimestamp,
  renderTimestamptz,
} from "./timestamp.ts";
import type {
  HostBoolIO,
  HostClassLanes,
  HostEntryTypmod,
  HostIntInput,
  HostIntOutput,
  HostTypeInput,
  HostTypeOutput,
  PreloadedTypmod,
  TypmodParts,
  WidthOfTypmod,
} from "./host_type.ts";
import type { Decimal } from "./decimal.ts";
import type { Interval } from "./interval.ts";
import type { Typmod } from "./resolve.ts";
import type { JsonNode } from "./json.ts";
import type { PropertyTable } from "./collation.ts";
import type { Meter } from "./cost.ts";
import type { TypeMod } from "./ast.ts";
import type { CarriedValue, Value } from "./value.ts";
import type { ZoneRef } from "./timezone.ts";
import type { DecimalTypmod } from "./types.ts";

// ---- hooks: the inputs and outputs owned by modules that import host_type.ts ------------------

// intInputHook is the integers' text input, parseIntLiteral (set by kernels.ts, which owns it).
let intInputHook: ((text: string, ty: ScalarType) => bigint) | null = null;

export function setIntInputHook(f: (text: string, ty: ScalarType) => bigint): void {
  intInputHook = f;
}

// ZoneReading is a zone input's reading: the instant, and whether it consulted the zone (an
// offset-less wall clock does, timezones.md §9.3).
export interface ZoneReading {
  micros: bigint;
  consulted: boolean;
}

// ZoneInput is a codec's input under the session's time zone (timestamptz_in's): it reads text with
// an offset-less wall clock in zone and reports the consult.
export type ZoneInput = (text: string, zone: ZoneRef) => ZoneReading;

// timestamptzZoneInputHook is timestamptz_in in a zone, parseTimestamptzIn (set by timezone.ts,
// which owns it).
let timestamptzZoneInputHook: ZoneInput | null = null;

export function setTimestamptzZoneInputHook(f: ZoneInput): void {
  timestamptzZoneInputHook = f;
}

// timestamptzInputHook is timestamptz_in in UTC, parseTimestamptz with an offset-less input read at
// +00 (set by timezone.ts, which owns it).
let timestamptzInputHook: ((text: string) => bigint) | null = null;

export function setTimestamptzInputHook(f: (text: string) => bigint): void {
  timestamptzInputHook = f;
}

// boolInputHook is boolean's text input, parseBoolLiteral (set by kernels.ts, which owns it).
let boolInputHook: ((text: string) => boolean) | null = null;

export function setBoolInputHook(f: (text: string) => boolean): void {
  boolInputHook = f;
}

// floatInputHook is the floats' text input, parseFloatLiteral (set by kernels.ts, which owns it);
// floatOutputHook is their output, renderFloatPg (set by value.ts, likewise).
let floatInputHook: ((text: string, ty: ScalarType) => number) | null = null;
let floatOutputHook: ((v: number, is32: boolean) => string) | null = null;

export function setFloatInputHook(f: (text: string, ty: ScalarType) => number): void {
  floatInputHook = f;
}

export function setFloatOutputHook(f: (v: number, is32: boolean) => string): void {
  floatOutputHook = f;
}

// stringInputHook is the string types' text check, checkTextEncoding (set by kernels.ts, which
// imports lexer.ts, its owner).
let stringInputHook: ((text: string) => void) | null = null;

export function setStringInputHook(f: (text: string) => void): void {
  stringInputHook = f;
}

// decimalInputHook is numeric_in with no typmod, parseDecimalLiteral plus the unconstrained value caps
// (Decimal.checkCap), and intervalInputHook and intervalOutputHook are interval_in with no typmod and
// interval_out, parseInterval and renderInterval (set by kernels.ts, which imports their owners;
// importing interval.ts here would evaluate timezone.ts, which sets a hook here, too early).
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

// declPrecisionHook is the precision rule's declared typmod (time(p), timestamp(p): 0..6, a precision
// above 6 reduced to 6, 42601 on a second modifier), validateTemporalTypmod (set by eval_ops.ts, which
// owns it).
let declPrecisionHook: ((tm: TypeMod) => TypmodParts) | null = null;

export function setDeclPrecisionHook(f: (tm: TypeMod) => TypmodParts): void {
  declPrecisionHook = f;
}

// intervalTypmodHook is a qualified interval's cut to its qualifier and precision (adjustIntervalTypmod,
// interval.md §6.1), and intervalTypmodInputHook interval_in under a declared qualifier
// (parseIntervalTypmod: a bare field reads as the qualifier's last field); set by kernels.ts, which
// imports their owners.
let intervalTypmodHook: ((iv: Interval, tm: TemporalTypmod | null) => Interval) | null = null;
let intervalTypmodInputHook: ((text: string, tm: TemporalTypmod | null) => Interval) | null = null;

export function setIntervalTypmodHooks(
  adjust: (iv: Interval, tm: TemporalTypmod | null) => Interval,
  input: (text: string, tm: TemporalTypmod | null) => Interval,
): void {
  intervalTypmodHook = adjust;
  intervalTypmodInputHook = input;
}

// decimalTypmodHook validates numeric(p,s)'s written modifiers (validateDecimalTypmod: 1 … 1000, a
// scale of −1000 … 1000, 22023), and decimalCoerceHook rounds a decimal to a typmod and checks its
// precision (coerceDecimal, 22003); set by kernels.ts, which imports their owners.
let decimalTypmodHook: ((tm: TypeMod) => DecimalTypmod) | null = null;
let decimalCoerceHook: ((d: Decimal, tm: DecimalTypmod) => Decimal) | null = null;

export function setDecimalTypmodHooks(
  validate: (tm: TypeMod) => DecimalTypmod,
  coerce: (d: Decimal, tm: DecimalTypmod) => Decimal,
): void {
  decimalTypmodHook = validate;
  decimalCoerceHook = coerce;
}

// SessionInput is a codec's session input (EngineCodec.sessionInput): its input as a cast or a
// literal reads it under the session — prop the session's casing table (undefined: the ASCII table),
// m a per-row cast's meter, which the input charges (null: unmetered, a literal read at resolve).
export type SessionInput = (
  text: string,
  prop: PropertyTable | undefined,
  m: Meter | null,
) => string;

// jsonInputHook, jsonbInputHook, jsonbOutputHook and jsonpathInputHook are json_in (validateJson: the
// well-formedness check, the text kept verbatim), jsonb_in and jsonb_out (jsonbIn, jsonbOut) and
// jsonpath_in (the jsonpath compiler under the ASCII casing table, as the type-level input reads no
// environment, and its canonical render); jsonpathSessionHook is jsonpath_in as a cast or a literal
// reads it under the session (jsonpathSessionInput). Set by kernels.ts, which imports their owners
// (jsonpath.ts imports kernels.ts, so importing it here would close an import cycle).
let jsonInputHook: ((text: string) => void) | null = null;
let jsonbInputHook: ((text: string) => JsonNode) | null = null;
let jsonbOutputHook: ((v: JsonNode) => string) | null = null;
let jsonpathInputHook: ((text: string) => string) | null = null;
let jsonpathSessionHook: SessionInput | null = null;
let jsonpathStoredHook: ((text: string) => void) | null = null;

export function setJsonHooks(
  jsonInput: (text: string) => void,
  jsonbInput: (text: string) => JsonNode,
  jsonbOutput: (v: JsonNode) => string,
  jsonpathInput: (text: string) => string,
  jsonpathSession: SessionInput,
  jsonpathStored: (text: string) => void,
): void {
  jsonInputHook = jsonInput;
  jsonbInputHook = jsonbInput;
  jsonbOutputHook = jsonbOutput;
  jsonpathInputHook = jsonpathInput;
  jsonpathSessionHook = jsonpathSession;
  jsonpathStoredHook = jsonpathStored;
}

export function validateStoredJsonPath(text: string): void {
  jsonpathStoredHook!(text);
}

// ---- the inline value forms -------------------------------------------------------------------

// The input and output of the built-in types whose values are not host values (layout-classes.md
// §13.7): no host type takes them (the classes are not a host's to claim yet, or the codec has a
// typmod or a session input), so they have no API type. An f32's value is carried as the number of
// its binary32 value.
export type PreloadedFloatIO = { input: (text: string) => number; output: (v: number) => string };
export type PreloadedStringIO = { input: (text: string) => string; output: (v: string) => string };
export type PreloadedDecimalIO = {
  input: (text: string) => Decimal;
  output: (v: Decimal) => string;
};
export type PreloadedIntervalIO = {
  input: (text: string) => Interval;
  output: (v: Interval) => string;
};
export type PreloadedJsonbIO = {
  input: (text: string) => JsonNode;
  output: (v: JsonNode) => string;
};

// ---- typmod packings (format.md *Type reference*; layout-classes.md §13.8 item 5) -------------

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

// decimalWidthOfTypmod is decimal's rule from typmod to stored width (layout-classes.md §13.7 7h
// item 2; decimal.md §6a), its codec's: a numeric(p,s) table column takes a 2-byte slot for p <= 4,
// 4 for p <= 9, 8 for p <= 18 and 16 for p <= 38 (format.md "Fixed-width column slot"; v61 for 16);
// a wider precision or an unconstrained numeric keeps the variable-width codec (0). The class is
// decimal at every width (§14 item 10).
function decimalWidthOfTypmod(tm: Typmod): 0 | 2 | 4 | 8 | 16 {
  if (tm.decimal === null) return 0;
  const p = tm.decimal.precision;
  if (p < 1 || p > 38) return 0;
  return p <= 4 ? 2 : p <= 9 ? 4 : p <= 18 ? 8 : 16;
}

// ---- the codecs -------------------------------------------------------------------------------

// ClockLiteral is a codec's classification of a literal naming the transaction clock
// (EngineCodec.clockLiteral): the day offset from the clock's day, or the constant 'epoch'; null for
// any other literal.
export type ClockLiteral = (text: string) => { offsetDays: bigint; epoch: boolean } | null;

// InlineValueKind is the value kind of an inline-only codec's values (EngineCodec.valueKind).
export type InlineValueKind =
  | "text"
  | "bpchar"
  | "json"
  | "jsonb"
  | "jsonpath"
  | "date"
  | "time"
  | "timestamp"
  | "timestamptz"
  | "interval";

// EngineCodec is a codec's bound code: the input and output of every value form it serves.
export interface EngineCodec {
  readonly row: EngineCodecRow;
  // The host forms — a body (varbytes, bytes(n)), an integer or a boolean: what a host type naming
  // the codec takes, and what a body-held built-in (uuid, bytea) runs on.
  input: HostTypeInput | null;
  output: HostTypeOutput | null;
  intInput: HostIntInput | null;
  intOutput: HostIntOutput | null;
  boolIO: HostBoolIO | null;
  // The inline forms of the built-in types whose values are not host values.
  floatIO: PreloadedFloatIO | null;
  // valueKind is the value kind an inline-only codec's values take ("text", "bpchar", "json",
  // "jsonpath" for the string-valued ones, "jsonb"): its inline value form, which the type's values
  // keep, a string-valued one's held and stored as the varbytes class's body (layout-classes.md
  // §13.7 7g, 7j; builtin-registration.md §3.6 item 5); null for every other codec.
  valueKind: InlineValueKind | null;
  stringIO: PreloadedStringIO | null;
  jsonbIO: PreloadedJsonbIO | null;
  decimalIO: PreloadedDecimalIO | null;
  intervalIO: PreloadedIntervalIO | null;
  // sessionInput and castIdentityBare are a codec's cast rules (builtin-registration.md
  // §3.6 item 5), its entry's, which the host cast branch and every literal read take. sessionInput
  // is the input a cast or a literal reads under the session: jsonpath_in compiles under the
  // session's casing table (jsonpath.md §2.3), and a per-row cast passes its meter, which the compile
  // charges (§7); null reads the string input. castIdentityBare: a cast of a value of the type into
  // the type is its operand, with no cast node (PostgreSQL's), where an inline built-in's otherwise
  // keeps its node (its cost).
  sessionInput: SessionInput | null;
  castIdentityBare: boolean;
  // selectLiteral: a bare string literal an INSERT ... SELECT list projects adapts to a column of the
  // type, read by its input when the statement is analyzed (grammar.md §24) — the datetime codecs'. A
  // built-in type whose codec does not say so takes the literal as text (42804) when its values are
  // inline (a number, a boolean, json), as PostgreSQL's unknown literal does not.
  selectLiteral: boolean;
  // storedValid is the range a stored integer-class body of a built-in's inline values must hold,
  // checked on read (XX001): time's 0 ..= 24:00:00 (time.md §5); null for every other codec.
  storedValid: ((v: bigint) => boolean) | null;
  // inlineTypmod applies a declared typmod to a built-in's inline value: time(p) rounds to the
  // precision (time.md §4); null for every other codec. declTypmod validates a typmod declared on a
  // built-in with no scalar member (time(p)) by the codec's typmod rule; null for a codec whose types
  // read theirs elsewhere.
  inlineTypmod: ((v: Value, tm: TypmodParts) => Value) | null;
  declTypmod: ((tm: TypeMod) => TypmodParts) | null;
  // typmodInput reads text under a declared typmod, where that is not reading it and then applying
  // the typmod: an interval literal or stored string is read under its qualifier (`'5'` is 5 hours
  // under HOUR, interval.md §6.1). null for a codec whose typmod applies after the input.
  typmodInput: ((text: string, tm: TypmodParts) => Value) | null;
  // zoneInput is the input a literal, a store, a cast from text or a bound parameter reads under the
  // session's time zone: timestamptz_in reads an offset-less wall clock in the session zone and
  // reports the consult (timezones.md §9.3) — the row's session_input, which the type-level input
  // (intInput, UTC) does not read; null for every other codec.
  zoneInput: ZoneInput | null;
  // clockLiteral classifies a literal of the type that names the transaction clock rather than a
  // value: date's 'today', 'now', 'tomorrow' and 'yesterday' (offsetDays from the clock's day in the
  // session zone) and its constant 'epoch' (date.md §6), which a literal read takes ahead of the input
  // (a STABLE node, never a folded constant); null for every other codec.
  clockLiteral: ClockLiteral | null;
  // widthOfTypmod is the codec's rule from a typmod to a table column's slot width (decimal's,
  // layout-classes.md §14 item 11); null for every other codec.
  widthOfTypmod: WidthOfTypmod | null;
  // typmod is the codec's typmod packing into a type reference's i32 and back (format.md *Type
  // reference*, the row's typmod); null for a codec with none.
  typmod: PreloadedTypmod | null;
  // hostTypmod is the codec's typmod rules as a host type naming it takes them (host-types.md §2.5,
  // builtin-registration.md §7 step 6c item 6c): the precision rule's typmod_in (0 … 6, a larger one
  // taken as 6), `(p)`, and the rounding of an integer-class value to p fractional digits
  // (timestamp.md §8; time.md §4 for time_io); decimal_io's numeric(p,s) and interval_io's precision
  // over the class's value (§7 step 6c item 6d). null for a codec with another typmod or none.
  hostTypmod: HostEntryTypmod | null;
  // hostLanes is a float, decimal, interval or jsonb codec's input and output as a host type naming it
  // takes them, over the class's built-in value (a float32_io value rounded to binary32 as f32's is),
  // interval_io's typmod input (a string read under the precision), and time_io's stored range (A-3;
  // builtin-registration.md §7 step 6c item 6d). null for every other codec.
  hostLanes: HostClassLanes | null;
}

// precisionTypmodIn is the precision rule as a host typmod_in: the written modifiers as the declared
// precision rule reads them (declPrecisionHook), its precision the typmod.
function precisionTypmodIn(mods: bigint[]): number {
  const tm = declPrecisionHook!({
    precision: mods.length > 0 ? mods[0]! : null,
    scale: mods.length > 1 ? mods[1]! : null,
    intervalFields: 0,
  });
  return tm.temporal?.precision ?? MAX_TIMESTAMP_PRECISION;
}

// PRECISION_HOST_TYPMOD is the precision rule as a host type's typmod: typmod_in, `(p)`, and the
// rounding of a timestamp's or timestamptz's microseconds to p fractional digits in every context.
const PRECISION_HOST_TYPMOD: HostEntryTypmod = {
  in: precisionTypmodIn,
  out: (tm: number): string => `(${tm})`,
  apply: null,
  intApply: (v: bigint, tm: number): bigint => adjustTimestampForTypmod(v, tm),
};

// TIME_PRECISION_HOST_TYPMOD is time_io's precision rule as a host type's typmod: the precision
// rule's typmod_in and `(p)`, and the rounding of a time of day to p fractional digits in every
// context (time.md §4).
const TIME_PRECISION_HOST_TYPMOD: HostEntryTypmod = {
  in: precisionTypmodIn,
  out: (tm: number): string => `(${tm})`,
  apply: null,
  intApply: (v: bigint, tm: number): bigint => adjustTimeForTypmod(v, tm),
};

// decimalHostTypmodIn is numeric(p,s)'s rule as a host typmod_in (decimal.md §2): the written
// modifiers as validateDecimalTypmod reads them, packed as a type reference packs decimal's (p << 16 |
// s as an i16), which is never negative.
function decimalHostTypmodIn(mods: bigint[]): number {
  if (mods.length > 2) {
    throw engineError("syntax_error", "a numeric type takes at most a precision and a scale");
  }
  const d = decimalTypmodHook!({
    precision: mods.length > 0 ? mods[0]! : null,
    scale: mods.length > 1 ? mods[1]! : null,
    intervalFields: 0,
  });
  return DECIMAL_TYPMOD.pack({ decimal: d, varcharLen: null, temporal: null });
}

// decimalHostTypmodOut renders a packed numeric(p,s) typmod, `(p,s)`.
function decimalHostTypmodOut(tm: number): string {
  const t = DECIMAL_TYPMOD.unpack(tm)?.decimal ?? null;
  return t === null ? `(${tm})` : `(${t.precision},${t.scale})`;
}

// DECIMAL_HOST_TYPMOD is decimal_io's typmod as a host type's: numeric(p,s)'s typmod_in and `(p,s)`,
// and the rounding of a decimal to the scale with its precision check (22003), as a numeric(p,s) store
// or cast does (coerceDecimal), in every context.
const DECIMAL_HOST_TYPMOD: HostEntryTypmod = {
  in: decimalHostTypmodIn,
  out: decimalHostTypmodOut,
  apply: null,
  intApply: null,
  classApply: (c: CarriedValue, tm: number): CarriedValue => {
    const t = DECIMAL_TYPMOD.unpack(tm)?.decimal ?? null;
    if (t === null || c.kind !== "decimal") return c;
    return { kind: "decimal", dec: decimalCoerceHook!(c.dec, t) };
  },
};

// INTERVAL_HOST_TYPMOD is interval_io's typmod as a host type's: its precision (a host type name takes
// no field qualifier, `interval DAY TO SECOND` being the interval keyword's grammar), `(p)`, and the
// rounding of an interval to p fractional digits (interval.md §6.1), in every context.
const INTERVAL_HOST_TYPMOD: HostEntryTypmod = {
  in: precisionTypmodIn,
  out: (tm: number): string => `(${tm})`,
  apply: null,
  intApply: null,
  classApply: (c: CarriedValue, tm: number): CarriedValue => {
    if (c.kind !== "interval") return c;
    return { kind: "interval", iv: intervalTypmodHook!(c.iv, { fields: 0, precision: tm }) };
  },
};

// bindHostLanes gives a float, decimal, interval or jsonb codec its input and output as a host type
// naming it takes them (§7 step 6c item 6d): over the class's built-in value, a float32_io value
// rounded to binary32 as f32's is; interval_io's typmod input; time_io's stored range.
function bindHostLanes(c: EngineCodec): void {
  if (c.floatIO !== null) {
    const f32 = c.row.class === "float32";
    const io = c.floatIO;
    c.hostLanes = {
      input: (text: string): CarriedValue => {
        const f = io.input(text);
        return f32 ? { kind: "f32", value: Math.fround(f) } : { kind: "f64", value: f };
      },
      output: (v: CarriedValue): string => io.output((v as { value: number }).value),
      typmodInput: null,
      storedValid: null,
    };
  } else if (c.decimalIO !== null) {
    const io = c.decimalIO;
    c.hostLanes = {
      input: (text: string): CarriedValue => ({ kind: "decimal", dec: io.input(text) }),
      output: (v: CarriedValue): string => io.output((v as { dec: Decimal }).dec),
      typmodInput: null,
      storedValid: null,
    };
  } else if (c.intervalIO !== null) {
    const io = c.intervalIO;
    c.hostLanes = {
      input: (text: string): CarriedValue => ({ kind: "interval", iv: io.input(text) }),
      output: (v: CarriedValue): string => io.output((v as { iv: Interval }).iv),
      typmodInput: (text: string, tm: number): CarriedValue => ({
        kind: "interval",
        iv: intervalTypmodInputHook!(text, { fields: 0, precision: tm }),
      }),
      storedValid: null,
    };
  } else if (c.jsonbIO !== null) {
    const io = c.jsonbIO;
    c.hostLanes = {
      input: (text: string): CarriedValue => ({ kind: "jsonb", node: io.input(text) }),
      output: (v: CarriedValue): string => io.output((v as { node: JsonNode }).node),
      typmodInput: null,
      storedValid: null,
    };
  } else if (c.storedValid !== null) {
    // time_io's stored range (A-3): a host type naming it takes it.
    c.hostLanes = { input: null, output: null, typmodInput: null, storedValid: c.storedValid };
  }
}

// ENGINE_CODECS is every bound codec, indexed like ENGINE_CODEC_ROWS.
export const ENGINE_CODECS: readonly EngineCodec[] = ENGINE_CODEC_ROWS.map(bindEngineCodec);

// engineCodecNamed is the codec named name, or null.
export function engineCodecNamed(name: string): EngineCodec | null {
  for (const c of ENGINE_CODECS) if (c.row.name === name) return c;
  return null;
}

// engineCodecs lists the names of the type codecs a host type may name (HostCodecTypeSpec.codec), in
// catalog order (spec/functions/kernels.toml [[codec]] with host = true). The result is a fresh copy.
export function engineCodecs(): string[] {
  const out: string[] = [];
  for (const c of ENGINE_CODECS) if (c.row.host) out.push(c.row.name);
  return out;
}

// codecBound reports a codec with code for its class's value form.
export function codecBound(c: EngineCodec): boolean {
  return (
    c.input !== null ||
    c.intInput !== null ||
    c.boolIO !== null ||
    c.floatIO !== null ||
    c.stringIO !== null ||
    c.jsonbIO !== null ||
    c.decimalIO !== null ||
    c.intervalIO !== null
  );
}

// bindEngineCodec binds a codec row to its code from its name, and its typmod packing from the row's
// typmod. The inputs and outputs are PostgreSQL's typinput and typoutput as each type's design doc
// states them, with their error texts. A row with no binder is left with only its row (the unit test
// fails on it).
function bindEngineCodec(row: EngineCodecRow): EngineCodec {
  const c: EngineCodec = {
    row,
    input: null,
    output: null,
    intInput: null,
    intOutput: null,
    boolIO: null,
    floatIO: null,
    valueKind: null,
    stringIO: null,
    jsonbIO: null,
    decimalIO: null,
    intervalIO: null,
    sessionInput: null,
    castIdentityBare: false,
    selectLiteral: false,
    storedValid: null,
    inlineTypmod: null,
    declTypmod: null,
    typmodInput: null,
    zoneInput: null,
    clockLiteral: null,
    widthOfTypmod: null,
    typmod: null,
    hostTypmod: null,
    hostLanes: null,
  };
  switch (row.typmod) {
    case "length":
      c.typmod = LENGTH_TYPMOD;
      break;
    case "decimal":
      c.typmod = DECIMAL_TYPMOD;
      c.widthOfTypmod = decimalWidthOfTypmod;
      c.hostTypmod = DECIMAL_HOST_TYPMOD;
      break;
    case "precision":
      c.typmod = PRECISION_TYPMOD;
      c.declTypmod = (tm: TypeMod): TypmodParts => declPrecisionHook!(tm);
      // time(p) rounds a time of day (time.md §4); its stored range is the codec's (A-3, §7 step 6c
      // item 6d).
      c.hostTypmod = row.name === "time_io" ? TIME_PRECISION_HOST_TYPMOD : PRECISION_HOST_TYPMOD;
      break;
    case "interval":
      c.typmod = INTERVAL_TYPMOD;
      // The interval rule's declared typmod is the precision rule's (its qualifier and precision,
      // interval.md §6.1).
      c.declTypmod = (tm: TypeMod): TypmodParts => declPrecisionHook!(tm);
      c.hostTypmod = INTERVAL_HOST_TYPMOD;
      break;
  }
  switch (row.name) {
    case "int16_io":
      bindIntCodec(c, "i16");
      break;
    case "int32_io":
      bindIntCodec(c, "i32");
      break;
    case "int64_io":
      bindIntCodec(c, "i64");
      break;
    case "bool_io":
      // boolin (parseBoolLiteral: PostgreSQL's literal forms, 22P02) and boolout (`t` and `f`).
      c.boolIO = {
        input: (text: string): boolean => boolInputHook!(text),
        output: (v: boolean): string => (v ? "t" : "f"),
      };
      break;
    case "text_io":
    case "bpchar_io":
      // textin / bpcharin: valid UTF-8 without NUL (22021), the text kept as written. bpchar's
      // padding is its length typmod's, applied where a use declares one (bpchar.md §3).
      c.stringIO = {
        input: (text: string): string => {
          stringInputHook!(text);
          return text;
        },
        output: (v: string): string => v,
      };
      c.valueKind = row.name === "bpchar_io" ? "bpchar" : "text";
      break;
    case "decimal_io":
      // numeric_in with the value caps of an unconstrained numeric (decimal.md §6); numeric_out.
      c.decimalIO = {
        input: (text: string): Decimal => decimalInputHook!(text),
        output: (v: Decimal): string => v.render(),
      };
      break;
    case "bytea_io":
      // byteain / byteaout (types.md §13).
      c.input = decodeByteaLiteral;
      c.output = renderByteaHex;
      break;
    case "uuid_io":
      // uuid_in (its own 22P02 text) and uuid_out (types.md §14).
      c.input = (text: string): Uint8Array => {
        const r = parseUuid(text);
        if ("error" in r) {
          throw engineError(
            "invalid_text_representation",
            "invalid input syntax for type uuid: " + r.error,
          );
        }
        return r.bytes;
      };
      c.output = renderUuid;
      break;
    case "timestamp_io":
      // A built-in timestamp's values keep their inline kind ({kind: "timestamp"}), stored as the
      // int64 class's body; timestamp(p) rounds a value (timestamp.md §8).
      c.intInput = parseTimestamp;
      c.intOutput = renderTimestamp;
      c.valueKind = "timestamp";
      c.selectLiteral = true;
      c.inlineTypmod = (v: Value, tm: TypmodParts): Value => {
        if (v.kind !== "timestamp" || tm.temporal === null || tm.temporal.precision === null) {
          return v;
        }
        return {
          kind: "timestamp",
          micros: adjustTimestampForTypmod(v.micros, tm.temporal.precision),
        };
      };
      break;
    case "timestamptz_io":
      // timestamptz_in / timestamptz_out at the type level read no environment, so they take the
      // instant in UTC (renderTimestamptz's canonical +00); a cast or a literal reads the session
      // zone (the row's session_input, timestamp.md §3).
      c.intInput = (text: string): bigint => timestamptzInputHook!(text);
      c.intOutput = renderTimestamptz;
      // A cast, a literal, a store and a bound parameter read the session zone (zoneInput, the row's
      // session_input). A built-in timestamptz's values keep their inline kind ({kind:
      // "timestamptz"}), stored as the int64 class's body; timestamptz(p) rounds a value
      // (timestamp.md §8).
      c.zoneInput = (text: string, zone: ZoneRef): ZoneReading =>
        timestamptzZoneInputHook!(text, zone);
      c.valueKind = "timestamptz";
      c.selectLiteral = true;
      c.inlineTypmod = (v: Value, tm: TypmodParts): Value => {
        if (v.kind !== "timestamptz" || tm.temporal === null || tm.temporal.precision === null) {
          return v;
        }
        return {
          kind: "timestamptz",
          micros: adjustTimestampForTypmod(v.micros, tm.temporal.precision),
        };
      };
      break;
    case "interval_io":
      // interval_in (interval.md §3's PostgreSQL subset) and interval_out (IntervalStyle postgres).
      c.intervalIO = {
        input: (text: string): Interval => intervalInputHook!(text),
        output: (v: Interval): string => intervalOutputHook!(v),
      };
      // A built-in interval's values keep their inline kind ({kind: "interval"}), stored in the
      // interval class; a declared qualifier or precision cuts a value (inlineTypmod) and reads a
      // string under the qualifier (typmodInput, interval.md §6.1).
      c.valueKind = "interval";
      c.selectLiteral = true;
      c.inlineTypmod = (v: Value, tm: TypmodParts): Value => {
        if (v.kind !== "interval" || tm.temporal === null) return v;
        return { kind: "interval", iv: intervalTypmodHook!(v.iv, tm.temporal) };
      };
      c.typmodInput = (text: string, tm: TypmodParts): Value => ({
        kind: "interval",
        iv: intervalTypmodInputHook!(text, tm.temporal),
      });
      break;
    case "float32_io":
      bindFloatCodec(c, "f32");
      break;
    case "float64_io":
      bindFloatCodec(c, "f64");
      break;
    case "date_io":
      // A built-in date's values keep their inline kind ({kind: "date"}), stored as the int32 class's
      // body; a literal may name the transaction clock's day (date.md §6).
      c.intInput = parseDate;
      c.intOutput = renderDate;
      c.valueKind = "date";
      c.selectLiteral = true;
      c.clockLiteral = dateClockSpecial;
      break;
    case "time_io":
      // A built-in time's values keep their inline kind ({kind: "time"}), stored as the int64 class's
      // body, which must hold a time of day (time.md §5).
      c.intInput = parseTime;
      c.intOutput = renderTime;
      c.valueKind = "time";
      c.storedValid = isValidTime;
      c.selectLiteral = true;
      c.inlineTypmod = (v: Value, tm: TypmodParts): Value => {
        if (v.kind !== "time" || tm.temporal === null || tm.temporal.precision === null) return v;
        return { kind: "time", micros: adjustTimeForTypmod(v.micros, tm.temporal.precision) };
      };
      break;
    case "json_io":
      // json_in keeps the text verbatim once it is well formed (json.md §4).
      c.stringIO = {
        input: (text: string): string => {
          jsonInputHook!(text);
          return text;
        },
        output: (v: string): string => v,
      };
      c.valueKind = "json";
      break;
    case "jsonb_io":
      c.jsonbIO = {
        input: (text: string): JsonNode => jsonbInputHook!(text),
        output: (v: JsonNode): string => jsonbOutputHook!(v),
      };
      c.valueKind = "jsonb";
      break;
    case "jsonpath_io":
      // jsonpath_in compiles under the ASCII casing table and keeps the canonical render
      // (jsonpath.md §2.3).
      c.stringIO = {
        input: (text: string): string => jsonpathInputHook!(text),
        output: (v: string): string => v,
      };
      c.valueKind = "jsonpath";
      // A cast or a literal compiles under the session's casing table (its like_regex `i` flag
      // folds the pattern), and a cast's per-row compile is metered as jsonpath_compile (jsonpath.md
      // §7). As PostgreSQL's, an identity cast is its operand.
      c.sessionInput = (text, prop, m): string => jsonpathSessionHook!(text, prop, m);
      c.castIdentityBare = true;
      break;
  }
  bindHostLanes(c);
  return c;
}

// bindIntCodec binds an integer's int2in/int4in/int8in (parseIntLiteral: types.md §5's 22P02 and
// 22003) and its decimal-digit output.
function bindIntCodec(c: EngineCodec, s: ScalarType): void {
  c.intInput = (text: string): bigint => intInputHook!(text, s);
  c.intOutput = (v: bigint): string => v.toString();
}

// bindFloatCodec binds float4in/float8in (parseFloatLiteral: float.md §4) and float4out/float8out
// (renderFloatPg: the shortest round trip, float.md §9).
function bindFloatCodec(c: EngineCodec, s: "f32" | "f64"): void {
  c.floatIO = {
    input: (text: string): number => floatInputHook!(text, s),
    output: (v: number): string => floatOutputHook!(v, s === "f32"),
  };
}

// hostCodecError is a host type's registration error for naming codec: 42883 for an unknown one,
// 0A000 for one the catalog does not offer a host type (its class not yet a host's to claim, a typmod
// or a session input: kernels.toml's host flag); null when the codec is offered.
export function hostCodecError(typeName: string, codec: string): Error | null {
  const c = engineCodecNamed(codec);
  if (c === null) {
    return engineError(
      "undefined_function",
      `host type ${typeName}: type codec ${JSON.stringify(codec)} does not exist`,
    );
  }
  if (!c.row.host) {
    return engineError(
      "feature_not_supported",
      `host type ${typeName}: type codec ${codec} is not offered to a host type`,
    );
  }
  return null;
}
