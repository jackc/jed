// widthBucketNumeric is width_bucket over numerics: floor((operand−low)·count/(high−low)) + 1, with
// 0 below low / count+1 at-or-above high, and the reversed (low > high) range. The bucket is an EXACT
// truncated decimal quotient (all-positive in range, so trunc == floor). Returns the raw index (the
// caller range-checks it to int4). count > 0 is checked by the caller.
import { parseTime } from "./time.ts";
import { Decimal, EXP_LIMIT, decimalFromParts } from "./decimal.ts";
import { float32FromText } from "./float_input.ts";
import {
  type Engine,
  type ParamTypes,
  type Scope,
  resolve,
  resolvedTypeEqual,
  resolvedTypeOf,
  resolvedTypeOfCol,
  rtName,
  valueToRExpr,
  widthBucketErr,
} from "./executor.ts";
import {
  adjustTimestampTypmod,
  adjustTimeTypmod,
  assignmentError,
  castArrayTypmod,
  coerceStringToArray,
  floatUnderflow,
  overflow,
  rexprConstToValue,
  truncateToChars,
  bpcharCastToLen,
  typeError,
} from "./store.ts";
import type { BinaryOp, Expr, SrcLoc, TypeMod } from "./ast.ts";
import type { AggCtx, RExpr, ResolvedType } from "./executor.ts";
import { EngineError, atPosition, engineError, positionedAt } from "./errors.ts";
import { assignableTo, commonArrayType, commonType, exprLocation } from "./eval_ops.ts";
import { foldConstants } from "./fold.ts";
import type { DecimalTypmod, ScalarType, TemporalTypmod, Type } from "./types.ts";
import { emptyRangeValue, parseRecordTokens } from "./value.ts";
import { decodeByteaLiteral } from "./bytea.ts";

// byteain lives in bytea.ts (the preloaded bytea type's input, layout-classes.md §13.7).
export { decodeByteaLiteral };
import {
  canonicalName,
  hostTypmodOf,
  inRange,
  isInteger,
  minOf,
  rank,
  typeCanonicalName,
  typeHostEntry,
} from "./types.ts";
import { BYTEA_HOST, BYTEA_RT, parseHost, rtIsBytea, UUID_HOST, UUID_RT } from "./host_type.ts";
import {
  setBoolInputHook,
  setDecimalIntervalHooks,
  setFloatInputHook,
  setIntInputHook,
  setJsonHooks,
  setStringInputHook,
} from "./engine_codec.ts";
import { hostAssignCast, hostAssignToScalar, hostLiteralConst } from "./host_resolve.ts";
import { checkTextEncoding, radixDigitValue } from "./lexer.ts";
import { hasEquality } from "./layout.ts";
import type { ColType, Column, CompositeField, CompositeType } from "./catalog.ts";
import { hostColType } from "./catalog.ts";
import { resolvedRangeElementScalar } from "./scope.ts";
import { elementScalar, finalizeRange, parseRangeText, rangeForElement } from "./range.ts";
import type { RangeDesc } from "./ranges_gen.ts";
import type { Value } from "./value.ts";
import { parseTimestamp } from "./timestamp.ts";
import type { InputZone } from "./timezone.ts";
import { parseDate } from "./date.ts";
import {
  parseFactorDecimal,
  parseInterval,
  parseIntervalTypmod,
  renderInterval,
} from "./interval.ts";
import { jsonbIn, jsonbOut, validateJson } from "./json.ts";
import { compile as jsonPathCompile, render as jsonPathRender } from "./jsonpath.ts";
export function widthBucketNumeric(
  op: Decimal,
  low: Decimal,
  high: Decimal,
  count: bigint,
): bigint {
  const cmpBounds = low.cmpValue(high);
  if (cmpBounds === 0) throw widthBucketErr("lower bound cannot equal upper bound");
  const countDec = Decimal.fromBigInt(count);
  const bucket = (hiNum: Decimal, loNum: Decimal, hiDen: Decimal, loDen: Decimal): bigint => {
    // Only the bucket index is a result value; intermediate values may exceed numeric's cap.
    const num = hiNum.subUncapped(loNum).mulExact(countDec);
    const den = hiDen.subUncapped(loDen);
    // The quotient lies in [0, count). Exact-product bisection avoids long division
    // over a near-limit decimal denominator.
    let left = 0n;
    let right = count;
    while (right - left > 1n) {
      const mid = left + (right - left) / 2n;
      if (den.mulExact(Decimal.fromBigInt(mid)).cmpValue(num) <= 0) left = mid;
      else right = mid;
    }
    return left + 1n;
  };
  if (cmpBounds < 0) {
    // ascending low < high
    if (op.cmpValue(low) < 0) return 0n;
    if (op.cmpValue(high) >= 0) return count + 1n;
    return bucket(op, low, high, low);
  }
  // descending low > high
  if (op.cmpValue(low) > 0) return 0n;
  if (op.cmpValue(high) <= 0) return count + 1n;
  return bucket(low, op, low, high);
}

// widthBucketFloat is width_bucket over f64: the same index in binary64 (a single correctly-rounded
// chain, so cross-core identical). A NaN operand/bound → 2201G; a non-finite bound → 2201G (the
// operand may be ±Inf, handled by the comparisons). Returns the raw index.
export function widthBucketFloat(op: number, low: number, high: number, count: bigint): bigint {
  if (Number.isNaN(op) || Number.isNaN(low) || Number.isNaN(high))
    throw widthBucketErr("operand, lower bound, and upper bound cannot be NaN");
  if (!Number.isFinite(low) || !Number.isFinite(high))
    throw widthBucketErr("lower and upper bounds must be finite");
  if (low === high) throw widthBucketErr("lower bound cannot equal upper bound");
  const cf = Number(count);
  // The interior bucket (PG width_bucket_float8): floor(fraction · count) + 1, where the fraction
  // is (op − lo) / (hi − lo) for the near bound lo. When hi − lo overflows to ±Infinity (bounds of
  // opposite sign near the f64 limit) the halves are used instead — (op/2 − lo/2) / (hi/2 − lo/2)
  // — which cannot overflow; and a fraction that rounds up to 1.0 is clamped back to `count` (it
  // would otherwise claim the past-the-end bucket for an operand inside the range).
  const interior = (lo: number, hi: number): bigint => {
    const frac = Number.isFinite(hi - lo)
      ? (op - lo) / (hi - lo)
      : (op / 2 - lo / 2) / (hi / 2 - lo / 2);
    const r = BigInt(Math.floor(frac * cf)) + 1n;
    return r > count ? count : r;
  };
  if (low < high) {
    if (op < low) return 0n;
    if (op >= high) return count + 1n;
    return interior(low, high);
  }
  if (op > low) return 0n;
  if (op <= high) return count + 1n;
  return interior(low, high);
}

// resolveTextOperandPair resolves the operand pair of a text-only operator (LIKE/ILIKE, the regex
// matches): as resolveOperandPair, except a bind parameter operand adopts text, the only operand
// type the operator declares, whatever its sibling ('x%' LIKE $1, $1 LIKE $2 — api.md §5).
export function resolveTextOperandPair(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const lhsParam = lhs.kind === "param";
  const rhsParam = rhs.kind === "param";
  if (!lhsParam && !rhsParam) {
    const p = resolveOperandPair(scope, lhs, rhs, ag, params);
    // A string literal beside a bpchar operand stays text: the pattern of a bpchar LIKE / regex is
    // text, PostgreSQL's bpcharlike(bpchar, text) (bpchar.md §7).
    const asText = (e: Expr, node: RExpr, t: ResolvedType): [RExpr, ResolvedType] =>
      e.kind === "literal" && e.literal.kind === "text" && t.kind === "bpchar"
        ? [{ kind: "constText", value: e.literal.text }, { kind: "text" }]
        : [node, t];
    const [rl, lt] = asText(lhs, p.rl, p.lt);
    const [rr, rt] = asText(rhs, p.rr, p.rt);
    return { rl, lt, rr, rt };
  }
  const l = resolve(scope, lhs, lhsParam ? "text" : null, ag, params);
  const r = resolve(scope, rhs, rhsParam ? "text" : null, ag, params);
  return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
}

// resolveParamNode resolves the bare parameter e as type ct (null = no context here), whose resolved
// form is type, recording the inference.
export function resolveParamNode(
  scope: Scope,
  e: Expr & { kind: "param" },
  ct: ColType | null,
  type: ResolvedType,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A view body has no parameters (views.md §1.1/§4.1): 42P02 where the planner meets it, so
  // earlier resolution errors keep PostgreSQL's order.
  if (scope.catalog.viewTrace !== null) {
    throw engineError("undefined_parameter", `there is no parameter $${e.index}`);
  }
  const idx0 = e.index - 1;
  params.noteCol(idx0, ct);
  return { node: { kind: "param", index: idx0 }, type };
}

// adoptContainerParam types e as the container type other of the operand beside it, when e is a bare
// parameter facing an array, range, or named composite (spec/design/api.md §5, container-typed
// parameters), or a bare string literal facing an array or range. The literal is PostgreSQL's
// unknown, so it takes its sibling's type and folds through that type's input function
// (x = '{1,2}', r && '[2,6)' — types.md §5). A string literal beside a composite stays text:
// PostgreSQL reads it as an anonymous record, which it rejects. null when neither applies.
export function adoptContainerParam(
  scope: Scope,
  e: Expr,
  other: ResolvedType,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  if (e.kind === "literal" && e.literal.kind === "text") {
    return adaptStringLiteralToContainer(scope, e.literal.text, e.loc, other, params);
  }
  if (e.kind !== "param") return null;
  const ct = containerParamType(scope, other);
  if (ct === null) return null;
  return resolveParamNode(scope, e, ct, other, params);
}

// adaptStringLiteralToContainer folds the bare string literal text as a value of the array or range
// type other, through array_in / range_in (22P02 on malformed input, positioned at the literal).
// null when other is neither.
export function adaptStringLiteralToContainer(
  scope: Scope,
  text: string,
  loc: SrcLoc | undefined,
  other: ResolvedType,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  if (other.kind === "array") {
    const elemCol = arrayParamElem(scope, other.elem);
    if (elemCol === null) return null;
    const iz = scope.catalog.inputZone();
    const val = atPosition(loc, () => coerceStringToArray(text, elemCol, iz));
    params.noteInputZone(iz);
    return { node: valueToRExpr(val), type: other };
  }
  if (other.kind === "range") {
    const elem = resolvedRangeElementScalar(other.elem);
    const desc = elem === undefined ? undefined : rangeForElement(elem);
    if (desc === undefined) return null;
    const iz = scope.catalog.inputZone();
    const out = atPosition(loc, () => coerceStringToRangeExpr(text, desc, iz));
    params.noteInputZone(iz);
    return out;
  }
  // An enum reads the literal by enum_in (spec/design/enum.md §2).
  if (other.kind === "enum") {
    const t = other.t;
    const e = atPosition(loc, () => t.parse(text));
    return { node: { kind: "constEnum", value: e }, type: other };
  }
  // A host type reads the literal by its input (host-types.md §3).
  if (other.kind === "host") {
    const h = other.t;
    return {
      node: { kind: "constHost", value: atPosition(loc, () => parseHost(h, text)) },
      type: other,
    };
  }
  return null;
}

// containerParamType is the parameter type of a container-typed context: an array whose element is a
// scalar or a named composite, a range, or a named composite. null for anything else (a scalar, an
// anonymous record, an untyped NULL).
export function containerParamType(scope: Scope, rt: ResolvedType): ColType | null {
  switch (rt.kind) {
    case "array": {
      const elem = arrayParamElem(scope, rt.elem);
      return elem === null ? null : { kind: "array", elem };
    }
    case "range": {
      const es = resolvedRangeElementScalar(rt.elem);
      return es === undefined ? null : { kind: "range", elem: { kind: "scalar", scalar: es } };
    }
    case "composite":
      return rt.name === null
        ? null
        : scope.catalog.colTypeOf({ kind: "composite", name: rt.name });
    // An enum parameter takes a text value read by enum_in (spec/design/enum.md §2).
    case "enum":
      return { kind: "enum", t: rt.t };
    // A host parameter takes a host value or a text value read by the input (host-types.md §3).
    case "host":
      return hostColType(rt.t);
    default:
      return null;
  }
}

// arrayParamElem is the element type an array parameter takes beside an operand of type t: t itself
// when it is a scalar or a named composite (an array of arrays or ranges is not a jed type).
export function arrayParamElem(scope: Scope, t: ResolvedType): ColType | null {
  const s = ctxOf(t);
  if (s !== null) return { kind: "scalar", scalar: s };
  return t.kind === "composite" || t.kind === "enum" || t.kind === "host"
    ? containerParamType(scope, t)
    : null;
}

export function resolveOperandPair(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const lhsLit = isAdaptableOperand(lhs);
  const rhsLit = isAdaptableOperand(rhs);
  let l: { node: RExpr; type: ResolvedType };
  let r: { node: RExpr; type: ResolvedType };
  if (lhsLit && rhsLit) {
    // Each numeric literal keeps its own type (types.md §6), a parameter its literal sibling's.
    l = resolve(scope, lhs, literalPairHint(lhs, rhs), ag, params);
    r = resolve(scope, rhs, literalPairHint(rhs, lhs), ag, params);
  } else if (lhsLit) {
    r = resolve(scope, rhs, null, ag, params);
    // A bare parameter facing a container takes the container's type (api.md §5).
    l =
      adoptContainerParam(scope, lhs, r.type, params) ??
      resolve(scope, lhs, ctxOf(r.type), ag, params);
  } else {
    return resolveOperandPairWithLhs(scope, resolve(scope, lhs, null, ag, params), rhs, ag, params);
  }
  return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
}

// resolveOperandPairWithLhs is resolveOperandPair for a non-adaptable LHS already resolved (with no
// hint) to l.
export function resolveOperandPairWithLhs(
  scope: Scope,
  l: { node: RExpr; type: ResolvedType },
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const r = isAdaptableOperand(rhs)
    ? (adoptContainerParam(scope, rhs, l.type, params) ??
      resolve(scope, rhs, ctxOf(l.type), ag, params))
    : resolve(scope, rhs, null, ag, params);
  return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
}

// resolveOperatorOperands resolves the operand pair of an arithmetic or comparison operator as
// PostgreSQL types it (builtin-registration.md §8 item 14): a numeric literal keeps its own type (an
// integer i32 or i64 by its value, a decimal decimal — or f64 beside a float operand), and an untyped
// operand (a string literal, NULL, a parameter) assumes its sibling's type. Mirrors
// impl/go/resolve.go resolveOperatorOperands.
export function resolveOperatorOperands(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  if (!isAdaptableOperand(lhs)) {
    return resolveOperatorOperandsWithLhs(
      scope,
      resolve(scope, lhs, null, ag, params),
      rhs,
      ag,
      params,
    );
  }
  if (!isAdaptableOperand(rhs)) {
    const r = resolve(scope, rhs, null, ag, params);
    const l = resolveOperatorOperand(scope, lhs, r.type, ag, params);
    return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
  }
  // Two adaptable operands: each numeric literal takes its own type, and a parameter the other
  // operand's literal type; a parameter beside a parameter or a string literal keeps the i64 default.
  const l = resolve(scope, lhs, literalPairHint(lhs, rhs), ag, params);
  const r = resolve(scope, rhs, literalPairHint(rhs, lhs), ag, params);
  return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
}

// resolveOperatorOperandsWithLhs is resolveOperatorOperands for a non-adaptable LHS already resolved
// (with no hint) to l.
export function resolveOperatorOperandsWithLhs(
  scope: Scope,
  l: { node: RExpr; type: ResolvedType },
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const r = isAdaptableOperand(rhs)
    ? resolveOperatorOperand(scope, rhs, l.type, ag, params)
    : resolve(scope, rhs, null, ag, params);
  return { rl: l.node, lt: l.type, rr: r.node, rt: r.type };
}

// resolveOperatorOperand resolves an adaptable operand e of an arithmetic or comparison operator
// whose other operand has type other: a bare parameter facing a container takes the container's
// type (api.md §5); otherwise e resolves with operatorOperandHint's type.
function resolveOperatorOperand(
  scope: Scope,
  e: Expr,
  other: ResolvedType,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return (
    adoptContainerParam(scope, e, other, params) ??
    resolve(scope, e, operatorOperandHint(e, other), ag, params)
  );
}

// operatorOperandHint is the type an adaptable operand e of an arithmetic or comparison operator
// takes beside an operand of type other: an integer literal beside an integer or a NULL is i32 or i64
// by its value, a numeric literal beside a float f64; anything else assumes the other operand's type
// (ctxOf).
export function operatorOperandHint(e: Expr, other: ResolvedType): ScalarType | null {
  if (e.kind === "literal") {
    const k = e.literal.kind;
    if ((k === "int" || k === "decimal") && other.kind === "float") return "f64";
    if (e.literal.kind === "int" && (other.kind === "int" || other.kind === "null")) {
      return integerLiteralType(e.literal.int);
    }
  }
  return ctxOf(other);
}

// literalPairHint is the type adaptable operand e takes beside the adaptable operand other
// (resolveOperatorOperands): an integer literal its own type; a parameter an integer or decimal
// literal sibling's type; anything else the i64 default (a decimal or string literal ignores it).
function literalPairHint(e: Expr, other: Expr): ScalarType {
  if (e.kind === "literal" && e.literal.kind === "int") return integerLiteralType(e.literal.int);
  if (e.kind === "param" && other.kind === "literal") {
    if (other.literal.kind === "int") return integerLiteralType(other.literal.int);
    if (other.literal.kind === "decimal") return "decimal";
  }
  return "i64";
}

// integerLiteralType is the type PostgreSQL gives an integer literal of value v: int4 when it fits,
// else int8 (a larger magnitude lexes as a decimal constant, grammar.md §4).
export function integerLiteralType(v: bigint): ScalarType {
  return v >= -2147483648n && v <= 2147483647n ? "i32" : "i64";
}

// narrowAssignedConst narrows an integer constant assigned to a narrower integer column when the
// statement is resolved (types.md §6): PostgreSQL's assignment cast of a constant, folded when the
// statement is planned, so a value that does not fit is 22003 even when no row is stored. Any other
// value is unchanged; the store coerces it per row.
export function narrowAssignedConst(
  r: { node: RExpr; type: ResolvedType },
  target: ScalarType,
  e: Expr,
): { node: RExpr; type: ResolvedType } {
  const { node, type } = r;
  if (
    node.kind !== "constInt" ||
    type.kind !== "int" ||
    !isInteger(target) ||
    rank(target) >= rank(type.ty)
  ) {
    return r;
  }
  if (!inRange(target, node.value)) throw positionedAt(overflow(target), exprLocation(e));
  return { node, type: { kind: "int", ty: target } };
}

// resolveIntPair resolves the two operands of an *arithmetic* operator: both must be
// integer (or NULL); a boolean or text operand is a 42804 type error.
// classifyComparable requires that a comparison operand pair is comparable
// (spec/types/compare.toml): both numeric (integer and/or decimal — the integer promotes to
// decimal), both text, or both boolean (NULL counts as either). A mixed numeric/text pair, or
// a boolean with a non-boolean, is a 42804 type error — comparison is overloaded across these
// families but never compares across them.
export function classifyComparable(lt: ResolvedType, rt: ResolvedType): void {
  // json is NOT comparable: PostgreSQL ships no btree/hash operator class for `json`, so jed matches
  // it (spec/design/json.md §5). ANY json comparison — even json × json, json × jsonb, or json × a
  // bare NULL — is 42883 (operator does not exist), distinct from the cross-family 42804 other types
  // use. Must precede the jsonb arms so json × jsonb is 42883.
  // jsonpath (jsonpath.md §1) and a host type registered not comparable (host-types.md §2.3) answer
  // the same way: the rule is the type's `equality = "none"` (layout-classes.md §13.3).
  for (const t of [lt, rt]) {
    if (!rtEquatable(t)) {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${rtName(t)} is not comparable`,
      );
    }
  }
  // An enum compares only with a value of its own enum type (or a bare NULL), by sort key. Another
  // enum type or any typed non-enum operand is 42883 — PostgreSQL's "operator does not exist: mood =
  // text" (spec/design/enum.md §6), not jed's cross-family 42804.
  if (lt.kind === "enum" || rt.kind === "enum") {
    if (lt.kind === "enum" && rt.kind === "enum" && lt.t.name === rt.t.name) return;
    if (lt.kind === "null" || rt.kind === "null") return;
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(lt)} = ${rtName(rt)}`,
    );
  }
  // jsonb IS comparable — PostgreSQL's total btree order (spec/design/json.md §5) — but only with
  // another jsonb (or a bare NULL). jsonb vs any other family is 42804 (jed's cross-family
  // convention, like uuid/bytea/range; a documented divergence from PG's 42883).
  const jsonbL = lt.kind === "jsonb";
  const jsonbR = rt.kind === "jsonb";
  if (jsonbL || jsonbR) {
    if ((jsonbL && jsonbR) || (jsonbL && rt.kind === "null") || (lt.kind === "null" && jsonbR)) {
      return;
    }
    throw typeError("cannot compare a jsonb value with a value of a different type");
  }
  // Range comparison is the PG range_cmp total order (spec/design/ranges.md §6). Two ranges are
  // comparable iff they are over the SAME element type — i32range × i32range only, never
  // i32range × i64range or i32range × i32 (no implicit cross-element range comparison this slice;
  // stricter than the int↔bigint scalar case, so the element types must be EQUAL, not merely
  // comparable). A bare NULL is always comparable (the comparison is unknown). Checked FIRST so a
  // range × array/composite pair reports the range message (matching the Rust arm order).
  const rangeL = lt.kind === "range";
  const rangeR = rt.kind === "range";
  if (rangeL && rangeR) {
    if (!resolvedTypeEqual(lt.elem, rt.elem)) {
      throw typeError("cannot compare ranges of different element types");
    }
    return;
  }
  if ((rangeL || rangeR) && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a range value with a value of a different type");
  }
  // Composite comparison is element-wise row comparison (spec/design/composite.md §5): two
  // composites are comparable iff they have the SAME field count and each corresponding field
  // pair is itself comparable (recursively — a nested composite recurses here, an anonymous
  // `ROW(…)` compares against a same-shape named type). A bare NULL is always comparable (the
  // comparison is unknown). A composite vs any non-composite, or a row-size mismatch, or an
  // incomparable field pair, is 42804 (S5; the old 0A000 narrowing is lifted).
  const compL = lt.kind === "composite";
  const compR = rt.kind === "composite";
  if (compL && compR) {
    if (lt.fields.length !== rt.fields.length) {
      // PostgreSQL's row comparison of unequal sizes is a different error (42601), with no operator
      // hint (spec/design/error-fields.md §11.7).
      throw typeError("cannot compare rows of different sizes").noHint();
    }
    for (let i = 0; i < lt.fields.length; i++) {
      classifyComparable(lt.fields[i]!.type, rt.fields[i]!.type);
    }
    return;
  }
  if ((compL || compR) && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a composite value with a value of a different type");
  }
  // Array comparison is element-wise (spec/design/array.md §5): two arrays are comparable iff they
  // share the SAME element type. Any other pair (i32[] × i64[], f32[] × f64[], i32[] × decimal[]) is
  // 42883, even where the scalar pair is comparable — PostgreSQL has no cross-element-type array
  // operator. The element pair is still classified, so a json[] stays 42883. A bare NULL is always
  // comparable; an array vs any non-array is 42804.
  const arrL = lt.kind === "array";
  const arrR = rt.kind === "array";
  if (arrL && arrR) {
    if (!resolvedTypeEqual(lt.elem, rt.elem)) {
      throw typeError("cannot compare arrays of different element types");
    }
    classifyComparable(lt.elem, rt.elem);
    return;
  }
  if ((arrL || arrR) && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare an array value with a value of a different type");
  }
  // bpchar compares with bpchar (trailing spaces stripped) and with text (the bpchar side promoted
  // to text — compare.toml promote-to-text, bpchar.md §5), or a bare NULL. A float / interval /
  // timestamp / date partner reports its own family's message below (the Rust arm order); any other
  // family is a 42804.
  if (lt.kind === "bpchar" || rt.kind === "bpchar") {
    const other = lt.kind === "bpchar" ? rt : lt;
    if (other.kind === "bpchar" || other.kind === "text" || other.kind === "null") return;
    if (
      other.kind !== "float" &&
      other.kind !== "interval" &&
      other.kind !== "timestamp" &&
      other.kind !== "timestamptz" &&
      other.kind !== "date" &&
      other.kind !== "time"
    )
      throw typeError("cannot compare a bpchar value with a value of a different type");
  }
  // time compares only within its own family (or with a bare NULL), by the µs count
  // (spec/design/time.md §5). A float / interval / timestamp / date partner reports its own family's
  // message below (the Rust arm order); any other family is a time 42804 here.
  if ((lt.kind === "time") !== (rt.kind === "time") && lt.kind !== "null" && rt.kind !== "null") {
    const other = lt.kind === "time" ? rt : lt;
    if (
      other.kind !== "float" &&
      other.kind !== "interval" &&
      other.kind !== "timestamp" &&
      other.kind !== "timestamptz" &&
      other.kind !== "date"
    )
      throw typeError("cannot compare a time value with a value of a different type");
  }
  // Boolean compares only with boolean (or NULL); boolean with a number/text is a mismatch.
  const boolL = lt.kind === "bool";
  const boolR = rt.kind === "bool";
  if (boolL !== boolR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a boolean value with a non-boolean value");
  }
  const lNum = lt.kind === "int" || lt.kind === "decimal";
  const rNum = rt.kind === "int" || rt.kind === "decimal";
  if ((lNum && rt.kind === "text") || (lt.kind === "text" && rNum)) {
    throw typeError("cannot compare a text value with a numeric value");
  }
  // float is a STRICT island (float.md §3/§6): float compares ONLY with float (either width — a
  // mixed-width pair promotes to f64) or NULL. float vs int/decimal/text/anything-else is a
  // 42804 — NOT comparable (PG promotes the other operand; jed requires an explicit cast, a
  // documented divergence). The pair is promoted to f64 in resolveBinary before eval.
  const floatL = lt.kind === "float";
  const floatR = rt.kind === "float";
  if (floatL !== floatR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a float value with a value of a different type");
  }
  // bytea compares only with bytea (or NULL); bytea with a number, text or another host type is a
  // mismatch, reported before the host-type check below (layout-classes.md §13.7 item 4).
  const byteaL = rtIsBytea(lt);
  const byteaR = rtIsBytea(rt);
  if (byteaL !== byteaR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a bytea value with a non-bytea value");
  }
  // A host type (uuid among them, a preloaded one — host-types.md §2.2) is an island like bytea
  // (layout-classes.md §13.1): it compares only with its own type (an implicit cast reconciles two
  // host types before this check, host-types.md §5.2) or a bare NULL; anything else is jed's
  // cross-family 42804, naming the preloaded operand of a pair if there is one, else the left.
  if (lt.kind === "host" || rt.kind === "host") {
    if (lt.kind === "host" && rt.kind === "host" && lt.t.name === rt.t.name) return;
    if (lt.kind === "null" || rt.kind === "null") return;
    let h = lt.kind === "host" ? lt.t : null;
    if (rt.kind === "host" && (h === null || (rt.t.preloaded() && !h.preloaded()))) h = rt.t;
    const name = h!.name;
    throw typeError(`cannot compare a ${name} value with a non-${name} value`);
  }
  // timestamp / timestamptz compare only within their own family (or with NULL). A mixed
  // timestamp × timestamptz pair, or a datetime vs any other family, would need a zone, so it
  // is a 42804 type error (spec/design/timestamp.md §5).
  const tsL = lt.kind === "timestamp" || lt.kind === "timestamptz";
  const tsR = rt.kind === "timestamp" || rt.kind === "timestamptz";
  if ((tsL || tsR) && lt.kind !== rt.kind && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a timestamp value with a value of a different type");
  }
  // date compares only within its own family (or with NULL); date vs any other family — incl.
  // timestamp, which would need a cast — is a 42804 (date is a strict island, spec/design/date.md §4).
  const dateL = lt.kind === "date";
  const dateR = rt.kind === "date";
  if (dateL !== dateR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a date value with a value of a different type");
  }
  // interval compares only with itself (or NULL); interval vs any other family is a 42804.
  const ivL = lt.kind === "interval";
  const ivR = rt.kind === "interval";
  if (ivL !== ivR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare an interval value with a value of a different type");
  }
  const timeL = lt.kind === "time";
  const timeR = rt.kind === "time";
  if (timeL !== timeR && lt.kind !== "null" && rt.kind !== "null") {
    throw typeError("cannot compare a time value with a value of a different type");
  }
}

// isAdaptableOperand reports whether e is an adaptable operand — one that takes its type from its
// sibling: an integer, decimal, or string literal, or a bind parameter $N (spec/design/api.md §5,
// float.md §4). NULL and boolean literals do not take a sibling's context. A DECIMAL literal is
// adaptable so it can adopt a FLOAT sibling's context (`f = 1.5`, `f + 0.5` — float.md §4); in a
// non-float context the resolve decimal case ignores the context and stays decimal, so this widens
// adaptation ONLY for the float case (the int/decimal behavior is unchanged: a decimal literal
// against an int/decimal sibling still resolves to decimal).
export function isAdaptableOperand(e: Expr): boolean {
  if (e.kind === "param") return true;
  return (
    e.kind === "literal" &&
    (e.literal.kind === "int" || e.literal.kind === "decimal" || e.literal.kind === "text")
  );
}

// ctxOf returns the type a sibling operand offers an adaptable operand. For an integer literal
// this is the integer width it adopts; for a string literal, bytea/text (so it can decode the hex
// input; a host sibling, uuid's included, adapts it on the host path); a bind parameter
// additionally adopts a decimal/boolean sibling (a literal ignores those — its arm keeps i64/text —
// so widening the mapping is safe). Only a bare NULL offers no context (spec/design/api.md §5).
export function ctxOf(t: ResolvedType): ScalarType | null {
  if (t.kind === "int") return t.ty;
  // A float sibling offers its width so an integer/decimal literal adapts to a float context
  // (float.md §4): `f + 1.5` types `1.5` as the float width, `f = 2` types `2` as the float width.
  if (t.kind === "float") return t.ty;
  if (t.kind === "text") return "text";
  // A bpchar sibling adapts a string literal (and a parameter) to bpchar (bpchar.md §5).
  if (t.kind === "bpchar") return "bpchar";
  if (t.kind === "bool") return "boolean";
  if (t.kind === "decimal") return "decimal";
  if (t.kind === "timestamp") return "timestamp";
  if (t.kind === "timestamptz") return "timestamptz";
  if (t.kind === "interval") return "interval";
  if (t.kind === "date") return "date";
  // A time sibling offers its type so a string literal parses as a time (time.md §5).
  if (t.kind === "time") return "time";
  // A json/jsonb/jsonpath sibling offers its type so a string literal parses as that type.
  if (t.kind === "json") return "json";
  if (t.kind === "jsonb") return "jsonb";
  if (t.kind === "jsonpath") return "jsonpath";
  // A preloaded type offers the scalar its family names (uuid, bytea), so a sibling literal or ARRAY[…]
  // adapts to it as to a built-in type (host-types.md §2.2); a registered host type offers none.
  if (t.kind === "host") return t.t.preloaded() ? t.t.scalar : null;
  return null;
}

// rtEquatable reports a type that has an equality, and so an order (layout-classes.md §13.3): a
// scalar unless its scalars.toml row says `equality = "none"` (json, jsonpath), a host type unless
// registered not comparable (host-types.md §2.3). A container answers by classifyComparable's
// recursion over its elements or fields.
export function rtEquatable(t: ResolvedType): boolean {
  if (t.kind === "host") return t.t.comparable;
  const c = ctxOf(t);
  return c === null || hasEquality(c);
}

// intTypeOf returns the integer type of t (for promotion), or null.
export function intTypeOf(t: ResolvedType): ScalarType | null {
  return t.kind === "int" ? t.ty : null;
}

// LIT_WS is the ASCII whitespace set trimmed by the int/decimal/bool string coercions — EXACTLY
// Rust's is_ascii_whitespace (space, tab, LF, FF, CR; NO vertical tab), so the three cores trim
// byte-identically (a §8 determinism surface — JS's Unicode-aware String.trim would diverge).
export const LIT_WS = /^[ \t\n\f\r]+|[ \t\n\f\r]+$/g;
export const trimLit = (s: string): string => s.replace(LIT_WS, "");
export const allAsciiDigits = (s: string): boolean => /^[0-9]+$/.test(s);

// floatFromDecimalLiteral converts an untyped decimal/integer literal adapting to a float context
// into a float constant (float.md §4): round directly to the context width, ties to even.
// The exact-decimal cap-check is NOT applied: a
// literal adapting to a float column is a float value, not a stored decimal. A magnitude beyond the
// binary64 range becomes ±Infinity here — but a finite literal is meant, so an out-of-range literal
// traps 22003 (the finite-overflow rule, §3) rather than silently yielding Infinity.
export function floatFromDecimalLiteral(
  d: Decimal,
  ty: ScalarType,
): { node: RExpr; type: ResolvedType } {
  const exact = Number(d.render());
  if (!Number.isFinite(exact)) throw overflow(ty);
  const n = ty === "f32" ? float32FromText(d.render()) : exact;
  if (!Number.isFinite(n)) throw overflow(ty); // f32 rounding pushed a finite double to ±Inf
  // A non-zero literal that rounds to 0 at the width underflowed → 22003 (float.md §6).
  if (n === 0 && !d.isZero()) throw floatUnderflow();
  return {
    node: { kind: "constFloat", ty, value: n },
    type: { kind: "float", ty },
  };
}

// coerceStringToRangeExpr coerces a range text literal to a constant range expression
// ('[1,5)'::i32range / i32range '[1,5)'): parse, coerce each bound to the element type, then
// canonicalize (spec/design/ranges.md §4/§5). Folds to a constRange. 22P02 malformed / 22000
// lower>upper / 22003 canonicalize overflow.
// resolveContainerAssign resolves an UPDATE (or ON CONFLICT DO UPDATE, or INSERT … VALUES
// expression slot) assignment RHS against a RANGE, ARRAY, or COMPOSITE column. Mirrors INSERT's
// value adaptation (ranges.md §5 / array.md §7 / composite.md §8): a bare string literal adapts to
// the container via range_in / array_in / record_in, a bare NULL is the typed NULL, a ROW(…)
// constructor assigned to a composite coerces field-by-field to the composite's field types
// (composite.md §12, PostgreSQL's record → composite assignment coercion), and any other expression
// must resolve to the SAME container type (matching element / the same named composite) else 42804
// — except an anonymous record that is not a ROW(…) constructor (a CASE, a subquery, a derived
// column), which is PostgreSQL's 42846 "cannot cast type record to addr".
export function resolveContainerAssign(
  scope: Scope,
  col: Column,
  e: Expr,
  ag: AggCtx,
  params: ParamTypes,
  kind: AssignKind = "insert",
): RExpr {
  const node = resolveContainerAssignTy(scope, col.type, col.name, e, ag, params, kind);
  // An assigned value folds like any other expression (planner.md §3.7).
  return foldConstants(node, scope.catalog.foldEnv());
}

// resolveContainerUpdate is resolveContainerAssign for an UPDATE-style assignment (UPDATE SET, ON
// CONFLICT DO UPDATE, MERGE UPDATE): a host column's type mismatch is the built-in scalar
// assignment's "cannot assign a value to column …" (layout-classes.md §13.1).
export function resolveContainerUpdate(
  scope: Scope,
  col: Column,
  e: Expr,
  ag: AggCtx,
  params: ParamTypes,
): RExpr {
  return resolveContainerAssign(scope, col, e, ag, params, "update");
}

// AssignKind is the statement a container assignment serves: it picks the type-mismatch message a
// host column reports, the one a built-in column reports in the same place (layout-classes.md
// §13.1). "insert": INSERT VALUES / SELECT ("column … but expression is of type …"); "update":
// UPDATE SET and its kin ("cannot assign a value to column …"); "default": DEFAULT / GENERATED
// ("… but default expression is of type …", unlocated).
export type AssignKind = "insert" | "update" | "default";

// RowCoercion is how a ROW(…) constructor's fields coerce to a named composite's field types
// (spec/design/composite.md §12): by the ASSIGNMENT rule of a stored column (each field must be
// assignable to its field type, the value coerced at store), or by an EXPLICIT ::type cast (each
// field explicitly cast to its field type) — PostgreSQL's coerce_record_to_complex under the
// assignment and explicit coercion contexts.
export type RowCoercion = "assign" | "explicit";

// recordCastError is the 42846 cannot_coerce "cannot cast type record to T" a record → named-composite
// coercion raises, as PostgreSQL does (composite.md §8/§12).
export function recordCastError(typeName: string, detail: string): EngineError {
  const msg =
    detail === ""
      ? `cannot cast type record to ${typeName}`
      : `cannot cast type record to ${typeName}: ${detail}`;
  return engineError("cannot_coerce", msg).noHint();
}

// resolveRowToComposite coerces a ROW(…) (or bare (a, b, …)) constructor's field expressions to the
// named composite ct (spec/design/composite.md §12), recursing for a nested composite field (a
// nested ROW(…) coerces one level down). The field count must equal the type's (42846 otherwise).
// Under "assign" each field resolves with its field type as the literal hint and must be assignable
// to it — a scalar field by the column assignment rule, a container field by
// resolveContainerAssignTy — and the value is coerced when stored. Under "explicit" each field is
// explicitly cast to its field type (the scalar / container cast surface), so the row's values
// carry the target types at eval. Returns a row node typed as the named composite.
export function resolveRowToComposite(
  scope: Scope,
  items: Expr[],
  ct: CompositeType,
  mode: RowCoercion,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (items.length !== ct.fields.length) {
    const which =
      items.length < ct.fields.length ? "input has too few columns" : "input has too many columns";
    throw recordCastError(ct.name, which);
  }
  const nodes: RExpr[] = [];
  for (let i = 0; i < items.length; i++) {
    const item = items[i]!;
    const f = ct.fields[i]!;
    if (mode === "explicit") {
      const [typeName, typeMod] = fieldCastTarget(f);
      const cast: Expr = { kind: "cast", inner: item, typeName, typeMod };
      nodes.push(resolve(scope, cast, null, ag, params).node);
      continue;
    }
    if (f.type.kind === "scalar") {
      const target = f.type.scalar;
      const r = resolve(scope, item, target, ag, params);
      // A host value stores into a field through a registered assignment or implicit cast
      // (host-types.md §5.2).
      const { node, type } = hostAssignToScalar(scope, r.node, r.type, target, params);
      if (!assignableTo(type, target)) {
        throw positionedAt(
          recordCastError(
            ct.name,
            `field ${f.name} is of type ${typeCanonicalName(f.type)} but expression is of type ${rtName(type)}`,
          ),
          exprLocation(item),
        );
      }
      nodes.push(node);
      continue;
    }
    // A container field that does not coerce fails the whole record → composite coercion:
    // PostgreSQL's 42846 cannot_coerce, not the column-level 42804.
    try {
      nodes.push(resolveContainerAssignTy(scope, f.type, f.name, item, ag, params));
    } catch (err) {
      if (err instanceof EngineError && err.state === "datatype_mismatch")
        err.state = "cannot_coerce";
      throw err;
    }
  }
  const type = resolvedTypeOfCol({ kind: "composite", name: ct.name }, scope.catalog);
  return { node: { kind: "row", fields: nodes }, type };
}

// fieldCastTarget is the cast target (type name + modifier) naming a composite field's declared
// type — the cast an explicit ROW(…)::type cast applies to that field: a scalar's canonical name
// (with its numeric(p,s), varchar(n), or timestamp/interval modifier), a composite's name, an array's T[], a range's
// name.
function fieldCastTarget(f: CompositeField): [string, TypeMod | null] {
  let typeMod: TypeMod | null = null;
  if (f.decimal !== null && f.decimal.precision > 0) {
    typeMod = {
      precision: BigInt(f.decimal.precision),
      scale: BigInt(f.decimal.scale),
      intervalFields: 0,
    };
  } else if (f.varcharLen !== null) {
    typeMod = { precision: BigInt(f.varcharLen), scale: null, intervalFields: 0 };
  } else if (f.temporal !== null) {
    typeMod = {
      precision: f.temporal.precision === null ? null : BigInt(f.temporal.precision),
      scale: null,
      intervalFields: f.temporal.fields,
    };
  } else if (hostTypmodOf(f.type) !== null) {
    // A host typmod is spelled back as read: typmod_in cannot be run backwards (host-types.md §2.5).
    typeMod = {
      precision: null,
      scale: null,
      intervalFields: 0,
      hostTypmod: hostTypmodOf(f.type)!,
    };
  }
  return [typeCanonicalName(f.type), typeMod];
}

// resolveContainerDefault is resolveContainerAssignTy for a DEFAULT or a generation expression.
export function resolveContainerDefault(
  scope: Scope,
  colType: Type,
  colName: string,
  e: Expr,
  ag: AggCtx,
  params: ParamTypes,
): RExpr {
  return resolveContainerAssignTy(scope, colType, colName, e, ag, params, "default");
}

// resolveContainerAssignTy is resolveContainerAssign over a bare container type and the name its
// errors cite — shared by a column (UPDATE / DO UPDATE / an INSERT expression slot) and a composite
// field one ROW(…) level down (resolveRowToComposite).
export function resolveContainerAssignTy(
  scope: Scope,
  colType: Type,
  colName: string,
  e: Expr,
  ag: AggCtx,
  params: ParamTypes,
  kind: AssignKind = "insert",
): RExpr {
  const colRT = resolvedTypeOfCol(colType, scope.catalog);
  // A bare string literal adapts to the container context (the same string-adapts-to-context rule
  // the cast and INSERT VALUES paths use).
  if (e.kind === "literal" && e.literal.kind === "text") {
    const text = e.literal.text;
    const iz = scope.catalog.inputZone();
    if (colType.kind === "range") {
      if (colType.elem.kind !== "scalar")
        throw new Error("a range element is always a scalar (ranges.md §2)");
      const desc = rangeForElement(colType.elem.scalar);
      if (desc === undefined) throw new Error("a range column's element always has a range type");
      const node = atPosition(e.loc, () => coerceStringToRangeExpr(text, desc, iz)).node;
      params.noteInputZone(iz);
      return node;
    }
    if (colType.kind === "composite") {
      const ct = scope.catalog.compositeType(colType.name);
      if (ct === undefined) throw new Error("a composite column's type exists in the catalog");
      const node = atPosition(e.loc, () =>
        coerceStringToComposite(text, ct, scope.catalog, iz),
      ).node;
      params.noteInputZone(iz);
      return node;
    }
    // A host column reads the literal by the type's input (host-types.md §3).
    if (colType.kind === "host" && colRT.kind === "host") return hostLiteralConst(colRT.t, e);
    // An enum column reads the literal by enum_in (spec/design/enum.md §2).
    if (colType.kind === "enum") {
      const et = scope.catalog.enumType(colType.name);
      if (et === undefined) throw new Error("an enum column's type exists in the catalog");
      return { kind: "constEnum", value: atPosition(e.loc, () => et.parse(text)) };
    }
    // array
    const elem = (colType as { kind: "array"; elem: Type }).elem;
    const val = atPosition(e.loc, () =>
      coerceStringToArray(text, scope.catalog.colTypeOf(elem), iz),
    );
    params.noteInputZone(iz);
    return valueToRExpr(val);
  }
  if (e.kind === "literal" && e.literal.kind === "null") {
    return { kind: "constNull" };
  }
  // A bind parameter assigned to a container column takes the column's type (api.md §5).
  if (e.kind === "param") {
    const colRt = resolvedTypeOfCol(colType, scope.catalog);
    return resolveParamNode(scope, e, scope.catalog.colTypeOf(colType), colRt, params).node;
  }
  // A ROW(…) constructor assigned to a composite coerces field-by-field (composite.md §12).
  if (colType.kind === "composite" && e.kind === "row") {
    const ct = scope.catalog.compositeType(colType.name);
    if (ct === undefined) throw new Error("a composite column's type exists in the catalog");
    return resolveRowToComposite(scope, e.fields, ct, "assign", ag, params).node;
  }
  // For an array column over a SCALAR element, pass the element type as the hint so a bare
  // ARRAY[1,2] constructor adapts its literal elements to the column's element type (the same
  // adaptation `col = ARRAY[…]` uses — without it, bare int literals would type as i64 and miss a
  // narrower i32[]/i16[] column). A range gets no scalar hint (its bare-literal form was handled
  // above; other forms self-describe their element).
  // A bytea element (the preloaded type, layout-classes.md §13.7) hints its family scalar, as it did
  // before it was preloaded.
  let hint: ScalarType | null = null;
  if (colType.kind === "array") {
    if (colType.elem.kind === "scalar") hint = colType.elem.scalar;
    else if (colType.elem.kind === "host" && colType.elem.entry === BYTEA_HOST) hint = "bytea";
  }
  const { node, type } = resolve(scope, e, hint, ag, params);
  if (type.kind === "null") return node; // a NULL-typed expression (e.g. a CASE that may be NULL)
  // An anonymous record that is not a ROW(…) constructor (a CASE over rows, a scalar subquery, a
  // derived column) has no field expressions to coerce — PostgreSQL's "cannot cast type record to
  // addr" (composite.md §12).
  if (colType.kind === "composite" && type.kind === "composite" && type.name === null) {
    throw positionedAt(recordCastError(colType.name, ""), exprLocation(e));
  }
  if (!containerAssignable(type, colRT)) {
    // A registered assignment or implicit cast converts the value (host-types.md §5.2), as a
    // database's catalog cast does (builtin-registration.md D12b).
    const cast = hostAssignCast(scope, node, type, colRT);
    if (cast !== null) return cast;
  }
  if (colRT.kind === "host" && !containerAssignable(type, colRT)) {
    if (kind === "update") {
      throw positionedAt(
        assignmentError(
          `cannot assign a value to column ${colName} of type ${typeCanonicalName(colType)}`,
        ),
        exprLocation(e),
      );
    }
    if (kind === "default") {
      throw assignmentError(
        `column ${colName} is of type ${typeCanonicalName(colType)} but default expression is of type ${rtName(type)}`,
      );
    }
  }
  if (!containerAssignable(type, colRT)) {
    throw positionedAt(
      assignmentError(
        `column ${colName} is of type ${typeCanonicalName(colType)} but expression is of type ${rtName(type)}`,
      ),
      exprLocation(e),
    );
  }
  return node;
}

// containerAssignable reports whether a resolved RHS type is assignable to a range/array/composite
// column type. Ranges require the SAME element type (i32range ⇍ i64range — no implicit
// cross-element range conversion, matching the comparison rule, ranges.md §6; resolvedTypeEqual
// compares the element recursively); an array of a numeric element assigns when its element does
// (assignableTo — PostgreSQL's array coercion, element by element: i32[] into i64[], i64[] into
// i32[] with 22003 per element, f64[] into f32[]; array.md §5), and any other array requires an
// equal element type; a composite requires the same named composite (composite.md §12).
export function containerAssignable(rhs: ResolvedType, col: ResolvedType): boolean {
  if (resolvedTypeEqual(rhs, col)) return true;
  if (
    rhs.kind === "array" &&
    col.kind === "array" &&
    isNumericRT(rhs.elem) &&
    isNumericRT(col.elem)
  ) {
    const c = col.elem;
    const ce: ScalarType = c.kind === "int" || c.kind === "float" ? c.ty : "decimal";
    return assignableTo(rhs.elem, ce);
  }
  return false;
}

// isNumericRT reports an integer, decimal or float resolved type: the array elements whose arrays
// assign element by element (containerAssignable).
function isNumericRT(t: ResolvedType): boolean {
  return t.kind === "int" || t.kind === "decimal" || t.kind === "float";
}

export function coerceStringToRangeExpr(
  text: string,
  desc: RangeDesc,
  iz: InputZone,
): { node: RExpr; type: ResolvedType } {
  const val = coerceStringToRange(text, desc, iz);
  const elemRt = resolvedTypeOf(elementScalar(desc));
  return {
    node: { kind: "constRange", value: val },
    type: { kind: "range", elem: elemRt },
  };
}

export function coerceStringToRange(text: string, desc: RangeDesc, iz: InputZone): Value {
  const parsed = parseRangeText(text);
  if (parsed.empty) return emptyRangeValue();
  const elem = elementScalar(desc);
  const coerceBound = (b: string | null): Value | null => {
    if (b === null) return null;
    const { node } = coerceStringLiteral(b, elem, null, null, null, iz);
    return rexprConstToValue(node);
  };
  const lower = coerceBound(parsed.lower);
  const upper = coerceBound(parsed.upper);
  return finalizeRange(desc, lower, upper, parsed.lowerInc, parsed.upperInc);
}

// coerceStringLiteral coerces a string literal's content to the named scalar target at resolve —
// the shared engine of the `type 'string'` typed literal and CAST(<string literal> AS target)
// (spec/design/grammar.md §36, types.md §5). Every scalar is reachable: the string-native types
// parse by their own input, text is identity, and int/decimal/boolean are the cast from text
// admitted only for a literal operand. 22P02 malformed / 22003 out of range / the type's parse
// code. typmod (decimal only) re-scales the result; a timestamp(p) target rounds the parsed value
// (timestamp.md §8) and a qualified interval target reads the text under its qualifier and cuts it
// (interval.md §6.1).
export function coerceStringLiteral(
  s: string,
  target: ScalarType,
  typmod: DecimalTypmod | null,
  varcharLen: number | null,
  temporal: TemporalTypmod | null,
  iz: InputZone,
): { node: RExpr; type: ResolvedType } {
  switch (target) {
    case "bytea":
      // The preloaded type the bytea family names: its input, byteain (layout-classes.md §13.7).
      return {
        node: { kind: "constHost", value: parseHost(BYTEA_HOST, s) },
        type: BYTEA_RT,
      };
    case "uuid":
      // The preloaded type the uuid family names: its input (host-types.md §2.2).
      return {
        node: { kind: "constHost", value: parseHost(UUID_HOST, s) },
        type: UUID_RT,
      };
    case "timestamp":
      return {
        node: { kind: "constTimestamp", value: adjustTimestampTypmod(parseTimestamp(s), temporal) },
        type: { kind: "timestamp" },
      };
    case "timestamptz":
      return {
        node: {
          kind: "constTimestamptz",
          value: adjustTimestampTypmod(iz.parseTimestamptz(s), temporal),
        },
        type: { kind: "timestamptz" },
      };
    case "date":
      return {
        node: { kind: "constDate", value: parseDate(s) },
        type: { kind: "date" },
      };
    // A time(p) target rounds the parsed value (time.md §4).
    case "time":
      return {
        node: { kind: "constTime", value: adjustTimeTypmod(parseTime(s), temporal) },
        type: { kind: "time" },
      };
    case "interval":
      return {
        node: { kind: "constInterval", value: parseIntervalTypmod(s, temporal) },
        type: { kind: "interval" },
      };
    case "json":
      // `json '…'` / CAST('…' AS json) — validate well-formedness, store the bytes verbatim
      // (spec/design/json.md §4); malformed → 22P02.
      validateJson(s);
      return { node: { kind: "constJson", value: s }, type: { kind: "json" } };
    case "jsonb":
      // `jsonb '…'` / CAST('…' AS jsonb) — parse + canonicalize (numbers→decimal, keys deduped +
      // sorted — §2); malformed → 22P02.
      return { node: { kind: "constJsonb", value: jsonbIn(s) }, type: { kind: "jsonb" } };
    case "jsonpath":
      // `'…'::jsonpath` / `jsonpath '…'` — compile (P1a structural subset) + store the canonical
      // normalized text. Malformed → 42601; an unsupported (valid-PG) construct → 0A000.
      return {
        // Canonical text only — a like_regex fold never changes it, so no casing table is needed.
        node: { kind: "constJsonPath", value: jsonPathRender(jsonPathCompile(s, undefined)) },
        type: { kind: "jsonpath" },
      };
    case "text":
      // text 'x' is identity — the string IS the value. A varchar(n) 'x' typed literal /
      // CAST('x' AS varchar(n)) silently truncates to n code points (the explicit-cast rule,
      // spec/design/types.md §15) — no 22001 at resolve.
      return {
        node: {
          kind: "constText",
          value: varcharLen !== null ? truncateToChars(s, varcharLen) : s,
        },
        type: { kind: "text" },
      };
    // `char(n) 'x'` / `'x'::char(n)` pads or cuts to n (the explicit-cast rule, bpchar.md §3); an
    // unbounded bpchar keeps the string.
    case "bpchar":
      return {
        node: {
          kind: "constBpchar",
          value: varcharLen !== null ? bpcharCastToLen(s, varcharLen) : s,
        },
        type: { kind: "bpchar" },
      };
    case "boolean":
      return {
        node: { kind: "constBool", value: parseBoolLiteral(s) },
        type: { kind: "bool" },
      };
    case "f32":
    case "f64": {
      const n = parseFloatLiteral(s, target);
      return {
        node: { kind: "constFloat", ty: target, value: n },
        type: { kind: "float", ty: target },
      };
    }
    case "decimal": {
      let d = parseDecimalLiteral(s);
      d = typmod !== null ? d.coerceToTypmod(typmod.precision, typmod.scale) : d.checkCap();
      return {
        node: { kind: "constDecimal", value: d },
        type: { kind: "decimal" },
      };
    }
    default: {
      // i16 / i32 / i64
      const n = parseIntLiteral(s, target);
      return {
        node: { kind: "constInt", value: n },
        type: { kind: "int", ty: target },
      };
    }
  }
}

// coerceStringToComposite coerces a string literal to a named composite via record_in
// (spec/design/composite.md §8) — the shared primitive behind `'(…)'::addr` and the `addr '(…)'`
// typed literal. It tokenizes the text (a malformed literal or a field-count mismatch is 22P02
// "malformed record literal: …"), then coerces each token to its field's declared type: a NULL token
// (unquoted-empty) becomes a typed NULL; a scalar field reuses the same string-literal coercion as a
// typed literal (its own parse errors surface — e.g. 22P02 for a non-integer); a nested composite
// field recurses. Folds to a `row` RExpr of the coerced const field nodes, typed as the named
// composite (the TS-idiomatic equivalent of the Rust `RExpr::Row` over `ResolvedType::Composite`).
export function coerceStringToComposite(
  text: string,
  ct: CompositeType,
  db: Engine,
  iz: InputZone,
): { node: RExpr; type: ResolvedType } {
  const malformed = (): Error =>
    engineError(
      "invalid_text_representation",
      `malformed record literal: "${text}" for type ${ct.name}`,
    );
  const tokens = parseRecordTokens(text);
  if (tokens === null || tokens.length !== ct.fields.length) throw malformed();
  const nodes: RExpr[] = [];
  const fieldTypes: { name: string; type: ResolvedType }[] = [];
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i]!;
    const f = ct.fields[i]!;
    if (tok === null) {
      // A NULL field: a NULL value, typed by the field's declared type.
      nodes.push({ kind: "constNull" });
      fieldTypes.push({ name: f.name, type: resolvedTypeOfCol(f.type, db) });
    } else if (f.type.kind === "composite") {
      const nested = db.compositeType(f.type.name);
      if (nested === undefined)
        throw new Error("nested composite type resolved at CREATE TYPE / load");
      const { node, type } = coerceStringToComposite(tok, nested, db, iz);
      nodes.push(node);
      fieldTypes.push({ name: f.name, type });
    } else if (f.type.kind === "array") {
      // An array-typed field (spec/design/array.md §12): the token is an array text literal,
      // coerced through array_in against the element type — the same path a bare `'{…}'::T[]` cast
      // uses, one level down, with the field's element typmod applied as a scalar field's is
      // (array.md §13). Folds to a constant array.
      const elemCol = db.colTypeOf(f.type.elem);
      const val = castArrayTypmod(coerceStringToArray(tok, elemCol, iz), f);
      nodes.push(valueToRExpr(val));
      fieldTypes.push({ name: f.name, type: resolvedTypeOfCol(f.type, db) });
    } else if (f.type.kind === "range") {
      // A range-typed field: the token is a range text literal, coerced through range_in — the same
      // path a bare `'[1,5)'::i32range` cast uses.
      if (f.type.elem.kind !== "scalar") throw new Error("a range element is always a scalar");
      const desc = rangeForElement(f.type.elem.scalar);
      if (desc === undefined) throw new Error("a range field's element always has a range type");
      const { node, type } = coerceStringToRangeExpr(tok, desc, iz);
      nodes.push(node);
      fieldTypes.push({ name: f.name, type });
    } else if (f.type.kind === "record") {
      // A record is never a catalog composite's field type (composite.md §1).
      throw new Error("a composite field is never an anonymous record");
    } else if (f.type.kind === "enum") {
      // An enum field reads its token by enum_in (spec/design/enum.md §2).
      const et = db.enumType(f.type.name);
      if (et === undefined) throw new Error("an enum field's type resolved at CREATE TYPE / load");
      nodes.push({ kind: "constEnum", value: et.parse(tok) });
      fieldTypes.push({ name: f.name, type: { kind: "enum", t: et } });
    } else if (f.type.kind === "host") {
      // A host-typed field reads its token by the type's input (host-types.md §3).
      const he = typeHostEntry(f.type);
      nodes.push({ kind: "constHost", value: parseHost(he, tok) });
      fieldTypes.push({ name: f.name, type: { kind: "host", t: he } });
    } else {
      const { node, type } = coerceStringLiteral(
        tok,
        f.type.scalar,
        f.decimal,
        f.varcharLen,
        f.temporal,
        iz,
      );
      nodes.push(node);
      fieldTypes.push({ name: f.name, type });
    }
  }
  return {
    node: { kind: "row", fields: nodes },
    type: { kind: "composite", name: ct.name, fields: fieldTypes },
  };
}

// isPgSpace reports whether c is PostgreSQL's isspace in the C locale — space, tab, LF, VT, FF, CR —
// the whitespace pg_strtoint* and numeric_in skip around a number.
function isPgSpace(c: string | undefined): boolean {
  return c === " " || c === "\t" || c === "\n" || c === "\v" || c === "\f" || c === "\r";
}

// radixPrefix is the radix a 0x/0o/0b prefix at s[p..] names (16 / 8 / 2), or 10 when none does.
function radixPrefix(s: string, p: number): number {
  if (s[p] !== "0") return 10;
  const c = s[p + 1];
  if (c === "x" || c === "X") return 16;
  if (c === "o" || c === "O") return 8;
  if (c === "b" || c === "B") return 2;
  return 10;
}

// parseIntLiteral parses a string's content as a signed integer of type ty — the text→integer
// coercion for INTEGER '42' / CAST('42' AS int) and every other integer input (grammar.md §36).
// Exactly PostgreSQL's pg_strtoint16/32/64: surrounding whitespace skipped, an optional +/-, then
// decimal digits or a 0x/0o/0b radix prefix and its digits, with single "_" separators between
// digits (1_000, 0x_ff; never leading in decimal, trailing, or doubled). A magnitude that
// overflows while the digits are read traps 22003 at once (so '99999999999x' is out of range, as
// in PostgreSQL); a malformed string is 22P02; a value read in full outside ty's range is 22003.
export function parseIntLiteral(s: string, ty: ScalarType): bigint {
  const invalid = (): Error =>
    engineError(
      "invalid_text_representation",
      `invalid input syntax for type ${canonicalName(ty)}: "${s}"`,
    );
  let p = 0;
  while (p < s.length && isPgSpace(s[p])) p++;
  const neg = s[p] === "-";
  if (neg || s[p] === "+") p++;
  const base = radixPrefix(s, p);
  if (base !== 10) p += 2;
  // The unsigned magnitude of ty's minimum, 2^(bits-1): the largest magnitude any sign admits.
  const limit = -minOf(ty);
  const b = BigInt(base);
  const first = p;
  let mag = 0n;
  for (;;) {
    const d = radixDigitValue(s[p], base);
    if (d >= 0) {
      if (mag > limit / b) throw overflow(ty);
      mag = mag * b + BigInt(d);
      p++;
    } else if (s[p] === "_") {
      // A decimal number may not start with "_"; every "_" must be followed by a digit.
      if (base === 10 && p === first) throw invalid();
      p++;
      if (radixDigitValue(s[p], base) < 0) throw invalid();
    } else {
      break;
    }
  }
  if (p === first) throw invalid();
  while (p < s.length && isPgSpace(s[p])) p++;
  if (p !== s.length) throw invalid();
  if (neg) {
    if (mag > limit) throw overflow(ty);
    return -mag;
  }
  if (mag > limit - 1n) throw overflow(ty);
  return mag;
}

// The preloaded integers' input is parseIntLiteral (layout-classes.md §13.7 7b).
setIntInputHook(parseIntLiteral);

// parseDecimalLiteral parses a string's content as a decimal — the text→decimal coercion for
// NUMERIC '1.5' / CAST('1.5' AS numeric) and every other decimal input (grammar.md §36).
// PostgreSQL's numeric_in: surrounding whitespace skipped, an optional sign, then either a
// 0x/0o/0b radix integer (numeric '0x10' is 16) or ASCII digits with at most one "." (a digit
// after a leading "."), optional scientific e-notation (numeric '1.5e3' → 1500), and single "_"
// separators between digits (1_000.000_1; not next to the ".", leading, trailing, or doubled). The
// decimal form builds the SAME (digits, scale) the lexer feeds Decimal.fromDigitsScale (via the
// shared decimalFromParts), so NUMERIC 'x' is byte-identical to writing x. NO NaN / Infinity
// (22P02 — jed's decimal is always finite, a documented PG divergence). Caller applies typmod /
// cap-check.
export function parseDecimalLiteral(s: string): Decimal {
  const invalid = (): Error =>
    engineError("invalid_text_representation", `invalid input syntax for type numeric: "${s}"`);
  const isDig = (c: string | undefined): boolean => c !== undefined && c >= "0" && c <= "9";
  let p = 0;
  while (p < s.length && isPgSpace(s[p])) p++;
  const neg = s[p] === "-";
  if (neg || s[p] === "+") p++;
  // Every finite numeric starts with a digit or a "." (anything else is PostgreSQL's NaN /
  // Infinity, which jed's decimal does not have).
  if (!isDig(s[p]) && s[p] !== ".") throw invalid();
  let value: Decimal;
  const base = radixPrefix(s, p);
  if (base !== 10) {
    p += 2;
    const first = p;
    let digits = "";
    for (;;) {
      if (radixDigitValue(s[p], base) >= 0) {
        digits += s[p];
        p++;
      } else if (s[p] === "_") {
        p++;
        if (radixDigitValue(s[p], base) < 0) throw invalid();
      } else {
        break;
      }
    }
    if (p === first) throw invalid();
    value = Decimal.fromRadixDigits(neg, digits, base);
  } else {
    let intPart = "";
    let frac = "";
    let haveDp = false;
    if (s[p] === ".") {
      haveDp = true;
      p++;
    }
    if (!isDig(s[p])) throw invalid();
    for (;;) {
      const c = s[p];
      if (isDig(c)) {
        if (haveDp) frac += c;
        else intPart += c;
        p++;
      } else if (c === ".") {
        // A second ".", or a "_" right after the ".", is malformed.
        if (haveDp || s[p + 1] === "_") throw invalid();
        haveDp = true;
        p++;
      } else if (c === "_") {
        p++;
        if (!isDig(s[p])) throw invalid();
      } else {
        break;
      }
    }
    let exp: number | null = null;
    if (s[p] === "e" || s[p] === "E") {
      p++;
      const eneg = s[p] === "-";
      if (eneg || s[p] === "+") p++;
      if (!isDig(s[p])) throw invalid();
      // Clamp the magnitude to EXP_LIMIT while accumulating (bounds the coefficient the shared
      // builder may materialize).
      let v = 0;
      for (;;) {
        const c = s[p];
        if (isDig(c)) {
          if (v < EXP_LIMIT) v = Math.min(v * 10 + (s.charCodeAt(p) - 48), EXP_LIMIT);
          p++;
        } else if (c === "_") {
          p++;
          if (!isDig(s[p])) throw invalid();
        } else {
          break;
        }
      }
      exp = eneg ? -v : v;
    }
    const [digits, scale] = decimalFromParts(intPart, frac, exp);
    value = Decimal.fromDigitsScale(neg, digits, scale);
  }
  while (p < s.length && isPgSpace(s[p])) p++;
  if (p !== s.length) throw invalid();
  return value;
}

// parseBoolLiteral parses a string literal's content as a boolean — the text→boolean coercion for
// BOOLEAN 'true' / CAST('t' AS boolean) (grammar.md §36). Matches PostgreSQL's boolin: trimmed
// ASCII whitespace, case-insensitive; t/tr/tru/true, y/ye/yes, on, 1 → true and f/fa/fal/fals/
// false, n/no, of/off, 0 → false (every unambiguous prefix of a word); anything else 22P02.
export function parseBoolLiteral(s: string): boolean {
  switch (trimLit(s).toLowerCase()) {
    case "t":
    case "tr":
    case "tru":
    case "true":
    case "y":
    case "ye":
    case "yes":
    case "on":
    case "1":
      return true;
    case "f":
    case "fa":
    case "fal":
    case "fals":
    case "false":
    case "n":
    case "no":
    case "of": // `off`'s unambiguous prefix (PG parse_bool); `o` alone is ambiguous → 22P02
    case "off":
    case "0":
      return false;
    default:
      throw engineError(
        "invalid_text_representation",
        `invalid input syntax for type boolean: "${s}"`,
      );
  }
}

// The preloaded boolean's input is parseBoolLiteral (layout-classes.md §13.7 7d).
setBoolInputHook(parseBoolLiteral);

// FLOAT_GRAMMAR is jed's f64 string-input grammar (float.md §4 — PG's float8in subset): an
// optional sign, then either a finite decimal (digits with an optional point and optional
// e-notation) or one of the special words. It is validated explicitly — NOT via parseFloat, which
// is too lenient (it accepts "1.5xyz", leading junk after trim, etc.). Anchored to the whole
// (trimmed) string so trailing junk is rejected → 22P02.
export const FLOAT_FINITE = /^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$/;

// parseFloatLiteral parses a string literal's content as a float of type ty — the text→float
// coercion for `float '1.5'` / `real '1e10'` / CAST('Infinity' AS f64) (float.md §4). Grammar:
// trimmed ASCII whitespace (the shared LIT_WS), optional sign, finite decimal with optional point
// and e-notation, OR the case-insensitive specials Infinity/+Infinity/-Infinity/inf/+inf/-inf/NaN.
// Malformed input → 22P02; a finite value outside the binary64 range → 22003. For f32 the
// input rounds directly to binary32; a finite value that rounds to ±Inf (beyond binary32 range)
// also traps 22003. NaN/±Infinity are first-class here (they enter ONLY via this path, casts, or
// stored values — float.md §3).
export function parseFloatLiteral(s: string, ty: ScalarType): number {
  const invalid = (): Error =>
    engineError(
      "invalid_text_representation",
      `invalid input syntax for type ${canonicalName(ty)}: "${s}"`,
    );
  const t = trimLit(s);
  // Special words (case-insensitive), with an optional leading sign on the infinities.
  const lower = t.toLowerCase();
  let special: number | undefined;
  switch (lower) {
    case "nan":
    case "+nan":
    case "-nan":
      special = NaN;
      break;
    case "infinity":
    case "+infinity":
    case "inf":
    case "+inf":
      special = Infinity;
      break;
    case "-infinity":
    case "-inf":
      special = -Infinity;
      break;
  }
  if (special !== undefined) return ty === "f32" ? Math.fround(special) : special;
  if (!FLOAT_GRAMMAR_OK(t)) throw invalid();
  // Number(...) does the IEEE-correct decimal→binary64 conversion (round-ties-to-even). The grammar
  // already rejected junk, so a NaN here would only come from an empty/degenerate string the regex
  // also rejects; guard anyway.
  const d = Number(t);
  if (Number.isNaN(d)) throw invalid();
  // A finite literal that overflows the binary64 range parses to ±Infinity — trap 22003 rather than
  // yield Infinity (Infinity is input-only via the special words above, not via a finite literal).
  if (!Number.isFinite(d)) throw overflow(ty);
  const n = ty === "f32" ? float32FromText(t) : d;
  if (!Number.isFinite(n)) throw overflow(ty); // finite double beyond binary32 range
  // A non-zero literal that rounded to 0 at the width underflowed: out of range (22003), as PG's
  // float8in / float4in (Number() does not report underflow — float.md §4).
  if (n === 0 && floatTextHasNonzeroDigit(t)) throw overflow(ty);
  return n;
}

// The preloaded floats' input is parseFloatLiteral (layout-classes.md §13.7 7f).
setFloatInputHook(parseFloatLiteral);

// The preloaded string types' input check is checkTextEncoding (layout-classes.md §13.7 7g).
setStringInputHook(checkTextEncoding);

// The preloaded decimal's input is parseDecimalLiteral with the unconstrained value caps (numeric_in
// with no typmod: 22P02, 22003), interval's input and output parseInterval and renderInterval
// (layout-classes.md §13.7 7h).
setDecimalIntervalHooks(
  (s: string): Decimal => parseDecimalLiteral(s).checkCap(),
  parseInterval,
  renderInterval,
);

// The preloaded json types' input and output (layout-classes.md §13.7 7j): json_in is validateJson
// (the text kept verbatim), jsonb_in and jsonb_out are jsonbIn and jsonbOut, and jsonpath_in is the
// compiler and its canonical render, as the typed-literal input reads them.
setJsonHooks(validateJson, jsonbIn, jsonbOut, (s: string): string =>
  jsonPathRender(jsonPathCompile(s, undefined)),
);

// floatTextHasNonzeroDigit reports whether a finite float literal's mantissa (the text before any
// e/E) holds a non-zero digit — i.e. the literal names a non-zero value, so a parse to 0 is an
// underflow rather than a spelled zero (`0e-400`, `0.000`).
function floatTextHasNonzeroDigit(t: string): boolean {
  for (let i = 0; i < t.length; i++) {
    const c = t.charCodeAt(i);
    if (c === 101 || c === 69) return false; // e / E
    if (c >= 49 && c <= 57) return true; // 1-9
  }
  return false;
}

// FLOAT_GRAMMAR_OK tests the finite-decimal grammar (a named wrapper so the regex's role is legible).
export function FLOAT_GRAMMAR_OK(t: string): boolean {
  return FLOAT_FINITE.test(t);
}

// widenFloatTo wraps a float operand in an explicit widening cast when its width is narrower than
// the target (f32 → f64 is lossless — float.md §2), so a mixed-width float arithmetic /
// comparison node sees both sides at one width. Identity when from === to. Implemented as a `cast`
// RExpr (the evaluator's evalCast handles float→float widening), so no new node kind is needed.
export function widenFloatTo(node: RExpr, from: ScalarType, to: ScalarType): RExpr {
  return from === to
    ? node
    : { kind: "cast", target: to, typmod: null, varcharLen: null, temporal: null, operand: node };
}

// promote is the promotion-tower result type of two arithmetic operands: the
// higher-ranked integer type, or i64 when both are untyped NULLs.
export function promote(a: ResolvedType, b: ResolvedType): ScalarType {
  const ax = intTypeOf(a);
  const bx = intTypeOf(b);
  if (ax !== null && bx !== null) return rank(ax) >= rank(bx) ? ax : bx;
  if (ax !== null) return ax;
  if (bx !== null) return bx;
  return "i64";
}

// requireNumericOperand requires that an arithmetic operand is numeric (integer or decimal,
// or NULL); a boolean or text operand is a 42804 type error.
export function requireNumericOperand(t: ResolvedType): void {
  if (
    t.kind === "bool" ||
    t.kind === "text" ||
    t.kind === "bpchar" ||
    t.kind === "timestamp" ||
    t.kind === "timestamptz" ||
    t.kind === "interval" ||
    t.kind === "date" ||
    t.kind === "time" ||
    t.kind === "json" ||
    t.kind === "jsonb" ||
    t.kind === "jsonpath" ||
    // A range/composite/array operand is non-numeric (range arithmetic + * - lands in RF4).
    t.kind === "range" ||
    t.kind === "composite" ||
    t.kind === "array" ||
    t.kind === "host" ||
    // float is a strict island — it never mixes with int/decimal arithmetic (the both-float case
    // is handled before this; reaching here with a float means a cross-family int/decimal ⊕ float
    // pair → 42804, float.md §6).
    t.kind === "float"
  ) {
    throw typeError("arithmetic operators require numeric operands");
  }
}

// temporalArithResult gives the result type of a temporal +/- (spec/design/interval.md §5), or
// undefined when neither operand is temporal (then arithmetic falls through to the numeric path).
// A temporal operand in an unsupported combination throws 42804. A NULL operand adopts the other
// side's temporal type (so `timestamp ± NULL` types as timestamp and evaluates to NULL).
export type RtKind = ResolvedType["kind"];

// intervalScaleResult gives the result type of an interval ×÷ number (spec/design/interval.md §5):
// interval * number, number * interval (commute), interval / number → interval. undefined when no
// interval is involved (or the op is not * / /). number / interval and interval × interval return
// undefined and fall to the ±-only temporal rule (which reports the 42804).
export function intervalScaleResult(op: BinaryOp, lt: RtKind, rt: RtKind): ScalarType | undefined {
  const lIv = lt === "interval";
  const rIv = rt === "interval";
  if (!lIv && !rIv) return undefined;
  const numeric = (k: RtKind) => k === "int" || k === "decimal" || k === "null";
  if (op === "mul" && ((lIv && numeric(rt)) || (rIv && numeric(lt)))) return "interval";
  if (op === "div" && lIv && numeric(rt)) return "interval";
  return undefined;
}

// factorToFraction returns a numeric factor value as an exact fraction [num, den] with den > 0.
export function factorToFraction(v: Value): [bigint, bigint] {
  if (v.kind === "int") return [v.int, 1n];
  if (v.kind === "decimal") return parseFactorDecimal(v.dec.render());
  throw typeError("internal: non-numeric interval-scale factor");
}

// zonelessIntervalShift reports whether a timestamptz ± interval pair (either order) never consults
// the session zone: its interval operand is a constant with zero months and days (a pure microsecond
// shift on the instant), so the expression depends on its arguments only (index-dependencies.md). A
// constant with a calendar field, or any non-constant interval, consults the session zone at eval
// (interval.md §5).
export function zonelessIntervalShift(rl: RExpr, rr: RExpr): boolean {
  for (const e of [rl, rr]) {
    if (e.kind === "constInterval" && e.value.months === 0 && e.value.days === 0) return true;
  }
  return false;
}

export function temporalArithResult(op: BinaryOp, lt: RtKind, rt: RtKind): ScalarType | undefined {
  const temporal = (k: RtKind) => k === "interval" || k === "timestamp" || k === "timestamptz";
  if (!temporal(lt) && !temporal(rt)) return undefined;
  const l = lt === "null" ? rt : lt;
  const r = rt === "null" ? lt : rt;
  if ((op === "add" || op === "sub") && l === "interval" && r === "interval") return "interval";
  if (
    op === "add" &&
    ((l === "timestamp" && r === "interval") || (l === "interval" && r === "timestamp"))
  )
    return "timestamp";
  if (op === "sub" && l === "timestamp" && r === "interval") return "timestamp";
  if (
    op === "add" &&
    ((l === "timestamptz" && r === "interval") || (l === "interval" && r === "timestamptz"))
  )
    return "timestamptz";
  if (op === "sub" && l === "timestamptz" && r === "interval") return "timestamptz";
  if (
    op === "sub" &&
    ((l === "timestamp" && r === "timestamp") || (l === "timestamptz" && r === "timestamptz"))
  )
    return "interval";
  throw typeError("unsupported operand types for temporal arithmetic");
}

// dateArithResult settles the result type of a date arithmetic operator (spec/design/date.md §6):
// date ± integer → date, integer + date → date (Add commutes; an integer of any width — the family
// covers i16/i32/i64), date − date → i32 (the count of days between, PG's int4), and date ±
// interval → timestamp (the date widens to midnight, then the timestamp ± interval calendar shift —
// PG: date + interval is a timestamp, not a date). interval + date commutes (Add only); there is no
// integer − date nor interval − date. Any other combination involving a date is a 42804 (PG reports
// 42883; jed uses its datatype-mismatch code, like the interval rule). A bare untyped NULL partner
// is NOT adopted — date ± NULL is a 42804 (PG rejects the ambiguous form too).
export function dateArithResult(op: BinaryOp, lt: RtKind, rt: RtKind): ScalarType {
  if (
    (op === "add" && lt === "date" && rt === "int") ||
    (op === "add" && lt === "int" && rt === "date") ||
    (op === "sub" && lt === "date" && rt === "int")
  )
    return "date";
  if (op === "sub" && lt === "date" && rt === "date") return "i32";
  if (
    (op === "add" && lt === "date" && rt === "interval") ||
    (op === "add" && lt === "interval" && rt === "date") ||
    (op === "sub" && lt === "date" && rt === "interval")
  )
    return "timestamp";
  throw typeError("unsupported operand types for date arithmetic");
}

// timeArithResult settles the result type of a time arithmetic operator (spec/design/time.md §6):
// time − time → interval; time ± interval / interval + time → time; date + time / time + date →
// timestamp. A bare NULL partner takes the type PostgreSQL's unknown-literal resolution picks:
// `time + NULL` / `NULL + time` is time ± interval (→ time), `time − NULL` / `NULL − time` is
// time − time (→ interval). Any other combination is a 42804.
export function timeArithResult(op: BinaryOp, lt: RtKind, rt: RtKind): ScalarType {
  if (
    op === "sub" &&
    ((lt === "time" && (rt === "time" || rt === "null")) || (lt === "null" && rt === "time"))
  )
    return "interval";
  if (
    (op === "add" && lt === "time" && (rt === "interval" || rt === "null")) ||
    (op === "add" && (lt === "interval" || lt === "null") && rt === "time") ||
    (op === "sub" && lt === "time" && rt === "interval")
  )
    return "time";
  if (op === "add" && ((lt === "date" && rt === "time") || (lt === "time" && rt === "date")))
    return "timestamp";
  throw typeError("unsupported operand types for time arithmetic");
}

export function requireBool(t: ResolvedType, msg: string): void {
  if (
    t.kind === "int" ||
    t.kind === "float" ||
    t.kind === "text" ||
    t.kind === "bpchar" ||
    t.kind === "decimal" ||
    t.kind === "timestamp" ||
    t.kind === "timestamptz" ||
    t.kind === "interval" ||
    t.kind === "date" ||
    t.kind === "time" ||
    t.kind === "json" ||
    t.kind === "jsonb" ||
    t.kind === "jsonpath" ||
    t.kind === "range" ||
    t.kind === "host"
  ) {
    throw typeError(msg);
  }
}

// requireTextOrNull: LIKE requires both operands be text (or a bare NULL literal, which is
// comparable with anything and makes the result NULL at eval). A non-text operand is a 42804
// type error (spec/design/grammar.md §22).
export function requireTextOrNull(t: ResolvedType): void {
  if (t.kind !== "text" && t.kind !== "null") throw typeError("LIKE requires text operands");
}

// unifyArrayElementTypes unifies the element types of an ARRAY[...] constructor into one element
// type (spec/design/array.md §1) by the rule every common-type site folds (commonType, types.md §4),
// COALESCE's included: all-NULL → text (the PG unknown rule); integers promote to the widest; an
// integer beside a decimal is decimal and an f32 beside an f64 is f64 (the caller converts those
// elements — arrayCtorNode); bpchar and text unify as the first (the caller converts the others —
// adaptBpcharArms); all arrays (the nested form) → the two-array rule (commonArrayType, the caller
// converting the sub-arrays). Any other pair — a float beside an integer or a decimal (float's strict
// island, float.md §6), two different enum, range or composite types, an array beside a non-array —
// is 42804.
export function unifyArrayElementTypes(types: ResolvedType[]): ResolvedType {
  let acc: ResolvedType | null = null;
  for (const t of types) {
    if (t.kind === "null") continue;
    if (acc === null) {
      acc = t;
      continue;
    }
    let u: ResolvedType | null = null;
    if (acc.kind === "array" && t.kind === "array") u = commonArrayType(acc, t);
    else if (acc.kind !== "array" && t.kind !== "array") u = commonType(acc, t);
    if (u === null) throw typeError("array elements must all be of the same type");
    acc = u;
  }
  return acc ?? { kind: "text" };
}

// arraySubscriptErr is a 2202E array-subscript error (spec/design/array.md §11).
export function arraySubscriptErr(detail: string): Error {
  return engineError("array_subscript_error", detail);
}

// countNulls counts the NULL (when wantNulls) or non-NULL values in vals — the shared kernel of
// num_nulls / num_nonnulls (spec/design/array-functions.md §12), over either the spread arguments or
// a VARIADIC array's flattened elements.
export function countNulls(vals: Value[], wantNulls: boolean): number {
  let n = 0;
  for (const v of vals) if ((v.kind === "null") === wantNulls) n++;
  return n;
}
