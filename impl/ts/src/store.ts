// storeValue coerces a value into a column for storage (shared by INSERT and UPDATE). NULL
// honours NOT NULL (23502); an integer into an integer column is range-checked (22003); an
// integer into a decimal column widens (int→decimal) then coerces to the typmod; a decimal into
// a decimal column coerces to the typmod (rounds, precision-checks → 22003); a boolean into a
// boolean column is accepted as-is; a cross-family value (decimal→int, text→int, etc.) is 42804.
import { codePointCount } from "./memsize.ts";
import type { Value } from "./value.ts";
import { checkArraySize } from "./array_shape.ts";
import type { DecimalTypmod, ScalarType, TemporalTypmod } from "./types.ts";
import { EngineError, engineError, notNullViolation } from "./errors.ts";
import { ASSIGNMENT_MISMATCH } from "./error_hint.ts";
import {
  arrayValue,
  bpcharTrim,
  bpcharValue,
  boolValue,
  compositeValue,
  dateValue,
  timeValue,
  decimalValue,
  eq3,
  float32Value,
  float64Value,
  intValue,
  intervalValue,
  jsonPathValue,
  jsonValue,
  jsonbValue,
  nullValue,
  parseArrayLiteral,
  parseRecordTokens,
  rangeValue,
  textValue,
  timestampValue,
  timestamptzValue,
} from "./value.ts";
import {
  canonicalName,
  inRange,
  isBool,
  isDecimal,
  isFloat,
  isInteger,
  isInterval,
  isText,
  isBpchar,
} from "./types.ts";
import { Decimal } from "./decimal.ts";
import { float32FromText } from "./float_input.ts";
import { decimalCmpWork, makeFloat, makeFloatCast } from "./eval.ts";
import { parseFloatLiteral } from "./kernels.ts";
import { buildNestedArray, coerceStringLiteral, coerceStringToRange } from "./executor.ts";
import {
  NEG_INFINITY,
  POS_INFINITY,
  adjustTimestampForTypmod,
  parseTimestamp,
  parseTimestamptzInput,
} from "./timestamp.ts";
import { DATE_NEG_INFINITY, DATE_POS_INFINITY, dateClockSpecial, parseDate } from "./date.ts";
import { adjustIntervalForTypmod, parseIntervalTypmod, tsShift } from "./interval.ts";
import { adjustTimeForTypmod, parseTime, timeAddMicros, timeOfDay, timeSubMicros } from "./time.ts";
import { jsonbIn, jsonbOut, validateJson } from "./json.ts";
import { compile as compileJsonPath, render as renderJsonPath } from "./jsonpath.ts";
import type { BinaryOp, InsertValue, Literal } from "./ast.ts";
import { checkHostUse, type ColField, type ColType } from "./catalog.ts";
import type { EnumType } from "./enum_type.ts";
import {
  bindHost,
  type HostTypeEntry,
  inlineEntryOf,
  inlineValueText,
  parseTypeInput,
  parseTypeInputIn,
  readTypmodInput,
} from "./host_type.ts";
import { castAppliesIn, lookupPreloadedCast } from "./cast_registry.ts";
import { storeHostTypmod } from "./host_typmod.ts";
import { rangeElemDesc, rangeElemOfCol } from "./range.ts";
import type { DateConvertTo, Engine, EvalEnv, RExpr } from "./executor.ts";
import type { Environment } from "./environment.ts";
import type { StmtRng } from "./seam.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import type { Interval } from "./interval.ts";
import type { InputZone, ZoneRef } from "./timezone.ts";
import { instantToLocalMicros, localToInstantMicros } from "./timezone.ts";
export function storeValue(
  v: Value,
  colTy: ScalarType,
  typmod: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
  notNull: boolean,
  colName: string,
  iz: InputZone,
): Value {
  switch (v.kind) {
    case "null":
      if (notNull) {
        throw notNullViolation(colName);
      }
      return nullValue();
    case "int":
      if (isInteger(colTy)) {
        if (!inRange(colTy, v.int)) throw overflow(colTy);
        return intValue(v.int);
      }
      if (isDecimal(colTy)) return decimalValue(coerceDecimal(Decimal.fromBigInt(v.int), typmod));
      // An integer stores into a float column by its implicit cast (spec/design/float.md §6): the
      // nearest binary32 / binary64.
      if (isFloat(colTy))
        return makeFloat(
          colTy,
          colTy === "f32" ? float32FromText(v.int.toString()) : Number(v.int),
        );
      throw typeError(
        "cannot store an integer value in " + canonicalName(colTy) + " column " + colName,
      );
    case "decimal":
      if (isDecimal(colTy)) return decimalValue(coerceDecimal(v.dec, typmod));
      // A decimal stores into a float column by its implicit cast (decimal→float at the width,
      // ties-to-even — float.md §6); a value beyond the width's range, or a non-zero one that
      // rounds to zero, traps 22003.
      if (isFloat(colTy)) {
        const d = colTy === "f32" ? float32FromText(v.dec.render()) : Number(v.dec.render());
        if (!Number.isFinite(d)) throw overflow(colTy);
        if (d === 0 && !v.dec.isZero()) throw floatUnderflow();
        return makeFloat(colTy, d);
      }
      throw typeError(
        "cannot store a decimal value in " + canonicalName(colTy) + " column " + colName,
      );
    case "f32":
      // f32 into f32 stores as-is; into f64 widens losslessly (every binary32 is an
      // exact binary64 — float.md §2). Bits (incl -0/NaN) preserved. No cross-family store.
      if (colTy === "f32") return v;
      if (colTy === "f64") return float64Value(v.value);
      throw typeError("cannot store a f32 value in " + canonicalName(colTy) + " column " + colName);
    case "f64":
      // f64 into f64 stores as-is; into f32 it takes PostgreSQL's assignment cast (nearest
      // binary32; 22003 beyond the range or on underflow — float.md §6).
      if (colTy === "f64") return v;
      if (colTy === "f32") return makeFloatCast("f32", v.value);
      throw typeError("cannot store a f64 value in " + canonicalName(colTy) + " column " + colName);
    // A bpchar value (spec/design/bpchar.md §3/§6): into a bpchar column it takes the char(n)
    // assignment rule; into a text / varchar column it is stripped (the implicit bpchar → text cast),
    // then the varchar rule applies. Any other column is 42804.
    case "bpchar":
      if (isBpchar(colTy)) return bpcharValue(coerceBpcharStore(v.text, varcharLen, colName));
      if (isText(colTy))
        return textValue(coerceVarcharStore(bpcharTrim(v.text), varcharLen, colName));
      throw typeError(
        "cannot store a bpchar value in " + canonicalName(colTy) + " column " + colName,
      );
    case "text":
      if (isText(colTy)) {
        // A varchar(n) column enforces its length on store (assignment semantics): over-length
        // traps 22001, unless the excess is all spaces (truncate) — spec/design/types.md §15.
        return textValue(coerceVarcharStore(v.text, varcharLen, colName));
      }
      // text → bpchar keeps the value; a char(n) column pads it (bpchar.md §3).
      if (isBpchar(colTy)) return bpcharValue(coerceBpcharStore(v.text, varcharLen, colName));
      // ... or to an interval column (spec/design/interval.md); bad input traps 22007/22008. A
      // qualified column reads it under its qualifier and cuts it (§6.1).
      if (isInterval(colTy)) return intervalValue(parseIntervalTypmod(v.text, temporal));
      // ... or to a float column via float's input parse (the float8in spellings — sign/digits/
      // e-notation/Infinity/NaN; spec/design/float.md §4); malformed → 22P02, out of range → 22003.
      // So `INSERT ... VALUES ('NaN')` works (a bare decimal literal cannot spell NaN/Infinity).
      if (isFloat(colTy)) {
        const n = parseFloatLiteral(v.text, colTy);
        return colTy === "f32" ? float32Value(n) : float64Value(n);
      }
      throw typeError(
        "cannot store a text value in " + canonicalName(colTy) + " column " + colName,
      );
    case "timestamp":
      throw typeError(
        "cannot store a timestamp value in " + canonicalName(colTy) + " column " + colName,
      );
    case "timestamptz":
      throw typeError(
        "cannot store a timestamptz value in " + canonicalName(colTy) + " column " + colName,
      );
    case "date":
      throw typeError(
        "cannot store a date value in " + canonicalName(colTy) + " column " + colName,
      );
    case "time":
      throw typeError(
        "cannot store a time value in " + canonicalName(colTy) + " column " + colName,
      );
    case "interval":
      if (isInterval(colTy)) return intervalValue(adjustIntervalTypmod(v.iv, temporal));
      throw typeError(
        "cannot store an interval value in " + canonicalName(colTy) + " column " + colName,
      );
    // A json value stores into a json column (storeInline); json → jsonb remains explicit-only.
    case "json":
      throw typeError(
        "cannot store a json value in " + canonicalName(colTy) + " column " + colName,
      );
    // A jsonb value stores into a jsonb column (storeInline).
    case "jsonb":
      throw typeError(
        "cannot store a jsonb value in " + canonicalName(colTy) + " column " + colName,
      );
    // A jsonpath value stores into a jsonpath column (storeInline).
    case "jsonpath":
      throw typeError(
        "cannot store a jsonpath value in " + canonicalName(colTy) + " column " + colName,
      );
    case "enum":
      // An enum never assigns to a scalar column: enum → text is an explicit cast (enum.md §2).
      throw typeError(
        "cannot store an enum value in " + canonicalName(colTy) + " column " + colName,
      );
    case "host":
      // A host value assigns only through a registered assignment cast, applied at resolve.
      throw typeError(
        "cannot store a " + v.type + " value in " + canonicalName(colTy) + " column " + colName,
      );
    default: // bool
      if (isBool(colTy)) return v;
      throw typeError(
        "cannot store a boolean value in " + canonicalName(colTy) + " column " + colName,
      );
  }
}

// adjustTimestampTypmod rounds a timestamp / timestamptz to a timestamp(p) typmod (timestamp.md
// §8); no typmod (or no precision) passes it through.
export function adjustTimestampTypmod(m: bigint, tm: TemporalTypmod | null): bigint {
  if (tm === null || tm.precision === null) return m;
  return adjustTimestampForTypmod(m, tm.precision);
}

// adjustTimeTypmod rounds a time to a time(p) typmod (time.md §4); no typmod (or no precision)
// passes it through.
export function adjustTimeTypmod(t: bigint, tm: TemporalTypmod | null): bigint {
  if (tm === null || tm.precision === null) return t;
  return adjustTimeForTypmod(t, tm.precision);
}

// adjustIntervalTypmod cuts an interval to its qualifier and precision typmod (interval.md §6.1);
// no typmod passes it through.
export function adjustIntervalTypmod(iv: Interval, tm: TemporalTypmod | null): Interval {
  return tm === null ? iv : adjustIntervalForTypmod(iv, tm);
}

// coerceDecimal coerces a decimal into a column's typmod: round to the declared scale and
// precision-check (22003) for numeric(p,s); for an unconstrained numeric column just cap-check.
export function coerceDecimal(d: Decimal, typmod: DecimalTypmod | null): Decimal {
  return typmod !== null ? d.coerceToTypmod(typmod.precision, typmod.scale) : d.checkCap();
}

// castArrayTypmod applies an array's element typmod to every non-NULL element under the
// EXPLICIT-CAST rule (spec/design/array.md §13): a decimal rounds to numeric(p,s) (22003 past p), a
// text cuts to varchar(n) code points (never 22001), a timestamp rounds and an interval is cut and
// rounded. The shape and NULL elements are kept; a non-array value (NULL) passes through.
export function castArrayTypmod(
  v: Value,
  tm: {
    decimal: DecimalTypmod | null;
    varcharLen: number | null;
    temporal: TemporalTypmod | null;
  },
): Value {
  if (tm.decimal === null && tm.varcharLen === null && tm.temporal === null) return v;
  if (v.kind !== "array") return v;
  const elements = v.elements.map((e): Value => {
    switch (e.kind) {
      case "decimal":
        return tm.decimal !== null ? decimalValue(coerceDecimal(e.dec, tm.decimal)) : e;
      case "text":
        return tm.varcharLen !== null ? textValue(truncateToChars(e.text, tm.varcharLen)) : e;
      // A char(n) element pads or cuts to n (bpchar.md §3, explicit rule).
      case "bpchar":
        return tm.varcharLen !== null ? bpcharValue(bpcharCastToLen(e.text, tm.varcharLen)) : e;
      case "timestamp":
        return { kind: "timestamp", micros: adjustTimestampTypmod(e.micros, tm.temporal) };
      case "timestamptz":
        return { kind: "timestamptz", micros: adjustTimestampTypmod(e.micros, tm.temporal) };
      case "interval":
        return { kind: "interval", iv: adjustIntervalTypmod(e.iv, tm.temporal) };
      case "time":
        return { kind: "time", micros: adjustTimeTypmod(e.micros, tm.temporal) };
      default:
        return e;
    }
  });
  return { kind: "array", dims: v.dims, lbounds: v.lbounds, elements };
}

// truncateToChars truncates a text value to at most n code points (the explicit varchar(n) cast
// rule — spec/design/types.md §15). JS strings are UTF-16, so the [...s] code-point iterator is
// used, NOT s.slice, which would split astral characters mid-surrogate.
export function truncateToChars(s: string, n: number): string {
  if (codePointCount(s) <= n) return s;
  return [...s].slice(0, n).join("");
}

// bpcharCastToLen pads or cuts a bpchar value to exactly n code points — the explicit ::char(n) cast
// rule (spec/design/bpchar.md §3): a shorter value gains trailing spaces, a longer one is cut.
export function bpcharCastToLen(s: string, n: number): string {
  const len = codePointCount(s);
  if (len > n) return [...s].slice(0, n).join("");
  return len === n ? s : s + " ".repeat(n - len);
}

// coerceBpcharStore coerces a value into a char(n) column/field for STORAGE — the assignment rule
// (bpchar.md §3): shorter than n pads with spaces; longer traps 22001 unless every excess code point
// is a space, then it is cut to n. A null len (an unbounded bpchar) stores the value unchanged.
export function coerceBpcharStore(s: string, len: number | null, colName: string): string {
  if (len === null) return s;
  const count = codePointCount(s);
  if (count <= len) return count === len ? s : s + " ".repeat(len - count);
  const cps = [...s];
  for (let i = len; i < cps.length; i++) {
    if (cps[i] !== " ") {
      throw engineError(
        "string_data_right_truncation",
        `value too long for type character(${len}) in column ${colName}`,
      )
        .withDataType(`bpchar(${len})`)
        .withColumn(colName);
    }
  }
  return cps.slice(0, len).join("");
}

// coerceVarcharStore coerces a text value into a varchar(n) column/field for STORAGE (the
// assignment rule — spec/design/types.md §15): a value longer than n code points traps 22001,
// UNLESS every excess code point is a space (U+0020), in which case it is silently truncated to n
// (the SQL-standard trailing-space exception PostgreSQL implements). A null varcharLen (an
// unbounded text column) passes the value through unchanged.
export function coerceVarcharStore(s: string, varcharLen: number | null, colName: string): string {
  if (varcharLen === null || codePointCount(s) <= varcharLen) return s;
  const cps = [...s];
  for (let i = varcharLen; i < cps.length; i++) {
    if (cps[i] !== " ") {
      throw engineError(
        "string_data_right_truncation",
        `value too long for type varchar(${varcharLen}) in column ${colName}`,
      )
        .withDataType(`varchar(${varcharLen})`)
        .withColumn(colName);
    }
  }
  return cps.slice(0, varcharLen).join("");
}

// literalToValue wraps a parsed literal as a runtime value (type-check/coercion is storeValue).
export function literalToValue(lit: Literal): Value {
  switch (lit.kind) {
    case "null":
      return nullValue();
    case "int":
      return intValue(lit.int);
    case "bool":
      return { kind: "bool", value: lit.value };
    case "text":
      return textValue(lit.text);
    default: // decimal
      return decimalValue(lit.dec);
  }
}

// coerceForStore coerces a value into a column of resolved ColType (spec/design/composite.md §4):
// a scalar dispatches to storeValue; a composite to storeComposite. The single store-coercion seam
// the INSERT/UPDATE paths use.
export function coerceForStore(
  v: Value,
  ty: ColType,
  typmod: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
  hostTypmod: number | null,
  notNull: boolean,
  colName: string,
  iz: InputZone,
): Value {
  if (ty.kind === "scalar") {
    if (ty.host !== undefined) {
      if (
        v.kind === "text" &&
        ty.host.typmodInput !== null &&
        ty.host.unavailable === "" &&
        (typmod !== null || varcharLen !== null || temporal !== null)
      ) {
        // A string read under the declared typmod (an interval under its qualifier, interval.md
        // §6.1), not read and then cut.
        return ty.host.typmodInput(v.text, { decimal: typmod, varcharLen, temporal });
      }
      if (v.kind === "text" && hostTypmod !== null && ty.host.hasTypmodInput()) {
        // A host type's typmod input reads the string under the declared typmod, in place of its
        // input and the store's typmod_apply (host-types.md §2.5), charged as that call.
        if (iz.meter !== null) iz.meter.charge(COSTS.operatorEval);
        return readTypmodInput(ty.host, v.text, hostTypmod, iz);
      }
      const hv = storeHost(v, ty.host, notNull, colName, iz);
      if (ty.host.inlineTypmod !== null && hv.kind !== "null") {
        // A built-in's own typmod (time(p)), its codec's rule.
        return ty.host.applyInlineTypmod(hv, { decimal: typmod, varcharLen, temporal });
      }
      // A declared typmod (host-types.md §2.5): the store's typmod_apply, explicit false.
      if (hostTypmod === null) return hv;
      const av = storeHostTypmod(hv, ty.host, hostTypmod, iz);
      // Its result must fit the class the use stores in (layout-classes.md §13.7 7i item 5).
      if (ty.host.classRule !== null) checkHostUse(ty, av);
      return av;
    }
    return storeValue(v, ty.scalar, typmod, varcharLen, temporal, notNull, colName, iz);
  }
  if (ty.kind === "array") {
    const e = colTypeHostEntry(ty.elem);
    if (v.kind === "text" && e !== null && e.hasTypmodInput()) {
      // An array literal of a host element with a typmod input (materializeInsertValue): each
      // element read under the declared typmod, in place of its input and typmod_apply
      // (host-types.md §2.5); with no typmod declared, read and stored as any array literal.
      if (hostTypmod === null) {
        const a = coerceStringToArray(v.text, ty.elem, iz);
        return storeArray(a, ty.elem, typmod, varcharLen, temporal, null, notNull, colName, iz);
      }
      return coerceStringToArrayUnder(v.text, ty.elem, hostTypmod, iz);
    }
    return storeArray(v, ty.elem, typmod, varcharLen, temporal, hostTypmod, notNull, colName, iz);
  }
  if (ty.kind === "range") return storeRange(v, ty.elem, notNull, colName, iz);
  if (ty.kind === "enum") return storeEnum(v, ty.t, notNull, colName);
  return storeComposite(v, ty.name, ty.fields, notNull, colName, iz);
}

// storeHost coerces a value into a host-type column (spec/design/host-types.md §3): NULL honours
// NOT NULL (23502); a host value of the column's type is taken; a text value — a bound parameter —
// is read by the type's input (22P02); any other value, another host type's included, is the
// built-in store mismatch 42804 (layout-classes.md §13.1). An unavailable type is XX002 (§9). iz is
// the session a text value is read in (null: none).
export function storeHost(
  v: Value,
  e: HostTypeEntry,
  notNull: boolean,
  colName: string,
  iz: InputZone | null,
): Value {
  if (e.unavailable !== "") throw e.unavailableErr();
  if (e.inline) return storeInline(v, e, notNull, colName, iz);
  switch (v.kind) {
    case "null":
      if (notNull) throw notNullViolation(colName);
      return v;
    case "host":
      if (v.entry === e) return v;
      if (v.type !== e.name) {
        throw typeError(`cannot store ${storedValueNoun(v)} value in ${e.name} column ${colName}`);
      }
      return bindHost(v, e);
    case "text":
      // A STABLE input reads the store's session (host-types.md §5.1).
      return parseTypeInputIn(e, v.text, iz ?? undefined);
    default:
      throw typeError(`cannot store ${storedValueNoun(v)} value in ${e.name} column ${colName}`);
  }
}

// storeInline is storeHost for a built-in type with no scalar member whose values are inline (json,
// jsonb, jsonpath; builtin-registration.md §3.6 item 5): NULL honours NOT NULL (23502); a value of its
// inline kind is taken; a text value (a bound parameter, an adapted literal) is read by its input
// (22P02) in session iz (parseTypeInputIn: jsonpath's compile reads its casing table, jsonpath.md
// §1); a value of a type with a casts.toml assignment cast into it (jsonb → json, json.md §6.1,
// admitted at resolve by inlineAssignable) is converted by that I/O cast, its text read by the input;
// any other value is the store mismatch 42804.
function storeInline(
  v: Value,
  e: HostTypeEntry,
  notNull: boolean,
  colName: string,
  iz: InputZone | null,
): Value {
  if (v.kind === "null") {
    if (notNull) throw notNullViolation(colName);
    return v;
  }
  if (v.kind === e.valueKind) return v;
  if (v.kind === "text") return parseTypeInputIn(e, v.text, iz ?? undefined);
  const src = inlineEntryOf(v);
  if (src !== null) {
    const c = lookupPreloadedCast(src, e);
    if (c !== null && castAppliesIn(c, "assignment")) {
      // jsonb_out's canonical text is well-formed json, so the input's check is skipped.
      if (v.kind === "jsonb" && e.valueKind === "json") return jsonValue(jsonbOut(v.node));
      return parseTypeInput(e, inlineValueText(src, v));
    }
  }
  throw typeError(`cannot store ${storedValueNoun(v)} value in ${e.name} column ${colName}`);
}

// storedValueNoun names a scalar value's type in a store mismatch, as storeValue's arms do ("an
// integer", "a uuid"), so a host column reports a mismatch as a built-in column does
// (layout-classes.md §13.1).
function storedValueNoun(v: Value): string {
  switch (v.kind) {
    case "int":
      return "an integer";
    case "decimal":
      return "a decimal";
    case "bpchar":
      return "a bpchar";
    case "text":
      return "a text";
    case "timestamp":
      return "a timestamp";
    case "timestamptz":
      return "a timestamptz";
    case "date":
      return "a date";
    case "time":
      return "a time";
    case "interval":
      return "an interval";
    case "f32":
      return "a f32";
    case "f64":
      return "a f64";
    case "json":
      return "a json";
    case "jsonb":
      return "a jsonb";
    case "jsonpath":
      return "a jsonpath";
    case "enum":
      return "an enum";
    case "host":
      return "a " + v.type;
    case "bool":
      return "a boolean";
  }
  return "a non-scalar";
}

// storeEnum coerces a value into an ENUM column (spec/design/enum.md §2): NULL honours NOT NULL
// (23502); an enum value of the column's type is mapped to the type's shared label entry (a value the
// resolver typed for this enum always names one); a text value — a bound parameter, PostgreSQL's
// text-format parameter — is read by enum_in (22P02 for no such label); any other value is a 42804.
export function storeEnum(v: Value, t: EnumType, notNull: boolean, colName: string): Value {
  if (v.kind === "null") {
    if (notNull) throw notNullViolation(colName);
    return v;
  }
  if (v.kind === "enum") {
    const entry = t.byKey(v.e.sortKey);
    if (entry !== undefined && entry.label === v.e.label) return { kind: "enum", e: entry };
    throw typeError(
      `cannot store a value of another enum type in enum column ${colName} (type ${t.name})`,
    );
  }
  if (v.kind === "text") return { kind: "enum", e: t.parse(v.text) };
  throw typeError(`cannot store a non-enum value in enum column ${colName} (type ${t.name})`);
}

// storeRange coerces a value into a RANGE column (spec/design/ranges.md §4): NULL honours NOT NULL
// (23502); a range value is already canonical + element-typed by the resolver (the literal/cast
// path canonicalized it), so each present finite bound is re-coerced to the element type as a
// belt-and-suspenders identity (an unconstrained scalar coercion — no typmod, NULL-tolerant) and
// the value passes through; any other value is a 42804. An infinite bound is null and skipped;
// bounds are never NULL here (a null bound is infinite, not NULL), so the element store is never
// NOT NULL.
export function storeRange(
  v: Value,
  elem: ColType,
  notNull: boolean,
  colName: string,
  iz: InputZone,
): Value {
  if (v.kind === "null") {
    if (notNull) {
      throw notNullViolation(colName);
    }
    return nullValue();
  }
  if (v.kind !== "range") {
    throw typeError("cannot store a non-range value in range column " + colName);
  }
  if (v.empty) return v;
  const coerce = (b: Value | null): Value | null =>
    b === null ? null : coerceForStore(b, elem, null, null, null, null, false, colName, iz);
  return rangeValue(coerce(v.lower), coerce(v.upper), v.lowerInc, v.upperInc);
}

// storeArray coerces a value into an ARRAY column (spec/design/array.md §4): NULL honours NOT NULL
// (23502); an array value coerces each element to the declared element type and the array's element
// typmod (array.md §13 — the assignment rule) via coerceForStore (a NULL element is allowed — array
// elements are nullable). Any other value is a 42804.
export function storeArray(
  v: Value,
  elem: ColType,
  typmod: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
  hostTypmod: number | null,
  notNull: boolean,
  colName: string,
  iz: InputZone,
): Value {
  if (v.kind === "null") {
    if (notNull) {
      throw notNullViolation(colName);
    }
    return nullValue();
  }
  if (v.kind !== "array") {
    throw typeError("cannot store a non-array value in array column " + colName);
  }
  // Elements are nullable and take the array's element typmod. The shape (dims/lbounds) is
  // preserved.
  const out = v.elements.map((el) =>
    coerceForStore(el, elem, typmod, varcharLen, temporal, hostTypmod, false, colName, iz),
  );
  return { kind: "array", dims: v.dims, lbounds: v.lbounds, elements: out };
}

// storeComposite coerces a value into a COMPOSITE column (spec/design/composite.md §4): NULL honours
// NOT NULL (23502); a composite value must have exactly the declared field count (42804) and each
// field is coerced to its declared field type via coerceForStore (recursing); any other value is a
// 42804. A NULL field of a NOT NULL composite field traps 23502.
export function storeComposite(
  v: Value,
  typeName: string,
  fields: ColField[],
  notNull: boolean,
  colName: string,
  iz: InputZone,
): Value {
  if (v.kind === "null") {
    if (notNull) {
      throw notNullViolation(colName);
    }
    return nullValue();
  }
  if (v.kind !== "composite") {
    throw typeError(
      "cannot store a non-record value in composite column " + colName + " (type " + typeName + ")",
    );
  }
  if (v.fields.length !== fields.length) {
    throw typeError(
      "row has " +
        v.fields.length +
        " fields but composite type " +
        typeName +
        " has " +
        fields.length,
    ).noHint();
  }
  const out: Value[] = new Array(fields.length);
  for (let i = 0; i < fields.length; i++) {
    const f = fields[i]!;
    out[i] = coerceForStore(
      v.fields[i]!,
      f.type,
      f.typmod,
      f.varcharLen,
      f.temporal,
      f.hostTypmod,
      f.notNull,
      f.name,
      iz,
    );
  }
  return compositeValue(out);
}

// materializeInsertValue materializes one INSERT VALUES slot into a Value against the column's
// resolved ColType (spec/design/composite.md §1/§4): a scalar slot is a literal or a bound $N; a
// composite slot is a ROW(…) whose fields recurse against the composite's field types, or a bound
// $N. The result is then fully coerced/range-checked by coerceForStore. DEFAULT is handled by the
// caller at the top level (it is not a valid field inside a ROW(…)).
export function materializeInsertValue(
  iv: InsertValue,
  ty: ColType,
  bound: Value[],
  iz: InputZone,
): Value {
  if (ty.kind === "array") {
    switch (iv.kind) {
      case "array": {
        checkArraySize(iv.elements.length);
        // ARRAY[e, …]: a nested constructor (an element is itself ARRAY[…]) stacks the sub-arrays
        // into a higher dimension (mirrors the evaluator's buildNestedArray, spec/design/array.md
        // §4); otherwise each element materializes against the element type into a flat 1-D array. A
        // scalar mixed with an array sub-element errors 42804 (materialized against the array type).
        if (iv.elements.some((el) => el.kind === "array")) {
          const subs = iv.elements.map((el) => materializeInsertValue(el, ty, bound, iz));
          return buildNestedArray(subs);
        }
        const vals = iv.elements.map((el) => materializeInsertValue(el, ty.elem, bound, iz));
        return arrayValue(vals);
      }
      case "param":
        return bound[iv.index - 1]!;
      case "row":
        throw typeError("cannot assign a record value to an array column");
      case "lit":
        // A bare string literal adapts to the array context via array_in (the same
        // string-adapts-to-context rule bytea/uuid use — spec/design/array.md §7). A host element
        // with a typmod input is read under the column's typmod, by coerceForStore, which has it.
        if (iv.lit.kind === "text") {
          if (colTypeHostEntry(ty.elem)?.hasTypmodInput() === true) return textValue(iv.lit.text);
          return coerceStringToArray(iv.lit.text, ty.elem, iz);
        }
        if (iv.lit.kind === "null") return nullValue();
        throw typeError("cannot assign a scalar value to an array column");
      case "expr":
        // Only a top-level slot is a general expression; the caller evaluates it.
        throw new Error("a VALUES expression slot is evaluated by the caller");
      default: // default
        throw engineError("syntax_error", "DEFAULT is not allowed inside ARRAY[...]");
    }
  }
  if (ty.kind === "range") {
    // The descriptor (for canonicalization) is the range element's (spec/design/ranges.md §3/§4).
    const elem = rangeElemOfCol(ty.elem);
    if (elem === undefined) throw new Error("a range column's element always has a range type");
    const desc = rangeElemDesc(elem);
    switch (iv.kind) {
      case "lit":
        // A bare string literal adapts to the range context via range_in (the same
        // string-adapts-to-context rule array/bytea/uuid use — spec/design/ranges.md §5).
        if (iv.lit.kind === "text") return coerceStringToRange(iv.lit.text, desc, iz);
        if (iv.lit.kind === "null") return nullValue();
        throw typeError("cannot assign a scalar value to a range column");
      case "param":
        return bound[iv.index - 1]!;
      case "array":
        throw typeError("cannot assign an array value to a range column");
      case "row":
        throw typeError("cannot assign a record value to a range column");
      case "expr":
        // Only a top-level slot is a general expression; the caller evaluates it.
        throw new Error("a VALUES expression slot is evaluated by the caller");
      default: // default
        throw engineError("syntax_error", "DEFAULT is not allowed inside ROW(...)");
    }
  }
  if (ty.kind === "enum") {
    // An enum slot (spec/design/enum.md §2): a string literal adapts through enum_in, a bare NULL is
    // the enum's NULL, a bound $N passes to the column coercion.
    switch (iv.kind) {
      case "param":
        return bound[iv.index - 1]!;
      case "lit":
        if (iv.lit.kind === "null") return nullValue();
        if (iv.lit.kind === "text") return { kind: "enum", e: ty.t.parse(iv.lit.text) };
        throw typeError(`cannot assign a non-enum value to enum column (type ${ty.t.name})`);
      case "row":
        throw typeError(`cannot assign a non-enum value to enum column (type ${ty.t.name})`);
      case "array":
        throw typeError(`cannot assign an array value to enum column (type ${ty.t.name})`);
      case "expr":
        // Only a top-level slot is a general expression; the caller evaluates it.
        throw new Error("a VALUES expression slot is evaluated by the caller");
      default: // default
        throw engineError("syntax_error", "DEFAULT is not allowed inside ROW(...)");
    }
  }
  if (ty.kind === "scalar") {
    switch (iv.kind) {
      case "lit":
        return literalToValue(iv.lit);
      case "param":
        return bound[iv.index - 1]!;
      case "row":
        throw typeError("cannot assign a record value to a " + canonicalName(ty.scalar) + " field");
      case "array":
        throw typeError("cannot assign an array value to a " + canonicalName(ty.scalar) + " field");
      case "expr":
        // Only a top-level slot is a general expression; the caller evaluates it.
        throw new Error("a VALUES expression slot is evaluated by the caller");
      default: // default
        throw engineError("syntax_error", "DEFAULT is not allowed inside ROW(...)");
    }
  }
  // ty is a composite column type.
  switch (iv.kind) {
    case "row": {
      if (iv.fields.length !== ty.fields.length) {
        // PostgreSQL's 42846 "cannot cast type record to T" (composite.md §12).
        throw engineError(
          "cannot_coerce",
          "ROW has " +
            iv.fields.length +
            " fields but composite type " +
            ty.name +
            " has " +
            ty.fields.length,
        ).noHint();
      }
      const vals: Value[] = new Array(ty.fields.length);
      for (let i = 0; i < ty.fields.length; i++)
        vals[i] = materializeInsertValue(iv.fields[i]!, ty.fields[i]!.type, bound, iz);
      return compositeValue(vals);
    }
    case "param":
      return bound[iv.index - 1]!;
    case "lit":
      // A bare NULL adapts to the composite as its whole-value NULL, and a bare string literal
      // adapts via record_in — the same unknown-literal-adapts-to-context rule the array/range arms
      // and the scalar slots follow (spec/design/composite.md §8).
      if (iv.lit.kind === "null") return nullValue();
      if (iv.lit.kind === "text") return coerceRecordTextToValue(iv.lit.text, ty, iz);
      throw typeError("cannot assign a scalar value to composite column (type " + ty.name + ")");
    case "array":
      throw typeError("cannot assign an array value to composite column (type " + ty.name + ")");
    case "expr":
      // Only a top-level slot is a general expression; the caller evaluates it.
      throw new Error("a VALUES expression slot is evaluated by the caller");
    default: // default
      throw engineError("syntax_error", "DEFAULT is not allowed inside ROW(...)");
  }
}

// coerceStringToArray parses a text array literal into an array Value against the element ColType
// via array_in (spec/design/array.md §7): each element is coerced to the element type as it is read
// (an unquoted NULL token → NULL element), so its own error precedes a later structural one. A
// malformed literal is 22P02 with PostgreSQL's Detail (error-fields.md §9.9.2).
export function coerceStringToArray(s: string, elem: ColType, iz: InputZone): Value {
  return coerceStringToArrayUnder(s, elem, null, iz);
}

// coerceStringToArrayUnder is coerceStringToArray with a host element read under the host typmod tm
// (null: none) by its type's typmod input, when it has one (host-types.md §2.5), in place of its input
// and typmod_apply.
export function coerceStringToArrayUnder(
  s: string,
  elem: ColType,
  tm: number | null,
  iz: InputZone,
): Value {
  const he = tm !== null ? colTypeHostEntry(elem) : null;
  const under = he?.hasTypmodInput() === true;
  return readArrayValues(s, (tok) => {
    if (under) return readTypmodInput(he!, tok, tm!, iz);
    // Coerce the token to the element type (a scalar via the string-literal coercion, a composite
    // via record_in — array-of-composite, spec/design/array.md §12 AC1 / §7).
    return coerceArrayElementText(tok, elem, iz);
  });
}

function readArrayValues(s: string, convert: (tok: string) => Value): Value {
  const parsed = parseArrayLiteral(s, (tok) => (tok === null ? nullValue() : convert(tok)));
  return {
    kind: "array",
    dims: parsed.dims,
    lbounds: parsed.lbounds,
    elements: parsed.elements,
  };
}

// A character field read by record_in takes its declared length at input (composite.md §8).
// Check each array element as it is read, before a later malformed token can mask its error.
export function readRecordCharacter(
  text: string,
  ty: ColType,
  len: number,
  name: string,
  iz: InputZone,
): Value {
  const elem = ty.kind === "array" ? ty.elem : ty;
  const read = (s: string) =>
    coerceForStore(textValue(s), elem, null, len, null, null, false, name, iz);
  return ty.kind === "array" ? readArrayValues(text, read) : read(text);
}

// colTypeHostEntry is a scalar ColType's host entry, or null.
function colTypeHostEntry(ct: ColType): HostTypeEntry | null {
  return ct.kind === "scalar" && ct.host !== undefined ? ct.host : null;
}

// coerceArrayElementText coerces one array-element token to a Value against the element ColType (the
// array_in per-element step, spec/design/array.md §7): a scalar via the string-literal coercion, a
// composite via record_in (recursive — the array-of-composite quoting nests, §12 AC1). Self-contained
// over the resolved ColType (no catalog re-walk). A nested-array element would recurse, but
// array-of-array is not a jed type, so it is unreachable in v1.
export function coerceArrayElementText(tok: string, elem: ColType, iz: InputZone): Value {
  if (elem.kind === "composite") return coerceRecordTextToValue(tok, elem, iz);
  if (elem.kind === "enum") return { kind: "enum", e: elem.t.parse(tok) };
  if (elem.kind === "scalar" && elem.host !== undefined) {
    return parseTypeInputIn(elem.host, tok, iz);
  }
  if (elem.kind === "array") return coerceStringToArray(tok, elem.elem, iz);
  // A range element is unreachable: array-of-range is not a storable jed type (R2), so an array
  // element ColType is never a range.
  if (elem.kind === "range")
    throw new Error("array-of-range is not a storable type (ranges.md §2)");
  const { node } = coerceStringLiteral(tok, elem.scalar, null, null, null, iz);
  return rexprConstToValue(node);
}

// coerceRecordTextToValue is record_in over a self-contained composite ColType (the inverse of
// record_out): the token is the composite's own `(f1,f2,…)` text, tokenized by the shared
// parseRecordTokens and recursively coerced per field (a scalar field respects its decimal typmod).
// Mirrors coerceStringToComposite but produces a Value directly and walks ColType (no Engine). A
// bad shape / field count is 22P02.
export function coerceRecordTextToValue(
  text: string,
  ct: { kind: "composite"; name: string; fields: ColField[] },
  iz: InputZone,
): Value {
  const tokens = parseRecordTokens(text);
  if (tokens === null || tokens.length !== ct.fields.length) {
    throw engineError(
      "invalid_text_representation",
      `malformed record literal: "${text}" for type ${ct.name}`,
    );
  }
  const vals = tokens.map((tok, i) => {
    if (tok === null) return nullValue();
    const f = ct.fields[i]!;
    if (f.varcharLen !== null) return readRecordCharacter(tok, f.type, f.varcharLen, f.name, iz);
    if (f.type.kind === "composite") return coerceRecordTextToValue(tok, f.type, iz);
    if (f.type.kind === "enum") return { kind: "enum", e: f.type.t.parse(tok) } as Value;
    // A built-in's token is read under the field's typmod (an interval's qualifier, interval.md
    // §6.1), as its scalar's was.
    if (f.type.kind === "scalar" && f.type.host !== undefined) {
      return f.type.host.readUnderTypmod(
        tok,
        { decimal: f.typmod, varcharLen: f.varcharLen, temporal: f.temporal },
        iz,
        f.hostTypmod,
      );
    }
    // Character lengths were checked on input above. Apply the remaining element modifiers.
    if (f.type.kind === "array") {
      return castArrayTypmod(coerceStringToArray(tok, f.type.elem, iz), {
        decimal: f.typmod,
        varcharLen: f.varcharLen,
        temporal: f.temporal,
      });
    }
    // A range-typed field: the token is a range text literal (range_in).
    if (f.type.kind === "range") {
      const elem = rangeElemOfCol(f.type.elem);
      if (elem === undefined) throw new Error("a range field's element always has a range type");
      return coerceStringToRange(tok, rangeElemDesc(elem), iz);
    }
    const { node } = coerceStringLiteral(
      tok,
      f.type.scalar,
      f.typmod,
      f.varcharLen,
      f.temporal,
      iz,
    );
    return rexprConstToValue(node);
  });
  return compositeValue(vals);
}

// rexprConstToValue extracts the Value from a constant RExpr (the const nodes coerceStringLiteral
// produces).
export function rexprConstToValue(e: RExpr): Value {
  switch (e.kind) {
    case "constNull":
      return nullValue();
    case "constInt":
      return intValue(e.value);
    case "constBool":
      return boolValue(e.value);
    case "constText":
      return textValue(e.value);
    case "constBpchar":
      return bpcharValue(e.value);
    case "constDecimal":
      return decimalValue(e.value);
    case "constTimestamp":
      return timestampValue(e.value);
    case "constTimestamptz":
      return timestamptzValue(e.value);
    case "constDate":
      return dateValue(e.value);
    case "constTime":
      return timeValue(e.value);
    case "constInterval":
      return intervalValue(e.value);
    case "constJson":
      return jsonValue(e.value);
    case "constJsonb":
      return jsonbValue(e.value);
    case "constJsonPath":
      return jsonPathValue(e.value);
    case "constEnum":
      return { kind: "enum", e: e.value };
    case "constHost":
      return e.value;
    case "constFloat":
      return e.ty === "f32" ? float32Value(e.value) : float64Value(e.value);
    default:
      throw typeError("non-constant array element literal");
  }
}

export function overflow(ty: ScalarType): Error {
  return engineError(
    "numeric_value_out_of_range",
    "value out of range for type " + canonicalName(ty),
  ).withDataType(canonicalName(ty));
}

// floatUnderflow is the 22003 a float operation traps when a non-zero exact result rounds to zero
// (PG's float_underflow_error — float.md §3).
export function floatUnderflow(): Error {
  return engineError("numeric_value_out_of_range", "value out of range: underflow");
}

// floatInputOutOfRange is the 22003 PG raises for a function input outside its domain
// (asin/acos/acosh/atanh out of range, sin/cos/tan/cot of ±Infinity).
export function floatInputOutOfRange(): Error {
  return engineError("numeric_value_out_of_range", "input is out of range");
}

export function typeError(msg: string): EngineError {
  return engineError("datatype_mismatch", msg);
}

// assignmentError is a 42804 for a value of the wrong type for its column or default, with
// PostgreSQL's assignment hint (spec/design/error-fields.md §11.7).
export function assignmentError(msg: string): EngineError {
  return typeError(msg).hinted(ASSIGNMENT_MISMATCH);
}

// assignmentHint gives a store-time 42804 (a value of the wrong type for its column or default)
// PostgreSQL's assignment hint, unless its raise site decided otherwise (spec/design/error-fields.md
// §11.7). Any other error passes through; rethrow the result.
export function assignmentHint(err: unknown): unknown {
  if (err instanceof EngineError && err.state === "datatype_mismatch") {
    err.defaultHint(ASSIGNMENT_MISMATCH);
  }
  return err;
}

// withAssignmentHint runs a store-time coercion f, giving a 42804 it throws the assignment hint
// (assignmentHint).
export function withAssignmentHint<T>(f: () => T): T {
  try {
    return f();
  } catch (err) {
    throw assignmentHint(err);
  }
}

export const I64_MIN = -9223372036854775808n;

// evalExpr evaluates against a row, accruing cost into m, and returns a Value (a boolean
// for comparisons / connectives). Arithmetic throws 22003 on overflow and 22012 on a zero
// divisor; NULL propagates through arithmetic; the connectives are Kleene; IS NULL is
// always definite.
//
// Cost: each INTERIOR node charges operator_eval once, pre-order (the node, then its
// operands LHS-before-RHS — JS evaluates arguments left-to-right); leaf nodes
// (column/constants) charge nothing. Operands are evaluated eagerly except where cost.md §3
// sanctions a short-circuit (AND / OR, CASE, COALESCE), whose fixed left-to-right rule makes the
// skipped work deterministic.
// inMembership is three-valued `lhs IN (list)` membership (spec/design/grammar.md §26), charging
// one operator_eval per element compared. An EMPTY list is `negated` (x IN () = FALSE, x NOT IN ()
// = TRUE) independent of lv. Otherwise: a positive match -> TRUE; else a NULL element (or NULL lv)
// -> NULL; else FALSE. NOT IN is the Kleene negation. Shared by the folded "inValues" node and the
// correlated "subquery"/in eval.
export function inMembership(lv: Value, list: Value[], negated: boolean, m: Meter): Value {
  if (list.length === 0) return { kind: "bool", value: negated };
  // Safe fixed-cost prefixes only. Keep a mixed tail and the first
  // potentially failing comparison on the ordinary guarded path.
  let anyNull = false;
  let i = 0;
  if (lv.kind === "int") {
    while (i < list.length) {
      const start = i,
        end = Math.min(i + 256, list.length);
      if (m.pendingTrips(BigInt(end - start) * COSTS.operatorEval)) break;
      m.guard();
      for (; i < end; i++) {
        const v = list[i]!;
        if (v.kind === "null") anyNull = true;
        else if (v.kind !== "int") break;
        else if (v.int === lv.int) {
          m.charge(BigInt(i + 1 - start) * COSTS.operatorEval);
          return { kind: "bool", value: !negated };
        }
      }
      m.charge(BigInt(i - start) * COSTS.operatorEval);
      if (i < end) break;
    }
  }
  for (; i < list.length; i++) {
    const v = list[i]!;
    m.charge(COSTS.operatorEval);
    // Each element comparison over a decimal pair charges its size-scaled decimal_work
    // (spec/design/cost.md §3 "decimal_work"), like a compare node.
    m.charge(COSTS.decimalWork * BigInt(decimalCmpWork(lv, v) - 1));
    m.guard();
    const t = eq3(lv, v);
    if (t === "true") return { kind: "bool", value: !negated };
    if (t === "unknown") anyNull = true;
  }
  return anyNull ? nullValue() : { kind: "bool", value: negated };
}

// dateMidnightMicros returns midnight (00:00:00) of a date as timestamp microseconds, preserving
// the ±infinity sentinels. A finite date whose midnight instant overflows the i64-µs timestamp
// range traps 22008 (jed's date range is wider than the timestamp range — date.md §1). bigint
// never overflows, so the i64 range is checked explicitly (mirroring Rust's checked_mul / Go's
// mul64); a finite day count cannot equal a sentinel (i64 min/max are not multiples of a day).
export function dateMidnightMicros(d: bigint): bigint {
  const MICROS_PER_DAY = 86_400n * 1_000_000n;
  if (d === DATE_POS_INFINITY) return POS_INFINITY;
  if (d === DATE_NEG_INFINITY) return NEG_INFINITY;
  const mc = d * MICROS_PER_DAY;
  if (mc < NEG_INFINITY || mc > POS_INFINITY)
    throw engineError("datetime_field_overflow", "date out of range");
  return mc;
}

// evalDateArith evaluates a date arithmetic node (spec/design/date.md §6): date ± int → date
// (shift the i32 day count; ±infinity unchanged; a finite result beyond the i32 day range or onto a
// reserved sentinel traps 22008), date − date → i32 (days between; an ±infinity operand traps
// 22008; a difference beyond i32 traps 22008), and date ± interval → timestamp (the date widens to
// midnight, then the timestamp ± interval calendar shift). The resolver guarantees a Date operand
// is present and settled `result`. Day counts are bigint (the uniform-integer discipline).
export function evalDateArith(op: BinaryOp, a: Value, b: Value, result: ScalarType): Value {
  // date ± interval → timestamp: widen the date to midnight micros, then the calendar shift.
  if (a.kind === "interval" || b.kind === "interval") {
    const d = a.kind === "date" ? a.days : (b as { days: bigint }).days;
    const iv = a.kind === "interval" ? a.iv : (b as { iv: Interval }).iv;
    return timestampValue(tsShift(dateMidnightMicros(d), iv, op === "sub"));
  }
  // date − date → i32 (days between); an ±infinity operand traps 22008.
  if (a.kind === "date" && b.kind === "date") {
    if (
      a.days === DATE_NEG_INFINITY ||
      a.days === DATE_POS_INFINITY ||
      b.days === DATE_NEG_INFINITY ||
      b.days === DATE_POS_INFINITY
    )
      throw engineError("datetime_field_overflow", "cannot subtract infinite dates");
    const diff = a.days - b.days;
    if (diff < DATE_NEG_INFINITY || diff > DATE_POS_INFINITY)
      throw engineError("datetime_field_overflow", "date out of range");
    return intValue(diff);
  }
  // date ± int → date: shift the day count; a ±infinity date stays the same sentinel.
  const d = a.kind === "date" ? a.days : (b as { days: bigint }).days;
  const n = a.kind === "int" ? a.int : (b as { int: bigint }).int;
  if (d === DATE_NEG_INFINITY || d === DATE_POS_INFINITY) return dateValue(d);
  const shifted = op === "sub" ? d - n : d + n;
  // A finite result must land strictly inside the i32 day range (the two extremes are the reserved
  // ±infinity sentinels — date.md §1); anything else traps 22008.
  if (shifted <= DATE_NEG_INFINITY || shifted >= DATE_POS_INFINITY)
    throw engineError("datetime_field_overflow", "date out of range");
  return dateValue(shifted);
}

// evalTimeArith evaluates a time arithmetic node (spec/design/time.md §6): time − time → interval
// (the µs difference, months and days zero), time ± interval / interval + time → time (the
// interval's µs part only, wrapped into one day by a floor modulo — its months and days are ignored,
// as PostgreSQL's time_pl_interval), and date + time / time + date → timestamp (the date's midnight
// plus the time of day; a ±infinity date stays ±infinity; a result past the timestamp range traps
// 22008). The resolver guarantees a Time operand is present and settled `result`.
export function evalTimeArith(op: BinaryOp, a: Value, b: Value): Value {
  if (a.kind === "time" && b.kind === "time") {
    return intervalValue({ months: 0, days: 0, micros: a.micros - b.micros });
  }
  if (
    (a.kind === "time" && b.kind === "interval") ||
    (a.kind === "interval" && b.kind === "time")
  ) {
    const t = a.kind === "time" ? a.micros : (b as { micros: bigint }).micros;
    const iv = a.kind === "interval" ? a.iv : (b as { iv: Interval }).iv;
    return timeValue(op === "sub" ? timeSubMicros(t, iv.micros) : timeAddMicros(t, iv.micros));
  }
  if ((a.kind === "date" && b.kind === "time") || (a.kind === "time" && b.kind === "date")) {
    const d = a.kind === "date" ? a.days : (b as { days: bigint }).days;
    const t = a.kind === "time" ? a.micros : (b as { micros: bigint }).micros;
    return timestampValue(tsShift(dateMidnightMicros(d), { months: 0, days: 0, micros: t }, false));
  }
  throw new Error("unreachable: resolver guarantees a time arithmetic pair");
}

// evalDateConvert evaluates a cross-family datetime cast (timezones.md §9.3) — or a runtime
// text → datetime cast (date.md §6, types.md §5) — of the non-NULL value v to `to`
// (timestamp/timestamptz/date). The casts crossing the timestamptz boundary consult the session
// zone (charging timezone); the others are zone-free. ±infinity maps to the target's own sentinel.
// The (source, to) pair is guaranteed by the resolver: cross-family datetime, or text → datetime.
export function evalDateConvert(v: Value, to: DateConvertTo, env: EvalEnv, m: Meter): Value {
  // A bpchar source reads its padded string, as a text one (bpchar.md §6).
  if (v.kind === "bpchar") v = textValue(v.text);
  const MICROS_PER_DAY = 86_400n * 1_000_000n;
  const microsToDate = (mc: bigint): Value => {
    if (mc === POS_INFINITY) return dateValue(DATE_POS_INFINITY);
    if (mc === NEG_INFINITY) return dateValue(DATE_NEG_INFINITY);
    const days = mc >= 0n ? mc / MICROS_PER_DAY : -((-mc + (MICROS_PER_DAY - 1n)) / MICROS_PER_DAY);
    return dateValue(days);
  };
  const isInf = (mc: bigint): boolean => mc === POS_INFINITY || mc === NEG_INFINITY;
  const zoneCharge = (): ZoneRef => {
    const zr = env.exec.session.timeZone;
    m.charge(COSTS.timezone);
    m.guard();
    return zr;
  };
  if (v.kind === "text" && to === "date") {
    // The runtime text → date cast (date.md §6): the per-row string runs the SAME parseDate the
    // literal form folds at resolve — 22007 malformed / 22008 out of range, per row. Zone-free
    // (no timezone charge; the node's operator_eval meters it) — EXCEPT a clock-relative special
    // ('today'/'now'/…), which names the statement-clock day in the session zone (a zone
    // consult, charging timezone) — the reason this cast is STABLE.
    const sp = dateClockSpecial(v.text);
    if (sp !== null) {
      if (sp.epoch) return dateValue(0n);
      return dateClockValue(env.exec, env.rng, env.environment, m, sp.offsetDays);
    }
    return dateValue(parseDate(v.text));
  }
  // text → timestamp (types.md §5): the literal's parseTimestamp per row — an offset is validated
  // and ignored; 22007 malformed / 22008 out of range. Zone-free.
  if (v.kind === "text" && to === "timestamp") return timestampValue(parseTimestamp(v.text));
  // text → timestamptz (types.md §5): an explicit offset (or ±infinity) fixes the instant; an
  // offset-less wall clock is read in the SESSION zone, as PostgreSQL's timestamptz_in does
  // (charging timezone; DST gap/overlap as the timestamp → timestamptz cast).
  if (v.kind === "text" && to === "timestamptz") {
    const parsed = parseTimestamptzInput(v.text);
    if (!parsed.local) return timestamptzValue(parsed.micros);
    return timestamptzValue(localToInstantMicros(zoneCharge(), parsed.micros));
  }
  if (v.kind === "timestamp" && to === "date") return microsToDate(v.micros);
  // date → timestamp (zone-free): midnight; a date past the timestamp range traps 22008.
  if (v.kind === "date" && to === "timestamp") return timestampValue(dateMidnightMicros(v.days));
  if (v.kind === "timestamptz" && to === "timestamp") {
    if (isInf(v.micros)) return timestampValue(v.micros);
    return timestampValue(instantToLocalMicros(zoneCharge(), v.micros));
  }
  if (v.kind === "timestamp" && to === "timestamptz") {
    if (isInf(v.micros)) return timestamptzValue(v.micros);
    return timestamptzValue(localToInstantMicros(zoneCharge(), v.micros));
  }
  if (v.kind === "timestamptz" && to === "date") {
    if (isInf(v.micros)) return microsToDate(v.micros);
    return microsToDate(instantToLocalMicros(zoneCharge(), v.micros));
  }
  if (v.kind === "date" && to === "timestamptz") {
    const mid = dateMidnightMicros(v.days);
    if (isInf(mid)) return timestamptzValue(mid);
    return timestamptzValue(localToInstantMicros(zoneCharge(), mid));
  }
  // text -> time (time.md §7): the literal's parseTime per row (22007/22008). Zone-free.
  if (v.kind === "text" && to === "time") return timeValue(parseTime(v.text));
  // timestamp -> time: the wall clock's time of day; ±infinity is NULL (PG timestamp_time).
  if (v.kind === "timestamp" && to === "time") {
    return isInf(v.micros) ? nullValue() : timeValue(timeOfDay(v.micros));
  }
  // timestamptz -> time: the session-zone wall clock's time of day; ±infinity is NULL.
  if (v.kind === "timestamptz" && to === "time") {
    if (isInf(v.micros)) return nullValue();
    return timeValue(timeOfDay(instantToLocalMicros(zoneCharge(), v.micros)));
  }
  // interval -> time: the micros field modulo a day (floor); months and days ignored.
  if (v.kind === "interval" && to === "time") return timeValue(timeOfDay(v.iv.micros));
  // time -> interval: the span since midnight.
  if (v.kind === "time" && to === "interval") {
    return intervalValue({ months: 0, days: 0, micros: v.micros });
  }
  throw new Error(
    "unreachable: resolver restricts dateConvert to cross-family datetime casts and text → datetime",
  );
}

// dateClockValue computes a clock-relative date (date.md §6): the TRANSACTION clock's day in the
// SESSION zone, shifted by offsetDays ('today'/'now' 0, 'tomorrow' +1, 'yesterday' −1). STABLE —
// the transaction clock is read once per transaction and reused (entropy.md §1), so every row,
// statement and clock-relative literal in a transaction see the same day. The zone consultation
// charges one timezone unit, like every session-zone consumer (timezones.md §10); the caller's
// node charges its own operator_eval. Shared by the dateClock eval, the runtime text→date cast's
// special path, and the INSERT VALUES literal-adaptation site (env-less, hence the split args).
export function dateClockValue(
  exec: Engine,
  rng: StmtRng,
  environment: Environment,
  m: Meter,
  offsetDays: bigint,
): Value {
  const MICROS_PER_DAY = 86_400_000_000n;
  const zr = exec.session.timeZone;
  m.charge(COSTS.timezone);
  m.guard();
  const clock = rng.transactionClockMicros(environment);
  // An injected extreme clock can shift past the timestamp range: 22008, like the day bound.
  const local = instantToLocalMicros(zr, clock);
  const floored =
    local >= 0n ? local / MICROS_PER_DAY : -((-local + (MICROS_PER_DAY - 1n)) / MICROS_PER_DAY);
  const days = floored + offsetDays;
  if (days <= -2147483648n || days >= 2147483647n) {
    // Unreachable from a real clock; an injected extreme clock still traps deterministically.
    throw engineError("datetime_field_overflow", "date out of range");
  }
  return dateValue(days);
}

// jsonpathIn is jsonpath_in (jsonpath.md §1, §2): text compiled to a path and kept as the path's
// canonical text; a malformed path is 42601. It is the input of every jsonpath value that does not
// come from a compiled literal or cast — a string assigned to a jsonpath column or parameter, and a
// host's value. iz supplies the session's casing table (null: the ASCII table, as the type-level
// input).
export function jsonpathIn(text: string, iz: InputZone | null): Value {
  return jsonPathValue(renderJsonPath(compileJsonPath(text, iz?.prop)));
}

// readHostJsonValue reads a json or jsonpath value from the host — a bind parameter or a host
// function's result — through its type's input (api.md §5, extensibility.md §4.2): json_in checks a
// json value's text (22P02 with its texts) and keeps it verbatim; jsonpath_in compiles a jsonpath
// value and replaces it by its canonical text (42601 for a malformed path, jsonpath.md §1). Any other
// value is returned as is.
export function readHostJsonValue(v: Value, iz: InputZone | null): Value {
  if (v.kind === "json") {
    validateJson(v.text);
    return v;
  }
  if (v.kind === "jsonpath") {
    const r = jsonpathIn(v.text, iz);
    return r.kind === "jsonpath" && r.text === v.text ? v : r;
  }
  return v;
}

// readHostJsonParam reads every json, jsonb and jsonpath value in a supplied parameter (at any depth
// of an array or composite) through its type's input, as a string literal assigned to the type is
// (api.md §5): a json value's text is checked by json_in (22P02), a jsonb value is rebuilt by jsonb_in
// from its text, and a jsonpath value is compiled by jsonpath_in and replaced by its canonical text
// (42601). So no malformed json, non-canonical jsonb or non-canonical jsonpath from the host is ever
// evaluated or stored. Any other value is returned as is, with no copy.
export function readHostJsonParam(v: Value, iz: InputZone | null): Value {
  return readHostJsonIn(v, iz).value;
}

// readHostJsonIn is readHostJsonParam, reporting whether the value changed (a container is rebuilt
// only then).
function readHostJsonIn(v: Value, iz: InputZone | null): { value: Value; changed: boolean } {
  switch (v.kind) {
    case "json":
    case "jsonpath": {
      const r = readHostJsonValue(v, iz);
      return { value: r, changed: r !== v };
    }
    case "jsonb":
      return { value: jsonbValue(jsonbIn(jsonbOut(v.node))), changed: true };
    case "array": {
      const out = readHostJsonList(v.elements, iz);
      if (out === null) return { value: v, changed: false };
      return { value: { ...v, elements: out }, changed: true };
    }
    case "composite": {
      const out = readHostJsonList(v.fields, iz);
      if (out === null) return { value: v, changed: false };
      return { value: { ...v, fields: out }, changed: true };
    }
  }
  // A range's bounds are never json values: no range type over one exists.
  return { value: v, changed: false };
}

// readHostJsonList is readHostJsonIn over a container's values: a new array when any changed, else
// null.
function readHostJsonList(vals: readonly Value[], iz: InputZone | null): Value[] | null {
  let out: Value[] | null = null;
  for (let i = 0; i < vals.length; i++) {
    const r = readHostJsonIn(vals[i]!, iz);
    if (r.changed && out === null) out = vals.slice(0, i);
    if (out !== null) out.push(r.value);
  }
  return out;
}
