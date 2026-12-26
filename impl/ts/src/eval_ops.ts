// evalArrayFunc evaluates an array function over its already-evaluated argument values
// (spec/design/array-functions.md §3). The introspectors propagate NULL and return NULL for an
// out-of-shape request; the builders are non-strict (a NULL array argument is the identity/empty, NOT
// a propagated NULL). The resolver guarantees the array operand is an array or NULL.
import type { EnumType } from "./enum_type.ts";
import type {
  ArrayFuncName,
  EnumFunc,
  EvalEnv,
  QueryPlan,
  RExpr,
  RSubscript,
  RangeFuncName,
  RangeOpName,
  RangeSetOpName,
  ResolvedType,
} from "./executor.ts";
import type { ArrayShape, Value } from "./value.ts";
import {
  ARRAY_MAX_SIZE,
  arraySizeError,
  checkArrayRank,
  checkArrayShape,
  sameArrayShape,
} from "./array_shape.ts";
import {
  arrayNdim,
  arrayUbound,
  arrayValue,
  boolValue,
  decimalValue,
  emptyArray,
  float64Value,
  intValue,
  nullValue,
  renderIn,
  textValue,
  bpcharTrim,
  zoneRenderCount,
} from "./value.ts";
import { type QueryAccount, StateCharge } from "./cost.ts";
import { KeyMap, KeySet, type RowKey } from "./keyset.ts";
import { entryBytes, payloadBytes, utf8Length, valueBytes } from "./memsize.ts";
import { COSTS } from "./costs.ts";
import {
  arraySubscriptErr,
  MAX_RESULT_CHARS,
  rowKey,
  promote,
  resolvedToScalar,
  resolvedTypeEqual,
  rtName,
} from "./executor.ts";
import { scalarLayout } from "./layout.ts";
import { CAST_ROWS } from "./operators.ts";
import { resolvedTypeOf } from "./scope.ts";
import { classifyComparable } from "./kernels.ts";
import { preloadedNamed, preloadedOfScalar } from "./host_type.ts";
import type { DecimalTypmod, ScalarType, TemporalTypmod, Type } from "./types.ts";
import { hostT, scalarT, typeCanonicalName } from "./types.ts";
import { MAX_TIMESTAMP_PRECISION } from "./timestamp.ts";
import { setDeclPrecisionHook } from "./engine_codec.ts";
import {
  finalizeRange,
  parseBoundFlags,
  rangeAdjacent,
  rangeAfter,
  rangeBefore,
  rangeContains,
  rangeContainsElem,
  type RangeElem,
  rangeElemCol,
  rangeElemDesc,
  rangeIntersect,
  rangeMinus,
  rangeOverlaps,
  rangeOverleft,
  rangeOverright,
  rangeUnion,
} from "./range.ts";
import { engineError } from "./errors.ts";
import { assignmentError, coerceForStore, storeValue, typeError } from "./store.ts";
import type { InputZone, ZoneRef } from "./timezone.ts";
import { valueCmp } from "./window.ts";
import type { Row } from "./storage.ts";
import type { Meter } from "./cost.ts";
import { evalCast, evalExprSteps, synchronousEvalEnv } from "./eval.ts";
import { runSync, type Steps } from "./execution.ts";
import {
  canonicalName,
  isBool,
  isDecimal,
  isFloat,
  isInteger,
  isText,
  isTextLike,
  isBpchar,
  scalarTypeFromName,
} from "./types.ts";
import { Decimal, MAX_PRECISION } from "./decimal.ts";
import type { Expr, OrderKey, QueryExpr, SelectItem, SetOpKind, TypeMod } from "./ast.ts";
import { forEachGroupExpr, integerModifiers } from "./ast.ts";
export function evalArrayFunc(func: ArrayFuncName, vals: Value[], m: Meter): Value {
  if (
    (func === "contains" || func === "contained_by" || func === "overlaps") &&
    vals[0]?.kind === "array" &&
    vals[1]?.kind === "array"
  ) {
    const a = BigInt(vals[0].elements.length),
      b = BigInt(vals[1].elements.length);
    m.charge(arrayTraversal(a, b));
    m.guard();
  }
  switch (func) {
    case "array_ndims": {
      const a = vals[0]!;
      if (a.kind !== "array") return nullValue();
      return arrayNdim(a) === 0 ? nullValue() : intValue(BigInt(arrayNdim(a))); // empty → NULL (PG)
    }
    case "cardinality": {
      const a = vals[0]!;
      if (a.kind !== "array") return nullValue();
      return intValue(BigInt(a.elements.length)); // 0 for empty (NOT NULL)
    }
    case "array_dims": {
      const a = vals[0]!;
      if (a.kind !== "array" || arrayNdim(a) === 0) return nullValue();
      return textValue(arrayDimsText(a));
    }
    case "array_length":
    case "array_lower":
    case "array_upper": {
      const a = vals[0]!;
      const dimV = vals[1]!;
      if (a.kind !== "array" || dimV.kind === "null") return nullValue();
      const dim = (dimV as { int: bigint }).int;
      const nd = arrayNdim(a);
      if (nd === 0 || dim < 1n || dim > BigInt(nd)) return nullValue();
      const d = Number(dim) - 1;
      if (func === "array_length") return intValue(BigInt(a.dims[d]!));
      if (func === "array_lower") return intValue(BigInt(a.lbounds[d]!));
      return intValue(BigInt(arrayUbound(a, d)));
    }
    case "array_append":
      return arrayExtend(vals[0]!, vals[1]!, true);
    case "array_prepend":
      return arrayExtend(vals[1]!, vals[0]!, false);
    case "array_cat":
      return arrayCatValues(vals[0]!, vals[1]!);
    case "array_remove":
      return arrayRemoveValue(vals[0]!, vals[1]!);
    case "array_replace":
      return arrayReplaceValue(vals[0]!, vals[1]!, vals[2]!, m);
    case "array_to_string":
      throw new Error("unreachable: array_to_string renders in the session zone (eval)");
    case "string_to_array":
      return stringToArrayValue(vals);
    case "array_position":
      return arrayPositionValue(vals[0]!, vals[1]!, vals.length > 2 ? vals[2]! : null);
    case "array_positions":
      return arrayPositionsValue(vals[0]!, vals[1]!);
    case "contains":
      return arrayContainsValue(vals[0]!, vals[1]!);
    case "contained_by":
      return arrayContainsValue(vals[1]!, vals[0]!);
    case "overlaps":
      return arrayOverlapsValue(vals[0]!, vals[1]!);
  }
}

// evalEnumFunc is an enum support function over the label table `ty` (spec/design/enum.md §6).
// `vals` are the evaluated arguments: one (whose value only names the type) or, for the two-argument
// enum_range, the bounds — a NULL bound leaves that end open.
export function evalEnumFunc(func: EnumFunc, ty: EnumType, vals: Value[]): Value {
  const labels = ty.labels;
  const empty = (): Error =>
    engineError("object_not_in_prerequisite_state", `enum ${ty.name} contains no values`);
  const array = (from: number, to: number): Value => {
    if (from >= to) return emptyArray();
    const out: Value[] = [];
    for (let i = from; i < to; i++) out.push({ kind: "enum", e: labels[i]! });
    return arrayValue(out);
  };
  // The index of a bound value's label (by sort key, the type's own order).
  const indexOf = (v: Value): number => {
    const i = v.kind === "enum" ? ty.indexOfKey(v.e.sortKey) : -1;
    if (i < 0) throw engineError("data_corrupted", "an enum value names no label of its type");
    return i;
  };
  switch (func) {
    case "first":
      if (labels.length === 0) throw empty();
      return { kind: "enum", e: labels[0]! };
    case "last":
      if (labels.length === 0) throw empty();
      return { kind: "enum", e: labels[labels.length - 1]! };
    case "range":
      return array(0, labels.length);
    case "rangeBetween": {
      const from = vals[0]!.kind === "null" ? 0 : indexOf(vals[0]!);
      const to = vals[1]!.kind === "null" ? labels.length : indexOf(vals[1]!) + 1;
      return array(from, to);
    }
  }
}

// evalRangeFunc evaluates a range accessor (spec/design/range-functions.md §1, RF1). STRICT: a NULL
// range → NULL. lower/upper yield the bound value (NULL when empty or unbounded on that side); the
// _inc/_inf readers + isempty yield boolean. For the empty range every reader but isempty is
// false/NULL; for an infinite bound the _inf reader is true and the _inc reader false. The resolver
// guarantees the operand is a range or NULL.
export function evalRangeFunc(func: RangeFuncName, vals: Value[]): Value {
  const rv = vals[0]!;
  if (rv.kind === "null") return nullValue();
  if (rv.kind !== "range") throw new Error("range accessor: range operand");
  switch (func) {
    case "lower":
      return !rv.empty && rv.lower !== null ? rv.lower : nullValue();
    case "upper":
      return !rv.empty && rv.upper !== null ? rv.upper : nullValue();
    case "isempty":
      return boolValue(rv.empty);
    // For the empty range both inclusivity flags are false by the canonical invariant, so reading
    // them directly already yields PG's false; an infinite bound likewise stores _inc = false.
    case "lower_inc":
      return boolValue(rv.lowerInc);
    case "upper_inc":
      return boolValue(rv.upperInc);
    // The empty range is NOT infinite on either side (PG): guard before reading the bound.
    case "lower_inf":
      return boolValue(!rv.empty && rv.lower === null);
    case "upper_inf":
      return boolValue(!rv.empty && rv.upper === null);
  }
}

// evalRangeCtor evaluates a range constructor (spec/design/range-functions.md §2, RF2). `vals` is
// [lo, hi] or [lo, hi, bounds]. Each bound is coerced to the element `elem` assignment-style (a NULL
// bound → an infinite bound; an integer range-checks 22003; an int→decimal / text→temporal adapts),
// the bounds flags are read (default `[)`; a NULL 3-arg flags → 22000; an invalid flags string →
// 42601), and finalizeRange produces the canonical value (order-check 22000, canonicalize,
// empty-normalize).
export function evalRangeCtor(elem: RangeElem, vals: Value[], iz: InputZone): Value {
  const desc = rangeElemDesc(elem);
  const lower = coerceRangeBound(vals[0]!, elem, iz);
  const upper = coerceRangeBound(vals[1]!, elem, iz);
  let lowerInc: boolean;
  let upperInc: boolean;
  const flags = vals[2];
  if (flags === undefined) {
    // 2-arg form defaults to `[)`.
    lowerInc = true;
    upperInc = false;
  } else if (flags.kind === "null") {
    throw engineError("data_exception", "range constructor flags argument must not be null");
  } else if (flags.kind === "text") {
    [lowerInc, upperInc] = parseBoundFlags(flags.text);
  } else {
    throw new Error("resolver restricts the range bounds flags to text");
  }
  return finalizeRange(desc, lower, upper, lowerInc, upperInc);
}

// coerceRangeBound coerces one constructor bound value to the range element `elem`, returning null
// for a NULL bound (an infinite bound). Reuses storeValue (the INSERT/UPDATE assignment coercion):
// an integer range-checks into the element (22003), an int→decimal widens, a text→temporal parses,
// and a non-assignable value is 42804 (the resolver already screened the common 42883 cases).
export function coerceRangeBound(v: Value, elem: RangeElem, iz: InputZone): Value | null {
  const stored = rangeElemCoerce(elem, v, "range bound", iz);
  return stored.kind === "null" ? null : stored;
}

// rangeElemCoerce coerces v to the range element elem assignment-style (storeValue's coercions: an
// integer range-checks, an int→decimal widens, a text→temporal parses; label names the value in an
// error), through the element's column type.
export function rangeElemCoerce(elem: RangeElem, v: Value, label: string, iz: InputZone): Value {
  const c = rangeElemCol(elem);
  if (c.kind === "scalar" && c.host === undefined) {
    return storeValue(v, c.scalar, null, null, null, false, label, iz);
  }
  // A built-in element's own inline value (a date's, a timestamp's) is already the element:
  // coerceForStore with no typmod would return it unchanged.
  if (c.kind === "scalar" && v.kind === c.host!.valueKind) return v;
  return coerceForStore(v, c, null, null, null, null, false, label, iz);
}

// expectRange extracts the range value the resolver guaranteed is a (non-NULL) range operand.
export function expectRange(v: Value): Value & { kind: "range" } {
  if (v.kind !== "range")
    throw new Error("the range-operator resolver guarantees a range operand here");
  return v;
}

// evalRangeOp evaluates a range boolean operator (range-functions.md §3, RF3) over two
// already-evaluated operand values. STRICT: a NULL operand → NULL. For the range-against-range
// operators both operands are ranges; for the element overloads (containsElem/elemContainedBy) the
// non-range operand is coerced to the range's element type `elem` (assignment-style, matching the
// resolver's hint). The boolean kernels live in range.ts.
export function evalRangeOp(
  op: RangeOpName,
  l: Value,
  r: Value,
  elem: RangeElem,
  iz: InputZone,
): Value {
  if (l.kind === "null" || r.kind === "null") return nullValue();
  let result: boolean;
  switch (op) {
    // `range @> element`: l is the range, r the element (coerced to the range's element type).
    case "containsElem": {
      const e = rangeElemCoerce(elem, r, "range element", iz);
      result = rangeContainsElem(expectRange(l), e);
      break;
    }
    // `element <@ range`: l is the element, r the range.
    case "elemContainedBy": {
      const e = rangeElemCoerce(elem, l, "range element", iz);
      result = rangeContainsElem(expectRange(r), e);
      break;
    }
    case "contains":
      result = rangeContains(expectRange(l), expectRange(r));
      break;
    case "containedBy":
      result = rangeContains(expectRange(r), expectRange(l));
      break;
    case "overlaps":
      result = rangeOverlaps(expectRange(l), expectRange(r));
      break;
    case "before":
      result = rangeBefore(expectRange(l), expectRange(r));
      break;
    case "after":
      result = rangeAfter(expectRange(l), expectRange(r));
      break;
    case "overleft":
      result = rangeOverleft(expectRange(l), expectRange(r));
      break;
    case "overright":
      result = rangeOverright(expectRange(l), expectRange(r));
      break;
    case "adjacent":
      result = rangeAdjacent(expectRange(l), expectRange(r));
      break;
  }
  return boolValue(result);
}

// evalRangeSetOp evaluates a range SET operator (range-functions.md §4, RF4) over two already-evaluated
// operand values. STRICT: a NULL operand → NULL. "union"/"difference" raise 22000 on a non-contiguous
// result; "intersect"/"merge" never error. The kernels live in range.ts.
export function evalRangeSetOp(op: RangeSetOpName, l: Value, r: Value): Value {
  if (l.kind === "null" || r.kind === "null") return nullValue();
  const a = expectRange(l);
  const b = expectRange(r);
  switch (op) {
    case "union":
      return rangeUnion(a, b, true);
    case "merge":
      return rangeUnion(a, b, false);
    case "intersect":
      return rangeIntersect(a, b);
    case "difference":
      return rangeMinus(a, b);
  }
}

// notDistinct is IS NOT DISTINCT FROM at the value level (array-functions.md §5 #10): jed's total
// element comparator, so NULL equals NULL and a non-NULL never equals NULL.
export function notDistinct(a: Value, b: Value): boolean {
  return valueCmp(a, b) === 0;
}

// strictElemEq is STRICT element equality for the containment/overlap operators (array-functions.md
// §10): a NULL element equals NOTHING — including another NULL — the deliberate inverse of notDistinct
// (§5 #10). For two non-NULL values it is jed's total element comparator (valueCmp === 0).
export function strictElemEq(a: Value, b: Value): boolean {
  return a.kind !== "null" && b.kind !== "null" && valueCmp(a, b) === 0;
}

// arrayContainsValue is a @> b (array-functions.md §10): does a CONTAIN b — is every element of b
// present in a under STRICT equality, over the flattened element multiset (any dimensionality)? A NULL
// whole-array operand → NULL. The empty array is contained by anything (a @> {} is true).
export function arrayContainsValue(a: Value, b: Value): Value {
  if (a.kind !== "array" || b.kind !== "array") return nullValue();
  const contained = b.elements.every((eb) => a.elements.some((ea) => strictElemEq(ea, eb)));
  return boolValue(contained);
}

// arrayOverlapsValue is a && b (array-functions.md §10): do a and b OVERLAP — share at least one
// element under STRICT equality, over the flattened element multiset (any dimensionality)? A NULL
// whole-array operand → NULL. The empty array overlaps nothing.
export function arrayOverlapsValue(a: Value, b: Value): Value {
  if (a.kind !== "array" || b.kind !== "array") return nullValue();
  const overlaps = a.elements.some((ea) => b.elements.some((eb) => strictElemEq(ea, eb)));
  return boolValue(overlaps);
}

// arrayRemoveValue is array_remove(a, e) (array-functions.md §8): drop every element NOT DISTINCT
// FROM e. NULL array → NULL; 1-D/empty only (a multidimensional array is 0A000); the lower bound is
// preserved and an all-removed result is the empty array {}.
export function arrayRemoveValue(arr: Value, elem: Value): Value {
  if (arr.kind !== "array") return nullValue();
  if (arr.dims.length > 1) {
    throw engineError(
      "feature_not_supported",
      "removing elements from multidimensional arrays is not supported",
    );
  }
  const kept = arr.elements.filter((e) => !notDistinct(e, elem));
  if (kept.length === 0) return emptyArray();
  const lb = arr.lbounds.length > 0 ? arr.lbounds[0]! : 1;
  return { kind: "array", dims: [kept.length], lbounds: [lb], elements: kept };
}

// arrayReplaceValue is array_replace(a, from, to) (array-functions.md §8): substitute every element
// NOT DISTINCT FROM `from` with `to`. Works on any dimensionality (the shape is preserved). NULL
// array → NULL.
export function arrayReplaceValue(arr: Value, from: Value, to: Value, m: Meter): Value {
  if (arr.kind !== "array") return nullValue();
  // An amplifier (cost.md §8.1): every match can become a large `to`, so charge the input scan, then
  // size, charge, and reserve the result before building it.
  const input = BigInt(payloadBytes(arr));
  m.charge(COSTS.scalarByte * input);
  m.guard();
  const toBytes = valueBytes(to);
  let size = input;
  for (const e of arr.elements) if (notDistinct(e, from)) size += BigInt(toBytes - valueBytes(e));
  m.charge(COSTS.scalarByte * size);
  m.guard();
  m.reserveScalar(size);
  const elements = arr.elements.map((e) => (notDistinct(e, from) ? to : e));
  return {
    kind: "array",
    dims: [...arr.dims],
    lbounds: [...arr.lbounds],
    elements,
  };
}

// arrayToStringValue is array_to_string(a, sep [, null_string]) (array-functions.md §15): the
// elements of a in row-major order (any dimensionality), each rendered as its type's output text,
// joined by sep; a NULL element is skipped, or written as null_string when that is given and
// non-NULL. A NULL array or separator is NULL; an empty array is ''. An amplifier (cost.md §8.1):
// the input array is charged, each element rendered (a finite timestamptz in the session zone, one
// timezone unit each), the exact UTF-8 size computed and capped at MAX_RESULT_CHARS (54000), then
// charged and reserved before the result is joined.
export function arrayToStringValue(vals: Value[], zone: ZoneRef, m: Meter): Value {
  const arr = vals[0]!;
  const sepV = vals[1]!;
  if (arr.kind !== "array" || sepV.kind !== "text") return nullValue();
  const sep = sepV.text;
  const nullV = vals[2];
  const nullString = nullV !== undefined && nullV.kind === "text" ? nullV.text : null;
  m.charge(COSTS.scalarByte * BigInt(payloadBytes(arr)));
  m.guard();
  const zoned = arr.elements.reduce((n, el) => n + zoneRenderCount(el), 0);
  if (zoned > 0) {
    m.charge(COSTS.timezone * BigInt(zoned));
    m.guard();
  }
  // Render the printed items (each bounded by its input), then size the joined result: the items'
  // UTF-8 bytes plus one separator between each adjacent pair.
  const items: string[] = [];
  let size = 0n;
  for (const e of arr.elements) {
    let item: string;
    if (e.kind === "null") {
      if (nullString === null) continue;
      item = nullString;
    } else if (e.kind === "bool") {
      // PostgreSQL's boolout spelling, not the bool → text cast's true/false.
      item = e.value ? "t" : "f";
    } else {
      item = renderIn(e, zone);
    }
    size += BigInt(utf8Length(item));
    items.push(item);
  }
  if (items.length > 1) size += BigInt(items.length - 1) * BigInt(utf8Length(sep));
  if (size > MAX_RESULT_CHARS)
    throw engineError("program_limit_exceeded", "requested length too large");
  m.charge(COSTS.scalarByte * size);
  m.guard();
  m.reserveScalar(size);
  return textValue(items.join(sep));
}

// stringToArrayValue is string_to_array(s, sep [, null_string]) (array-functions.md §15): s split
// at each non-overlapping occurrence of sep, left to right, as a one-dimensional text[]. A NULL sep
// splits s into its characters (code points); an empty sep keeps s whole; an empty s is the empty
// array. A piece equal to a non-NULL null_string becomes a NULL element. A NULL s is NULL. Not
// charged beyond the call's operator_eval: the pieces partition s (cost.md §8.1).
export function stringToArrayValue(vals: Value[]): Value {
  const sv = vals[0]!;
  if (sv.kind !== "text") return nullValue();
  const s = sv.text;
  const nullV = vals[2];
  const nullString = nullV !== undefined && nullV.kind === "text" ? nullV.text : null;
  if (s === "") return emptyArray();
  const sepV = vals[1]!;
  let pieces: string[];
  if (sepV.kind !== "text") pieces = Array.from(s);
  else if (sepV.text === "") pieces = [s];
  else pieces = s.split(sepV.text);
  return arrayValue(pieces.map((p) => (p === nullString ? nullValue() : textValue(p))));
}

// arrayPositionValue is array_position(a, e[, start]) (array-functions.md §8): the SUBSCRIPT (in the
// array's lower-bound space) of the first element NOT DISTINCT FROM e, NULL if absent. 1-D/empty only
// (a multidimensional array is 0A000); the optional start is a subscript to begin at, and a NULL
// start is 22004.
export function arrayPositionValue(arr: Value, elem: Value, start: Value | null): Value {
  if (arr.kind !== "array") return nullValue();
  if (arr.dims.length > 1) {
    throw engineError(
      "feature_not_supported",
      "searching for elements in multidimensional arrays is not supported",
    );
  }
  const lb = arr.lbounds.length > 0 ? arr.lbounds[0]! : 1;
  let begin = 0;
  if (start !== null) {
    if (start.kind === "null")
      throw engineError("null_value_not_allowed", "initial position must not be null");
    const off = Number((start as { int: bigint }).int) - lb;
    if (off > 0) begin = off;
  }
  for (let i = begin; i < arr.elements.length; i++) {
    if (notDistinct(arr.elements[i]!, elem)) return intValue(BigInt(lb + i));
  }
  return nullValue();
}

// arrayPositionsValue is array_positions(a, e) (array-functions.md §8): the i32[] of every match's
// subscript (in the array's lower-bound space), the empty array {} if none. NULL array → NULL;
// 1-D/empty only (a multidimensional array is 0A000).
export function arrayPositionsValue(arr: Value, elem: Value): Value {
  if (arr.kind !== "array") return nullValue();
  if (arr.dims.length > 1) {
    throw engineError(
      "feature_not_supported",
      "searching for elements in multidimensional arrays is not supported",
    );
  }
  const lb = arr.lbounds.length > 0 ? arr.lbounds[0]! : 1;
  const positions: Value[] = [];
  for (let i = 0; i < arr.elements.length; i++) {
    if (notDistinct(arr.elements[i]!, elem)) positions.push(intValue(BigInt(lb + i)));
  }
  return arrayValue(positions);
}

// arrayDimsText is the array_dims text form `[l1:u1][l2:u2]…` (no trailing `=`, unlike array_out's
// prefix — array-functions.md §3.1).
export function arrayDimsText(a: { dims: number[]; lbounds: number[] }): string {
  let s = "";
  for (let d = 0; d < a.dims.length; d++) s += "[" + a.lbounds[d] + ":" + arrayUbound(a, d) + "]";
  return s;
}

// arrayExtend is array_append (atEnd=true) / array_prepend (array-functions.md §3.2). The array side
// is non-strict: a NULL or empty array yields the 1-D singleton {elem} (lower bound 1). A 1-D array
// grows by one element, preserving its lower bound; a multidimensional array is 22000.
export function arrayExtend(arr: Value, elem: Value, atEnd: boolean): Value {
  if (arr.kind !== "array" || arr.dims.length === 0) return arrayValue([elem]);
  if (arr.dims.length !== 1) {
    throw engineError("data_exception", "argument must be empty or one-dimensional array");
  }
  // The new element's subscript must fit in an i32 (PG array_append/array_prepend: 22003 — for a
  // prepend that is `lb - 1`, even though PG then readjusts the lower bound back to the input's). An
  // append must also keep the grown dimension's `lb + len` within an i32 (checkArrayBounds: 54000);
  // a prepend keeps its lower bound, and PG runs no bounds check after readjusting it, so
  // `array_prepend(0, '[2147483645:2147483646]={1,2}')` is `[2147483645:2147483647]={0,1,2}` there
  // and here (array-functions.md §3.2).
  const lb = arr.lbounds[0]!;
  const n = arr.dims[0]!;
  if ((atEnd && lb + n > 2147483647) || (!atEnd && lb - 1 < -2147483648)) {
    throw engineError("numeric_value_out_of_range", "value out of range for type i32").withDataType(
      "i32",
    );
  }
  const lbounds = [...arr.lbounds];
  const dims = [n + 1];
  if (!atEnd && lb + n > 2147483647) throw arraySizeError();
  checkArrayShape(dims, lbounds, arr.elements.length + 1, atEnd ? "new" : "existing");
  const elements = atEnd ? [...arr.elements, elem] : [elem, ...arr.elements];
  return { kind: "array", dims, lbounds, elements };
}

// arrayCatValues is array_cat (array-functions.md §3.2): identity-aware concatenation along the outer
// dimension. NULL/empty is the identity (both NULL → NULL). Same dimensionality concatenates if the
// inner dims AND inner lower bounds match (PG array_cat compares both); an off-by-one dimensionality
// appends/prepends the lower one as an outer slice when its dims and lower bounds equal the other's
// inner ones; any other pairing — or an inner mismatch — is 2202E. The flattened element list is
// always a ++ b (row-major, outer-first); the result lower bounds come from the higher-dim operand
// (the outer lower bound of the lower-dim operand is irrelevant). The grown outer dimension must keep
// `lb + len` within an i32 (checkArrayBounds: 54000).
export function arrayCatValues(a: Value, b: Value): Value {
  if (a.kind === "null" && b.kind === "null") return nullValue();
  if (a.kind === "null") return b;
  if (b.kind === "null") return a;
  if (a.kind !== "array" || b.kind !== "array") return nullValue(); // unreachable (resolver gate)
  if (a.dims.length === 0) return b;
  if (b.dims.length === 0) return a;
  const mismatch = () =>
    engineError("array_subscript_error", "cannot concatenate incompatible arrays");
  const eqInts = (x: number[], y: number[]): boolean =>
    x.length === y.length && x.every((v, i) => v === y[i]);
  const na = a.dims.length;
  const nb = b.dims.length;
  let dims: number[];
  let lbounds: number[];
  if (na === nb) {
    if (
      !eqInts(a.dims.slice(1), b.dims.slice(1)) ||
      !eqInts(a.lbounds.slice(1), b.lbounds.slice(1))
    )
      throw mismatch();
    dims = [...a.dims];
    lbounds = [...a.lbounds];
    dims[0] = a.dims[0]! + b.dims[0]!;
  } else if (na === nb + 1) {
    if (!eqInts(a.dims.slice(1), b.dims) || !eqInts(a.lbounds.slice(1), b.lbounds))
      throw mismatch();
    dims = [...a.dims];
    lbounds = [...a.lbounds];
    dims[0] = a.dims[0]! + 1;
  } else if (nb === na + 1) {
    if (!eqInts(b.dims.slice(1), a.dims) || !eqInts(b.lbounds.slice(1), a.lbounds))
      throw mismatch();
    dims = [...b.dims];
    lbounds = [...b.lbounds];
    dims[0] = b.dims[0]! + 1;
  } else {
    throw mismatch();
  }
  checkArrayShape(dims, lbounds, a.elements.length + b.elements.length, "new");
  return { kind: "array", dims, lbounds, elements: [...a.elements, ...b.elements] };
}

// ARRAY[...], ARRAY(query) and array_agg have matched nonempty inputs.
// Check the new shape before flattening, preserving the inner lower bounds.
export function stackArrays(arrays: ArrayShape[]): Value {
  const first = arrays[0]!;
  checkArrayRank(first.dims.length + 1);
  if (first.elements.length > ARRAY_MAX_SIZE / arrays.length) throw arraySizeError();
  const dims = [arrays.length, ...first.dims];
  const lbounds = [1, ...first.lbounds];
  const count = arrays.length * first.elements.length;
  checkArrayShape(dims, lbounds, count, "new");
  const elements = new Array<Value>(count);
  let i = 0;
  // A subarray may exceed the runtime's maximum argument count.
  for (const a of arrays) {
    for (const element of a.elements) elements[i++] = element;
  }
  return { kind: "array", dims, lbounds, elements };
}

// buildNestedArray stacks the evaluated elements of a nested ARRAY[...] constructor into a value of
// one higher dimension (spec/design/array.md §4). The resolver guarantees every item is an array; a
// NULL sub-array or a sub-array of differing shape is a 2202E. Stacking empty sub-arrays yields the
// empty array (PG: ARRAY['{}'::int[]] → {}).
export function buildNestedArray(subs: Value[]): Value {
  const mismatch = "multidimensional arrays must have array expressions with matching dimensions";
  let first: ArrayShape | undefined;
  for (const sub of subs) {
    if (sub.kind === "null") throw arraySubscriptErr(mismatch);
    if (sub.kind !== "array")
      throw typeError("internal: nested array constructor over a non-array");
    if (first === undefined) first = sub;
    else if (!sameArrayShape(first, sub)) throw arraySubscriptErr(mismatch);
  }
  return first === undefined || first.dims.length === 0
    ? emptyArray()
    : stackArrays(subs as ArrayShape[]);
}

// evalSubscript evaluates an array subscript `base[..][..]` (spec/design/array.md §6). A NULL array
// or any NULL subscript bound yields NULL; element access returns the element (or NULL), slice
// access a (renumbered) sub-array.
export function* evalSubscriptSteps(
  e: { base: RExpr; subscripts: RSubscript[]; isSlice: boolean },
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<Value> {
  const base = yield* evalExprSteps(e.base, row, env, m);
  if (base.kind === "null") return nullValue();
  if (base.kind !== "array") throw typeError("internal: subscript on a non-array value");
  if (e.isSlice) {
    // Per-dimension (lower, upper); a scalar index i becomes 1:i (PG), an omitted bound defers to
    // the array's own bound (null lo/hi). Every bound is evaluated, then a NULL one → NULL (as PG;
    // a NULL array alone skips them).
    const los: (bigint | null)[] = [];
    const his: (bigint | null)[] = [];
    let anyNull = false;
    for (const s of e.subscripts) {
      if (!s.isSlice) {
        const v = yield* evalExprSteps(s.index, row, env, m);
        if (v.kind === "null") {
          anyNull = true;
          continue;
        }
        if (v.kind !== "int") throw typeError("internal: non-integer array subscript");
        los.push(1n); // scalar i → 1:i
        his.push(v.int);
      } else {
        const lo = yield* evalOptBoundSteps(s.lower, row, env, m);
        const hi = yield* evalOptBoundSteps(s.upper, row, env, m);
        if (lo === "null" || hi === "null") {
          anyNull = true;
          continue;
        }
        los.push(lo);
        his.push(hi);
      }
    }
    if (anyNull) return nullValue();
    return arrayGetSlice(base, los, his);
  }
  // Element access: every spec is an index, each evaluated before a NULL one yields NULL.
  const idxs: bigint[] = [];
  let anyNull = false;
  for (const s of e.subscripts) {
    if (s.isSlice) throw typeError("internal: slice spec in element access");
    const v = yield* evalExprSteps(s.index, row, env, m);
    if (v.kind === "null") {
      anyNull = true;
      continue;
    }
    if (v.kind !== "int") throw typeError("internal: non-integer array subscript");
    idxs.push(v.int);
  }
  if (anyNull) return nullValue();
  return arrayGetElement(base, idxs);
}

// evalOptBound evaluates an optional slice-bound expression: null expr → null (defer to the array
// bound); a NULL value → "null" (the whole result is NULL); an integer → its bigint.
export function* evalOptBoundSteps(
  e: RExpr | null,
  row: Row,
  env: EvalEnv,
  m: Meter,
): Steps<bigint | null | "null"> {
  if (e === null) return null;
  const v = yield* evalExprSteps(e, row, env, m);
  if (v.kind === "null") return "null";
  if (v.kind !== "int") throw typeError("internal: non-integer array slice bound");
  return v.int;
}

// arrayGetElement reads a single array element by idxs (1-based per dimension, using the value's
// lower bounds) — spec/design/array.md §6. NULL when the subscript count ≠ ndim or any index is out
// of range.
export function arrayGetElement(
  a: { dims: number[]; lbounds: number[]; elements: Value[] },
  idxs: bigint[],
): Value {
  const ndim = arrayNdim(a);
  if (idxs.length !== ndim || a.elements.length === 0) return nullValue();
  let flat = 0;
  let stride = 1;
  for (let d = ndim - 1; d >= 0; d--) {
    const lb = BigInt(a.lbounds[d]!);
    const ub = BigInt(arrayUbound(a, d));
    if (idxs[d]! < lb || idxs[d]! > ub) return nullValue();
    flat += Number(idxs[d]! - lb) * stride;
    stride *= a.dims[d]!;
  }
  return a.elements[flat]!;
}

// arrayGetSlice reads an array slice (spec/design/array.md §6): per-dimension requested (lower,
// upper) bounds (null defers to the value's own bound), clamped to each dimension's [lb,ub]. Too many
// subscripts, an empty source, or any empty clamped dimension yields the empty array; fewer
// subscripts than ndim leave the trailing dimensions at full range. The result is renumbered to lower
// bound 1 on every dimension (PG array_get_slice).
export function arrayGetSlice(
  a: { dims: number[]; lbounds: number[]; elements: Value[] },
  los: (bigint | null)[],
  his: (bigint | null)[],
): Value {
  const ndim = arrayNdim(a);
  if (los.length > ndim || ndim === 0) return emptyArray();
  const newDims: number[] = new Array(ndim);
  const starts: number[] = new Array(ndim); // source 0-based start per dimension
  for (let d = 0; d < ndim; d++) {
    const lb = BigInt(a.lbounds[d]!);
    const ub = BigInt(arrayUbound(a, d));
    let reqLo = lb;
    let reqHi = ub;
    if (d < los.length) {
      if (los[d] !== null) reqLo = los[d]!;
      if (his[d] !== null) reqHi = his[d]!;
    }
    const lo = reqLo < lb ? lb : reqLo;
    const hi = reqHi > ub ? ub : reqHi;
    if (lo > hi) return emptyArray(); // any empty dimension → empty slice
    newDims[d] = Number(hi - lo + 1n);
    starts[d] = Number(lo - lb);
  }
  // Row-major strides over the SOURCE array.
  const strides: number[] = new Array(ndim);
  strides[ndim - 1] = 1;
  for (let d = ndim - 2; d >= 0; d--) strides[d] = strides[d + 1]! * a.dims[d + 1]!;
  let total = 1;
  for (const d of newDims) total *= d;
  const elements: Value[] = new Array(total);
  const counter: number[] = new Array(ndim).fill(0);
  for (let k = 0; k < total; k++) {
    let flat = 0;
    for (let d = 0; d < ndim; d++) flat += (starts[d]! + counter[d]!) * strides[d]!;
    elements[k] = a.elements[flat]!;
    for (let d = ndim - 1; d >= 0; d--) {
      counter[d]!++;
      if (counter[d]! < newDims[d]!) break;
      counter[d] = 0;
    }
  }
  return {
    kind: "array",
    dims: newDims,
    lbounds: new Array(ndim).fill(1),
    elements,
  };
}

// unifyCaseTypes unifies a CASE's result-arm types — or a COALESCE's (grammar.md §51) or
// GREATEST/LEAST's (§52) argument types — into one common type by folding commonType; NULL-typed
// arms are skipped, an all-NULL list is text (PostgreSQL's unknown rule), and a pair with no common
// type is 42804 with the caller's form-specific mismatch message.
// mismatchLocation is the location of the expression a failed type unification names
// (spec/design/error-fields.md §10.2): PostgreSQL's select_common_type scans the expressions in order
// and reports the first whose type does not unify with those before it. unify is the unifier that
// failed (it throws on a mismatch), run over each prefix; exprs is in PostgreSQL's scan order.
export function mismatchLocation(
  types: ResolvedType[],
  exprs: Expr[],
  unify: (types: ResolvedType[]) => unknown,
): number | undefined {
  for (let i = 1; i < types.length; i++) {
    try {
      unify(types.slice(0, i + 1));
    } catch {
      return exprLocation(exprs[i]!);
    }
  }
  return undefined;
}

export function unifyCaseTypes(arms: ResolvedType[], mismatch: string): ResolvedType {
  let acc: ResolvedType | null = null;
  for (const t of arms) {
    if (t.kind === "null") continue;
    if (acc === null) {
      acc = t;
      continue;
    }
    const u = commonType(acc, t);
    if (u === null) throw typeError(mismatch);
    acc = u;
  }
  return acc ?? { kind: "text" };
}

// commonType is the common type of two operand types at one unification position — a set-operation
// or VALUES output column, a CASE result arm, a COALESCE / GREATEST / LEAST argument
// (spec/design/grammar.md §25 "Column types"). The ONE pairwise rule every unifying construct folds,
// so they cannot drift:
//
//   - a NULL-typed side takes the other side's type;
//   - two different built-in scalars unify by PostgreSQL's select_common_type over the registered
//     categories, preferred flags and implicit casts (commonBuiltinScalar, builtin-registration.md
//     D9): integer widths promote to the widest, integer with decimal → decimal, f32 with f64 → f64,
//     bpchar with text → the first; float never meets int/decimal (no implicit cast);
//   - two arrays unify element-wise when the elements differ only in integer width (a value no-op —
//     every integer is one bigint); any other element difference fails;
//   - two anonymous records (ROW(…) results) of the same arity unify field-wise by the same
//     integer-width rule (spec/design/composite.md §13);
//   - otherwise the two types must be IDENTICAL (structural equality: same element for an array or
//     range, same named composite or same anonymous shape) — identical types ALWAYS unify, whatever
//     the family (json, jsonb, jsonpath, date, interval, ranges, composites, …).
//
// null is the caller's 42804. Only the int→decimal and f32→f64 widenings change a value; the callers
// apply them.
export function commonType(a: ResolvedType, b: ResolvedType): ResolvedType | null {
  if (a.kind === "null") return b;
  if (b.kind === "null") return a;
  if (a.kind === "array" && b.kind === "array") {
    const elem = commonArrayElement(a.elem, b.elem);
    return elem === null ? null : { kind: "array", elem };
  }
  if (isAnonymousRecord(a) && isAnonymousRecord(b)) return commonRecord(a, b);
  if (resolvedTypeEqual(a, b)) return a;
  const sa = resolvedToScalar(a);
  const sb = resolvedToScalar(b);
  if (sa === null || sb === null) return null;
  const st = commonBuiltinScalar(sa, sb);
  return st === null ? null : resolvedTypeOf(st);
}

// commonBuiltinScalar is PostgreSQL's select_common_type over two built-in scalar types
// (builtin-registration.md D9), read from the registered data — scalars.toml's categories and
// preferred flags and casts.toml's implicit casts — not from a per-pair rule: types of different
// categories do not unify; the second becomes the candidate when the first is not preferred and an
// implicit cast reaches it one way only; the other must then reach the candidate. So integer widths
// promote to the widest, an integer with a decimal is decimal, f32 with f64 is f64, bpchar with text
// is the first (implicit both ways, bpchar.md §5), and int with float (no cast) does not unify.
export function commonBuiltinScalar(a: ScalarType, b: ScalarType): ScalarType | null {
  if (a === b) return a;
  const la = scalarLayout(a);
  const lb = scalarLayout(b);
  if (la === undefined || lb === undefined || la.category !== lb.category) return null;
  let cand = a;
  let other = b;
  if (!la.preferred && builtinImplicitCast(a, b) && !builtinImplicitCast(b, a)) {
    cand = b;
    other = a;
  }
  return builtinImplicitCast(other, cand) ? cand : null;
}

// BUILTIN_IMPLICIT holds casts.toml's implicit casts: each source scalar's implicit targets.
let BUILTIN_IMPLICIT: Map<ScalarType, Set<ScalarType>> | null = null;

// builtinImplicitCast reports a casts.toml implicit cast from a to b.
function builtinImplicitCast(a: ScalarType, b: ScalarType): boolean {
  if (BUILTIN_IMPLICIT === null) {
    const m = new Map<ScalarType, Set<ScalarType>>();
    for (const row of CAST_ROWS) {
      if (row.context !== "implicit") continue;
      const from = scalarTypeFromName(row.from);
      const to = scalarTypeFromName(row.to);
      if (from === undefined || to === undefined) {
        throw new Error(`casts.toml names an unknown type: ${row.from} -> ${row.to}`);
      }
      let targets = m.get(from);
      if (targets === undefined) {
        targets = new Set();
        m.set(from, targets);
      }
      targets.add(to);
    }
    BUILTIN_IMPLICIT = m;
  }
  return BUILTIN_IMPLICIT.get(a)?.has(b) === true;
}

// commonArrayElement is the common element type of two arrays (commonType's array arm): integer
// widths promote (a value no-op), anything else must be identical. An element-wise int→decimal or
// f32→f64 widening would have to rewrite every element, so it is not unified (a deferred narrowing —
// grammar.md §25).
function commonArrayElement(x: ResolvedType, y: ResolvedType): ResolvedType | null {
  if (x.kind === "int" && y.kind === "int") return { kind: "int", ty: promote(x, y) };
  if (x.kind === "array" && y.kind === "array") {
    const elem = commonArrayElement(x.elem, y.elem);
    return elem === null ? null : { kind: "array", elem };
  }
  if (isAnonymousRecord(x) && isAnonymousRecord(y)) return commonRecord(x, y);
  return resolvedTypeEqual(x, y) ? x : null;
}

// commonArrayType is the built-in rule over two array types (types.md §4): their element types unify
// by commonType, the result being the unified element type's array.
export function commonArrayType(
  a: ResolvedType & { kind: "array" },
  b: ResolvedType & { kind: "array" },
): ResolvedType | null {
  const elem = commonType(a.elem, b.elem);
  return elem === null ? null : { kind: "array", elem };
}

// isAnonymousRecord reports whether t is an anonymous record (a ROW(…) result's type).
export function isAnonymousRecord(t: ResolvedType): boolean {
  return t.kind === "composite" && t.name === null;
}

// commonRecord is the common type of two anonymous records (spec/design/composite.md §13): the same
// arity and field names, each field pair unified by the array-element rule — integer widths promote
// (a value no-op), anything else must be identical.
function commonRecord(x: ResolvedType, y: ResolvedType): ResolvedType | null {
  if (x.kind !== "composite" || y.kind !== "composite") return null;
  if (x.fields.length !== y.fields.length) return null;
  const fields: { name: string; type: ResolvedType }[] = [];
  for (let i = 0; i < x.fields.length; i++) {
    const xf = x.fields[i]!;
    const yf = y.fields[i]!;
    if (xf.name !== yf.name) return null;
    const type = commonArrayElement(xf.type, yf.type);
    if (type === null) return null;
    fields.push({ name: xf.name, type });
  }
  return { kind: "composite", name: null, fields };
}

// coerceCaseValue coerces a CASE arm's value to the unified result type. The only runtime
// coercion needed is widening an integer result to decimal when the unified type is decimal —
// integer-width unification needs none (all integers are bigint), and an all-NULL CASE is text but
// every arm evaluates to NULL anyway.
export function coerceCaseValue(v: Value, toDecimal: boolean): Value {
  if (toDecimal && v.kind === "int") return decimalValue(Decimal.fromBigInt(v.int));
  return v;
}

// setopName is the operator's name for an error message (PostgreSQL phrasing).
export function setopName(op: SetOpKind): string {
  return op === "union" ? "UNION" : op === "intersect" ? "INTERSECT" : "EXCEPT";
}

// unifyValuesColumn unifies two row value types for the SAME VALUES-body column
// (spec/design/grammar.md §42) by the set-operation rule (§25, commonType); a pair with no common
// type is 42804.
export function unifyValuesColumn(a: ResolvedType, b: ResolvedType): ResolvedType {
  const t = commonType(a, b);
  if (t !== null) return t;
  throw engineError(
    "datatype_mismatch",
    `VALUES types ${rtName(a)} and ${rtName(b)} cannot be matched`,
  );
}

// scalarForParamHint is the scalar type to note a bind parameter at, given its VALUES column's
// unified type (spec/design/grammar.md §42). A scalar type flows through; a NULL / composite / array
// column has no scalar parameter type, so null is returned and the parameter stays untyped (42P18 at
// finalize).
export function scalarForParamHint(rt: ResolvedType): ScalarType | null {
  switch (rt.kind) {
    case "int":
    case "float":
      return rt.ty;
    case "bool":
      return "boolean";
    case "text":
      return "text";
    case "bpchar":
      return "bpchar";
    case "decimal":
      return "decimal";
    // A preloaded type's family scalar (host-types.md §2.2); a host-registered type has none.
    case "host":
      return rt.t.scalar;
    default:
      return null;
  }
}

// unifySetopColumn unifies one output column's type across the two operands of a set operation
// (spec/design/grammar.md §25, commonType); a pair with no common type is 42804. An all-NULL column
// stays "null" (PostgreSQL would call a top-level one text, but the type is never observed in
// output).
export function unifySetopColumn(a: ResolvedType, b: ResolvedType, op: SetOpKind): ResolvedType {
  const t = commonType(a, b);
  if (t !== null) return t;
  throw engineError(
    "datatype_mismatch",
    `${setopName(op)} types ${rtName(a)} and ${rtName(b)} cannot be matched`,
  );
}

// requireSetopEquality: a set operation that MATCHES rows (every form but UNION ALL, and a UNION
// recursive CTE) needs an equality operator on each output column (spec/design/grammar.md §25). json
// and jsonpath ship none — nor does an array or composite containing one — so such a column is
// 42883, exactly PostgreSQL's "could not identify an equality operator". The comparability matrix
// decides it.
export function requireSetopEquality(t: ResolvedType): void {
  try {
    classifyComparable(t, t);
  } catch {
    throw engineError(
      "undefined_function",
      `could not identify an equality operator for type ${rtName(t)}`,
    ).noHint();
  }
}

// widenToUnified widens one value to a unified column type — the value side of commonType: an
// integer becomes a decimal (scale 0), an f32 becomes the exact f64, and an integer or decimal takes
// its implicit cast to a float; every other unification is a value no-op (integer-width promotion is free — all integers are bigint).
export function widenToUnified(v: Value, to: ResolvedType): Value {
  if (to.kind === "decimal" && v.kind === "int") return decimalValue(Decimal.fromBigInt(v.int));
  if (to.kind === "float" && to.ty === "f64" && v.kind === "f32") return float64Value(v.value);
  // An integer or decimal takes its implicit cast to a float (22003 where a decimal overflows or
  // underflows it, float.md §6).
  if (to.kind === "float" && (v.kind === "int" || v.kind === "decimal"))
    return evalCast(v, to.ty, null);
  // bpchar ↔ text (bpchar.md §5): text keeps its string as bpchar; bpchar strips to text.
  if (to.kind === "bpchar" && v.kind === "text") return { kind: "bpchar", text: v.text };
  if (to.kind === "text" && v.kind === "bpchar") return textValue(bpcharTrim(v.text));
  return v;
}

// coerceSetopRows converts each row's values in place to the unified set-operation column types
// (widenToUnified — integer → decimal, f32 → f64, bpchar and text; a NULL stays NULL), an array
// column's each element so (types.md §4; a NULL array or element stays NULL, dimensions and bounds
// kept). Only columns whose type actually changed are touched; like the scalar conversions, the
// element-wise one charges nothing (cost.md §3).
export function coerceSetopRows(rows: Value[][], from: ResolvedType[], to: ResolvedType[]): void {
  for (let i = 0; i < to.length; i++) {
    const f = from[i]!;
    const t = to[i]!;
    if (f.kind === "array" && t.kind === "array") {
      if (!unifyWidens(f.elem, t.elem)) continue;
      for (const row of rows) row[i] = widenArrayToUnified(row[i]!, t.elem);
      continue;
    }
    if (!unifyWidens(f, t)) continue;
    for (const row of rows) row[i] = widenToUnified(row[i]!, t);
  }
}

// unifyWidens reports whether a value of type from changes on its conversion to the common type to:
// an integer to decimal, an f32 to f64, an integer or decimal to a float (float.md §6), or bpchar and
// text either way (grammar.md §25, bpchar.md §5).
export function unifyWidens(from: ResolvedType, to: ResolvedType): boolean {
  return (
    (from.kind === "int" && to.kind === "decimal") ||
    (from.kind === "float" && from.ty === "f32" && to.kind === "float" && to.ty === "f64") ||
    ((from.kind === "int" || from.kind === "decimal") && to.kind === "float") ||
    (from.kind === "text" && to.kind === "bpchar") ||
    (from.kind === "bpchar" && to.kind === "text")
  );
}

// widenArrayToUnified converts each element of the array v to the common element type elem by
// widenToUnified; a NULL array is returned as is.
function widenArrayToUnified(v: Value, elem: ResolvedType): Value {
  if (v.kind !== "array") return v;
  const elements = v.elements.map((el) => widenToUnified(el, elem));
  return { kind: "array", dims: v.dims, lbounds: v.lbounds, elements };
}

// combineSetop combines the operands' rows per the set operator + ALL flag (spec/design/grammar.md
// §25). Rows match by the NULL-safe, value-canonical distinctRowKey (two NULLs match, 1.5 == 1.50,
// and a converted int matches the decimal). The emitted representative for a matched / deduplicated
// key is its FIRST occurrence scanning the LEFT operand then the right, and emitted rows keep that
// left-then-right scan order — deterministic and identical across cores. (A later ORDER BY
// re-sorts; without one, output order is unspecified and the corpus compares rowsort.)
export function combineSetop(
  op: SetOpKind,
  all: boolean,
  left: Value[][],
  right: Value[][],
  acct: QueryAccount,
): Value[][] {
  if (op === "union" && all) return left.concat(right);
  // The dedup / count tables are operator state (memory.md §6.2): one entry_bytes per distinct
  // right-arm row of INTERSECT/EXCEPT (built first), then per row a distinct UNION/INTERSECT/EXCEPT
  // keeps — all returned when the combine completes.
  const charge = new StateCharge(acct);
  const entry = (row: Value[]): void => {
    if (charge.active()) charge.reserveDirect(entryBytes(row));
  };
  const out: Value[][] = [];
  if (op === "union") {
    const seen = new KeySet<RowKey>();
    for (const row of left.concat(right)) {
      const k = rowKey(row);
      if (!seen.has(k)) {
        seen.add(k);
        entry(row);
        out.push(row);
      }
    }
  } else if (all) {
    // INTERSECT ALL / EXCEPT ALL: a count per distinct right-arm row.
    const counts = new KeyMap<number, RowKey>();
    for (const row of right) {
      const k = rowKey(row);
      const c = counts.get(k);
      if (c === undefined) entry(row);
      counts.set(k, (c ?? 0) + 1);
    }
    for (const row of left) {
      const k = rowKey(row);
      const c = counts.get(k) ?? 0;
      if (c > 0) {
        counts.set(k, c - 1);
        if (op === "intersect") out.push(row);
      } else if (op === "except") out.push(row);
    }
  } else {
    // INTERSECT / EXCEPT (distinct): one copy per distinct left key present in (absent from) the right.
    const rightSet = new KeySet<RowKey>();
    for (const row of right) {
      const k = rowKey(row);
      if (!rightSet.has(k)) {
        entry(row);
        rightSet.add(k);
      }
    }
    const emitted = new KeySet<RowKey>();
    for (const row of left) {
      const k = rowKey(row);
      if (rightSet.has(k) === (op === "intersect") && !emitted.has(k)) {
        emitted.add(k);
        entry(row);
        out.push(row);
      }
    }
  }
  charge.releaseAll();
  return out;
}

// resolveSetopOrderKey resolves a trailing ORDER BY key for a set operation against the OUTPUT
// column names (the left operand's). A qualified key is 42P01 (no relation scope after a set
// operation); an unknown name is 42703. Returns the output column index.
export function resolveSetopOrderKey(key: OrderKey, names: string[]): number {
  // A set-operation ORDER BY accepts only an output column name or ordinal — a general expression key
  // (after the inputs are unified) is 0A000, matching PostgreSQL's "invalid UNION/INTERSECT/EXCEPT
  // ORDER BY clause" (grammar.md §10).
  if (key.expr !== null) {
    throw engineError("feature_not_supported", "invalid UNION/INTERSECT/EXCEPT ORDER BY clause");
  }
  // An output-column ordinal (`... ORDER BY 1`) resolves by position into the output columns; out of
  // [1, ncols] is 42P10 (grammar.md §10). It precedes the name path (an ordinal has no column).
  if (key.ordinal !== null) {
    const ord = key.ordinal;
    if (ord < 1 || ord > names.length) {
      throw engineError(
        "invalid_column_reference",
        `ORDER BY position ${ord} is not in select list`,
      );
    }
    return ord - 1;
  }
  if (key.qualifier !== null) {
    throw engineError(
      "undefined_table",
      "missing FROM-clause entry for table " + key.qualifier,
    ).withPosition(key.loc);
  }
  const idx = names.indexOf(key.column);
  if (idx < 0) {
    throw engineError("undefined_column", "column " + key.column + " does not exist").withPosition(
      key.loc,
    );
  }
  return idx;
}

// exprEqual reports whether two parsed expression trees are STRUCTURALLY equal (spec/design/grammar.md
// §10) — the TS equivalent of the Rust core's derived PartialEq on Expr (and the Go core's
// reflect.DeepEqual). Used by the SELECT DISTINCT ORDER BY restriction to decide whether an expression
// sort key matches a select-list expression. Source positions are ignored, so textually-
// identical fragments (`a + b` here and there) compare equal; the recursion descends arrays and the
// discriminated-union nodes, comparing primitives (incl. bigint and a Decimal's fields) by value.
export function exprEqual(a: Expr, b: Expr): boolean {
  return astDeepEqual(a, b);
}

// castNoopVerdicts holds the resolver's verdict on whether a CAST(x AS t) node is a no-op, which
// decides its location (spec/design/error-fields.md §10.2): true when it is, false when it converts.
// Keyed by the AST node; a node never resolved has none.
export const castNoopVerdicts = new WeakMap<Expr, boolean>();

// castLocationDecided reports whether the cast e is a CAST(x AS t) whose location depends on whether
// it is a no-op: not a `::` cast (located at its operand) and not of a string or NULL literal
// (coerced in place, located at the literal).
export function castLocationDecided(e: Extract<Expr, { kind: "cast" }>): boolean {
  const inner = e.inner;
  return (
    e.loc !== undefined &&
    !(inner.kind === "literal" && (inner.literal.kind === "text" || inner.literal.kind === "null"))
  );
}

// exprLocation is an expression's location for an error that names the whole expression —
// PostgreSQL's exprLocation, the leftmost character the expression was written at, its folded
// grouping parentheses excluded (spec/design/error-fields.md §10.2). undefined when jed did not record
// it (a bind parameter, a subquery, a constructor keyword, stored text): the error then carries no
// position rather than a wrong one.
export function exprLocation(e: Expr): number | undefined {
  switch (e.kind) {
    case "column":
    case "qualifiedColumn":
    case "literal":
    case "typedLiteral":
    case "unary":
    case "case":
    case "funcCall":
    case "param":
    case "row":
    case "array":
    case "coalesce":
    case "greatestLeast":
    case "extract":
    case "scalarSubquery":
    case "arraySubquery":
    case "exists":
    case "jsonCtor":
    case "jsonExists":
    case "jsonValue":
    case "jsonQuery":
      return e.loc;
    case "cast": {
      // A `::` cast is located at its operand (the leftmost token). CAST(x AS t) is located at a
      // string or NULL literal operand (PostgreSQL coerces it in place); any other CAST(x AS t) at x
      // when the resolver found it a no-op and at CAST otherwise — unlocated if it was never
      // resolved (spec/design/error-fields.md §10.2).
      if (!castLocationDecided(e)) return exprLocation(e.inner);
      const noop = castNoopVerdicts.get(e);
      if (noop === undefined) return undefined;
      return noop ? exprLocation(e.inner) : e.loc;
    }
    case "collate":
      return exprLocation(e.inner);
    case "fieldAccess":
    case "subscript":
      return exprLocation(e.base);
    case "isNull":
    case "isJson":
    case "isBool":
      return exprLocation(e.operand);
    case "binary":
    case "isDistinct":
    case "in":
    case "between":
    case "like":
    case "regex":
    case "inSubquery":
    case "quantified":
    case "quantifiedSubquery":
      return exprLocation(e.lhs);
    default:
      return undefined;
  }
}

// outputColumnLocation is the location of a query's output column i — a set-operation operand, an
// INSERT … SELECT source (spec/design/error-fields.md §10.2): the select-list expression of a plain
// SELECT; undefined for a `*` list or any other operand.
// outputColumnIsStringLiteral reports whether output column i of an INSERT ... SELECT source is a
// bare string literal that PostgreSQL leaves `unknown` for the target column to type (see
// outputColumnUnknownItem; spec/design/grammar.md §24).
export function outputColumnIsStringLiteral(q: QueryExpr, i: number): boolean {
  const item = outputColumnUnknownItem(q, i);
  return item !== undefined && item.expr.kind === "literal" && item.expr.literal.kind === "text";
}

// outputColumnStringLiteral returns the text of output column i of an INSERT ... SELECT source when
// it is a bare string literal that the target column types (spec/design/grammar.md §24), or undefined.
export function outputColumnStringLiteral(q: QueryExpr, i: number): string | undefined {
  const item = outputColumnUnknownItem(q, i);
  return item !== undefined && item.expr.kind === "literal" && item.expr.literal.kind === "text"
    ? item.expr.literal.text
    : undefined;
}

// outputColumnParam returns the 1-based number of the bare parameter of output column i of an
// INSERT ... SELECT source that the target column types (spec/design/api.md §5), or undefined — the
// same positions where a string literal adapts (outputColumnUnknownItem).
export function outputColumnParam(q: QueryExpr, i: number): number | undefined {
  const item = outputColumnUnknownItem(q, i);
  return item !== undefined && item.expr.kind === "param" ? item.expr.index : undefined;
}

// outputColumnUnknownItem returns the select item of output column i of an INSERT ... SELECT source
// where PostgreSQL leaves an untyped item (a string literal or a bare parameter) `unknown` for the
// target column to type: an item of a plain SELECT's list (also under a nested WITH) that no ORDER BY
// or GROUP BY key names by ordinal or alias. A set operation, a VALUES query, SELECT DISTINCT, or a
// sort/grouping key on the item resolves it to text first (spec/design/grammar.md §24).
export function outputColumnUnknownItem(q: QueryExpr, i: number): SelectItem | undefined {
  if (q.kind === "withExpr") return outputColumnUnknownItem(q.body, i);
  if (q.kind !== "select" || q.distinct || q.items.kind !== "list") return undefined;
  const item = q.items.items[i];
  if (item === undefined) return undefined;
  const ordinal = i + 1;
  const isAlias = (name: string) => item.alias !== null && item.alias === name;
  for (const k of q.orderBy) {
    if (
      k.ordinal === ordinal ||
      (k.ordinal === null && k.expr === null && k.qualifier === null && isAlias(k.column))
    ) {
      return undefined;
    }
  }
  let grouped = false;
  for (const g of q.groupBy) {
    forEachGroupExpr(g, (e) => {
      if (e.kind === "literal" && e.literal.kind === "int" && e.literal.int === BigInt(ordinal)) {
        grouped = true;
      } else if (e.kind === "column" && isAlias(e.name)) {
        grouped = true;
      }
    });
  }
  return grouped ? undefined : item;
}

// STAR_COLUMN stands for one column a star expanded, which is no written item.
const STAR_COLUMN: SelectItem = { expr: { kind: "qualifiedStar", qualifier: null }, alias: null };

function isStarItem(item: SelectItem): boolean {
  return item.expr.kind === "qualifiedStar" || item.expr.kind === "fieldStar";
}

// withOutputItems is q with one select item per output column — a star's several as STAR_COLUMN — so
// the outputColumn* helpers above may index its list by output column. plan is q's plan. A query with
// no star beside other items is returned as it is.
export function withOutputItems(q: QueryExpr, plan: QueryPlan): QueryExpr {
  if (q.kind === "withExpr" && plan.kind === "with") {
    return { ...q, body: withOutputItems(q.body, plan.body) };
  }
  if (q.kind !== "select" || plan.kind !== "select" || q.items.kind !== "list") return q;
  if (!q.items.items.some(isStarItem)) return q;
  const { itemStarts, columnNames } = plan;
  const items = q.items.items.flatMap((it, i) =>
    isStarItem(it)
      ? Array<SelectItem>((itemStarts[i + 1] ?? columnNames.length) - itemStarts[i]!).fill(
          STAR_COLUMN,
        )
      : [it],
  );
  return { ...q, items: { kind: "list", items } };
}

// withOutputWidth is withOutputItems for a query not yet planned that must produce width columns: the
// items before the first star and after the last one have a known position, and every column between
// is STAR_COLUMN.
export function withOutputWidth(q: QueryExpr, width: number): QueryExpr {
  if (q.kind === "withExpr") return { ...q, body: withOutputWidth(q.body, width) };
  if (q.kind !== "select" || q.items.kind !== "list") return q;
  const written = q.items.items;
  const first = written.findIndex(isStarItem);
  if (first < 0) return q;
  const tail = written.slice(written.findLastIndex(isStarItem) + 1);
  const between = Math.max(0, width - first - tail.length);
  const items = [
    ...written.slice(0, first),
    ...Array<SelectItem>(between).fill(STAR_COLUMN),
    ...tail,
  ];
  return { ...q, items: { kind: "list", items } };
}

// hasParamBetweenStars reports whether a bare parameter of a plain SELECT's list stands between two
// stars, where withOutputWidth cannot tell its output column.
export function hasParamBetweenStars(q: QueryExpr): boolean {
  if (q.kind === "withExpr") return hasParamBetweenStars(q.body);
  if (q.kind !== "select" || q.items.kind !== "list") return false;
  const written = q.items.items;
  return written
    .slice(written.findIndex(isStarItem) + 1, written.findLastIndex(isStarItem) + 1)
    .some((it) => it.expr.kind === "param");
}

// orderKeyLocation is where an ORDER BY key was written (spec/design/error-fields.md §10.2): an
// expression key's location, else the column reference or ordinal.
export function orderKeyLocation(key: OrderKey): number | undefined {
  return key.expr !== null ? exprLocation(key.expr) : key.loc;
}

export function outputColumnLocation(q: QueryExpr, i: number): number | undefined {
  if (q.kind !== "select" || q.items.kind !== "list") return undefined;
  const item = q.items.items[i];
  return item === undefined ? undefined : exprLocation(item.expr);
}

// POSITION_KEYS are the AST keys that record source positions, all invisible to structural equality.
const POSITION_KEYS = new Set(["pos", "loc", "castLoc", "typeLoc"]);

export function astDeepEqual(a: unknown, b: unknown): boolean {
  if (a === b) return true; // identical primitives (incl. equal bigints) and the same reference
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return false;
  const aArr = Array.isArray(a);
  if (aArr !== Array.isArray(b)) return false;
  if (aArr) {
    const aa = a as unknown[];
    const bb = b as unknown[];
    if (aa.length !== bb.length) return false;
    for (let i = 0; i < aa.length; i++) if (!astDeepEqual(aa[i], bb[i])) return false;
    return true;
  }
  const ao = a as Record<string, unknown>;
  const bo = b as Record<string, unknown>;
  // A `pos` key is a token position a view-definition parse records (TableRef / `*` / `rel.*` —
  // spec/design/views.md §5/§7), and a `loc` key a source character position (ast.ts SrcLoc,
  // spec/design/error-fields.md §10.4); both are invisible to structural equality, like Rust's
  // always-equal TableRefPos / StarPos / SrcPos.
  const ak = Object.keys(ao).filter((k) => !POSITION_KEYS.has(k));
  if (ak.length !== Object.keys(bo).filter((k) => !POSITION_KEYS.has(k)).length) return false;
  for (const k of ak) {
    if (!Object.hasOwn(bo, k)) return false;
    if (!astDeepEqual(ao[k], bo[k])) return false;
  }
  return true;
}

// stringLiteralAdaptsTo reports whether a bare string literal projected by an INSERT ... SELECT
// source adapts to a colTy column: the string-native types, whose input converts when the statement
// is analyzed (22P02/22007/22008 on malformed input, before the source runs). PostgreSQL leaves such a literal `unknown` until it meets
// the target column (spec/design/grammar.md §24); a numeric or boolean target still rejects it (42804).
export function stringLiteralAdaptsTo(colTy: ScalarType): boolean {
  return preloadedOfScalar(colTy)?.selectLiteral === true;
}

// assignableTo is the authoritative scalar storage-assignment predicate used by INSERT ...
// SELECT, expression defaults, UPDATE, and ON CONFLICT DO UPDATE. It is the family-level subset
// of storeValue: identities for every storable scalar and lossless numeric widening (jsonb → json is
// inlineAssignable's, neither having a scalar member). Containers are handled separately.
export function assignableTo(t: ResolvedType, colTy: ScalarType): boolean {
  switch (t.kind) {
    case "null":
      return true;
    case "composite":
    case "array":
    case "range":
    // An enum assigns only to a column of its own type (handled at the enum-target site).
    case "enum":
      return false;
    // A host value assigns only through a registered assignment cast (host-types.md §5.2).
    case "host":
      return false;
    // An integer or decimal also assigns to a float column through its implicit cast (float.md §6).
    case "int":
      return isInteger(colTy) || isDecimal(colTy) || isFloat(colTy);
    case "decimal":
      return isDecimal(colTy) || isFloat(colTy);
    case "float":
      // f32 → f64 widens (implicit); f64 → f32 is PostgreSQL's assignment cast (float.md §6).
      return isFloat(colTy);
    case "bool":
      return isBool(colTy);
    case "text":
    case "bpchar":
      // A text-typed expression never becomes a uuid/bytea/datetime value without a CAST, as in
      // PostgreSQL; a bare string literal adapts before this gate — at resolve, or via
      // stringLiteralAdaptsTo for an INSERT ... SELECT projection. text and bpchar assign to each
      // other (the implicit casts, bpchar.md §6).
      return isTextLike(colTy);
  }
}

export function requireAssignable(t: ResolvedType, colTy: ScalarType, col: string): void {
  if (!assignableTo(t, colTy)) {
    throw assignmentError(
      "cannot assign a value to column " + col + " of type " + canonicalName(colTy),
    );
  }
}

// resolveTypeAndTypmod resolves a column-definition or CAST target type name + optional type
// modifier. All canonical names and aliases (including boolean/bool and numeric/decimal/dec)
// resolve here; a genuinely unknown name is a 42704. A type modifier is meaningful only for
// decimal (validated to numeric(p,s) — 22023); on any other type it is 0A000 (varchar(n) and
// other parameterized types are deferred — spec/design/grammar.md §14). Type-specific narrowings
// (a text/boolean/decimal PRIMARY KEY, a CAST to text/boolean) are enforced at the call site.
// MAX_VARCHAR_LEN is PostgreSQL's varchar(n) ceiling (spec/design/types.md §15); stored on disk
// as a u32.
export const MAX_VARCHAR_LEN = 10485760;

// resolveTypeAndTypmod resolves a scalar type name + optional type modifier, returning the type,
// the decimal typmod (decimal), the varchar(n) max length (text — spec/design/types.md §15), and the
// timestamp precision / interval qualifier and precision (timestamp/timestamptz/interval —
// spec/design/timestamp.md §8, interval.md §6.1). At most one typmod is ever non-null (each belongs
// to its own types); a typmod on any other type is 0A000.
export function resolveTypeAndTypmod(
  name: string,
  typeMod: TypeMod | null,
): [ScalarType, DecimalTypmod | null, number | null, TemporalTypmod | null] {
  const ty = scalarTypeFromName(name);
  if (ty === undefined) {
    throw engineError("undefined_object", "type does not exist: " + name);
  }
  if (typeMod === null) return [ty, null, null, null];
  if (isDecimal(ty)) return [ty, validateDecimalTypmod(typeMod), null, null];
  // varchar(n) and char(n) share the length typmod (types.md §15, bpchar.md §1).
  if (isText(ty)) return [ty, null, validateVarcharTypmod(typeMod), null];
  if (isBpchar(ty)) return [ty, null, validateLengthTypmod(typeMod, "char"), null];
  throw engineError(
    "feature_not_supported",
    "a type modifier is not supported for type " + canonicalName(ty),
  );
}

// resolveBuiltinDecl is resolveTypeAndTypmod over builtinTypeNamed: the declared type and typmods of
// a built-in type name. A scalarless built-in (uuid, bytea: builtin-registration.md §3.6 item 5)
// takes no type modifier (0A000, as a scalar taking none), but one whose codec has a typmod rule
// (time(p)) validates it by that rule.
export function resolveBuiltinDecl(
  name: string,
  typeMod: TypeMod | null,
): [Type, DecimalTypmod | null, number | null, TemporalTypmod | null] {
  const e = preloadedNamed(name);
  if (e !== null) {
    if (typeMod !== null) return [hostT(e), null, null, e.declTypmod(typeMod).temporal];
    return [hostT(e), null, null, null];
  }
  const [st, decimal, varcharLen, temporal] = resolveTypeAndTypmod(name, typeMod);
  return [scalarT(st), decimal, varcharLen, temporal];
}

// arrayElementTypmod is the element typmod of an array declaration `elem[]` written with typeMod
// (spec/design/array.md §13): a scalar element's typmod, validated exactly as the scalar's (22023;
// 0A000 on a scalar that takes none); a typmod on a composite or enum element is 0A000.
export function arrayElementTypmod(
  elem: Type,
  typeMod: TypeMod | null,
): { decimal: DecimalTypmod | null; varcharLen: number | null; temporal: TemporalTypmod | null } {
  if (typeMod === null) return { decimal: null, varcharLen: null, temporal: null };
  if (elem.kind === "scalar") {
    const [, decimal, varcharLen, temporal] = resolveTypeAndTypmod(
      canonicalName(elem.scalar),
      typeMod,
    );
    return { decimal, varcharLen, temporal };
  }
  if (elem.kind === "host" && elem.entry?.preloaded()) {
    // A built-in with no scalar member (time(p)[]): its codec's rule.
    return elem.entry.declTypmod(typeMod);
  }
  throw engineError(
    "feature_not_supported",
    "a type modifier is not supported for type " + typeCanonicalName(elem),
  );
}

// validateVarcharTypmod validates a varchar(n) type modifier: 1 <= n <= 10485760 (PostgreSQL's
// varchar ceiling), else trap 22023 (spec/design/types.md §15). A scale (varchar(n,m)) is a syntax
// error — varchar takes a single length argument.
export function validateVarcharTypmod(tm: TypeMod): number {
  return validateLengthTypmod(tm, "varchar");
}

// validateLengthTypmod validates a length type modifier for varchar or char (kind names it in the
// message, as PostgreSQL does): 1 <= n <= 10485760, else 22023; a second modifier is 42601.
export function validateLengthTypmod(tm: TypeMod, kind: string): number {
  const args = unsignedModifiers(tm);
  if (args.length !== 1) {
    throw engineError("syntax_error", `${kind} takes exactly one type modifier (a length)`);
  }
  const n = args[0]!;
  if (n < 1n) {
    throw engineError("invalid_parameter_value", `length for type ${kind} must be at least 1`);
  }
  if (n > BigInt(MAX_VARCHAR_LEN)) {
    throw engineError(
      "invalid_parameter_value",
      `length for type ${kind} cannot exceed ${MAX_VARCHAR_LEN}`,
    );
  }
  return Number(n);
}

// validateTemporalTypmod validates a timestamp(p) / timestamptz(p) / interval type modifier
// (spec/design/timestamp.md §8, interval.md §6.1). A precision above 6 is reduced to 6, as
// PostgreSQL does (it also warns; jed has no warning channel). A second modifier
// (`timestamp(3, 1)`) is 42601, as is a negative precision (PostgreSQL's dedicated TIMESTAMP '('
// Iconst ')' / interval productions take no sign). The parser attaches a field qualifier only to
// `interval`.
export function validateTemporalTypmod(tm: TypeMod): TemporalTypmod {
  const args = unsignedModifiers(tm);
  if (args.length > 1) {
    throw engineError("syntax_error", "a timestamp or interval takes at most one precision");
  }
  const precision = args[0];
  const max = BigInt(MAX_TIMESTAMP_PRECISION);
  return {
    fields: tm.intervalFields,
    precision: precision === undefined ? null : Number(precision < max ? precision : max),
  };
}

// The precision codec's declared-typmod rule (time(p), a built-in with no scalar member) is
// validateTemporalTypmod's (builtin-registration.md §3.6 item 5).
setDeclPrecisionHook((tm) => ({
  decimal: null,
  varcharLen: null,
  temporal: validateTemporalTypmod(tm),
}));

// The length and temporal rules follow PostgreSQL's unsigned Iconst grammar (§14).
function unsignedModifiers(tm: TypeMod): readonly bigint[] {
  const args = integerModifiers(tm);
  if (args.some((arg) => arg < 0n)) {
    throw engineError("syntax_error", 'syntax error at or near "-"');
  }
  return args;
}

// validateDecimalTypmod validates a decimal numeric(p[,s]) type modifier: 1 <= p <= 1000 and
// -1000 <= s <= 1000, independently (PostgreSQL 15+); else trap 22023 with PostgreSQL's message
// (spec/design/decimal.md §2). numeric(p) means scale 0.
export function validateDecimalTypmod(tm: TypeMod): DecimalTypmod {
  const args = integerModifiers(tm);
  if (args.length > 2) {
    throw engineError("syntax_error", "a numeric type takes at most a precision and a scale");
  }
  const max = BigInt(MAX_PRECISION);
  const p = args[0] ?? 0n;
  if (p < 1n || p > max) {
    throw engineError(
      "invalid_parameter_value",
      `NUMERIC precision ${p} must be between 1 and ${MAX_PRECISION}`,
    );
  }
  const s = args[1] ?? 0n;
  if (s < -max || s > max) {
    throw engineError(
      "invalid_parameter_value",
      `NUMERIC scale ${s} must be between ${-MAX_PRECISION} and ${MAX_PRECISION}`,
    );
  }
  return { precision: Number(p), scale: Number(s) };
}

export function evalSubscript(
  e: { base: RExpr; subscripts: RSubscript[]; isSlice: boolean },
  row: Row,
  env: EvalEnv,
  m: Meter,
): Value {
  return runSync(evalSubscriptSteps(e, row, synchronousEvalEnv(env), m));
}
export function evalOptBound(
  e: RExpr | null,
  row: Row,
  env: EvalEnv,
  m: Meter,
): bigint | null | "null" {
  return runSync(evalOptBoundSteps(e, row, synchronousEvalEnv(env), m));
}

export function arrayTraversal(a: bigint, b: bigint): bigint {
  return COSTS.valueBlock * (4n * (a + b) + a * b);
}
